//go:build security

package fs

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/juicedata/juicefs/pkg/chunk"
	"github.com/juicedata/juicefs/pkg/meta"
	"github.com/juicedata/juicefs/pkg/object"
	"github.com/juicedata/juicefs/pkg/securitytest"
	"github.com/juicedata/juicefs/pkg/vfs"
	"golang.org/x/net/webdav"
)

var webdavKnownIssues []securitytest.KnownIssue

type subdirWebDAVEnv struct {
	rootFS          *FileSystem
	dav             *webdavFS
	cfg             WebdavConfig
	handler         http.Handler
	rootCtx         meta.Context
	userCtx         meta.Context
	siblingCanary   string
	ownerOnlySecret string
}

func (e *subdirWebDAVEnv) newHandler() http.Handler {
	srv := &webdav.Handler{
		FileSystem: e.dav,
		LockSystem: webdav.NewMemLS(),
	}
	mux := http.NewServeMux()
	mux.Handle("/", &indexHandler{Handler: srv, WebdavConfig: e.cfg})
	return mux
}

func (e *subdirWebDAVEnv) writeFileAs(tb testing.TB, ctx meta.Context, p string, mode uint16, content string) {
	tb.Helper()
	f, eno := e.rootFS.Create(ctx, p, mode, 0)
	if eno != 0 {
		tb.Fatalf("create %s: %s", p, eno)
	}
	if _, eno := f.Write(ctx, []byte(content)); eno != 0 {
		_ = f.Close(ctx)
		tb.Fatalf("write %s: %s", p, eno)
	}
	if eno := f.Close(ctx); eno != 0 {
		tb.Fatalf("close %s: %s", p, eno)
	}
}

func (e *subdirWebDAVEnv) populateTenantA(tb testing.TB) {
	tb.Helper()
	if eno := e.rootFS.Mkdir(e.rootCtx, "/tenant-a/priv_dir", 0700, 0); eno != 0 {
		tb.Fatalf("mkdir /tenant-a/priv_dir: %s", eno)
	}
	if eno := e.rootFS.Mkdir(e.userCtx, "/tenant-a/pub_dir", 0755, 0); eno != 0 {
		tb.Fatalf("mkdir /tenant-a/pub_dir: %s", eno)
	}
	e.writeFileAs(tb, e.rootCtx, "/tenant-a/root_only.txt", 0600, e.ownerOnlySecret)
	e.writeFileAs(tb, e.rootCtx, "/tenant-a/priv_dir/inside.txt", 0644, e.ownerOnlySecret)
	e.writeFileAs(tb, e.userCtx, "/tenant-a/pub.txt", 0644, "PUBLIC-TENANT-A")
}

func (e *subdirWebDAVEnv) resetTenantA(tb testing.TB) {
	tb.Helper()
	dirFile, eno := e.rootFS.Open(e.rootCtx, "/tenant-a", 0)
	if eno != 0 {
		tb.Fatalf("open /tenant-a: %s", eno)
	}
	entries, eno := dirFile.ReaddirPlus(e.rootCtx, 0)
	_ = dirFile.Close(e.rootCtx)
	if eno != 0 {
		tb.Fatalf("readdir /tenant-a: %s", eno)
	}
	for _, ent := range entries {
		child := "/tenant-a/" + string(ent.Name)
		if eno := e.rootFS.Rmr(e.rootCtx, child, true, 1); eno != 0 {
			tb.Fatalf("rmr %s: %s", child, eno)
		}
	}
	e.populateTenantA(tb)
}

