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

package chunk

import (
	"bytes"
	"context"
	"io"
	"sync"
	"testing"
	"time"

	"github.com/juicedata/juicefs/pkg/object"
	"github.com/stretchr/testify/require"
)

// A successful ReadAt must not leave the caller's buffer reachable from the
// block cache. Callers own their buffers and may reuse them immediately.
func TestReadAtDoesNotCacheCallerPage(t *testing.T) {
	const bs = 4096
	want := bytes.Repeat([]byte{'a'}, bs)
	mem, err := object.CreateStorage("mem", "", "", "", "")
	require.NoError(t, err)
	conf := defaultConf
	conf.BlockSize = bs
	conf.CacheDir = "memory"
	conf.CacheFullBlock = true
	conf.Prefetch = 0
	store := NewCachedStore(mem, conf, nil).(*cachedStore)
	key := sliceForRead(1, bs, store).key(0)
	t.Cleanup(func() { store.bcache.remove(key, false) })
	require.NoError(t, mem.Put(context.Background(), key, bytes.NewReader(want)))

	page := NewOffPage(bs)
	defer page.Release()
	n, err := store.NewReader(1, bs).ReadAt(context.Background(), page, 0)
	require.NoError(t, err)
	require.Equal(t, want, page.Data[:n])

	copy(page.Data, bytes.Repeat([]byte{'b'}, bs)) // caller immediately reuses its buffer

	r, err := store.bcache.load(key)
	require.NoError(t, err)
	defer r.Close()
	got := make([]byte, bs)
	_, err = r.ReadAt(got, 0)
	require.NoError(t, err)
	require.Equal(t, want, got, "cached block changed with the caller's buffer")
}

// gateStore ignores context cancellation until release is closed, like a
// storage backend whose GET finishes after the read has already timed out.
type gateStore struct {
	object.ObjectStorage
	entered chan struct{}
	release chan struct{}
	done    chan struct{}
	once    sync.Once
}

func (s *gateStore) Get(ctx context.Context, key string, off, limit int64, getters ...object.AttrGetter) (io.ReadCloser, error) {
	s.once.Do(func() {
		close(s.entered)
		<-s.release
	})
	rc, err := s.ObjectStorage.Get(ctx, key, off, limit, getters...)
	if err != nil {
		return nil, err
	}
	return &notifyReadCloser{ReadCloser: rc, done: s.done}, nil
}

type notifyReadCloser struct {
	io.ReadCloser
	done chan struct{}
	once sync.Once
}

func (r *notifyReadCloser) Close() error {
	err := r.ReadCloser.Close()
	r.once.Do(func() { close(r.done) })
	return err
}

// When a GET outlives GetTimeout, it must not keep filling the caller's page.
// The caller is allowed to reuse that page as soon as ReadAt returns an error.
func TestReadAtDoesNotWriteCallerPageAfterTimeout(t *testing.T) {
	const bs = 4096
	want := bytes.Repeat([]byte{'a'}, bs)
	mem, err := object.CreateStorage("mem", "", "", "", "")
	require.NoError(t, err)
	conf := defaultConf
	conf.BlockSize = bs
	conf.CacheDir = "memory"
	conf.CacheFullBlock = true
	conf.Prefetch = 0
	conf.GetTimeout = 50 * time.Millisecond
	conf.MaxRetries = 1
	gate := &gateStore{
		ObjectStorage: mem,
		entered:       make(chan struct{}),
		release:       make(chan struct{}),
		done:          make(chan struct{}),
	}
	store := NewCachedStore(gate, conf, nil)
	key := sliceForRead(1, bs, store.(*cachedStore)).key(0)
	require.NoError(t, mem.Put(context.Background(), key, bytes.NewReader(want)))
	page := NewOffPage(bs)
	defer page.Release()

	_, err = store.NewReader(1, bs).ReadAt(context.Background(), page, 0)
	require.ErrorContains(t, err, "timeout")
	select {
	case <-gate.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("GET did not start")
	}

	sentinel := bytes.Repeat([]byte{0xA5}, bs)
	copy(page.Data, sentinel)
	close(gate.release)
	select {
	case <-gate.done:
	case <-time.After(5 * time.Second):
		t.Fatal("timed-out GET did not finish")
	}
	require.Equal(t, sentinel, page.Data, "late GET overwrote the caller's reused page")
}
