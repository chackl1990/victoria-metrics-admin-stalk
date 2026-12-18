// Local single-node extension for vm-local r4.
package storage

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"github.com/VictoriaMetrics/VictoriaMetrics/lib/fs"
	"github.com/VictoriaMetrics/VictoriaMetrics/lib/fs/fsutil"
	"github.com/VictoriaMetrics/VictoriaMetrics/lib/logger"
	"github.com/VictoriaMetrics/VictoriaMetrics/lib/querytracer"
	"os"
	"path/filepath"
	"time"
)

type rangeDeletion struct {
	tr      TimeRange
	staged  *partWrapper
	kind    partType
	changed uint64
	targets []TSID
	ids     map[uint64]bool // true when at least one sample was removed
}

func (d *rangeDeletion) filter(b *Block, removed *uint64) (bool, error) {
	id := b.bh.TSID.MetricID
	if _, ok := d.ids[id]; !ok || b.bh.MinTimestamp > d.tr.MaxTimestamp || b.bh.MaxTimestamp < d.tr.MinTimestamp {
		return false, nil
	}
	if b.bh.MinTimestamp >= d.tr.MinTimestamp && b.bh.MaxTimestamp <= d.tr.MaxTimestamp {
		*removed += uint64(b.bh.RowsCount)
		d.changed++
		d.ids[id] = true
		return true, nil
	}
	if err := b.UnmarshalData(); err != nil {
		return false, err
	}
	n := 0
	for i, t := range b.timestamps {
		if t >= d.tr.MinTimestamp && t <= d.tr.MaxTimestamp {
			continue
		}
		b.timestamps[n] = t
		b.values[n] = b.values[i]
		n++
	}
	if n < len(b.timestamps) {
		d.changed++
		d.ids[id] = true
		*removed += uint64(len(b.timestamps) - n)
	}
	if n == 0 {
		return true, nil
	}
	b.timestamps = b.timestamps[:n]
	b.values = b.values[:n]
	b.bh.RowsCount = uint32(n)
	b.fixupTimestamps()
	return false, nil
}

type deletePart struct {
	old, next *partWrapper
	kind      partType
}
type deletePartition struct {
	pt                 *partition
	reserved           []*partWrapper
	changes            []deletePart
	memory, small, big []*partWrapper
}
type deleteJournalEntry struct {
	Month string
	Parts partNamesJSON
}
type deleteJournal struct {
	Entries []deleteJournalEntry
	Sum     [32]byte
}

const deleteJournalName = "vm-local-range-commit-v1.json"

