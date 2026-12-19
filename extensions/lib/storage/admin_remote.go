package storage

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/VictoriaMetrics/VictoriaMetrics/lib/logger"
	"github.com/VictoriaMetrics/metrics"
)

type remoteRule struct {
	Name      string `json:"name"`
	Match     string `json:"match"`
	Primary   string `json:"primary,omitempty"`
	Enabled   *bool  `json:"enabled,omitempty"`
	Retention string `json:"retention,omitempty"`
	compiled  retentionFilter
	ttl       int64
}
type remoteDoc struct {
	Version int          `json:"version"`
	Rules   []remoteRule `json:"rules"`
}
type cacheEntry struct {
	Source    string
	Timestamp int64
	Document  json.RawMessage
	Checksum  string
}
type policyManager struct {
	mu                    sync.Mutex
	path, endpoint, cache string
	lastOK                time.Time
	guard                 atomic.Pointer[func(func())]
	previous              *remoteDoc
	local                 *localConfig
	yamlHash, wireHash    [32]byte
	applied               *remoteDoc
	cacheInfo             os.FileInfo
}

var manager policyManager
var live atomic.Pointer[localConfig]
var apiUp = metrics.NewCounter("vm_local_downsampling_api_up")
var lastSuccess = metrics.NewCounter("vm_local_downsampling_api_last_success_timestamp")
var apiErrors = metrics.NewCounter("vm_local_downsampling_api_errors_total")
var conflicts = metrics.NewCounter("vm_local_downsampling_rules_conflicts_total")
var reloads = metrics.NewCounter("vm_local_downsampling_config_reload_total")
var reloadErrors = metrics.NewCounter("vm_local_downsampling_config_errors_total")
var activeRules = metrics.NewCounter("vm_local_downsampling_rules_active")
var cacheActive = metrics.NewCounter("vm_local_downsampling_cache_active")

const maxDocument = 4 << 20

func currentLocal() *localConfig { return live.Load() }
func hashText(s string) string   { return fmt.Sprintf("%x", sha256.Sum256([]byte(s))) }
func (m *policyManager) configure(path string) error {
	m.path = path
	m.endpoint = os.Getenv("VM_RULES_URL")
	if m.endpoint != "" {
		u, e := url.Parse(m.endpoint)
		if e != nil || u.Hostname() == "" || u.User != nil || u.Fragment != "" || (u.Scheme != "http" && u.Scheme != "https") {
			return fmt.Errorf("VM_RULES_URL must be HTTP(S), without credentials or fragment")
		}
	}
	return nil
}

// Reject ambiguous duplicate keys, including duplicates in rule objects.
func uniqueJSON(d *json.Decoder, depth int) error {
	if depth > 8 {
		return fmt.Errorf("excessive JSON nesting")
	}
	tok, err := d.Token()
	if err != nil {
		return err
	}
	ch, ok := tok.(json.Delim)
	if !ok {
		return nil
	}
	seen := map[string]bool{}
	for d.More() {
		if ch == '{' {
			k, e := d.Token()
			if e != nil {
				return e
			}
			name, ok := k.(string)
			if !ok || seen[name] || name != strings.ToLower(name) {
				return fmt.Errorf("duplicate or non-lowercase JSON field")
			}
			seen[name] = true
		}
		if e := uniqueJSON(d, depth+1); e != nil {
			return e
		}
	}
	_, err = d.Token()
	return err
}
func parseRemote(data []byte) (*remoteDoc, error) {
	if len(data) > maxDocument {
		return nil, fmt.Errorf("response exceeds 4 MiB")
	}
	scan := json.NewDecoder(bytes.NewReader(data))
	if e := uniqueJSON(scan, 0); e != nil {
		return nil, e
	}
	if _, e := scan.Token(); e != io.EOF {
		return nil, fmt.Errorf("trailing JSON")
	}
	var doc remoteDoc
	d := json.NewDecoder(bytes.NewReader(data))
	d.DisallowUnknownFields()
	if err := d.Decode(&doc); err != nil {
		return nil, err
	}
	return validateDoc(&doc)
}
func validateDoc(doc *remoteDoc) (*remoteDoc, error) {
	if doc.Version != 1 || doc.Rules == nil || len(doc.Rules) > 4096 {
		return nil, fmt.Errorf("expected version 1 and rules array with at most 4096 entries")
	}
	names := map[string]bool{}
	for i := range doc.Rules {
		r := &doc.Rules[i]
		disabled := r.Enabled != nil && !*r.Enabled
		if strings.TrimSpace(r.Name) == "" || names[r.Name] || len(r.Match) > 8192 || (!disabled && r.Primary == "") || (r.Primary != "" && r.Primary != "last" && r.Primary != "avg") {
			return nil, fmt.Errorf("invalid name or primary at rules[%d]", i)
		}
		names[r.Name] = true
		var err error
		r.compiled.matchers, err = parseLabelSelector(r.Match)
		if err != nil {
			return nil, fmt.Errorf("rules[%d] invalid selector: %w", i, err)
		}
		if r.Retention != "" {
			r.ttl, err = parseRetentionDurationMs(r.Retention)
			if err != nil {
				return nil, fmt.Errorf("rules[%d] invalid retention", i)
			}
		}
	}
	return doc, nil
}

