//go:build !nonfs
// +build !nonfs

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

package object

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"os/user"
	"path"
	"sort"
	"strings"
	"syscall"
	"time"

	"github.com/juicedata/juicefs/pkg/utils"
	"github.com/pkg/errors"
	"github.com/vmware/go-nfs-client/nfs"
	"github.com/vmware/go-nfs-client/nfs/rpc"
)

var _ ObjectStorage = (*nfsStore)(nil)

type nfsStore struct {
	DefaultObjectStorage
	username string
	host     string
	root     string
	fmode    os.FileMode
	dmode    os.FileMode

	target *nfs.Target
}

func (n *nfsStore) Limits() Limits {
	l := n.DefaultObjectStorage.Limits()
	l.IsFileSystem = true
	l.SupportSymlink = true
	return l
}

type nfsEntry struct {
	*nfs.EntryPlus
	name      string
	fi        os.FileInfo
	isSymlink bool
}

func (e *nfsEntry) Name() string {
	return e.name
}

func (e *nfsEntry) Size() int64 {
	if e.fi != nil {
		return e.fi.Size()
	}
	return e.EntryPlus.Size()
}

func (e *nfsEntry) Info() (os.FileInfo, error) {
	if e.fi != nil {
		return e.fi, nil
	}
	return e.EntryPlus, nil
}

func (e *nfsEntry) IsDir() bool {
	if e.fi != nil {
		return e.fi.IsDir()
	}
	return e.EntryPlus.IsDir()
}

func (n *nfsStore) String() string {
	return fmt.Sprintf("nfs://%s@%s:%s", n.username, n.host, n.root)
}

func (n *nfsStore) path(key string) (string, error) {
	if err := CheckKey(key); err != nil {
		return "", err
	}
	if key == "" {
		return "./", nil
	}
	return key, nil
}

func (n *nfsStore) Head(ctx context.Context, key string) (Object, error) {
	p, err := n.path(key)
	if err != nil {
		return nil, err
	}
	fi, _, err := n.target.Lookup(p)
	if err != nil {
		return nil, err
	}
	if attr, ok := fi.(*nfs.Fattr); ok && attr.Type == nfs.NF3Lnk {
		src, err := n.Readlink(p)
		if err != nil {
			return nil, err
		}
		dir, _ := path.Split(p)
		ff, err := n.Head(ctx, path.Join(dir, src))
		if err != nil {
			return nil, err
		}
		if f2, ok := ff.(*file); ok {
			f2.isSymlink = true
		}
		return ff, nil
	}
	return n.fileInfo(key, fi), nil
}

func (n *nfsStore) Get(ctx context.Context, key string, off, limit int64, getters ...AttrGetter) (io.ReadCloser, error) {
	p, err := n.path(key)
	if err != nil {
		return nil, err
	}
	if strings.HasSuffix(p, "/") {
		return io.NopCloser(bytes.NewBuffer([]byte{})), nil
	}

	ff, err := n.target.Open(p)
	if err != nil {
		return nil, errors.Wrapf(err, "open %s", p)
	}

	if limit > 0 {
		return &SectionReaderCloser{
			SectionReader: io.NewSectionReader(ff, off, limit),
			Closer:        ff,
		}, nil
	}
	return ff, err
}

func (n *nfsStore) mkdirAll(p string) error {
	p = strings.TrimSuffix(p, "/")
	fi, _, err := n.target.Lookup(p)
	if err == nil {
		if fi.IsDir() {
			logger.Tracef("nfs mkdir: path %s already exists", p)
			return nil
		} else {
			return syscall.ENOTDIR
		}
	} else if !os.IsNotExist(err) {
		return err
	}

	dir, _ := path.Split(p)
	if dir != "." {
		if err = n.mkdirAll(dir); err != nil {
			return err
		}
	}
	_, err = n.target.Mkdir(p, n.dmode)
	return err
}

