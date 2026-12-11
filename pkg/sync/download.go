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
// them in order. A block holds a slot of concurrent only while it is being
// downloaded, and a slot of bufs until it is consumed by Read or discarded.
// The first download error fails the whole downloader.
type parallelDownloader struct {
	src        object.ObjectStorage
	key        string
	fsize      int64
	blockSize  int64
	concurrent chan int // limits in-flight requests, shared with other copies
	bufs       chan int // limits memory of prefetched blocks
	ctx        context.Context
	cancel     context.CancelCauseFunc
	blocks     chan chan block // in-order results of started downloads

	mu  sync.Mutex // serializes Read and Close
	buf *[]byte    // current block, holds a slot
	cur []byte     // unread part of buf
	off int64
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
	defer func() {
		close(r.blocks)
		<-r.ctx.Done()              // until Close or the first error
		for res := range r.blocks { // blocks not taken by Read
			r.discard(res)
		}
	}()
	for off := int64(0); off < r.fsize; off += r.blockSize {
		select {
		case r.bufs <- 1:
		case <-r.ctx.Done():
			return
		}
		select {
		case r.concurrent <- 1:
		case <-r.ctx.Done():
			<-r.bufs
			return
		}
		res := make(chan block, 1)
		r.blocks <- res // never blocks: queued blocks <= held bufs <= cap(blocks)
		go func(off, size int64) {
			blk := r.fetch(off, size)
			<-r.concurrent
			res <- blk
		}(off, min(r.blockSize, r.fsize-off))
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
		r.cancel(err)
		return block{err: err}
	}
	defer in.Close()
	p := downloadBufPool.Get().(*[]byte)
	*p = (*p)[:size]
	if _, err = io.ReadFull(in, *p); err != nil {
		downloadBufPool.Put(p)
		r.cancel(err)
		return block{err: err}
	}
	return block{buf: p}
}

func (r *parallelDownloader) Read(b []byte) (int, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if err := context.Cause(r.ctx); err != nil {
		if r.buf != nil {
			r.releaseBuf()
		}
		return 0, err
	}
	if len(b) == 0 {
		return 0, nil
	}
	if r.off >= r.fsize {
		r.cancel(io.EOF)
		return 0, io.EOF
	}
	if r.buf == nil {
		res, ok := <-r.blocks
		if !ok { // canceled before all blocks were queued
			return 0, context.Cause(r.ctx)
		}
		var blk block
		select {
		case blk = <-res:
		case <-r.ctx.Done():
			go r.discard(res)
			return 0, context.Cause(r.ctx)
		}
		if blk.err != nil {
			<-r.bufs
			return 0, context.Cause(r.ctx)
		}
		r.buf, r.cur = blk.buf, *blk.buf
	}
	n := copy(b, r.cur)
	r.cur = r.cur[n:]
	r.off += int64(n)
	if len(r.cur) == 0 {
		r.releaseBuf()
	}
	if r.off >= r.fsize {
		r.cancel(io.EOF) // let the scheduler exit even if Close is not called
	}
	if copiedBytes != nil {
		copiedBytes.IncrInt64(int64(n))
	}
	return n, nil
}

func (r *parallelDownloader) releaseBuf() {
	downloadBufPool.Put(r.buf)
	r.buf, r.cur = nil, nil
	<-r.bufs
}

// discard waits for a block that will not be read and releases its buf.
func (r *parallelDownloader) discard(res chan block) {
	if blk := <-res; blk.buf != nil {
		downloadBufPool.Put(blk.buf)
	}
	<-r.bufs
}

// Close stops prefetching and releases all held slots. It must be called
// unless the downloader has been read to EOF.
func (r *parallelDownloader) Close() {
	r.cancel(errDownloaderClosed) // also wakes up a concurrent Read
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.buf != nil {
		r.releaseBuf()
	}
}

func newParallelDownloader(store object.ObjectStorage, key string, size int64, bSize int64, concurrent, bufs chan int) *parallelDownloader {
	if bSize < 1 {
		panic("concurrent and blockSize must be positive integer")
	}
	ctx, cancel := context.WithCancelCause(context.Background())
	down := &parallelDownloader{
		src:        store,
		key:        key,
		fsize:      size,
		blockSize:  bSize,
		concurrent: concurrent,
		bufs:       bufs,
		ctx:        ctx,
		cancel:     cancel,
		blocks:     make(chan chan block, max(cap(bufs), 1)),
	}
	go down.download()
	return down
}