func (c *localConfig) remoteMatch(mn *MetricName) *remoteRule {
	var hit *remoteRule
	var candidates []int
	n := len(c.remote)
	if c.apiIndex != nil {
		candidates = c.apiIndex.candidates(mn.MetricGroup)
		if candidates != nil {
			n = len(candidates)
		}
	}
	for j := 0; j < n; j++ {
		i := j
		if candidates != nil {
			i = candidates[j]
		}
		r := &c.remote[i]
		if r.compiled.matchMetricName(mn) {
			if hit != nil {
				conflicts.Inc()
				return hit
			}
			hit = r
		}
	}
	return hit
}
func (c *localConfig) match(mn *MetricName) *remoteRule {
	if hit := c.remoteMatch(mn); hit != nil {
		return hit
	}
	if idx := c.localIndex; idx != nil {
		if list := idx.candidates(mn.MetricGroup); list != nil {
			for _, i := range list {
				if c.Rules[i].compiled.matchMetricName(mn) {
					return &c.Rules[i]
				}
			}
			return nil
		}
	}
	for i := range c.Rules {
		if c.Rules[i].compiled.matchMetricName(mn) {
			return &c.Rules[i]
		}
	}
	return nil
}
func (c *localConfig) ttl(mn *MetricName) int64 {
	if c.minTTL > 0 {
		if r := c.match(mn); r != nil {
			return r.ttl
		}
	}
	return 0
}
func (c *localConfig) attach(doc *remoteDoc) {
	c.remote = nil
	c.apiIndex = nil
	if doc != nil {
		c.remote = doc.Rules
		c.apiIndex = newSelectorIndex(len(doc.Rules), func(i int) *retentionFilter { return &doc.Rules[i].compiled })
	}
	c.minTTL = 0
	// Keep earlier selectors because they can mask a later TTL under
	// first-match semantics. Selectors after the last TTL cannot change expiry.
	var key strings.Builder
	prefix := 0
	for _, rules := range [][]remoteRule{c.remote, c.Rules} {
		for i := range rules {
			r := &rules[i]
			if r.ttl > 0 && (c.minTTL == 0 || r.ttl < c.minTTL) {
				c.minTTL = r.ttl
			}
			fmt.Fprintf(&key, "%q:%d;", r.Match, r.ttl)
			if r.ttl > 0 {
				prefix = key.Len()
			}
		}
	}
	// Accept existing R7 checks when the complete prior rule set matches.
	c.priorExpiryKey = hashText(key.String())[:16]
	c.expiryKey = "ttl1-" + hashText(key.String()[:prefix])[:32]
}
func (m *policyManager) fetch(ctx context.Context, timeout int) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, m.endpoint, nil)
	if err != nil {
		return nil, fmt.Errorf("cannot build API request")
	}
	req.Header.Set("Accept", "application/json")
	client := http.Client{Timeout: time.Duration(timeout) * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	res, err := client.Do(req)
	if err != nil {
		if ue, ok := err.(*url.Error); ok {
			err = ue.Err
		}
		return nil, fmt.Errorf("GET failed: %w", err)
	}
	defer res.Body.Close()
	if res.StatusCode != 200 {
		return nil, fmt.Errorf("HTTP %d", res.StatusCode)
	}
	return io.ReadAll(io.LimitReader(res.Body, maxDocument+1))
}
func (m *policyManager) restore() {
	b, e := os.ReadFile(m.cache)
	if os.IsNotExist(e) {
		return
	}
	var v cacheEntry
	if e != nil || json.Unmarshal(b, &v) != nil || v.Source != hashText(m.endpoint) || v.Checksum != hashText(string(v.Document)) {
		logger.Warnf("ignoring unreadable, mismatched or damaged monitoring cache")
		return
	}
	doc, err := parseRemote(v.Document)
	if err != nil {
		logger.Warnf("ignoring invalid monitoring cache: %s", err)
		return
	}
	m.previous = doc
	m.lastOK = time.Unix(v.Timestamp, 0)
	m.cacheInfo, _ = os.Stat(m.cache)
	lastSuccess.Set(uint64(v.Timestamp))
}
func (m *policyManager) save(doc *remoteDoc) error {
	b, e := json.Marshal(doc)
	if e != nil {
		return e
	}
	v := cacheEntry{hashText(m.endpoint), time.Now().Unix(), b, hashText(string(b))}
	body, e := json.Marshal(v)
	if e != nil {
		return e
	}
	dir := filepath.Dir(m.cache)
	if e = os.MkdirAll(dir, 0700); e != nil {
		return e
	}
	f, e := os.CreateTemp(dir, ".rules-*")
	if e != nil {
		return e
	}
	defer os.Remove(f.Name())
	if _, e = f.Write(body); e == nil {
		e = f.Sync()
	}
	if err := f.Close(); e == nil {
		e = err
	}
	if e != nil {
		return e
	}
	if e = os.Rename(f.Name(), m.cache); e != nil {
		return e
	}
	fd, e := os.Open(dir)
	if e != nil {
		return e
	}
	defer fd.Close()
	return fd.Sync()
}