func (n *nfsStore) Put(ctx context.Context, key string, in io.Reader, getters ...AttrGetter) (err error) {
	p, err := n.path(key)
	if err != nil {
		return err
	}
	if strings.HasSuffix(p, dirSuffix) {
		return n.mkdirAll(p)
	}
	var tmp string
	if PutInplace {
		tmp = p
	} else {
		name := path.Base(p)
		if len(name) > 200 {
			name = name[:200]
		}
		tmp = TmpFilePath(p, name)
		defer func() {
			if err != nil {
				_ = n.target.Remove(tmp)
			}
		}()
	}
	_, err = n.target.Create(tmp, n.fmode)
	if os.IsNotExist(err) {
		_ = n.mkdirAll(path.Dir(p))
		_, err = n.target.Create(tmp, n.fmode)
	}
	if os.IsExist(err) {
		_ = n.target.Remove(tmp)
		_, err = n.target.Create(tmp, n.fmode)
	}
	if err != nil {
		return errors.Wrapf(err, "create %s", tmp)
	}
	ff, err := n.target.Open(tmp)
	if err != nil {
		return err
	}

	buf := bufPool.Get().(*[]byte)
	defer bufPool.Put(buf)
	_, err = io.CopyBuffer(ff, in, *buf)
	if err != nil {
		_ = ff.Close()
		return err
	}
	err = ff.Close()
	if err != nil {
		return err
	}
	if !PutInplace {
		// overwrite dst
		err = n.target.Rename(tmp, p)
	}
	return err
}

func (n *nfsStore) Delete(ctx context.Context, key string, getters ...AttrGetter) error {
	path, err := n.path(key)
	if err != nil {
		return err
	}
	if path == "./" {
		return nil
	}
	fi, _, err := n.target.Lookup(path)
	if err != nil {
		if nfs.IsNotDirError(err) || os.IsNotExist(err) {
			return nil
		}
		return err
	}
	p := strings.TrimSuffix(path, "/")
	if fi.IsDir() {
		err = n.target.RmDir(p)
	} else {
		err = n.target.Remove(p)
	}
	if err != nil && os.IsNotExist(err) {
		err = nil
	}
	return err
}

func (n *nfsStore) fileInfo(key string, fi os.FileInfo) Object {
	owner, group := n.getOwnerGroup(fi)
	isSymlink := fi.Mode()&os.ModeSymlink != 0
	ff := &file{
		obj{key, fi.Size(), fi.ModTime(), fi.IsDir(), "", ""},
		owner,
		group,
		fi.Mode(),
		isSymlink,
	}
	if fi.IsDir() {
		if key != "" && !strings.HasSuffix(key, "/") {
			ff.key += "/"
		}
		ff.size = 0
	}
	return ff
}

func (n *nfsStore) readDirSorted(ctx context.Context, dir string, followLink bool) ([]*nfsEntry, error) {
	o, err := n.Head(ctx, strings.TrimSuffix(dir, "/"))
	if err != nil {
		return nil, err
	}
	dirname := o.Key()
	entries, err := n.target.ReadDirPlus(dirname)
	if err != nil {
		return nil, errors.Wrapf(err, "readdir %s", dirname)
	}
	nfsEntries := make([]*nfsEntry, 0, len(entries))
	for _, e := range entries {
		isSymlink := e.Attr.Attr.Type == nfs.NF3Lnk
		if e.IsDir() {
			nfsEntries = append(nfsEntries, &nfsEntry{e, e.Name() + dirSuffix, nil, false})
		} else if isSymlink && followLink {
			// follow symlink
			src, err := n.Readlink(path.Join(dirname, e.Name()))
			if err != nil {
				nfsEntries = append(nfsEntries, &nfsEntry{e, e.Name(), nil, true})
				logger.Errorf("readlink %s: %s", e.Name(), err)
				continue
			}
			srcPath := path.Clean(path.Join(dirname, src))
			fi, _, err := n.target.Lookup(srcPath)
			if err != nil {
				nfsEntries = append(nfsEntries, &nfsEntry{e, e.Name(), nil, true})
				logger.Warnf("follow link `%s`: lookup `%s`: %s", path.Join(dirname, e.Name()), srcPath, err)
				continue
			}
			name := e.Name()
			if fi.IsDir() {
				name = e.Name() + dirSuffix
			} else if !fi.Mode().IsRegular() {
				logger.Warnf("%s is not a regular file, ignore it", name)
				continue
			}
			nfsEntries = append(nfsEntries, &nfsEntry{e, name, fi, false})
		} else {
			if !isSymlink && !e.Mode().IsRegular() {
				logger.Warnf("%s is not a regular file, ignore it", e.Name())
				continue
			}
			nfsEntries = append(nfsEntries, &nfsEntry{e, e.Name(), nil, isSymlink})
		}
	}
	sort.Slice(nfsEntries, func(i, j int) bool { return nfsEntries[i].Name() < nfsEntries[j].Name() })
	return nfsEntries, err
}

