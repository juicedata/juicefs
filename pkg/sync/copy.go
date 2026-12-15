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

package sync

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/juicedata/juicefs/pkg/object"
	"github.com/juicedata/juicefs/pkg/utils"
	"github.com/vimeo/go-util/crc32combine"
)

var fastStreamRead = map[string]struct{}{"file": {}, "hdfs": {}, "jfs": {}, "gluster": {}}
var streamWrite = map[string]struct{}{"file": {}, "hdfs": {}, "sftp": {}, "gs": {}, "wasb": {}, "ceph": {}, "swift": {}, "webdav": {}, "jfs": {}, "gluster": {}}
var readInMem = map[string]struct{}{"mem": {}, "etcd": {}, "redis": {}, "tikv": {}, "mysql": {}, "postgres": {}, "sqlite3": {}}

func inMap(obj object.ObjectStorage, m map[string]struct{}) bool {
	_, ok := m[strings.Split(obj.String(), "://")[0]]
	return ok
}

func doCopySingle(src, dst object.ObjectStorage, key string, size int64, calChksum bool) (uint32, error) {
	if size > maxBlock && !inMap(dst, readInMem) && !inMap(src, fastStreamRead) {
		var err error
		var f *os.File
		if !inMap(dst, streamWrite) {
			// Prefetch can take all the slots needed by the fallback.
			if f, err = os.CreateTemp("", "rep"); err != nil {
				logger.Warnf("create temp file: %s", err)
				return doCopySingle0(src, dst, key, size, calChksum)
			}
			_ = os.Remove(f.Name()) // will be deleted after Close()
			defer f.Close()
		}

		downer := newParallelDownloader(src, key, size, downloadBufSize, concurrent)
		defer downer.Close()
		var in io.Reader = downer
		if f != nil {
			buf := bufPool.Get().(*[]byte)
			defer bufPool.Put(buf)
			// hide f.ReadFrom to avoid discarding buf
			if _, err = io.CopyBuffer(struct{ io.Writer }{f}, downer, *buf); err == nil {
				_, err = f.Seek(0, 0)
				in = f
			}
		}
		r := &chksumReader{in, 0, calChksum}
		if err == nil {
			err = dst.Put(ctx, key, r)
		}
		return r.chksum, err
	}
	return doCopySingle0(src, dst, key, size, calChksum)
}

func doCopySingle0(src, dst object.ObjectStorage, key string, size int64, calChksum bool) (uint32, error) {
	concurrent <- 1
	defer func() {
		<-concurrent
	}()
	var in io.ReadCloser
	var err error
	if size == 0 {
		if key == "" && !object.IsFileSystem(dst) {
			ps := strings.SplitN(dst.String(), "/", 4)
			if len(ps) == 4 && ps[3] == "" {
				logger.Warnf("empty key is not support by %s, ignore it", dst)
				return 0, nil
			}
		}
		if object.IsFileSystem(src) {
			// for check permissions
			r, err := src.Get(ctx, key, 0, -1)
			if err != nil {
				return 0, err
			}
			_ = r.Close()
		}
		in = io.NopCloser(bytes.NewReader(nil))
	} else {
		in, err = src.Get(ctx, key, 0, size)
		if err != nil {
			if _, e := src.Head(ctx, key); os.IsNotExist(e) {
				logger.Debugf("Head src %s: %s", key, err)
				err = utils.ErrSkipped
			}
			return 0, err
		}
	}
	r := &chksumReader{in, 0, calChksum}
	defer in.Close()
	err = dst.Put(ctx, key, newProgressReader(r, size))
	return r.chksum, err
}

type withProgress struct {
	r        io.Reader
	reserved int64 // bytes allowed but not yet consumed by a source read
}

func newProgressReader(r io.Reader, size int64) io.Reader {
	p := &withProgress{r: r}
	if size < 0 {
		return p
	}
	return io.LimitReader(p, size)
}

func (w *withProgress) Read(b []byte) (int, error) {
	if need := int64(len(b)) - w.reserved; need > 0 {
		if limiter != nil {
			limiter.Wait(need)
		}
		w.reserved += need
	}
	n, err := w.r.Read(b)
	w.reserved -= int64(n)
	if copiedBytes != nil {
		copiedBytes.IncrInt64(int64(n))
	}
	return n, err
}

func dynAlloc(size int) []byte {
	zeros := utils.PowerOf2(size)
	b := *dynPools[zeros].Get().(*[]byte)
	if cap(b) < size {
		panic(fmt.Sprintf("%d < %d", cap(b), size))
	}
	return b[:size]
}

func dynFree(b []byte) {
	dynPools[utils.PowerOf2(cap(b))].Put(&b)
}

var dynPools []*sync.Pool

func init() {
	dynPools = make([]*sync.Pool, 33) // 1 - 8G
	for i := 0; i < 33; i++ {
		func(bits int) {
			dynPools[i] = &sync.Pool{
				New: func() interface{} {
					b := make([]byte, 1<<bits)
					return &b
				},
			}
		}(i)
	}
}

