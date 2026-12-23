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

//nolint:errcheck
package chunk

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/juicedata/juicefs/pkg/object"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func forgetSlice(store ChunkStore, sliceId uint64, size int) error {
	w := store.NewWriter(sliceId, 0)
	buf := bytes.Repeat([]byte{0x41}, size)
	if _, err := w.WriteAt(buf, 0); err != nil {
		return err
	}
	return w.Finish(size)
}

func testStore(t *testing.T, store ChunkStore) {
	writer := store.NewWriter(1, 0)
	data := []byte("hello world")
	if n, err := writer.WriteAt(data, 0); n != 11 || err != nil {
		t.Fatalf("write fail: %d %s", n, err)
	}
	offset := defaultConf.BlockSize - 3
	if n, err := writer.WriteAt(data, int64(offset)); err != nil || n != 11 {
		t.Fatalf("write fail: %d %s", n, err)
	}
	if err := writer.FlushTo(defaultConf.BlockSize + 3); err != nil {
		t.Fatalf("flush fail: %s", err)
	}
	size := offset + len(data)
	if err := writer.Finish(size); err != nil {
		t.Fatalf("finish fail: %s", err)
	}
	defer store.Remove(1, size)

	reader := store.NewReader(1, size)
	p := NewPage(make([]byte, 5))
	if n, err := reader.ReadAt(context.Background(), p, 6); n != 5 || err != nil {
		t.Fatalf("read failed: %d %s", n, err)
	} else if string(p.Data[:n]) != "world" {
		t.Fatalf("not expected: %s", string(p.Data[:n]))
	}
	p = NewPage(make([]byte, 5))
	if n, err := reader.ReadAt(context.Background(), p, 0); n != 5 || err != nil {
		t.Fatalf("read failed: %d %s", n, err)
	} else if string(p.Data[:n]) != "hello" {
		t.Fatalf("not expected: %s", string(p.Data[:n]))
	}
	p = NewPage(make([]byte, 20))
	if n, err := reader.ReadAt(context.Background(), p, offset); n != 11 || err != nil && err != io.EOF {
		t.Fatalf("read failed: %d %s", n, err)
	} else if string(p.Data[:n]) != "hello world" {
		t.Fatalf("not expected: %s", string(p.Data[:n]))
	}

	bsize := defaultConf.BlockSize / 2
	errs := make(chan error, 3)
	for i := 2; i < 5; i++ {
		go func(sliceId uint64) {
			if err := forgetSlice(store, sliceId, bsize); err != nil {
				errs <- err
				return
			}
			time.Sleep(time.Millisecond * 100) // waiting for flush
			errs <- store.Remove(sliceId, bsize)
		}(uint64(i))
	}
	for i := 0; i < 3; i++ {
		if err := <-errs; err != nil {
			t.Fatalf("test concurrent write failed: %s", err)
		}
	}
}

var defaultConf = Config{
	BlockSize:         1 << 20,
	CacheDir:          filepath.Join(os.TempDir(), fmt.Sprintf("diskCache-%d", os.Getpid())),
	CacheMode:         0600,
	CacheSize:         10 << 20,
	CacheChecksum:     CsNone,
	CacheScanInterval: time.Second * 300,
	MaxUpload:         1,
	MaxDownload:       200,
	MaxRetries:        10,
	PutTimeout:        time.Second,
	GetTimeout:        time.Second * 2,
	AutoCreate:        true,
	BufferSize:        10 << 20,
}

var ctx = context.Background()

func TestStoreDefault(t *testing.T) {
	mem, _ := object.CreateStorage("mem", "", "", "", "")
	_ = os.RemoveAll(defaultConf.CacheDir)
	store := NewCachedStore(mem, defaultConf, nil)
	shutdownOnCleanup(t, store)
	testStore(t, store)
	if used := store.UsedMemory(); used != 0 {
		t.Fatalf("used memory %d != expect 0", used)
	}
	if cnt, used := store.(*cachedStore).bcache.stats(); cnt != 0 || used != 0 {
		t.Fatalf("cache cnt %d used %d, expect both 0", cnt, used)
	}
}

