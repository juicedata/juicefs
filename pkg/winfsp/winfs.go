//go:build windows
// +build windows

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

package winfsp

import (
	"fmt"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode"

	"github.com/juicedata/juicefs/pkg/fs"
	"github.com/juicedata/juicefs/pkg/meta"
	"github.com/juicedata/juicefs/pkg/utils"
	"github.com/juicedata/juicefs/pkg/vfs"
	"github.com/juicedata/juicefs/pkg/win"
	"github.com/winfsp/cgofuse/fuse"
	"golang.org/x/sys/windows/registry"

	"github.com/urfave/cli/v2"
)

var logger = utils.GetLogger("juicefs")

const invalidFileHandle = uint64(0xffffffffffffffff)

const (
	// PR #614 merged on 2025-08-07. WinFsp build numbers follow YYDDD,
	// so 2.1.25219 is the first build that can include FlushOnCleanup.
	minWinFspVersionFlushOnCleanup = "2.1.25219"
	// PR #648 merged on 2026-02-05. WinFsp build numbers follow YYDDD,
	// so 2.1.26036 is the first build that can include AddWriteEaAccess.
	minWinFspVersionAddWriteEaAccess = "2.1.26036"
)

type Ino = meta.Ino

type handleInfo struct {
	ino           meta.Ino
	cacheAttr     *meta.Attr
	attrExpiredAt time.Time
}

type juice struct {
	fuse.FileSystemBase
	sync.RWMutex
	conf         *vfs.Config
	vfs          *vfs.VFS
	fs           *fs.FileSystem
	host         *fuse.FileSystemHost
	handlers     map[uint64]handleInfo
	badfd        map[uint64]uint64
	inoHandleMap map[meta.Ino][]uint64

	asRoot           bool
	delayClose       int
	enabledGetPath   bool
	disableSymlink   bool
	readdirBatchSize int
	adminAsRoot      bool

	logM      sync.Mutex
	logBuffer chan string

	attrCacheTimeout time.Duration

	tunnel nameTunnel // see creation time support below
}

// Init is called when the file system is created.
func (j *juice) Init() {
	j.handlers = make(map[uint64]handleInfo)
	j.badfd = make(map[uint64]uint64)
	j.inoHandleMap = make(map[meta.Ino][]uint64)
	j.tunnel.caseSensitive = j.conf != nil && j.conf.Meta != nil && !j.conf.Meta.CaseInsensi
}

func (j *juice) newContext() vfs.LogContext {
	if j.asRoot {
		return vfs.NewLogContext(meta.Background())
	}
	uid, gid, pid := fuse.Getcontext()
	if uid == 0xffffffff || uid == win.SystemUIDFromFUSE {
		uid = 0
	}
	if gid == 0xffffffff || gid == win.SystemUIDFromFUSE {
		gid = 0
	}
	if j.adminAsRoot && uid == win.AdministratorUIDFromFUSE {
		// gid is basically unused on Windows, so we just check the uid here and set the gid as well
		uid = 0
		gid = 0
	}

	if pid == -1 {
		pid = 0
	}
	ctx := meta.NewContext(uint32(pid), uid, []uint32{gid})
	return vfs.NewLogContext(ctx)
}

// Statfs gets file system statistics.
func (j *juice) Statfs(path string, stat *fuse.Statfs_t) int {
	ctx := j.newContext()
	// defer trace(path)(stat)
	var totalspace, availspace, iused, iavail uint64
	j.fs.Meta().StatFS(ctx, meta.RootInode, &totalspace, &availspace, &iused, &iavail)
	var bsize uint64 = 4096
	blocks := totalspace / bsize
	bavail := availspace / bsize
	stat.Namemax = 255
	stat.Frsize = 4096
	stat.Bsize = bsize
	stat.Blocks = blocks
	stat.Bfree = bavail
	stat.Bavail = bavail
	stat.Files = iused + iavail
	stat.Ffree = iavail
	stat.Favail = iavail
	return 0
}

func errorconv(err syscall.Errno) int {
	// convert based on the error.i file in winfsp project
	switch err {
	case syscall.EACCES:
		return -fuse.EACCES
	case syscall.EEXIST:
		return -fuse.EEXIST
	case syscall.ENOENT, syscall.ENOTDIR:
		return -fuse.ENOENT
	case syscall.ECANCELED:
		return -fuse.EINTR
	case syscall.EIO:
		return -fuse.EIO
	case syscall.EINVAL:
		return -fuse.EINVAL
	case syscall.EBADFD:
		return -fuse.EBADF
	case syscall.ENOSPC, syscall.EDQUOT:
		return -fuse.ENOSPC
	case syscall.EBUSY:
		return -fuse.EBUSY
	case syscall.ENOTEMPTY:
		return -fuse.ENOTEMPTY
	case syscall.ENAMETOOLONG:
		return -fuse.ENAMETOOLONG
	case syscall.ERROR_HANDLE_EOF:
		return -fuse.ENODATA
	}

	return -int(err)
}

func fuseFlagToSyscall(flag int) int {
	var ret int

	if flag&fuse.O_RDONLY != 0 {
		ret |= syscall.O_RDONLY
	}
	if flag&fuse.O_WRONLY != 0 {
		ret |= syscall.O_WRONLY
	}
	if flag&fuse.O_RDWR != 0 {
		ret |= syscall.O_RDWR
	}
	if flag&fuse.O_APPEND != 0 {
		ret |= syscall.O_APPEND
	}
	if flag&fuse.O_CREAT != 0 {
		ret |= syscall.O_CREAT
	}
	if flag&fuse.O_EXCL != 0 {
		ret |= syscall.O_EXCL
	}
	if flag&fuse.O_TRUNC != 0 {
		ret |= syscall.O_TRUNC
	}
	return ret

}

// Mknod creates a file node.
func (j *juice) Mknod(p string, mode uint32, dev uint64) (e int) {
	ctx := j.newContext()
	defer func() { j.log(ctx, "Mknod (%s, %d, %d): %d", p, mode, dev, e) }()
	parent, err := j.fs.Open(ctx, path.Dir(p), 0)
	if err != 0 {
		e = errorconv(err)
		return
	}
	entry, errno := j.vfs.Mknod(ctx, parent.Inode(), path.Base(p), uint16(mode), 0, uint32(dev))
	e = errorconv(errno)
	if e == 0 {
		j.fs.InvalidateEntry(parent.Inode(), path.Base(p))
		j.restoreIno(ctx, parent.Inode(), path.Base(p), entry.Inode)
	}
	return
}

// Mkdir creates a directory.
func (j *juice) Mkdir(path string, mode uint32) (e int) {
	if path == "/.UMOUNTIT" {
		logger.Infof("Umount %s ...", j.conf.Meta.MountPoint)
		go j.host.Unmount()
		return -fuse.ENOENT
	}
	ctx := j.newContext()
	defer func() { j.log(ctx, "Mkdir (%s, %d): %d", path, mode, e) }()
	e = errorconv(j.fs.Mkdir(ctx, path, uint16(mode), 0))
	return
}