func doUploadPart(src, dst object.ObjectStorage, srckey string, off, size int64, key, uploadID string, num int, calChksum bool) (*object.Part, uint32, error) {
	start := time.Now()
	sz := size
	var part *object.Part
	var chksum uint32
	err := try(3, func() error {
		in, err := src.Get(ctx, srckey, off, sz)
		if err != nil {
			return err
		}
		defer in.Close()
		r := &chksumReader{in, 0, calChksum}
		pr := newProgressReader(r, size)
		err = utils.ErrNotSUP
		if obj, ok := object.As[object.SupportUploadPartStream](dst); ok {
			part, err = obj.UploadPartStream(key, uploadID, num+1, pr)
		}

		if errors.Is(err, utils.ErrNotSUP) {
			data := dynAlloc(int(size))
			defer dynFree(data)
			if _, err = io.ReadFull(pr, data); err != nil {
				return err
			}
			// PartNumber starts from 1
			part, err = dst.UploadPart(ctx, key, uploadID, num+1, data)
		}
		chksum = r.chksum
		return err
	})
	if err != nil {
		logger.Warnf("Failed to copy data of %s part %d: %s", key, num, err)
		return nil, 0, fmt.Errorf("part %d: %s", num, err)
	}
	logger.Debugf("Copied data of %s part %d in %s", key, num, time.Since(start))
	return part, chksum, nil
}

func choosePartSize(upload *object.MultipartUpload, size int64) int64 {
	partSize := int64(upload.MinPartSize)
	if partSize == 0 {
		partSize = defaultPartSize
	}
	if size > partSize*int64(upload.MaxCount) {
		partSize = size / int64(upload.MaxCount)
		partSize = ((partSize-1)>>20 + 1) << 20 // align to MB
	}
	return partSize
}

func doCopyRange(stopCtx context.Context, src, dst object.ObjectStorage, key string, off, size int64, upload *object.MultipartUpload, num int, abort chan struct{}, calChksum bool) (*object.Part, uint32, error) {
	select {
	case <-abort:
		return nil, 0, fmt.Errorf("aborted")
	case concurrent <- 1:
		defer func() {
			<-concurrent
		}()
	}
	if err := stopCtx.Err(); err != nil {
		return nil, 0, err
	}

	limits := dst.Limits()
	if size <= 32<<20 || !limits.IsSupportUploadPartCopy {
		return doUploadPart(src, dst, key, off, size, key, upload.UploadID, num, calChksum)
	}

	tmpkey := fmt.Sprintf("%s.part%d", key, num)
	var up *object.MultipartUpload
	var err error
	err = try(3, func() error {
		up, err = dst.CreateMultipartUpload(ctx, tmpkey)
		return err
	})
	if err != nil {
		return nil, 0, fmt.Errorf("range(%d,%d): %s", off, size, err)
	}

	partSize := choosePartSize(up, size)
	n := int((size-1)/partSize) + 1
	logger.Debugf("Copying data of %s (range: %d,%d) as %d parts (size: %d): %s", key, off, size, n, partSize, up.UploadID)
	parts := make([]*object.Part, n)
	var tmpChksum uint32
	first := true

	for i := 0; i < n; i++ {
		sz := partSize
		if i == n-1 {
			sz = size - int64(i)*partSize
		}
		select {
		case <-abort:
			dst.AbortUpload(ctx, tmpkey, up.UploadID)
			return nil, 0, fmt.Errorf("aborted")
		default:
		}
		var chksum uint32
		parts[i], chksum, err = doUploadPart(src, dst, key, off+int64(i)*partSize, sz, tmpkey, up.UploadID, i, calChksum)
		if err != nil {
			dst.AbortUpload(ctx, tmpkey, up.UploadID)
			return nil, 0, fmt.Errorf("range(%d,%d): %s", off, size, err)
		}
		if calChksum {
			if first {
				tmpChksum = chksum
				first = false
			} else {
				tmpChksum = crc32combine.CRC32Combine(crc32.Castagnoli, tmpChksum, chksum, sz)
			}
		}
	}

	err = try(3, func() error { return dst.CompleteUpload(ctx, tmpkey, up.UploadID, parts) })
	if err != nil {
		dst.AbortUpload(ctx, tmpkey, up.UploadID)
		return nil, 0, fmt.Errorf("multipart: %s", err)
	}
	var part *object.Part
	err = try(3, func() error {
		part, err = dst.UploadPartCopy(ctx, key, upload.UploadID, num+1, tmpkey, 0, size)
		return err
	})
	_ = dst.Delete(ctx, tmpkey)
	return part, tmpChksum, err
}