func TestStoreMemCache(t *testing.T) {
	mem, _ := object.CreateStorage("mem", "", "", "", "")
	conf := defaultConf
	conf.CacheDir = "memory"
	store := NewCachedStore(mem, conf, nil)
	testStore(t, store)
	if used := store.UsedMemory(); used != 0 {
		t.Fatalf("used memory %d != expect 0", used)
	}
	if cnt, used := store.(*cachedStore).bcache.stats(); cnt != 0 || used != 0 {
		t.Fatalf("cache cnt %d used %d, expect both 0", cnt, used)
	}
}
func TestStoreCompressed(t *testing.T) {
	mem, _ := object.CreateStorage("mem", "", "", "", "")
	conf := defaultConf
	conf.Compress = "lz4"
	conf.AutoCreate = false
	store := NewCachedStore(mem, conf, nil)
	shutdownOnCleanup(t, store)
	testStore(t, store)
}

func TestStoreLimited(t *testing.T) {
	mem, _ := object.CreateStorage("mem", "", "", "", "")
	conf := defaultConf
	conf.UploadLimit = 1e6
	conf.DownloadLimit = 1e6
	store := NewCachedStore(mem, conf, nil)
	shutdownOnCleanup(t, store)
	testStore(t, store)
}

func TestStoreFull(t *testing.T) {
	mem, _ := object.CreateStorage("mem", "", "", "", "")
	conf := defaultConf
	conf.FreeSpace = 0.9999
	store := NewCachedStore(mem, conf, nil)
	shutdownOnCleanup(t, store)
	testStore(t, store)
}

func TestStoreSmallBuffer(t *testing.T) {
	mem, _ := object.CreateStorage("mem", "", "", "", "")
	conf := defaultConf
	conf.BufferSize = 1 << 20
	store := NewCachedStore(mem, conf, nil)
	shutdownOnCleanup(t, store)
	testStore(t, store)
}

type blockingStageCache struct {
	CacheManager
	started chan struct{}
	release chan struct{}
	removed chan string
	done    <-chan struct{}
}

func (c *blockingStageCache) cache(string, *Page, bool, bool) {}

func (c *blockingStageCache) stage(key string, data []byte, tierID uint8) (string, error) {
	path, err := c.CacheManager.stage(key, data, tierID)
	if err == nil {
		close(c.started)
		<-c.release
	}
	return path, err
}

func (c *blockingStageCache) removeStage(key string) error {
	select {
	case c.removed <- key:
	case <-c.done:
	}
	return c.CacheManager.removeStage(key)
}

func TestWritebackAfterShutdown(t *testing.T) {
	for _, delay := range []time.Duration{0, time.Hour} {
		t.Run(delay.String(), func(t *testing.T) {
			mem, err := object.CreateStorage("mem", "", "", "", "")
			require.NoError(t, err)
			conf := defaultConf
			conf.CacheDir = t.TempDir()
			conf.Writeback = true
			conf.UploadDelay = delay
			conf.SelfCheck("test")
			store := NewCachedStore(mem, conf, nil).(*cachedStore)
			shutdownOnCleanup(t, store)

			// Buffered data must not enter staging after the store closes.
			w := store.NewWriter(42, 0)
			_, err = w.WriteAt([]byte("data"), 0)
			require.NoError(t, err)
			Shutdown(store)
			require.ErrorIs(t, w.Finish(4), errStoreClosed)
			key := sliceForRead(42, 4, store).key(0)
			require.False(t, store.isPendingValid(key))
			require.NoFileExists(t, filepath.Join(conf.CacheDir, stagingDir, key))
		})
	}
}

func TestShutdownWaitsForWritebackStaging(t *testing.T) {
	mem, err := object.CreateStorage("mem", "", "", "", "")
	require.NoError(t, err)
	conf := defaultConf
	conf.CacheDir = t.TempDir()
	conf.Writeback = true
	conf.UploadDelay = time.Hour
	conf.PutTimeout = 5 * time.Second
	conf.SelfCheck("test")
	store := NewCachedStore(mem, conf, nil).(*cachedStore)
	shutdownOnCleanup(t, store)
	cache := &blockingStageCache{
		CacheManager: store.bcache,
		started:      make(chan struct{}),
		release:      make(chan struct{}),
		removed:      make(chan string, 1),
	}
	store.bcache = cache
	release := sync.OnceFunc(func() { close(cache.release) })
	defer release()

	written := make(chan error, 1)
	go func() { written <- forgetSlice(store, 42, 4) }()
	select {
	case <-cache.started:
	case <-time.After(time.Second):
		t.Fatal("staging did not start")
	}
	assert.False(t, CanRestart(store))
	closed := make(chan struct{})
	go func() { Shutdown(store); close(closed) }()
	select {
	case <-closed:
		t.Fatal("store closed during staging")
	case <-time.After(50 * time.Millisecond):
	}
	release()
	select {
	case <-closed:
	case <-time.After(time.Second):
		t.Fatal("shutdown waited for a delayed upload")
	}
	select {
	case err := <-written:
		require.NoError(t, err)
	case <-time.After(time.Second):
		t.Fatal("staged write was not acknowledged")
	}
	key := sliceForRead(42, 4, store).key(0)
	require.True(t, store.isPendingValid(key))
	_, err = mem.Head(ctx, key)
	require.ErrorIs(t, err, os.ErrNotExist)
}