// DeleteSamplesInRange takes a snapshot of existing samples. Later AddRows
// batches, including backfills inside the window, are deliberately excluded.
func (s *Storage) DeleteSamplesInRange(ctx context.Context, qt *querytracer.Tracer, tfss []*TagFilters, tr TimeRange, maxMetrics int, guard func() func()) (int, error) {
	return s.deleteWindowTxn(ctx, qt, tfss, tr, maxMetrics, guard, nil)
}
func (s *Storage) deleteWindowTxn(ctx context.Context, qt *querytracer.Tracer, tfss []*TagFilters, tr TimeRange, maxMetrics int, guard func() func(), hook func(string)) (int, error) {
	if tr.MinTimestamp < 0 || tr.MaxTimestamp < tr.MinTimestamp || len(tfss) == 0 {
		return 0, fmt.Errorf("invalid sample deletion")
	}
	if fsutil.IsFsyncDisabled() {
		return 0, fmt.Errorf("transactional deletion requires fsync")
	}
	localYield.Add(1)
	defer localYield.Add(-1)
	if !s.deleteMu.TryLock() {
		return 0, fmt.Errorf("another deletion or snapshot is active; retry")
	}
	defer s.deleteMu.Unlock()
	if s.IsReadOnly() {
		return 0, fmt.Errorf("read-only storage")
	}
	var refs []*partitionWrapper
	var plans []*deletePartition
	d := &rangeDeletion{tr: tr}
	committed := false
	defer func() {
		for _, p := range plans {
			p.pt.releasePartsToMerge(p.reserved)
			for _, c := range p.changes {
				drop := c.next
				if committed {
					drop = c.old
				}
				if drop != nil {
					drop.mustDrop.Store(true)
					drop.decRef()
				}
			}
		}
		s.tb.PutPartitions(refs)
	}()
	// Capture excludes complete insertion batches, never individual rows.
	err := func() error {
		s.captureMu.Lock()
		defer s.captureMu.Unlock()
		if err := ctx.Err(); err != nil {
			return err
		}
		s.DebugFlush()
		pending := s.tb.GetPartitions(tr)
		for _, p := range pending {
			p.pt.idb.tb.PublishIndexChanges()
		}
		s.tb.PutPartitions(pending)
		tsids, err := s.SearchTSIDs(ctx, qt, tfss, tr, maxMetrics)
		if err != nil {
			return err
		}
		if len(tsids) == 0 {
			return nil
		}
		if maxMetrics > 0 && len(tsids) > maxMetrics {
			return fmt.Errorf("too many series")
		}
		d.targets = tsids
		d.ids = make(map[uint64]bool, len(tsids))
		for _, t := range tsids {
			d.ids[t.MetricID] = false
		}
		refs = s.tb.GetPartitions(tr)
		for _, pw := range refs {
			pt := pw.pt
			p := &deletePartition{pt: pt}
			plans = append(plans, p)
			for {
				if err := ctx.Err(); err != nil {
					return err
				}
				pt.partsLock.Lock()
				busy := hasActiveMerges(pt.inmemoryParts) || hasActiveMerges(pt.smallParts) || hasActiveMerges(pt.bigParts)
				if !busy {
					for _, list := range [][]*partWrapper{pt.inmemoryParts, pt.smallParts, pt.bigParts} {
						for _, src := range list {
							if src.p.ph.MaxTimestamp < tr.MinTimestamp || src.p.ph.MinTimestamp > tr.MaxTimestamp {
								continue
							}
							src.isInMerge = true
							p.reserved = append(p.reserved, src)
						}
					}
				}
				pt.partsLock.Unlock()
				if !busy {
					break
				}
				select {
				case <-ctx.Done():
					return ctx.Err()
				case <-time.After(25 * time.Millisecond):
				}
			}
		}
		return nil
	}()
	if err != nil {
		return 0, err
	}
	if len(plans) == 0 {
		return 0, nil
	}
	if hook != nil {
		hook("captured")
	}
	for _, p := range plans {
		for _, pw := range p.reserved {
			if err := ctx.Err(); err != nil {
				return 0, err
			}
			// Read index headers and, for boundary blocks, timestamps first.
			// Do not rewrite an unrelated part just because its month overlaps.
			hit, err := d.partMatches(ctx, pw.p)
			if err != nil {
				return 0, err
			}
			if !hit {
				continue
			}
			if s.IsReadOnly() || pw.p.size+64*1024*1024 > fs.MustGetFreeSpace(p.pt.bigPartsPath) {
				return 0, fmt.Errorf("insufficient free space or read-only partition %q", p.pt.name)
			}
			select {
			case <-ctx.Done():
				return 0, ctx.Err()
			case bigPartsConcurrencyCh <- struct{}{}:
			}
			before := d.changed
			d.staged = nil
			err = p.pt.mergeWithDeletion([]*partWrapper{pw}, nil, true, true, d)
			<-bigPartsConcurrencyCh
			if err != nil {
				return 0, err
			}
			if before == d.changed {
				if d.staged != nil {
					d.staged.mustDrop.Store(true)
					d.staged.decRef()
				}
				continue
			}
			p.changes = append(p.changes, deletePart{pw, d.staged, d.kind})
		}
		if len(p.changes) > 0 {
			p.pt.idb.tb.FlushDeleteIndex()
		}
		if hook != nil {
			hook("staged")
		}
	}
	if d.changed == 0 {
		return 0, nil
	}
	if guard != nil {
		release := guard()
		defer release()
	}
	s.publishMu.Lock()
	defer s.publishMu.Unlock()
	var entries []deleteJournalEntry
	for _, p := range plans {
		if len(p.changes) == 0 {
			continue
		}
		pt := p.pt
		pt.partsLock.Lock()
		defer pt.partsLock.Unlock()
		replaced := make(map[*partWrapper]bool)
		for _, c := range p.changes {
			replaced[c.old] = true
		}
		keep := func(src []*partWrapper) []*partWrapper {
			var a []*partWrapper
			for _, pw := range src {
				if !replaced[pw] {
					a = append(a, pw)
				} else {
					delete(replaced, pw)
				}
			}
			return a
		}
		p.memory = keep(pt.inmemoryParts)
		p.small = keep(pt.smallParts)
		p.big = keep(pt.bigParts)
		if len(replaced) != 0 {
			return 0, fmt.Errorf("source changed during preparation")
		}
		for _, c := range p.changes {
			if c.next == nil {
				continue
			}
			if c.kind == partBig {
				p.big = append(p.big, c.next)
			} else {
				p.small = append(p.small, c.next)
			}
		}
		entries = append(entries, deleteJournalEntry{pt.name, partNamesJSON{Small: getPartNames(p.small), Big: getPartNames(p.big)}})
	}
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	if s.IsReadOnly() {
		return 0, fmt.Errorf("storage became read-only")
	}
	// The durable rename is the point of no return. A fatal disk error from
	// here must stop the process, never return to service with mixed manifests.
	func() {
		defer func() {
			if v := recover(); v != nil {
				fmt.Fprintf(os.Stderr, "range commit interrupted: %v; restart for recovery\n", v)
				os.Exit(70)
			}
		}()
		payload, _ := json.Marshal(entries)
		body, _ := json.Marshal(deleteJournal{entries, sha256.Sum256(payload)})
		fs.MustWriteAtomic(filepath.Join(s.path, deleteJournalName), body, false)
		if hook != nil {
			hook("committed")
		}
		mustInstallRangeDelete(s.path, entries, hook)
		for _, p := range plans {
			if len(p.changes) == 0 {
				continue
			}
			p.pt.inmemoryParts, p.pt.smallParts, p.pt.bigParts = p.memory, p.small, p.big
		}
		committed = true
	}()
	count := 0
	for _, v := range d.ids {
		if v {
			count++
		}
	}
	return count, nil
}