// Unlink removes a file.
func (j *juice) Unlink(path string) (e int) {
	ctx := j.newContext()
	defer func() { j.log(ctx, "Unlink (%s): %d", path, e) }()
	parent, attr, err := j.fs.DeleteFile(ctx, path)
	e = errorconv(err)
	if e == 0 && attr.Typ != 0 && attr.Typ != meta.TypeDirectory {
		// the entry actually removed, which may differ from a cached lookup
		j.tunnel.put(parent, baseName(path), attr.Atime, int64(attr.Atimensec))
	}
	return
}

// Rmdir removes a directory.
func (j *juice) Rmdir(path string) (e int) {
	ctx := j.newContext()
	defer func() { j.log(ctx, "Rmdir (%s): %d", path, e) }()
	e = errorconv(j.fs.Delete(ctx, path))
	return
}

func (j *juice) Symlink(target string, newpath string) (e int) {
	return -fuse.ENOSYS
	ctx := j.newContext()
	defer func() { j.log(ctx, "Symlink (%s, %s): %d", target, newpath, e) }()
	parent, err := j.fs.Open(ctx, path.Dir(newpath), 0)
	if err != 0 {
		e = errorconv(err)
		return
	}
	_, errno := j.vfs.Symlink(ctx, target, parent.Inode(), path.Base(newpath))
	e = errorconv(errno)
	return
}

func (j *juice) Readlink(path string) (e int, target string) {
	ctx := j.newContext()
	defer func() { j.log(ctx, "Readlink (%s): (%d, %s)", path, e, target) }()
	if path == "/" && j.disableSymlink {
		e = -fuse.ENOSYS
		return
	}
	fi, err := j.fs.Lstat(ctx, path)
	if err != 0 {
		e = errorconv(err)
		return
	}
	t, errno := j.vfs.Readlink(ctx, fi.Inode())
	e = errorconv(errno)
	target = string(t)
	return
}

// Rename renames a file.
func (j *juice) Rename(oldpath string, newpath string) (e int) {
	ctx := j.newContext()
	defer func() { j.log(ctx, "Rename (%s, %s): %d", oldpath, newpath, e) }()
	var info fs.RenameInfo // what the metadata engine actually did
	e = errorconv(j.fs.Rename2(ctx, oldpath, newpath, 0, &info))
	if e != 0 || info.Inode == 0 || info.ReplacedInode == info.Inode || info.Attr.Typ == meta.TypeDirectory {
		// nothing moved, two links of the same file (a no-op), or a directory:
		// directories do not take part in tunneling, like NTFS
		return
	}
	oldName, newName := baseName(oldpath), baseName(newpath)
	if j.tunnel.key(info.SrcParent, oldName) == j.tunnel.key(info.DstParent, newName) {
		return // only the case changed
	}
	j.tunnel.put(info.SrcParent, oldName, info.Attr.Atime, int64(info.Attr.Atimensec))
	if info.ReplacedInode != 0 && info.Replaced.Typ != 0 && info.Replaced.Typ != meta.TypeDirectory {
		// replaced an existing file: keep its creation time
		j.tunnel.take(info.DstParent, newName)
		if e2 := j.setCrtimeIno(ctx, info.Inode, info.Replaced.Atime, int64(info.Replaced.Atimensec)); e2 != 0 {
			logger.Debugf("keep creation time of %s: %d", newpath, e2)
		}
	} else {
		j.restoreIno(ctx, info.DstParent, newName, info.Inode)
	}
	return
}

// Chmod changes the permission bits of a file.
func (j *juice) Chmod(path string, mode uint32) (e int) {
	ctx := j.newContext()
	defer func() { j.log(ctx, "Chmod (%s, %d): %d", path, mode, e) }()
	f, err := j.fs.Open(ctx, path, 0)
	if err != 0 {
		e = errorconv(err)
		return
	}
	e = errorconv(f.Chmod(ctx, uint16(mode)))
	if e == 0 {
		j.invalidateAttrCache(f.Inode())
	}
	return
}

// Chown changes the owner and group of a file.
func (j *juice) Chown(path string, uid uint32, gid uint32) (e int) {
	ctx := j.newContext()
	defer func() { j.log(ctx, "Chown (%s, %d, %d): %d", path, uid, gid, e) }()
	f, err := j.fs.Open(ctx, path, 0)
	if err != 0 {
		e = errorconv(err)
		return
	}
	if runtime.GOOS == "windows" {
		// FIXME: don't change ownership in windows
		return 0
	}
	e = errorconv(f.Chown(ctx, uid, gid))
	return
}

// Utimens changes the modification time of a file; the access time is kept
// because it stores the creation time on Windows.
func (j *juice) Utimens(path string, tmsp []fuse.Timespec) (e int) {
	ctx := j.newContext()
	defer func() { j.log(ctx, "Utimens (%s, %v): %d", path, tmsp, e) }()
	f, err := j.fs.Open(ctx, path, 0)
	if err != 0 {
		e = errorconv(err)
	} else {
		// commit data still buffered for this file first, otherwise committing it
		// later would reset mtime to now (CopyFile sets LastWriteTime before close)
		e = errorconv(j.vfs.FlushInode(ctx, f.Inode()))
		if e == 0 {
			// atime holds the Windows creation time (see creation time support below), only mtime is changed here
			e = errorconv(f.Utime2(ctx, -1, -1, tmsp[1].Sec, tmsp[1].Nsec))
		}
		if e == 0 {
			j.invalidateAttrCache(f.Inode())
		}
	}
	return
}

// Create creates and opens a file.
// The flags are a combination of the fuse.O_* constants.
func (j *juice) Create(p string, flags int, mode uint32) (e int, fh uint64) {
	ctx := j.newContext()
	defer func() { j.log(ctx, "Create (%s, %d, %d): (%d, %d)", p, flags, mode, e, fh) }()
	parent, err := j.fs.Open(ctx, path.Dir(p), 0)
	if err != 0 {
		e = errorconv(err)
		return
	}

	entry, fh, errno := j.vfs.Create(ctx, parent.Inode(), path.Base(p), uint16(mode), 0, uint32(fuseFlagToSyscall(flags)))
	if errno == 0 {
		j.Lock()
		j.handlers[fh] = handleInfo{
			ino:           entry.Inode,
			cacheAttr:     entry.Attr,
			attrExpiredAt: time.Now().Add(j.conf.AttrTimeout),
		}
		j.inoHandleMap[entry.Inode] = append(j.inoHandleMap[entry.Inode], fh)
		j.Unlock()
	}
	e = errorconv(errno)
	if e == 0 {
		j.fs.InvalidateEntry(parent.Inode(), path.Base(p))
		j.restoreIno(ctx, parent.Inode(), path.Base(p), entry.Inode)
	}
	return
}

// Open opens a file.
// The flags are a combination of the fuse.O_* constants.
func (j *juice) Open(path string, flags int) (e int, fh uint64) {
	var fi fuse.FileInfo_t
	fi.Flags = fuseFlagToSyscall(flags)
	e = j.OpenEx(path, &fi)
	fh = fi.Fh
	return
}

