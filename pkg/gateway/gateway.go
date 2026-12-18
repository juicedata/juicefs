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

package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	jsoniter "github.com/json-iterator/go"
	"github.com/minio/minio-go/v7/pkg/tags"
	"github.com/minio/minio/pkg/bucket/policy"
	"github.com/minio/minio/pkg/madmin"
	"golang.org/x/sync/errgroup"

	"github.com/google/uuid"
	"github.com/minio/minio-go/v7/pkg/s3utils"
	minio "github.com/minio/minio/cmd"
	xhttp "github.com/minio/minio/cmd/http"

	"github.com/juicedata/juicefs/pkg/fs"
	"github.com/juicedata/juicefs/pkg/meta"
	"github.com/juicedata/juicefs/pkg/utils"
	"github.com/juicedata/juicefs/pkg/vfs"
)

const (
	sep            = "/"
	metaBucket     = ".sys"
	bucketLockDir  = ".bucket-locks"
	bucketTrashDir = ".bucket-trash"
	subDirPrefix   = 3 // 16^3=4096 slots
)

var mctx meta.Context
var logger = utils.GetLogger("juicefs")
var bucketLockOwner atomic.Uint64
var bucketLockTimeout = minio.NewDynamicTimeout(2*time.Minute, 1*time.Minute)

type Config struct {
	MultiBucket bool
	Bucket      string
	KeepEtag    bool
	Umask       uint16
	ObjTag      bool
	ObjMeta     bool
	HeadDir     bool
	HideDir     bool
	ReadOnly    bool
}

func NewJFSGateway(jfs *fs.FileSystem, conf *vfs.Config, gConf *Config) (minio.ObjectLayer, error) {
	mctx = meta.NewContext(uint32(os.Getpid()), uint32(utils.GetCurrentUID()), []uint32{uint32(utils.GetCurrentGID())})
	jfsObj := &jfsObjects{fs: jfs, conf: conf, listPool: minio.NewTreeWalkPool(time.Second * 10), gConf: gConf, nsMutex: minio.NewNSLock(false), done: make(chan struct{})}
	if gConf.MultiBucket && !gConf.ReadOnly {
		if eno := jfs.MkdirAll(mctx, jfsObj.tpath(bucketTrashDir), 0777, gConf.Umask); eno != 0 {
			return nil, fmt.Errorf("create bucket trash directory: %w", eno)
		}
	}
	if !gConf.ReadOnly {
		jfsObj.wg.Add(1)
		go jfsObj.cleanup()
	}
	return jfsObj, nil
}

type jfsObjects struct {
	conf       *vfs.Config
	fs         *fs.FileSystem
	listPool   *minio.TreeWalkPool
	nsMutex    *minio.NsLockMap
	gConf      *Config
	writeLocks objectLocks
	done       chan struct{}
	wg         sync.WaitGroup
	closeOnce  sync.Once
}

type objectLocks struct {
	mu    sync.Mutex
	locks map[[2]string]chan struct{}
}

func (m *objectLocks) lock(bucket, object string) func() {
	key := [2]string{bucket, object}
	m.mu.Lock()
	if m.locks == nil {
		m.locks = make(map[[2]string]chan struct{})
	}
	for m.locks[key] != nil {
		done := m.locks[key]
		m.mu.Unlock()
		<-done
		m.mu.Lock()
	}
	done := make(chan struct{})
	m.locks[key] = done
	m.mu.Unlock()

	return func() {
		m.mu.Lock()
		delete(m.locks, key)
		close(done)
		m.mu.Unlock()
	}
}

func (n *jfsObjects) PutObjectMetadata(ctx context.Context, s string, s2 string, options minio.ObjectOptions) (minio.ObjectInfo, error) {
	return minio.ObjectInfo{}, minio.NotImplemented{}
}

func (n *jfsObjects) NSScanner(ctx context.Context, bf *minio.BloomFilter, updates chan<- madmin.DataUsageInfo) error {
	return nil
}

func (n *jfsObjects) IsCompressionSupported() bool {
	return false
}

func (n *jfsObjects) IsEncryptionSupported() bool {
	return false
}

// IsReady returns whether the layer is ready to take requests.
func (n *jfsObjects) IsReady(_ context.Context) bool {
	return true
}

func (n *jfsObjects) Shutdown(ctx context.Context) error {
	n.closeOnce.Do(func() {
		close(n.done)
		n.wg.Wait()
	})
	return n.fs.Close()
}

func (n *jfsObjects) StorageInfo(ctx context.Context) (info minio.StorageInfo, errors []error) {
	sinfo := minio.StorageInfo{}
	sinfo.Backend.Type = madmin.FS
	return sinfo, nil
}

func jfsToObjectErr(ctx context.Context, err error, params ...string) error {
	if err == nil {
		return nil
	}
	bucket := ""
	object := ""
	uploadID := ""
	switch len(params) {
	case 3:
		uploadID = params[2]
		fallthrough
	case 2:
		object = params[1]
		fallthrough
	case 1:
		bucket = params[0]
	}

	if eno, ok := err.(syscall.Errno); !ok {
		logger.Errorf("error: %s bucket: %s, object: %s, uploadID: %s", err, bucket, object, uploadID)
		return err
	} else if eno == 0 {
		return nil
	}

	switch {
	case fs.IsNotExist(err):
		if uploadID != "" {
			return minio.InvalidUploadID{
				UploadID: uploadID,
			}
		}
		if object != "" {
			return minio.ObjectNotFound{Bucket: bucket, Object: object}
		}
		return minio.BucketNotFound{Bucket: bucket}
	case fs.IsExist(err):
		if object != "" {
			return minio.PrefixAccessDenied{Bucket: bucket, Object: object}
		}
		return minio.BucketAlreadyOwnedByYou{Bucket: bucket}
	case fs.IsNotEmpty(err):
		if object != "" {
			return minio.PrefixAccessDenied{Bucket: bucket, Object: object}
		}
		return minio.BucketNotEmpty{Bucket: bucket}
	default:
		logger.Errorf("other error: %s bucket: %s, object: %s, uploadID: %s", err, bucket, object, uploadID)
		return err
	}
}

// objectCommitErr maps errors from the final commit (rename/mkdir) of a user
// object. ENOENT is ambiguous (concurrent bucket deletion vs. pruned parent
// dir or removed temp file), so check the bucket root with an uncached lookup
// and only report BucketNotFound when the bucket is really gone.
func (n *jfsObjects) objectCommitErr(ctx context.Context, err error, bucket, object string, params ...string) error {
	if n.gConf.MultiBucket && errors.Is(err, syscall.ENOENT) {
		var inode meta.Ino
		var attr meta.Attr
		switch errno := n.fs.Meta().Lookup(mctx, meta.RootInode, bucket, &inode, &attr, false); errno {
		case 0: // bucket still exists, keep the original mapping
		case syscall.ENOENT:
			return minio.BucketNotFound{Bucket: bucket}
		default: // surface metadata failures instead of masking them
			err = errno
		}
	}
	return jfsToObjectErr(ctx, err, append([]string{bucket, object}, params...)...)
}

// isValidBucketName verifies whether a bucket name is valid.
func (n *jfsObjects) isValidBucketName(bucket string) error {
	if strings.HasPrefix(bucket, minio.MinioMetaBucket) {
		return nil
	}
	if s3utils.CheckValidBucketNameStrict(bucket) != nil {
		return minio.BucketNameInvalid{Bucket: bucket}
	}
	if !n.gConf.MultiBucket && bucket != n.gConf.Bucket {
		return minio.BucketNotFound{Bucket: bucket}
	}
	return nil
}

func (n *jfsObjects) path(p ...string) string {
	if !n.gConf.MultiBucket && len(p) > 0 && p[0] == n.gConf.Bucket {
		p = p[1:]
	}
	return sep + minio.PathJoin(p...)
}

func (n *jfsObjects) isReservedObject(bucket, object string) bool {
	if n.gConf.MultiBucket || bucket != n.gConf.Bucket {
		return false
	}
	clean := path.Clean(sep + object)
	for _, reserved := range []string{metaBucket, minio.MinioMetaBucket} {
		prefix := sep + reserved
		if clean == prefix || strings.HasPrefix(clean, prefix+sep) {
			return true
		}
	}
	return false
}

func (n *jfsObjects) checkObject(ctx context.Context, bucket, object string) error {
	if err := n.checkBucket(ctx, bucket); err != nil {
		return err
	}
	if n.isReservedObject(bucket, object) {
		return minio.PrefixAccessDenied{Bucket: bucket, Object: object}
	}
	return nil
}

func (n *jfsObjects) tpath(p ...string) string {
	return sep + metaBucket + n.path(p...)
}

func (n *jfsObjects) upath(bucket, uploadID string) string {
	return n.tpath(bucket, "uploads", uploadID[:subDirPrefix], uploadID)
}

func (n *jfsObjects) ppath(bucket, uploadID, part string) string {
	return n.tpath(bucket, "uploads", uploadID[:subDirPrefix], uploadID, part)
}

func (n *jfsObjects) ppathFlat(bucket, uploadID, part string) string { // compatible with tmp files uploaded by old versions(<1.2)
	return n.tpath(bucket, "uploads", uploadID, part)
}

func (n *jfsObjects) DeleteBucket(ctx context.Context, bucket string, forceDelete bool) error {
	if err := n.isValidBucketName(bucket); err != nil {
		return err
	}
	if !n.gConf.MultiBucket {
		return minio.BucketNotEmpty{Bucket: bucket}
	}
	lk, err := n.lockBucket(ctx)
	if err != nil {
		return err
	}
	defer lk.Unlock()
	return n.deleteBucketNoLock(ctx, bucket)
}