func (n *nfsStore) List(ctx context.Context, prefix, marker, token, delimiter string, limit int64, followLink bool) ([]Object, bool, string, error) {
	if delimiter != "/" {
		return nil, false, "", notSupported
	}
	if err := CheckKey(prefix); err != nil {
		return nil, false, "", err
	}
	dir := prefix
	var objs []Object
	if dir != "" && !strings.HasSuffix(dir, dirSuffix) {
		dir = path.Dir(dir)
		if !strings.HasSuffix(dir, dirSuffix) {
			dir += dirSuffix
		}
	} else if marker == "" || marker < prefix {
		obj, err := n.Head(ctx, dir)
		if err != nil {
			if os.IsNotExist(err) {
				return nil, false, "", nil
			}
			return nil, false, "", err
		}
		objs = append(objs, obj)
		if len(objs) == int(limit) {
			return generateListResult(objs, limit)
		}
	}
	entries, err := n.readDirSorted(ctx, dir, followLink)
	if err != nil {
		if os.IsPermission(err) || errors.Is(err, nfs.NFS3Error(nfs.NFS3ErrAcces)) {
			logger.Warnf("skip %s: %s", dir, err)
			return nil, false, "", nil
		}
		if os.IsNotExist(err) {
			return nil, false, "", nil
		}
		return nil, false, "", err
	}
	for _, e := range entries {
		p := path.Join(dir, e.Name())
		if e.IsDir() && !e.isSymlink {
			p = p + "/"
		}
		if !strings.HasPrefix(p, prefix) || (marker != "" && p <= marker) {
			continue
		}
		f := toFile(p, e, e.isSymlink, n.getOwnerGroup)
		objs = append(objs, f)
		if len(objs) == int(limit) {
			break
		}
	}
	return generateListResult(objs, limit)
}

func (n *nfsStore) setAttr(path string, attrSet func(attr *nfs.Fattr) nfs.Sattr3) error {
	p, err := n.path(path)
	if err != nil {
		return err
	}
	fi, fh, err := n.target.Lookup(p)
	if err != nil {
		return err
	}
	fattr := fi.(*nfs.Fattr)
	_, err = n.target.SetAttr(fh, attrSet(fattr))
	return err
}

func (n *nfsStore) Chtimes(path string, mtime time.Time) error {
	return n.setAttr(path, func(attr *nfs.Fattr) nfs.Sattr3 {
		return nfs.Sattr3{
			Mtime: nfs.SetTime{
				SetIt: nfs.SetToClientTime,
				Time: nfs.NFS3Time{
					Seconds:  uint32(mtime.Unix()),
					Nseconds: uint32(mtime.Nanosecond()),
				},
			},
		}
	})
}