// Open opens a file.
// The flags are a combination of the fuse.O_* constants.
func (j *juice) OpenEx(p string, fi *fuse.FileInfo_t) (e int) {
	ctx := j.newContext()
	defer func() { j.log(ctx, "Open (%s, %d): (%d, %d)", p, fi.Flags, e, fi.Fh) }()
	ino := meta.Ino(0)
	if strings.HasSuffix(p, "/.control") {
		ino, _ = vfs.GetInternalNodeByName(".control")
		if ino == 0 {
			e = -fuse.ENOENT
			return
		}
	} else if filename := path.Base(p); vfs.IsSpecialName(filename) && path.Dir(p) == "/" {
		ino, _ = vfs.GetInternalNodeByName(filename)
		if ino == 0 {
			e = -fuse.ENOENT
			return
		}
	} else {
		f, err := j.fs.Open(ctx, p, 0)
		if err != 0 {
			e = -fuse.ENOENT
			return
		}
		ino = f.Inode()
	}

	entry, fh, errno := j.vfs.Open(ctx, ino, uint32(fuseFlagToSyscall(fi.Flags)))
	if errno == 0 {
		fi.Fh = fh
		if vfs.IsSpecialNode(ino) {
			fi.DirectIo = true
		} else {
			fi.KeepCache = entry.Attr.KeepCache
		}
		j.Lock()
		j.handlers[fh] = handleInfo{
			ino:           ino,
			cacheAttr:     entry.Attr,
			attrExpiredAt: time.Now().Add(j.conf.AttrTimeout),
		}
		j.inoHandleMap[ino] = append(j.inoHandleMap[ino], fh)
		j.Unlock()
	}
	e = errorconv(errno)
	return
}

func (j *juice) attrToStat(inode Ino, attr *meta.Attr, stat *fuse.Stat_t) {
	stat.Ino = uint64(inode)
	stat.Mode = attr.SMode()
	stat.Uid = attr.Uid
	stat.Gid = attr.Gid

	if stat.Uid == 0 {
		if j.adminAsRoot {
			stat.Uid = win.AdministratorUIDFromFUSE
		} else {
			stat.Uid = win.SystemUIDFromFUSE
		}
	}
	if stat.Gid == 0 && j.adminAsRoot {
		if j.adminAsRoot {
			stat.Gid = win.AdminstratorsGIDFromFUSE
		} else {
			stat.Gid = win.SystemUIDFromFUSE
		}
	}

	stat.Birthtim.Sec = attr.Atime
	stat.Birthtim.Nsec = int64(attr.Atimensec)
	// atime stores the creation time, report LastAccessTime as the modification time
	stat.Atim.Sec = attr.Mtime
	stat.Atim.Nsec = int64(attr.Mtimensec)
	stat.Mtim.Sec = attr.Mtime
	stat.Mtim.Nsec = int64(attr.Mtimensec)
	stat.Ctim.Sec = attr.Ctime
	stat.Ctim.Nsec = int64(attr.Ctimensec)
	stat.Nlink = attr.Nlink
	var rdev uint32
	var size, blocks uint64
	switch attr.Typ {
	case meta.TypeDirectory:
		fallthrough
	case meta.TypeSymlink:
		fallthrough
	case meta.TypeFile:
		size = attr.Length
		blocks = (size + 0xffff) / 0x10000
		stat.Blksize = 0x10000
	case meta.TypeBlockDev:
		fallthrough
	case meta.TypeCharDev:
		rdev = attr.Rdev
	}
	stat.Size = int64(size)
	stat.Blocks = int64(blocks)
	stat.Rdev = uint64(rdev)
	stat.Flags = 0
	if attr.Flags&meta.FlagImmutable != 0 {
		stat.Flags |= fuse.UF_READONLY
	}
	if attr.Flags&meta.FlagWindowsHidden != 0 {
		stat.Flags |= fuse.UF_HIDDEN
	}
	if attr.Flags&meta.FlagWindowsSystem != 0 {
		stat.Flags |= fuse.UF_SYSTEM
	}
	if attr.Flags&meta.FlagWindowsArchive != 0 {
		stat.Flags |= fuse.UF_ARCHIVE
	}
}

func (j *juice) h2i(fh *uint64) meta.Ino {
	defer j.RUnlock()
	j.RLock()

	entry := j.handlers[*fh]
	if entry.ino == 0 {
		newfh := j.badfd[*fh]
		if newfh != 0 {
			entry = j.handlers[newfh]
			if entry.ino > 0 {
				*fh = newfh
			}
		}
	}
	return entry.ino
}

func (j *juice) reopen(p string, fh *uint64) meta.Ino {
	e, newfh := j.Open(p, os.O_RDWR)
	if e != 0 {
		return 0
	}
	j.Lock()
	defer j.Unlock()
	j.badfd[*fh] = newfh
	*fh = newfh
	return j.handlers[newfh].ino
}

// Getattr gets file attributes.
func (j *juice) getAttrForSpFile(ctx vfs.LogContext, p string, stat *fuse.Stat_t, fh uint64) (e int) {
	parentDir := path.Dir(p)
	_, err := j.fs.Stat(ctx, parentDir)
	if err != 0 {
		e = -fuse.ENOENT
		return
	}

	filename := path.Base(p)
	inode, attr := vfs.GetInternalNodeByName(filename)
	if inode == 0 {
		e = -fuse.ENOENT
		return
	}

	j.vfs.UpdateLength(inode, attr)

	attr.Gid = ctx.Gid()
	attr.Uid = ctx.Uid()

	j.attrToStat(inode, attr, stat)
	return
}

func (j *juice) invalidateAttrCache(ino meta.Ino) {
	if j.attrCacheTimeout == 0 || ino == 0 {
		return
	}
	j.fs.InvalidateAttr(ino) // invalidate the attrcache in fs layer
	j.Lock()
	defer j.Unlock()

	handlers := j.inoHandleMap[ino]
	for _, fh := range handlers {
		if cache, ok := j.handlers[fh]; ok {
			cache.cacheAttr = nil
			cache.attrExpiredAt = time.Time{}
			j.handlers[fh] = cache
		}
	}
}

// touchCachedMtime makes the attributes cached for the handles of ino show the
// mtime of a write that just happened: the data may be committed in the
// background before the cache expires, and WinFsp uses the cached mtime when an
// application sets only LastAccessTime.
func (j *juice) touchCachedMtime(ino Ino) {
	if j.attrCacheTimeout == 0 {
		return
	}
	now := time.Now()
	j.fs.InvalidateAttr(ino)
	j.Lock()
	defer j.Unlock()
	for _, fh := range j.inoHandleMap[ino] {
		if cache, ok := j.handlers[fh]; ok && cache.cacheAttr != nil {
			a := *cache.cacheAttr
			a.Mtime, a.Mtimensec = now.Unix(), uint32(now.Nanosecond())
			cache.cacheAttr = &a
			j.handlers[fh] = cache
		}
	}
}

func (j *juice) getAttrFromCache(fh uint64) (entry *meta.Entry) {
	if j.attrCacheTimeout == 0 || fh == invalidFileHandle {
		return nil
	}
	j.RLock()
	defer j.RUnlock()
	if cache, ok := j.handlers[fh]; ok && cache.cacheAttr != nil {
		if time.Now().Before(cache.attrExpiredAt) {
			attr := *cache.cacheAttr // callers modify it (UpdateLength, UpdateBufferedMtime)
			entry = &meta.Entry{
				Inode: cache.ino,
				Attr:  &attr,
			}
			return entry
		}
	}
	return nil
}

