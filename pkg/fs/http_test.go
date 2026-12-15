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

package fs

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"net/http"
	"net/http/httptest"
	_ "net/http/pprof"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/juicedata/juicefs/pkg/chunk"
	"github.com/juicedata/juicefs/pkg/meta"
	"github.com/juicedata/juicefs/pkg/object"
	"github.com/juicedata/juicefs/pkg/utils"
	"github.com/juicedata/juicefs/pkg/vfs"
	"golang.org/x/net/webdav"
)

// countingReader tracks file readers that are opened but not yet closed.
type countingReader struct {
	vfs.DataReader
	opened, open atomic.Int64
}

func (r *countingReader) Open(inode meta.Ino, length uint64) vfs.FileReader {
	r.opened.Add(1)
	r.open.Add(1)
	return &countingFileReader{r.DataReader.Open(inode, length), r}
}

type countingFileReader struct {
	vfs.FileReader
	r *countingReader
}

func (f *countingFileReader) Close(ctx meta.Context) {
	f.r.open.Add(-1)
	f.FileReader.Close(ctx)
}

func TestWebdav(t *testing.T) {
	jfs := createTestFS(t)
	webdavFS := &webdavFS{meta.NewContext(uint32(os.Getpid()), uint32(os.Getuid()), []uint32{uint32(os.Getgid())}), jfs, uint16(utils.GetUmask()), WebdavConfig{EnableProppatch: true}}
	ctx := context.Background()
	_, err := webdavFS.Stat(ctx, "/")
	if err != nil {
		t.Fatalf("webdavFS stat failed: %s", err)
	}
	aFile, err := webdavFS.OpenFile(ctx, "/a", os.O_CREATE, 0644)
	if err != nil {
		t.Fatalf("webdavFS create failed: %s", err)
	}
	_, err = webdavFS.OpenFile(ctx, "/b/", os.O_CREATE, 0644)
	if err != nil {
		t.Fatalf("webdavFS create failed: %s", err)
	}
	aInfo, err := aFile.Stat()
	if err != nil || aInfo.Name() != "a" || aInfo.Mode().Perm() != fs.FileMode(0644) {
		t.Fatalf("webdavFS stat failed: %s", err)
	}
	if n, err := aFile.Write([]byte("world")); err != nil || n != 5 {
		t.Fatalf("webdavFS write 5 bytes: %d %s", n, err)
	}
	if n, err := aFile.Seek(-3, io.SeekEnd); err != nil || n != 2 {
		t.Fatalf("webdavFS seek 3 bytes before end: %d %s", n, err)
	}
	buf := make([]byte, 100)
	if n, err := aFile.Read(buf); err != nil || n != 3 || string(buf[:n]) != "rld" {
		t.Fatalf("webdavFS read(): %d %s %s", n, err, string(buf[:n]))
	}

	if err = webdavFS.Mkdir(ctx, "/d1", 0755); err != nil {
		t.Fatalf("webdavFS mkdir failed: %s", err)
	}
	if d1Info, err := webdavFS.Stat(ctx, "/d1"); err != nil || d1Info.Name() != "d1" || d1Info.Mode().Perm() != fs.FileMode(0755) {
		t.Fatalf("webdavFS stat failed: %s", err)
	}
	if webdavFS.Rename(ctx, "/d1", "/d2") != nil {
		t.Fatalf("webdavFS rename failed: %s", err)
	}
	if stat, err := webdavFS.Stat(ctx, "/d2"); err != nil || !stat.IsDir() {
		t.Fatalf("webdavFS rename failed: %s", err)
	}
	for _, name := range []string{"/d2/a", "/d2/b", "/d2/c", "/d2/d"} {
		if _, err := webdavFS.OpenFile(ctx, name, os.O_CREATE, 0644); err != nil {
			t.Fatalf("webdavFS create failed: %s", err)
		}
	}
	if webdavFS.RemoveAll(ctx, "/d2") != nil {
		t.Fatalf("webdavFS removeAll failed: %s", err)
	}
	missingInfo, err := webdavFS.Stat(ctx, "/d2")
	if err != os.ErrNotExist {
		t.Fatalf("webdavFS removeAll failed: %s", err)
	}
	if missingInfo != nil {
		t.Fatalf("webdavFS stat returned non-nil info for missing path: %#v", missingInfo)
	}
	if err = aFile.Close(); err != nil {
		t.Fatalf("webdavFS close file failed: %s", err)
	}
}

