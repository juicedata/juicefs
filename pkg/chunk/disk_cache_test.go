/*
 * JuiceFS, Copyright 2020 Juicedata, Inc.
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
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	. "github.com/smartystreets/goconvey/convey"
	"github.com/stretchr/testify/require"
)

func testConf() Config {
	conf := defaultConf
	conf.CacheDir = filepath.Join(conf.CacheDir, fmt.Sprintf("%d", time.Now().UnixNano()))
	return conf
}

func TestNewCacheStore(t *testing.T) {
	conf := testConf()
	conf.CacheExpire = time.Hour
	defer os.RemoveAll(conf.CacheDir)
	s := newDiskCache(nil, conf.CacheDir, 1<<30, conf.CacheItems, 1, &conf, nil)
	shutdownOnCleanup(t, s)
	if s == nil {
		t.Fatalf("Create new cache store failed")
	}
	require.Equal(t, conf.CacheExpire/2, s.stagedBlockCooldown)
}

func TestScanCached(t *testing.T) {
	var err error
	cfg := defaultConf
	cfg.CacheEviction = EvictionNone
	cache := &diskCache{
		opTs: make(map[time.Duration]func() error),
	}
	cache.state = newDCState(dcUnchanged, cache)
	cache.keys, err = NewKeyIndex(&cfg)
	require.NoError(t, err)
	cache.dir = t.TempDir()
	rawDir := filepath.Join(cache.dir, cacheDir)
	if err := os.MkdirAll(rawDir, 0755); err != nil {
		t.Fatalf("mkdir %s: %s", rawDir, err)
	}
	num := 10
	for i := 0; i < num; i++ {
		if f, err := os.Create(filepath.Join(rawDir, fmt.Sprintf("test%d_1024", i))); err == nil {
			_ = f.Close()
		}
	}
	cache.scanCached(true)
	require.Equal(t, num, cache.keys.len())
}

func TestScanCachedReconcileInPlace(t *testing.T) {
	for _, eviction := range []string{EvictionNone, Eviction2Random, EvictionLRU} {
		t.Run(eviction, func(t *testing.T) {
			cfg := defaultConf
			cfg.CacheEviction = eviction
			cache := newTestCacheStore(t.TempDir(), &cfg, nil)
			shutdownOnCleanup(t, cache)
			rawDir := filepath.Join(cache.dir, cacheDir, "chunks", "0", "0")
			stageDir := filepath.Join(cache.dir, stagingDir, "chunks", "0", "0")
			require.NoError(t, os.MkdirAll(rawDir, 0755))
			require.NoError(t, os.MkdirAll(stageDir, 0755))

			writeFile := func(dir, name string) string {
				p := filepath.Join(dir, name)
				f, err := os.Create(p)
				require.NoError(t, err)
				require.NoError(t, f.Close())
				return p
			}

			keepKey := "chunks/0/0/1_0_4096"
			delKey := "chunks/0/0/2_0_8192"
			stageKey := "chunks/0/0/3_0_2048"
			keepPath := writeFile(rawDir, "1_0_4096")
			delPath := writeFile(rawDir, "2_0_8192")
			stagePath := writeFile(stageDir, "3_0_2048")
			require.NoError(t, os.Link(stagePath, filepath.Join(rawDir, "3_0_2048")))

			// Initial scan populates read-cached and staged blocks.
			cache.scanCached(true)
			require.Equal(t, 3, cache.keys.len())
			require.Equal(t, int64((4096+4096)+(8192+4096)), cache.used)

			// Set an older disk atime and newer in-memory atime, plus simulated usage drift.
			oldTime := time.Now().Add(-2 * time.Hour)
			require.NoError(t, os.Chtimes(keepPath, oldTime, oldTime))
			memAtime := uint32(time.Now().Add(time.Hour).Unix())
			cache.Lock()
			cache.keys.add(cache.getCacheKey(keepKey), cacheItem{size: 4096, atime: memAtime})
			cache.used += 12345
			cache.Unlock()

			// Delete one block on disk and unlink staging hardlink for staged block.
			require.NoError(t, os.Remove(delPath))
			require.NoError(t, os.Remove(stagePath))

			// Two rescans verify both scanGen parities preserve atime, clean sizes, and sweep stale keys.
			for round := 0; round < 2; round++ {
				cache.scanCached(false)
				require.Equal(t, 2, cache.keys.len())
				require.Equal(t, int64((4096+4096)+(2048+4096)), cache.used)
				require.Equal(t, memAtime, cache.keys.peekAtime(cache.getCacheKey(keepKey)))

				it, ok := cache.keys.peek(cache.getCacheKey(keepKey))
				require.True(t, ok)
				require.Equal(t, int32(4096), it.size)
				_, ok = cache.keys.peek(cache.getCacheKey(delKey))
				require.False(t, ok)

				stageIt, ok := cache.keys.peek(cache.getCacheKey(stageKey))
				require.True(t, ok)
				require.Equal(t, int32(2048), stageIt.size)

				// Verify randomIter yields clean unmasked sizes.
				for _, v := range cache.keys.randomIter() {
					require.Less(t, v.size, scanGenBit)
					require.Greater(t, v.size, int32(0))
				}
				if le, ok := cache.keys.(*lruEviction); ok {
					require.True(t, le.verifyHeap())
				}
			}

			// Keys added concurrently after beginScan must survive endScan.
			cache.Lock()
			cache.keys.beginScan(cache.used)
			cache.keys.add(cache.getCacheKey(keepKey), cacheItem{size: 4096, atime: memAtime})
			cache.keys.add(cache.getCacheKey("chunks/0/0/4_0_1024"), cacheItem{size: 1024, atime: memAtime})
			cache.used = cache.keys.endScan()
			cache.Unlock()
			require.Equal(t, 2, cache.keys.len())
			require.Equal(t, int64((4096+4096)+(1024+4096)), cache.used)
			if le, ok := cache.keys.(*lruEviction); ok {
				require.True(t, le.verifyHeap())
			}
			// Verify evictionIter and remove return clean unmasked sizes even with scanGen active.
			cache.Lock()
			if eviction != EvictionNone {
				for _, v := range cache.keys.evictionIter() {
					require.Greater(t, v.size, int32(0))
					require.Less(t, v.size, scanGenBit)
					break
				}
			}
			cache.Unlock()
		})
	}
}

type scanPeakIndex struct {
	KeyIndex
	peak int
}

func (p *scanPeakIndex) add(k cacheKey, item cacheItem) {
	p.KeyIndex.add(k, item)
	p.peak = max(p.peak, p.len())
}

func newScanCache(t *testing.T, policy string) *diskCache {
	cfg := defaultConf
	cfg.CacheEviction, cfg.CacheExpire, cfg.FreeSpace = policy, 0, 0
	c := newTestCacheStore(t.TempDir(), &cfg, nil)
	c.m = new(cacheManagerMetrics)
	c.m.initMetrics()
	c.scanned = false
	shutdownOnCleanup(t, c)
	require.NoError(t, os.MkdirAll(c.cachePath("chunks/0/0"), 0755))
	return c
}

func writeScanBlock(t *testing.T, c *diskCache, i uint32) string {
	t.Helper()
	path := c.cachePath(c.getPathFromKey(cacheKey{id: 1, indx: i, size: 4096}))
	require.NoError(t, os.WriteFile(path, nil, 0600))
	return path
}

func TestScanCachedIncremental(t *testing.T) {
	const limit = 10
	for _, policy := range []string{Eviction2Random, EvictionLRU} {
		for _, phase := range []string{"startup", "rescan"} {
			t.Run(policy+"/"+phase, func(t *testing.T) {
				c := newScanCache(t, policy)
				c.maxItems = limit
				if phase == "rescan" {
					old := writeScanBlock(t, c, 0)
					c.scanCached(true)
					require.Equal(t, 1, c.keys.len())
					require.NoError(t, os.Remove(old))
				}
				// Use one directory so fastwalk visits files serially.
				for i := uint32(1); i <= 2000; i++ {
					writeScanBlock(t, c, i)
				}
				oldCount := c.keys.len()
				index := &scanPeakIndex{KeyIndex: c.keys}
				c.keys = index
				c.scanCached(phase == "startup")
				t.Logf("peak=%d final=%d", index.peak, index.len())
				require.LessOrEqual(t, index.peak, oldCount+limit+1)
				require.Positive(t, index.len())
				require.LessOrEqual(t, index.len(), limit)
				require.Equal(t, int64(index.len()*8192), c.used)
				files, err := os.ReadDir(c.cachePath("chunks/0/0"))
				require.NoError(t, err)
				require.Len(t, files, index.len())
				if lru, ok := index.KeyIndex.(*lruEviction); ok {
					require.True(t, lru.verifyHeap())
				}
			})
		}
	}
}

func TestScanCachedReplacement(t *testing.T) {
	for _, policy := range []string{Eviction2Random, EvictionLRU} {
		t.Run(policy, func(t *testing.T) {
			c := newScanCache(t, policy)
			c.maxItems, c.capacity = 2, 2*8192
			a := writeScanBlock(t, c, 1)
			b := writeScanBlock(t, c, 2)
			old := time.Now().Add(-time.Hour)
			require.NoError(t, os.Chtimes(a, old, old))
			c.scanCached(true)
			require.NoError(t, os.Remove(b))
			replacement := writeScanBlock(t, c, 3)
			c.scanCached(false)
			require.FileExists(t, a)
			require.FileExists(t, replacement)
			require.Equal(t, 2, c.keys.len())
			require.Equal(t, c.capacity, c.used)
			for _, path := range []string{a, replacement} {
				_, ok := c.keys.peek(c.getCacheKey(filepath.Base(path)))
				require.True(t, ok)
			}
		})
	}
}

func TestScanCachedLiveBytes(t *testing.T) {
	for _, policy := range []string{Eviction2Random, EvictionLRU} {
		t.Run(policy, func(t *testing.T) {
			c := newScanCache(t, policy)
			c.capacity = 4 * 8192
			// The oldest block is still on disk but has not been visited yet.
			path := writeScanBlock(t, c, 0)
			key := c.getCacheKey(filepath.Base(path))
			c.add(key.String(), 4096, 1)
			c.keys.beginScan(c.used)
			for i := 1; i <= 4; i++ {
				c.add(fmt.Sprintf("1_%d_4096", i), 4096, uint32(i+1))
			}
			require.Equal(t, 5, c.keys.len())
			// A large ordinary write requires more than one pass of 2-random.
			c.add("1_5_24576", 24576, 10)
			require.LessOrEqual(t, c.used-8192, c.capacity)
			require.FileExists(t, path)
			_, ok := c.keys.peek(key)
			require.True(t, ok)
			c.addItem(key.String(), 4096, 11, true)
			c.used = c.keys.endScan()
			require.LessOrEqual(t, c.used, c.capacity)
			if lru, ok := c.keys.(*lruEviction); ok {
				require.True(t, lru.verifyHeap())
			}
		})
	}
}

func TestScanCachedDisabled(t *testing.T) {
	for _, policy := range []string{Eviction2Random, EvictionLRU} {
		t.Run(policy, func(t *testing.T) {
			c := newScanCache(t, policy)
			c.maxItems, c.capacity = 10, 12*8192
			c.scanInterval = -1
			c.refreshCacheKeys()
			require.False(t, c.scanned)
			for i := 1; i <= 40; i++ {
				size := int32(4096)
				if i > 20 {
					size = 16384
				}
				c.add(fmt.Sprintf("%d_0_%d", i, size), size, uint32(i))
				require.LessOrEqual(t, int64(c.keys.len()), c.maxItems)
				require.LessOrEqual(t, c.used, c.capacity)
			}
			require.Positive(t, c.keys.len())
		})
	}
}

func TestScanCachedGetAllocations(t *testing.T) {
	for _, policy := range []string{EvictionNone, Eviction2Random, EvictionLRU} {
		t.Run(policy, func(t *testing.T) {
			c := newScanCache(t, policy)
			key := cacheKey{id: 1, size: 4096}
			c.keys.add(key, cacheItem{size: 4096})
			allocs := testing.AllocsPerRun(100, func() {
				if item, ok := c.keys.get(key); !ok || item.size != 4096 {
					t.Fatal("expected cache hit")
				}
			})
			require.Zero(t, allocs)
		})
	}
}

func BenchmarkScanCached(b *testing.B) {
	const numFiles = 2000
	for _, eviction := range []string{EvictionNone, Eviction2Random, EvictionLRU} {
		b.Run(eviction, func(b *testing.B) {
			cfg := defaultConf
			cfg.CacheEviction = eviction
			cache := newTestCacheStore(b.TempDir(), &cfg, nil)
			b.Cleanup(cache.state.stop)
			rawDir := filepath.Join(cache.dir, cacheDir, "chunks", "0", "0")
			require.NoError(b, os.MkdirAll(rawDir, 0755))
			for i := 1; i <= numFiles; i++ {
				p := filepath.Join(rawDir, fmt.Sprintf("%d_0_4096", i))
				f, err := os.Create(p)
				require.NoError(b, err)
				require.NoError(b, f.Close())
			}
			cache.scanCached(true)
			require.Equal(b, numFiles, cache.keys.len())

			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				cache.scanCached(false)
			}
		})
	}
}

func BenchmarkLoadCached(b *testing.B) {
	conf := testConf()
	defer os.RemoveAll(conf.CacheDir)
	s := newDiskCache(nil, conf.CacheDir, 1<<30, conf.CacheItems, 1, &conf, nil)
	p := NewPage(make([]byte, 1024))
	key := "/chunks/1_1024"
	s.cache(key, p, false, false)
	time.Sleep(time.Millisecond * 100)
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if f, e := s.load(key); e == nil {
			_ = f.Close()
		} else {
			b.FailNow()
		}
	}
}

func BenchmarkLoadUncached(b *testing.B) {
	conf := testConf()
	defer os.RemoveAll(conf.CacheDir)
	s := newDiskCache(nil, conf.CacheDir, 1<<30, conf.CacheItems, 1, &conf, nil)
	key := "chunks/222_1024"
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if f, e := s.load(key); e == nil {
			_ = f.Close()
		}
	}
}

func TestCheckPath(t *testing.T) {
	cases := []struct {
		path     string
		expected bool
	}{
		// unix path style
		{path: "chunks/111/222/3333_3333_3333", expected: true},
		{path: "chunks/111/222/3333_3333_0", expected: true},
		{path: "chunks/0/0/0_0_0", expected: true},
		{path: "chunks/01/10/0_01_0", expected: true},
		{path: "achunks/111/222/3333_3333_3333", expected: false},
		{path: "chunksa/111/222/3333_3333_3333", expected: false},
		{path: "chunksa", expected: false},
		{path: "chunks/111", expected: false},
		{path: "chunks/111/2222", expected: false},
		{path: "chunks/111/2222/3", expected: false},
		{path: "chunks/111/2222/3333_3333", expected: false},
		{path: "chunks/111/2222/3333_3333_3333_4444", expected: false},
		{path: "chunks/111/2222/3333_3333_3333/4444", expected: false},
		{path: "chunks/111_/2222/3333_3333_3333", expected: false},
		{path: "chunks/111/22_22/3333_3333_3333", expected: false},
		{path: "chunks/111/22_22/3333_3333_3333", expected: false},
		{path: "chunks/dd/222/3333_3333_0", expected: true}, // hash prefix
		{path: "chunks/FF/222/3333_3333_0", expected: true}, // hash prefix
		{path: "chunks/5D/222/3333_3333_0", expected: true}, // hash prefix
		{path: "chunks/D1/222/3333_3333_0", expected: true}, // hash prefix
		{path: "chunks/5DD/222/3333_3333_0", expected: false},
		{path: "chunks/111D/222/3333_3333_0", expected: false},
	}
	for _, c := range cases {
		if res := pathReg.MatchString(c.path); res != c.expected {
			t.Fatalf("check path %s expected %v but got %v", c.path, c.expected, res)
		}
	}
}

func TestCleanupFullDoesNotBlockLoad(t *testing.T) {
	conf := defaultConf
	conf.CacheEviction = EvictionNone
	s := newTestCacheStore(t.TempDir(), &conf, nil)

	// Block curFreeRatio in checkErr until load has acquired the cache lock.
	var wg sync.WaitGroup
	s.opMu.Lock()
	defer func() {
		s.opMu.Unlock()
		wg.Wait()
	}()

	s.Lock()
	wg.Go(func() {
		s.cleanupFull()
		s.Unlock()
	})
	loaded := make(chan error, 1)
	wg.Go(func() {
		_, err := s.load("1_1_1")
		loaded <- err
	})
	select {
	case err := <-loaded:
		require.ErrorIs(t, err, errNotCached)
	case <-time.After(3 * time.Second):
		t.Fatal("load blocked while cleanupFull was checking disk usage")
	}
}

func TestAtimeNotLost(t *testing.T) {
	for _, eviction := range []string{EvictionNone, Eviction2Random, EvictionLRU} {
		cfg := defaultConf
		cfg.CacheEviction = eviction
		cfg.FreeSpace = 0.03
		m := newCacheManager(&cfg, nil, nil)
		shutdownOnCleanup(t, m)
		key := "0_0_10"

		p := NewPage([]byte("helloworld"))
		defer p.Release()
		m.cache(key, p, true, false)
		time.Sleep(3 * time.Second)

		_, exist := m.exist(key) // touch atime
		if !exist {
			t.Fatalf("CacheStore key %s not exist", key)
		}
		s := m.(*cacheManager).stores[0]
		atimeMem := s.keys.peekAtime(s.getCacheKey(key))
		if atimeMem == 0 {
			t.Fatalf("CacheStore key %s atime lost", key)
		}
		s.scanCached(false) // should use atime from memory
		atimeAfterScan := s.keys.peekAtime(s.getCacheKey(key))
		if atimeAfterScan != atimeMem {
			t.Fatalf("CacheStore key %s atime lost after scan, before: %d, after: %d", key, atimeMem, atimeAfterScan)
		}
	}
}
func TestSetlimitByFreeRatio(t *testing.T) {
	conf := testConf()
	defer os.RemoveAll(conf.CacheDir)
	cache := newDiskCache(nil, conf.CacheDir, 1<<30, 1000, 1, &conf, nil)
	shutdownOnCleanup(t, cache)

	usage := DiskFreeRatio{
		spaceCap: 1 << 30,
		inodeCap: 1000,
	}
	freeRatio := float32(0.2)
	cache.setLimitByFreeRatio(usage, 0.2)

	expectedSizeLimit := int64((1 - freeRatio + 0.05) * float32(usage.spaceCap))
	if cache.capacity > expectedSizeLimit {
		t.Fatalf("Expected capacity <= %d, but got %d", expectedSizeLimit, cache.capacity)
	}
	expectedInodeLimit := int64((1 - freeRatio + 0.05) * float32(usage.inodeCap))
	if cache.maxItems > expectedInodeLimit && cache.maxItems != 0 {
		t.Fatalf("Expected maxItems <= %d, but got %d", expectedInodeLimit, cache.maxItems)
	}
}

func TestSetLimitByFreeRatioUnknownInodesKeepExplicitMaxItems(t *testing.T) {
	conf := testConf()
	defer os.RemoveAll(conf.CacheDir)
	cache := newDiskCache(nil, conf.CacheDir, 1<<30, 1000, 1, &conf, nil)
	shutdownOnCleanup(t, cache)

	usage := DiskFreeRatio{
		spaceCap: 1 << 30,
		inodeCap: 0,
	}
	cache.setLimitByFreeRatio(usage, 0.2)
	require.Equal(t, int64(1000), cache.maxItems)
}

func Test2RandomEviction(t *testing.T) {
	Convey("Test2RandomEviction-CacheFull", t, func() {
		dir := t.TempDir()
		defer os.RemoveAll(dir)
		conf := defaultConf
		conf.FreeSpace = 0.00001
		conf.CacheScanInterval = -1 // Disable periodic scan
		conf.CacheSize = 1 << 30
		conf.CacheItems = 10 // Max 10 items to easily trigger eviction

		m := new(cacheManagerMetrics)
		m.initMetrics()
		s := newDiskCache(m, filepath.Join(dir, "diskCache"), int64(conf.CacheSize), conf.CacheItems, 1, &conf, nil)
		shutdownOnCleanup(t, s)
		require.NotNil(t, s)
		if _, ok := s.keys.(*randomEviction); !ok {
			t.Fatalf("Expected randomEviction, but got %T", s.keys)
		}

		// Add items with distinct atimes
		for i := 1; i <= 20; i++ {
			key := fmt.Sprintf("%d_%d_1024", i, i)
			s.add(key, 1024, uint32(time.Now().Add(time.Duration(i)*time.Second).Unix())) // New items have larger atime
			require.LessOrEqual(t, int64(s.keys.len()), conf.CacheItems, "Cache should not exceed max items limit during addition")
			require.Greater(t, s.keys.len(), 0, "Cache should always have items after addition")
		}
	})
}

func TestLruEviction(t *testing.T) {
	Convey("TestLruEviction-CacheFull", t, func() {
		dir := t.TempDir()
		defer os.RemoveAll(dir)
		conf := defaultConf
		conf.CacheEviction = EvictionLRU
		conf.FreeSpace = 0.00001
		conf.CacheScanInterval = -1 // Disable periodic scan
		conf.CacheSize = 1 << 30
		conf.CacheItems = 10 // Max 10 items to easily trigger eviction

		m := new(cacheManagerMetrics)
		m.initMetrics()
		s := newDiskCache(m, filepath.Join(dir, "diskCache"), int64(conf.CacheSize), conf.CacheItems, 1, &conf, nil)
		shutdownOnCleanup(t, s)
		require.NotNil(t, s)
		le := s.keys.(*lruEviction)

		// Add items with distinct atimes
		for i := 1; i <= 20; i++ {
			key := fmt.Sprintf("%d_%d_1024", i, i)
			s.add(key, 1024, uint32(time.Now().Add(time.Duration(i)*time.Second).Unix())) // New items have larger atime
			require.True(t, le.verifyHeap())
			require.LessOrEqual(t, int64(s.keys.len()), conf.CacheItems, "Cache should not exceed max items limit during addition")
			require.Greater(t, s.keys.len(), 0, "Cache should always have items after addition")
		}

		cutIndex := 20 - conf.CacheItems
		expectedKeys := make(map[string]bool)
		// After eviction, the cache should only contain the newest items.
		for i := cutIndex + 1; i <= 20; i++ {
			key := fmt.Sprintf("%d_%d_1024", i, i)
			expectedKeys[key] = true
		}

		require.Equal(t, le.lruHeap.Len(), len(le.keys), "Heap length should match keys length after insertion")
		require.Equal(t, len(expectedKeys), len(le.keys), "Number of items in cache after eviction mismatch")
		require.Equal(t, len(expectedKeys), le.lruHeap.Len(), "Number of items in heap after eviction mismatch")

		// Verify the heap also contains the expected keys
		tempHeap := make(atimeHeap, le.lruHeap.Len())
		copy(tempHeap, le.lruHeap)
		for tempHeap.Len() > 0 {
			item := tempHeap.Pop().(heapItem)
			require.Contains(t, expectedKeys, item.key.String(), "Unexpected key found in heap: %s", item.key.String())
		}

		// Verify all evicted keys are no longer in the cache
		for i := int64(1); i <= cutIndex; i++ {
			key := fmt.Sprintf("%d_%d_1024", i, i)
			_, ok := le.keys[s.getCacheKey(key)]
			require.False(t, ok, "Evicted key %s still found in cache", key)
		}
	})

	Convey("TestLruEviction-WriteBack", t, func() {
		dir := t.TempDir()
		defer os.RemoveAll(dir)
		conf := defaultConf
		conf.CacheEviction = EvictionLRU
		conf.Writeback = true
		conf.FreeSpace = 0.00001
		conf.CacheScanInterval = -1 // Disable periodic scan
		conf.CacheSize = 1 << 30
		conf.CacheItems = 10 // Max 10 items to easily trigger eviction

		// TODO: delete me
		m := new(cacheManagerMetrics)
		m.initMetrics()
		s := newDiskCache(m, filepath.Join(dir, "diskCache"), int64(conf.CacheSize), conf.CacheItems, 1, &conf, nil)
		shutdownOnCleanup(t, s)
		require.NotNil(t, s)
		le := s.keys.(*lruEviction)

		// Add items with distinct atimes
		blockPlaceHolder := []byte("test data")
		for i := 1; i <= 20; i++ {
			key := fmt.Sprintf("%d_%d_9", i, i)
			_, err := s.stage(key, blockPlaceHolder, 0)
			require.True(t, le.verifyHeap())
			require.NoError(t, err, "Failed to stage data for key %s", key)
		}
		require.Equal(t, 20, len(le.keys), "Cache should contain 20 staged items even if full")
		require.Equal(t, 0, len(le.lruHeap), "Staged items should not be in the LRU heap")

		s.Lock()
		s.cleanupFull()
		s.Unlock()
		for i := 1; i <= 20; i++ {
			key := fmt.Sprintf("%d_%d_9", i, i)
			s.uploaded(key, len(blockPlaceHolder))
		}
		require.Equal(t, len(le.keys), le.lruHeap.Len(), "Heap length should match keys length after staged items are uploaded")

		s.maxItems = 1
		s.Lock()
		s.cleanupFull()
		s.Unlock()
		require.Equal(t, 0, len(le.keys), "Cache should be empty by cleanupFull after setting maxItems to 1")
		require.Equal(t, 0, len(le.lruHeap), "LRU heap should be empty by cleanupFull after setting maxItems to 1")
	})
}

func TestCooldownAtimeOnWriteFixedOnLoad(t *testing.T) {
	conf := defaultConf
	conf.CacheEviction = EvictionNone
	cache := newTestCacheStore(t.TempDir(), &conf, nil)
	cache.m = new(cacheManagerMetrics)
	cache.m.initMetrics()
	cache.stagedBlockCooldown = 30 * time.Minute
	key := "0_0_4"

	synctest.Test(t, func(t *testing.T) {
		now := time.Now()
		path, err := cache.stage(key, []byte("test"), 0)
		require.NoError(t, err)
		require.NotEmpty(t, path)
		expectedCooldownAtime := uint32(now.Add(-cache.stagedBlockCooldown).Unix())
		require.Equal(t, expectedCooldownAtime, cache.keys.peekAtime(cache.getCacheKey(key)))

		time.Sleep(time.Second)
		rc, err := cache.load(key)
		require.NoError(t, err)
		require.NotNil(t, rc)
		defer rc.Close()
		require.Equal(t, uint32(time.Now().Unix()), cache.keys.peekAtime(cache.getCacheKey(key)))
	})
}

func newTestCacheStore(dir string, conf *Config, uploader func(key, path string, force bool) bool) *diskCache {
	keyIndex, _ := NewKeyIndex(conf)
	c := &diskCache{
		dir:       dir,
		mode:      0600,
		capacity:  1 << 30,
		freeRatio: conf.FreeSpace,
		checksum:  conf.CacheChecksum,
		keys:      keyIndex,
		pending:   make(chan pendingFile, 10),
		pages:     make(map[string]*Page),
		uploader:  uploader,
		opTs:      make(map[time.Duration]func() error),
		scanned:   true,
	}
	c.state = newDCState(dcUnchanged, c)
	return c
}

func TestUploadStaging(t *testing.T) {
	conf := defaultConf
	conf.FreeSpace = 0.10
	conf.CacheEviction = EvictionNone

	for _, tc := range []struct {
		name   string
		br, fr float32
		want   int
	}{
		{"low space", 0.05, 0.20, 1},  // 5000 bytes needed, each block frees 1000 + 4096.
		{"low inodes", 0.20, 0.05, 2}, // 2 more free inodes needed out of 40.
		{"enough space and inodes", 0.20, 0.20, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var uploaded int
			s := newTestCacheStore(t.TempDir(), &conf, func(key, path string, force bool) bool {
				uploaded++
				return true
			})
			for i := range 10 {
				s.add(fmt.Sprintf("%d_0_1000", i), -1000, uint32(i*60))
			}

			s.uploadStaging(DiskFreeRatio{spaceCap: 100000, inodeCap: 40, br: tc.br, fr: tc.fr})
			require.Equal(t, tc.want, uploaded)
		})
	}
}
