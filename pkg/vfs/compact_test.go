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
	calls         atomic.Int32
	gate, deleted chan struct{}
	firstKey      string
	once          sync.Once
	fail          bool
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

func TestCompactWaitsForOutstandingPuts(t *testing.T) {
	for _, name := range []string{"block-error", "timeout-retry"} {
		t.Run(name, func(t *testing.T) {
			mem, err := object.CreateStorage("mem", "", "", "", "")
			require.NoError(t, err)
			blob := &gatedCompactStore{
				ObjectStorage: mem,
				gate:          make(chan struct{}),
				deleted:       make(chan struct{}),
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
			var session sync.WaitGroup
			go func() {
				done <- compact(meta.CompactionOptions{Cleanup: session.Go}, conf, store, []meta.Slice{{Len: uint32(length)}}, 9, 0)
			}()
			// Compaction must give up its result so a foreground write can
			// proceed, while cleanup and session shutdown still wait.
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
			closed := make(chan struct{})
			go func() { session.Wait(); close(closed) }()
			select {
			case <-blob.deleted:
				t.Fatal("cleanup raced an active PUT")
			case <-closed:
				t.Fatal("shutdown raced an active PUT")
			case <-time.After(100 * time.Millisecond):
			}
			release()
			select {
			case <-closed:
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

func TestCompactCancelsMemoryWait(t *testing.T) {
	mem, err := object.CreateStorage("mem", "", "", "", "")
	require.NoError(t, err)
	conf := chunk.Config{BlockSize: 256 << 10, MaxUpload: 1, MaxDownload: 1, BufferSize: 1 << 20, CacheDir: "memory"}
	store := chunk.NewCachedStore(mem, conf, nil)
	pressure := utils.Alloc(2 << 20)
	defer utils.Free(pressure)
	done := make(chan struct{})
	result := make(chan error, 1)
	go func() {
		result <- compact(meta.CompactionOptions{Done: done}, conf, store, []meta.Slice{{Len: 4096}}, 42, 0)
	}()
	close(done)
	select {
	case err := <-result:
		require.ErrorIs(t, err, syscall.EINTR)
	case <-time.After(time.Second):
		t.Fatal("session shutdown waited for unrelated memory")
	}
}
