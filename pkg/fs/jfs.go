/*
 * JuiceFS, Copyright 2023 Juicedata, Inc.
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

package fs

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/google/uuid"
	"github.com/juicedata/juicefs/pkg/chunk"
	"github.com/juicedata/juicefs/pkg/meta"
	"github.com/juicedata/juicefs/pkg/object"
	"github.com/juicedata/juicefs/pkg/utils"
	"github.com/juicedata/juicefs/pkg/version"
	"github.com/juicedata/juicefs/pkg/vfs"
)

var (
	dirSuffix     = "/"
	pid, uid, gid uint32
	ctx           = meta.NewContext(1, uint32(utils.GetCurrentUID()), []uint32{uint32(utils.GetCurrentGID())})
)

func toError(eno syscall.Errno) error {
	if eno == 0 {
		return nil
	}
	return eno
}

type juiceFS struct {
	object.DefaultObjectStorage
	name  string
	umask uint16
	jfs   *FileSystem
}

func (j *juiceFS) String() string {
	return fmt.Sprintf("jfs://%s/", j.name)
}

func (j *juiceFS) path(key string) string {
	return dirSuffix + key
}

type jFile struct {
	f     *File
	limit int64
}

func (f *jFile) Read(buf []byte) (int, error) {
	if len(buf) == 0 {
		return 0, nil
	}
	if f.limit <= 0 {
		return 0, io.EOF
	}
	if len(buf) > int(f.limit) {
		buf = buf[:f.limit]
	}
	n, err := f.f.Read(ctx, buf)
	f.limit -= int64(n)
	return n, err
}

func (f *jFile) Write(buf []byte) (int, error) {
	n, eno := f.f.Write(ctx, buf)
	return n, toError(eno)
}

func (f *jFile) Close() error {
	return toError(f.f.Close(ctx))
}

func (j *juiceFS) Get(rCtx context.Context, key string, off, limit int64, getters ...object.AttrGetter) (io.ReadCloser, error) {
	if err := object.CheckKey(key); err != nil {
		return nil, err
	}
	ctx := meta.WrapWithoutCancel(rCtx, pid, uid, []uint32{gid})
	f, err := j.jfs.Open(ctx, j.path(key), vfs.MODE_MASK_R)
	if err != 0 {
		return nil, err
	}
	if off > 0 {
		_, _ = f.Seek(ctx, off, io.SeekStart)
	}
	if limit <= 0 {
		limit = 1 << 62
	}
	return &jFile{f, limit}, nil
}

var bufPool = sync.Pool{
	New: func() interface{} {
		buf := make([]byte, 128<<10)
		return &buf
	},
}

func (j *juiceFS) Put(rCtx context.Context, key string, in io.Reader, getters ...object.AttrGetter) (err error) {
	if err := object.CheckKey(key); err != nil {
		return err
	}
	ctx := meta.WrapWithoutCancel(rCtx, pid, uid, []uint32{gid})
	if vfs.IsSpecialName(key) {
		return fmt.Errorf("skip special file %s for jfs: %w", key, utils.ErrSkipped)
	}
	p := j.path(key)
	if strings.HasSuffix(p, "/") {
		eno := j.jfs.MkdirAll(ctx, p, 0777, j.umask)
		return toError(eno)
	}
	var tmp string
	if object.PutInplace {
		tmp = p
	} else {
		name := path.Base(p)
		if len(name) > 200 {
			name = name[:200]
		}
		tmp = object.TmpFilePath(p, name)
		defer func() {
			if err != nil {
				if e := j.jfs.Delete(ctx, tmp); e != 0 && !errors.Is(e, syscall.ENOENT) {
					logger.Warnf("Failed to delete %s: %s", tmp, e)
				}
			}
		}()
	}
	f, eno := j.jfs.Create(ctx, tmp, 0666, j.umask)
	if eno == syscall.ENOENT {
		if eno = j.jfs.MkdirAll(ctx, path.Dir(tmp), 0777, j.umask); eno != 0 {
			return toError(eno)
		}
		f, eno = j.jfs.Create(ctx, tmp, 0666, j.umask)
	}

	if eno == syscall.EEXIST {
		if eno = j.jfs.Delete(ctx, tmp); eno != 0 {
			return toError(eno)
		}
		f, eno = j.jfs.Create(ctx, tmp, 0666, j.umask)
	}

	if eno != 0 {
		return toError(eno)
	}
	buf := bufPool.Get().(*[]byte)
	defer bufPool.Put(buf)
	_, err = io.CopyBuffer(&jFile{f, 0}, in, *buf)
	if err != nil {
		return
	}
	eno = f.Close(ctx)
	if eno != 0 {
		return toError(eno)
	}
	if !object.PutInplace {
		if eno = j.jfs.Rename(ctx, tmp, p, 0); eno != 0 {
			return toError(eno)
		}
	}
	return nil
}

func (j *juiceFS) Delete(rCtx context.Context, key string, getters ...object.AttrGetter) error {
	if err := object.CheckKey(key); err != nil {
		return err
	}
	ctx := meta.WrapWithoutCancel(rCtx, pid, uid, []uint32{gid})
	if key == "" {
		return nil
	}
	p := strings.TrimSuffix(j.path(key), dirSuffix)
	eno := j.jfs.Delete(ctx, p)
	if eno == syscall.ENOENT {
		eno = 0
	}
	return toError(eno)
}

type jObj struct {
	key       string
	fi        *FileStat
	isSymlink bool
}

func (o *jObj) Key() string { return o.key }
func (o *jObj) Size() int64 {
	if o.fi.IsDir() {
		return 0
	}
	return o.fi.Size()
}
func (o *jObj) Mtime() time.Time     { return o.fi.ModTime() }
func (o *jObj) IsDir() bool          { return o.fi.IsDir() }
func (o *jObj) IsSymlink() bool      { return o.isSymlink }
func (o *jObj) Owner() string        { return utils.UserName(o.fi.Uid()) }
func (o *jObj) Group() string        { return utils.GroupName(o.fi.Gid()) }
func (o *jObj) Mode() os.FileMode    { return o.fi.Mode() }
func (o *jObj) StorageClass() string { return "" }
func (o *jObj) Status() string       { return "" }

func (j *juiceFS) Head(rCtx context.Context, key string) (object.Object, error) {
	if err := object.CheckKey(key); err != nil {
		return nil, err
	}
	ctx := meta.WrapWithoutCancel(rCtx, pid, uid, []uint32{gid})
	errConv := func(eno syscall.Errno) error {
		if errors.Is(eno, syscall.ENOENT) {
			return os.ErrNotExist
		} else {
			return eno
		}
	}
	fi, eno := j.jfs.Lstat(ctx, j.path(key))
	if eno != 0 {
		return nil, errConv(eno)
	}
	isSymlink := fi.IsSymlink()
	if isSymlink {
		fi, eno = j.jfs.Stat(ctx, j.path(key))
		if eno != 0 {
			return nil, errConv(eno)
		}
	}
	return &jObj{key, fi, isSymlink}, nil
}

func (j *juiceFS) List(ctx context.Context, prefix, marker, token, delimiter string, limit int64, followLink bool) ([]object.Object, bool, string, error) {
	if err := object.CheckKey(prefix); err != nil {
		return nil, false, "", err
	}
	if delimiter != "/" {
		return nil, false, "", utils.ErrNotSUP
	}
	dir := j.path(prefix)
	var objs []object.Object
	if !strings.HasSuffix(dir, dirSuffix) {
		dir = path.Dir(dir)
		if !strings.HasSuffix(dir, dirSuffix) {
			dir += dirSuffix
		}
	} else if marker == "" || marker < prefix {
		obj, err := j.Head(ctx, prefix)
		if err != nil {
			if os.IsNotExist(err) {
				return nil, false, "", nil
			}
			return nil, false, "", err
		}
		objs = append(objs, obj)
		if len(objs) == int(limit) {
			return objs, true, obj.Key(), nil
		}
	}
	entries, err := j.readDirSorted(dir, followLink)
	if err != 0 {
		if err == syscall.ENOENT {
			return nil, false, "", nil
		}
		return nil, false, "", err
	}
	for _, e := range entries {
		key := dir[1:] + e.name
		if !strings.HasPrefix(key, prefix) || (marker != "" && key <= marker) {
			continue
		}
		f := &jObj{key, e.fi, e.fi.IsSymlink()}
		objs = append(objs, f)
		if len(objs) == int(limit) {
			break
		}
	}
	var nextMarker string
	if len(objs) > 0 {
		nextMarker = objs[len(objs)-1].Key()
	}
	return objs, len(objs) == int(limit), nextMarker, nil
}

type mEntry struct {
	fi        *FileStat
	name      string
	isSymlink bool
}

// readDirSorted reads the directory named by dirname and returns
// a sorted list of directory entries.
func (j *juiceFS) readDirSorted(dirname string, followLink bool) ([]*mEntry, syscall.Errno) {
	f, err := j.jfs.Open(ctx, dirname, 0)
	if err != 0 {
		return nil, err
	}
	defer f.Close(ctx)
	entries, err := f.ReaddirPlus(ctx, 0)
	if err != 0 {
		return nil, err
	}
	mEntries := make([]*mEntry, 0, len(entries))
	for _, e := range entries {
		fi := AttrToFileInfo(e.Inode, e.Attr)
		if fi.IsDir() {
			mEntries = append(mEntries, &mEntry{fi, string(e.Name) + dirSuffix, false})
		} else if fi.IsSymlink() && followLink {
			fi2, err := j.jfs.Stat(ctx, path.Join(dirname, string(e.Name)))
			if err != 0 {
				mEntries = append(mEntries, &mEntry{fi, string(e.Name), true})
				continue
			}
			name := string(e.Name)
			if fi2.IsDir() {
				name += dirSuffix
			} else if !fi2.Mode().IsRegular() {
				logger.Warnf("%s is not a regular file, ignore it", name)
				continue
			}
			mEntries = append(mEntries, &mEntry{fi2, name, false})
		} else {
			if !fi.IsSymlink() && !fi.Mode().IsRegular() {
				logger.Warnf("%s is not a regular file, ignore it", string(e.Name))
				continue
			}
			mEntries = append(mEntries, &mEntry{fi, string(e.Name), fi.IsSymlink()})
		}
	}
	sort.Slice(mEntries, func(i, j int) bool { return mEntries[i].name < mEntries[j].name })
	return mEntries, err
}

func (j *juiceFS) Chtimes(key string, mtime time.Time) error {
	if err := object.CheckKey(key); err != nil {
		return err
	}
	f, err := j.jfs.Lopen(ctx, j.path(key), 0)
	if err != 0 {
		return err
	}
	defer f.Close(ctx)
	return toError(f.Utime(ctx, -1, mtime.UnixNano()/1e6))
}

// syscallMode returns the syscall-specific mode bits from Go's portable mode bits.
func syscallMode(i os.FileMode) (o uint32) {
	o |= uint32(i.Perm())
	if i&os.ModeSetuid != 0 {
		o |= syscall.S_ISUID
	}
	if i&os.ModeSetgid != 0 {
		o |= syscall.S_ISGID
	}
	if i&os.ModeSticky != 0 {
		o |= syscall.S_ISVTX
	}
	// No mapping for Go's ModeTemporary (plan9 only).
	return
}

func (j *juiceFS) Chmod(key string, mode os.FileMode) error {
	if err := object.CheckKey(key); err != nil {
		return err
	}
	f, err := j.jfs.Open(ctx, j.path(key), 0)
	if err != 0 {
		return err
	}
	defer f.Close(ctx)
	return toError(f.Chmod(ctx, uint16(syscallMode(mode))))
}

func (j *juiceFS) Chown(key string, owner, group string) error {
	if err := object.CheckKey(key); err != nil {
		return err
	}
	uid := utils.LookupUser(owner)
	gid := utils.LookupGroup(group)
	if uid == -1 || gid == -1 {
		return fmt.Errorf("user(%s):group(%s) not found", owner, group)
	}
	f, err := j.jfs.Lopen(ctx, j.path(key), 0)
	if err != 0 {
		return err
	}
	defer f.Close(ctx)
	return toError(f.Chown(ctx, uint32(uid), uint32(gid)))
}

func (j *juiceFS) Symlink(oldName, newName string) error {
	if err := object.CheckKey(newName); err != nil {
		return err
	}
	p := j.path(newName)
	err := j.jfs.Symlink(ctx, oldName, p)
	if err == syscall.ENOENT {
		if err = j.jfs.MkdirAll(ctx, path.Dir(p), 0777, j.umask); err != 0 {
			return toError(err)
		}
		err = j.jfs.Symlink(ctx, oldName, p)
	}
	return toError(err)
}

func (j *juiceFS) Readlink(name string) (string, error) {
	if err := object.CheckKey(name); err != nil {
		return "", err
	}
	target, err := j.jfs.Readlink(ctx, j.path(name))
	return string(target), toError(err)
}

func (j *juiceFS) Limits() object.Limits {
	return object.Limits{
		IsSupportMultipartUpload: true,
		IsSupportUploadPartCopy:  false,
		IsFileSystem:             true,
		SupportSymlink:           true,
		MinPartSize:              4 << 30,
		MaxPartSize:              4 << 30,
		MaxPartCount:             10000000,
	}
}

func (j *juiceFS) CreateMultipartUpload(_ context.Context, key string) (*object.MultipartUpload, error) {
	if err := object.CheckKey(key); err != nil {
		return nil, err
	}
	if vfs.IsSpecialName(key) {
		return nil, fmt.Errorf("skip special file %s for jfs: %w", key, utils.ErrSkipped)
	}
	return &object.MultipartUpload{
		MinPartSize: j.Limits().MinPartSize,
		MaxCount:    j.Limits().MaxPartCount,
		UploadID:    uuid.NewString(),
	}, nil
}

func (j *juiceFS) partDir(key, uploadID string) string {
	name := path.Base(key)
	if len(name) > 200 {
		name = name[:200]
	}
	return fmt.Sprintf("%s/.jfs.part-%s-%s/", path.Dir(key), name, uploadID)
}

func (j *juiceFS) UploadPartStream(key string, uploadID string, num int, in io.Reader) (*object.Part, error) {
	if err := object.CheckKey(key); err != nil {
		return nil, err
	}
	err := j.Put(context.Background(), path.Join(j.partDir(key, uploadID), strconv.Itoa(num)), in)
	return &object.Part{
		Num: num,
	}, err
}

func (j *juiceFS) UploadPart(ctx context.Context, key string, uploadID string, num int, body []byte) (*object.Part, error) {
	return nil, utils.ErrNotSUP
}

func (j *juiceFS) AbortUpload(rCtx context.Context, key string, uploadID string) {
	if object.CheckKey(key) != nil {
		return
	}
	ctx := meta.WrapWithoutCancel(rCtx, pid, uid, []uint32{gid})
	_ = j.jfs.Rmr(ctx, j.path(j.partDir(key, uploadID)), true, meta.RmrDefaultThreads)
}

func (j *juiceFS) CompleteUpload(rCtx context.Context, key string, uploadID string, parts []*object.Part) (err error) {
	if err := object.CheckKey(key); err != nil {
		return err
	}
	ctx := meta.WrapWithoutCancel(rCtx, pid, uid, []uint32{gid})
	tmp := j.path(path.Join(j.partDir(key, uploadID), "complete"))
	f, eno := j.jfs.Create(ctx, tmp, 0666, j.umask)
	// CompleteUpload needs to implement idempotence
	if errors.Is(eno, syscall.EEXIST) {
		_ = j.jfs.Delete(ctx, tmp)
		f, eno = j.jfs.Create(ctx, tmp, 0666, j.umask)
	}
	if eno != 0 {
		return toError(eno)
	}
	defer f.Close(ctx)
	defer j.jfs.Delete(ctx, tmp) //nolint:errcheck
	var total uint64
	for _, part := range parts {
		p := j.path(path.Join(j.partDir(key, uploadID), strconv.Itoa(part.Num)))
		copied, eno := j.jfs.CopyFileRange(ctx, p, 0, tmp, total, uint64(j.Limits().MaxPartSize))
		if eno != 0 {
			return toError(eno)
		}
		total += copied
	}

	eno = j.jfs.Rename(ctx, tmp, j.path(key), 0)
	if eno == 0 {
		_ = j.jfs.Rmr(ctx, j.path(j.partDir(key, uploadID)), true, meta.RmrDefaultThreads)
	}
	return toError(eno)
}

// DefaultChunkConf returns the chunk config used by tools that access a volume without mounting it.
func DefaultChunkConf(format *meta.Format) *chunk.Config {
	chunkConf := &chunk.Config{
		BlockSize:     format.BlockSize * 1024,
		Compress:      format.Compression,
		HashPrefix:    format.HashPrefix,
		GetTimeout:    time.Minute,
		PutTimeout:    time.Minute,
		MaxUpload:     50,
		MaxDownload:   200,
		MaxRetries:    10,
		BufferSize:    300 << 20,
		UploadLimit:   format.UploadLimit * 1e6 / 8,
		DownloadLimit: format.DownloadLimit * 1e6 / 8,
	}
	chunkConf.SelfCheck(format.UUID)
	return chunkConf
}

func (j *juiceFS) Shutdown() {
	_ = j.jfs.Meta().CloseSession()
}

// NewJFS opens the volume at endpoint (a meta URL or the name of an env var holding it) as an object storage;
// mountpoint is used to resolve absolute symlinks that point into the mounted volume.
func NewJFS(endpoint, mountpoint string) (object.ObjectStorage, error) {
	pid, uid, gid = uint32(os.Getpid()), uint32(utils.GetCurrentUID()), uint32(utils.GetCurrentGID())
	if runtime.GOOS == "windows" && utils.IsWinAdminOrElevatedPrivilege() {
		uid = 0
		gid = 0
		ctx = meta.NewContext(1, 0, []uint32{0})
	}
	metaUrl := os.Getenv(endpoint)
	if metaUrl == "" {
		metaUrl = endpoint
	}
	metaConf := meta.DefaultConf()
	metaConf.MaxDeletes = 10
	metaConf.NoBGJob = true
	metaCli := meta.NewClient(metaUrl, metaConf)
	format, err := metaCli.Load(true)
	if err != nil {
		return nil, fmt.Errorf("load setting: %s", err)
	}
	blob, err := NewReloadableStorage(format, metaCli, nil)
	if err != nil {
		return nil, fmt.Errorf("object storage: %s", err)
	}
	chunkConf := DefaultChunkConf(format)
	store := chunk.NewCachedStore(blob, *chunkConf, nil)
	metaCli.OnMsg(meta.DeleteSlice, func(args ...interface{}) error {
		return store.Remove(args[0].(uint64), int(args[1].(uint32)))
	})
	metaCli.OnMsg(meta.CompactChunk, func(args ...interface{}) error {
		return vfs.Compact(*chunkConf, store, args[0].([]meta.Slice), args[1].(uint64), args[2].(uint8))
	})
	err = metaCli.NewSession(false)
	if err != nil {
		return nil, fmt.Errorf("new session: %s", err)
	}
	metaCli.OnReload(func(fmt *meta.Format) error {
		store.UpdateLimit(fmt.UploadLimit, fmt.DownloadLimit)
		return nil
	})

	vfsConf := &vfs.Config{
		Meta:            metaConf,
		Format:          *format,
		Version:         version.Version(),
		Chunk:           chunkConf,
		AttrTimeout:     time.Second,
		DirEntryTimeout: time.Second,
		Mountpoint:      mountpoint,
	}

	vfsConf.Format.RemoveSecret()
	d, _ := json.MarshalIndent(vfsConf, "  ", "")
	logger.Debugf("Config: %s", string(d))

	jfs, err := NewFileSystem(vfsConf, metaCli, store, nil)
	if err != nil {
		return nil, fmt.Errorf("Initialize: %s", err)
	}
	return &juiceFS{object.DefaultObjectStorage{}, format.Name, uint16(utils.GetUmask()), jfs}, nil
}

func init() {
	object.Register("jfs", func(endpoint, accessKey, secretKey, token string) (object.ObjectStorage, error) {
		return NewJFS(endpoint, "")
	})
}
