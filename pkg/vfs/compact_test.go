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

package vfs

import (
	"context"
	"errors"
	"io"
	"os"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/juicedata/juicefs/pkg/chunk"
	"github.com/juicedata/juicefs/pkg/meta"
	"github.com/juicedata/juicefs/pkg/object"
	"github.com/juicedata/juicefs/pkg/utils"
	"github.com/stretchr/testify/require"
)

func TestCompact(t *testing.T) {
	cconf := chunk.Config{
		BlockSize:   256 * 1024,
		Compress:    "lz4",
		MaxUpload:   2,
		MaxDownload: 200,
		BufferSize:  30 << 20,
		CacheSize:   10 << 20,
		CacheDir:    "memory",
	}
	blob, _ := object.CreateStorage("mem", "", "", "", "")
	store := chunk.NewCachedStore(blob, cconf, nil)

	// prepare the slices
	var slices []meta.Slice
	var total int
	for i := 0; i < 100; i++ {
		buf := make([]byte, 100+i*100)
		for j := range buf {
			buf[j] = byte(i)
		}
		cid := uint64(i)
		w := store.NewWriter(cid, 0)
		if n, e := w.WriteAt(buf, 0); e != nil {
			t.Fatalf("write chunk %d: %s", cid, e)
		} else {
			total += n
		}
		if e := w.Finish(len(buf)); e != nil {
			t.Fatalf("flush chunk %d: %s", cid, e)
		}
		slices = append(slices, meta.Slice{Id: cid, Size: uint32(len(buf)), Len: uint32(len(buf))})
	}

	// compact
	var cid uint64 = 1000
	err := Compact(cconf, store, slices, cid, 0)
	if err != nil {
		t.Fatalf("compact %d slices : %s", len(slices), err)
	}

	// verify result
	r := store.NewReader(cid, total)
	var off int
	for i := 0; i < 100; i++ {
		buf := make([]byte, 100+i*100)
		page := chunk.NewPage(buf)
		n, err := r.ReadAt(context.Background(), page, off)
		if err != nil {
			t.Fatalf("read chunk %d at %d: %s", cid, off, err)
		} else if n != len(buf) {
			t.Fatalf("short read: %d", n)
		}
		for j := range buf {
			if buf[j] != byte(i) {
				t.Fatalf("invalid byte at %d: %d !=%d", j, buf[j], i)
			}
		}
		off += len(buf)
		defer page.Release()
	}

	// failed
	_ = store.Remove(1, 200)
	err = Compact(cconf, store, slices, cid, 0)
	if err == nil {
		t.Fatalf("compact should fail with read but got nil")
	}
}

// The first PUT models a backend that cannot interrupt an in-flight write.
type gatedCompactStore struct {
	object.ObjectStorage
	calls                 atomic.Int32
	gate, deleted, closed chan struct{}
	firstKey              string
	once                  sync.Once
	fail                  bool
}

func (s *gatedCompactStore) Put(ctx context.Context, key string, in io.Reader, getters ...object.AttrGetter) error {
	n := s.calls.Add(1)
	if n == 1 {
		s.firstKey = key
		<-s.gate
		return s.ObjectStorage.Put(context.Background(), key, in, getters...)
	}
	if s.fail {
		return errors.New("failed block")
	}
	return s.ObjectStorage.Put(ctx, key, in, getters...)
}

func (s *gatedCompactStore) Delete(ctx context.Context, key string, getters ...object.AttrGetter) error {
	s.once.Do(func() { close(s.deleted) })
	return s.ObjectStorage.Delete(ctx, key, getters...)
}

func (s *gatedCompactStore) Shutdown() { close(s.closed) }

type retryCompactStore struct {
	object.ObjectStorage
	calls atomic.Int32
}

func (s *retryCompactStore) Put(ctx context.Context, key string, in io.Reader, getters ...object.AttrGetter) error {
	if s.calls.Add(1) == 1 {
		return os.ErrClosed
	}
	return s.ObjectStorage.Put(ctx, key, in, getters...)
}

// A closed backend connection can be retried while the store is open.
func TestCompactRetriesClosedConnection(t *testing.T) {
	mem, err := object.CreateStorage("mem", "", "", "", "")
	require.NoError(t, err)
	blob := &retryCompactStore{ObjectStorage: mem}
	conf := chunk.Config{BlockSize: 256 << 10, MaxUpload: 2, MaxRetries: 1, BufferSize: 64 << 20, CacheDir: "memory", Compress: "lz4"}
	store := chunk.NewCachedStore(blob, conf, nil)
	defer chunk.Shutdown(store)
	require.NoError(t, Compact(conf, store, []meta.Slice{{Len: 4096}}, 9, 0))
	require.Equal(t, int32(2), blob.calls.Load())
}