func (n *jfsObjects) deleteBucketNoLock(ctx context.Context, bucket string) error {
	eno := n.fs.Delete(mctx, n.path(bucket))
	if eno != 0 && !errors.Is(eno, syscall.ENOENT) {
		return jfsToObjectErr(ctx, eno, bucket)
	}
	trash := n.tpath(bucketTrashDir, minio.MustGetUUID())
	if teno := n.fs.Rename(mctx, n.tpath(bucket), trash, 0); teno != 0 && !fs.IsNotExist(teno) {
		logger.Errorf("move temporary files of bucket %s to trash: %s", bucket, teno)
		return jfsToObjectErr(ctx, teno, bucket)
	}
	if meno := n.fs.Delete(mctx, n.path(minio.MinioMetaBucket, minio.BucketMetaPrefix, bucket, minio.BucketMetadataFile)); meno != 0 && !errors.Is(meno, syscall.ENOENT) {
		logger.Errorf("delete bucket metadata: %s", meno)
	}
	_ = n.fs.Delete(mctx, n.path(minio.MinioMetaBucket, minio.BucketMetaPrefix, bucket))
	return jfsToObjectErr(ctx, eno, bucket)
}

func (n *jfsObjects) MakeBucketWithLocation(ctx context.Context, bucket string, options minio.BucketOptions) error {
	if bucket == minio.MinioMetaBucket {
		return n.makeBucketNoLock(ctx, bucket)
	}

	if err := n.isValidBucketName(bucket); err != nil {
		return err
	}
	if !n.gConf.MultiBucket {
		return nil
	}

	lk, err := n.lockBucket(ctx)
	if err != nil {
		return err
	}
	defer lk.Unlock()
	return n.makeBucketNoLock(ctx, bucket)
}

func (n *jfsObjects) makeBucketNoLock(ctx context.Context, bucket string) error {
	eno := n.fs.Mkdir(mctx, n.path(bucket), 0777, n.gConf.Umask)
	if eno == 0 {
		metadata := minio.NewBucketMetadata(bucket)
		if err := metadata.Save(ctx, n); err != nil {
			if rerr := n.deleteBucketNoLock(ctx, bucket); rerr != nil {
				logger.Errorf("rollback bucket %s: %s", bucket, rerr)
			}
			return err
		}
	}
	return jfsToObjectErr(ctx, eno, bucket)
}

func (n *jfsObjects) GetBucketInfo(ctx context.Context, bucket string) (bi minio.BucketInfo, err error) {
	if err := n.isValidBucketName(bucket); err != nil {
		return bi, err
	}
	fi, eno := n.fs.Stat(mctx, n.path(bucket))
	if eno == 0 {
		bi = minio.BucketInfo{
			Name:    bucket,
			Created: time.Unix(fi.Atime()/1000, 0),
		}
	}
	return bi, jfsToObjectErr(ctx, eno, bucket)
}

// Ignores all reserved bucket names or invalid bucket names.
func isReservedOrInvalidBucket(bucketEntry string, strict bool) bool {
	if err := s3utils.CheckValidBucketName(bucketEntry); err != nil {
		return true
	}
	return bucketEntry == metaBucket
}

func (n *jfsObjects) ListBuckets(ctx context.Context) (buckets []minio.BucketInfo, err error) {
	if !n.gConf.MultiBucket {
		fi, eno := n.fs.Stat(mctx, "/")
		if eno != 0 {
			return nil, jfsToObjectErr(ctx, eno)
		}
		buckets = []minio.BucketInfo{{
			Name:    n.gConf.Bucket,
			Created: time.Unix(fi.Atime()/1000, 0),
		}}
		return buckets, nil
	}
	f, eno := n.fs.Open(mctx, sep, 0)
	if eno != 0 {
		return nil, jfsToObjectErr(ctx, eno)
	}
	defer f.Close(mctx)
	entries, eno := f.Readdir(mctx, 10000)
	if eno != 0 {
		return nil, jfsToObjectErr(ctx, eno)
	}

	for _, entry := range entries {
		// Ignore all reserved bucket names and invalid bucket names.
		if isReservedOrInvalidBucket(entry.Name(), false) || n.isValidBucketName(entry.Name()) != nil {
			continue
		}
		if entry.IsDir() {
			buckets = append(buckets, minio.BucketInfo{
				Name:    entry.Name(),
				Created: time.Unix(entry.(*fs.FileStat).Atime()/1000, 0),
			})
		}
	}

	// Sort bucket infos by bucket name.
	sort.Slice(buckets, func(i, j int) bool {
		return buckets[i].Name < buckets[j].Name
	})
	return buckets, nil
}

func (n *jfsObjects) isLeafDir(bucket, leafPath string) bool {
	return false
}

func (n *jfsObjects) isLeaf(bucket, leafPath string) bool {
	return !strings.HasSuffix(leafPath, "/")
}

func (n *jfsObjects) listDirFactory() minio.ListDirFunc {
	return func(bucket, prefixDir, prefixEntry string) (emptyDir bool, entries []*minio.Entry, delayIsLeaf bool) {
		if n.isReservedObject(bucket, prefixDir) {
			return true, nil, false
		}
		f, eno := n.fs.Open(mctx, n.path(bucket, prefixDir), 0)
		if eno != 0 {
			return fs.IsNotExist(eno), nil, false
		}
		defer f.Close(mctx)
		if !n.gConf.HideDir {
			if fi, _ := f.Stat(); fi.(*fs.FileStat).Atime() == 0 && prefixEntry == "" {
				entries = append(entries, &minio.Entry{Name: ""})
			}
		}

		fis, eno := f.Readdir(mctx, 0)
		if eno != 0 {
			return
		}
		root := path.Clean(n.path(bucket, prefixDir)) == sep
		for _, fi := range fis {
			if root && (fi.Name() == metaBucket || fi.Name() == minio.MinioMetaBucket) {
				continue
			}
			if stat, ok := fi.(*fs.FileStat); ok && stat.IsSymlink() {
				var err syscall.Errno
				p := n.path(bucket, prefixDir, fi.Name())
				if fi, err = n.fs.Stat(mctx, p); err != 0 {
					logger.Errorf("stat %s: %s", p, err)
					continue
				}
			}
			entry := &minio.Entry{Name: fi.Name(), Info: fi}

			if fi.IsDir() {
				entry.Name += sep
			}
			entries = append(entries, entry)
		}
		if len(entries) == 0 {
			return true, nil, false
		}
		entries, delayIsLeaf = minio.FilterListEntries(bucket, prefixDir, entries, prefixEntry, n.isLeaf)
		return false, entries, delayIsLeaf
	}
}

func (n *jfsObjects) checkBucket(ctx context.Context, bucket string) error {
	if err := n.isValidBucketName(bucket); err != nil {
		return err
	}
	bucketPath := n.path(bucket)
	if bucketPath != "/" { // no need to stat "/" in every request
		if _, eno := n.fs.Stat(mctx, bucketPath); eno != 0 {
			return jfsToObjectErr(ctx, eno, bucket)
		}
	}
	return nil
}

// ListObjects lists all blobs in JFS bucket filtered by prefix.
func (n *jfsObjects) ListObjects(ctx context.Context, bucket, prefix, marker, delimiter string, maxKeys int) (loi minio.ListObjectsInfo, err error) {
	if err := n.checkBucket(ctx, bucket); err != nil {
		return loi, err
	}
	getObjectInfo := func(ctx context.Context, bucket, object string, fi_ any) (obj minio.ObjectInfo, err error) {
		var eno syscall.Errno
		var info *minio.ObjectInfo
		if fi_ == nil {
			var fi *fs.FileStat
			fi, eno = n.fs.Stat(mctx, n.path(bucket, object))
			if eno == 0 {
				size := fi.Size()
				if fi.IsDir() {
					size = 0
				}
				info = &minio.ObjectInfo{
					Bucket:   bucket,
					ModTime:  fi.ModTime(),
					Size:     size,
					IsDir:    fi.IsDir(),
					AccTime:  fi.ModTime(),
					IsLatest: true,
				}
			}

			// replace links to external file systems with empty files
			if errors.Is(eno, syscall.ENOTSUP) {
				now := time.Now()
				info = &minio.ObjectInfo{
					Bucket:   bucket,
					ModTime:  now,
					Size:     0,
					IsDir:    false,
					AccTime:  now,
					IsLatest: true,
				}
				eno = 0
			}
		} else {
			fi := fi_.(*fs.FileStat)
			info = &minio.ObjectInfo{
				Bucket:   bucket,
				Name:     fi.Name(),
				ModTime:  fi.ModTime(),
				Size:     fi.Size(),
				IsDir:    fi.IsDir(),
				AccTime:  fi.ModTime(),
				IsLatest: true,
			}
			if fi.IsDir() {
				info.Size = 0
			}
		}

		if info == nil {
			return obj, jfsToObjectErr(ctx, eno, bucket, object)
		}
		info.Name = object
		if n.gConf.KeepEtag && !strings.HasSuffix(object, sep) {
			etag, _ := n.fs.GetXattr(mctx, n.path(bucket, object), s3Etag)
			info.ETag = string(etag)
		}
		return *info, jfsToObjectErr(ctx, eno, bucket, object)
	}

	if maxKeys == 0 {
		maxKeys = -1 // list as many objects as possible
	}
	return minio.ListObjects(ctx, n, bucket, prefix, marker, delimiter, maxKeys, n.listPool, n.listDirFactory(), n.isLeaf, n.isLeafDir, getObjectInfo, getObjectInfo)
}