func TestWebdavPermissions(t *testing.T) {
	jfs := createTestFS(t)
	owner := meta.NewContext(1, 2000, []uint32{2000})
	user := meta.NewContext(1, 1000, []uint32{1000})
	dav := &webdavFS{ctx: user, fs: jfs}

	for _, tc := range []struct {
		name string
		mode uint16
		flag int
		want error
	}{
		{"private", 0600, os.O_RDONLY, syscall.EACCES},
		{"readable", 0644, os.O_RDONLY, nil},
		{"write-only-read", 0622, os.O_RDONLY, syscall.EACCES},
		{"write-only-write", 0622, os.O_WRONLY, nil},
		{"read-only-write", 0644, os.O_WRONLY, syscall.EACCES},
		{"read-only-readwrite", 0644, os.O_RDWR, syscall.EACCES},
		{"readwrite", 0666, os.O_RDWR, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			name := "/" + tc.name
			f, err := jfs.Create(owner, name, tc.mode, 0)
			if err != 0 {
				t.Fatal(err)
			}
			if err := f.Close(owner); err != 0 {
				t.Fatal(err)
			}

			file, openErr := dav.OpenFile(context.Background(), name, tc.flag, 0)
			if openErr == nil {
				if err := file.Close(); err != nil {
					t.Fatal(err)
				}
			}
			if !errors.Is(openErr, tc.want) {
				t.Fatalf("OpenFile(%s, %d): got %v, want %v", name, tc.flag, openErr, tc.want)
			}
		})
	}

	t.Run("supplementary-group", func(t *testing.T) {
		name := "/group-readable"
		f, err := jfs.Create(owner, name, 0640, 0)
		if err != 0 {
			t.Fatal(err)
		}
		if err := f.Chown(meta.Background(), 2000, 2000); err != 0 {
			t.Fatal(err)
		}
		if err := f.Close(owner); err != 0 {
			t.Fatal(err)
		}
		if _, openErr := dav.OpenFile(context.Background(), name, os.O_RDONLY, 0); !errors.Is(openErr, syscall.EACCES) {
			t.Fatalf("OpenFile without supplementary group: got %v, want EACCES", openErr)
		}
		davSup := &webdavFS{ctx: meta.NewContext(1, 1000, []uint32{1000, 2000}), fs: jfs}
		file, openErr := davSup.OpenFile(context.Background(), name, os.O_RDONLY, 0)
		if openErr != nil {
			t.Fatalf("OpenFile with supplementary group: got %v, want nil", openErr)
		}
		if err := file.Close(); err != nil {
			t.Fatal(err)
		}

		handler := newWebdavHandler(jfs, WebdavConfig{})
		h, _ := handler.(*http.ServeMux).Handler(httptest.NewRequest(http.MethodGet, "/", nil))
		hfs := h.(*indexHandler).Handler.FileSystem.(*webdavFS)
		gids := hfs.ctx.Gids()
		primaryGID := uint32(utils.GetCurrentGID())
		if len(gids) == 0 || gids[0] != primaryGID {
			t.Fatalf("newWebdavHandler primary gid: got %v, want %d first", gids, primaryGID)
		}
		groups, gerr := os.Getgroups()
		if gerr != nil {
			return
		}
		var supGID uint32
		var hasSup bool
		for _, g := range groups {
			gid := uint32(g)
			if !slices.Contains(gids, gid) {
				t.Fatalf("newWebdavHandler gids %v missing supplementary group %d", gids, gid)
			}
			if !hasSup && gid != primaryGID {
				supGID = gid
				hasSup = true
			}
		}
		if hasSup && utils.GetCurrentUID() != 0 {
			otherUID := uint32(utils.GetCurrentUID()) + 1
			if otherUID == 0 {
				otherUID = 1
			}
			other := meta.NewContext(1, otherUID, []uint32{supGID})
			sf, errno := jfs.Create(other, "/sup-get", 0640, 0)
			if errno != 0 {
				t.Fatal(errno)
			}
			if errno := sf.Chown(meta.Background(), otherUID, supGID); errno != 0 {
				t.Fatal(errno)
			}
			if _, errno := sf.Write(other, []byte("ok")); errno != 0 {
				t.Fatal(errno)
			}
			if errno := sf.Close(other); errno != 0 {
				t.Fatal(errno)
			}
			ts := httptest.NewServer(handler)
			defer ts.Close()
			resp, err := http.Get(ts.URL + "/sup-get")
			if err != nil {
				t.Fatal(err)
			}
			body, _ := io.ReadAll(resp.Body)
			_ = resp.Body.Close()
			if resp.StatusCode != http.StatusOK || string(body) != "ok" {
				t.Fatalf("GET /sup-get: status=%d body=%q, want 200 \"ok\"", resp.StatusCode, string(body))
			}
		}
	})

	t.Run("http-unreadable-file", func(t *testing.T) {
		if err := jfs.Mkdir(owner, "/listing", 0755, 0); err != 0 {
			t.Fatal(err)
		}
		f, err := jfs.Create(owner, "/listing/secret", 0600, 0)
		if err != 0 {
			t.Fatal(err)
		}
		if _, err := f.Write(owner, []byte("secret-data")); err != 0 {
			t.Fatal(err)
		}
		if err := f.Close(owner); err != 0 {
			t.Fatal(err)
		}
		ts := httptest.NewServer(&indexHandler{Handler: &webdav.Handler{FileSystem: dav, LockSystem: webdav.NewMemLS()}})
		defer ts.Close()
		do := func(method, path string, header map[string]string) (int, string) {
			req, err := http.NewRequest(method, ts.URL+path, nil)
			if err != nil {
				t.Fatal(err)
			}
			for k, v := range header {
				req.Header.Set(k, v)
			}
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			body, _ := io.ReadAll(resp.Body)
			_ = resp.Body.Close()
			return resp.StatusCode, string(body)
		}

		cr := &countingReader{DataReader: jfs.reader}
		jfs.reader = cr
		defer func() { jfs.reader = cr.DataReader }()

		// Listing needs no read permission on the files, like ls(1).
		for _, tc := range []struct{ path, depth string }{{"/listing", "1"}, {"/listing/secret", "0"}} {
			code, body := do("PROPFIND", tc.path, map[string]string{"Depth": tc.depth})
			if code != http.StatusMultiStatus || !strings.Contains(body, "/listing/secret") {
				t.Fatalf("PROPFIND %s: status=%d, want 207 listing /listing/secret: %s", tc.path, code, body)
			}
		}
		// Sniffing the content type of an extensionless file must not leak readers.
		if cr.opened.Load() == 0 {
			t.Fatal("PROPFIND did not read /listing/secret to sniff its content type")
		}
		for deadline := time.Now().Add(5 * time.Second); cr.open.Load() != 0; time.Sleep(100 * time.Millisecond) {
			if time.Now().After(deadline) {
				t.Fatalf("PROPFIND leaked %d of %d readers", cr.open.Load(), cr.opened.Load())
			}
		}
		// Reading the content still does.
		if code, body := do("GET", "/listing/secret", nil); code == http.StatusOK || strings.Contains(body, "secret-data") {
			t.Fatalf("GET /listing/secret: status=%d body=%q, want denied", code, body)
		}
		if code, _ := do("COPY", "/listing/secret", map[string]string{"Destination": ts.URL + "/copied-secret"}); code < 300 {
			t.Fatalf("COPY /listing/secret: status=%d, want denied", code)
		}
		if _, err := jfs.Stat(owner, "/copied-secret"); err != syscall.ENOENT {
			t.Fatalf("COPY created /copied-secret: stat=%s", err)
		}
	})
}

