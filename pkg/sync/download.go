/*
 * JuiceFS, Copyright 2022 Juicedata, Inc.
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

package sync

import (
	"context"
	"errors"
	"io"
	"sync"

	"github.com/juicedata/juicefs/pkg/object"
)

type parallelDownloader struct {
	sync.Mutex
	notify     *sync.Cond
	src        object.ObjectStorage
	key        string
	fsize      int64
	blockSize  int64
	concurrent chan int
	buffers    map[int64]*[]byte
	off        int64
	err        error
	done       chan struct{}
}

func (r *parallelDownloader) hasErr() bool {
	r.Lock()
	defer r.Unlock()
	return r.err != nil
}

func (r *parallelDownloader) setErr(err error) {
	r.Lock()
	r.setErrLocked(err)
	r.Unlock()
}

func (r *parallelDownloader) setErrLocked(err error) {
	if r.err == nil && err != nil {
		r.err = err
		close(r.done)
	}
	r.notify.Broadcast()
}

const downloadBufSize = 10 << 20

var downloadBufPool = sync.Pool{
	New: func() interface{} {
		buf := make([]byte, 0, downloadBufSize)
		return &buf
	},
}

func (r *parallelDownloader) download() {
	for off := int64(0); off < r.fsize; off += r.blockSize {
		select {
		case r.concurrent <- 1:
		case <-r.done:
			return
		}
		if r.hasErr() {
			<-r.concurrent
			return
		}
		go func(off int64) {
			var size = r.blockSize
			if off+r.blockSize > r.fsize {
				size = r.fsize - off
			}
			var saved bool
			if !r.hasErr() {
				if limiter != nil {
					limiter.Wait(size)
				}
				var in io.ReadCloser
				e := try(3, func() error {
					var err error
					in, err = r.src.Get(context.Background(), r.key, off, size)
					return err
				})
				if e != nil {
					r.setErr(e)
				} else { //nolint:typecheck
					defer in.Close()
					p := downloadBufPool.Get().(*[]byte)
					*p = (*p)[:size]
					_, e = io.ReadFull(in, *p)
					if e != nil {
						r.setErr(e)
						downloadBufPool.Put(p)
					} else {
						r.Lock()
						if r.buffers != nil && r.err == nil {
							r.buffers[off] = p
							saved = true
							r.notify.Signal()
						} else {
							downloadBufPool.Put(p)
						}
						r.Unlock()
					}
				}
			}
			if !saved {
				<-r.concurrent
			}
		}(off)
	}
}

func (r *parallelDownloader) Read(b []byte) (int, error) {
	if len(b) == 0 {
		return 0, nil
	}
	r.Lock()
	if r.off >= r.fsize {
		r.Unlock()
		return 0, io.EOF
	}
	off := r.off / r.blockSize * r.blockSize
	for r.err == nil && r.buffers[off] == nil {
		r.notify.Wait()
	}
	p := r.buffers[off]
	if p == nil {
		err := r.err
		r.Unlock()
		return 0, err
	}
	n := copy(b, (*p)[r.off-off:])
	r.off += int64(n)
	var released bool
	if r.off == off+int64(len(*p)) {
		downloadBufPool.Put(p)
		delete(r.buffers, off)
		released = true
	}
	r.Unlock()
	if released {
		<-r.concurrent
	}
	if copiedBytes != nil {
		copiedBytes.IncrInt64(int64(n))
	}
	return n, nil
}

func (r *parallelDownloader) Close() {
	r.Lock()
	released := len(r.buffers)
	for _, p := range r.buffers {
		downloadBufPool.Put(p)
	}
	r.buffers = nil
	r.setErrLocked(errors.New("closed"))
	r.Unlock()
	for i := 0; i < released; i++ {
		<-r.concurrent
	}
}

func newParallelDownloader(store object.ObjectStorage, key string, size int64, bSize int64, concurrent chan int) *parallelDownloader {
	if bSize < 1 {
		panic("concurrent and blockSize must be positive integer")
	}
	down := &parallelDownloader{
		src:        store,
		key:        key,
		fsize:      size,
		blockSize:  bSize,
		concurrent: concurrent,
		buffers:    make(map[int64]*[]byte),
		done:       make(chan struct{}),
	}
	down.notify = sync.NewCond(down)
	go down.download()
	return down
}