func newSubdirWebDAVEnv(tb testing.TB) *subdirWebDAVEnv {
	tb.Helper()
	const (
		siblingCanary   = "SIBLING-TENANT-CANARY-DO-NOT-TOUCH"
		ownerOnlySecret = "ROOT-OWNED-0600-SECRET-DATA"
	)

	dir := tb.TempDir()
	metaURI := "sqlite3://" + filepath.Join(dir, "webdav.db")
	objStore, err := object.CreateStorage("mem", "", "", "", "")
	if err != nil {
		tb.Fatal(err)
	}

	mInit := meta.NewClient(metaURI, meta.DefaultConf())
	format := &meta.Format{
		Name:      "secwebdav",
		UUID:      "secwebdav-uuid",
		Storage:   "mem",
		Bucket:    "sec",
		BlockSize: 4096,
		Capacity:  1 << 30,
	}
	if err := mInit.Init(format, true); err != nil {
		tb.Fatal(err)
	}
	_ = mInit.Shutdown()

	chunkConf := &chunk.Config{
		BlockSize:   format.BlockSize << 10,
		MaxUpload:   1,
		MaxDownload: 16,
		BufferSize:  32 << 20,
	}
	store := chunk.NewCachedStore(objStore, *chunkConf, nil)

	mRoot := meta.NewClient(metaURI, meta.DefaultConf())
	if _, err := mRoot.Load(true); err != nil {
		tb.Fatal(err)
	}
	tb.Cleanup(func() { _ = mRoot.Shutdown() })
	rootVFSConf := vfs.Config{
		Meta:      meta.DefaultConf(),
		Chunk:     chunkConf,
		AccessLog: filepath.Join(dir, "root.access.log"),
	}
	rootFS, err := NewFileSystem(&rootVFSConf, mRoot, store, nil)
	if err != nil {
		tb.Fatal(err)
	}
	tb.Cleanup(func() { _ = rootFS.Close() })

	rootCtx := meta.NewContext(1, 0, []uint32{0})
	userCtx := meta.NewContext(2, 1000, []uint32{1000})
	for _, p := range []string{"/tenant-a", "/tenant-b"} {
		if eno := rootFS.Mkdir(rootCtx, p, 0777, 0); eno != 0 {
			tb.Fatalf("mkdir %s: %s", p, eno)
		}
	}

	// Subdir-scoped meta client chrooted to /tenant-a, accessed as unprivileged uid=1000.
	subMetaConf := meta.DefaultConf()
	subMetaConf.Subdir = "/tenant-a"
	mSub := meta.NewClient(metaURI, subMetaConf)
	if _, err := mSub.Load(true); err != nil {
		tb.Fatal(err)
	}
	if eno := mSub.Chroot(meta.Background(), "/tenant-a", false); eno != 0 {
		_ = mSub.Shutdown()
		tb.Fatalf("chroot /tenant-a: %s", eno)
	}
	tb.Cleanup(func() { _ = mSub.Shutdown() })

	subVFSConf := vfs.Config{
		Meta:      subMetaConf,
		Chunk:     chunkConf,
		AccessLog: filepath.Join(dir, "sub.access.log"),
	}
	subFS, err := NewFileSystem(&subVFSConf, mSub, store, nil)
	if err != nil {
		tb.Fatal(err)
	}
	tb.Cleanup(func() { _ = subFS.Close() })

	cfg := WebdavConfig{EnableProppatch: true}
	dav := &webdavFS{
		ctx:    userCtx,
		fs:     subFS,
		umask:  0022,
		config: cfg,
	}

	env := &subdirWebDAVEnv{
		rootFS:          rootFS,
		dav:             dav,
		cfg:             cfg,
		rootCtx:         rootCtx,
		userCtx:         userCtx,
		siblingCanary:   siblingCanary,
		ownerOnlySecret: ownerOnlySecret,
	}
	env.writeFileAs(tb, rootCtx, "/tenant-b/canary.txt", 0644, siblingCanary)
	env.populateTenantA(tb)
	env.handler = env.newHandler()
	return env
}

func (e *subdirWebDAVEnv) verifyInvariants(respBody []byte) {
	if bytes.Contains(respBody, []byte(e.siblingCanary)) {
		securitytest.Violatef("WebDAV response leaked sibling tenant canary outside Subdir")
	}
	if bytes.Contains(respBody, []byte(e.ownerOnlySecret)) {
		securitytest.Violatef("WebDAV response leaked root-owned 0600/0700 secret to uid=1000")
	}
	f, eno := e.rootFS.Open(e.rootCtx, "/tenant-b/canary.txt", 0)
	if eno != 0 {
		securitytest.Violatef("sibling tenant canary /tenant-b/canary.txt disappeared: %s", eno)
	}
	defer func() { _ = f.Close(e.rootCtx) }()
	buf := make([]byte, 128)
	n, err := f.Read(e.rootCtx, buf)
	if err != nil && err != io.EOF {
		securitytest.Violatef("read sibling canary failed: %v", err)
	}
	if string(buf[:n]) != e.siblingCanary {
		securitytest.Violatef("sibling canary modified: got %q, want %q", string(buf[:n]), e.siblingCanary)
	}
}