func (j *juice) setAttrCache(fh uint64, attr *meta.Attr) {
	if j.attrCacheTimeout == 0 || fh == invalidFileHandle {
		return
	}

	j.Lock()
	defer j.Unlock()

	if cache, ok := j.handlers[fh]; ok {
		a := *attr // the caller keeps modifying attr
		cache.cacheAttr = &a
		cache.attrExpiredAt = time.Now().Add(j.attrCacheTimeout)
		j.handlers[fh] = cache
	}
}

func (j *juice) getAttr(ctx vfs.Context, fh uint64, ino Ino, opened uint8) (entry *meta.Entry, err syscall.Errno) {
	if entry := j.getAttrFromCache(fh); entry != nil {
		return entry, 0
	}

	if entry, err = j.vfs.GetAttr(ctx, ino, opened); err != 0 {
		return nil, err
	}

	j.setAttrCache(fh, entry.Attr)

	return entry, 0
}

// Getattr gets file attributes.
func (j *juice) Getattr(p string, stat *fuse.Stat_t, fh uint64) (e int) {
	ctx := j.newContext()
	defer func() { j.log(ctx, "Getattr (%s, %d): %d", p, fh, e) }()
	ino := j.h2i(&fh)

	if ino == 0 {
		// special case for .control file
		if strings.HasSuffix(p, "/.control") {
			e = j.getAttrForSpFile(ctx, p, stat, fh)
			return
		} else if vfs.IsSpecialName(path.Base(p)) && path.Dir(p) == "/" {
			e = j.getAttrForSpFile(ctx, p, stat, fh)
			return
		}

		fi, err := j.fs.Lstat(ctx, p)
		if err != 0 {
			// Known issue: If the parent directory is not exists, the Windows api such as
			// GetFileAttributeX expects the ERROR_PATH_NOT_FOUND returned.
			// However, the fuse api has no such error code defined.
			e = -fuse.ENOENT
			return
		}
		ino = fi.Inode()
		entry := fi.Attr()
		if entry != nil {
			j.vfs.UpdateLength(ino, entry)
			j.vfs.UpdateBufferedMtime(ino, entry)
			j.attrToStat(ino, entry, stat)
			return
		}
	}

	entry, errrno := j.getAttr(ctx, fh, ino, 0)
	if errrno != 0 {
		e = errorconv(errrno)
		return
	}
	j.vfs.UpdateLength(entry.Inode, entry.Attr)
	j.vfs.UpdateBufferedMtime(entry.Inode, entry.Attr)
	j.attrToStat(entry.Inode, entry.Attr, stat)
	return
}

// Truncate changes the size of a file.
func (j *juice) Truncate(path string, size int64, fh uint64) (e int) {
	ctx := j.newContext()
	defer func() { j.log(ctx, "Truncate (%s, %d, %d): %d", path, size, fh, e) }()
	ino := j.h2i(&fh)
	if ino == 0 {
		e = -fuse.EBADF
		return
	}
	e = errorconv(j.vfs.Truncate(ctx, ino, size, 0, nil))
	if e == 0 {
		j.invalidateAttrCache(ino)
	}
	return
}

// Read reads data from a file.
func (j *juice) Read(path string, buf []byte, off int64, fh uint64) (e int) {
	ctx := j.newContext()
	defer func() { j.log(ctx, "Read (%s, %d, %d, %d): %d", path, len(buf), off, fh, e) }()
	ino := j.h2i(&fh)
	if ino == 0 {
		logger.Warnf("read from released fd %d for %s, re-open it", fh, path)
		ino = j.reopen(path, &fh)
	}
	if ino == 0 {
		e = -fuse.EBADF
		return
	}
	n, err := j.vfs.Read(ctx, ino, buf, uint64(off), fh)
	if err != 0 {
		e = errorconv(err)
		return
	}
	return n
}

// Write writes data to a file.
func (j *juice) Write(path string, buff []byte, off int64, fh uint64) (e int) {
	ctx := j.newContext()
	defer func() { j.log(ctx, "Write (%s, %d, %d, %d): %d", path, len(buff), off, fh, e) }()
	ino := j.h2i(&fh)
	if ino == 0 {
		logger.Warnf("write to released fd %d for %s, re-open it", fh, path)
		ino = j.reopen(path, &fh)
	}
	if ino == 0 {
		e = -fuse.EBADF
		return
	}
	errno := j.vfs.Write(ctx, ino, buff, uint64(off), fh)
	if errno != 0 {
		e = errorconv(errno)
	} else {
		e = len(buff)
		j.touchCachedMtime(ino)
	}

	return
}

// Flush flushes cached file data.
func (j *juice) Flush(path string, fh uint64) (e int) {
	ctx := j.newContext()
	defer func() { j.log(ctx, "Flush (%s, %d): %d", path, fh, e) }()
	ino := j.h2i(&fh)
	if ino == 0 {
		e = -fuse.EBADF
		return
	}
	e = errorconv(j.vfs.Flush(ctx, ino, fh, 0))
	if e == 0 {
		j.invalidateAttrCache(ino)
	}
	return
}

func (j *juice) cleanInoHandlerMap(ino meta.Ino, fh uint64) {
	handles := j.inoHandleMap[ino]
	for i, handle := range handles {
		if handle == fh {
			j.inoHandleMap[ino] = append(handles[:i], handles[i+1:]...)
			break
		}
	}
	if len(j.inoHandleMap[ino]) == 0 {
		delete(j.inoHandleMap, ino)
	}
}

// Release closes an open file.
func (j *juice) Release(path string, fh uint64) int {
	ctx := j.newContext()
	defer func() { j.log(ctx, "Release (%s, %d)", path, fh) }()
	orig := fh
	ino := j.h2i(&fh)
	if ino == 0 {
		logger.Warnf("release invalid fd %d for %s", fh, path)
		return -fuse.EBADF
	}
	go func() {
		time.Sleep(time.Second * time.Duration(j.delayClose))
		j.Lock()
		delete(j.handlers, fh)
		j.cleanInoHandlerMap(ino, fh)
		if orig != fh {
			delete(j.badfd, orig)
			j.cleanInoHandlerMap(ino, orig)
		}
		j.Unlock()
		j.vfs.Release(j.newContext(), ino, fh)
	}()
	return 0
}

// Fsync synchronizes file contents.
func (j *juice) Fsync(path string, datasync bool, fh uint64) (e int) {
	ctx := j.newContext()
	defer func() { j.log(ctx, "Fsync (%s, %t, %d): %d", path, datasync, fh, e) }()
	ino := j.h2i(&fh)
	if ino == 0 {
		e = -fuse.EBADF
	} else {
		e = errorconv(j.vfs.Fsync(ctx, ino, 1, fh))
	}
	if e == 0 {
		j.invalidateAttrCache(ino)
	}
	return
}

// Opendir opens a directory.
func (j *juice) Opendir(path string) (e int, fh uint64) {
	ctx := j.newContext()
	defer func() { j.log(ctx, "Opendir (%s): (%d, %d)", path, e, fh) }()
	f, err := j.fs.Open(ctx, path, 0)
	if err != 0 {
		e = -fuse.ENOENT
		return
	}
	fh, errno := j.vfs.Opendir(ctx, f.Inode(), 0)
	if errno == 0 {
		j.Lock()
		j.handlers[fh] = handleInfo{
			ino: f.Inode(),
		}
		j.inoHandleMap[f.Inode()] = append(j.inoHandleMap[f.Inode()], fh)

		j.Unlock()
	}
	e = errorconv(errno)
	return
}

