package storage

import (
	"fmt"
	"math"
	"os"
	"time"

	"gopkg.in/yaml.v2"
)

type localRule struct {
	Name     string
	Match    string
	Primary  string
	compiled retentionFilter
}
type maintenance struct {
	Read          int `yaml:"read_mib_s"`
	Write         int `yaml:"write_mib_s"`
	Work          int `yaml:"work_percent"`
	Reserve       int `yaml:"free_percent"`
	CheckInterval int `yaml:"check_interval_seconds"`
	Pause         int `yaml:"pause_seconds"`
}
type localConfig struct {
	changed     chan struct{} // closed when a new policy is published
	remote      []remoteRule
	minTTL      int64
	expiryKey   string
	Version     int
	Periods     []string
	Fallback    string
	Expire      []string `yaml:"expire_without_sampling"`
	Maintenance maintenance
	Rules       []localRule
	short       []*retentionFilter
	tiers       [2]DownsamplingPeriod
}

// Immutable after startup. Do not mix the two downsampling engines.
var admin *localConfig

func LoadLocalConfig(path string) ([]string, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	c, err := parseLocal(data)
	if err != nil {
		return nil, err
	}
	if err := manager.configure(path); err != nil {
		return nil, err
	}
	admin = c
	live.Store(c)
	return c.Expire, nil
}
func parseLocal(data []byte) (*localConfig, error) {
	c := &localConfig{Maintenance: maintenance{CheckInterval: 3600, Pause: 30}, changed: make(chan struct{})}
	if err := yaml.UnmarshalStrict(data, c); err != nil {
		return nil, err
	}
	m := c.Maintenance
	if m.CheckInterval < 1 || m.CheckInterval > 86400 || m.Pause < 1 || m.Pause > 86400 {
		return nil, fmt.Errorf("maintenance.check_interval_seconds and maintenance.pause_seconds must each be 1..86400")
	}
	if c.Version != 5 || len(c.Periods) != 2 || c.Fallback != "last" || len(c.Expire) == 0 || m.Read < 1 || m.Read > 1024 || m.Write < 1 || m.Write > 1024 || m.Work < 1 || m.Work > 100 || m.Reserve < 1 || m.Reserve > 90 {
		return nil, fmt.Errorf("invalid v5 config or maintenance limits")
	}
	for i, p := range c.Periods {
		if err := c.tiers[i].parse(p); err != nil {
			return nil, err
		}
		t := c.tiers[i]
		if t.Offset <= 0 || msecPerDay%t.Interval != 0 {
			return nil, fmt.Errorf("invalid tier %q", p)
		}
	}
	a, b := c.tiers[0], c.tiers[1]
	if b.Offset <= a.Offset || b.Interval <= a.Interval || b.Interval%a.Interval != 0 {
		return nil, fmt.Errorf("incompatible tiers")
	}
	var err error
	c.short, err = parseRetentionFilters(c.Expire)
	if err != nil {
		return nil, err
	}
	for _, f := range c.short {
		if f.retentionMs >= a.Offset {
			return nil, fmt.Errorf("short retention must precede first tier")
		}
	}
	names := map[string]bool{}
	for i := range c.Rules {
		r := &c.Rules[i]
		if r.Name == "" || names[r.Name] || (r.Primary != "last" && r.Primary != "avg") {
			return nil, fmt.Errorf("invalid rule %q", r.Name)
		}
		names[r.Name] = true
		r.compiled.matchers, err = parseLabelSelector(r.Match)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", r.Name, err)
		}
	}
	c.attach(nil)
	return c, nil
}
func (c *localConfig) method(mn *MetricName) string {
	if hit := c.remoteMatch(mn); hit != nil {
		if hit.Enabled != nil && !*hit.Enabled {
			return "raw"
		}
		return hit.Primary
	}
	for i := range c.Rules {
		r := &c.Rules[i]
		if r.compiled.matchMetricName(mn) {
			return r.Primary
		}
	}
	return c.Fallback
}
func (c *localConfig) stage(ts, now int64) int {
	for i := 1; i >= 0; i-- {
		p := c.tiers[i]
		if (ts/p.Interval+1)*p.Interval <= now-p.Offset {
			return i + 1
		}
	}
	return 0
}

// UTC buckets [start,end). Preserve original timestamps for isolated
// samples. Use the last real timestamp so aggregation never shifts a
// sample outside its original partition or into a gap.
type localBucket struct {
	end, lastTS, n int64
	last, mean     float64
}

func (b *localBucket) add(t int64, v float64, width int64, mode string) {
	if b.n == 0 {
		b.end = (t/width + 1) * width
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

func (f *localFold) emit(t int64, v float64) { f.ts = append(f.ts, t); f.vs = append(f.vs, v) }
func (f *localFold) flushB() {
	if f.b.n != 0 {
		f.emit(f.b.lastTS, f.b.value(f.mode))
		f.b = localBucket{}
	}
}
func (f *localFold) flushA() {
	if f.a.n == 0 {
		return
	}
	t, v := f.a.lastTS, f.a.value(f.mode)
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
func (c *localConfig) query(mn *MetricName, ts []int64, vs []float64, now int64) ([]int64, []float64) {
	if len(ts) == 0 {
		return ts, vs
	}
	if ts[0] < now-c.minTTL {
		if ttl := c.ttl(mn); ttl > 0 {
			i := 0
			for i < len(ts) && ts[i] < now-ttl {
				i++
			}
			ts, vs = ts[i:], vs[i:]
			if len(ts) == 0 {
				return ts, vs
			}
		}
	}
	if c.stage(ts[0], now) == 0 {
		return ts, vs
	}
	// Skip rule evaluation for already compacted / sparse series.
	need := false
	for i := 1; i < len(ts); i++ {
		k := c.stage(ts[i], now)
		if k == 0 {
			break
		}
		w := c.tiers[k-1].Interval
		if ts[i-1]/w == ts[i]/w {
			need = true
			break
		}
	}
	if !need {
		return ts, vs
	}
	mode := c.method(mn)
	if mode == "raw" {
		return ts, vs
	}
	f := localFold{c: c, mode: mode, ts: ts[:0], vs: vs[:0]}
	for i, t := range ts {
		f.push(t, vs[i], c.stage(t, now))
	}
	f.finish()
	return f.ts, f.vs
}

// FilterLocalExport also covers streaming/native export where results
// bypass the normal per-series query merger.
func FilterLocalExport(mn *MetricName, b *Block) (bool, error) {
	if admin == nil {
		return false, nil
	}
	now := time.Now().UnixMilli()
	c := currentLocal()
	if b.bh.MinTimestamp >= now-c.minTTL {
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
	i := 0
	for i < len(b.timestamps) && b.timestamps[i] < cutoff {
		i++
	}
	if i == len(b.timestamps) {
		return true, nil
	}
	b.timestamps = b.timestamps[:copy(b.timestamps, b.timestamps[i:])]
	b.values = b.values[:copy(b.values, b.values[i:])]
	b.bh.RowsCount = uint32(len(b.timestamps))
	b.fixupTimestamps()
	return false, nil
}