func TestWritebackStageTimeoutRemovesLateStage(t *testing.T) {
	// With no compression the fallback PUT shares its input with staging.
	for _, algo := range []string{"none", "lz4", "zstd"} {
		t.Run(algo, func(t *testing.T) { testWritebackStageTimeout(t, algo) })
	}
}

func testWritebackStageTimeout(t *testing.T, algo string) {
	mem, err := object.CreateStorage("mem", "", "", "", "")
	require.NoError(t, err)
	conf := defaultConf
	conf.CacheDir = t.TempDir()
	conf.Compress = algo
	conf.Writeback = true
	conf.UploadDelay = time.Hour
	conf.PutTimeout = 200 * time.Millisecond
	conf.SelfCheck("test")
	store := NewCachedStore(mem, conf, nil).(*cachedStore)
	shutdownOnCleanup(t, store)

	// Leave a valid delayed write in the same directory as the timed-out one.
	require.NoError(t, forgetSlice(store, 124, 4))
	retained := sliceForRead(124, 4, store).key(0)
	_, err = mem.Head(ctx, retained)
	require.ErrorIs(t, err, os.ErrNotExist)

	cache := &blockingStageCache{
		CacheManager: store.bcache,
		started:      make(chan struct{}),
		release:      make(chan struct{}),
		done:         t.Context().Done(),
		removed:      make(chan string), // Hold removeStage until the test receives the key.
	}
	store.bcache = cache
	release := sync.OnceFunc(func() { close(cache.release) })
	defer release()
	writer := store.NewWriter(123, 0)
	data := []byte("late")
	_, err = writer.WriteAt(data, 0)
	require.NoError(t, err)
	done := make(chan error, 1)
	go func() { done <- writer.Finish(len(data)) }()

	select {
	case <-cache.started:
	case <-time.After(time.Second):
		t.Fatal("stage did not start")
	}
	select {
	case err = <-done:
		require.NoError(t, err)
	case <-time.After(time.Second):
		t.Fatal("direct upload did not finish after stage timeout")
	}

	// Simulate another client deleting the fallback PUT before staging returns.
	abandoned := sliceForRead(123, len(data), store).key(0)
	require.FileExists(t, filepath.Join(conf.CacheDir, stagingDir, abandoned))
	_, err = mem.Head(ctx, abandoned)
	require.NoError(t, err)
	require.NoError(t, mem.Delete(ctx, abandoned))
	_, err = mem.Head(ctx, abandoned)
	require.ErrorIs(t, err, os.ErrNotExist)

	assert.False(t, CanRestart(store))
	release()
	drained := make(chan struct{})
	go func() { Drain(store); close(drained) }()
	select {
	case <-drained:
		t.Error("store drained before late staging cleanup")
	case <-time.After(50 * time.Millisecond):
	}
	select {
	case key := <-cache.removed:
		require.Equal(t, abandoned, key)
	case <-time.After(time.Second):
		t.Fatal("late stage was not removed")
	}
	select {
	case <-drained:
		require.True(t, CanRestart(store))
	case <-time.After(time.Second):
		t.Fatal("store did not drain after late staging cleanup")
	}
	Shutdown(store)
	require.NoFileExists(t, filepath.Join(conf.CacheDir, stagingDir, abandoned))
	retainedPath := filepath.Join(conf.CacheDir, stagingDir, retained)
	require.FileExists(t, retainedPath)

	// Only the retained block should be uploaded when the cache reopens.
	conf.UploadDelay = 0
	reopened := NewCachedStore(mem, conf, nil).(*cachedStore)
	shutdownOnCleanup(t, reopened)
	defer Shutdown(reopened)
	require.Eventually(t, func() bool {
		_, err := os.Stat(retainedPath)
		return os.IsNotExist(err)
	}, 5*time.Second, 10*time.Millisecond)
	// Bypass the local cache so a cache hit cannot hide a missing upload.
	got := NewPage(make([]byte, 4))
	defer got.Release()
	require.NoError(t, reopened.load(ctx, retained, got, false, false))
	require.Equal(t, []byte("AAAA"), got.Data)
	_, err = mem.Head(ctx, abandoned)
	require.ErrorIs(t, err, os.ErrNotExist)
}