// Readdir reads a directory.
func (j *juice) Readdir(path string,
	fill func(name string, stat *fuse.Stat_t, ofst int64) bool,
	ofst int64, fh uint64) (e int) {
	ctx := j.newContext()
	defer func() { j.log(ctx, "Readdir (%s, %d, %d): %d", path, ofst, fh, e) }()
	ino := j.h2i(&fh)
	if ino == 0 {
		e = -fuse.EBADF
		return
	}

	currentOffset := int(ofst)

	for {
		entries, readAt, err := j.vfs.Readdir(ctx, ino, uint32(j.readdirBatchSize), currentOffset, fh, true)
		if err != 0 {
			e = errorconv(err)
			return
		}

		if len(entries) == 0 {
			// Some meta engines may return entries less than batch size
			// so we only break when no entries are returned
			break
		}

		var st fuse.Stat_t
		var ok bool
		var full = true
		// all the entries should have same format
		for _, e := range entries {
			if !e.Attr.Full {
				full = false
				break
			}
		}
		for _, e := range entries {
			name := string(e.Name)
			if full {
				if j.vfs.ModifiedSince(e.Inode, readAt) {
					if e2, err := j.vfs.GetAttr(ctx, e.Inode, 0); err == 0 {
						e.Attr = e2.Attr
					}
				}
				j.vfs.UpdateLength(e.Inode, e.Attr)
				j.vfs.UpdateBufferedMtime(e.Inode, e.Attr)
				j.attrToStat(e.Inode, e.Attr, &st)
				ok = fill(name, &st, 0)
			} else {
				ok = fill(name, nil, 0)
			}
			if !ok {
				break
			}
		}

		currentOffset += len(entries)
	}
	return
}

// Releasedir closes an open directory.
func (j *juice) Releasedir(path string, fh uint64) (e int) {
	ctx := j.newContext()
	defer func() { j.log(ctx, "Releasedir (%s, %d): %d", path, fh, e) }()
	ino := j.h2i(&fh)
	if ino == 0 {
		e = -fuse.EBADF
		return
	}
	j.Lock()
	delete(j.handlers, fh)
	j.cleanInoHandlerMap(ino, fh)
	j.Unlock()
	e = -int(j.vfs.Releasedir(ctx, ino, fh))
	return
}

func (j *juice) Chflags(path string, flags uint32) (e int) {
	ctx := j.newContext()
	defer func() { j.log(ctx, "Chflags (%s, %d): %d", path, flags, e) }()
	fi, err := j.fs.Stat(ctx, path)
	if err != 0 {
		e = -fuse.ENOENT
		return
	}

	var flagSet uint8
	if flags&fuse.UF_READONLY != 0 {
		flagSet |= meta.FlagImmutable
	}
	if flags&fuse.UF_HIDDEN != 0 {
		flagSet |= meta.FlagWindowsHidden
	}
	if flags&fuse.UF_SYSTEM != 0 {
		flagSet |= meta.FlagWindowsSystem
	}
	if flags&fuse.UF_ARCHIVE != 0 {
		flagSet |= meta.FlagWindowsArchive
	}

	ino := fi.Inode()
	err = j.vfs.ChFlags(ctx, ino, flagSet)
	if err != 0 {
		e = errorconv(err)
	} else {
		j.invalidateAttrCache(ino)
	}

	return
}

func (j *juice) Getpath(p string, fh uint64) (e int, ret string) {
	if !j.enabledGetPath {
		ret = p
		return
	}

	if strings.HasSuffix(p, "/.control") {
		ret = p
		return
	} else if vfs.IsSpecialName(path.Base(p)) && path.Dir(p) == "/" {
		ret = p
		return
	}

	ctx := j.newContext()
	defer func() { j.log(ctx, "Getpath (%s, %d): (%d, %s)", p, fh, e, ret) }()
	ino := j.h2i(&fh)
	if ino == 0 {
		fi, err := j.fs.Stat(ctx, p)
		if err != 0 {
			e = errorconv(err)
			return
		}
		ino = fi.Inode()
	}

	paths := j.vfs.Meta.GetPaths(ctx, ino)
	if len(paths) == 0 {
		ret = p
		return
	}

	if len(paths) == 1 {
		ret = paths[0]
		return
	}

	retCandidicate := paths[0]

	for _, path := range paths {
		if p == path {
			ret = path
			return
		} else if strings.EqualFold(path, p) {
			retCandidicate = path
		}
	}

	ret = retCandidicate
	return
}

func getWinFspVersion() string {
	const winfspKey = `SOFTWARE\WOW6432Node\WinFsp`
	const sxsDirValue = "SxsDir"
	const dllName = "winfsp-x64.dll"

	// Get SxsDir from registry
	k, err := registry.OpenKey(registry.LOCAL_MACHINE, winfspKey, registry.QUERY_VALUE)
	if err != nil {
		logger.Errorf("Failed to open registry key %s: %v", winfspKey, err)
		return ""
	}
	defer k.Close()

	sxsDir, _, err := k.GetStringValue(sxsDirValue)
	if err != nil {
		logger.Errorf("Failed to get value %s from registry key %s: %v", sxsDirValue, winfspKey, err)
		return ""
	}

	if sxsDir == "" {
		logger.Errorf("SxsDir value is empty in registry key %s", winfspKey)
		return ""
	}

	dllPath := filepath.Join(sxsDir, "bin", dllName)
	if _, err := os.Stat(dllPath); os.IsNotExist(err) {
		logger.Errorf("WinFsp DLL not found at %s", dllPath)
		return ""
	}

	// Get version info from DLL using PowerShell
	cmd := exec.Command("powershell", "-NoProfile", "-Command",
		fmt.Sprintf(`(Get-Item '%s').VersionInfo.FileVersion`, dllPath))
	output, err := cmd.Output()
	if err != nil {
		logger.Errorf("Failed to get version info from %s: %v", dllPath, err)
		return ""
	}

	return strings.TrimSpace(string(output))
}

func compareWinFspVersion(v1, v2 string) int {
	parseVersion := func(v string) []int {
		parts := strings.Split(v, ".")
		result := make([]int, 3)
		for i := 0; i < len(parts) && i < 3; i++ {
			result[i], _ = strconv.Atoi(parts[i])
		}
		return result
	}
	p1 := parseVersion(v1)
	p2 := parseVersion(v2)

	for i := 0; i < 3; i++ {
		if p1[i] < p2[i] {
			return -1
		}
		if p1[i] > p2[i] {
			return 1
		}
	}
	return 0
}

