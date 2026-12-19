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
	interval              time.Duration
	previous              *remoteDoc
	digest                [32]byte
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
	m.interval = 15 * time.Minute
	if s := os.Getenv("VM_RULES_INTERVAL"); s != "" {
		d, e := time.ParseDuration(s)
		if e != nil || d < time.Minute || d > 24*time.Hour {
			return fmt.Errorf("VM_RULES_INTERVAL must be between 1m and 24h")
		}
		m.interval = d
	}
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
	return &doc, nil
}

func (c *localConfig) remoteMatch(mn *MetricName) *remoteRule {
	var hit *remoteRule
	for i := range c.remote {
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
func (c *localConfig) ttl(mn *MetricName) int64 {
	if r := c.remoteMatch(mn); r != nil {
		return r.ttl
	}
	var ttl int64
	for _, f := range c.short {
		if (ttl == 0 || f.retentionMs < ttl) && f.matchMetricName(mn) {
			ttl = f.retentionMs
		}
	}
	return ttl
}
func (c *localConfig) attach(doc *remoteDoc) {
	if doc != nil {
		c.remote = doc.Rules
	}
	c.minTTL = 0
	for _, f := range c.short {
		if c.minTTL == 0 || f.retentionMs < c.minTTL {
			c.minTTL = f.retentionMs
		}
	}
	hasTTL := false
	var key strings.Builder
	for _, f := range c.Expire {
		fmt.Fprintf(&key, "%q;", f)
	}
	for i := range c.remote {
		r := &c.remote[i]
		if r.ttl > 0 {
			hasTTL = true
		}
		if r.ttl > 0 && (c.minTTL == 0 || r.ttl < c.minTTL) {
			c.minTTL = r.ttl
		}
		// A selector without a TTL can affect conflict resolution.
		fmt.Fprintf(&key, "%q:%d;", r.Match, r.ttl)
	}
	if !hasTTL && len(c.Expire) == 1 && c.Expire[0] == `{__name__=~"conntrack.*|device_nf_conntrack(_.*)?|monitor_ruby_gc_.*"}:7d` {
		c.expiryKey = ""
		return
	}
	if !hasTTL {
		key.Reset()
		fmt.Fprintf(&key, "%q", c.Expire)
	}
	c.expiryKey = hashText(key.String())[:16]
}
func (m *policyManager) fetch(ctx context.Context) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, m.endpoint, nil)
	if err != nil {
		return nil, fmt.Errorf("cannot build API request")
	}
	req.Header.Set("Accept", "application/json")
	client := http.Client{Timeout: 10 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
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

func (m *policyManager) reload(ctx context.Context, publish func(func())) (result ReloadResult, err error) {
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
	data, e := os.ReadFile(m.path)
	if e != nil {
		return result, e
	}
	c, e := parseLocal(data)
	if e != nil {
		return result, e
	}
	result.Source = "yaml"
	if m.endpoint != "" {
		body, fetchErr := m.fetch(ctx)
		var next *remoteDoc
		if fetchErr == nil {
			next, fetchErr = parseRemote(body)
		}
		if fetchErr == nil {
			if e = m.save(next); e != nil {
				return result, fmt.Errorf("persist monitoring rules: %w", e)
			}
			m.previous = next
			apiUp.Set(1)
			lastSuccess.Set(uint64(time.Now().Unix()))
			result.Source = "api"
			cacheActive.Set(0)
		} else {
			apiErrors.Inc()
			apiUp.Set(0)
			result.Degraded = true
			if m.previous != nil {
				result.Source = "cache"
				cacheActive.Set(1)
			}
			logger.Warnf("downsampling API unavailable or invalid: %s; using %s", fetchErr, result.Source)
		}
		c.attach(m.previous)
	}
	result.Rules = len(c.remote)
	b, _ := json.Marshal(m.previous)
	digest := sha256.Sum256(append(data, b...))
	if digest != m.digest {
		publish(func() {
			if prev := live.Swap(c); prev != nil && prev.changed != nil {
				close(prev.changed)
			}
		})
		m.digest = digest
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
	if manager.endpoint != "" {
		manager.restore()
	}
	if _, err := manager.reload(context.Background(), func(f func()) { f() }); err != nil {
		logger.Fatalf("cannot initialize downsampling: %s", err)
	}
}
func ReloadLocal(ctx context.Context, guard func(func())) (ReloadResult, error) {
	return manager.reload(ctx, guard)
}
func PollLocal(guard func(func())) func() {
	if admin == nil {
		return func() {}
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		t := time.NewTicker(manager.interval)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				_, _ = manager.reload(ctx, guard)
			}
		}
	}()
	return func() { cancel(); <-done }
}