// Reapply the complete decision before normal startup prunes unreferenced parts.
func mustRecoverRangeDelete(root string) {
	data, err := os.ReadFile(filepath.Join(root, deleteJournalName))
	if os.IsNotExist(err) {
		return
	}
	if err != nil {
		logger.Panicf("cannot read range deletion journal: %s", err)
	}
	var j deleteJournal
	if err = json.Unmarshal(data, &j); err != nil || len(j.Entries) == 0 {
		logger.Panicf("invalid range deletion journal: %v", err)
	}
	raw, _ := json.Marshal(j.Entries)
	if sha256.Sum256(raw) != j.Sum || fsutil.IsFsyncDisabled() {
		logger.Panicf("range recovery: checksum mismatch or fsync disabled")
	}
	for _, e := range j.Entries {
		var tr TimeRange
		if tr.fromPartitionName(e.Month) != nil {
			logger.Panicf("invalid month in range journal")
		}
		for dir, names := range map[string][]string{smallDirname: e.Parts.Small, bigDirname: e.Parts.Big} {
			for _, name := range names {
				if name == "" || name == "." || name == ".." || name != filepath.Base(name) || !fs.IsPathExist(filepath.Join(root, dataDirname, dir, e.Month, name)) {
					logger.Panicf("missing or invalid part in range journal: %q", name)
				}
			}
		}
	}
	logger.Infof("recovering committed range deletion for %d partitions", len(j.Entries))
	mustInstallRangeDelete(root, j.Entries, nil)
}
func mustInstallRangeDelete(root string, entries []deleteJournalEntry, hook func(string)) {
	for _, e := range entries {
		raw, _ := json.Marshal(e.Parts)
		fs.MustWriteAtomic(filepath.Join(root, dataDirname, smallDirname, e.Month, partsFilename), raw, true)
		if hook != nil {
			hook("installed")
		}
	}
	fs.MustRemovePath(filepath.Join(root, deleteJournalName))
	fs.MustSyncPath(root)
}

type deleteGuardKey struct{}

// WithDeleteGuard transports the local request barrier without changing the query wire format.
func WithDeleteGuard(ctx context.Context, guard func() func()) context.Context {
	return context.WithValue(ctx, deleteGuardKey{}, guard)
}
func DeleteGuard(ctx context.Context) func() func() {
	g, _ := ctx.Value(deleteGuardKey{}).(func() func())
	return g
}

// partMatches is called with the source reserved against background merges.
func (d *rangeDeletion) partMatches(ctx context.Context, p *part) (bool, error) {
	var ps partSearch
	ps.Init(p, d.targets, d.tr)
	var b Block
	for ps.NextBlock() {
		if err := ctx.Err(); err != nil {
			return false, err
		}
		bh := ps.BlockRef.bh
		if d.tr.contains(bh.MinTimestamp) || d.tr.contains(bh.MaxTimestamp) {
			return true, nil
		}
		ps.BlockRef.MustReadBlock(&b)
		if err := b.UnmarshalData(); err != nil {
			return false, err
		}
		for _, ts := range b.timestamps {
			if d.tr.contains(ts) {
				return true, nil
			}
		}
	}
	return false, ps.Error()
}