// ListObjectsV2 lists all blobs in JFS bucket filtered by prefix
func (n *jfsObjects) ListObjectsV2(ctx context.Context, bucket, prefix, continuationToken, delimiter string, maxKeys int,
	fetchOwner bool, startAfter string) (loi minio.ListObjectsV2Info, err error) {
	if err := n.isValidBucketName(bucket); err != nil {
		return minio.ListObjectsV2Info{}, err
	}
	// fetchOwner is not supported and unused.
	marker := continuationToken
	if marker == "" {
		marker = startAfter
	}
	resultV1, err := n.ListObjects(ctx, bucket, prefix, marker, delimiter, maxKeys)
	if err == nil {
		loi = minio.ListObjectsV2Info{
			Objects:               resultV1.Objects,
			Prefixes:              resultV1.Prefixes,
			ContinuationToken:     continuationToken,
			NextContinuationToken: resultV1.NextMarker,
			IsTruncated:           resultV1.IsTruncated,
		}
	}
	return loi, err
}

func (n *jfsObjects) setFileAtime(p string, atime int64) {
	if f, eno := n.fs.Open(mctx, p, 0); eno == 0 {
		defer f.Close(mctx)
		if eno := f.Utime(mctx, atime, -1); eno != 0 {
			logger.Warnf("set atime of %s: %s", p, eno)
		}
	} else if eno != syscall.ENOENT {
		logger.Warnf("open %s: %s", p, eno)
	}
}

func (n *jfsObjects) DeleteObject(ctx context.Context, bucket, object string, options minio.ObjectOptions) (info minio.ObjectInfo, err error) {
	if err = n.checkObject(ctx, bucket, object); err != nil {
		return
	}
	err = n.delObj(bucket, object)
	info.Bucket = bucket
	info.Name = object
	return info, jfsToObjectErr(ctx, err, bucket, object)
}

// pruneEmptyDirs removes dir and its now-empty ancestor directories, going up
// until (but not including) the bucket root. It only operates within the bucket
// subtree and stops at the bucket root, a still non-empty or already removed
// directory, or an explicit directory object (marked with atime==0, kept).
func (n *jfsObjects) pruneEmptyDirs(root, dir string) error {
	// A path-boundary prefix so a sibling that merely shares a name prefix (e.g.
	// bucket "foobar" vs root "/foo") is not treated as inside the bucket subtree.
	prefix := strings.TrimSuffix(root, sep) + sep
	for dir != root && strings.HasPrefix(dir, prefix) {
		if fi, _ := n.fs.Stat(mctx, dir); fi == nil || fi.Atime() == 0 {
			break
		}
		if eno := n.fs.Rmdir(mctx, dir); eno != 0 {
			if fs.IsNotEmpty(eno) || fs.IsNotExist(eno) {
				break
			}
			return eno
		}
		dir = path.Dir(dir)
	}
	return nil
}

// delObj removes the given object, whether it is a file or directory, and then
// removes its empty, removable parent directories.
func (n *jfsObjects) delObj(bucket string, object string) error {
	root := n.path(bucket)
	p := path.Clean(n.path(bucket, object))
	if p == root {
		return nil
	}
	var eno syscall.Errno
	if strings.HasSuffix(object, sep) {
		var dir *fs.File
		if dir, eno = n.fs.Lopen(mctx, p, 0); eno == 0 {
			defer dir.Close(mctx)
			fi, _ := dir.Stat()
			explicit := fi.(*fs.FileStat).Atime() == 0
			if !fi.IsDir() || (!explicit && !n.gConf.HeadDir) {
				return nil
			}
			if eno = n.fs.Rmdir(mctx, p); fs.IsNotEmpty(eno) && explicit {
				// Keep the children and clear only the explicit directory marker.
				if e := dir.Utime(mctx, time.Now().UnixMilli(), -1); e != 0 {
					return e
				}
			}
		}
	} else {
		eno = n.fs.Unlink(mctx, p)
	}
	if eno != 0 {
		if fs.IsNotEmpty(eno) || fs.IsNotExist(eno) || eno == syscall.ENOTDIR || eno == syscall.EISDIR {
			return nil
		}
		return eno
	}
	// the object is already gone, so a leftover empty directory must not fail the delete
	if err := n.pruneEmptyDirs(root, path.Dir(p)); err != nil {
		logger.Warnf("prune empty dirs of %s: %s", p, err)
	}
	return nil
}

func (n *jfsObjects) DeleteObjects(ctx context.Context, bucket string, objects []minio.ObjectToDelete, options minio.ObjectOptions) (objs []minio.DeletedObject, errs []error) {
	objs = make([]minio.DeletedObject, len(objects))
	errs = make([]error, len(objects))
	// objs must be filled even on error: the minio handler maps each result
	// back to its request index via the fields of objs[idx], so a zero-value
	// entry makes the lookup miss and collapses every result onto index 0.
	for idx, object := range objects {
		objs[idx] = minio.DeletedObject{ObjectName: object.ObjectName, VersionID: object.VersionID}
	}
	if err := n.checkBucket(ctx, bucket); err != nil {
		for idx := range objects {
			errs[idx] = minio.BucketNotFound{Bucket: bucket}
		}
		return
	}
	delMap := make(map[string][]int)
	for idx, o := range objects {
		if n.isReservedObject(bucket, o.ObjectName) {
			errs[idx] = minio.PrefixAccessDenied{Bucket: bucket, Object: o.ObjectName}
			continue
		}
		if strings.HasSuffix(o.ObjectName, sep) {
			continue
		}
		p := path.Dir(path.Clean(n.path(bucket, o.ObjectName)))
		delMap[p] = append(delMap[p], idx)
	}
	root := n.path(bucket)
	var g errgroup.Group
	g.SetLimit(runtime.NumCPU())
	for ppath := range delMap {
		ppath := ppath
		idxs := delMap[ppath]
		ps := make([]string, len(idxs))
		for i, idx := range idxs {
			ps[i] = n.path(bucket, objects[idx].ObjectName)
		}
		g.Go(func() error {
			// will ignore dir
			if eno := n.fs.BatchDeleteEntries(mctx, ppath, ps); eno != 0 {
				// The batch may be partially committed or aborted by a single entry,
				// so retry one by one to give each key its own result.
				for _, idx := range idxs {
					name := objects[idx].ObjectName
					errs[idx] = jfsToObjectErr(ctx, n.delObj(bucket, name), bucket, name)
				}
				return nil
			}
			if err := n.pruneEmptyDirs(root, ppath); err != nil {
				logger.Warnf("prune empty dirs of %s: %s", ppath, err)
			}
			return nil
		})
	}
	_ = g.Wait()
	// A directory emptied by the file batch needs no marker update.
	for idx, o := range objects {
		if errs[idx] == nil && strings.HasSuffix(o.ObjectName, sep) {
			errs[idx] = jfsToObjectErr(ctx, n.delObj(bucket, o.ObjectName), bucket, o.ObjectName)
		}
	}
	return
}

type fReader struct {
	*fs.File
}

func (f *fReader) Read(b []byte) (int, error) {
	return f.File.Read(mctx, b)
}

func (n *jfsObjects) GetObjectNInfo(ctx context.Context, bucket, object string, rs *minio.HTTPRangeSpec, h http.Header, lockType minio.LockType, opts minio.ObjectOptions) (gr *minio.GetObjectReader, err error) {
	objInfo, err := n.GetObjectInfo(ctx, bucket, object, opts)
	if err != nil {
		return nil, err
	}

	var startOffset, length int64
	startOffset, length, err = rs.GetOffsetLength(objInfo.Size)
	if err != nil {
		return
	}
	f, eno := n.fs.Open(mctx, n.path(bucket, object), vfs.MODE_MASK_R)
	if eno != 0 {
		return nil, jfsToObjectErr(ctx, eno, bucket, object)
	}
	_, _ = f.Seek(mctx, startOffset, 0)
	r := &io.LimitedReader{R: &fReader{f}, N: length}
	closer := func() { _ = f.Close(mctx) }
	return minio.NewGetObjectReaderFromReader(r, objInfo, opts, closer)
}

