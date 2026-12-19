package storage

import (
	"crypto/sha256"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"sort"
	"time"

	"gopkg.in/yaml.v2"
)

type maintenance struct {
	Enabled       bool
	Read          int `yaml:"read_mib_s"`
	Write         int `yaml:"write_mib_s"`
	Work          int `yaml:"work_percent"`
	Reserve       int `yaml:"free_percent"`
	CheckInterval int `yaml:"check_interval_seconds"`
	Pause         int `yaml:"pause_seconds"`
}
type samplingOptions struct {
	Enabled   bool
	Periods   []string
	Fallback  string
	Alignment string `yaml:"avg_alignment"`
	Require   bool   `yaml:"require_rules"`
}
type pollOptions struct {
	Before   bool  `yaml:"refresh_before_job"`
	Interval int   `yaml:"refresh_interval_seconds"`
	Timeout  int   `yaml:"timeout_seconds"`
	Persist  bool  `yaml:"persistent_cache"`
	Age      int64 `yaml:"cache_max_age_seconds"`
	Cache    bool  `yaml:"use_cache_on_error"`
}
type localConfig struct {
	changed                   chan struct{}
	remote, Rules             []remoteRule `yaml:"-"`
	localIndex, apiIndex      *selectorIndex
	minTTL                    int64
	expiryKey, priorExpiryKey string
	Version                   int
	Downsampling              samplingOptions
	Maintenance               maintenance
	API                       pollOptions
	tiers                     [2]DownsamplingPeriod
}

var admin *localConfig

func LoadLocalConfig(path string) ([]string, error) {
	if err := manager.configure(path); err != nil {
		return nil, err
	}
	c, hash, err := readPolicy(path, nil, [32]byte{})
	if err != nil {
		return nil, err
	}
	admin = &localConfig{}
	manager.local = c
	manager.yamlHash = hash
	live.Store(c)
	return nil, nil
}

func readPolicy(path string, old *localConfig, previous [32]byte) (*localConfig, [32]byte, error) {
	data, e := os.ReadFile(path)
	if e != nil {
		return nil, previous, e
	}
	rules, e := os.ReadFile(filepath.Join(filepath.Dir(path), "rules.yml"))
	if e != nil && !os.IsNotExist(e) {
		return nil, previous, e
	}
	h := sha256.New()
	h.Write(data)
	h.Write([]byte{0})
	if e == nil {
		h.Write([]byte{1})
		h.Write(rules)
	}
	var hash [32]byte
	h.Sum(hash[:0])
	if old != nil && previous == hash {
		return old, hash, nil
	}
	c, err := parseLocal(data)
	if err != nil {
		return nil, previous, fmt.Errorf("settings: %w", err)
	}
	if e == nil {
		var doc remoteDoc
		if err = yaml.UnmarshalStrict(rules, &doc); err != nil {
			return nil, previous, fmt.Errorf("rules.yml: %w", err)
		}
		if _, err = validateDoc(&doc); err != nil {
			return nil, previous, fmt.Errorf("rules.yml: %w", err)
		}
		c.Rules = doc.Rules
		c.localIndex = newSelectorIndex(len(c.Rules), func(i int) *retentionFilter { return &c.Rules[i].compiled })
	}
	c.attach(nil)
	return c, hash, nil
}
func parseLocal(data []byte) (*localConfig, error) {
	c := &localConfig{changed: make(chan struct{}), Maintenance: maintenance{Enabled: true, Read: 8, Write: 2, Work: 15, Reserve: 15, CheckInterval: 3600, Pause: 30}, Downsampling: samplingOptions{Enabled: true, Require: true, Alignment: "center", Fallback: "last", Periods: []string{"30d:1m", "400d:5m"}}, API: pollOptions{Before: true, Interval: 900, Timeout: 10, Persist: true, Cache: true}}
	if err := yaml.UnmarshalStrict(data, c); err != nil {
		return nil, err
	}
	d, m, a := c.Downsampling, c.Maintenance, c.API
	if c.Version != 6 || d.Fallback != "last" || d.Alignment != "center" || len(d.Periods) != 2 || !d.Require {
		return nil, fmt.Errorf("expected version 6, two periods, fallback last, avg_alignment center and require_rules true")
	}
	if m.CheckInterval < 1 || m.CheckInterval > 86400 || m.Pause < 1 || m.Pause > 86400 || m.Read < 1 || m.Read > 1024 || m.Write < 1 || m.Write > 1024 || m.Work < 1 || m.Work > 100 || m.Reserve < 1 || m.Reserve > 90 {
		return nil, fmt.Errorf("invalid maintenance settings")
	}
	if a.Interval < 60 || a.Interval > 86400 || a.Timeout < 1 || a.Timeout > 60 || a.Age < 0 {
		return nil, fmt.Errorf("invalid API settings")
	}
	for i, v := range d.Periods {
		if err := c.tiers[i].parse(v); err != nil {
			return nil, err
		}
		t := c.tiers[i]
		if t.Offset <= 0 || t.Interval <= 0 || msecPerDay%t.Interval != 0 || t.Interval%2 != 0 {
			return nil, fmt.Errorf("invalid period %q", v)
		}
	}
	x, y := c.tiers[0], c.tiers[1]
	if x.Offset >= y.Offset || x.Interval >= y.Interval || y.Interval%x.Interval != 0 || (y.Interval/x.Interval)%2 == 0 {
		return nil, fmt.Errorf("centered tiers need increasing ages and an odd integer width ratio")
	}
	return c, nil
}
func (c *localConfig) active() bool { return len(c.remote)+len(c.Rules) > 0 }
func (c *localConfig) method(mn *MetricName) string {
	if !c.Downsampling.Enabled || !c.active() {
		return "raw"
	}
	if hit := c.match(mn); hit != nil {
		if hit.Enabled != nil && !*hit.Enabled {
			return "raw"
		}
		return hit.Primary
	}
	return c.Downsampling.Fallback
}

