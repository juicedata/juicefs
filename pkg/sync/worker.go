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
	"context"
	"errors"
	"fmt"
	"os"
	"sync"
	"time"

	"github.com/juicedata/juicefs/pkg/object"
	"github.com/juicedata/juicefs/pkg/utils"
)

func deleteObj(storage object.ObjectStorage, key string, dry bool) error {
	return deleteObjWithLimit(storage, key, dry, -1)
}

func deleteObjWithLimit(storage object.ObjectStorage, key string, dry bool, limit int64) error {
	if dry {
		logger.Debugf("Will delete %s from %s", key, storage)
		deleted.Increment()
		return nil
	}
	start := time.Now()
	if err := try(3, func() error { return storage.Delete(ctx, key) }); err == nil {
		deleted.Increment()
		logger.Debugf("Deleted %s from %s in %s", key, storage, time.Since(start))
		return nil
	} else if limit == 0 {
		logger.Warnf("Deferring deletion of non-empty directory %s from %s; the object limit may have been reached: %s", key, storage, err)
		return nil
	} else {
		failed.Increment()
		logger.Errorf("Failed to delete %s from %s in %s: %s", key, storage, time.Since(start), err)
		return err
	}
}

func needCopyPerms(o1, o2 object.Object) bool {
	f1 := o1.(object.File)
	f2 := o2.(object.File)
	return f2.Mode() != f1.Mode() || f2.Owner() != f1.Owner() || f2.Group() != f1.Group()
}

func copyPerms(dst object.ObjectStorage, obj object.Object, config *Config) {
	start := time.Now()
	key := obj.Key()
	fi := obj.(object.File)
	if !fi.IsSymlink() || !config.Links {
		if fs, ok := object.As[object.FileSystem](dst); ok {
			// chmod needs to be executed after chown, because chown will change setuid setgid to be invalid.
			if err := fs.Chown(key, fi.Owner(), fi.Group()); err != nil {
				logger.Warnf("Chown %s to (%s,%s): %s", key, fi.Owner(), fi.Group(), err)
			}
			if err := fs.Chmod(key, fi.Mode()); err != nil {
				logger.Warnf("Chmod %s to %o: %s", key, fi.Mode(), err)
			}
		}
	}
	logger.Debugf("Copied permissions (%s:%s:%s) for %s in %s", fi.Owner(), fi.Group(), fi.Mode(), key, time.Since(start))
}

type holder struct {
	done chan struct{}
}

var muHolder sync.Mutex
var holders []*holder

func fetchTask(ctx context.Context, tasks chan object.Object) (t object.Object, done func()) {
	if ctx.Err() != nil {
		return nil, func() {}
	}
	muHolder.Lock()
	defer muHolder.Unlock()
	if len(holders) > 0 {
		h := holders[len(holders)-1]
		holders = holders[:len(holders)-1]
		muHolder.Unlock()
		select {
		case <-h.done:
		case <-ctx.Done():
			muHolder.Lock()
			return nil, func() {}
		}
		muHolder.Lock()
	}
	select {
	case t = <-tasks:
		if t == nil {
			return nil, func() {}
		}
	case <-ctx.Done():
		return nil, func() {}
	}
	size := t.Size()
	if size == markChecksum {
		size = withoutSize(t).Size()
	}
	if size >= maxBlock*2 {
		done := make(chan struct{})
		h := &holder{done: done}
		n := min(int(size)/maxBlock, 20)
		for i := 1; i < n; i++ {
			holders = append(holders, h)
		}
		return t, func() { close(done) }
	} else {
		return t, func() {}
	}
}