func (n *nfsStore) Chmod(path string, mode os.FileMode) error {
	return n.setAttr(path, func(attr *nfs.Fattr) nfs.Sattr3 {
		return nfs.Sattr3{
			Mode: nfs.SetMode{
				SetIt: true,
				Mode:  uint32(mode),
			},
		}
	})
}

func (n *nfsStore) Chown(path string, owner, group string) error {
	uid := utils.LookupUser(owner)
	gid := utils.LookupGroup(group)
	if uid == -1 || gid == -1 {
		return fmt.Errorf("user(%s):group(%s) not found", owner, group)
	}
	return n.setAttr(path, func(attr *nfs.Fattr) nfs.Sattr3 {
		return nfs.Sattr3{
			UID: nfs.SetUID{
				SetIt: true,
				UID:   uint32(uid),
			},
			GID: nfs.SetUID{
				SetIt: true,
				UID:   uint32(gid),
			},
		}
	})
}

func (n *nfsStore) Symlink(oldName, newName string) error {
	newName = strings.TrimRight(newName, "/")
	p, err := n.path(newName)
	if err != nil {
		return err
	}
	dir := path.Dir(p)
	if _, _, err := n.target.Lookup(dir); err != nil && os.IsNotExist(err) {
		if _, err := n.target.Mkdir(dir, n.dmode); err != nil && !os.IsExist(err) {
			return errors.Wrapf(err, "mkdir %s", dir)
		}
	} else if err != nil && !os.IsNotExist(err) {
		return err
	}
	if oldName == "" {
		oldName = "./"
	}
	return n.target.Symlink(oldName, p)
}

func (n *nfsStore) Readlink(name string) (string, error) {
	p, err := n.path(name)
	if err != nil {
		return "", err
	}
	f, err := n.target.Open(p)
	if err != nil {
		return "", errors.Wrapf(err, "open %s", name)
	}
	return f.Readlink()
}

func (n *nfsStore) ListAll(ctx context.Context, prefix, marker string, followLink bool) (<-chan Object, error) {
	return nil, notSupported
}

func (n *nfsStore) findOwnerGroup(attr *nfs.Fattr) (string, string) {
	return utils.UserName(int(attr.UID)), utils.GroupName(int(attr.GID))
}

func (n *nfsStore) getOwnerGroup(info os.FileInfo) (string, string) {
	if st, match := info.(*nfs.Fattr); match {
		return n.findOwnerGroup(st)
	}
	if st, match := info.Sys().(*nfs.Fattr); match {
		return n.findOwnerGroup(st)
	}
	return "", ""
}

func newNFSStore(addr, username, pass, token string) (ObjectStorage, error) {
	if username == "" {
		u, err := user.Current()
		if err != nil {
			return nil, fmt.Errorf("current user: %s", err)
		}
		username = u.Username
	}
	b := strings.Split(addr, ":")
	if len(b) != 2 {
		return nil, fmt.Errorf("invalid NFS address %s", addr)
	}
	host := b[0]
	path := b[1]
	mount, err := nfs.DialMount(host, time.Second*3)
	if err != nil {
		return nil, fmt.Errorf("unable to dial MOUNT service %s: %v", addr, err)
	}
	auth := rpc.NewAuthUnix(username, uint32(utils.GetCurrentUID()), uint32(utils.GetCurrentGID()))
	target, err := mount.Mount(path, auth.Auth())
	if err != nil {
		return nil, fmt.Errorf("unable to mount %s: %v", addr, err)
	}
	target.Config.DirCount = 1 << 17
	// Readdir returns up to 1M at a time, even if MaxCount is set larger
	target.Config.MaxCount = 1 << 20
	umask := utils.GetUmask()
	return &nfsStore{
		username: username,
		host:     host,
		root:     path,
		fmode:    os.FileMode(0666 &^ umask),
		dmode:    os.FileMode(0777 &^ umask),
		target:   target}, nil
}

func init() {
	Register("nfs", newNFSStore)
}