// A physical group may contain both last and avg series. Wait for
// both kinds of window to finish before advancing the whole group.
func (c *localConfig) stage(ts, now int64) int {
	if !c.Downsampling.Enabled || !c.active() {
		return 0
	}
	for i := 1; i >= 0; i-- {
		p := c.tiers[i]
		if max((ts/p.Interval+1)*p.Interval, center(ts, p.Interval)+p.Interval/2) <= now-p.Offset {
			return i + 1
		}
	}
	return 0
}

func center(t, w int64) int64 { return (t + w/2) / w * w }

// Keep timestamps of older, already compacted files at their existing
// resolution. A subsequent tier may still aggregate them as usual.
type PriorWindow struct {
	start, end int64
	stage      int
}

func LocalHistory(tr TimeRange) bool {
	return admin != nil && tr.MinTimestamp < time.Now().UnixMilli()-currentLocal().tiers[0].Offset
}
func (pr PartRef) AppendPriorWindow(dst []PriorWindow) []PriorWindow {
	h := &pr.p.ph
	if h.LocalStage == 0 || h.LocalCentered {
		return dst
	}
	w := PriorWindow{h.MinTimestamp, h.MaxTimestamp, h.LocalStage}
	if len(dst) > 0 && dst[len(dst)-1] == w {
		return dst
	}
	return append(dst, w)
}

// Search a complete window even if the request starts at its midpoint.
func LocalReadRange(tr TimeRange) TimeRange {
	if admin == nil {
		return tr
	}
	c := currentLocal()
	now := time.Now().UnixMilli()
	if !c.active() || !c.Downsampling.Enabled || tr.MinTimestamp >= now-c.tiers[0].Offset {
		return tr
	}
	pad := c.tiers[1].Interval / 2
	tr.MinTimestamp = max(0, tr.MinTimestamp-pad)
	if tr.MaxTimestamp < now-c.tiers[0].Offset {
		tr.MaxTimestamp += pad
	}
	return tr
}
func LocalResult(mn *MetricName, ts []int64, vs []float64, tr TimeRange, legacy []PriorWindow) ([]int64, []float64) {
	if admin == nil || len(ts) == 0 {
		return ts, vs
	}
	c := currentLocal()
	now := time.Now().UnixMilli()
	if ts[0] < now-c.tiers[0].Offset && c.method(mn) == "avg" {
		ts, vs = c.query(mn, ts, vs, now, legacy...)
		return localClip(ts, vs, tr)
	}
	ts, vs = localClip(ts, vs, tr)
	return c.query(mn, ts, vs, now)
}
func localClip(ts []int64, vs []float64, tr TimeRange) ([]int64, []float64) {
	for len(ts) > 0 && ts[0] < tr.MinTimestamp {
		ts = ts[1:]
		vs = vs[1:]
	}
	for len(ts) > 0 && ts[len(ts)-1] > tr.MaxTimestamp {
		ts = ts[:len(ts)-1]
		vs = vs[:len(ts)]
	}
	return ts, vs
}

