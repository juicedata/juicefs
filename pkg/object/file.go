/*
 * JuiceFS, Copyright 2018 Juicedata, Inc.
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
	"io/fs"
	"math/rand"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"

	"github.com/juicedata/juicefs/pkg/utils"
)

const (
	dirSuffix = "/"
)

var TryCFR bool // try copy_file_range
var PutInplace bool

type onlyWriter struct {
	io.Writer
}

// CheckKey returns an error wrapping utils.ErrUnsafeKey if key could escape the root of a storage that maps keys to paths.
func CheckKey(key string) error {
	if strings.IndexByte(key, 0) >= 0 {
		return fmt.Errorf("%w: %q", utils.ErrUnsafeKey, key)
	}
	if !strings.Contains(key, "..") {
		return nil
	}
	for _, e := range strings.FieldsFunc(key, func(r rune) bool { return r == '/' || runtime.GOOS == "windows" && r == '\\' }) {
		if e == ".." {
			return fmt.Errorf("%w: %q", utils.ErrUnsafeKey, key)
		}
	}
	return nil
}

func TmpFilePath(parent, name string) string {
	return filepath.Join(filepath.Dir(parent), ".jfs."+name+".tmp."+strconv.Itoa(rand.Int()))
}

type filestore struct {
	DefaultObjectStorage
	root string
}

func (d *filestore) Symlink(oldName, newName string) error {
	p, err := d.path(newName)
	if err != nil {
		return err
	}
	if _, err := os.Stat(filepath.Dir(p)); err != nil && os.IsNotExist(err) {
		if err := os.MkdirAll(filepath.Dir(p), os.FileMode(0777)); err != nil {
			return err
		}
	} else if err != nil && !os.IsNotExist(err) {
		return err
	}
	return os.Symlink(oldName, p)
}

func (d *filestore) Readlink(name string) (string, error) {
	p, err := d.path(name)
	if err != nil {
		return "", err
	}
	return os.Readlink(p)
}

func (d *filestore) String() string {
	if runtime.GOOS == "windows" {
		return "file:///" + d.root
	}
	return "file://" + d.root
}

func (d *filestore) path(key string) (string, error) {
	if err := CheckKey(key); err != nil {
		return "", err
	}
	if strings.HasSuffix(d.root, dirSuffix) {
		return filepath.Join(d.root, key), nil
	}
	return filepath.Clean(d.root + key), nil
}

func (d *filestore) Head(ctx context.Context, key string) (Object, error) {
	p, err := d.path(key)
	if err != nil {
		return nil, err
	}
	fi, err := os.Lstat(p)
	if err != nil {
		return nil, err
	}
	isSymlink := fi.Mode()&os.ModeSymlink != 0
	if isSymlink {
		fi, err = os.Stat(p)
		if err != nil {
			return nil, err
		}
	}
	return toFile(key, fi, isSymlink, getOwnerGroup), nil
}

// listedPathPrefix is the storage root as it appears in paths built from
// directory entries. A root without a trailing slash is a filename prefix.
func (d *filestore) listedPathPrefix() string {
	if !strings.HasSuffix(d.root, dirSuffix) {
		return filepath.ToSlash(d.root)
	}
	root := filepath.ToSlash(filepath.Clean(d.root))
	if root == "." {
		return ""
	}
	return strings.TrimSuffix(root, dirSuffix) + dirSuffix
}

// Lookup stats key itself. It does not read or sort the parent directory.
func (d *filestore) Lookup(_ context.Context, key string, follow bool) (Object, error) {
	p, err := d.path(key)
	if err != nil {
		return nil, err
	}
	// List builds keys from directory entries. A path cleaned by d.path
	// can name the same file without ever appearing under that spelling.
	requestedPath := strings.TrimSuffix(d.listedPathPrefix()+key, dirSuffix)
	if key != "" && (requestedPath == "." || requestedPath != strings.TrimSuffix(filepath.ToSlash(p), dirSuffix)) {
		return nil, os.ErrNotExist
	}
	if !follow {
		// Lstat only preserves the final link. Check each directory below
		// the configured root (or its parent for a filename prefix) first.
		dir := filepath.Dir(d.root)
		rel, err := filepath.Rel(dir, p)
		if err != nil {
			return nil, err
		}
		parts := strings.Split(filepath.ToSlash(rel), "/")
		for _, part := range parts[:len(parts)-1] {
			dir = filepath.Join(dir, part)
			info, err := os.Lstat(dir)
			if err != nil {
				return nil, err
			}
			if info.Mode()&os.ModeSymlink != 0 {
				return nil, os.ErrNotExist
			}
		}
	}
	fi, err := os.Lstat(p)
	if err != nil {
		return nil, err
	}
	isSymlink := fi.Mode()&os.ModeSymlink != 0
	if isSymlink && follow {
		target, statErr := os.Stat(p)
		if statErr != nil {
			return toFile(key, fi, true, getOwnerGroup), nil
		}
		if target.IsDir() && !strings.HasSuffix(key, dirSuffix) {
			key += dirSuffix
		}
		return toFile(key, target, false, getOwnerGroup), nil
	}
	if fi.IsDir() && !strings.HasSuffix(key, dirSuffix) {
		key += dirSuffix
	}
	return toFile(key, fi, isSymlink, getOwnerGroup), nil
}

func toFile(key string, fi fs.FileInfo, isSymlink bool, ownerGetter func(fs.FileInfo) (string, string)) *file {
	size := fi.Size()
	if fi.IsDir() {
		size = 0
	}
	owner, group := ownerGetter(fi)
	return &file{
		obj{
			key,
			size,
			fi.ModTime(),
			fi.IsDir(),
			"",
			"",
		},
		owner,
		group,
		fi.Mode(),
		isSymlink,
	}
}

type SectionReaderCloser struct {
	*io.SectionReader
	io.Closer
}

func (d *filestore) Get(ctx context.Context, key string, off, limit int64, getters ...AttrGetter) (io.ReadCloser, error) {
	p, err := d.path(key)
	if err != nil {
		return nil, err
	}

	f, err := os.Open(p)
	if err != nil {
		return nil, err
	}

	finfo, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, err
	}
	if finfo.IsDir() || off >= finfo.Size() {
		_ = f.Close()
		return io.NopCloser(bytes.NewBuffer([]byte{})), nil
	}

	if limit > 0 {
		return &SectionReaderCloser{
			SectionReader: io.NewSectionReader(f, off, limit),
			Closer:        f,
		}, nil
	}
	return f, nil
}

func (d *filestore) Put(ctx context.Context, key string, in io.Reader, getters ...AttrGetter) (err error) {
	p, err := d.path(key)
	if err != nil {
		return err
	}

	if strings.HasSuffix(key, dirSuffix) || key == "" && strings.HasSuffix(d.root, dirSuffix) {
		return os.MkdirAll(p, os.FileMode(0777))
	}

	var tmp string
	if PutInplace {
		tmp = p
	} else {
		name := filepath.Base(p)
		if len(name) > 200 {
			name = name[:200]
		}
		tmp = TmpFilePath(p, name)
		defer func() {
			if err != nil {
				if e := os.Remove(tmp); e != nil && !os.IsNotExist(e) {
					logger.Warnf("delete %s: %s", tmp, e)
				}
			}
		}()
	}
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0666)
	if err != nil && os.IsNotExist(err) {
		if err := os.MkdirAll(filepath.Dir(p), os.FileMode(0777)); err != nil {
			return err
		}
		f, err = os.OpenFile(tmp, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0666)
	}
	if err != nil {
		return err
	}

	if TryCFR {
		_, err = io.Copy(f, in)
	} else {
		buf := bufPool.Get().(*[]byte)
		defer bufPool.Put(buf)
		_, err = io.CopyBuffer(onlyWriter{f}, in, *buf)
	}
	if err != nil {
		_ = f.Close()
		return err
	}
	err = f.Close()
	if err != nil {
		return err
	}
	if !PutInplace {
		err = os.Rename(tmp, p)
	}
	return err
}

func (d *filestore) Copy(ctx context.Context, dst, src string) error {
	r, err := d.Get(ctx, src, 0, -1)
	if err != nil {
		return err
	}
	defer r.Close()
	return d.Put(ctx, dst, r)
}

func (d *filestore) Delete(ctx context.Context, key string, getters ...AttrGetter) error {
	p, err := d.path(key)
	if err != nil {
		return err
	}
	err = os.Remove(p)
	if err != nil && os.IsNotExist(err) {
		err = nil
	}
	return err
}

type mEntry struct {
	os.FileInfo
	name      string
	fi        os.FileInfo
	isSymlink bool
}

func (m *mEntry) Name() string {
	return m.name
}

func (m *mEntry) Info() os.FileInfo {
	if m.fi != nil {
		return m.fi
	}
	return m.FileInfo
}

func (m *mEntry) IsDir() bool {
	if m.fi != nil {
		return m.fi.IsDir()
	}
	return m.FileInfo.IsDir()
}

// readDirSorted reads the directory named by dir and returns
// a sorted list of directory entries.
func readDirSorted(dir string, followLink bool) ([]*mEntry, error) {
	f, err := os.Open(dir)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	entries, err := f.Readdir(-1)
	if err != nil {
		return nil, err
	}

	mEntries := make([]*mEntry, 0, len(entries))
	for _, e := range entries {
		isSymlink := e.Mode()&os.ModeSymlink != 0
		if e.IsDir() {
			mEntries = append(mEntries, &mEntry{e, e.Name() + dirSuffix, nil, false})
		} else if isSymlink && followLink {
			fi, err := os.Stat(filepath.Join(dir, e.Name()))
			if err != nil {
				mEntries = append(mEntries, &mEntry{e, e.Name(), nil, true})
				continue
			}
			name := e.Name()
			if fi.IsDir() {
				name = e.Name() + dirSuffix
			} else if !fi.Mode().IsRegular() {
				logger.Warnf("%s is not a regular file, ignore it", name)
				continue
			}
			mEntries = append(mEntries, &mEntry{e, name, fi, false})
		} else {
			if !isSymlink && !e.Mode().IsRegular() {
				logger.Warnf("%s is not a regular file, ignore it", e.Name())
				continue
			}
			mEntries = append(mEntries, &mEntry{e, e.Name(), nil, isSymlink})
		}
	}
	sort.Slice(mEntries, func(i, j int) bool { return mEntries[i].Name() < mEntries[j].Name() })
	return mEntries, err
}

func (d *filestore) List(ctx context.Context, prefix, marker, token, delimiter string, limit int64, followLink bool) ([]Object, bool, string, error) {
	if delimiter != "/" {
		return nil, false, "", notSupported
	}
	if err := CheckKey(prefix); err != nil {
		return nil, false, "", err
	}
	var dir string = d.root + prefix
	var objs []Object
	if !strings.HasSuffix(dir, dirSuffix) {
		dir = filepath.ToSlash(filepath.Dir(dir))
		if !strings.HasSuffix(dir, dirSuffix) {
			dir += dirSuffix
		}
	} else if marker == "" || marker < prefix {
		obj, err := d.Head(ctx, prefix)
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
	entries, err := readDirSorted(dir, followLink)
	if err != nil {
		if os.IsNotExist(err) {
			logger.Debugf("skip %s: %s", dir, err)
			return nil, false, "", nil
		}
		return nil, false, "", err
	}
	root := d.listedPathPrefix()
	for _, e := range entries {
		p := filepath.ToSlash(filepath.Join(dir, e.Name()))
		if e.IsDir() {
			p = p + "/"
		}
		key, ok := strings.CutPrefix(p, root)
		if !ok {
			continue
		}
		if !strings.HasPrefix(key, prefix) || (marker != "" && key <= marker) {
			continue
		}
		info := e.Info()
		f := toFile(key, info, e.isSymlink, getOwnerGroup)
		objs = append(objs, f)
		if len(objs) == int(limit) {
			break
		}
	}
	return generateListResult(objs, limit)
}

func (d *filestore) Chmod(key string, mode os.FileMode) error {
	p, err := d.path(key)
	if err != nil {
		return err
	}
	return os.Chmod(p, mode)
}

func (d *filestore) Chown(key string, owner, group string) error {
	p, err := d.path(key)
	if err != nil {
		return err
	}
	uid := utils.LookupUser(owner)
	gid := utils.LookupGroup(group)
	if uid == -1 || gid == -1 {
		return fmt.Errorf("user(%s):group(%s) not found", owner, group)
	}
	return os.Lchown(p, uid, gid)
}

func newDisk(root, accesskey, secretkey, token string) (ObjectStorage, error) {
	// For Windows, the path looks like /C:/a/b/c/
	if runtime.GOOS == "windows" {
		root = strings.TrimPrefix(root, "/")
	}
	return &filestore{root: root}, nil
}

func init() {
	Register("file", newDisk)
}
