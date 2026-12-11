/*
 * JuiceFS, Copyright 2026 Juicedata, Inc.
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

package vfs

import (
	"bytes"
	"context"
	"io"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/juicedata/juicefs/pkg/chunk"
	"github.com/juicedata/juicefs/pkg/meta"
	"github.com/juicedata/juicefs/pkg/object"
	"github.com/juicedata/juicefs/pkg/utils"
	"github.com/stretchr/testify/require"
)

const readerRefreshSize = 64 << 10

type readerRefreshMeta struct {
	meta.Meta
	updated atomic.Bool
}

func (m *readerRefreshMeta) Read(ctx meta.Context, ino meta.Ino, index uint32, slices *[]meta.Slice) syscall.Errno {
	id := uint64(1)
	if ino == 10 && m.updated.Load() {
		id = 2
	}
	*slices = []meta.Slice{{Id: id, Size: readerRefreshSize, Len: readerRefreshSize}}
	return 0
}

type readerRefreshStorage struct {
	object.ObjectStorage
	entered chan struct{}
	resume  chan struct{}
	oldGets atomic.Int32
}

func (s *readerRefreshStorage) Get(ctx context.Context, key string, off, limit int64, getters ...object.AttrGetter) (io.ReadCloser, error) {
	if key == "chunks/0/0/1_0_65536" && s.oldGets.Add(1) == 1 {
		close(s.entered)
		select {
		case <-s.resume:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	return s.ObjectStorage.Get(ctx, key, off, limit, getters...)
}

// Inodes 10 and 11 initially share slice 1, as after clone/copy_file_range.
// Updating inode 10's metadata while its old GET is in flight forces VFS to
// refresh the in-flight reader. Inode 11 must retain 'a'.
func TestReaderRefreshKeepsSharedSliceUnchanged(t *testing.T) {
	blob, err := object.CreateStorage("mem", "", "", "", "")
	if err != nil {
		t.Fatal(err)
	}
	oldData := bytes.Repeat([]byte{'a'}, readerRefreshSize)
	newData := bytes.Repeat([]byte{'b'}, readerRefreshSize)
	ctx := context.Background()
	for key, data := range map[string][]byte{
		"chunks/0/0/1_0_65536": oldData,
		"chunks/0/0/2_0_65536": newData,
	} {
		if err := blob.Put(ctx, key, bytes.NewReader(data)); err != nil {
			t.Fatal(err)
		}
	}
	gate := &readerRefreshStorage{ObjectStorage: blob, entered: make(chan struct{}), resume: make(chan struct{})}
	m := &readerRefreshMeta{}
	conf := &Config{Meta: meta.DefaultConf(), Chunk: &chunk.Config{
		BlockSize: 4 << 20, Compress: "none", MaxUpload: 2, MaxDownload: 16,
		BufferSize: 30 << 20, CacheSize: 1 << 20, CacheDir: "memory", CacheFullBlock: true,
	}}
	store := chunk.NewCachedStore(gate, *conf.Chunk, nil)
	r := &dataReader{m: m, store: store, files: make(map[Ino]*fileReader),
		blockSize: uint64(conf.Chunk.BlockSize), bufferSize: int64(conf.Chunk.BufferSize),
		maxRequests: 1, maxRetries: 3}
	a := r.Open(10, readerRefreshSize)
	b := r.Open(11, readerRefreshSize)
	type result struct {
		n   int
		err syscall.Errno
	}
	gotA := make([]byte, readerRefreshSize)
	done := make(chan result, 1)
	readDone := make(chan struct{})
	t.Cleanup(func() {
		defer store.EvictCache(1, readerRefreshSize, nil)
		defer store.EvictCache(2, readerRefreshSize, nil)
		select {
		case <-gate.resume:
		default:
			close(gate.resume)
		}
		a.Close(meta.Background())
		b.Close(meta.Background())
		awaitReaderTest(t, readDone)
	})
	go func() {
		defer close(readDone)
		n, err := a.Read(meta.Background(), 0, gotA)
		done <- result{n, err}
	}()
	select {
	case <-gate.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("old slice GET did not start")
	}
	m.updated.Store(true)
	r.Invalidate(10, 0, readerRefreshSize)
	close(gate.resume)
	select {
	case result := <-done:
		if result.err != 0 || result.n != readerRefreshSize || !bytes.Equal(gotA, newData) {
			t.Fatalf("refreshed source: n=%d err=%s matches new data=%v", result.n, result.err, bytes.Equal(gotA, newData))
		}
	case <-time.After(5 * time.Second):
		t.Fatal("refreshed source read did not complete")
	}
	gotB := make([]byte, readerRefreshSize)
	n, eno := b.Read(meta.Background(), 0, gotB)
	if eno != 0 || n != readerRefreshSize {
		t.Fatalf("shared file read: n=%d err=%s", n, eno)
	}
	if !bytes.Equal(gotB, oldData) {
		t.Fatalf("shared file expected old 'a', got first byte %q; old object GETs=%d", gotB[0], gate.oldGets.Load())
	}
	if gate.oldGets.Load() != 1 {
		t.Fatalf("expected shared file to use cached old slice, GETs=%d", gate.oldGets.Load())
	}
}

type readerTestMeta struct {
	meta.Meta
	read func() ([]meta.Slice, syscall.Errno)
}

func (m *readerTestMeta) Read(_ meta.Context, _ meta.Ino, _ uint32, slices *[]meta.Slice) syscall.Errno {
	var err syscall.Errno
	*slices, err = m.read()
	return err
}

func (m *readerTestMeta) InvalidateChunkCache(meta.Context, meta.Ino, uint32) syscall.Errno {
	return 0
}

type readerTestStore struct {
	chunk.ChunkStore
	read func(*chunk.Page, int) (int, error)
}

func (s *readerTestStore) NewReader(uint64, int) chunk.Reader { return s }

func (s *readerTestStore) ReadAt(_ context.Context, p *chunk.Page, off int) (int, error) {
	return s.read(p, off)
}

func (s *readerTestStore) ReadCachedAt([]byte, int) (int, bool) { return 0, false }

type readerTestGate struct {
	entered chan struct{}
	resume  chan struct{}
	once    sync.Once
}

func newReaderTestGate(t *testing.T) *readerTestGate {
	g := &readerTestGate{entered: make(chan struct{}), resume: make(chan struct{})}
	t.Cleanup(g.open)
	return g
}

func (g *readerTestGate) block() {
	close(g.entered)
	<-g.resume
}

func (g *readerTestGate) open() { g.once.Do(func() { close(g.resume) }) }

func awaitReaderTest(t *testing.T, done <-chan struct{}) {
	t.Helper()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for reader")
	}
}

const readerTestSize = 4096

func readerTestSlices() []meta.Slice {
	return []meta.Slice{{Id: 1, Size: readerTestSize, Len: readerTestSize}}
}

func newReaderTestFile(t *testing.T, m *readerTestMeta, store chunk.ChunkStore, length uint64) (*fileReader, func()) {
	t.Helper()
	r := &dataReader{m: m, store: store, files: make(map[Ino]*fileReader),
		blockSize: readerTestSize, bufferSize: 64 << 20, maxRequests: 1, maxRetries: 3}
	f := r.Open(10, length).(*fileReader)
	var once sync.Once
	closeFile := func() { once.Do(func() { f.Close(meta.Background()) }) }
	t.Cleanup(closeFile)
	return f, closeFile
}

func startReaderTestSlice(f *fileReader, off uint64) *sliceReader {
	f.Lock()
	defer f.Unlock()
	return f.newSlice(&frange{off, readerTestSize})
}

func awaitReaderTestSlice(t *testing.T, f *fileReader, s *sliceReader) {
	t.Helper()
	f.Lock()
	defer f.Unlock()
	for s.state != READY {
		require.Zero(t, f.err)
		if s.cond.WaitWithTimeout(5*time.Second) && s.state != READY {
			t.Fatalf("reader did not become ready: %s", s.state)
		}
	}
}

func TestReaderRetryIgnoresTimedOutWrite(t *testing.T) {
	late := newReaderTestGate(t)
	lateDone := make(chan struct{})
	var calls atomic.Int32
	m := &readerTestMeta{read: func() ([]meta.Slice, syscall.Errno) { return readerTestSlices(), 0 }}
	store := &readerTestStore{read: func(p *chunk.Page, _ int) (int, error) {
		if calls.Add(1) == 1 {
			p.Acquire() // the timed-out GET keeps writing after load returns
			go func() {
				defer close(lateDone)
				late.block()
				copy(p.Data, bytes.Repeat([]byte{'c'}, len(p.Data)))
				p.Release()
			}()
			return 0, utils.ErrFuncTimeout
		}
		copy(p.Data, bytes.Repeat([]byte{'b'}, len(p.Data)))
		return len(p.Data), nil
	}}
	before := readBufferUsed.Load()
	f, closeFile := newReaderTestFile(t, m, store, readerTestSize)
	s := startReaderTestSlice(f, 0)
	awaitReaderTestSlice(t, f, s)
	late.open()
	awaitReaderTest(t, lateDone)
	f.Lock()
	data := bytes.Clone(s.page.Data)
	f.Unlock()
	require.Equal(t, bytes.Repeat([]byte{'b'}, readerTestSize), data)
	require.Equal(t, before+readerTestSize, readBufferUsed.Load())
	closeFile()
	require.Equal(t, before, readBufferUsed.Load())
}

// Readers arriving while a READY slice refreshes its metadata must not see the old data.
func TestReaderReadyInvalidationWaitsForRefresh(t *testing.T) {
	refresh := newReaderTestGate(t)
	var metaCalls, dataCalls atomic.Int32
	m := &readerTestMeta{read: func() ([]meta.Slice, syscall.Errno) {
		if metaCalls.Add(1) == 2 {
			refresh.block()
		}
		return readerTestSlices(), 0
	}}
	store := &readerTestStore{read: func(p *chunk.Page, _ int) (int, error) {
		value := byte('a')
		if dataCalls.Add(1) > 1 {
			value = 'b'
		}
		copy(p.Data, bytes.Repeat([]byte{value}, len(p.Data)))
		return len(p.Data), nil
	}}
	f, _ := newReaderTestFile(t, m, store, readerTestSize)
	s := startReaderTestSlice(f, 0)
	awaitReaderTestSlice(t, f, s)
	f.Lock()
	s.refs++
	s.invalidate()
	f.Unlock()
	t.Cleanup(func() { f.Lock(); s.refs--; f.Unlock() })
	awaitReaderTest(t, refresh.entered)
	buf := make([]byte, readerTestSize)
	done := make(chan struct{})
	var n int
	var err syscall.Errno
	go func() {
		f.Lock()
		n, err = f.waitForIO(meta.Background(), []*req{{frange{0, readerTestSize}, s}}, buf)
		f.Unlock()
		close(done)
	}()
	select {
	case <-done:
		t.Fatal("waitForIO returned before the refresh completed")
	case <-time.After(100 * time.Millisecond):
	}
	refresh.open()
	awaitReaderTest(t, done)
	require.Zero(t, err)
	require.Equal(t, readerTestSize, n)
	require.Equal(t, bytes.Repeat([]byte{'b'}, readerTestSize), buf)
}

// A ready slice refreshed while waitForIO waits for a later slice must be waited for again.
func TestReaderWaitForIORechecksRefreshedSlice(t *testing.T) {
	refresh, second := newReaderTestGate(t), newReaderTestGate(t)
	var firstCalls atomic.Int32
	m := &readerTestMeta{read: func() ([]meta.Slice, syscall.Errno) {
		return []meta.Slice{{Id: 1, Size: 2 * readerTestSize, Len: 2 * readerTestSize}}, 0
	}}
	store := &readerTestStore{read: func(p *chunk.Page, off int) (int, error) {
		value := byte('c')
		if off < readerTestSize {
			value = 'a'
			if firstCalls.Add(1) > 1 {
				refresh.block()
				value = 'b'
			}
		} else {
			second.block()
		}
		copy(p.Data, bytes.Repeat([]byte{value}, len(p.Data)))
		return len(p.Data), nil
	}}
	f, _ := newReaderTestFile(t, m, store, 2*readerTestSize)
	s1 := startReaderTestSlice(f, 0)
	awaitReaderTestSlice(t, f, s1)
	s2 := startReaderTestSlice(f, readerTestSize)
	awaitReaderTest(t, second.entered)
	f.Lock()
	s1.refs++
	s2.refs++
	f.Unlock()
	t.Cleanup(func() { f.Lock(); s1.refs--; s2.refs--; f.Unlock() })

	buf := make([]byte, 2*readerTestSize)
	started, done := make(chan struct{}), make(chan struct{})
	var n int
	var err syscall.Errno
	go func() {
		f.Lock()
		close(started)
		n, err = f.waitForIO(meta.Background(), []*req{{frange{0, readerTestSize}, s1}, {frange{0, readerTestSize}, s2}}, buf)
		f.Unlock()
		close(done)
	}()
	awaitReaderTest(t, started)
	f.Lock() // acquired only after waitForIO passes s1 and waits for s2
	s1.invalidate()
	f.Unlock()
	awaitReaderTest(t, refresh.entered)
	second.open()
	select {
	case <-done:
		t.Fatal("waitForIO returned before the refreshed slice was ready")
	case <-time.After(100 * time.Millisecond):
	}
	refresh.open()
	awaitReaderTest(t, done)
	require.Zero(t, err)
	require.Equal(t, 2*readerTestSize, n)
	require.Equal(t, append(bytes.Repeat([]byte{'b'}, readerTestSize), bytes.Repeat([]byte{'c'}, readerTestSize)...), buf)
}

type countingStorage struct {
	object.ObjectStorage
	gets atomic.Int32
}

func (s *countingStorage) Get(ctx context.Context, key string, off, limit int64, getters ...object.AttrGetter) (io.ReadCloser, error) {
	s.gets.Add(1)
	return s.ObjectStorage.Get(ctx, key, off, limit, getters...)
}

// createCachedTestReader writes data as one slice at sliceOff of a new file
// and returns a data reader backed by a memory block cache that keeps full
// blocks.
func createCachedTestReader(t *testing.T, blockSize int, sliceOff uint32, data []byte) (*dataReader, *countingStorage, Ino) {
	t.Helper()
	metaConf := meta.DefaultConf()
	metaConf.MountPoint = "/jfs"
	m := meta.NewClient("memkv://", metaConf)
	format := &meta.Format{
		Name:        "test-" + uuid.New().String(),
		UUID:        uuid.New().String(),
		Storage:     "mem",
		BlockSize:   blockSize >> 10,
		Compression: "none",
		DirStats:    true,
	}
	if err := m.Init(format, true); err != nil {
		t.Fatalf("init meta: %v", err)
	}
	conf := &Config{
		Meta:   metaConf,
		Format: *format,
		Chunk: &chunk.Config{
			BlockSize:      blockSize,
			MaxUpload:      2,
			MaxDownload:    200,
			BufferSize:     4 << 20,
			Readahead:      1 << 20,
			CacheSize:      10 << 20,
			CacheDir:       "memory",
			CacheFullBlock: true,
		},
		FuseOpts: &FuseOptions{},
	}
	base, _ := object.CreateStorage("mem", "", "", "", "")
	blob := &countingStorage{ObjectStorage: base}
	store := chunk.NewCachedStore(blob, *conf.Chunk, nil)

	ctx := meta.Background()
	var inode meta.Ino
	var attr meta.Attr
	if st := m.Create(ctx, meta.RootInode, "file", 0644, 0, 0, &inode, &attr); st != 0 {
		t.Fatalf("create file: %s", st)
	}
	var sliceID uint64
	if st := m.NewSlice(ctx, &sliceID); st != 0 {
		t.Fatalf("new slice: %s", st)
	}
	w := store.NewWriter(sliceID, 0)
	if _, err := w.WriteAt(data, 0); err != nil {
		t.Fatalf("write slice: %s", err)
	}
	if err := w.Finish(len(data)); err != nil {
		t.Fatalf("finish slice: %s", err)
	}
	if st := m.Write(ctx, inode, 0, sliceOff, meta.Slice{Id: sliceID, Size: uint32(len(data)), Len: uint32(len(data))}, time.Now()); st != 0 {
		t.Fatalf("write meta: %s", st)
	}
	if st := m.Open(ctx, inode, syscall.O_RDONLY, &attr); st != 0 {
		t.Fatalf("open: %s", st)
	}
	return NewDataReader(conf, m, store).(*dataReader), blob, Ino(inode)
}

func hasSlices(fr FileReader) bool {
	f := fr.(*fileReader)
	f.Lock()
	defer f.Unlock()
	return f.slices != nil
}

func TestReadCached(t *testing.T) {
	const blockSize = 64 << 10
	// 6 blocks; reads stay away from block 0 and the last 32 KiB, where the
	// reader starts readahead on its own.
	data := make([]byte, 6*blockSize)
	for i := range data {
		data[i] = byte(i * 7)
	}
	dr, blob, inode := createCachedTestReader(t, blockSize, 0, data)
	ctx := meta.Background()
	check := func(fr FileReader, off uint64, size int) {
		t.Helper()
		buf := make([]byte, size)
		if n, st := fr.Read(ctx, off, buf); st != 0 || n != size {
			t.Fatalf("read at %d: (%d,%s)", off, n, st)
		}
		if !bytes.Equal(buf, data[off:off+uint64(size)]) {
			t.Fatalf("read at %d: data mismatch", off)
		}
	}

	// cold: the slice reader fetches block 1 and caches it
	fr := dr.Open(inode, uint64(len(data)))
	check(fr, blockSize, 4096)
	if !hasSlices(fr) {
		t.Fatalf("uncached read should go through a slice reader")
	}
	if got := blob.gets.Load(); got == 0 {
		t.Fatalf("uncached read should reach the object storage")
	}
	fr.Close(ctx)

	// warm: served from the cache on the calling goroutine, no slice reader
	fr = dr.Open(inode, uint64(len(data)))
	defer fr.Close(ctx)
	gets := blob.gets.Load()
	check(fr, blockSize+1024, 4096)
	if hasSlices(fr) {
		t.Fatalf("cached read should not create a slice reader")
	}
	if got := blob.gets.Load(); got != gets {
		t.Fatalf("cached read should not reach the object storage: %d -> %d", gets, got)
	}

	// partly cached (block 1 is, block 2 is not): falls back to the slice reader
	check(fr, 2*blockSize-2048, 4096)
	if !hasSlices(fr) {
		t.Fatalf("partly cached read should fall back to a slice reader")
	}
	if got := blob.gets.Load(); got == gets {
		t.Fatalf("partly cached read should fetch the missing block")
	}
}

func TestReadCachedHole(t *testing.T) {
	const blockSize = 64 << 10
	// blocks 0-1 are a hole, blocks 2-3 hold data
	data := make([]byte, 2*blockSize)
	for i := range data {
		data[i] = byte(i*7 + 1)
	}
	dr, blob, inode := createCachedTestReader(t, blockSize, 2*blockSize, data)
	ctx := meta.Background()
	fr := dr.Open(inode, 4*blockSize)
	defer fr.Close(ctx)

	// inside the hole: zeros, nothing to fetch, no slice reader
	buf := make([]byte, 4096)
	buf[0] = 1
	if n, st := fr.Read(ctx, blockSize, buf); st != 0 || n != len(buf) {
		t.Fatalf("read in hole: (%d,%s)", n, st)
	}
	if !bytes.Equal(buf, make([]byte, len(buf))) {
		t.Fatalf("read in hole should return zeros")
	}
	if hasSlices(fr) || blob.gets.Load() != 0 {
		t.Fatalf("read in hole should not need a slice reader or the object storage")
	}

	// hole plus uncached data: regular path
	off := uint64(2*blockSize - 2048)
	if n, st := fr.Read(ctx, off, buf); st != 0 || n != len(buf) {
		t.Fatalf("read across hole: (%d,%s)", n, st)
	}
	if !bytes.Equal(buf[:2048], make([]byte, 2048)) || !bytes.Equal(buf[2048:], data[:2048]) {
		t.Fatalf("read across hole: data mismatch")
	}
	if !hasSlices(fr) {
		t.Fatalf("read of uncached data should go through a slice reader")
	}
}

func TestReadCachedFallbacks(t *testing.T) {
	const blockSize = 64 << 10
	data := make([]byte, 6*blockSize)
	dr, _, inode := createCachedTestReader(t, blockSize, 0, data)
	ctx := meta.Background()
	buf := make([]byte, 4096)

	fr := dr.Open(inode, uint64(len(data))).(*fileReader)
	if _, ok := fr.readCached(ctx, uint64(len(data))-2048, buf); ok {
		t.Fatalf("read past the end should not take the fast path")
	}
	// pkg/fs passes a negative offset through as uint64, so offset+len wraps to 0
	if _, ok := fr.readCached(ctx, -uint64(len(buf)), buf); ok {
		t.Fatalf("read at a negative offset should not take the fast path")
	}
	if _, ok := fr.readCached(ctx, 0, buf); ok {
		t.Fatalf("read at offset 0 should not take the fast path")
	}
	fr.Close(ctx)
	if _, ok := fr.readCached(ctx, blockSize, buf); ok {
		t.Fatalf("read on a closed reader should not take the fast path")
	}

	// the inode does not exist: meta lookup fails
	fr = dr.Open(inode+1000, uint64(len(data))).(*fileReader)
	defer fr.Close(ctx)
	if _, ok := fr.readCached(ctx, blockSize, buf); ok {
		t.Fatalf("read of an unknown inode should not take the fast path")
	}

	// the chunk reader has nothing cached
	store := &blockingChunkStore{reader: &blockingChunkReader{
		started:  make(chan struct{}),
		canceled: make(chan struct{}),
		release:  make(chan struct{}),
	}}
	bdr, binode := createCancellationTestReader(t, store)
	bfr := bdr.Open(binode, 4).(*fileReader)
	defer bfr.Close(ctx)
	if _, ok := bfr.readCached(ctx, 1, buf[:3]); ok {
		t.Fatalf("uncached chunk reader should not take the fast path")
	}

	// a truncate to 0 finishes before the meta lookup returns
	var tfr *fileReader
	tm := &readerTestMeta{read: func() ([]meta.Slice, syscall.Errno) {
		tfr.r.Truncate(tfr.inode, 0)
		return nil, 0
	}}
	tstore := &readerTestStore{read: func(p *chunk.Page, _ int) (int, error) { return len(p.Data), nil }}
	tfr, _ = newReaderTestFile(t, tm, tstore, 1<<20)
	if n, eno := tfr.Read(ctx, 4096, buf); n != 0 || eno != 0 {
		t.Fatalf("read truncated during the meta lookup: (%d,%s), want (0,0)", n, eno)
	}
}