type localBucket struct {
	end, lastTS, n int64
	last, mean     float64
}

func (b *localBucket) add(t int64, v float64, width int64, mode string) {
	if b.n == 0 {
		b.end = (t/width + 1) * width
		if mode == "avg" {
			b.end = center(t, width) + width/2
		}
		b.mean = v
	} else if mode == "avg" {
		b.mean += (v - b.mean) / float64(b.n+1)
	}
	b.n++
	b.lastTS = t
	b.last = v
}
func (b *localBucket) value(mode string) float64 {
	if b.n == 1 || mode == "last" {
		return b.last
	}
	return b.mean
}

// Fold minute results into five-minute results even when directly
// importing older raw data. Never invent samples for empty intervals.
type localFold struct {
	c     *localConfig
	mode  string
	stage int
	a, b  localBucket
	ts    []int64
	vs    []float64
}

func (f *localFold) emit(t int64, v float64) {
	if n := len(f.ts); n > 0 && t < f.ts[n-1] {
		t = f.ts[n-1]
	}
	f.ts = append(f.ts, t)
	f.vs = append(f.vs, v)
}
func (f *localFold) flushB() {
	if f.b.n != 0 {
		t := f.b.lastTS
		if f.mode == "avg" {
			t = f.b.end - f.c.tiers[1].Interval/2
		}
		f.emit(t, f.b.value(f.mode))
		f.b = localBucket{}
	}
}
func (f *localFold) flushA() {
	if f.a.n == 0 {
		return
	}
	t, v := f.a.lastTS, f.a.value(f.mode)
	if f.mode == "avg" {
		t = f.a.end - f.c.tiers[0].Interval/2
	}
	if f.stage == 2 {
		if t >= f.b.end {
			f.flushB()
		}
		// One minute value represents a complete observed minute. Avoid
		// stretching that value over missing minutes.
		f.b.add(t, v, f.c.tiers[1].Interval, f.mode)
	} else {
		f.emit(t, v)
	}
	f.a = localBucket{}
}
func (f *localFold) finish() { f.flushA(); f.flushB() }
func (f *localFold) push(t int64, v float64, stage int) {
	if f.stage != stage {
		f.finish()
		f.stage = stage
	}
	if stage == 0 || math.IsNaN(v) || math.IsInf(v, 0) {
		f.finish()
		if n := len(f.ts); n > 0 && f.ts[n-1] > t {
			f.ts[n-1] = t
		}
		f.emit(t, v)
		return
	}
	if t >= f.a.end {
		f.flushA()
	}
	f.a.add(t, v, f.c.tiers[0].Interval, f.mode)
}
func LocalQuery(mn *MetricName, ts []int64, vs []float64) ([]int64, []float64) {
	if admin == nil || len(ts) == 0 {
		return ts, vs
	}
	return currentLocal().query(mn, ts, vs, time.Now().UnixMilli())
}