func doCopyMultiple(stopCtx context.Context, src, dst object.ObjectStorage, key string, size int64, mtime time.Time, upload *object.MultipartUpload, calChksum bool, uploads multipartUploads) (uint32, error) {
	limits := dst.Limits()
	if size > limits.MaxPartSize*int64(upload.MaxCount) {
		return 0, fmt.Errorf("object size %d is too large to copy", size)
	}
	partSize := choosePartSize(upload, size)
	n := int((size-1)/partSize) + 1
	logger.Debugf("Copying data of %s as %d parts (size: %d): %s", key, n, partSize, upload.UploadID)
	abort := make(chan struct{})
	parts := make([]*object.Part, n)
	errs := make(chan error, n)
	chksums := make([]chksumWithSz, n)
	var err error

	var state *multipartUploadState
	if uploads != nil {
		state = uploads.EnsureMultipartUploadState(key, size, mtime, partSize, upload)
	}

	for i := 0; i < n; i++ {
		sz := partSize
		if i == n-1 {
			sz = size - int64(i)*partSize
		}
		if state != nil {
			if p, chksum, ok := uploads.GetMultipartPart(state, i+1, calChksum); ok {
				parts[i] = p
				errs <- nil
				if calChksum {
					chksums[i] = chksumWithSz{chksum, sz}
				}
				continue
			}
		}
		go func(num int) {
			var copyErr error
			var chksum uint32
			parts[num], chksum, copyErr = doCopyRange(stopCtx, src, dst, key, int64(num)*partSize, sz, upload, num, abort, calChksum)
			chksums[num] = chksumWithSz{chksum, sz}
			if copyErr == nil {
				if state != nil {
					uploads.MarkMultipartPart(key, state, parts[num], chksum, calChksum)
				}
			}
			errs <- copyErr
		}(i)
	}

	// wait for all parts so that in-flight ones are recorded before the upload is kept or aborted
	for i := 0; i < n; i++ {
		if e := <-errs; e != nil && err == nil {
			err = e
			close(abort)
		}
	}
	if err == nil {
		err = try(3, func() error { return dst.CompleteUpload(ctx, key, upload.UploadID, parts) })
	}
	if err != nil {
		if uploads == nil {
			dst.AbortUpload(ctx, key, upload.UploadID)
		} else if _, e := src.Head(ctx, key); os.IsNotExist(e) {
			dst.AbortUpload(ctx, key, upload.UploadID)
			uploads.FinishMultipartUpload(key)
		}
		return 0, fmt.Errorf("multipart: %w", err)
	}
	if uploads != nil {
		uploads.FinishMultipartUpload(key)
	}
	var chksum uint32
	if calChksum {
		chksum = chksums[0].chksum
		for i := 1; i < n; i++ {
			chksum = crc32combine.CRC32Combine(crc32.Castagnoli, chksum, chksums[i].chksum, chksums[i].size)
		}
	}

	return chksum, nil
}

func CopyData(src, dst object.ObjectStorage, key string, size int64, calChksum bool) (uint32, error) {
	return copyData(context.Background(), src, dst, key, size, time.Time{}, calChksum, nil)
}

// copyData stops scheduling new parts of a multipart upload once stopCtx is cancelled,
// while in-flight requests keep using the background ctx and run to completion.
func copyData(stopCtx context.Context, src, dst object.ObjectStorage, key string, size int64, mtime time.Time, calChksum bool, uploads multipartUploads) (uint32, error) {
	start := time.Now()
	var err error
	var srcChksum uint32
	if size <= multipartCheckpointThreshold {
		uploads = nil
	}
	if size < max(int64(dst.Limits().MinPartSize*2), maxBlock) {
		err = try(3, func() (err error) {
			srcChksum, err = doCopySingle(src, dst, key, size, calChksum)
			return
		})
	} else {
		var upload *object.MultipartUpload
		if uploads != nil {
			upload = uploads.FindMultipartUpload(key, size, mtime)
		}
		if upload != nil {
			srcChksum, err = doCopyMultiple(stopCtx, src, dst, key, size, mtime, upload, calChksum, uploads)
			if err != nil && stopCtx.Err() == nil {
				dst.AbortUpload(ctx, key, upload.UploadID)
				uploads.FinishMultipartUpload(key)
				upload = nil
			}
		}
		if upload == nil {
			if upload, err = dst.CreateMultipartUpload(ctx, key); err == nil {
				srcChksum, err = doCopyMultiple(stopCtx, src, dst, key, size, mtime, upload, calChksum, uploads)
			} else if err == utils.ErrNotSUP {
				err = try(3, func() (err error) {
					srcChksum, err = doCopySingle(src, dst, key, size, calChksum)
					return
				})
			} else { // other error retry
				if err = try(2, func() error {
					upload, err = dst.CreateMultipartUpload(ctx, key)
					return err
				}); err == nil {
					srcChksum, err = doCopyMultiple(stopCtx, src, dst, key, size, mtime, upload, calChksum, uploads)
				}
			}
		}
	}

	if err == nil {
		logger.Debugf("Copied data of %s (%d bytes) in %s", key, size, time.Since(start))
	} else if errors.Is(err, context.Canceled) {
		logger.Infof("Stopped copying data of %s in %s: %s", key, time.Since(start), err)
	} else {
		if _, e := src.Head(ctx, key); os.IsNotExist(e) {
			logger.Debugf("Head src %s: %s", key, err)
			err = utils.ErrSkipped
			return 0, err
		}
		logger.Errorf("Failed to copy data of %s in %s: %s", key, time.Since(start), err)
	}
	return srcChksum, err
}