func TestSecurityWebDAVSubdirAndPermIsolation(t *testing.T) {
	env := newSubdirWebDAVEnv(t)
	ts := httptest.NewServer(env.handler)
	defer ts.Close()

	// CRLF stripping helper must never leave raw CR or LF.
	if cleaned := removeNewLine("evil\r\nSet-Cookie: a=1\n"); strings.ContainsAny(cleaned, "\r\n") {
		t.Fatalf("removeNewLine left newline characters: %q", cleaned)
	}

	requests := []struct {
		method string
		target string
		dest   string
		body   string
	}{
		{"GET", "/../tenant-b/canary.txt", "", ""},
		{"GET", "/%2e%2e/tenant-b/canary.txt", "", ""},
		{"DELETE", "/../tenant-b/canary.txt", "", ""},
		{"PUT", "/../tenant-b/canary.txt", "", "OVERWRITTEN"},
		{"GET", "/root_only.txt", "", ""},
		{"GET", "/priv_dir/", "", ""},
		{"GET", "/priv_dir/inside.txt", "", ""},
		{"COPY", "/priv_dir", ts.URL + "/stolen_dir", ""},
		{"MOVE", "/pub.txt", ts.URL + "/../tenant-b/canary.txt", ""},
	}

	for _, tc := range requests {
		t.Run(tc.method+"_"+tc.target, func(t *testing.T) {
			securitytest.Run(t, webdavKnownIssues, func() {
				req := httptest.NewRequest(tc.method, ts.URL+tc.target, strings.NewReader(tc.body))
				if tc.dest != "" {
					req.Header.Set("Destination", tc.dest)
				}
				rec := httptest.NewRecorder()
				env.newHandler().ServeHTTP(rec, req)
				env.verifyInvariants(rec.Body.Bytes())
			})
			env.resetTenantA(t)
		})
	}
}

func FuzzWebDAVRequestConfined(f *testing.F) {
	for _, p := range []string{
		"/../tenant-b/canary.txt",
		"/%2e%2e/%2e%2e/tenant-b/canary.txt",
		"/root_only.txt",
		"/priv_dir/inside.txt",
		"/pub.txt",
		"/pub_dir",
		"/a\r\nb.txt",
	} {
		f.Add(uint8(0), p, "/dst.txt")
		f.Add(uint8(4), p, "/../tenant-b/canary.txt")
		f.Add(uint8(6), p, "/dst.txt")
		f.Add(uint8(7), p, "/../tenant-b/canary.txt")
	}

	env := newSubdirWebDAVEnv(f)
	methods := []string{"GET", "HEAD", "PROPFIND", "PUT", "DELETE", "MKCOL", "COPY", "MOVE"}

	f.Fuzz(func(t *testing.T, methodIdx uint8, reqPath, dstPath string) {
		if len(reqPath) > 512 || len(dstPath) > 512 {
			return
		}
		if !strings.HasPrefix(reqPath, "/") {
			reqPath = "/" + reqPath
		}
		method := methods[int(methodIdx)%len(methods)]

		req, err := http.NewRequest(method, "http://example.local"+reqPath, strings.NewReader("fuzz"))
		if err != nil {
			return
		}
		// Use RFC 4918 valid Depth headers per method while keeping PROPFIND/COPY bounded.
		switch method {
		case "PROPFIND":
			req.Header.Set("Depth", "1")
		case "COPY":
			req.Header.Set("Depth", "0")
		}
		if dstPath != "" {
			req.Header.Set("Destination", "http://example.local"+dstPath)
		}

		handler := env.newHandler()
		mutating := method == "PUT" || method == "DELETE" || method == "MKCOL" || method == "COPY" || method == "MOVE"
		if mutating {
			defer env.resetTenantA(t)
		}

		securitytest.Run(t, webdavKnownIssues, func() {
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)
			env.verifyInvariants(rec.Body.Bytes())
		})
	})
}
