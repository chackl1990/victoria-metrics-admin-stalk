package storage

import (
	"fmt"
	"sort"
	"sync/atomic"
	"time"

	"github.com/VictoriaMetrics/VictoriaMetrics/lib/decimal"
	"github.com/VictoriaMetrics/VictoriaMetrics/lib/fs"
	"github.com/VictoriaMetrics/VictoriaMetrics/lib/logger"
	"github.com/VictoriaMetrics/metrics"
)

var localDone = metrics.NewCounter("vm_local_maintenance_jobs_total")
var localRead = metrics.NewCounter("vm_local_maintenance_input_bytes_total")
var localWrite = metrics.NewCounter("vm_local_maintenance_output_bytes_total")
var localFailures = metrics.NewCounter("vm_local_maintenance_errors_total")
var localBusy atomic.Bool
var localYield atomic.Int64
var _ = metrics.NewGauge("vm_local_maintenance_active", func() float64 {
	if localBusy.Load() {
		return 1
	}
	return 0
})

// A single cooperative worker. Charge actual compressed block sizes and
// elapsed work time, without changing the priority of request goroutines.
type localJob struct {
	preserve      int
	c             *localConfig
	pt            *partition
	stage         int
	start         time.Time
	read, written uint64
	id            TSID
	fold          localFold
	buf           []int64
	out           Block
	err           error
}

func (j *localJob) pace(b *Block, w *blockStreamWriter, stop <-chan struct{}) error {
	if j.err != nil {
		return j.err
	}
	if localYield.Load() > 0 {
		return errForciblyStopped
	}
	j.read += uint64(b.bh.TimestampsBlockSize+b.bh.ValuesBlockSize) + 64
	n := w.timestampsBlockOffset + w.valuesBlockOffset + w.indexBlockOffset
	elapsed := time.Since(j.start)
	if elapsed < 2*time.Millisecond && j.read < 64<<10 && n-j.written < 64<<10 {
		return nil
	}
	localRead.AddInt64(int64(j.read))
	localWrite.AddInt64(int64(n - j.written))
	m := j.c.Maintenance
	target := max(elapsed*100/time.Duration(m.Work), time.Duration(j.read)*time.Second/time.Duration(m.Read<<20), time.Duration(n-j.written)*time.Second/time.Duration(m.Write<<20))
	if delay := target - elapsed; delay > 0 {
		select {
		case <-stop:
			return errForciblyStopped
		case <-time.After(delay):
		}
	}
	j.start = time.Now()
	j.read = 0
	j.written = n
	return nil
}
func (j *localJob) method(id uint64, t int64) (string, error) {
	pt := j.pt
	date := uint64(t / msecPerDay)
	data, ok := pt.idb.searchMetricName(nil, date, id, false)
	if !ok {
		legacy := pt.s.getLegacyIndexDBs()
		defer pt.s.putLegacyIndexDBs(legacy)
		ms := metricNameSearch{storage: pt.s, legacyIDBs: legacy}
		data, ok = ms.search(nil, date, id)
	}
	if !ok {
		return "", fmt.Errorf("cannot classify metric ID %d", id)
	}
	var mn MetricName
	if err := mn.Unmarshal(data); err != nil {
		return "", err
	}
	return j.c.method(&mn), nil
}
func (j *localJob) flush(w *blockStreamWriter, ph *partHeader, final bool) {
	f := &j.fold
	if final {
		f.finish()
	}
	for len(f.ts) >= maxRowsPerBlock || (final && len(f.ts) > 0) {
		n := min(len(f.ts), maxRowsPerBlock)
		var scale int16
		j.buf, scale = decimal.AppendFloatToDecimal(j.buf[:0], f.vs[:n])
		j.out.Init(&j.id, f.ts[:n], j.buf, scale, 64)
		var unused uint64
		w.writeLocalBlock(&j.out, ph, &unused)
		f.ts = f.ts[:copy(f.ts, f.ts[n:])]
		f.vs = f.vs[:copy(f.vs, f.vs[n:])]
	}
}
func (j *localJob) add(w *blockStreamWriter, b *Block, ph *partHeader) {
	if j.err != nil {
		return
	}
	if j.id.MetricID != b.bh.TSID.MetricID || j.fold.c == nil {
		j.flush(w, ph, true)
		j.id = b.bh.TSID
		j.fold.c = j.c
		j.fold.mode, j.err = j.method(j.id.MetricID, b.bh.MinTimestamp)
		if j.err != nil {
			return
		}
	}
	if j.fold.mode == "raw" {
		var unused uint64
		w.writeLocalBlock(b, ph, &unused)
		return
	}
	if j.err = b.UnmarshalData(); j.err != nil {
		return
	}
	for i := b.nextIdx; i < len(b.timestamps); i++ {
		j.fold.push(b.timestamps[i], decimal.ToFloat(b.values[i], b.bh.Scale), j.stage)
	}
	j.flush(w, ph, false)
}

