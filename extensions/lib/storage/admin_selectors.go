package storage

import (
	"hash/maphash"
	"sync/atomic"
)

// Index only by metric name. Entries never store label values or final
// decisions. Every candidate still goes through its complete selector in
// original order. Very broad selectors fall back to the ordinary scan.
type selectorIndex struct {
	seed    maphash.Seed
	filters []*retentionFilter
	recent  [256]atomic.Uint64
	slots   [256]atomic.Pointer[selectorEntry]
}
type selectorEntry struct {
	name    string
	indices []int
}

func newSelectorIndex(n int, at func(int) *retentionFilter) *selectorIndex {
	if n < 8 {
		return nil
	}
	idx := &selectorIndex{seed: maphash.MakeSeed(), filters: make([]*retentionFilter, n)}
	for i := range idx.filters {
		idx.filters[i] = at(i)
	}
	return idx
}

func (idx *selectorIndex) candidates(name []byte) []int {
	if len(name) > 128 {
		return nil
	}
	hash := maphash.Bytes(idx.seed, name)
	pos := hash % uint64(len(idx.slots))
	slot := &idx.slots[pos]
	if entry := slot.Load(); entry != nil && entry.name == string(name) {
		return entry.indices
	}
	// Do not allocate an entry or evict a hot name for a one-off series.
	if idx.recent[pos].Swap(hash) != hash {
		return nil
	}
	list := make([]int, 0, 2)
	for i, filter := range idx.filters {
		if filter.mayMatchName(name) {
			if len(list) == 16 {
				list = nil
				break
			}
			list = append(list, i)
		}
	}
	slot.Store(&selectorEntry{name: string(name), indices: list})
	return list
}

// Discard a selector only if every OR group fails a name constraint.
func (rf *retentionFilter) mayMatchName(name []byte) bool {
groups:
	for _, group := range rf.matchers {
		for i := range group {
			m := &group[i]
			if m.key == "" && !m.match(name) {
				continue groups
			}
		}
		return true
	}
	return false
}