func TestWebdavNoPprofExposure(t *testing.T) {
	jfs := createTestFS(t)
	config := WebdavConfig{Username: "user", Password: "pass"}
	handler := newWebdavHandler(jfs, config)
	ts := httptest.NewServer(handler)
	defer ts.Close()

	for _, path := range []string{"/", "/debug/pprof/", "/debug/pprof/cmdline", "/metrics"} {
		resp, err := http.Get(ts.URL + path)
		if err != nil {
			t.Fatalf("GET %s: %s", path, err)
		}
		body, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		// Without credentials every path must be rejected by Basic Auth,
		// proving pprof/metrics are not served on a separate unauthenticated route.
		if resp.StatusCode != http.StatusUnauthorized {
			t.Fatalf("GET %s: expected 401, got %d", path, resp.StatusCode)
		}
		// The process command line (leaked by /debug/pprof/cmdline) must never appear.
		if strings.Contains(string(body), os.Args[0]) {
			t.Fatalf("GET %s: response leaked process command line", path)
		}
	}
}

func TestWebdavDirPermissions(t *testing.T) {
	jfs := createTestFS(t)
	owner := meta.NewContext(1, 2000, []uint32{2000})
	user := meta.NewContext(1, 1000, []uint32{1000})
	dav := &webdavFS{ctx: user, fs: jfs}
	handler := &indexHandler{
		Handler: &webdav.Handler{
			FileSystem: dav,
			LockSystem: webdav.NewMemLS(),
		},
	}
	ts := httptest.NewServer(handler)
	defer ts.Close()

	makeDirWithFile := func(dir string, dirMode uint16, child string) {
		t.Helper()
		if err := jfs.Mkdir(owner, dir, 0755, 0); err != 0 {
			t.Fatalf("mkdir %s: %s", dir, err)
		}
		f, err := jfs.Create(owner, dir+"/"+child, 0644, 0)
		if err != 0 {
			t.Fatalf("create %s/%s: %s", dir, child, err)
		}
		if _, err := f.Write(owner, []byte("secret")); err != 0 {
			t.Fatalf("write %s/%s: %s", dir, child, err)
		}
		if err := f.Close(owner); err != 0 {
			t.Fatalf("close %s/%s: %s", dir, child, err)
		}
		d, err := jfs.Open(owner, dir, 0)
		if err != 0 {
			t.Fatalf("open %s: %s", dir, err)
		}
		if err := d.Chmod(owner, dirMode); err != 0 {
			t.Fatalf("chmod %s: %s", dir, err)
		}
		_ = d.Close(owner)
	}

	makeDirWithFile("/private-dir", 0700, "hidden")
	makeDirWithFile("/exec-only", 0711, "pub")
	makeDirWithFile("/no-search", 0744, "unsearchable")
	makeDirWithFile("/readable-dir", 0755, "visible")
	makeDirWithFile("/writable-dir", 0777, "open")

	for _, tc := range []struct {
		name string
		dir  string
		flag int
		want error
	}{
		{"private-read", "/private-dir", os.O_RDONLY, nil},
		{"exec-only-read", "/exec-only", os.O_RDONLY, nil},
		{"no-search-read", "/no-search", os.O_RDONLY, nil},
		{"readable-read", "/readable-dir", os.O_RDONLY, nil},
		{"readable-rdwr", "/readable-dir", os.O_RDWR, syscall.EACCES},
		{"writable-rdwr", "/writable-dir", os.O_RDWR, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, err := dav.OpenFile(context.Background(), tc.dir, tc.flag, 0)
			if err == nil {
				_ = f.Close()
			}
			if !errors.Is(err, tc.want) {
				t.Fatalf("OpenFile(%s, %d): got %v, want %v", tc.dir, tc.flag, err, tc.want)
			}
		})
	}

	// Verify Readdir itself enforces user context permissions (not meta.Background).
	t.Run("readdir-after-chmod", func(t *testing.T) {
		makeDirWithFile("/revoked-dir", 0755, "secret")
		f, err := dav.OpenFile(context.Background(), "/revoked-dir", os.O_RDONLY, 0)
		if err != nil {
			t.Fatalf("OpenFile /revoked-dir: %v", err)
		}
		defer f.Close()
		d, errno := jfs.Open(owner, "/revoked-dir", 0)
		if errno != 0 {
			t.Fatal(errno)
		}
		if errno := d.Chmod(owner, 0711); errno != 0 {
			t.Fatal(errno)
		}
		_ = d.Close(owner)
		if entries, err := f.Readdir(0); !errors.Is(err, syscall.EACCES) {
			t.Fatalf("Readdir on 0711 dir: got entries=%d err=%v, want EACCES", len(entries), err)
		}
	})

	// Non-readable directories must still be listed in their parent.
	t.Run("http-list-parent", func(t *testing.T) {
		resp, err := http.Get(ts.URL + "/")
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		for _, dir := range []string{"private-dir", "exec-only", "no-search"} {
			if !strings.Contains(string(body), dir) {
				t.Fatalf("GET / does not list %q: %s", dir, string(body))
			}
		}
	})

	// Verify HTTP GET (PROPFIND) and COPY do not enumerate or copy non-readable directories.
	for _, tc := range []struct {
		dir   string
		child string
		dst   string
	}{
		{"/private-dir", "hidden", "/copied-private"},
		{"/exec-only", "pub", "/copied-exec"},
		{"/no-search", "unsearchable", "/copied-no-search"},
	} {
		t.Run("http"+tc.dir, func(t *testing.T) {
			resp, err := http.Get(ts.URL + tc.dir)
			if err != nil {
				t.Fatal(err)
			}
			body, _ := io.ReadAll(resp.Body)
			_ = resp.Body.Close()
			if strings.Contains(string(body), tc.child) {
				t.Fatalf("GET %s leaked child %q in body: %s", tc.dir, tc.child, string(body))
			}

			req, err := http.NewRequest("COPY", ts.URL+tc.dir, nil)
			if err != nil {
				t.Fatal(err)
			}
			req.Header.Set("Destination", ts.URL+tc.dst)
			resp, err = http.DefaultClient.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			_ = resp.Body.Close()
			if resp.StatusCode >= 200 && resp.StatusCode < 300 {
				t.Fatalf("COPY %s -> %s unexpectedly succeeded with %d", tc.dir, tc.dst, resp.StatusCode)
			}
			if _, errno := jfs.Stat(user, tc.dst+"/"+tc.child); errno != syscall.ENOENT {
				t.Fatalf("COPY %s copied %s despite EACCES (stat=%s)", tc.dir, tc.child, errno)
			}
		})
	}
}