func TestStoreAsync(t *testing.T) {
	for _, writeback := range []bool{false, true} {
		t.Run(fmt.Sprintf("writeback=%t", writeback), func(t *testing.T) {
			mem, err := object.CreateStorage("mem", "", "", "", "")
			require.NoError(t, err)
			conf := defaultConf
			conf.CacheDir = t.TempDir()
			conf.Writeback = writeback
			key := "chunks/0/0/123_0_4"
			p := filepath.Join(conf.CacheDir, stagingDir, key)
			require.NoError(t, os.MkdirAll(filepath.Dir(p), 0744))
			require.NoError(t, os.WriteFile(p, []byte("good"), 0600))
			store := NewCachedStore(mem, conf, nil).(*cachedStore)
			shutdownOnCleanup(t, store)
			if !writeback {
				cache := store.bcache.(*cacheManager)
				for _, force := range []bool{false, true} {
					require.False(t, cache.stores[0].uploader(key, p, force))
				}
				require.Eventually(t, func() bool {
					return toFloat64(cache.metrics.stageBlocks) == 1 && toFloat64(cache.metrics.stageBlockBytes) == 4
				}, time.Second, time.Millisecond*10)
				store.pendingMutex.Lock()
				pending := len(store.pendingKeys)
				store.pendingMutex.Unlock()
				require.Zero(t, pending)
				require.Empty(t, store.pendingCh)
				data, err := os.ReadFile(p)
				require.NoError(t, err)
				require.Equal(t, "good", string(data))
				_, err = mem.Head(ctx, key)
				require.Error(t, err)
			} else {
				require.Eventually(t, func() bool {
					_, err := mem.Head(ctx, key)
					return err == nil
				}, time.Second, time.Millisecond*10)
				in, err := mem.Get(ctx, key, 0, -1)
				require.NoError(t, err)
				defer in.Close()
				data, err := io.ReadAll(in)
				require.NoError(t, err)
				require.Equal(t, "good", string(data))
				require.Eventually(t, func() bool {
					_, err := os.Stat(p)
					return os.IsNotExist(err)
				}, time.Second, time.Millisecond*10)
			}
			testStore(t, store)
		})
	}
}

func TestForceUpload(t *testing.T) {
	blob, _ := object.CreateStorage("mem", "", "", "", "")
	config := defaultConf
	_ = os.RemoveAll(config.CacheDir)
	config.Writeback = true
	config.WritebackThresholdSize = config.BlockSize + 1
	config.UploadDelay = time.Hour
	config.BlockSize = 4 << 20
	store := NewCachedStore(blob, config, nil)
	shutdownOnCleanup(t, store)
	cleanCache := func() {
		rSlice := sliceForRead(1, 1024, store.(*cachedStore))
		for _, i := range rSlice.blockIndexes(nil) {
			store.(*cachedStore).bcache.remove(rSlice.key(i), true)
		}
	}
	readSlice := func(id uint64, length int) error {
		p := NewPage(make([]byte, length))
		r := store.NewReader(id, length)
		_, err := r.ReadAt(context.Background(), p, 0)
		return err
	}

	// write to cache
	w := store.NewWriter(1, 0)
	if _, err := w.WriteAt(make([]byte, 1024), 0); err != nil {
		t.Fatalf("write fail: %s", err)
	}
	if err := w.Finish(1024); err != nil {
		t.Fatalf("write fail: %s", err)
	}
	cleanCache()
	if readSlice(1, 1024) == nil {
		t.Fatalf("read slice 1 should fail")
	}

	// write to os
	w = store.NewWriter(2, 0)
	w.SetWriteback(false)
	if _, err := w.WriteAt(make([]byte, 1024), 0); err != nil {
		t.Fatalf("write fail: %s", err)
	}
	if err := w.Finish(1024); err != nil {
		t.Fatalf("write fail: %s", err)
	}
	cleanCache()
	if readSlice(2, 1024) != nil {
		t.Fatalf("check slice 2 should success")
	}
}