func worker(ctx context.Context, tasks chan object.Object, src, dst object.ObjectStorage, config *Config, checkpointMgr *CheckpointManager, uploads multipartUploads) {
	for {
		obj, done := fetchTask(ctx, tasks)
		if obj == nil {
			break
		}
		key := obj.Key()
		var taskErr error

		switch obj.Size() {
		case markDeleteSrc:
			taskErr = deleteObj(src, key, config.Dry)
		case markDeleteDst:
			taskErr = deleteObj(dst, key, config.Dry)
		case markCopyPerms:
			if config.Dry {
				logger.Debugf("Will copy permissions for %s", key)
			} else {
				copyPerms(dst, withoutSize(obj), config)
			}
			copied.Increment()
		case markChecksum:
			if config.Dry {
				logger.Debugf("Will compare checksum for %s", key)
				checked.Increment()
				break
			}
			obj = withoutSize(obj)
			if equal, err := checkSum(src, dst, key, nil, obj, config); err != nil {
				failed.Increment()
				taskErr = err
				break
			} else if equal {
				if config.DeleteSrc {
					if obj.IsDir() {
						srcDelayDelMu.Lock()
						srcDelayDel = append(srcDelayDel, key)
						srcDelayDelMu.Unlock()
					} else {
						taskErr = deleteObj(src, key, false)
					}
				} else if config.Perms && (!obj.IsSymlink() || !config.Links) {
					if o, e := dst.Head(context.Background(), key); e == nil {
						if needCopyPerms(obj, o) {
							copyPerms(dst, obj, config)
							copied.Increment()
						} else {
							skipped.Increment()
							skippedBytes.IncrInt64(obj.Size())
						}
					} else {
						logger.Warnf("Failed to head object %s: %s", key, e)
						failed.Increment()
						taskErr = e
					}
				} else {
					skipped.Increment()
					skippedBytes.IncrInt64(obj.Size())
				}
				break
			}
			// checkSum not equal, copy the object
			fallthrough
		default:
			if config.Dry {
				logger.Debugf("Will copy %s (%d bytes)", obj.Key(), obj.Size())
				copied.Increment()
				copiedBytes.IncrInt64(obj.Size())
				break
			}
			var err error
			var srcChksum uint32

			if config.Links && obj.IsSymlink() {
				if err = copyLink(src, dst, key); err != nil {
					logger.Errorf("copy link %s failed: %s", key, err)
				}
			} else {
				srcChksum, err = copyData(ctx, src, dst, key, obj.Size(), obj.Mtime(), config.CheckAll || config.CheckNew, uploads)
			}
			if errors.Is(err, context.Canceled) {
				// keep it pending in the checkpoint, so it will be resumed by the next run
				done()
				continue
			}
			if errors.Is(err, utils.ErrExtlink) {
				logger.Warnf("Skip external link %s: %s", key, err)
				err = utils.ErrSkipped
			}

			if err == nil && config.CheckChange {
				err = checkChange(src, dst, obj, key, config)
			}

			if err == nil && (config.CheckAll || config.CheckNew) {
				var equal bool
				if equal, err = checkSum(src, dst, key, &srcChksum, obj, config); err == nil && !equal {
					err = fmt.Errorf("checksums of copied object %s don't match", key)
				}
			}
			if err == nil {
				if mc, ok := object.As[object.MtimeChanger](dst); ok {
					if err = mc.Chtimes(obj.Key(), obj.Mtime()); err != nil && !errors.Is(err, utils.ErrNotSUP) {
						logger.Warnf("Update mtime of %s: %s", key, err)
					}
				}
				if config.Perms {
					copyPerms(dst, obj, config)
				}
				copied.Increment()
			} else if errors.Is(err, utils.ErrSkipped) {
				skipped.Increment()
			} else {
				failed.Increment()
				logger.Errorf("Failed to copy object %s: %s", key, err)
				taskErr = err
			}
			if taskErr == nil && config.DeleteSrcAfter {
				if obj.IsDir() {
					srcDelayDelMu.Lock()
					srcDelayDel = append(srcDelayDel, key)
					srcDelayDelMu.Unlock()
				} else {
					taskErr = deleteObj(src, key, false)
				}
			}
		}

		trackCheckpointCompletion(key, taskErr, checkpointMgr, config)
		incrHandled(1)
		done()
	}
}