// Keep the start of the wait across reloads. Changing a timing setting takes
// effect immediately without letting frequent API changes postpone a scan.
func (tb *table) waitLocal(idle bool) bool {
	started := time.Now()
	for {
		c := currentLocal()
		seconds := c.Maintenance.Pause
		if idle {
			seconds = c.Maintenance.CheckInterval
		}
		timer := time.NewTimer(time.Duration(seconds)*time.Second - time.Since(started))
		select {
		case <-tb.stopCh:
			timer.Stop()
			return false
		case <-c.changed:
			timer.Stop()
		case <-timer.C:
			return true
		}
	}
}

func (tb *table) localWatcher() {
	// Scan on startup and immediately after each job. An idle scan that finds
	// work can start it directly. Keep the startup grace and busy retry delay.
	afterIdle := false
	for {
		if tb.refreshBacklog() == 0 {
			if !tb.waitLocal(true) {
				return
			}
			afterIdle = true
			continue
		}
		if !afterIdle && !tb.waitLocal(false) {
			return
		}
		afterIdle = false
		if localYield.Load() != 0 {
			continue
		}
		refs := tb.GetAllPartitions(nil)
		sort.Slice(refs, func(i, j int) bool { return refs[i].pt.name < refs[j].pt.name })
		// Give expired short-lived series in recent partitions first chance.
		ran := false
		for _, shortOnly := range []bool{true, false} {
			for _, r := range refs {
				if needStop(tb.stopCh) || localYield.Load() > 0 {
					break
				}
				if r.pt.localStep(tb.stopCh, shortOnly, currentLocal()) {
					ran = true
					break
				}
			}
			if ran {
				break
			}
		}
		tb.PutPartitions(refs)
	}
}
func needStop(ch <-chan struct{}) bool {
	select {
	case <-ch:
		return true
	default:
		return false
	}
}

// Reserve only disk parts. Connected components of overlapping target
// buckets must be merged together, otherwise a bucket can span files.
type localPlan struct {
	parts []*partWrapper
	stage int
}