func TestCompactWaitsForOutstandingPuts(t *testing.T) {
	for _, name := range []string{"block-error", "timeout-retry"} {
		t.Run(name, func(t *testing.T) {
			mem, err := object.CreateStorage("mem", "", "", "", "")
			require.NoError(t, err)
			blob := &gatedCompactStore{
				ObjectStorage: mem,
				gate:          make(chan struct{}),
				deleted:       make(chan struct{}),
				closed:        make(chan struct{}),
				fail:          name == "block-error",
			}
			release := sync.OnceFunc(func() { close(blob.gate) })
			defer release()
			conf := chunk.Config{BlockSize: 256 << 10, MaxUpload: 2, MaxRetries: 1, BufferSize: 64 << 20, CacheDir: "memory", Compress: "lz4"}
			length := 2 * conf.BlockSize
			if !blob.fail {
				// A partial block's key contains its actual length.
				length = 4096
				conf.PutTimeout = 100 * time.Millisecond
			}
			store := chunk.NewCachedStore(blob, conf, nil)
			done := make(chan error, 1)
			go func() { done <- Compact(conf, store, []meta.Slice{{Len: uint32(length)}}, 9, 0) }()
			// Compaction must give up its result so a foreground write can
			// proceed, while cleanup and storage shutdown still wait.
			select {
			case err := <-done:
				if blob.fail {
					require.ErrorContains(t, err, "failed block")
				} else {
					require.ErrorIs(t, err, utils.ErrFuncTimeout)
					require.Equal(t, int32(2), blob.calls.Load())
				}
			case <-time.After(3 * time.Second):
				t.Fatal("compaction blocked behind an outstanding PUT")
			}
			go chunk.Shutdown(store)
			select {
			case <-blob.deleted:
				t.Fatal("cleanup raced an active PUT")
			case <-blob.closed:
				t.Fatal("shutdown raced an active PUT")
			case <-time.After(100 * time.Millisecond):
			}
			release()
			select {
			case <-blob.closed:
			case <-time.After(5 * time.Second):
				t.Fatal("shutdown did not finish")
			}
			select {
			case <-blob.deleted:
			default:
				t.Fatal("failed upload was not cleaned up")
			}
			_, err = mem.Head(context.Background(), blob.firstKey)
			require.ErrorIs(t, err, os.ErrNotExist)
		})
	}
}

type delayedDeleteStore struct {
	object.ObjectStorage
	started, release, closed chan struct{}
}

func (s *delayedDeleteStore) Delete(_ context.Context, key string, getters ...object.AttrGetter) error {
	close(s.started)
	<-s.release
	attrs := object.ApplyGetters(getters...)
	attrs.SetRequestID("late")
	return s.ObjectStorage.Delete(context.Background(), key, getters...)
}

func (s *delayedDeleteStore) Shutdown() { close(s.closed) }

func TestShutdownWaitsForTimedOutDelete(t *testing.T) {
	mem, err := object.CreateStorage("mem", "", "", "", "")
	require.NoError(t, err)
	blob := &delayedDeleteStore{mem, make(chan struct{}), make(chan struct{}), make(chan struct{})}
	release := sync.OnceFunc(func() { close(blob.release) })
	defer release()
	conf := chunk.Config{BlockSize: 256 << 10, MaxUpload: 2, BufferSize: 64 << 20, CacheDir: "memory", Compress: "lz4", PutTimeout: 100 * time.Millisecond}
	store := chunk.NewCachedStore(blob, conf, nil)
	require.ErrorIs(t, store.Remove(9, 4096), utils.ErrFuncTimeout)
	select {
	case <-blob.started:
	case <-time.After(time.Second):
		t.Fatal("delete did not start")
	}
	go chunk.Shutdown(store)
	select {
	case <-blob.closed:
		t.Fatal("shutdown raced a timed-out DELETE")
	case <-time.After(100 * time.Millisecond):
	}
	release()
	select {
	case <-blob.closed:
	case <-time.After(3 * time.Second):
		t.Fatal("shutdown did not finish")
	}
	require.ErrorIs(t, store.Remove(9, 4096), os.ErrClosed)
	require.ErrorIs(t, Compact(conf, store, []meta.Slice{{Len: 4096}}, 10, 0), os.ErrClosed)
	writer := store.NewWriter(11, 0)
	_, err = writer.WriteAt(make([]byte, 4096), 0)
	require.NoError(t, err)
	require.ErrorIs(t, writer.Finish(4096), os.ErrClosed)
	chunk.Shutdown(store)
}

