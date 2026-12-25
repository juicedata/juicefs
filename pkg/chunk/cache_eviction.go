/*
 * JuiceFS, Copyright 2025 Juicedata, Inc.
 *
 * Licensed under the Apache License, Version 2.0 (the "License");
 * you may not use this file except in compliance with the License.
 * You may obtain a copy of the License at
 *
 *     http://www.apache.org/licenses/LICENSE-2.0
 *
 * Unless required by applicable law or agreed to in writing, software
 * distributed under the License is distributed on an "AS IS" BASIS,
 * WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
 * See the License for the specific language governing permissions and
 * limitations under the License.
 */

package chunk

import (
	"container/heap"
	"fmt"
	"math"
	"time"
)

const (
	EvictionNone    = "none"
	Eviction2Random = "2-random"
	EvictionLRU     = "lru"
)

const notInLru = math.MinInt // to trigger panic when misused
const scanGenBit int32 = 1 << 30

type cacheItem struct {
	size  int32
	atime uint32
}

func (it cacheItem) scanGen() bool { return ((it.size>>30)^(it.size>>31))&1 != 0 }

func (it cacheItem) withScanGen(gen bool) cacheItem {
	if it.scanGen() != gen {
		it.size ^= scanGenBit
	}
	return it
}

type KeyIndex interface {
	name() string
	add(key cacheKey, item cacheItem)
	// remove removes key, staging blocks will not be removed unless explicitly requested
	remove(key cacheKey, staging bool) *cacheItem
	get(key cacheKey) (cacheItem, bool)
	peek(key cacheKey) (cacheItem, bool)
	peekAtime(key cacheKey) uint32
	len() int
	beginScan(used int64)
	unconfirmed() (items, bytes int64)
	endScan() int64
	// randomIter iterates over all items randomly
	randomIter() func(yield func(key cacheKey, item cacheItem) bool)
	// evictionIter evicts items based on different evict policies, yielding each evicted item
	evictionIter() func(yield func(key cacheKey, item cacheItem) bool)
}

func NewKeyIndex(config *Config) (KeyIndex, error) {
	switch config.CacheEviction {
	case EvictionNone:
		return &noneEviction{keys: make(map[cacheKey]cacheItem)}, nil
	case Eviction2Random:
		return &randomEviction{
			noneEviction: noneEviction{keys: make(map[cacheKey]cacheItem)},
			cacheExpire:  config.CacheExpire,
		}, nil
	case EvictionLRU:
		return &lruEviction{
			keys:    make(map[cacheKey]*lruItem),
			lruHeap: atimeHeap{},
		}, nil
	default:
		return nil, fmt.Errorf("unknown cache eviction policy: %q", config.CacheEviction)
	}
}

// During a scan, old entries remain readable but do not count toward eviction
// until the walk or a concurrent write confirms them.
type scanState struct {
	scanGen      bool
	pendingItems int64
	pendingBytes int64
}

func (s *scanState) unconfirmed() (int64, int64) {
	return s.pendingItems, s.pendingBytes
}

// An old entry was replaced or removed before the final sweep.
func (s *scanState) forgetOld(item cacheItem) {
	if item.scanGen() != s.scanGen {
		s.pendingItems--
		if size := item.withScanGen(false).size; size > 0 {
			s.pendingBytes -= int64(size + 4096)
		}
	}
}

// noneEviction is a policy that does nothing.
type noneEviction struct {
	keys map[cacheKey]cacheItem
	scanState
}

func (p *noneEviction) name() string {
	return EvictionNone
}

func (p *noneEviction) add(key cacheKey, item cacheItem) {
	if p.pendingItems > 0 {
		if old, ok := p.keys[key]; ok {
			p.forgetOld(old)
		}
	}
	p.keys[key] = item.withScanGen(p.scanGen)
}

func (p *noneEviction) remove(key cacheKey, staging bool) *cacheItem {
	item, ok := p.keys[key]
	if !ok {
		return nil
	}
	if item.size < 0 && !staging {
		return nil
	}
	delete(p.keys, key)
	p.forgetOld(item)
	item = item.withScanGen(false)
	return &item
}

func (p *noneEviction) get(key cacheKey) (cacheItem, bool) {
	if iter, ok := p.keys[key]; ok {
		// update atime
		p.keys[key] = cacheItem{iter.size, uint32(time.Now().Unix())}
		return iter.withScanGen(false), true
	}
	return cacheItem{}, false
}

func (p *noneEviction) peek(key cacheKey) (cacheItem, bool) {
	item, ok := p.keys[key]
	return item.withScanGen(false), ok
}

func (p *noneEviction) peekAtime(key cacheKey) uint32 {
	return p.keys[key].atime
}