func TestStoreDelayed(t *testing.T) {
	mem, _ := object.CreateStorage("mem", "", "", "", "")
	conf := defaultConf
	conf.Writeback = true
	conf.UploadDelay = time.Millisecond * 200
	store := NewCachedStore(mem, conf, nil)
	shutdownOnCleanup(t, store)
	time.Sleep(time.Second) // waiting for cache scanned
	testStore(t, store)
	if err := forgetSlice(store, 10, 1024); err != nil {
		t.Fatalf("forge slice 10 1024: %s", err)
	}
	defer store.Remove(10, 1024)
	time.Sleep(time.Second) // waiting for upload
	if _, err := mem.Head(ctx, "chunks/0/0/10_0_1024"); err != nil {
		t.Fatalf("head object 10_0_1024: %s", err)
	}
}

func TestStoreMultiBuckets(t *testing.T) {
	mem, _ := object.CreateStorage("mem", "", "", "", "")
	conf := defaultConf
	conf.HashPrefix = true
	store := NewCachedStore(mem, conf, nil)
	shutdownOnCleanup(t, store)
	testStore(t, store)
}

func TestFillCache(t *testing.T) {
	mem, _ := object.CreateStorage("mem", "", "", "", "")
	conf := defaultConf
	conf.CacheSize = 10 << 20
	conf.FreeSpace = 0.01
	_ = os.RemoveAll(conf.CacheDir)
	store := NewCachedStore(mem, conf, nil)
	shutdownOnCleanup(t, store)
	if err := forgetSlice(store, 10, 1024); err != nil {
		t.Fatalf("forge slice 10 1024: %s", err)
	}
	defer store.Remove(10, 1024)
	bsize := conf.BlockSize
	if err := forgetSlice(store, 11, bsize); err != nil {
		t.Fatalf("forge slice 11 %d: %s", bsize, err)
	}
	defer store.Remove(11, bsize)

	time.Sleep(time.Millisecond * 100) // waiting for flush
	bcache := store.(*cachedStore).bcache
	if cnt, used := bcache.stats(); cnt != 1 || used != 1024+4096 { // only chunk 10 cached
		t.Fatalf("cache cnt %d used %d, expect cnt 1 used 5120", cnt, used)
	}
	if err := store.FillCache(10, 1024, nil); err != nil {
		t.Fatalf("fill cache 10 1024: %s", err)
	}
	if err := store.FillCache(11, uint32(bsize), nil); err != nil {
		t.Fatalf("fill cache 11 %d: %s", bsize, err)
	}
	time.Sleep(time.Second)
	expect := int64(1024 + 4096 + bsize + 4096)
	if cnt, used := bcache.stats(); cnt != 2 || used != expect {
		t.Fatalf("cache cnt %d used %d, expect cnt 2 used %d", cnt, used, expect)
	}

	var missBytes uint64
	handler := func(exists bool, loc string, size int) {
		if !exists {
			missBytes += uint64(size)
		}
	}
	// check
	err := store.CheckCache(10, 1024, nil, handler)
	assert.Nil(t, err)
	assert.Equal(t, uint64(0), missBytes)

	missBytes = 0
	err = store.CheckCache(11, uint32(bsize), nil, handler)
	assert.Nil(t, err)
	assert.Equal(t, uint64(0), missBytes)

	// evict slice 11
	err = store.EvictCache(11, uint32(bsize), nil)
	assert.Nil(t, err)

	// stat
	if cnt, used := bcache.stats(); cnt != 1 || used != 1024+4096 { // only chunk 10 cached
		t.Fatalf("cache cnt %d used %d, expect cnt 1 used 5120", cnt, used)
	}

	// check again
	missBytes = 0
	err = store.CheckCache(11, uint32(bsize), nil, handler)
	assert.Nil(t, err)
	assert.Equal(t, uint64(bsize), missBytes)
}

func BenchmarkCachedRead(b *testing.B) {
	blob, _ := object.CreateStorage("mem", "", "", "", "")
	config := defaultConf
	config.BlockSize = 4 << 20
	store := NewCachedStore(blob, config, nil)
	w := store.NewWriter(1, 0)
	if _, err := w.WriteAt(make([]byte, 1024), 0); err != nil {
		b.Fatalf("write fail: %s", err)
	}
	if err := w.Finish(1024); err != nil {
		b.Fatalf("write fail: %s", err)
	}
	time.Sleep(time.Millisecond * 100)
	p := NewPage(make([]byte, 1024))
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		r := store.NewReader(1, 1024)
		if n, err := r.ReadAt(context.Background(), p, 0); err != nil || n != 1024 {
			b.FailNow()
		}
	}
}