func (n *jfsObjects) CopyObject(ctx context.Context, srcBucket, srcObject, dstBucket, dstObject string, srcInfo minio.ObjectInfo, srcOpts, dstOpts minio.ObjectOptions) (info minio.ObjectInfo, err error) {
	unlock := n.writeLocks.lock(dstBucket, dstObject)
	defer unlock()

	if err = n.checkObject(ctx, srcBucket, srcObject); err != nil {
		return
	}
	if err = n.checkObject(ctx, dstBucket, dstObject); err != nil {
		return
	}
	dst := n.path(dstBucket, dstObject)
	src := n.path(srcBucket, srcObject)

	if minio.IsStringEqual(src, dst) {
		// if we copy the same object for set metadata
		err = n.setObjMeta(dst, srcInfo.UserDefined)
		if err != nil {
			logger.Errorf("set object metadata error, path: %s error %s", dst, err)
		}
		return n.GetObjectInfo(ctx, srcBucket, srcObject, minio.ObjectOptions{})
	}
	uuid := minio.MustGetUUID()
	tmp := n.tpath(dstBucket, "tmp", uuid[:subDirPrefix], uuid)
	f, eno := n.fs.Create(mctx, tmp, 0666, n.gConf.Umask)
	if eno == syscall.ENOENT {
		if err = n.mkdirAll(ctx, path.Dir(tmp)); err != nil {
			logger.Errorf("mkdirAll %s: %s", path.Dir(tmp), err)
			err = n.objectCommitErr(ctx, err, dstBucket, dstObject)
			return
		}
		f, eno = n.fs.Create(mctx, tmp, 0666, n.gConf.Umask)
	}
	if eno != 0 {
		err = n.objectCommitErr(ctx, eno, dstBucket, dstObject)
		logger.Errorf("create %s: %s", tmp, err)
		return
	}
	defer func() {
		_ = f.Close(mctx)
		if err != nil {
			_ = n.fs.Delete(mctx, tmp)
		}
	}()

	_, eno = n.fs.CopyFileRange(mctx, src, 0, tmp, 0, 1<<63)
	if eno != 0 {
		err = jfsToObjectErr(ctx, eno, srcBucket, srcObject)
		logger.Errorf("copy %s to %s: %s", src, tmp, err)
		return
	}

	var etag []byte
	if n.gConf.KeepEtag {
		etag, _ = n.fs.GetXattr(mctx, src, s3Etag)
		if len(etag) != 0 {
			eno = n.fs.SetXattr(mctx, tmp, s3Etag, etag, 0)
			if eno != 0 {
				logger.Warnf("set xattr error, path: %s,xattr: %s,value: %s,flags: %d", tmp, s3Etag, etag, 0)
			}
		}
	}

	var tagStr string
	if n.gConf.ObjTag && srcInfo.UserDefined != nil {
		if tagStr = srcInfo.UserDefined[xhttp.AmzObjectTagging]; tagStr != "" {
			if eno := n.fs.SetXattr(mctx, tmp, s3Tags, []byte(tagStr), 0); eno != 0 {
				logger.Errorf("set object tags error, path: %s, value: %s error %s", tmp, tagStr, eno)
			}
		}
	}
	err = n.setObjMeta(tmp, srcInfo.UserDefined)
	if err != nil {
		logger.Errorf("set object metadata error, path: %s error %s", dst, err)
	}
	fi, eno := n.fs.Stat(mctx, tmp)
	if eno != 0 {
		err = n.objectCommitErr(ctx, eno, dstBucket, dstObject)
		return
	}

	eno = n.fs.RenameWithInheritedMetadata(mctx, tmp, dst, 0, 0666, n.gConf.Umask)
	if eno == syscall.ENOENT {
		if err = n.mkdirAllInBucket(ctx, dstBucket, path.Dir(dst)); err != nil {
			logger.Errorf("mkdirAll %s: %s", path.Dir(dst), err)
			err = n.objectCommitErr(ctx, err, dstBucket, dstObject)
			return
		}
		eno = n.fs.RenameWithInheritedMetadata(mctx, tmp, dst, 0, 0666, n.gConf.Umask)
	}
	if eno != 0 {
		err = n.objectCommitErr(ctx, eno, dstBucket, dstObject)
		logger.Errorf("rename %s to %s: %s", tmp, dst, err)
		return
	}
	return minio.ObjectInfo{
		Bucket:      dstBucket,
		Name:        dstObject,
		ETag:        string(etag),
		ModTime:     fi.ModTime(),
		Size:        fi.Size(),
		IsDir:       fi.IsDir(),
		AccTime:     fi.ModTime(),
		UserTags:    tagStr,
		UserDefined: minio.CleanMetadata(srcInfo.UserDefined),
		IsLatest:    true,
	}, nil
}

var buffPool = sync.Pool{
	New: func() interface{} {
		buf := make([]byte, 1<<17)
		return &buf
	},
}

func (n *jfsObjects) GetObjectInfo(ctx context.Context, bucket, object string, opts minio.ObjectOptions) (objInfo minio.ObjectInfo, err error) {
	if err = n.checkObject(ctx, bucket, object); err != nil {
		return
	}
	fi, eno := n.fs.Stat(mctx, n.path(bucket, object))
	if eno == syscall.ENOTDIR {
		return objInfo, minio.ObjectNotFound{Bucket: bucket, Object: object}
	}
	if eno != 0 {
		err = jfsToObjectErr(ctx, eno, bucket, object)
		return
	}
	// put /dir1/key1; head /dir1 return 404; head /dir1/ return 404; head /dir1/key1 return 200
	// put /dir1/key1/; head /dir1/key1 return 404; head /dir1/key1/ return 200
	var isObject bool
	if strings.HasSuffix(object, sep) && fi.IsDir() && fi.Atime() == 0 {
		isObject = true
	} else if !strings.HasSuffix(object, sep) && !fi.IsDir() {
		isObject = true
	}
	if !n.gConf.HeadDir && !isObject || (strings.HasSuffix(object, sep) && !fi.IsDir()) {
		err = jfsToObjectErr(ctx, syscall.ENOENT, bucket, object)
		return
	}
	var etag []byte
	if n.gConf.KeepEtag && !fi.IsDir() {
		etag, _ = n.fs.GetXattr(mctx, n.path(bucket, object), s3Etag)
	}
	size := fi.Size()
	if fi.IsDir() {
		size = 0
	}
	// key1=value1&key2=value2
	var tagStr []byte
	if n.gConf.ObjTag {
		var errno syscall.Errno
		if tagStr, errno = n.fs.GetXattr(mctx, n.path(bucket, object), s3Tags); errno != 0 && errno != meta.ENOATTR {
			return minio.ObjectInfo{}, errno
		}
	}
	objMeta, err := n.getObjMeta(n.path(bucket, object))
	if err != nil {
		return minio.ObjectInfo{}, err
	}
	if opts.UserDefined == nil {
		opts.UserDefined = make(map[string]string)
	}
	for k, v := range objMeta {
		opts.UserDefined[k] = v
	}
	contentType := utils.GuessMimeType(object)
	if c, exist := objMeta["content-type"]; exist && len(c) > 0 {
		contentType = c
	}
	return minio.ObjectInfo{
		Bucket:      bucket,
		Name:        object,
		ModTime:     fi.ModTime(),
		Size:        size,
		IsDir:       fi.IsDir(),
		AccTime:     fi.ModTime(),
		ETag:        string(etag),
		ContentType: contentType,
		UserTags:    string(tagStr),
		UserDefined: minio.CleanMetadata(opts.UserDefined),
		IsLatest:    true,
	}, nil
}

func (n *jfsObjects) mkdirAll(ctx context.Context, p string) error {
	return n.mkdirAllUntil(ctx, path.Clean(p), sep)
}

func (n *jfsObjects) mkdirAllInBucket(ctx context.Context, bucket, p string) error {
	root := path.Clean(n.path(bucket))
	p = path.Clean(p)
	if p != root && !strings.HasPrefix(p, strings.TrimSuffix(root, sep)+sep) {
		return syscall.EINVAL
	}
	return n.mkdirAllUntil(ctx, p, root)
}

func (n *jfsObjects) mkdirAllUntil(ctx context.Context, p, root string) error {
	if p == root {
		return nil
	}
	if fi, eno := n.fs.Stat(mctx, p); eno == 0 {
		if !fi.IsDir() {
			return fmt.Errorf("%s is not directory", p)
		}
		return nil
	}
	eno := n.fs.Mkdir(mctx, p, 0777, n.gConf.Umask)
	if eno != 0 && fs.IsNotExist(eno) {
		if err := n.mkdirAllUntil(ctx, path.Dir(p), root); err != nil {
			return err
		}
		eno = n.fs.Mkdir(mctx, p, 0777, n.gConf.Umask)
	}
	if errors.Is(eno, syscall.EEXIST) {
		eno = 0
	}
	if eno == 0 {
		return nil
	}
	return eno
}

func (n *jfsObjects) putObject(ctx context.Context, bucket, object string, r *minio.PutObjReader, opts minio.ObjectOptions, applyObjTaggingFunc func(tmpName string), inheritMetadata bool) (fi os.FileInfo, err error) {
	uuid := minio.MustGetUUID()
	tmpname := n.tpath(bucket, "tmp", uuid[:subDirPrefix], uuid)
	f, eno := n.fs.Create(mctx, tmpname, 0666, n.gConf.Umask)
	if eno == syscall.ENOENT {
		if err = n.mkdirAll(ctx, path.Dir(tmpname)); err != nil {
			logger.Errorf("mkdirAll %s: %s", path.Dir(tmpname), err)
			return
		}
		f, eno = n.fs.Create(mctx, tmpname, 0666, n.gConf.Umask)
	}
	if eno != 0 {
		logger.Errorf("create %s: %s", tmpname, eno)
		err = eno
		return
	}
	defer func() {
		if err != nil {
			_ = n.fs.Delete(mctx, tmpname)
			if errors.Is(err, syscall.ENOENT) {
				err = n.objectCommitErr(ctx, err, bucket, object)
			}
		}
	}()
	var buf = buffPool.Get().(*[]byte)
	defer buffPool.Put(buf)
	for {
		var n int
		n, err = io.ReadFull(r, *buf)
		if n == 0 {
			if err == io.EOF {
				err = nil
			}
			break
		}
		_, eno := f.Write(mctx, (*buf)[:n])
		if eno != 0 {
			err = eno
			break
		}
	}
	if err == nil {
		eno = f.Close(mctx)
		if eno != 0 {
			err = eno
		}
	} else {
		_ = f.Close(mctx)
	}
	if err != nil {
		return
	}

	applyObjTaggingFunc(tmpname)
	fi, eno = n.fs.Stat(mctx, tmpname)
	if eno != 0 {
		err = n.objectCommitErr(ctx, eno, bucket, object)
		return
	}

	rename := n.fs.Rename
	if inheritMetadata {
		rename = func(ctx meta.Context, oldpath, newpath string, flags uint32) syscall.Errno {
			return n.fs.RenameWithInheritedMetadata(ctx, oldpath, newpath, flags, 0666, n.gConf.Umask)
		}
	}
	eno = rename(mctx, tmpname, object, 0)
	if eno == syscall.ENOENT {
		if strings.HasPrefix(object, sep+metaBucket+sep) {
			err = n.objectCommitErr(ctx, eno, bucket, object, path.Base(path.Dir(object)))
			return
		}
		if err = n.mkdirAllInBucket(ctx, bucket, path.Dir(object)); err != nil {
			logger.Errorf("mkdirAll %s: %s", path.Dir(object), err)
			err = n.objectCommitErr(ctx, err, bucket, object)
			return
		}
		eno = rename(mctx, tmpname, object, 0)
	}
	if eno != 0 {
		err = n.objectCommitErr(ctx, eno, bucket, object)
	}
	return
}