func TestWebdavTrashBlocked(t *testing.T) {
	m := meta.NewClient("memkv://", nil)
	format := &meta.Format{
		Name:      "test-webdav-trash",
		BlockSize: 4096,
		Capacity:  1 << 30,
		TrashDays: 1,
		DirStats:  true,
	}
	if err := m.Init(format, true); err != nil {
		t.Fatalf("init meta: %s", err)
	}
	conf := vfs.Config{
		Meta: meta.DefaultConf(),
		Chunk: &chunk.Config{
			BlockSize:   format.BlockSize << 10,
			MaxUpload:   1,
			MaxDownload: 200,
			BufferSize:  100 << 20,
		},
		DirEntryTimeout: time.Millisecond * 100,
		EntryTimeout:    time.Millisecond * 100,
		AttrTimeout:     time.Millisecond * 100,
		AccessLog:       filepath.Join(t.TempDir(), "juicefs.access.log"),
	}
	objStore, err := object.CreateStorage("mem", "", "", "", "")
	if err != nil {
		t.Fatal(err)
	}
	store := chunk.NewCachedStore(objStore, *conf.Chunk, nil)
	jfs, err := NewFileSystem(&conf, m, store, nil)
	if err != nil {
		t.Fatalf("initialize fs: %s", err)
	}
	defer func() { _ = jfs.Close() }()

	rootCtx := meta.NewContext(uint32(os.Getpid()), 0, []uint32{0})
	secret := "TOP-SECRET-WEBDAV-TRASH"
	f, eno := jfs.Create(rootCtx, "/secret.txt", 0644, 0)
	if eno != 0 {
		t.Fatalf("create /secret.txt: %s", eno)
	}
	if _, eno := f.Write(rootCtx, []byte(secret)); eno != 0 {
		t.Fatalf("write /secret.txt: %s", eno)
	}
	if eno := f.Close(rootCtx); eno != 0 {
		t.Fatalf("close /secret.txt: %s", eno)
	}
	if eno := jfs.Delete(rootCtx, "/secret.txt"); eno != 0 {
		t.Fatalf("delete /secret.txt: %s", eno)
	}

	// Confirm the deleted file exists in /.trash via direct filesystem access.
	trashDir, eno := jfs.Open(rootCtx, "/"+meta.TrashName, 0)
	if eno != 0 {
		t.Fatalf("open /%s: %s", meta.TrashName, eno)
	}
	subDirs, eno := trashDir.Readdir(rootCtx, 100)
	_ = trashDir.Close(rootCtx)
	if eno != 0 || len(subDirs) == 0 {
		t.Fatalf("expected trash subdir after delete, got entries=%d eno=%s", len(subDirs), eno)
	}
	trashSubDir := subDirs[0].Name()
	subHandle, eno := jfs.Open(rootCtx, path.Join("/", meta.TrashName, trashSubDir), 0)
	if eno != 0 {
		t.Fatalf("open trash subdir: %s", eno)
	}
	trashFiles, eno := subHandle.Readdir(rootCtx, 100)
	_ = subHandle.Close(rootCtx)
	if eno != 0 || len(trashFiles) == 0 {
		t.Fatalf("expected deleted file in trash subdir, got entries=%d eno=%s", len(trashFiles), eno)
	}
	trashFilePath := path.Join("/", meta.TrashName, trashSubDir, trashFiles[0].Name())

	dav := &webdavFS{
		ctx:    rootCtx,
		fs:     jfs,
		umask:  0022,
		config: WebdavConfig{},
	}
	ctx := context.Background()

	// Direct webdavFS calls must reject .trash and path normalization variants.
	deniedPaths := []string{
		"/" + meta.TrashName,
		"/" + meta.TrashName + "/",
		path.Join("/", meta.TrashName, trashSubDir),
		trashFilePath,
		"/" + trashFilePath,
		"/./" + strings.TrimPrefix(trashFilePath, "/"),
		"/a/../" + strings.TrimPrefix(trashFilePath, "/"),
		"/" + meta.TrashName + "\n/" + trashSubDir,
	}
	for _, p := range deniedPaths {
		if _, err := dav.Stat(ctx, p); !errors.Is(err, os.ErrPermission) {
			t.Fatalf("Stat(%q): got %v, want os.ErrPermission", p, err)
		}
		if _, err := dav.OpenFile(ctx, p, os.O_RDONLY, 0); !errors.Is(err, os.ErrPermission) {
			t.Fatalf("OpenFile(%q): got %v, want os.ErrPermission", p, err)
		}
		if err := dav.Mkdir(ctx, p, 0755); !errors.Is(err, os.ErrPermission) {
			t.Fatalf("Mkdir(%q): got %v, want os.ErrPermission", p, err)
		}
		if err := dav.RemoveAll(ctx, p); !errors.Is(err, os.ErrPermission) {
			t.Fatalf("RemoveAll(%q): got %v, want os.ErrPermission", p, err)
		}
		if err := dav.Rename(ctx, p, "/escaped.txt"); !errors.Is(err, os.ErrPermission) {
			t.Fatalf("Rename(src=%q): got %v, want os.ErrPermission", p, err)
		}
		if err := dav.Rename(ctx, "/normal.txt", p); !errors.Is(err, os.ErrPermission) {
			t.Fatalf("Rename(dst=%q): got %v, want os.ErrPermission", p, err)
		}
	}

	// Lookalike and nested paths remain allowed.
	if err := dav.Mkdir(ctx, "/.trash2", 0755); err != nil {
		t.Fatalf("Mkdir /.trash2: %v", err)
	}
	if err := dav.Mkdir(ctx, "/sub", 0755); err != nil {
		t.Fatalf("Mkdir /sub: %v", err)
	}
	if err := dav.Mkdir(ctx, "/sub/"+meta.TrashName, 0755); err != nil {
		t.Fatalf("Mkdir /sub/%s: %v", meta.TrashName, err)
	}
	for _, allowed := range []string{"/.trash2/ok.txt", "/sub/" + meta.TrashName + "/ok.txt"} {
		wf, err := dav.OpenFile(ctx, allowed, os.O_CREATE|os.O_RDWR, 0644)
		if err != nil {
			t.Fatalf("OpenFile(%q): %v", allowed, err)
		}
		if _, err := wf.Write([]byte("ok")); err != nil {
			t.Fatalf("Write(%q): %v", allowed, err)
		}
		if err := wf.Close(); err != nil {
			t.Fatalf("Close(%q): %v", allowed, err)
		}
	}

	// End-to-end HTTP WebDAV checks: GET/PROPFIND/PUT/DELETE/MKCOL/COPY/MOVE must deny /.trash.
	ts := httptest.NewServer(newWebdavHandler(jfs, WebdavConfig{}))
	defer ts.Close()

	httpCases := []struct {
		method string
		target string
		dest   string
		body   string
	}{
		{http.MethodGet, "/" + meta.TrashName, "", ""},
		{http.MethodGet, "/" + meta.TrashName + "/", "", ""},
		{http.MethodGet, trashFilePath, "", ""},
		{"PROPFIND", "/" + meta.TrashName + "/", "", ""},
		{"PROPFIND", trashFilePath, "", ""},
		{http.MethodPut, "/" + meta.TrashName + "/new.txt", "", "evil"},
		{"MKCOL", "/" + meta.TrashName + "/newdir", "", ""},
		{http.MethodDelete, trashFilePath, "", ""},
		{"COPY", trashFilePath, ts.URL + "/stolen.txt", ""},
		{"MOVE", trashFilePath, ts.URL + "/moved.txt", ""},
		{"MOVE", "/.trash2/ok.txt", ts.URL + "/" + meta.TrashName + "/moved.txt", ""},
	}
	for _, tc := range httpCases {
		req, err := http.NewRequest(tc.method, ts.URL+tc.target, strings.NewReader(tc.body))
		if err != nil {
			t.Fatal(err)
		}
		if tc.dest != "" {
			req.Header.Set("Destination", tc.dest)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if resp.StatusCode < http.StatusBadRequest {
			t.Fatalf("%s %s: unexpectedly succeeded with status=%d, body=%s", tc.method, tc.target, resp.StatusCode, string(body))
		}
		if strings.Contains(string(body), secret) || strings.Contains(string(body), trashSubDir) {
			t.Fatalf("%s %s leaked trash content: %s", tc.method, tc.target, string(body))
		}
	}

	// Positive controls over HTTP: root listing hides .trash, lookalikes and nested paths stay readable.
	resp, err := http.Get(ts.URL + "/")
	if err != nil {
		t.Fatal(err)
	}
	rootBody, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if strings.Contains(string(rootBody), "/"+meta.TrashName+"/") || strings.Contains(string(rootBody), trashSubDir) {
		t.Fatalf("GET / leaked trash directory: %s", string(rootBody))
	}
	for _, allowed := range []string{"/.trash2/ok.txt", "/sub/" + meta.TrashName + "/ok.txt"} {
		resp, err := http.Get(ts.URL + allowed)
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK || string(body) != "ok" {
			t.Fatalf("GET %s: status=%d body=%q, want 200 \"ok\"", allowed, resp.StatusCode, string(body))
		}
	}

	// Neither stolen copies nor moves should exist, and the trash file must remain untouched.
	for _, p := range []string{"/stolen.txt", "/moved.txt"} {
		if _, eno := jfs.Stat(rootCtx, p); eno != syscall.ENOENT {
			t.Fatalf("%s unexpectedly exists after denied WebDAV request: %s", p, eno)
		}
	}
	if _, eno := jfs.Stat(rootCtx, trashFilePath); eno != 0 {
		t.Fatalf("trash file disappeared after denied requests: %s", eno)
	}
}