func BenchmarkUncachedRead(b *testing.B) {
	blob, _ := object.CreateStorage("mem", "", "", "", "")
	config := defaultConf
	config.BlockSize = 4 << 20
	config.CacheSize = 0
	store := NewCachedStore(blob, config, nil)
	w := store.NewWriter(2, 0)
	if _, err := w.WriteAt(make([]byte, 1024), 0); err != nil {
		b.Fatalf("write fail: %s", err)
	}
	if err := w.Finish(1024); err != nil {
		b.Fatalf("write fail: %s", err)
	}
	p := NewPage(make([]byte, 1024))
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		r := store.NewReader(2, 1024)
		if n, err := r.ReadAt(context.Background(), p, 0); err != nil || n != 1024 {
			b.FailNow()
		}
	}
}

type dStore struct {
	object.ObjectStorage
	cnt int32
}

func (s *dStore) Get(ctx context.Context, key string, off, limit int64, getters ...object.AttrGetter) (io.ReadCloser, error) {
	atomic.AddInt32(&s.cnt, 1)
	return nil, errors.New("not found")
}

func TestStoreRetry(t *testing.T) {
	s := &dStore{}
	cs := NewCachedStore(s, defaultConf, nil)
	shutdownOnCleanup(t, cs)
	p := NewPage(nil)
	defer p.Release()
	cs.(*cachedStore).load(context.TODO(), "non", p, false, false) // wont retry
	require.Equal(t, int32(1), s.cnt)
}

func TestBlockIndexes(t *testing.T) {
	conf := defaultConf
	conf.BlockSize = 1 << 20 // 1MiB
	store := &cachedStore{conf: conf}
	const size = 4 << 20 // 4 blocks

	cases := []struct {
		name   string
		length int
		parts  []Range
		expect []int
	}{
		{"nil parts select every block", size, nil, []int{0, 1, 2, 3}},
		{"one part inside a block", size, []Range{{Off: 10, Len: 10}}, []int{0}},
		{"part spanning two blocks", size, []Range{{Off: (1 << 20) - 1, Len: 2}}, []int{0, 1}},
		{"last block only", size, []Range{{Off: 3 << 20, Len: 5}}, []int{3}},
		// two parts in the same block must not process it twice
		{"same block once", size, []Range{{Off: 0, Len: 10}, {Off: 1000, Len: 10}}, []int{0}},
		{"adjacent parts sharing a block", size, []Range{{Off: 0, Len: 1 << 20}, {Off: 1 << 20, Len: 10}}, []int{0, 1}},
		{"part beyond the object is clipped", size, []Range{{Off: 3 << 20, Len: 100 << 20}}, []int{3}},
		{"part starting past the end", size, []Range{{Off: 8 << 20, Len: 10}}, nil},
		{"empty part", size, []Range{{Off: 0, Len: 0}}, nil},
		{"zero length object", 0, nil, nil},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			r := sliceForRead(1, c.length, store)
			if got := r.blockIndexes(c.parts); !reflect.DeepEqual(got, c.expect) {
				t.Fatalf("blockIndexes(%v) = %v, want %v", c.parts, got, c.expect)
			}
		})
	}
}

// lateBody blocks on the first Read, so io.ReadFull stays pending past get-timeout.
type lateBody struct {
	data    []byte
	off     int
	blocked bool
}

func (b *lateBody) Read(p []byte) (int, error) {
	if !b.blocked {
		b.blocked = true
		time.Sleep(50 * time.Millisecond)
	}
	if b.off >= len(b.data) {
		return 0, io.EOF
	}
	n := copy(p, b.data[b.off:])
	b.off += n
	return n, nil
}

func (b *lateBody) Close() error { return nil }

// lateStore completes a GET just after the caller gave up: it ignores cancellation and
// returns success a hair after get-timeout, with a body that has no bytes ready yet.
type lateStore struct {
	object.ObjectStorage
	data  []byte
	delay time.Duration
	seq   atomic.Int64
}

func (s *lateStore) Get(ctx context.Context, key string, off, limit int64, getters ...object.AttrGetter) (io.ReadCloser, error) {
	time.Sleep(s.delay + time.Duration(s.seq.Add(1)%400)*time.Microsecond)
	return &lateBody{data: s.data}, nil
}