func (n *jfsObjects) PutObject(ctx context.Context, bucket string, object string, r *minio.PutObjReader, opts minio.ObjectOptions) (objInfo minio.ObjectInfo, err error) {
	unlock := n.writeLocks.lock(bucket, object)
	defer unlock()

	if err = n.checkObject(ctx, bucket, object); err != nil {
		return
	}
	var tagStr string
	var etag string
	var fi os.FileInfo
	var eno syscall.Errno
	p := n.path(bucket, object)
	if strings.HasSuffix(object, sep) {
		if err = n.mkdirAllInBucket(ctx, bucket, p); err != nil {
			err = n.objectCommitErr(ctx, err, bucket, object)
			return
		}
		if r.Size() > 0 {
			err = minio.ObjectExistsAsDirectory{
				Bucket: bucket,
				Object: object,
				Err:    syscall.EEXIST,
			}
			return
		}
		// if the put object is a directory, set its atime to 0
		n.setFileAtime(p, 0)
		fi, eno = n.fs.Stat(mctx, p)
		if eno != 0 {
			return objInfo, jfsToObjectErr(ctx, eno, bucket, object)
		}
	} else {
		if fi, err = n.putObject(ctx, bucket, p, r, opts, func(tmpName string) {
			etag = r.MD5CurrentHexString()
			if n.gConf.KeepEtag && !strings.HasSuffix(object, sep) {
				if eno := n.fs.SetXattr(mctx, tmpName, s3Etag, []byte(etag), 0); eno != 0 {
					logger.Errorf("set xattr error, path: %s,xattr: %s,value: %s,flags: %d", tmpName, s3Etag, etag, 0)
				}
			}
			// tags: key1=value1&key2=value2&key3=value3
			if n.gConf.ObjTag && opts.UserDefined != nil {
				if tagStr = opts.UserDefined[xhttp.AmzObjectTagging]; tagStr != "" {
					if eno := n.fs.SetXattr(mctx, tmpName, s3Tags, []byte(tagStr), 0); eno != 0 {
						logger.Errorf("set object tags error, path: %s, value: %s error: %s", tmpName, tagStr, eno)
					}
				}
			}
			err = n.setObjMeta(tmpName, opts.UserDefined)
			if err != nil {
				logger.Errorf("set object metadata error, path: %s error %s", p, err)
			}
		}, true); err != nil {
			return
		}
	}

	return minio.ObjectInfo{
		Bucket:      bucket,
		Name:        object,
		ETag:        etag,
		ModTime:     fi.ModTime(),
		Size:        fi.Size(),
		IsDir:       fi.IsDir(),
		AccTime:     fi.ModTime(),
		UserTags:    tagStr,
		UserDefined: minio.CleanMetadata(opts.UserDefined),
		IsLatest:    true,
	}, nil
}

func (n *jfsObjects) NewMultipartUpload(ctx context.Context, bucket string, object string, opts minio.ObjectOptions) (uploadID string, err error) {
	if err = n.checkObject(ctx, bucket, object); err != nil {
		return
	}
	uploadID = minio.MustGetUUID()
	p := n.upath(bucket, uploadID)
	err = n.mkdirAll(ctx, p)
	if err == nil {
		if err = n.checkBucket(ctx, bucket); err != nil {
			_ = n.fs.Delete(mctx, p)
			return
		}
		if eno := n.fs.SetXattr(mctx, p, uploadKeyName, []byte(object), 0); eno != 0 {
			_ = n.fs.Delete(mctx, p)
			return "", jfsToObjectErr(ctx, eno, bucket, object)
		}
		if n.gConf.ObjTag && opts.UserDefined != nil {
			if tagStr := opts.UserDefined[xhttp.AmzObjectTagging]; tagStr != "" {
				if eno := n.fs.SetXattr(mctx, p, s3Tags, []byte(tagStr), 0); eno != 0 {
					logger.Errorf("set object tags error, path: %s, value: %s errors: %s", p, tagStr, eno)
				}
			}
		}
		err = n.setObjMeta(p, opts.UserDefined)
		if err != nil {
			logger.Errorf("set object metadata error, path: %s  error %s", p, err)
		}
	}
	return
}

const uploadKeyName = "s3-object"
const s3Etag = "s3-etag"

// less than 64k ref: https://docs.aws.amazon.com/AWSEC2/latest/UserGuide/Using_Tags.html#tag-restrictions
const s3Tags = "s3-tags"

// S3 object metadata
const s3Meta = "s3-meta"
const amzMeta = "x-amz-meta-"

var s3UserControlledSystemMeta = []string{
	"cache-control",
	"content-disposition",
	"content-type",
}

func (n *jfsObjects) getObjMeta(p string) (objMeta map[string]string, err error) {
	if n.gConf.ObjMeta {
		var errno syscall.Errno
		var metadataStr []byte
		if metadataStr, errno = n.fs.GetXattr(mctx, p, s3Meta); errno != 0 && errno != meta.ENOATTR {
			return objMeta, errno
		}
		if len(metadataStr) > 0 {
			err = json.Unmarshal(metadataStr, &objMeta)
			return objMeta, err
		}
	} else {
		objMeta = make(map[string]string)
	}
	return objMeta, nil
}

func (n *jfsObjects) setObjMeta(p string, metadata map[string]string) error {
	if n.gConf.ObjMeta && metadata != nil {
		meta := make(map[string]string)
		for k, v := range metadata {
			k = strings.ToLower(k)
			if strings.HasPrefix(k, amzMeta) {
				meta[k] = v
			} else {
				for _, systemMetaKey := range s3UserControlledSystemMeta {
					if k == systemMetaKey {
						meta[k] = v
						break
					}
				}
			}
		}
		if len(meta) > 0 {
			s3MetadataValue, err := json.Marshal(meta)
			if err != nil {
				return err
			}
			if eno := n.fs.SetXattr(mctx, p, s3Meta, s3MetadataValue, 0); eno != 0 {
				logger.Errorf("set object metadata error, path: %s,value: %s error: %s", p, string(s3Meta), eno)
			}
		}
	}
	return nil
}

