package vfs

import (
	"runtime"
	"sync"
	"testing"
	"time"

	"github.com/juicedata/juicefs/pkg/chunk"
	"github.com/juicedata/juicefs/pkg/meta"
	"github.com/juicedata/juicefs/pkg/utils"
)

func newTestDataReader() *dataReader {
	conf := &Config{
		Meta: meta.DefaultConf(),
		Chunk: &chunk.Config{
			BufferSize: 1 << 20,
			BlockSize:  4 << 20,
			Readahead:  8 << 20,
		},
	}
	return NewDataReader(conf, nil, nil).(*dataReader)
}

func TestDataReaderCloseStopsBackgroundGoroutine(t *testing.T) {
	r := &dataReader{
		files:  make(map[Ino]*fileReader),
		stopCh: make(chan struct{}),
		doneCh: make(chan struct{}),
	}
	done := make(chan struct{})
	go func() {
		r.checkReadBuffer()
		close(done)
	}()
	r.Close()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("checkReadBuffer did not exit after Close")
	}
	// Close must be idempotent.
	r.Close()
}

func newTestReaderWithBuffer(r *dataReader, inode Ino, size int) *fileReader {
	f := &fileReader{
		r:      r,
		inode:  inode,
		length: 1 << 20,
		refs:   1,
	}
	f.last = &(f.slices)
	page := chunk.NewPage(make([]byte, size))
	s := &sliceReader{
		file:       f,
		block:      &frange{off: 0, len: uint64(size)},
		state:      READY,
		page:       page,
		pageUsed:   true,
		cond:       utils.NewCond(&f.Mutex),
		lastAccess: time.Now().Add(-time.Hour),
	}
	f.slices = s
	f.last = &(s.next)
	s.prev = &(f.slices)
	readBufferUsed.Add(int64(cap(page.Data)))
	return f
}

func TestDataReaderReleaseIdleBuffersConcurrentMutation(t *testing.T) {
	r := newTestDataReader()
	defer r.Close()

	baseline := readBufferUsed.Load()
	f1 := newTestReaderWithBuffer(r, 1, 4096)
	f2 := newTestReaderWithBuffer(r, 1, 4096)
	r.Lock()
	r.files[1] = f1
	f1.next = f2
	r.Unlock()

	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		f1.Close(meta.Background())
	}()
	go func() {
		defer wg.Done()
		for i := 0; i < 200; i++ {
			r.releaseIdleBuffers()
			runtime.Gosched()
		}
	}()
	wg.Wait()
	r.releaseIdleBuffers()

	if got := readBufferUsed.Load(); got != baseline {
		t.Fatalf("readBufferUsed=%d, want %d", got, baseline)
	}
}
