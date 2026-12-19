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
	timer            *time.Timer
	nameBuf          []byte
	mn               MetricName
	deleted          uint64
	preserveCentered bool
	preserve         int
	c                *localConfig
	pt               *partition
	stage            int
	start            time.Time
	read, written    uint64
	id               TSID
	fold             localFold
	buf              []int64
	out              Block
	err              error
}

func (j *localJob) pace(b *Block, w *blockStreamWriter, stop <-chan struct{}) error {
	return j.charge(uint64(b.bh.TimestampsBlockSize+b.bh.ValuesBlockSize)+64, w.timestampsBlockOffset+w.valuesBlockOffset+w.indexBlockOffset, stop)
}
func (j *localJob) charge(read, n uint64, stop <-chan struct{}) error {
	if j.err != nil {
		return j.err
	}
	if localYield.Load() > 0 || needStop(stop) {
		return errForciblyStopped
	}
	j.read += read
	elapsed := time.Since(j.start)
	if elapsed < 2*time.Millisecond && j.read < 64<<10 && n-j.written < 64<<10 {
		return nil
	}
	localRead.AddInt64(int64(j.read))
	localWrite.AddInt64(int64(n - j.written))
	m := j.c.Maintenance
	target := max(elapsed*100/time.Duration(m.Work), time.Duration(j.read)*time.Second/time.Duration(m.Read<<20), time.Duration(n-j.written)*time.Second/time.Duration(m.Write<<20))
	if delay := target - elapsed; delay > 0 {
		if j.timer == nil {
			j.timer = time.NewTimer(delay)
		} else {
			j.timer.Reset(delay)
		}
		select {
		case <-stop:
			j.timer.Stop()
			return errForciblyStopped
		case <-j.timer.C:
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
	data, ok := pt.idb.searchMetricName(j.nameBuf[:0], date, id, false)
	if !ok {
		legacy := pt.s.getLegacyIndexDBs()
		defer pt.s.putLegacyIndexDBs(legacy)
		ms := metricNameSearch{storage: pt.s, legacyIDBs: legacy}
		data, ok = ms.search(j.nameBuf[:0], date, id)
	}
	if !ok {
		return "", fmt.Errorf("cannot classify metric ID %d", id)
	}
	j.nameBuf = data
	if err := j.mn.Unmarshal(data); err != nil {
		return "", err
	}
	if j.stage == 0 {
		return "", nil
	}
	return j.c.method(&j.mn), nil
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
		t := b.timestamps[i]
		stage := j.stage
		if j.fold.mode == "avg" && stage > 0 {
			// Keep the entire cross-month window in its original partitions.
			// LocalResult joins both halves before computing the centered mean.
			half := j.c.tiers[1].Interval / 2
			if t < j.pt.tr.MinTimestamp+half || t > j.pt.tr.MaxTimestamp-half {
				stage = 0
			}
		}
		j.fold.push(t, decimal.ToFloat(b.values[i], b.bh.Scale), stage)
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
		if localYield.Load() != 0 || !refreshForJob() {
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
func (c *localConfig) shortDue(pw *partWrapper, now int64) bool {
	if c.minTTL == 0 {
		return false
	}
	h := &pw.p.ph
	due := h.LocalNextExpiry
	if check := pw.localCheck; check != nil && check.Policy == c.expiryKey {
		due = check.Next
	} else if !h.LocalChecked || (h.LocalPolicy != c.expiryKey && h.LocalPolicy != c.priorExpiryKey) {
		expiry := h.MinTimestamp + c.minTTL
		if due == 0 || due > expiry {
			due = expiry
		}
	}
	return due > 0 && due <= now && c.stage(h.MaxTimestamp, now) <= h.LocalStage
}

// A group cannot be older than any of its members. Only copy and
// sort the partition if a part could advance to the next tier.
func (pt *partition) localGroups(dst []*partWrapper, c *localConfig, now int64) []*partWrapper {
	for _, parts := range [][]*partWrapper{pt.smallParts, pt.bigParts} {
		for _, pw := range parts {
			if c.stage(pw.p.ph.MaxTimestamp, now) > pw.p.ph.LocalStage {
				all := append(append(dst[:0], pt.smallParts...), pt.bigParts...)
				sort.Slice(all, func(i, k int) bool { return all[i].p.ph.MinTimestamp < all[k].p.ph.MinTimestamp })
				return all
			}
		}
	}
	return dst[:0]
}

func (c *localConfig) nextGroup(all []*partWrapper, now int64) ([]*partWrapper, int) {
	width := c.tiers[1].Interval
	end := all[0].p.ph.MaxTimestamp
	i := 1
	for i < len(all) && (all[i].p.ph.MinTimestamp/width <= end/width || center(all[i].p.ph.MinTimestamp, width) <= center(end, width)) {
		end = max(end, all[i].p.ph.MaxTimestamp)
		i++
	}
	group := all[:i:i]
	if stage := c.stage(end, now); stage > 0 {
		for _, pw := range group {
			if pw.p.ph.LocalStage < stage {
				return group, stage
			}
		}
	}
	return group, 0
}
func (pt *partition) reserveLocal(now int64, shortOnly bool, c *localConfig) ([]*partWrapper, int) {
	pt.partsLock.Lock()
	defer pt.partsLock.Unlock()
	if hasActiveMerges(pt.smallParts) || hasActiveMerges(pt.bigParts) {
		return nil, 0
	}
	if shortOnly {
		for _, parts := range [][]*partWrapper{pt.smallParts, pt.bigParts} {
			for _, pw := range parts {
				if c.shortDue(pw, now) {
					pw.isInMerge = true
					return []*partWrapper{pw}, 0
				}
			}
		}
		return nil, 0
	}
	all := pt.localGroups(nil, c, now)
	for len(all) > 0 {
		group, stage := c.nextGroup(all, now)
		if stage > 0 {
			for _, pw := range group {
				pw.isInMerge = true
			}
			return group, stage
		}
		all = all[len(group):]
	}
	return nil, 0
}

var pendingJobs = metrics.NewCounter("vm_local_maintenance_pending_jobs")
var pendingBytes = metrics.NewCounter("vm_local_maintenance_pending_bytes")
var pendingMonths = metrics.NewCounter("vm_local_maintenance_pending_partitions")
var progress = metrics.NewCounter("vm_local_maintenance_progress_percent")

func (tb *table) refreshBacklog() uint64 {
	c := currentLocal()
	if !c.active() || !c.Maintenance.Enabled {
		pendingJobs.Set(0)
		pendingBytes.Set(0)
		pendingMonths.Set(0)
		progress.Set(100)
		return 0
	}
	refs := tb.GetAllPartitions(nil)
	defer tb.PutPartitions(refs)
	now := time.Now().UnixMilli()
	var jobs, size, months uint64
	var scratch []*partWrapper
	for _, r := range refs {
		pt := r.pt
		pt.partsLock.Lock()
		before := jobs
		scratch = pt.localGroups(scratch, c, now)
		countExpiry := func(parts []*partWrapper) {
			for _, pw := range parts {
				if c.shortDue(pw, now) {
					jobs++
					size += pw.p.size
				}
			}
		}
		if len(scratch) == 0 {
			countExpiry(pt.smallParts)
			countExpiry(pt.bigParts)
		}
		for all := scratch; len(all) > 0; {
			group, stage := c.nextGroup(all, now)
			if stage > 0 {
				jobs++
				for _, pw := range group {
					size += pw.p.size
				}
			} else {
				countExpiry(group)
			}
			all = all[len(group):]
		}
		if jobs > before {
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
	if !c.active() || !c.Maintenance.Enabled || pt.s.isReadOnly.Load() {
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
		j.preserveCentered = pws[0].p.ph.LocalCentered
	}
	var err error
	if stage == 0 {
		var rewrite bool
		rewrite, err = j.checkExpiry(pws[0], stop)
		if err != nil || !rewrite {
			pt.releasePartsToMerge(pws)
			if err == nil {
				localSkipped.Inc()
				localDone.Inc()
				logger.Infof("local maintenance partition=%s stage=0 skipped rewrite: no expired samples", pt.name)
				return true
			}
		}
	}
	if err == nil {
		err = pt.mergeLocal(pws, stop, true, false, nil, j)
	}
	if err != nil {
		if !needStop(stop) && localYield.Load() == 0 {
			localFailures.Inc()
			logger.Warnf("local maintenance deferred on %s: %s", pt.name, err)
		}
	} else {
		localDeleted.AddInt64(int64(j.deleted))
		localDone.Inc()
	}
	return true
}

// Disk merges still resolve each deadline to persist the next expiry.
func (c *localConfig) recentParts(bsrs []*blockStreamReader, now int64) bool {
	if c.minTTL == 0 {
		return true
	}
	for _, bsr := range bsrs {
		if bsr.ph.MinTimestamp < now-c.minTTL {
			return false
		}
	}
	return true
}