func (n *jfsObjects) ListMultipartUploads(ctx context.Context, bucket string, prefix string, keyMarker string, uploadIDMarker string, delimiter string, maxUploads int) (lmi minio.ListMultipartsInfo, err error) {
	if err = n.checkBucket(ctx, bucket); err != nil {
		return
	}
	if maxUploads < 0 {
		maxUploads = 0
	}
	lmi.Prefix = prefix
	lmi.KeyMarker = keyMarker
	lmi.UploadIDMarker = uploadIDMarker
	lmi.MaxUploads = maxUploads
	lmi.Delimiter = delimiter
	if maxUploads == 0 {
		return lmi, nil
	}
	f, eno := n.fs.Open(mctx, n.tpath(bucket, "uploads"), 0)
	if eno != 0 {
		return // no found
	}
	defer f.Close(mctx)
	parents, eno := f.ReaddirPlus(mctx, 0)
	if eno != 0 {
		err = jfsToObjectErr(ctx, eno, bucket)
		return
	}
	commPrefixSet := make(map[string]struct{})
	for _, p := range parents {
		f, eno := n.fs.Open(mctx, n.tpath(bucket, "uploads", string(p.Name)), 0)
		if eno != 0 {
			return
		}
		defer f.Close(mctx)
		entries, eno := f.ReaddirPlus(mctx, 0)
		if eno != 0 {
			err = jfsToObjectErr(ctx, eno, bucket)
			return
		}

		for _, e := range entries {
			if len(e.Name) != 36 {
				continue // not an uuid
			}
			uploadID := string(e.Name)
			// todo: parallel
			object_, eno := n.fs.GetXattr(mctx, n.upath(bucket, uploadID), uploadKeyName)
			if eno != 0 {
				logger.Warnf("get object xattr error %s: %s, ignore this item", n.upath(bucket, uploadID), eno)
				continue
			}
			object := string(object_)
			if n.isReservedObject(bucket, object) || !strings.HasPrefix(object, prefix) {
				continue
			}
			if keyMarker != "" && (object < keyMarker || (object == keyMarker && (uploadIDMarker == "" || uploadID <= uploadIDMarker))) {
				continue
			}
			lmi.Uploads = append(lmi.Uploads, minio.MultipartInfo{
				Object:    object,
				UploadID:  uploadID,
				Initiated: time.Unix(e.Attr.Atime, int64(e.Attr.Atimensec)),
			})
		}
	}

	sort.Slice(lmi.Uploads, func(i, j int) bool {
		if lmi.Uploads[i].Object == lmi.Uploads[j].Object {
			return lmi.Uploads[i].UploadID < lmi.Uploads[j].UploadID
		} else {
			return lmi.Uploads[i].Object < lmi.Uploads[j].Object
		}
	})

	var lastKey, lastUploadID string
	if delimiter != "" {
		var tmp []minio.MultipartInfo
		for _, info := range lmi.Uploads {
			suffix := strings.TrimPrefix(info.Object, prefix)
			index := strings.Index(suffix, delimiter)
			if index == -1 {
				if maxUploads == 0 {
					lmi.IsTruncated = true
					break
				}
				tmp = append(tmp, info)
				lastKey, lastUploadID = info.Object, info.UploadID
				maxUploads--
			} else {
				commPrefix := prefix + suffix[:index+len(delimiter)]
				if keyMarker != "" && commPrefix <= keyMarker {
					continue
				}
				if _, ok := commPrefixSet[commPrefix]; ok {
					continue
				}
				if maxUploads == 0 {
					lmi.IsTruncated = true
					break
				}
				commPrefixSet[commPrefix] = struct{}{}
				lastKey, lastUploadID = info.Object, ""
				maxUploads--
			}
		}
		lmi.Uploads = tmp
		for prefix := range commPrefixSet {
			lmi.CommonPrefixes = append(lmi.CommonPrefixes, prefix)
		}
		sort.Strings(lmi.CommonPrefixes)
	} else {
		if len(lmi.Uploads) > maxUploads {
			lmi.IsTruncated = true
			lmi.Uploads = lmi.Uploads[:maxUploads]
		}
		if len(lmi.Uploads) != 0 {
			last := lmi.Uploads[len(lmi.Uploads)-1]
			lastKey, lastUploadID = last.Object, last.UploadID
		}
	}

	if lmi.IsTruncated {
		lmi.NextKeyMarker = lastKey
		lmi.NextUploadIDMarker = lastUploadID
	}
	return lmi, jfsToObjectErr(ctx, err, bucket)
}

func (n *jfsObjects) checkUploadIDExists(ctx context.Context, bucket, object, uploadID string) (err error) {
	if id, parseErr := uuid.Parse(uploadID); parseErr != nil || id.String() != uploadID {
		return minio.InvalidUploadID{Bucket: bucket, Object: object, UploadID: uploadID}
	}
	if err = n.checkObject(ctx, bucket, object); err != nil {
		return
	}
	key, eno := n.fs.GetXattr(mctx, n.upath(bucket, uploadID), uploadKeyName)
	if eno == meta.ENOATTR || (eno == 0 && string(key) != object) {
		return minio.InvalidUploadID{Bucket: bucket, Object: object, UploadID: uploadID}
	}
	return jfsToObjectErr(ctx, eno, bucket, object, uploadID)
}

func (n *jfsObjects) ListObjectParts(ctx context.Context, bucket, object, uploadID string, partNumberMarker int, maxParts int, opts minio.ObjectOptions) (result minio.ListPartsInfo, err error) {
	if err = n.checkUploadIDExists(ctx, bucket, object, uploadID); err != nil {
		return result, err
	}
	if maxParts < 0 {
		maxParts = 0
	}
	result.Bucket = bucket
	result.Object = object
	result.UploadID = uploadID
	result.PartNumberMarker = partNumberMarker
	result.MaxParts = maxParts
	if maxParts == 0 {
		return result, nil
	}
	f, e := n.fs.Open(mctx, n.upath(bucket, uploadID), 0)
	if e != 0 {
		err = jfsToObjectErr(ctx, e, bucket, object, uploadID)
		return
	}
	defer func() { _ = f.Close(mctx) }()
	entries, e := f.ReaddirPlus(mctx, 0)
	if e != 0 {
		err = jfsToObjectErr(ctx, e, bucket, object, uploadID)
		return
	}
	for _, entry := range entries {
		num, er := strconv.Atoi(string(entry.Name))
		if er == nil && num > partNumberMarker {
			etag, _ := n.fs.GetXattr(mctx, n.ppath(bucket, uploadID, string(entry.Name)), s3Etag)
			result.Parts = append(result.Parts, minio.PartInfo{
				PartNumber:   num,
				Size:         int64(entry.Attr.Length),
				LastModified: time.Unix(entry.Attr.Mtime, 0),
				ETag:         string(etag),
			})
		}
	}
	sort.Slice(result.Parts, func(i, j int) bool {
		return result.Parts[i].PartNumber < result.Parts[j].PartNumber
	})
	if len(result.Parts) > maxParts {
		result.IsTruncated = true
		result.Parts = result.Parts[:maxParts]
		result.NextPartNumberMarker = result.Parts[maxParts-1].PartNumber
	}
	return
}

func (n *jfsObjects) CopyObjectPart(ctx context.Context, srcBucket, srcObject, dstBucket, dstObject, uploadID string, partID int,
	startOffset int64, length int64, srcInfo minio.ObjectInfo, srcOpts, dstOpts minio.ObjectOptions) (result minio.PartInfo, err error) {
	if err = n.checkObject(ctx, srcBucket, srcObject); err != nil {
		return
	}
	// TODO: use CopyFileRange
	return n.PutObjectPart(ctx, dstBucket, dstObject, uploadID, partID, srcInfo.PutObjReader, dstOpts)
}

func (n *jfsObjects) PutObjectPart(ctx context.Context, bucket, object, uploadID string, partID int, r *minio.PutObjReader, opts minio.ObjectOptions) (info minio.PartInfo, err error) {
	if err = n.checkUploadIDExists(ctx, bucket, object, uploadID); err != nil {
		return
	}
	p := n.ppath(bucket, uploadID, strconv.Itoa(partID))
	var etag string
	if _, err = n.putObject(ctx, bucket, p, r, opts, func(tmpName string) {
		etag = r.MD5CurrentHexString()
		if n.fs.SetXattr(mctx, tmpName, s3Etag, []byte(etag), 0) != 0 {
			logger.Warnf("set xattr error, path: %s,xattr: %s,value: %s,flags: %d", tmpName, s3Etag, etag, 0)
		}
	}, false); err != nil {
		err = jfsToObjectErr(ctx, err, bucket, object)
		return
	}
	info.PartNumber = partID
	info.ETag = etag
	info.LastModified = minio.UTCNow()
	info.Size = r.Reader.Size()
	return
}

func (n *jfsObjects) GetMultipartInfo(ctx context.Context, bucket, object, uploadID string, opts minio.ObjectOptions) (result minio.MultipartInfo, err error) {
	if err = n.checkUploadIDExists(ctx, bucket, object, uploadID); err != nil {
		return
	}
	result.Bucket = bucket
	result.Object = object
	result.UploadID = uploadID
	return
}

