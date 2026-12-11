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

// parallelDownloader prefetches blocks of an object concurrently and returns
// them in order. Each queued block holds one slot of concurrent until it is
// consumed by Read or discarded by Close.
type parallelDownloader struct {
	src        object.ObjectStorage
	key        string
	fsize      int64
	blockSize  int64
	concurrent chan int
	ctx        context.Context
	cancel     context.CancelFunc
	blocks     chan chan block // in-order results of started downloads

	mu  sync.Mutex // serializes Read and Close
	buf *[]byte    // current block, holds a slot
	cur []byte     // unread part of buf
	off int64
	err error
}

type block struct {
	buf *[]byte
	err error
}

var errDownloaderClosed = errors.New("closed")

const downloadBufSize = 10 << 20

var downloadBufPool = sync.Pool{
	New: func() interface{} {
		buf := make([]byte, 0, downloadBufSize)
		return &buf
	},
}

func (r *parallelDownloader) download() {
	defer close(r.blocks)
	for off := int64(0); off < r.fsize; off += r.blockSize {
		select {
		case r.concurrent <- 1:
		case <-r.ctx.Done():
			return
		}
		res := make(chan block, 1)
		r.blocks <- res // never blocks: queued blocks <= held slots <= cap(blocks)
		go func(off, size int64) { res <- r.fetch(off, size) }(off, min(r.blockSize, r.fsize-off))
	}
}

func (r *parallelDownloader) fetch(off, size int64) block {
	if limiter != nil {
		limiter.Wait(size)
	}
	var in io.ReadCloser
	err := try(3, func() (err error) {
		in, err = r.src.Get(r.ctx, r.key, off, size)
		return err
	})
	if err != nil {
		return block{err: err}
	}
	defer in.Close()
	p := downloadBufPool.Get().(*[]byte)
	*p = (*p)[:size]
	if _, err = io.ReadFull(in, *p); err != nil {
		downloadBufPool.Put(p)
		return block{err: err}
	}
	return block{buf: p}
}

func (r *parallelDownloader) Read(b []byte) (int, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.err != nil {
		return 0, r.err
	}
	if len(b) == 0 {
		return 0, nil
	}
	if r.off >= r.fsize {
		return 0, io.EOF
	}
	if r.buf == nil {
		res, ok := <-r.blocks
		if !ok { // closed by a concurrent Close
			return 0, errDownloaderClosed
		}
		blk := <-res
		if blk.err != nil {
			<-r.concurrent
			r.shutdown(blk.err)
			return 0, blk.err
		}
		r.buf, r.cur = blk.buf, *blk.buf
	}
	n := copy(b, r.cur)
	r.cur = r.cur[n:]
	r.off += int64(n)
	if len(r.cur) == 0 {
		r.releaseBuf()
	}
	if copiedBytes != nil {
		copiedBytes.IncrInt64(int64(n))
	}
	return n, nil
}

func (r *parallelDownloader) releaseBuf() {
	downloadBufPool.Put(r.buf)
	r.buf, r.cur = nil, nil
	<-r.concurrent
}

// shutdown stops prefetching and releases all held slots; the caller holds r.mu.
func (r *parallelDownloader) shutdown(err error) {
	r.err = err
	r.cancel()
	if r.buf != nil {
		r.releaseBuf()
	}
	go func() { // in-flight downloads release their slots when they finish
		for res := range r.blocks {
			if blk := <-res; blk.buf != nil {
				downloadBufPool.Put(blk.buf)
			}
			<-r.concurrent
		}
	}()
}

func (r *parallelDownloader) Close() {
	r.cancel() // abort in-flight Get so a concurrent Read returns soon
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.err == nil {
		r.shutdown(errDownloaderClosed)
	}
}

func newParallelDownloader(store object.ObjectStorage, key string, size int64, bSize int64, concurrent chan int) *parallelDownloader {
	if bSize < 1 {
		panic("concurrent and blockSize must be positive integer")
	}
	ctx, cancel := context.WithCancel(context.Background())
	down := &parallelDownloader{
		src:        store,
		key:        key,
		fsize:      size,
		blockSize:  bSize,
		concurrent: concurrent,
		ctx:        ctx,
		cancel:     cancel,
		blocks:     make(chan chan block, max(cap(concurrent), 1)),
	}
	go down.download()
	return down
}