func (pt *partition) plans(c *localConfig, now int64, shortOnly bool, first bool) []localPlan {
	all := append(append([]*partWrapper{}, pt.smallParts...), pt.bigParts...)
	var plans []localPlan
	if shortOnly {
		for _, pw := range all {
			h := pw.p.ph
			due := h.LocalNextExpiry
			if !h.LocalChecked || h.LocalPolicy != c.expiryKey {
				expiry := h.MinTimestamp + c.minTTL
				if due == 0 || due > expiry {
					due = expiry
				}
			}
			if due > 0 && due <= now && c.stage(h.MaxTimestamp, now) <= h.LocalStage {
				plans = append(plans, localPlan{[]*partWrapper{pw}, 0})
				if first {
					return plans
				}
			}
		}
		return plans
	}
	sort.Slice(all, func(i, k int) bool { return all[i].p.ph.MinTimestamp < all[k].p.ph.MinTimestamp })
	width := c.tiers[1].Interval
	for len(all) > 0 {
		end := all[0].p.ph.MaxTimestamp
		i := 1
		for i < len(all) && all[i].p.ph.MinTimestamp/width <= end/width {
			end = max(end, all[i].p.ph.MaxTimestamp)
			i++
		}
		group := all[:i]
		all = all[i:]
		stage := c.stage(end, now)
		if stage == 0 {
			continue
		}
		for _, pw := range group {
			if pw.p.ph.LocalStage < stage {
				plans = append(plans, localPlan{group, stage})
				if first {
					return plans
				}
				break
			}
		}
	}
	return plans
}
func (pt *partition) reserveLocal(now int64, shortOnly bool, c *localConfig) ([]*partWrapper, int) {
	pt.partsLock.Lock()
	defer pt.partsLock.Unlock()
	if hasActiveMerges(pt.smallParts) || hasActiveMerges(pt.bigParts) {
		return nil, 0
	}
	plans := pt.plans(c, now, shortOnly, true)
	if len(plans) == 0 {
		return nil, 0
	}
	p := plans[0]
	for _, pw := range p.parts {
		pw.isInMerge = true
	}
	return p.parts, p.stage
}

var pendingJobs = metrics.NewCounter("vm_local_maintenance_pending_jobs")
var pendingBytes = metrics.NewCounter("vm_local_maintenance_pending_bytes")
var pendingMonths = metrics.NewCounter("vm_local_maintenance_pending_partitions")
var progress = metrics.NewCounter("vm_local_maintenance_progress_percent")

func (tb *table) refreshBacklog() uint64 {
	refs := tb.GetAllPartitions(nil)
	defer tb.PutPartitions(refs)
	c := currentLocal()
	now := time.Now().UnixMilli()
	var jobs, size, months uint64
	for _, r := range refs {
		pt := r.pt
		pt.partsLock.Lock()
		work := append(pt.plans(c, now, false, false), pt.plans(c, now, true, false)...)
		seen := map[*partWrapper]bool{}
		for _, p := range work {
			if p.stage == 0 && seen[p.parts[0]] {
				continue
			}
			jobs++
			for _, pw := range p.parts {
				if !seen[pw] {
					size += pw.p.size
					seen[pw] = true
				}
			}
		}
		if len(work) > 0 {
			months++
		}
		pt.partsLock.Unlock()
	}
	pendingJobs.Set(jobs)
	pendingBytes.Set(size)
	pendingMonths.Set(months)
	done := localDone.Get()
	if jobs == 0 {
		progress.Set(100)
	} else {
		progress.Set(done * 100 / (done + jobs))
	}
	return jobs
}
func (pt *partition) localStep(stop <-chan struct{}, shortOnly bool, c *localConfig) bool {
	if pt.s.isReadOnly.Load() {
		return false
	}
	pws, stage := pt.reserveLocal(time.Now().UnixMilli(), shortOnly, c)
	if len(pws) == 0 {
		return false
	}
	for _, dir := range []string{pt.smallPartsPath, pt.bigPartsPath} {
		if fs.MustGetFreeSpace(dir) < getPartsSize(pws)*2+fs.MustGetTotalSpace(dir)/100*uint64(c.Maintenance.Reserve) {
			pt.releasePartsToMerge(pws)
			return false
		}
	}
	localBusy.Store(true)
	defer localBusy.Store(false)
	logger.Infof("local maintenance partition=%s stage=%d parts=%d", pt.name, stage, len(pws))
	j := &localJob{c: c, pt: pt, stage: stage, start: time.Now()}
	if stage == 0 {
		j.preserve = pws[0].p.ph.LocalStage
	}
	err := pt.mergeLocal(pws, stop, true, false, nil, j)
	if err != nil {
		if !needStop(stop) && localYield.Load() == 0 {
			localFailures.Inc()
			logger.Warnf("local maintenance deferred on %s: %s", pt.name, err)
		}
	} else {
		localDone.Inc()
	}
	return true
}