func TestAutoCompactionYieldsUnderMemoryPressure(t *testing.T) {
	mem, err := object.CreateStorage("mem", "", "", "", "")
	require.NoError(t, err)
	conf := chunk.Config{BlockSize: 256 << 10, MaxUpload: 1, MaxDownload: 1, BufferSize: 1 << 20, CacheDir: "memory"}
	store := chunk.NewCachedStore(mem, conf, nil)
	defer chunk.Shutdown(store)
	pressure := utils.Alloc(2 << 20)
	release := sync.OnceFunc(func() { utils.Free(pressure) })
	defer release()

	// Model pages held by late PUTs with a compaction slot still available.
	done := make(chan error, 1)
	go func() { done <- compact(nil, true, conf, store, []meta.Slice{{Len: 4096}}, 42, 0) }()
	select {
	case err := <-done:
		require.ErrorIs(t, err, syscall.EBUSY)
	case <-time.After(time.Second):
		t.Fatal("automatic compaction waited for memory")
	}
	require.Eventually(t, func() bool { return chunk.CanRestart(store) }, time.Second, time.Millisecond)
	_, err = mem.Head(context.Background(), "chunks/0/0/42_0_4096")
	require.ErrorIs(t, err, os.ErrNotExist)
	release()
	// A later attempt must be able to use the only slot.
	conf.BufferSize = 64 << 20
	require.NoError(t, compact(nil, true, conf, store, []meta.Slice{{Len: 4096}}, 43, 0))
}

func TestCompactBoundsAbortCleanup(t *testing.T) {
	mem, err := object.CreateStorage("mem", "", "", "", "")
	require.NoError(t, err)
	blob := &delayedDeleteStore{mem, make(chan struct{}), make(chan struct{}), make(chan struct{})}
	release := sync.OnceFunc(func() { close(blob.release) })
	defer release()
	conf := chunk.Config{BlockSize: 256 << 10, MaxUpload: 1, MaxDownload: 1, BufferSize: 64 << 20, CacheDir: "memory", Compress: "lz4", PutTimeout: 100 * time.Millisecond}
	store := chunk.NewCachedStore(blob, conf, nil)
	w := store.NewWriter(42, 0)
	_, err = w.WriteAt(make([]byte, conf.BlockSize), 0)
	require.NoError(t, err)
	require.NoError(t, w.Finish(conf.BlockSize))
	// The missing second input triggers Abort after a full output block.
	sl := []meta.Slice{{Id: 42, Size: uint32(conf.BlockSize), Len: uint32(conf.BlockSize)}, {Id: 43, Size: 4096, Len: 4096}}
	require.Error(t, Compact(conf, store, sl, 50, 0))
	select {
	case <-blob.started:
	case <-time.After(3 * time.Second):
		t.Fatal("cleanup not started")
	}
	for id := uint64(51); id < 59; id++ {
		require.ErrorIs(t, Compact(conf, store, sl, id, 0), syscall.EBUSY)
	}
	// Even under memory pressure a full cleanup queue must fail fast.
	pressure := utils.Alloc(2 << 20)
	busyConf := conf
	busyConf.BufferSize = 1 << 20
	done := make(chan error, 1)
	go func() { done <- Compact(busyConf, store, sl[:1], 59, 0) }()
	select {
	case err := <-done:
		utils.Free(pressure)
		require.ErrorIs(t, err, syscall.EBUSY)
	case <-time.After(time.Second):
		utils.Free(pressure)
		t.Error("compaction waited for memory despite having no slot")
		select {
		case <-done:
		case <-time.After(time.Second):
			t.Fatal("compaction still waiting after memory was released")
		}
	}
	drained := make(chan struct{})
	go func() { chunk.Drain(store); close(drained) }()
	select {
	case <-drained:
		t.Fatal("GC advanced while cleanup was active")
	case <-time.After(150 * time.Millisecond):
	}
	release()
	select {
	case <-drained:
	case <-time.After(time.Second):
		t.Fatal("cleanup did not drain")
	}
	require.True(t, chunk.CanRestart(store))
	require.NoError(t, Compact(conf, store, sl[:1], 60, 0))
	chunk.Shutdown(store)
}
