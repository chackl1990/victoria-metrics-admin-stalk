package storage

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/VictoriaMetrics/VictoriaMetrics/lib/bytesutil"
	"github.com/VictoriaMetrics/VictoriaMetrics/lib/encoding"
	"github.com/VictoriaMetrics/metrics"
)

var localSkipped = metrics.NewCounter("vm_local_maintenance_skipped_jobs_total")
var localDeleted = metrics.NewCounter("vm_local_maintenance_deleted_rows_total")
var localIndexRead = metrics.NewCounter("vm_local_maintenance_index_bytes_total")

// Keep the immutable part and its metadata intact, including hard-linked
// snapshots. A missing or invalid hint only causes another index scan.
const checkFile = "local-retention.json"

type retentionCheck struct {
	Policy string
	Next   int64
	Digest string
}

func (r *retentionCheck) digest(p *part) string {
	return hashText(fmt.Sprintf("%s:%d:%d:%d:%d:%d:%d", r.Policy, r.Next, p.ph.MinTimestamp, p.ph.MaxTimestamp, p.ph.RowsCount, p.ph.BlocksCount, p.size))
}
func loadRetentionCheck(p *part) *retentionCheck {
	var r retentionCheck
	data, err := os.ReadFile(filepath.Join(p.path, checkFile))
	if err != nil || json.Unmarshal(data, &r) != nil || r.Next < 0 || r.Digest != r.digest(p) {
		return nil
	}
	return &r
}

func (j *localJob) saveCheck(pw *partWrapper, next int64) error {
	p := pw.p
	r := &retentionCheck{Policy: j.c.expiryKey, Next: next}
	r.Digest = r.digest(p)
	data, err := json.Marshal(r)
	if err != nil {
		return err
	}
	// A temporary sibling avoids exposing partial files to snapshots.
	f, err := os.CreateTemp(filepath.Dir(p.path), ".retention-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if _, err = f.Write(data); err == nil {
		err = f.Sync()
	}
	if e := f.Close(); err == nil {
		err = e
	}
	if err != nil {
		return err
	}
	if err = os.Rename(f.Name(), filepath.Join(p.path, checkFile)); err != nil {
		return err
	}
	dir, err := os.Open(p.path)
	if err != nil {
		return err
	}
	defer dir.Close()
	if err = dir.Sync(); err != nil {
		return err
	}
	j.pt.partsLock.Lock()
	pw.localCheck = r
	j.pt.partsLock.Unlock()
	return nil
}

// Stage zero holds the same exclusive merge reservation for the scan
// and any subsequent rewrite. A block minimum is an actual sample, so
// finding a single expired minimum is sufficient. Never open a writer
// merely to discover whether there is anything to delete.
func (j *localJob) checkExpiry(pw *partWrapper, stop <-chan struct{}) (bool, error) {
	p := pw.p
	now := time.Now().UnixMilli()
	global := now - j.pt.s.retentionMsecs
	deleted := j.pt.idb.getDeletedMetricIDs()
	var compressed, raw []byte
	var headers []blockHeader
	var lastID, rows, blocks uint64
	var ttl, next int64
	defer func() {
		localRead.AddInt64(int64(j.read))
		j.read = 0
	}()
	for i := range p.metaindex {
		if needStop(stop) || localYield.Load() > 0 {
			return false, errForciblyStopped
		}
		mr := &p.metaindex[i]
		compressed = bytesutil.ResizeNoCopyMayOverallocate(compressed, int(mr.IndexBlockSize))
		p.indexFile.MustReadAt(compressed, int64(mr.IndexBlockOffset))
		localIndexRead.AddInt64(int64(len(compressed)))
		var err error
		raw, err = encoding.DecompressZSTD(raw[:0], compressed)
		if err != nil {
			return false, fmt.Errorf("read retention index: %w", err)
		}
		headers, err = unmarshalBlockHeaders(headers[:0], raw, int(mr.BlockHeadersCount))
		if err != nil {
			return false, fmt.Errorf("parse retention index: %w", err)
		}
		if err = j.charge(uint64(len(compressed)), 0, stop); err != nil {
			return false, err
		}
		for k := range headers {
			h := &headers[k]
			id := h.TSID.MetricID
			if deleted.Has(id) || h.MinTimestamp < global {
				return true, nil
			}
			if blocks == 0 || id != lastID {
				if err = j.charge(0, 0, stop); err != nil {
					return false, err
				}
				if _, err = j.method(id, h.MinTimestamp); err != nil {
					return false, err
				}
				lastID = id
				ttl = j.c.ttl(&j.mn)
			}
			blocks++
			rows += uint64(h.RowsCount)
			if ttl <= 0 || ttl >= j.pt.s.retentionMsecs {
				continue
			}
			if h.MinTimestamp < now-ttl {
				return true, nil
			}
			// The retention cutoff is exclusive. A point at the cutoff survives.
			expiry := h.MinTimestamp + ttl + 1
			if next == 0 || expiry < next {
				next = expiry
			}
		}
	}
	if blocks != p.ph.BlocksCount || rows != p.ph.RowsCount {
		return false, fmt.Errorf("incomplete retention index for %q", p.path)
	}
	if needStop(stop) || localYield.Load() > 0 || j.pt.s.isReadOnly.Load() {
		return false, errForciblyStopped
	}
	return false, j.saveCheck(pw, next)
}