func (p *noneEviction) len() int {
	return len(p.keys)
}

func (p *noneEviction) beginScan(used int64) {
	p.scanState = scanState{scanGen: !p.scanGen, pendingItems: int64(len(p.keys)), pendingBytes: used}
}

func (p *noneEviction) endScan() int64 {
	var used int64
	for k, v := range p.keys {
		if v.scanGen() != p.scanGen {
			delete(p.keys, k)
		} else if s := v.withScanGen(false).size; s > 0 {
			used += int64(s + 4096)
		}
	}
	p.pendingItems, p.pendingBytes = 0, 0
	return used
}

func (p *noneEviction) randomIter() func(yield func(key cacheKey, item cacheItem) bool) {
	return func(yield func(key cacheKey, item cacheItem) bool) {
		for k, v := range p.keys {
			if !yield(k, v.withScanGen(false)) {
				return
			}
		}
	}
}

func (p *noneEviction) evictionIter() func(yield func(key cacheKey, item cacheItem) bool) {
	panic("not implemented for " + p.name())
}

// randomEviction evicts items randomly.
type randomEviction struct {
	noneEviction
	cacheExpire time.Duration
}

func (p *randomEviction) name() string {
	return Eviction2Random
}

func (p *randomEviction) evictionIter() func(yield func(key cacheKey, item cacheItem) bool) {
	return func(yield func(key cacheKey, item cacheItem) bool) {
		cutoff := uint32(time.Now().Unix()) - uint32(p.cacheExpire/time.Second)
		// A pass removes only one of each pair. Revisit survivors if the
		// caller still needs space, even if only one candidate remains.
		for {
			before := len(p.keys)
			var candidate cacheKey
			var first cacheItem
			haveFirst := false
			for k, item := range p.keys {
				if item.size < 0 || item.scanGen() != p.scanGen {
					continue
				}
				if p.cacheExpire <= 0 || item.atime >= cutoff {
					if !haveFirst {
						candidate, first, haveFirst = k, item, true
						continue
					}
					if first.atime <= item.atime {
						k, item = candidate, first
					}
				}
				delete(p.keys, k)
				if !yield(k, item.withScanGen(false)) {
					return
				}
				haveFirst = false
			}
			if len(p.keys) == before {
				if haveFirst {
					delete(p.keys, candidate)
					yield(candidate, first.withScanGen(false))
				}
				return
			}
		}
	}
}

type lruItem struct {
	cacheItem
	pos int // Item position in lru heap, needed for updates
}

// A min-heap based on atime for cache eviction
type atimeHeap []heapItem

type heapItem struct {
	*lruItem
	key *cacheKey // key to cacheItem
}

func (h atimeHeap) Len() int { return len(h) }

func (h atimeHeap) Less(i, j int) bool { // min-heap
	if h[i].atime != h[j].atime {
		return h[i].atime < h[j].atime
	}
	if si, sj := h[i].withScanGen(false).size, h[j].withScanGen(false).size; si != sj {
		return si > sj // prefer deleting larger blocks
	}
	return h[i].key.id < h[j].key.id
}

func (h atimeHeap) Swap(i, j int) {
	h[i], h[j] = h[j], h[i]
	h[i].pos = i
	h[j].pos = j
}

func (h *atimeHeap) Push(x any) {
	item := x.(heapItem)
	item.pos = len(*h)
	*h = append(*h, item)
}

func (h *atimeHeap) Pop() any {
	old := *h
	n := len(old)
	item := old[n-1]
	old[n-1] = heapItem{}
	item.pos = notInLru
	*h = old[0 : n-1]
	return item
}

// lruEviction evicts items based on least recent use (atime).
type lruEviction struct {
	keys    map[cacheKey]*lruItem
	lruHeap atimeHeap
	scanState
}

func (p *lruEviction) name() string {
	return EvictionLRU
}

func (p *lruEviction) add(key cacheKey, item cacheItem) {
	tagged := item.withScanGen(p.scanGen)
	if iter, ok := p.keys[key]; !ok {
		iter = &lruItem{cacheItem: tagged, pos: notInLru}
		p.keys[key] = iter
		if item.size > 0 { // don't add staging blocks to lru as they should not be evicted in `cleanupFull`
			k := key
			heap.Push(&p.lruHeap, heapItem{iter, &k})
		}
	} else {
		p.forgetOld(iter.cacheItem)
		changed := iter.withScanGen(false) != item.withScanGen(false)
		iter.cacheItem = tagged
		if iter.pos == notInLru {
			if item.size > 0 {
				k := key
				heap.Push(&p.lruHeap, heapItem{iter, &k})
			}
		} else if item.size < 0 {
			heap.Remove(&p.lruHeap, iter.pos)
		} else if changed {
			heap.Fix(&p.lruHeap, iter.pos)
		}
	}
}