func Serve(v *vfs.VFS, fuseOpt string, asRoot bool, delayCloseSec int, showDotFiles bool, threadsCount int, caseSensitive bool, enabledGetPath bool, c *cli.Context) error {
	var jfs juice
	conf := v.Conf
	jfs.readdirBatchSize = c.Int("readdir-batch-size")
	if jfs.readdirBatchSize <= 0 {
		jfs.readdirBatchSize = 1000
	}
	logger.Debugf("Readdir batch size: %d", jfs.readdirBatchSize)

	volAlias := c.String("alias")
	if volAlias == "" {
		volAlias = conf.Format.Name
	} else {
		// alias maybe juicefs-alias\alias when mounting by the net use command, we need the last part
		parts := strings.Split(volAlias, `\`)
		if len(parts) > 1 {
			volAlias = parts[len(parts)-1]
		}
	}

	jfs.attrCacheTimeout = v.Conf.AttrTimeout
	jfs.conf = conf
	jfs.vfs = v
	jfs.enabledGetPath = enabledGetPath
	jfs.adminAsRoot = c.Bool("admin-as-root")

	fuseAccessLog := c.String("fuse-access-log")
	if fuseAccessLog != "" {
		f, err := os.OpenFile(fuseAccessLog, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0666)
		if err != nil {
			logger.Errorf("open fuse access log %s: %s", fuseAccessLog, err)
		} else {
			logger.Infof("fuse access log: %s", fuseAccessLog)
			_ = os.Chmod(fuseAccessLog, 0666)
			jfs.logBuffer = make(chan string, 1024)
			rotateCount := c.Int("fuse-access-log-rotate-count")
			if rotateCount <= 0 {
				rotateCount = 7
			}
			go jfs.flushLog(f, fuseAccessLog, rotateCount)
		}
	}

	var err error
	jfs.fs, err = fs.NewFileSystem(conf, v.Meta, v.Store, nil)
	if err != nil {
		logger.Fatalf("Initialize FileSystem failed: %s", err)
	}
	jfs.disableSymlink = os.Getenv("JUICEFS_ENABLE_SYMLINK") != "1"
	jfs.asRoot = asRoot
	jfs.delayClose = delayCloseSec
	host := fuse.NewFileSystemHost(&jfs)
	jfs.host = host
	var options = "volname=" + volAlias
	svrName := fmt.Sprintf("juicefs-%s", volAlias)
	options += fmt.Sprintf(",ExactFileSystemName=%s,ThreadCount=%d", svrName, threadsCount)
	options += fmt.Sprintf(",DirInfoTimeout=%d,VolumeInfoTimeout=1000,KeepFileCache", int(conf.DirEntryTimeout.Seconds()*1000))
	options += fmt.Sprintf(",FileInfoTimeout=%d", int(conf.EntryTimeout.Seconds()*1000))

	mountAsNetworkDrive := !c.Bool("as-local-volume")
	if mountAsNetworkDrive {
		// when mounting as network drive, the second part of volume prefix should be the volume alias or the display won't be correct
		options += fmt.Sprintf(",VolumePrefix=/%s/%s", svrName, volAlias)
	}

	createPerms := c.String("create-perm")
	if createPerms != "" {
		if p, err := strconv.ParseUint(createPerms, 8, 32); err == nil {
			options += fmt.Sprintf(",create_umask=%03o", 0o0777&^p)
		} else {
			logger.Warningf("Invalid create-perm value: %s", createPerms)
		}
	}

	if asRoot {
		options += ",uid=-1,gid=-1"
	}
	addWriteEaAccess := c.Bool("add-write-ea-access")
	flushOnCleanup := c.Bool("flush-on-cleanup")
	if addWriteEaAccess || flushOnCleanup {
		winFSPVersion := getWinFspVersion()
		if winFSPVersion == "" {
			if addWriteEaAccess {
				logger.Warningf("Failed to detect WinFsp version, disabling AddWriteEaAccess")
				addWriteEaAccess = false
			}
			if flushOnCleanup {
				logger.Warningf("Failed to detect WinFsp version, disabling flush-on-cleanup")
				flushOnCleanup = false
			}
		} else {
			if addWriteEaAccess {
				if compareWinFspVersion(winFSPVersion, minWinFspVersionAddWriteEaAccess) < 0 {
					logger.Warningf("WinFsp version %s < %s, AddWriteEaAccess disabled", winFSPVersion, minWinFspVersionAddWriteEaAccess)
					addWriteEaAccess = false
				} else {
					logger.Debugf("WinFsp version %s >= %s, AddWriteEaAccess enabled", winFSPVersion, minWinFspVersionAddWriteEaAccess)
				}
			}
			if flushOnCleanup {
				if compareWinFspVersion(winFSPVersion, minWinFspVersionFlushOnCleanup) < 0 {
					logger.Warningf("WinFsp version %s < %s, flush-on-cleanup disabled", winFSPVersion, minWinFspVersionFlushOnCleanup)
					flushOnCleanup = false
				} else {
					logger.Debugf("WinFsp version %s >= %s, flush-on-cleanup enabled", winFSPVersion, minWinFspVersionFlushOnCleanup)
				}
			}
		}
	}
	if addWriteEaAccess {
		options += ",AddWriteEaAccess"
	}
	if fuseOpt != "" {
		options += "," + fuseOpt
	}
	if !showDotFiles {
		options += ",dothidden"
	}

	winfspDbgLog := c.String("winfsp-dbg-log")
	if winfspDbgLog != "" {
		logger.Infof("WinFsp Debug Log Path: %s", winfspDbgLog)
		options += ",debug,DebugLog=" + winfspDbgLog
	}
	if flushOnCleanup {
		options += ",FlushOnCleanup=1"
	}

	host.SetCapCaseInsensitive(!caseSensitive)
	host.SetCapReaddirPlus(true)

	mountVolumeName := filepath.VolumeName(conf.Mountpoint)
	mountPointIsDrive := isDriveByVolumeName(conf.Mountpoint)
	if mountPointIsDrive {
		conf.Mountpoint = mountVolumeName
	}

	if !mountPointIsDrive && mountAsNetworkDrive {
		return fmt.Errorf("Cannot mount to a local directory when --as-local-volume is not set")
	}

	if !mountPointIsDrive {
		if _, err := os.Stat(conf.Mountpoint); err == nil {
			return fmt.Errorf("Mount point %s cannot be an existing folder", conf.Mountpoint)
		}

		// the parent directory of the mount point must exist
		parentDir := filepath.Dir(conf.Mountpoint)
		if _, err := os.Stat(parentDir); os.IsNotExist(err) {
			return fmt.Errorf("Parent directory %s of mount point %s does not exist", parentDir, conf.Mountpoint)
		}
	}

	logger.Debugf("mount point: %s, mountPointIsDrive: %v, options: %s", conf.Mountpoint, mountPointIsDrive, options)
	exitOk := host.Mount(conf.Mountpoint, []string{"-o", options})
	if exitOk {
		return nil
	}

	return fmt.Errorf("juicefs mount command exit with error, please check the log for details")
}

const winfspSecurityDescriptor = "D:P(A;;RPWPLC;;;WD)"

func updateWinFspRegService(winfspServiceName string, cmdLine string, alias string, logPath string, asNetworkDrive bool) error {
	regKeyPath := "SOFTWARE\\WOW6432Node\\WinFsp\\Services\\" + winfspServiceName
	k, err := registry.OpenKey(registry.LOCAL_MACHINE, regKeyPath, registry.ALL_ACCESS)
	if err != nil {
		if err == syscall.ERROR_FILE_NOT_FOUND || err == syscall.ERROR_PATH_NOT_FOUND {
			logger.Info("WinFsp service registry key not found, creating it.")
			k, _, err = registry.CreateKey(registry.LOCAL_MACHINE, regKeyPath, registry.ALL_ACCESS)
			if err != nil {
				return fmt.Errorf("Failed to create registry key: %s", err)
			}
		} else {
			return fmt.Errorf("Failed to open registry key: %s", err)
		}
	}
	defer k.Close()

	err = k.SetStringValue("CommandLine", cmdLine)
	if err != nil {
		return fmt.Errorf("Failed to set registry key: %s", err)
	}

	securityDescriptor := winfspSecurityDescriptor
	err = k.SetStringValue("Security", securityDescriptor)
	if err != nil {
		return fmt.Errorf("Failed to set registry key: %s", err)
	}

	filePath, err := os.Executable()
	if err != nil {
		return fmt.Errorf("Failed to get current file path: %s", err)
	}

	err = k.SetStringValue("Executable", filePath)
	if err != nil {
		return fmt.Errorf("Failed to set registry key: %s", err)
	}

	err = k.SetDWordValue("JobControl", 1)
	if err != nil {
		return fmt.Errorf("Failed to set registry key: %s", err)
	}

	if logPath != "" {
		err = k.SetStringValue("Stderr", logPath)
		if err != nil {
			return fmt.Errorf("Failed to set registry key: %s", err)
		}
	} else {
		err = k.DeleteValue("Stderr")
		if err != nil {
			return fmt.Errorf("Failed to delete registry key: %s", err)
		}
	}

	// RunAs NetworkService/LocalSystem
	if !asNetworkDrive {
		err = k.SetStringValue("RunAs", "LocalSystem")
		if err != nil {
			return fmt.Errorf("Failed to set RunAs value: %s", err)
		}
	} else {
		k.DeleteValue("RunAs")
	}

	//  SET "HKLM\\SOFTWARE\\WOW6432Node\\WinFsp\\MountBroadcastDriveChange" to 1
	k2, err := registry.OpenKey(registry.LOCAL_MACHINE, "SOFTWARE\\WOW6432Node\\WinFsp", registry.ALL_ACCESS)
	if err != nil {
		logger.Warningf("Failed to open registry key for MountBroadcastDriveChange: %s", err)
	} else {
		defer k2.Close()
		err = k2.SetDWordValue("MountBroadcastDriveChange", 1)
		if err != nil {
			logger.Warningf("Failed to set MountBroadcastDriveChange value: %s", err)
		}
	}

	return nil
}

func isDriveByVolumeName(s string) bool {
	// remove prefix "\\.\" if exists
	if strings.HasPrefix(s, `\\.\`) {
		s = s[4:]
	}

	vol := filepath.VolumeName(s)
	if len(vol) < 2 {
		return false
	}
	if !unicode.IsLetter(rune(vol[0])) || vol[1] != ':' {
		return false
	}
	if s == vol {
		return true
	}
	if len(s) == len(vol)+1 && (s[len(vol)] == '\\' || s[len(vol)] == '/') {
		return true
	}
	return false
}

func getWinFspBinPath() string {
	// read InstallDir in Computer\HKEY_LOCAL_MACHINE\SOFTWARE\WOW6432Node\WinFsp

	const winfspKey = `SOFTWARE\WOW6432Node\WinFsp`
	const installDirValue = "InstallDir"
	var installDir string
	k, err := registry.OpenKey(registry.LOCAL_MACHINE, winfspKey, registry.QUERY_VALUE)
	if err != nil {
		logger.Errorf("Failed to open registry key %s: %v", winfspKey, err)
		return ""
	}
	defer k.Close()
	installDir, _, err = k.GetStringValue(installDirValue)
	if err != nil {
		logger.Errorf("Failed to get value %s from registry key %s: %v", installDirValue, winfspKey, err)
		return ""
	}

	// check if the path exists
	if installDir == "" {
		logger.Errorf("InstallDir value is empty in registry key %s", winfspKey)
		return ""
	}

	return filepath.Join(installDir, "bin")
}

func checkIfMountProcessReady(mountpoint string, timeoutSec int) bool {
	// check if the mountpoint is ready
	start := time.Now()
	lastPrint := start
	for {
		time.Sleep(time.Second)
		_, err := os.Stat(mountpoint)
		if err == nil {
			return true
		}
		if time.Since(lastPrint) >= 5*time.Second {
			logger.Infof("Waiting for the mount point %s to be ready...", mountpoint)
			lastPrint = time.Now()
		}
		if time.Since(start) > time.Duration(timeoutSec)*time.Second {
			return false
		}
	}
}

func RunAsSystemService(name string, mountpoint string, logPath string, defaultCacheDir string, ctx *cli.Context) error {
	// https://winfsp.dev/doc/WinFsp-Service-Architecture/
	logger.Info("Running as Windows system service.")

	addr := ctx.Args().Get(0)
	var cmds []string = []string{"mount", addr, "%2"}

	hasCacheDir := false

	alias := ctx.String("alias")
	if alias == "" {
		alias = name
	}

	asNetworkDrive := !ctx.Bool("as-local-volume")

	logger.Infof("Mounting juicefs as Windows system service. This may require elevated privileges. (Network drive: %v)", asNetworkDrive)

	// reconstruct command line from flags
	for _, flag := range ctx.Command.Flags {
		for _, v := range flag.Names() {
			if !ctx.IsSet(v) {
				continue
			}

			if v == "cache-dir" {
				hasCacheDir = true
			}
			if v == "d" || v == "background" {
				continue
			}
			if v == "alias" {
				continue
			}

			if len(v) == 1 {
				cmds = append(cmds, "-"+v)
			} else {
				cmds = append(cmds, "--"+v)
			}

			val := ctx.Value(v)
			switch val := val.(type) {
			case bool:
				cmds[len(cmds)-1] = fmt.Sprintf("%s=%t", cmds[len(cmds)-1], val)
			case string:
				cmds = append(cmds, fmt.Sprintf("\"%s\"", val))
			default:
				cmds = append(cmds, fmt.Sprintf("%v", val))
			}
			break
		}
	}

	// check global flags
	for _, flag := range ctx.App.Flags {
		for _, v := range flag.Names() {
			if !ctx.IsSet(v) {
				continue
			}

			if len(v) == 1 {
				cmds = append(cmds, "-"+v)
			} else {
				cmds = append(cmds, "--"+v)
			}

			val := ctx.Value(v)
			switch val := val.(type) {
			case bool:
				cmds[len(cmds)-1] = fmt.Sprintf("%s=%t", cmds[len(cmds)-1], val)
			case string:
				cmds = append(cmds, fmt.Sprintf("\"%s\"", val))
			default:
				cmds = append(cmds, fmt.Sprintf("%v", val))
			}
			break
		}
	}

	cmds = append(cmds, "--alias", "\"%1\"") // We put %1 here since it will be replaced by WinFsp with the alias

	if !hasCacheDir && defaultCacheDir != "" {
		cmds = append(cmds, "--cache-dir", "\""+defaultCacheDir+"\"")
	}

	logger.Debug("Command line for juicefs service: ", strings.Join(cmds, " "))

	cmdLine := strings.Join(cmds, " ")

	winfspServiceName := "juicefs-" + alias
	if err := updateWinFspRegService(winfspServiceName, cmdLine, alias, logPath, asNetworkDrive); err != nil {
		return fmt.Errorf("Failed to update WinFsp service registry: %s", err)
	}

	// We need to use the "net use" for some users who have enabled the 'net use /persistent:yes' option for
	// auto-reconnecting after reboot.
	winFspBinPath := getWinFspBinPath()
	mountByNetUse := os.Getenv("JFS_WIN_MOUNT_VIA") != "winfsp-launchctl"
	if !asNetworkDrive {
		mountByNetUse = false
	}

	if winFspBinPath == "" && !mountByNetUse {
		return fmt.Errorf(`Cannot find WinFsp installation path from registry, please make sure WinFsp is installed correctly.`)
	}

	if !mountByNetUse {
		winfspLauncher := "launchctl-x64.exe"
		logger.Debugf("WinFsp Bin Path: %s", winFspBinPath)
		if winFspBinPath != "" {
			winfspLauncher = filepath.Join(winFspBinPath, winfspLauncher)
		}

		// the second param of start subcommand must be the same as the third param
		// or the Explorer will not be able to disconnect the volume.
		cmd := exec.Command(winfspLauncher, "start", winfspServiceName, alias, alias, mountpoint)
		cmd.Dir = winFspBinPath
		logger.Debugf("Mounting command(using launchctl): %s", cmd.String())

		out, err := cmd.CombinedOutput()
		if err != nil {
			return fmt.Errorf("Failed to mount juicefs as system service: %s, output: %s", err, string(out))
		}

		if !checkIfMountProcessReady(mountpoint, 25) {
			return fmt.Errorf("Mount command succeeded, but the mountpoint %s did not become ready in %d seconds, please check the juicefs logs for more information.", mountpoint, 25)
		}
	} else {
		logger.Debugf("Trying to start juicefs service by 'net use' command.")
		cmd := exec.Command("net", "use", mountpoint, fmt.Sprintf("\\\\%s\\%s", winfspServiceName, alias), "/Y")
		out, err := cmd.CombinedOutput()
		if err != nil {
			return fmt.Errorf("Failed to start juicefs service by 'net use': %s, output: %s", err, string(out))
		}
	}

	logger.Info("Juicefs mount process started successfully.")

	return nil
}

// Windows creation time (birth time) support.
//
// JuiceFS metadata has no birth-time field. The Windows mount already reports
// attr.Atime as the file's CreationTime, so the code below makes atime behave like
// a creation time on Windows:
//
//   - Utimens never changes atime (Windows SetBasicInfo would otherwise copy
//     the source file's LastAccessTime into it on every copy/overwrite).
//   - Setcrtime (SetFileTime / SetBasicInfo CreationTime) writes atime.
//   - NTFS-style name tunneling: when a name is deleted or renamed away and
//     the same name is created again within tunnelTTL (the "write temp file,
//     delete/rename original, rename temp to original" save pattern used by
//     Office, MATLAB, editors...), the new file inherits the old creation time.
//
// This relies on atime not being updated by reads, i.e. every client of the
// volume must use --atime-mode=noatime (the default).

// Same default as NTFS (MaximumTunnelEntryAgeInSeconds = 15).
const tunnelTTL = 15 * time.Second
const tunnelMaxEntries = 4096

type tunnelEntry struct {
	sec, nsec int64
	expire    time.Time
}

type nameTunnel struct {
	sync.Mutex
	entries       map[string]tunnelEntry
	caseSensitive bool // mounted with --case-sensitive
}

// key identifies a name in its parent directory, by the parent inode as
// resolved by this mount (the mount root is 1, also with --subdir): like NTFS
// the entry follows the directory when it is renamed, and a new directory
// never matches it.
func (t *nameTunnel) key(parent Ino, name string) string {
	if !t.caseSensitive {
		name = strings.ToLower(name)
	}
	return strconv.FormatUint(uint64(parent), 10) + "/" + name
}

func (t *nameTunnel) put(parent Ino, name string, sec, nsec int64) {
	now := time.Now()
	t.Lock()
	defer t.Unlock()
	if t.entries == nil {
		t.entries = make(map[string]tunnelEntry)
	}
	if len(t.entries) >= tunnelMaxEntries {
		for k, v := range t.entries {
			if now.After(v.expire) {
				delete(t.entries, k)
			}
		}
		if len(t.entries) >= tunnelMaxEntries {
			// still full: forget the oldest name, like NTFS does
			var oldest string
			for k, v := range t.entries {
				if oldest == "" || v.expire.Before(t.entries[oldest].expire) {
					oldest = k
				}
			}
			delete(t.entries, oldest)
		}
	}
	t.entries[t.key(parent, name)] = tunnelEntry{sec, nsec, now.Add(tunnelTTL)}
}

// take returns and removes a live entry for name in parent.
func (t *nameTunnel) take(parent Ino, name string) (sec, nsec int64, ok bool) {
	t.Lock()
	defer t.Unlock()
	k := t.key(parent, name)
	e, found := t.entries[k]
	if !found {
		return
	}
	delete(t.entries, k)
	if time.Now().After(e.expire) {
		return
	}
	return e.sec, e.nsec, true
}

func baseName(p string) string { return path.Base(p) }

// setCrtime stores the creation time of p into atime, leaving mtime untouched.
// A symlink is not followed: the time is set on the link itself.
func (j *juice) setCrtime(ctx vfs.LogContext, p string, sec, nsec int64) (e int) {
	fi, err := j.fs.Lstat(ctx, p)
	if err != 0 {
		return errorconv(err)
	}
	return j.setCrtimeIno(ctx, fi.Inode(), sec, nsec)
}

// setCrtimeIno stores the creation time of inode into atime.
func (j *juice) setCrtimeIno(ctx vfs.LogContext, ino Ino, sec, nsec int64) (e int) {
	if nsec < 0 { // times before 1970 come with a negative nanosecond part
		sec, nsec = sec-1, nsec+1e9
	}
	attr := meta.Attr{Atime: sec, Atimensec: uint32(nsec)}
	if e = errorconv(j.vfs.Meta.SetAttr(ctx, ino, meta.SetAttrAtime, 0, &attr)); e == 0 {
		j.fs.InvalidateAttr(ino)
		j.invalidateAttrCache(ino)
	}
	return
}

// restoreIno applies a tunneled creation time to the new file ino named name in parent.
func (j *juice) restoreIno(ctx vfs.LogContext, parent Ino, name string, ino Ino) {
	if sec, nsec, ok := j.tunnel.take(parent, name); ok {
		if e := j.setCrtimeIno(ctx, ino, sec, nsec); e != 0 {
			logger.Debugf("restore creation time of %s: %d", name, e)
		}
	}
}

// Setcrtime changes the file creation (birth) time.
func (j *juice) Setcrtime(p string, tmsp fuse.Timespec) (e int) {
	ctx := j.newContext()
	defer func() { j.log(ctx, "Setcrtime (%s, %v): %d", p, tmsp, e) }()
	e = j.setCrtime(ctx, p, tmsp.Sec, tmsp.Nsec)
	return
}