// Regression: a fetch abandoned by WithTimeout used to assign load's named return err,
// so a late `err = nil` could turn the timeout into a success and hand out a pooled page
// this read never filled - the block that previously occupied it. The page is pre-filled
// to stand in for that residue: a successful ReadAt must hold the requested block.
func TestReadAtNeverReportsSuccessWithUnfilledBuffer(t *testing.T) {
	const (
		bs          = 64 << 10
		iterations  = 400
		concurrency = 16
	)
	want := bytes.Repeat([]byte{'b'}, bs)
	residue := bytes.Repeat([]byte{'a'}, bs) // another block's bytes, left in a pooled page

	mem, _ := object.CreateStorage("mem", "", "", "", "")
	conf := defaultConf
	conf.BlockSize = bs
	conf.CacheDir = t.TempDir()
	conf.GetTimeout = 5 * time.Millisecond
	conf.MaxRetries = 1
	slow := &lateStore{ObjectStorage: mem, data: want, delay: conf.GetTimeout}
	store := NewCachedStore(slow, conf, nil)
	shutdownOnCleanup(t, store)

	var bad, ok, failed atomic.Int64
	var wg sync.WaitGroup
	for g := 0; g < concurrency; g++ {
		wg.Add(1)
		go func(g int) {
			defer wg.Done()
			for i := 0; i < iterations; i++ {
				sliceID := uint64(g*iterations + i + 1) // distinct key => one load per read
				page := NewOffPage(bs)
				copy(page.Data, residue)
				n, err := store.NewReader(sliceID, bs).ReadAt(context.Background(), page, 0)
				switch {
				case err != nil:
					failed.Add(1)
				case !bytes.Equal(page.Data[:n], want[:n]):
					bad.Add(1)
				default:
					ok.Add(1)
				}
				page.Release()
			}
		}(g)
	}
	wg.Wait()

	t.Logf("reads: ok=%d failed=%d CORRUPT=%d", ok.Load(), failed.Load(), bad.Load())
	require.Zero(t, bad.Load(), "ReadAt reported success but delivered another block's bytes")
}

type pendingWritebackStore struct {
	object.ObjectStorage
	started                  chan string
	release, retried, closed chan struct{}
	puts, deletes            atomic.Int32
}

func (b *pendingWritebackStore) Put(_ context.Context, key string, r io.Reader, a ...object.AttrGetter) error {
	n := b.puts.Add(1)
	if n == 1 {
		b.started <- key
		<-b.release
	}
	err := b.ObjectStorage.Put(context.Background(), key, r, a...)
	if n == 2 && err == nil {
		close(b.retried)
	}
	return err
}

func (b *pendingWritebackStore) Delete(ctx context.Context, key string, a ...object.AttrGetter) error {
	b.deletes.Add(1)
	return b.ObjectStorage.Delete(ctx, key, a...)
}

func (b *pendingWritebackStore) Shutdown() { close(b.closed) }

func TestAbortReleasesUnsubmittedPages(t *testing.T) {
	mem, err := object.CreateStorage("mem", "", "", "", "")
	require.NoError(t, err)
	b := &pendingWritebackStore{ObjectStorage: mem, started: make(chan string, 1), release: make(chan struct{}), closed: make(chan struct{})}
	const size = 256 << 10
	store := NewCachedStore(b, Config{BlockSize: size, MaxUpload: 1, CacheDir: "memory", Compress: "none"}, nil)
	defer Shutdown(store)
	release := sync.OnceFunc(func() { close(b.release) })
	defer release()

	w, err := NewCompactionWriter(store, 42, 0)
	require.NoError(t, err)
	abort := sync.OnceFunc(w.Abort)
	defer abort()
	_, err = w.WriteAt(make([]byte, 2*size), 0)
	require.NoError(t, err)
	require.NoError(t, w.FlushTo(size))
	select {
	case <-b.started:
	case <-time.After(5 * time.Second):
		t.Fatal("first PUT did not start")
	}
	// A sparse compaction can fail a read with a large hole still buffered.
	// Keeping those pages until the PUT returns stalls the memory throttle.
	pending := w.(*wSlice).pages[1][0]
	abort()
	require.Empty(t, pending.Data, "unsubmitted page still held by abort cleanup")
	require.False(t, CanRestart(store))
	require.Zero(t, b.deletes.Load())
	release()
	Drain(store)
	require.Equal(t, int32(1), b.deletes.Load())
}