// A bucket is eligible only once its entire UTC interval has aged out.
func (c *localConfig) query(mn *MetricName, ts []int64, vs []float64, now int64, legacy ...PriorWindow) ([]int64, []float64) {
	if len(ts) == 0 || !c.active() || (c.minTTL == 0 || ts[0] >= now-c.minTTL) && ts[0] >= now-c.tiers[0].Offset {
		return ts, vs
	}
	if c.minTTL > 0 && ts[0] < now-c.minTTL {
		if ttl := c.ttl(mn); ttl > 0 {
			cutoff := now - ttl
			i := sort.Search(len(ts), func(i int) bool { return ts[i] >= cutoff })
			ts, vs = ts[i:], vs[i:]
		}
	}
	if len(ts) == 0 || ts[0] >= now-c.tiers[0].Offset || !c.Downsampling.Enabled {
		return ts, vs
	}
	mode := c.method(mn)
	if mode == "raw" {
		return ts, vs
	}
	// Split at two UTC boundaries. The five-minute tier always consumes
	// minute means, giving each observed minute exactly one vote.
	written, begin := 0, 0
	for k := 1; k >= 0; k-- {
		tier := c.tiers[k]
		offset := int64(0)
		if mode == "avg" {
			offset = tier.Interval / 2
		}
		cutoff := (now-tier.Offset-offset)/tier.Interval*tier.Interval + offset
		if ts[begin] >= cutoff {
			continue
		}
		end := len(ts)
		if ts[end-1] >= cutoff {
			end = begin + sort.Search(end-begin, func(i int) bool { return ts[begin+i] >= cutoff })
		}
		if mode == "last" {
			x, y := ts[begin:end], vs[begin:end]
			n := len(x)
			if needsFold(x, tier.Interval) {
				n = compactLast(x, y, tier.Interval)
			}
			if written != begin {
				copy(ts[written:], x[:n])
				copy(vs[written:], y[:n])
			}
			written += n
			begin = end
			if begin == len(ts) {
				break
			}
			continue
		}
		f := localFold{c: c, mode: mode, ts: ts[:written], vs: vs[:written]}
		for i := begin; i < end; i++ {
			stage := k + 1
			for _, w := range legacy {
				if w.stage >= stage && ts[i] >= w.start && ts[i] <= w.end {
					stage = 0
					break
				}
			}
			f.push(ts[i], vs[i], stage)
		}
		f.finish()
		written = len(f.ts)
		begin = end
		if begin == len(ts) {
			break
		}
	}
	if written == begin {
		return ts, vs
	}
	copy(ts[written:], ts[begin:])
	copy(vs[written:], vs[begin:])
	n := written + len(ts) - begin
	return ts[:n], vs[:n]
}

// FilterLocalExport also covers streaming/native export where results
// bypass the normal per-series query merger.
func FilterLocalExport(mn *MetricName, b *Block) (bool, error) {
	if admin == nil {
		return false, nil
	}
	now := time.Now().UnixMilli()
	c := currentLocal()
	if c.minTTL == 0 || b.bh.MinTimestamp >= now-c.minTTL {
		return false, nil
	}
	ttl := c.ttl(mn)
	if ttl == 0 {
		return false, nil
	}
	cutoff := now - ttl
	if b.bh.MaxTimestamp < cutoff {
		return true, nil
	}
	if err := b.UnmarshalData(); err != nil {
		return false, err
	}
	if b.bh.MinTimestamp >= cutoff {
		return false, nil
	}
	i := sort.Search(len(b.timestamps), func(i int) bool { return b.timestamps[i] >= cutoff })
	if i == len(b.timestamps) {
		return true, nil
	}
	b.timestamps = b.timestamps[:copy(b.timestamps, b.timestamps[i:])]
	b.values = b.values[:copy(b.values, b.values[i:])]
	b.bh.RowsCount = uint32(len(b.timestamps))
	b.fixupTimestamps()
	return false, nil
}

func needsFold(ts []int64, width int64) bool {
	for i := 1; i < len(ts); i++ {
		if ts[i]-ts[i-1] < width && ts[i-1]/width == ts[i]/width {
			return true
		}
	}
	return false
}

// Compact in place, preserving the last real timestamp and treating stale
// markers and infinities as strict boundaries, as in the streaming worker.
func compactLast(ts []int64, vs []float64, width int64) int {
	n := 0
	for i := 0; i < len(ts); {
		j := i + 1
		v := vs[i]
		if !math.IsNaN(v) && !math.IsInf(v, 0) && j < len(ts) && ts[j]-ts[i] < width {
			end := (ts[i]/width + 1) * width
			for j < len(ts) && ts[j] < end {
				next := vs[j]
				if math.IsNaN(next) || math.IsInf(next, 0) {
					break
				}
				v = next
				j++
			}
		}
		ts[n], vs[n] = ts[j-1], v
		n++
		i = j
	}
	return n
}