func (n *jfsObjects) CompleteMultipartUpload(ctx context.Context, bucket, object, uploadID string, parts []minio.CompletePart, opts minio.ObjectOptions) (objInfo minio.ObjectInfo, err error) {
	unlock := n.writeLocks.lock(bucket, object)
	defer unlock()

	if err = n.checkUploadIDExists(ctx, bucket, object, uploadID); err != nil {
		return
	}
	g, ectx := errgroup.WithContext(ctx)
	g.SetLimit(10)
	for i := 0; i < len(parts); i++ {
		i := i
		g.Go(func() error {
			select {
			case <-ectx.Done():
				return ectx.Err()
			default:
			}
			ppath := n.ppath(bucket, uploadID, strconv.Itoa(parts[i].PartNumber))
			etag, _ := n.fs.GetXattr(mctx, ppath, s3Etag)
			if string(etag) != "" && string(etag) != parts[i].ETag {
				logger.Warnf("path: %s,expect etag: %s,but got: %s", ppath, etag, parts[i].ETag)
				return minio.ErrInvalidEtag
			}
			return nil
		})
	}
	if err = g.Wait(); err != nil {
		return objInfo, err
	}
	// Gateways sharing a volume do not share writeLocks, so a retried Complete
	// can run on two instances at once; each attempt merges into its own file.
	tmp := n.ppath(bucket, uploadID, "complete-"+minio.MustGetUUID())
	f, eno := n.fs.Create(mctx, tmp, 0666, n.gConf.Umask)
	if eno != 0 {
		err = jfsToObjectErr(ctx, eno, bucket, object, uploadID)
		logger.Errorf("create complete: %s", err)
		return
	}
	defer func() {
		_ = f.Close(mctx)
		if err != nil {
			_ = n.fs.Delete(mctx, tmp)
		}
	}()
	var total uint64
	for _, part := range parts {
		p := n.ppath(bucket, uploadID, strconv.Itoa(part.PartNumber))
		copied, eno := n.fs.CopyFileRange(mctx, p, 0, tmp, total, 5<<30)
		if eno == syscall.ENOENT { // try lookup from old path
			p = n.ppathFlat(bucket, uploadID, strconv.Itoa(part.PartNumber))
			copied, eno = n.fs.CopyFileRange(mctx, p, 0, tmp, total, 5<<30)
		}
		if eno != 0 {
			err = jfsToObjectErr(ctx, eno, bucket, object, uploadID)
			logger.Errorf("merge parts: %s", err)
			return
		}
		total += copied
	}

	// Calculate s3 compatible md5sum for complete multipart.
	s3MD5 := minio.ComputeCompleteMultipartMD5(parts)
	if n.gConf.KeepEtag {
		eno = n.fs.SetXattr(mctx, tmp, s3Etag, []byte(s3MD5), 0)
		if eno != 0 {
			logger.Warnf("set xattr error, path: %s,xattr: %s,value: %s,flags: %d error: %s", tmp, s3Etag, s3MD5, 0, eno)
		}
	}

	var tagStr []byte
	if n.gConf.ObjTag {
		var eno syscall.Errno
		if tagStr, eno = n.fs.GetXattr(mctx, n.upath(bucket, uploadID), s3Tags); eno != 0 {
			if eno != meta.ENOATTR {
				logger.Errorf("get object tags error, path: %s, error: %s", n.upath(bucket, uploadID), eno)
			}
		} else if len(tagStr) > 0 {
			if eno = n.fs.SetXattr(mctx, tmp, s3Tags, tagStr, 0); eno != 0 {
				logger.Errorf("set object tags error, path: %s, tags: %s, error: %s", tmp, string(tagStr), eno)
			}
		}
	}

	var objMeta map[string]string
	if n.gConf.ObjMeta {
		if objMeta, err = n.getObjMeta(n.upath(bucket, uploadID)); err != nil {
			logger.Errorf("get object meta error, path: %s, error: %s", n.upath(bucket, uploadID), err)
		} else if err = n.setObjMeta(tmp, objMeta); err != nil {
			logger.Errorf("set object meta error, path: %s, error: %s", tmp, err)
		}
	}
	fi, eno := n.fs.Stat(mctx, tmp)
	if eno != 0 {
		err = n.objectCommitErr(ctx, eno, bucket, object, uploadID)
		return
	}

	name := n.path(bucket, object)
	eno = n.fs.RenameWithInheritedMetadata(mctx, tmp, name, 0, 0666, n.gConf.Umask)
	if eno == syscall.ENOENT {
		if err = n.mkdirAllInBucket(ctx, bucket, path.Dir(name)); err != nil {
			logger.Errorf("mkdirAll %s: %s", path.Dir(name), err)
			err = n.objectCommitErr(ctx, err, bucket, object, uploadID)
			return
		}
		eno = n.fs.RenameWithInheritedMetadata(mctx, tmp, name, 0, 0666, n.gConf.Umask)
	}
	if eno != 0 {
		err = n.objectCommitErr(ctx, eno, bucket, object, uploadID)
		logger.Errorf("Rename %s -> %s: %s", tmp, name, err)
		return
	}

	// remove parts
	_ = n.fs.Rmr(mctx, n.upath(bucket, uploadID), true, meta.RmrDefaultThreads)
	return minio.ObjectInfo{
		Bucket:      bucket,
		Name:        object,
		ETag:        s3MD5,
		ModTime:     fi.ModTime(),
		Size:        fi.Size(),
		IsDir:       fi.IsDir(),
		AccTime:     fi.ModTime(),
		UserTags:    string(tagStr),
		UserDefined: minio.CleanMetadata(opts.UserDefined),
		IsLatest:    true,
	}, nil
}

func (n *jfsObjects) AbortMultipartUpload(ctx context.Context, bucket, object, uploadID string, option minio.ObjectOptions) (err error) {
	if err = n.checkUploadIDExists(ctx, bucket, object, uploadID); err != nil {
		return
	}
	eno := n.fs.Rmr(mctx, n.upath(bucket, uploadID), true, meta.RmrDefaultThreads)
	return jfsToObjectErr(ctx, eno, bucket, object, uploadID)
}

func (n *jfsObjects) cleanup() {
	defer n.wg.Done()
	ticker := time.NewTicker(24 * time.Hour)
	defer ticker.Stop()
	for {
		n.cleanupOnce()
		select {
		case <-n.done:
			return
		case <-ticker.C:
		}
	}
}

func (n *jfsObjects) cleanupOnce() {
	// default bucket tmp dirs
	tmpDirs := []string{".sys/tmp/", ".sys/uploads/", path.Join(metaBucket, bucketTrashDir)}
	if n.gConf.MultiBucket {
		buckets, err := n.ListBuckets(context.Background())
		if err != nil {
			logger.Errorf("list buckets error: %v", err)
			return
		}
		for _, bucket := range buckets {
			tmpDirs = append(tmpDirs, fmt.Sprintf(".sys/%s/tmp", bucket.Name))
			tmpDirs = append(tmpDirs, fmt.Sprintf(".sys/%s/uploads", bucket.Name))
		}
	}
	for _, dir := range tmpDirs {
		n.cleanupDir(dir)
	}
}

func (n *jfsObjects) cleanupDir(dir string) bool {
	f, errno := n.fs.Open(mctx, dir, 0)
	if errno != 0 {
		return false
	}
	defer f.Close(mctx)
	entries, _ := f.ReaddirPlus(mctx, 0)
	now := time.Now()
	deleted := 0
	for _, entry := range entries {
		select {
		case <-n.done:
			return false
		default:
		}
		dirPath := n.path(dir, string(entry.Name))
		if entry.Attr.Typ == meta.TypeDirectory && len(entry.Name) == subDirPrefix {
			if !n.cleanupDir(strings.TrimPrefix(dirPath, "/")) {
				continue
			}
		} else if _, err := uuid.Parse(string(entry.Name)); err != nil {
			logger.Warnf("unexpected file path: %s", dirPath)
			continue
		}
		if now.Sub(time.Unix(entry.Attr.Mtime, 0)) > 7*24*time.Hour {
			if errno = n.fs.Rmr(mctx, dirPath, true, meta.RmrDefaultThreads); errno != 0 {
				logger.Errorf("failed to delete expired temporary files path: %s, err: %s", dirPath, errno)
			} else {
				deleted += 1
				logger.Infof("delete expired temporary files path: %s, mtime: %s", dirPath, time.Unix(entry.Attr.Mtime, 0).Format(time.RFC3339))
			}
		}
	}
	return deleted == len(entries)
}

type jfsFLock struct {
	inode     meta.Ino
	owner     uint64
	meta      meta.Meta
	localLock sync.RWMutex
	readonly  bool
}

func (j *jfsFLock) GetLock(ctx context.Context, timeout *minio.DynamicTimeout) (newCtx context.Context, timedOutErr error) {
	return j.getFlockWithTimeOut(ctx, meta.F_WRLCK, timeout)
}

func (j *jfsFLock) getFlockWithTimeOut(ctx context.Context, ltype uint32, timeout *minio.DynamicTimeout) (context.Context, error) {
	if j.readonly || j.inode == 0 {
		return ctx, nil
	}
	start := time.Now()
	deadline := start.Add(timeout.Timeout())
	lockStr := "write"

	var getLockFunc func() bool
	var unlockFunc func()
	var getLock bool
	if ltype == meta.F_RDLCK {
		getLockFunc = j.localLock.TryRLock
		unlockFunc = j.localLock.RUnlock
		lockStr = "read"
	} else {
		getLockFunc = j.localLock.TryLock
		unlockFunc = j.localLock.Unlock
	}

	for {
		if err := ctx.Err(); err != nil {
			return ctx, err
		}
		getLock = getLockFunc()
		if getLock {
			break
		}
		if time.Now().After(deadline) {
			timeout.LogFailure()
			logger.Errorf("get %s lock timed out ino:%d", lockStr, j.inode)
			return ctx, minio.OperationTimedOut{}
		}
		select {
		case <-ctx.Done():
			return ctx, ctx.Err()
		case <-time.After(5 * time.Millisecond):
		}
	}

	localLocked := true
	defer func() {
		if localLocked {
			unlockFunc()
		}
	}()
	for {
		if err := ctx.Err(); err != nil {
			return ctx, err
		}
		if errno := j.meta.Flock(mctx, j.inode, j.owner, ltype, false); errno != 0 {
			if !errors.Is(errno, syscall.EAGAIN) {
				logger.Errorf("failed to get %s lock for inode %d by owner %d, error : %s", lockStr, j.inode, j.owner, errno)
				return ctx, errno
			}
		} else {
			if err := ctx.Err(); err != nil {
				if errno := j.meta.Flock(mctx, j.inode, j.owner, meta.F_UNLCK, true); errno != 0 {
					logger.Errorf("failed to release canceled %s lock for inode %d by owner %d, error : %s", lockStr, j.inode, j.owner, errno)
				}
				return ctx, err
			}
			localLocked = false
			timeout.LogSuccess(time.Since(start))
			return ctx, nil
		}

		if time.Now().After(deadline) {
			timeout.LogFailure()
			logger.Errorf("get %s lock timed out ino:%d", lockStr, j.inode)
			return ctx, minio.OperationTimedOut{}
		}
		select {
		case <-ctx.Done():
			return ctx, ctx.Err()
		case <-time.After(5 * time.Millisecond):
		}
	}
}

func (j *jfsFLock) Unlock() {
	if j.inode == 0 || j.readonly {
		return
	}
	if errno := j.meta.Flock(mctx, j.inode, j.owner, meta.F_UNLCK, true); errno != 0 {
		logger.Errorf("failed to release lock for inode %d by owner %d, error : %s", j.inode, j.owner, errno)
	}
	j.localLock.Unlock()
}