func TestShutdownWaitsForWritebackCleanup(t *testing.T) {
	for _, tc := range []struct {
		delay time.Duration
		retry bool
	}{{0, false}, {0, true}, {100 * time.Millisecond, false}, {100 * time.Millisecond, true}} {
		t.Run(fmt.Sprintf("delay=%s/retry=%t", tc.delay, tc.retry), func(t *testing.T) {
			mem, err := object.CreateStorage("mem", "", "", "", "")
			require.NoError(t, err)
			b := &pendingWritebackStore{ObjectStorage: mem, started: make(chan string, 1), release: make(chan struct{}), retried: make(chan struct{}), closed: make(chan struct{})}
			release := sync.OnceFunc(func() { close(b.release) })
			defer release()
			conf := Config{CacheDir: t.TempDir(), AutoCreate: true, CacheSize: 64 << 20, BlockSize: 256 << 10,
				BufferSize: 64 << 20, Writeback: true, CacheFullBlock: true, UploadDelay: tc.delay,
				MaxUpload: 1, MaxDownload: 1, CacheScanInterval: time.Hour, Compress: "lz4", PutTimeout: 5 * time.Second}
			if tc.retry {
				conf.PutTimeout = 150 * time.Millisecond
			}
			conf.SelfCheck("test")
			store := NewCachedStore(b, conf, nil)
			shutdownOnCleanup(t, store)
			require.NoError(t, forgetSlice(store, 42, conf.BlockSize))
			var key string
			select {
			case key = <-b.started:
			case <-time.After(4 * time.Second):
				t.Fatal("writeback not started")
			}
			require.NoError(t, store.Remove(42, conf.BlockSize))
			if tc.retry {
				select {
				case <-b.retried:
				case <-time.After(4 * time.Second):
					t.Fatal("PUT retry did not finish")
				}
			}
			if tc.retry && tc.delay > 0 {
				// The only uploader must keep draining unrelated staged blocks
				// while the original PUT is still running.
				require.NoError(t, forgetSlice(store, 43, conf.BlockSize))
				next := sliceForRead(43, conf.BlockSize, store.(*cachedStore)).key(0)
				require.Eventually(t, func() bool {
					_, err := mem.Head(context.Background(), next)
					return err == nil
				}, 2*time.Second, 10*time.Millisecond)
			}
			require.False(t, CanRestart(store))
			go Shutdown(store)
			select {
			case <-b.closed:
				t.Fatal("closed before pending upload")
			case <-time.After(50 * time.Millisecond):
			}
			release()
			select {
			case <-b.closed:
			case <-time.After(4 * time.Second):
				t.Fatal("shutdown stalled")
			}
			require.Equal(t, int32(2), b.deletes.Load())
			_, err = mem.Head(context.Background(), key)
			require.ErrorIs(t, err, os.ErrNotExist)
		})
	}
}

type blockedReadStore struct {
	object.ObjectStorage
	reading, release, closed chan struct{}
	bodyClosed               atomic.Bool
}

func (s *blockedReadStore) Get(context.Context, string, int64, int64, ...object.AttrGetter) (io.ReadCloser, error) {
	return s, nil
}

func (s *blockedReadStore) Read([]byte) (int, error) {
	close(s.reading)
	<-s.release
	return 0, io.EOF
}
func (s *blockedReadStore) Close() error { s.bodyClosed.Store(true); return nil }
func (s *blockedReadStore) Shutdown()    { close(s.closed) }

func TestShutdownWaitsForTimedOutRead(t *testing.T) {
	for _, algo := range []string{"none", "lz4"} {
		t.Run(algo, func(t *testing.T) {
			b := &blockedReadStore{reading: make(chan struct{}), release: make(chan struct{}), closed: make(chan struct{})}
			release := sync.OnceFunc(func() { close(b.release) })
			defer release()
			conf := Config{CacheDir: "memory", BlockSize: 256 << 10, MaxUpload: 1, MaxDownload: 1, Compress: algo, GetTimeout: 100 * time.Millisecond}
			s := NewCachedStore(b, conf, nil)
			p := NewOffPage(4096)
			defer p.Release()
			_, err := s.NewReader(9, 4096).ReadAt(context.Background(), p, 0)
			require.Error(t, err)
			select {
			case <-b.reading:
			case <-time.After(time.Second):
				t.Fatal("reader not started")
			}
			require.False(t, CanRestart(s))
			go Shutdown(s)
			select {
			case <-b.closed:
				t.Fatal("closed with a live response body")
			case <-time.After(50 * time.Millisecond):
			}
			release()
			select {
			case <-b.closed:
			case <-time.After(time.Second):
				t.Fatal("store did not close")
			}
			require.True(t, b.bodyClosed.Load())
			_, err = s.NewReader(10, 4096).ReadAt(context.Background(), p, 0)
			require.ErrorContains(t, err, "chunk store")
		})
	}
}
