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
	"encoding/xml"
	"errors"
	"io"
	"io/fs"
	"net/http"
	"net/http/httptest"
	_ "net/http/pprof"
	"os"
	"slices"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/juicedata/juicefs/pkg/meta"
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

func TestWebdavCopySelf(t *testing.T) {
	jfs := createTestFS(t)
	ctx := meta.NewContext(uint32(os.Getpid()), uint32(utils.GetCurrentUID()), []uint32{uint32(utils.GetCurrentGID())})
	for _, d := range []string{"/x/d", "/x/y"} {
		if eno := jfs.MkdirAll(ctx, d, 0755, 0); eno != 0 {
			t.Fatalf("mkdir %s: %s", d, eno)
		}
	}
	for _, p := range []string{"/f", "/x/d/f"} {
		f, eno := jfs.Create(ctx, p, 0644, 0)
		if eno != 0 {
			t.Fatalf("create %s: %s", p, eno)
		}
		if _, eno := f.Write(ctx, []byte("hello")); eno != 0 {
			t.Fatalf("write %s: %s", p, eno)
		}
		_ = f.Close(ctx)
	}
	for link, target := range map[string]string{"/ln": "x/y", "/al": "x/d", "/x/sl": "y"} {
		if eno := jfs.Symlink(ctx, target, link); eno != 0 {
			t.Fatalf("symlink %s: %s", link, eno)
		}
	}

	handler := newWebdavHandler(jfs, WebdavConfig{})
	do := func(method, src, dst, lockToken string) int {
		req := httptest.NewRequest(method, "http://example.com"+src, nil)
		req.Header.Set("Destination", "http://example.com"+dst)
		if method == "COPY" {
			req.Header.Set("Depth", "0")
		}
		req.Header.Set("Overwrite", "T")
		if lockToken != "" {
			req.Header.Set("If", "(<"+lockToken+">)")
		}
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, req)
		return w.Code
	}
	lock := func(p string) string {
		const body = `<?xml version="1.0" encoding="utf-8"?><D:lockinfo xmlns:D="DAV:"><D:lockscope><D:exclusive/></D:lockscope><D:locktype><D:write/></D:locktype></D:lockinfo>`
		req := httptest.NewRequest("LOCK", "http://example.com"+p, strings.NewReader(body))
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			t.Fatalf("LOCK %s: %d", p, w.Code)
		}
		var resp struct {
			Token string `xml:"lockdiscovery>activelock>locktoken>href"`
		}
		if err := xml.Unmarshal(w.Body.Bytes(), &resp); err != nil || resp.Token == "" {
			t.Fatalf("parse lock token for %s: %v", p, err)
		}
		return resp.Token
	}

	// "/ln/../d" resolves to "/x/d" and "/al/" follows the symlink to "/x/d".
	for _, c := range [][2]string{{"/x/d", "/x/d/"}, {"/x/d/", "/x/d"}, {"/x/d", "//x/d"}, {"/x/d", "/ln/../d"}, {"/al/", "/x/d"}} {
		for _, method := range []string{"COPY", "MOVE"} {
			if code := do(method, c[0], c[1], ""); code != http.StatusForbidden {
				t.Fatalf("%s %s -> %s: expected 403, got %d", method, c[0], c[1], code)
			}
			if _, eno := jfs.Stat(ctx, "/x/d/f"); eno != 0 {
				t.Fatalf("%s %s -> %s: /x/d/f lost: %s", method, c[0], c[1], eno)
			}
		}
	}

	// Trailing slash on a regular file source ("/f/" -> "/f") and self-MOVE of
	// a symlink ("/ln" -> "//ln", "/x/sl" -> "/ln/../sl") must also be rejected.
	fTok := lock("/f")
	for _, method := range []string{"COPY", "MOVE"} {
		if code := do(method, "/f/", "/f", fTok); code != http.StatusForbidden {
			t.Fatalf("%s /f/ -> /f: expected 403, got %d", method, code)
		}
		if fi, eno := jfs.Lstat(ctx, "/f"); eno != 0 || fi.Size() != 5 {
			t.Fatalf("%s /f/ -> /f: /f corrupted: eno=%s size=%v", method, eno, fi)
		}
	}
	lnTok := lock("/ln")
	for _, c := range []struct{ src, dst, tok, check string }{
		{"/ln", "//ln", lnTok, "/ln"},
		{"/x/sl", "/ln/../sl", "", "/x/sl"},
	} {
		if code := do("MOVE", c.src, c.dst, c.tok); code != http.StatusForbidden {
			t.Fatalf("MOVE %s -> %s: expected 403, got %d", c.src, c.dst, code)
		}
		if _, eno := jfs.Lstat(ctx, c.check); eno != 0 {
			t.Fatalf("MOVE %s -> %s: %s lost: %s", c.src, c.dst, c.check, eno)
		}
	}

	// "/ln/../f" is "/x/f", not "/f".
	if code := do("COPY", "/f", "/ln/../f", fTok); code != http.StatusCreated {
		t.Fatalf("COPY /f -> /ln/../f: expected 201, got %d", code)
	}
	if _, eno := jfs.Stat(ctx, "/x/f"); eno != 0 {
		t.Fatalf("stat /x/f: %s", eno)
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

func TestWebdavDisallowList(t *testing.T) {
	jfs := createTestFS(t)
	ctx := meta.NewContext(uint32(os.Getpid()), uint32(utils.GetCurrentUID()), []uint32{uint32(utils.GetCurrentGID())})
	if err := jfs.Mkdir(ctx, "/dir", 0755, 0); err != 0 {
		t.Fatal(err)
	}
	f, err := jfs.Create(ctx, "/dir/secret.txt", 0644, 0)
	if err != 0 {
		t.Fatal(err)
	}
	_, _ = f.Write(ctx, []byte("hello"))
	_ = f.Close(ctx)
	ef, err := jfs.Create(ctx, "/existing", 0644, 0)
	if err != 0 {
		t.Fatal(err)
	}
	_, _ = ef.Write(ctx, []byte("keep"))
	_ = ef.Close(ctx)

	ts := httptest.NewServer(newWebdavHandler(jfs, WebdavConfig{DisallowList: true}))
	defer ts.Close()

	for _, tc := range []struct {
		method, path, depth, dst string
		wantCode                 int
		wantLeak                 bool
	}{
		{"GET", "/dir", "", "", http.StatusForbidden, false},
		{"PROPFIND", "/dir", "", "", http.StatusForbidden, false},
		{"PROPFIND", "/dir", "1", "", http.StatusForbidden, false},
		{"PROPFIND", "/dir", "infinity", "", http.StatusForbidden, false},
		{"PROPFIND", "/dir", "0", "", http.StatusMultiStatus, false},
		{"PROPFIND", "/dir", "2", "", http.StatusBadRequest, false},
		{"COPY", "/dir", "", "/copied-dir", http.StatusForbidden, false},
		{"COPY", "/dir", "infinity", "/existing", http.StatusForbidden, false},
		{"COPY", "/dir", "0", "/shallow-dir", http.StatusCreated, false},
		{"GET", "/dir/secret.txt", "", "", http.StatusOK, false},
		{"PROPFIND", "/dir/secret.txt", "0", "", http.StatusMultiStatus, true},
	} {
		req, err := http.NewRequest(tc.method, ts.URL+tc.path, nil)
		if err != nil {
			t.Fatal(err)
		}
		if tc.depth != "" {
			req.Header.Set("Depth", tc.depth)
		}
		if tc.dst != "" {
			req.Header.Set("Destination", ts.URL+tc.dst)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if resp.StatusCode != tc.wantCode {
			t.Fatalf("%s %s (Depth=%q): status=%d, want %d", tc.method, tc.path, tc.depth, resp.StatusCode, tc.wantCode)
		}
		if !tc.wantLeak && strings.Contains(string(body), "secret.txt") {
			t.Fatalf("%s %s (Depth=%q): leaked secret.txt in body", tc.method, tc.path, tc.depth)
		}
	}
	if _, errno := jfs.Stat(ctx, "/copied-dir"); errno != syscall.ENOENT {
		t.Fatalf("COPY /dir created /copied-dir: stat=%s", errno)
	}
	if info, errno := jfs.Stat(ctx, "/existing"); errno != 0 || info.IsDir() || info.Size() != 4 {
		t.Fatalf("COPY /dir modified /existing: info=%v errno=%s", info, errno)
	}
	if _, errno := jfs.Stat(ctx, "/shallow-dir/secret.txt"); errno != syscall.ENOENT {
		t.Fatalf("COPY /dir (Depth=0) copied child: stat=%s", errno)
	}
}