func (j *jfsFLock) GetRLock(ctx context.Context, timeout *minio.DynamicTimeout) (newCtx context.Context, timedOutErr error) {
	return j.getFlockWithTimeOut(ctx, meta.F_RDLCK, timeout)
}

func (j *jfsFLock) RUnlock() {
	if j.inode == 0 || j.readonly {
		return
	}
	if errno := j.meta.Flock(mctx, j.inode, j.owner, meta.F_UNLCK, true); errno != 0 {
		logger.Errorf("failed to release lock for inode %d by owner %d, error : %s", j.inode, j.owner, errno)
	}
	j.localLock.RUnlock()
}

func (n *jfsObjects) newJFSFLock(lockfile string, owner uint64) (*jfsFLock, error) {
	file, errno := n.fs.Open(mctx, lockfile, vfs.MODE_MASK_W)
	if errno != 0 && !errors.Is(errno, syscall.ENOENT) {
		return nil, errno
	}
	if errors.Is(errno, syscall.ENOENT) {
		file, errno = n.fs.Create(mctx, lockfile, 0666, n.gConf.Umask)
		if errors.Is(errno, syscall.EEXIST) {
			file, errno = n.fs.Open(mctx, lockfile, vfs.MODE_MASK_W)
		}
		if errno != 0 {
			return nil, errno
		}
	}
	defer file.Close(mctx)
	return &jfsFLock{owner: owner, inode: file.Inode(), meta: n.fs.Meta()}, nil
}

func (n *jfsObjects) lockBucket(ctx context.Context) (*jfsFLock, error) {
	lockDir := path.Join(minio.MinioMetaBucket, bucketLockDir)
	if errno := n.fs.MkdirAll(mctx, lockDir, 0777, n.gConf.Umask); errno != 0 {
		return nil, fmt.Errorf("create bucket lock directory: %w", errno)
	}
	fi, errno := n.fs.Stat(mctx, lockDir)
	if errno != 0 {
		return nil, fmt.Errorf("stat bucket lock directory: %w", errno)
	}
	lk := &jfsFLock{owner: bucketLockOwner.Add(1), inode: fi.Inode(), meta: n.fs.Meta()}
	if _, err := lk.GetLock(ctx, bucketLockTimeout); err != nil {
		return nil, err
	}
	return lk, nil
}

func (n *jfsObjects) NewNSLock(bucket string, objects ...string) minio.RWLocker {
	if n.gConf.ReadOnly {
		return &jfsFLock{readonly: true}
	}
	if len(objects) != 1 {
		panic(fmt.Errorf("jfsObjects.NewNSLock: the length of the objects parameter must be 1, current %s", objects))
	}

	lockfile := path.Join(minio.MinioMetaBucket, minio.MinioMetaLockFile)
	lk, err := n.newJFSFLock(lockfile, n.conf.Meta.Sid)
	if err != nil {
		logger.Errorf("failed to open the file to be locked: %s error %s", lockfile, err)
		return &jfsFLock{}
	}
	return lk
}

func (n *jfsObjects) BackendInfo() madmin.BackendInfo {
	return madmin.BackendInfo{Type: madmin.FS}
}

func (n *jfsObjects) LocalStorageInfo(ctx context.Context) (minio.StorageInfo, []error) {
	return n.StorageInfo(ctx)
}

func (n *jfsObjects) ListObjectVersions(ctx context.Context, bucket, prefix, marker, versionMarker, delimiter string, maxKeys int) (loi minio.ListObjectVersionsInfo, err error) {
	objs, err := n.ListObjects(ctx, bucket, prefix, marker, delimiter, maxKeys)
	if err == nil {
		loi.Objects = objs.Objects
		loi.Prefixes = objs.Prefixes
	}
	return loi, err
}

func (n *jfsObjects) getObjectInfoNoFSLock(ctx context.Context, bucket, object string, info any) (oi minio.ObjectInfo, e error) {
	if info != nil {
		fi := info.(*fs.FileStat)
		oi = minio.ObjectInfo{
			Bucket:   bucket,
			Name:     object,
			ModTime:  fi.ModTime(),
			Size:     fi.Size(),
			IsDir:    fi.IsDir(),
			AccTime:  fi.ModTime(),
			IsLatest: true,
		}
		if fi.IsDir() {
			oi.Size = 0
		}
		return
	}
	return n.GetObjectInfo(ctx, bucket, object, minio.ObjectOptions{})
}

func (n *jfsObjects) Walk(ctx context.Context, bucket, prefix string, results chan<- minio.ObjectInfo, opts minio.ObjectOptions) error {
	return minio.FsWalk(ctx, n, bucket, prefix, n.listDirFactory(), n.isLeaf, n.isLeafDir, results, n.getObjectInfoNoFSLock, n.getObjectInfoNoFSLock)
}

func (n *jfsObjects) SetBucketPolicy(ctx context.Context, bucket string, policy *policy.Policy) error {
	meta, err := minio.LoadBucketMetadata(ctx, n, bucket)
	if err != nil {
		return err
	}

	json := jsoniter.ConfigCompatibleWithStandardLibrary
	configData, err := json.Marshal(policy)
	if err != nil {
		return err
	}
	meta.PolicyConfigJSON = configData

	return meta.Save(ctx, n)
}

func (n *jfsObjects) GetBucketPolicy(ctx context.Context, bucket string) (*policy.Policy, error) {
	meta, err := minio.LoadBucketMetadata(ctx, n, bucket)
	if err != nil {
		return nil, err
	}
	if meta.PolicyConfig == nil {
		return nil, minio.BucketPolicyNotFound{Bucket: bucket}
	}
	return meta.PolicyConfig, nil
}

func (n *jfsObjects) DeleteBucketPolicy(ctx context.Context, bucket string) error {
	meta, err := minio.LoadBucketMetadata(ctx, n, bucket)
	if err != nil {
		return err
	}
	meta.PolicyConfigJSON = nil
	return meta.Save(ctx, n)
}

func (n *jfsObjects) SetDriveCounts() []int {
	return nil
}

func (n *jfsObjects) HealFormat(ctx context.Context, dryRun bool) (madmin.HealResultItem, error) {
	return madmin.HealResultItem{}, minio.NotImplemented{}
}

func (n *jfsObjects) HealBucket(ctx context.Context, bucket string, opts madmin.HealOpts) (madmin.HealResultItem, error) {
	return madmin.HealResultItem{}, minio.NotImplemented{}
}

func (n *jfsObjects) HealObject(ctx context.Context, bucket, object, versionID string, opts madmin.HealOpts) (res madmin.HealResultItem, err error) {
	return res, minio.NotImplemented{}
}

func (n *jfsObjects) HealObjects(ctx context.Context, bucket, prefix string, opts madmin.HealOpts, fn minio.HealObjectFn) error {
	return minio.NotImplemented{}
}

func (n *jfsObjects) GetMetrics(ctx context.Context) (*minio.BackendMetrics, error) {
	return &minio.BackendMetrics{}, minio.NotImplemented{}
}

func (n *jfsObjects) Health(ctx context.Context, opts minio.HealthOptions) minio.HealthResult {
	if _, errno := n.fs.Stat(mctx, minio.MinioMetaBucket); errno != 0 {
		return minio.HealthResult{}
	}
	return minio.HealthResult{
		Healthy: true,
	}
}

func (n *jfsObjects) ReadHealth(ctx context.Context) bool {
	_, errno := n.fs.Stat(mctx, minio.MinioMetaBucket)
	return errno == 0
}

func (n *jfsObjects) PutObjectTags(ctx context.Context, bucket, object string, tags string, opts minio.ObjectOptions) (minio.ObjectInfo, error) {
	if !n.gConf.ObjTag {
		return minio.ObjectInfo{}, minio.NotImplemented{}
	}
	if err := n.checkObject(ctx, bucket, object); err != nil {
		return minio.ObjectInfo{}, err
	}
	if eno := n.fs.SetXattr(mctx, n.path(bucket, object), s3Tags, []byte(tags), 0); eno != 0 {
		return minio.ObjectInfo{}, eno
	}
	return n.GetObjectInfo(ctx, bucket, object, opts)
}

func (n *jfsObjects) GetObjectTags(ctx context.Context, bucket, object string, opts minio.ObjectOptions) (*tags.Tags, error) {
	if !n.gConf.ObjTag {
		return nil, minio.NotImplemented{}
	}
	oi, err := n.GetObjectInfo(ctx, bucket, object, minio.ObjectOptions{})
	if err != nil {
		return nil, err
	}

	return tags.ParseObjectTags(oi.UserTags)
}

func (n *jfsObjects) DeleteObjectTags(ctx context.Context, bucket, object string, opts minio.ObjectOptions) (minio.ObjectInfo, error) {
	if !n.gConf.ObjTag {
		return minio.ObjectInfo{}, minio.NotImplemented{}
	}
	if err := n.checkObject(ctx, bucket, object); err != nil {
		return minio.ObjectInfo{}, err
	}
	if errno := n.fs.RemoveXattr(mctx, n.path(bucket, object), s3Tags); errno != 0 && errno != meta.ENOATTR {
		return minio.ObjectInfo{}, errno
	}
	return n.GetObjectInfo(ctx, bucket, object, opts)
}

func (n *jfsObjects) IsNotificationSupported() bool {
	return true
}

func (n *jfsObjects) IsListenSupported() bool {
	return true
}

func (n *jfsObjects) IsTaggingSupported() bool {
	return true
}
