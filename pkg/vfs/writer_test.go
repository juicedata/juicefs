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
	"syscall"
	"testing"
	"time"

	"github.com/juicedata/juicefs/pkg/chunk"
	"github.com/juicedata/juicefs/pkg/meta"
	"github.com/juicedata/juicefs/pkg/utils"
	"github.com/stretchr/testify/require"
)

type nopDataReader struct{ DataReader }

func (nopDataReader) Invalidate(Ino, uint64, uint64) {}

// slowSliceMeta blocks NewSlice until release is closed.
type slowSliceMeta struct {
	meta.Meta
	release chan struct{}
}

func (m *slowSliceMeta) NewSlice(ctx meta.Context, id *uint64) syscall.Errno {
	<-m.release
	*id = 11
	return 0
}

func (m *slowSliceMeta) Write(meta.Context, meta.Ino, uint32, uint32, meta.Slice, time.Time) syscall.Errno {
	return 0
}

// flushRecorder reports every FlushTo call. All calls happen under fileWriter's lock.
type flushRecorder struct {
	chunk.ChunkStore
	id      uint64
	flushed chan int
}

func (r *flushRecorder) NewWriter(uint64, uint8) chunk.Writer   { return r }
func (r *flushRecorder) UsedMemory() int64                      { return 0 }
func (r *flushRecorder) WriteAt(p []byte, _ int64) (int, error) { return len(p), nil }
func (r *flushRecorder) ID() uint64                             { return r.id }
func (r *flushRecorder) SetID(id uint64)                        { r.id = id }
func (r *flushRecorder) SetWriteback(bool)                      {}
func (r *flushRecorder) Finish(int) error                       { return nil }
func (r *flushRecorder) Abort()                                 {}
func (r *flushRecorder) FlushTo(offset int) error {
	r.flushed <- offset
	return nil
}

func TestFlushAfterAsyncSliceID(t *testing.T) {
	const blockSize = 64 << 10
	cases := []struct {
		name   string
		writes []int
		want   int // expected FlushTo offset once the slice ID arrives, 0 for none
	}{
		{"full_block", []int{blockSize}, blockSize},
		{"partial_writes_over_block", []int{blockSize / 2, blockSize/2 + 1024}, blockSize + 1024},
		{"below_block", []int{blockSize / 2}, 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			m := &slowSliceMeta{release: make(chan struct{})}
			store := &flushRecorder{flushed: make(chan int, 16)}
			dw := &dataWriter{
				m:          m,
				store:      store,
				reader:     nopDataReader{},
				conf:       &Config{Meta: meta.DefaultConf(), Chunk: &chunk.Config{BlockSize: blockSize, BufferSize: 30 << 20}},
				blockSize:  blockSize,
				bufferSize: 30 << 20,
				files:      make(map[Ino]*fileWriter),
				maxRetries: 1,
			}
			fw := dw.Open(1, 0, 0)
			ctx := meta.Background()
			var off uint64
			for _, n := range tc.writes {
				require.Equal(t, syscall.Errno(0), fw.Write(ctx, off, make([]byte, n)))
				off += uint64(n)
			}
			// The slice has no ID yet, so write() could not flush the full block.
			require.Len(t, store.flushed, 0)

			close(m.release)
			select {
			case got := <-store.flushed:
				require.Equal(t, tc.want, got)
			case <-time.After(500 * time.Millisecond):
				require.Zero(t, tc.want, "FlushTo was not called after the slice ID arrived")
			}
			require.Equal(t, syscall.Errno(0), fw.Close(ctx))
		})
	}
}

func TestWriteThrottleExcludesReadBuffer(t *testing.T) {
	const (
		blockSize  = 64 << 10
		bufferSize = 1 << 20
	)
	newWriter := func() (FileWriter, func()) {
		release := make(chan struct{})
		close(release)
		m := &slowSliceMeta{release: release}
		store := &flushRecorder{flushed: make(chan int, 16)}
		dw := &dataWriter{
			m:          m,
			store:      store,
			reader:     nopDataReader{},
			conf:       &Config{Meta: meta.DefaultConf(), Chunk: &chunk.Config{BlockSize: blockSize, BufferSize: bufferSize}},
			blockSize:  blockSize,
			bufferSize: bufferSize,
			files:      make(map[Ino]*fileWriter),
			maxRetries: 1,
		}
		fw := dw.Open(1, 0, 0)
		return fw, func() { require.Equal(t, syscall.Errno(0), fw.Close(meta.Background())) }
	}

	// Read buffers exceeding 2*bufferSize should not stall writes when write buffers are below bufferSize/2.
	t.Run("read_buffer_does_not_block_write", func(t *testing.T) {
		fw, cleanup := newWriter()
		defer cleanup()

		rbuf := utils.Alloc(3 * bufferSize)
		readBufferUsed.Add(int64(cap(rbuf)))
		defer func() {
			readBufferUsed.Add(-int64(cap(rbuf)))
			utils.Free(rbuf)
		}()

		done := make(chan syscall.Errno, 1)
		go func() {
			done <- fw.Write(meta.Background(), 0, make([]byte, 4<<10))
		}()
		select {
		case eno := <-done:
			require.Equal(t, syscall.Errno(0), eno)
		case <-time.After(500 * time.Millisecond):
			t.Fatal("Write stalled on read buffer usage")
		}
	})

	// Write buffers exceeding 2*bufferSize should still block until memory is released.
	t.Run("write_buffer_still_throttles", func(t *testing.T) {
		fw, cleanup := newWriter()
		defer cleanup()

		wbuf := utils.Alloc(3 * bufferSize)
		freed := false
		defer func() {
			if !freed {
				utils.Free(wbuf)
			}
		}()

		done := make(chan syscall.Errno, 1)
		go func() {
			done <- fw.Write(meta.Background(), 0, make([]byte, 4<<10))
		}()
		select {
		case <-done:
			t.Fatal("Write should have blocked while write buffer exceeded 2*bufferSize")
		case <-time.After(80 * time.Millisecond):
		}

		freed = true
		utils.Free(wbuf)
		select {
		case eno := <-done:
			require.Equal(t, syscall.Errno(0), eno)
		case <-time.After(500 * time.Millisecond):
			t.Fatal("Write did not resume after write buffer was freed")
		}
	})
}