func checkChange(src, dst object.ObjectStorage, obj object.Object, key string, config *Config) error {
	if obj == nil || config.Links && obj.IsSymlink() {
		return nil // ignore symlink
	}
	if cur, err := src.Head(ctx, key); err == nil {
		if !config.CheckAll && !config.CheckNew {
			checked.Increment()
			checkedBytes.IncrInt64(obj.Size())
		}
		equal := cur.Size() == obj.Size()
		if equal && !cur.Mtime().Equal(obj.Mtime()) {
			// Head of an object may not return the millisecond part of mtime as List
			equal = cur.Mtime().Unix() == obj.Mtime().Unix() && cur.Mtime().UnixMilli()%1000 == 0
		}
		if !equal {
			return fmt.Errorf("%s changed during sync. Original: size=%d, mtime=%s; Current: size=%d, mtime=%s",
				cur.Key(), obj.Size(), obj.Mtime(), cur.Size(), cur.Mtime())
		}
		if dstObj, err := dst.Head(ctx, key); err == nil {
			if cur.Size() != dstObj.Size() {
				return fmt.Errorf("copied %s size mismatch: original=%d, current=%d", key, obj.Size(), dstObj.Size())
			}
			return nil
		} else {
			return fmt.Errorf("check %s in %s: %s", key, dst, err)
		}
	} else if errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("object %s was removed during sync", key)
	} else {
		return fmt.Errorf("check %s in %s: %s", key, src, err)
	}
}

func copyLink(src object.ObjectStorage, dst object.ObjectStorage, key string) error {
	srcSL, ok := object.As[object.SupportSymlink](src)
	if !ok {
		return utils.ErrNotSUP
	}
	dstSL, ok := object.As[object.SupportSymlink](dst)
	if !ok {
		return utils.ErrNotSUP
	}
	p, err := srcSL.Readlink(key)
	if err != nil {
		return err
	}
	return try(3, func() (err error) {
		// TODO: use relative path based on option
		if err := dstSL.Symlink(p, key); err != nil {
			if info, err := dst.Head(ctx, key); err == nil && info.IsSymlink() {
				if cPath, err2 := dstSL.Readlink(key); err2 == nil && p == cPath {
					return nil
				}
			}
			if err := dst.Delete(ctx, key); err != nil {
				logger.Errorf("delete %s from %s failed: %s", key, dst, err)
				return err
			}
			if err := dstSL.Symlink(p, key); err != nil {
				logger.Warnf("symlink %s to %s error %s", p, key, err)
				return err
			}
		}
		return nil
	})
}

type objWithSize struct {
	object.Object
	nsize int64
}

func (o *objWithSize) Size() int64 {
	return o.nsize
}

type fileWithSize struct {
	object.File
	nsize int64
}

func (o *fileWithSize) Size() int64 {
	return o.nsize
}

type objWithMultipart struct {
	object.Object
	checkpoint *multipartUploadState
}

type fileWithMultipart struct {
	object.File
	checkpoint *multipartUploadState
}

func withSize(o object.Object, nsize int64) object.Object {
	if f, ok := o.(object.File); ok {
		return &fileWithSize{f, nsize}
	}
	return &objWithSize{o, nsize}
}

func withMultipart(o object.Object, checkpoint *multipartUploadState) object.Object {
	if f, ok := o.(object.File); ok {
		return &fileWithMultipart{f, checkpoint}
	}
	return &objWithMultipart{o, checkpoint}
}

func multipartCheckpoint(o object.Object) *multipartUploadState {
	switch w := o.(type) {
	case *objWithMultipart:
		return w.checkpoint
	case *fileWithMultipart:
		return w.checkpoint
	}
	return nil
}

func withoutMultipart(o object.Object) object.Object {
	switch w := o.(type) {
	case *objWithMultipart:
		return w.Object
	case *fileWithMultipart:
		return w.File
	}
	return o
}

func withoutSize(o object.Object) object.Object {
	switch w := o.(type) {
	case *objWithSize:
		return w.Object
	case *fileWithSize:
		return w.File
	}
	return o
}
