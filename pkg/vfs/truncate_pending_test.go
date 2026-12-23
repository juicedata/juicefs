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

	"github.com/juicedata/juicefs/pkg/chunk"
	"github.com/juicedata/juicefs/pkg/meta"
	"github.com/juicedata/juicefs/pkg/object"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// gatedStorage holds uploads until the gate is opened, keeping slices pending
// while a truncate is attempted.
type gatedStorage struct {
	object.ObjectStorage
	gate chan struct{}
}

func (g *gatedStorage) Put(ctx context.Context, key string, in io.Reader, getters ...object.AttrGetter) error {
	<-g.gate
	return g.ObjectStorage.Put(ctx, key, in, getters...)
}

func gatedVFS(t *testing.T) (*VFS, func()) {
	v, blob := createTestVFS(nil, "")
	g := &gatedStorage{ObjectStorage: blob, gate: make(chan struct{})}
	v.Store = chunk.NewCachedStore(g, *v.Conf.Chunk, nil)
	v.writer = NewDataWriter(v.Conf, v.Meta, v.Store, v.reader)
	var once sync.Once
	open := func() { once.Do(func() { close(g.gate) }) }
	t.Cleanup(open)
	return v, open
}

// timedOutFlush simulates fileWriter.flush returning EIO with slices still
// pending, as it does when its flush deadline expires.
type timedOutFlush struct {
	DataWriter
	armed atomic.Bool
}

func (w *timedOutFlush) Flush(ctx meta.Context, ino Ino) syscall.Errno {
	if w.armed.CompareAndSwap(true, false) {
		return syscall.EIO
	}
	return w.DataWriter.Flush(ctx, ino)
}

func readFileBytes(t *testing.T, v *VFS, ino Ino) []byte {
	t.Helper()
	ctx := NewLogContext(meta.Background())
	var attr meta.Attr
	require.Zero(t, v.Meta.GetAttr(ctx, ino, &attr))
	var slices []meta.Slice
	require.Zero(t, v.Meta.Read(ctx, ino, 0, &slices))
	buf := make([]byte, attr.Length)
	pos := 0
	for _, s := range slices {
		if s.Id != 0 {
			p := chunk.NewOffPage(int(s.Len))
			_, err := v.Store.NewReader(s.Id, int(s.Size)).ReadAt(context.Background(), p, int(s.Off))
			require.NoError(t, err)
			copy(buf[pos:], p.Data)
			p.Release()
		}
		pos += int(s.Len)
	}
	return buf
}

// A truncate whose flush failed must not be acknowledged. Its old slices can
// still be committed later, overwriting the truncate and a subsequent save.
func TestTruncateWithPendingSlices(t *testing.T) {
	for _, order := range []string{"truncate_then_write", "write_then_truncate"} {
		t.Run(order, func(t *testing.T) {
			v, storageBack := gatedVFS(t)
			ctx := NewLogContext(meta.Background())
			fe, fh, e := v.Create(ctx, 1, "f", 0644, 0, syscall.O_RDWR)
			require.Zero(t, e)
			old, data := bytes.Repeat([]byte("A"), 1<<20), []byte("new")
			require.Zero(t, v.Write(ctx, fe.Inode, old, 0, fh))

			if order == "write_then_truncate" {
				require.Zero(t, v.Write(ctx, fe.Inode, data, 0, fh))
			}
			w := &timedOutFlush{DataWriter: v.writer}
			v.writer = w
			w.armed.Store(true)
			st := v.Truncate(ctx, fe.Inode, int64(len(data)), fh, &Attr{})
			require.False(t, w.armed.Load(), "truncate must flush pending slices")
			// Keep running without the fix to verify that the acknowledged
			// overwrite actually exposes the stale pending slice.
			assert.Equal(t, syscall.EIO, st, "truncate must return its flush error")

			storageBack()
			if st != 0 {
				require.Zero(t, v.Fsync(ctx, fe.Inode, 1, fh), "pending slices must commit once storage is back")
				require.Equal(t, len(old), len(readFileBytes(t, v, fe.Inode)), "a refused truncate must leave the file unchanged")
				require.Zero(t, v.Truncate(ctx, fe.Inode, int64(len(data)), fh, &Attr{}), "retry after storage is back")
				require.Equal(t, len(data), len(readFileBytes(t, v, fe.Inode)), "length after the successful retry")
			}
			if order == "truncate_then_write" {
				require.Zero(t, v.Write(ctx, fe.Inode, data, 0, fh))
			}
			require.Zero(t, v.Fsync(ctx, fe.Inode, 1, fh))
			got := readFileBytes(t, v, fe.Inode)
			require.Equal(t, len(data), len(got), "length after an acknowledged truncate and fsync")
			require.Equal(t, data, got)
		})
	}
}