func (p *lruEviction) remove(key cacheKey, staging bool) *cacheItem {
	item, ok := p.keys[key]
	if !ok {
		return nil
	}
	if item.size < 0 && !staging {
		return nil
	}
	delete(p.keys, key)
	p.forgetOld(item.cacheItem)
	if item.pos != notInLru {
		heap.Remove(&p.lruHeap, item.pos)
	}
	res := item.withScanGen(false)
	return &res
}

func (p *lruEviction) get(key cacheKey) (cacheItem, bool) {
	if iter, ok := p.keys[key]; ok {
		// update atime
		iter.atime = uint32(time.Now().Unix())
		if iter.pos != notInLru {
			heap.Fix(&p.lruHeap, iter.pos)
		}
		return iter.withScanGen(false), true
	}
	return cacheItem{}, false
}

func (p *lruEviction) peek(key cacheKey) (cacheItem, bool) {
	if item, ok := p.keys[key]; ok {
		return item.withScanGen(false), true
	}
	return cacheItem{}, false
}

func (p *lruEviction) peekAtime(key cacheKey) uint32 {
	if item, ok := p.keys[key]; ok {
		return item.cacheItem.atime
	}
	return 0
}

func (p *lruEviction) len() int {
	return len(p.keys)
}

func (p *lruEviction) beginScan(used int64) {
	p.scanState = scanState{scanGen: !p.scanGen, pendingItems: int64(len(p.keys)), pendingBytes: used}
}

func (p *lruEviction) endScan() int64 {
	var used int64
	for k, v := range p.keys {
		if v.scanGen() != p.scanGen {
			delete(p.keys, k)
			if v.pos != notInLru {
				heap.Remove(&p.lruHeap, v.pos)
			}
		} else if s := v.withScanGen(false).size; s > 0 {
			used += int64(s + 4096)
		}
	}
	p.pendingItems, p.pendingBytes = 0, 0
	return used
}

func (p *lruEviction) randomIter() func(yield func(key cacheKey, item cacheItem) bool) {
	return func(yield func(key cacheKey, item cacheItem) bool) {
		for k, v := range p.keys {
			if !yield(k, v.withScanGen(false)) {
				return
			}
		}
	}
}

func (p *lruEviction) evictionIter() func(yield func(key cacheKey, item cacheItem) bool) {
	return func(yield func(key cacheKey, item cacheItem) bool) {
		for p.lruHeap.Len() > 0 {
			item := heap.Pop(&p.lruHeap).(heapItem)
			// A later add will put this entry back if the walk finds it.
			if item.scanGen() != p.scanGen {
				continue
			}
			if item.size < 0 {
				logger.Warnf("Got a staging block in LRU: %s", item.key) // should not happen
				continue
			}
			delete(p.keys, *item.key)
			if !yield(*item.key, item.lruItem.withScanGen(false)) {
				return
			}
		}
	}
}

// nolint:unused
func (p *lruEviction) verifyHeap() bool {
	cacheKeys := 0
	for k, v := range p.keys {
		if v.size > 0 {
			cacheKeys += 1
		} else if v.pos != notInLru {
			logger.Warnf("Staging block %s has size %d but index %d in lruHeap", k, v.size, v.pos)
			return false
		}
	}
	if p.lruHeap.Len() != cacheKeys {
		logger.Warnf("atime heap length %d does not match keys length %d", p.lruHeap.Len(), len(p.keys))
		return false
	}
	for i, item := range p.lruHeap {
		if item.pos != i {
			logger.Warnf("atime heap item %d index %d does not match its position %d", i, item.pos, i)
			return false
		}
		if it, ok := p.keys[*item.key]; !ok {
			logger.Warnf("heap item %d key %s not found in keys map", i, item.key)
			return false
		} else if it.cacheItem != item.cacheItem {
			logger.Warnf("heap item %d key %s does not match cacheItem in keys map", i, item.key)
			return false
		}
	}
	// Also validate the min-heap property based on atime
	n := p.lruHeap.Len()
	for i := 0; i < n/2; i++ {
		left := 2*i + 1
		right := 2*i + 2
		if left < n && p.lruHeap[i].atime > p.lruHeap[left].atime {
			logger.Warnf("heap property violated: parent atime %d > left child atime %d at index %d", p.lruHeap[i].atime, p.lruHeap[left].atime, i)
			return false
		}
		if right < n && p.lruHeap[i].atime > p.lruHeap[right].atime {
			logger.Warnf("heap property violated: parent atime %d > right child atime %d at index %d", p.lruHeap[i].atime, p.lruHeap[right].atime, i)
			return false
		}
	}
	return true
}