type ReloadResult struct {
	Source   string `json:"source"`
	Changed  bool   `json:"changed"`
	Rules    int    `json:"api_rules"`
	Degraded bool   `json:"degraded"`
}

func sameRemote(a, b *remoteDoc) bool {
	if a.Version != b.Version || len(a.Rules) != len(b.Rules) {
		return false
	}
	for i := range a.Rules {
		x, y := &a.Rules[i], &b.Rules[i]
		if x.Name != y.Name || x.Match != y.Match || x.Primary != y.Primary || x.Retention != y.Retention ||
			(x.Enabled == nil) != (y.Enabled == nil) || x.Enabled != nil && *x.Enabled != *y.Enabled {
			return false
		}
	}
	return true
}

// A successful poll refreshes the live timestamp. Write only on change or
// when another process has removed or modified the persisted document.
func (m *policyManager) cacheIntact() bool {
	if m.cacheInfo == nil {
		return false
	}
	info, err := os.Stat(m.cache)
	return err == nil && os.SameFile(info, m.cacheInfo) && info.Size() == m.cacheInfo.Size() && info.ModTime().Equal(m.cacheInfo.ModTime())
}

func (m *policyManager) reload(ctx context.Context, publish func(func()), job bool) (result ReloadResult, err error) {
	if !m.mu.TryLock() {
		return result, fmt.Errorf("reload already running")
	}
	defer m.mu.Unlock()
	defer func() {
		if err != nil {
			reloadErrors.Inc()
			logger.Errorf("downsampling reload rejected: %s", err)
		}
	}()
	if m.path == "" {
		return result, fmt.Errorf("local downsampling config not enabled")
	}
	c, yamlHash, e := readPolicy(m.path, m.local, m.yamlHash)
	if e != nil {
		return result, e
	}
	localChanged := c != m.local
	result.Source = "yaml"
	var active *remoteDoc
	if m.endpoint != "" {
		if job && (!c.API.Before || time.Since(m.lastOK) < 30*time.Second && apiUp.Get() == 1 && (c.API.Age == 0 || time.Now().Unix()-m.lastOK.Unix() <= c.API.Age)) {
			active = m.applied
		} else {
			body, fetchErr := m.fetch(ctx, c.API.Timeout)
			next := m.previous
			var wireHash [32]byte
			if fetchErr == nil {
				wireHash = sha256.Sum256(body)
				if next == nil || wireHash != m.wireHash {
					next, fetchErr = parseRemote(body)
					if fetchErr == nil && m.previous != nil {
						// Key order and whitespace may vary across polls.
						if sameRemote(m.previous, next) {
							next = m.previous
						}
					}
				}
			}
			if fetchErr == nil {
				if c.API.Persist && (next != m.previous || !m.cacheIntact() || c.API.Age > 0) {
					if e = m.save(next); e != nil {
						return result, fmt.Errorf("persist monitoring rules: %w", e)
					}
					m.cacheInfo, _ = os.Stat(m.cache)
				}
				m.previous = next
				m.lastOK = time.Now()
				active = next
				m.wireHash = wireHash
				apiUp.Set(1)
				lastSuccess.Set(uint64(time.Now().Unix()))
				result.Source = "api"
				cacheActive.Set(0)
			} else {
				apiErrors.Inc()
				apiUp.Set(0)
				result.Degraded = true
				cacheActive.Set(0)
				if c.API.Cache && m.previous != nil && (c.API.Age == 0 || time.Now().Unix()-m.lastOK.Unix() <= c.API.Age) {
					active = m.previous
					result.Source = "cache"
					cacheActive.Set(1)
				}
				logger.Warnf("downsampling API unavailable or invalid: %s; using %s", fetchErr, result.Source)
			}
		}
	}
	if active != nil {
		result.Rules = len(active.Rules)
	}
	if localChanged || active != m.applied {
		if !localChanged {
			// Share immutable compiled YAML selectors, but never mutate a live policy.
			next := *c
			next.changed = make(chan struct{})
			c = &next
		}
		c.attach(active)
		publish(func() {
			if prev := live.Swap(c); prev != nil && prev.changed != nil {
				close(prev.changed)
			}
		})
		m.local = c
		m.yamlHash = yamlHash
		m.applied = active
		result.Changed = true
		activeRules.Set(uint64(len(c.Rules) + len(c.remote)))
		logger.Infof("downsampling active: source=%s api_rules=%d yaml_rules=%d", result.Source, result.Rules, len(c.Rules))
	}
	reloads.Inc()
	return result, nil
}
func startLocalPolicy(root string) {
	if admin == nil {
		return
	}
	manager.cache = filepath.Join(root, "adminstalk", "downsampling-cache.json")
	if manager.endpoint != "" && manager.local.API.Persist {
		manager.restore()
	}
	res, err := manager.reload(context.Background(), func(f func()) { f() }, false)
	if err != nil {
		logger.Fatalf("cannot initialize downsampling: %s", err)
	}
	if !res.Changed {
		activeRules.Set(uint64(len(manager.local.Rules)))
		logger.Infof("downsampling active: source=yaml api_rules=0 yaml_rules=%d", len(manager.local.Rules))
	}
}
func ReloadLocal(ctx context.Context, guard func(func())) (ReloadResult, error) {
	return manager.reload(ctx, guard, false)
}
func PollLocal(guard func(func())) func() {
	if admin == nil {
		return func() {}
	}
	manager.guard.Store(&guard)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			c := currentLocal()
			timer := time.NewTimer(time.Duration(c.API.Interval) * time.Second)
			select {
			case <-ctx.Done():
				timer.Stop()
				return
			case <-c.changed:
				timer.Stop()
			case <-timer.C:
				_, _ = manager.reload(ctx, guard, false)
			}
		}
	}()
	return func() { cancel(); <-done }
}

// Called before taking any partition references or merge locks.
func refreshForJob() bool {
	guard := manager.guard.Load()
	if guard == nil {
		return false
	}
	_, err := manager.reload(context.Background(), *guard, true)
	c := currentLocal()
	return err == nil && c.active() && c.Maintenance.Enabled
}
