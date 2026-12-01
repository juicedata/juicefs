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
	"time"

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
	handler         http.Handler
	rootCtx         meta.Context
	siblingCanary   string
	ownerOnlySecret string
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
	rootVFSConf := vfs.Config{
		Meta:            meta.DefaultConf(),
		Chunk:           chunkConf,
		DirEntryTimeout: 10 * time.Millisecond,
		EntryTimeout:    10 * time.Millisecond,
		AttrTimeout:     10 * time.Millisecond,
		AccessLog:       filepath.Join(dir, "root.access.log"),
	}
	rootFS, err := NewFileSystem(&rootVFSConf, mRoot, store, nil)
	if err != nil {
		tb.Fatal(err)
	}
	tb.Cleanup(func() { _ = mRoot.Shutdown() })

	rootCtx := meta.NewContext(1, 0, []uint32{0})
	for _, p := range []string{"/tenant-a", "/tenant-b", "/tenant-a/priv_dir"} {
		mode := uint16(0777)
		if strings.HasSuffix(p, "priv_dir") {
			mode = 0700
		}
		if eno := rootFS.Mkdir(rootCtx, p, mode, 0); eno != 0 {
			tb.Fatalf("mkdir %s: %s", p, eno)
		}
	}

	writeRootFile := func(path string, mode uint16, content string) {
		f, eno := rootFS.Create(rootCtx, path, mode, 0)
		if eno != 0 {
			tb.Fatalf("create %s: %s", path, eno)
		}
		if _, eno := f.Write(rootCtx, []byte(content)); eno != 0 {
			tb.Fatalf("write %s: %s", path, eno)
		}
		if eno := f.Close(rootCtx); eno != 0 {
			tb.Fatalf("close %s: %s", path, eno)
		}
	}
	writeRootFile("/tenant-b/canary.txt", 0644, siblingCanary)
	writeRootFile("/tenant-a/root_only.txt", 0600, ownerOnlySecret)
	writeRootFile("/tenant-a/priv_dir/inside.txt", 0644, ownerOnlySecret)

	// Subdir-scoped meta client chrooted to /tenant-a, accessed as unprivileged uid=1000.
	subMetaConf := meta.DefaultConf()
	subMetaConf.Subdir = "/tenant-a"
	mSub := meta.NewClient(metaURI, subMetaConf)
	if _, err := mSub.Load(true); err != nil {
		tb.Fatal(err)
	}
	if eno := mSub.Chroot(meta.Background(), "/tenant-a", false); eno != 0 {
		tb.Fatalf("chroot /tenant-a: %s", eno)
	}
	tb.Cleanup(func() { _ = mSub.Shutdown() })

	subVFSConf := vfs.Config{
		Meta:            subMetaConf,
		Chunk:           chunkConf,
		DirEntryTimeout: 10 * time.Millisecond,
		EntryTimeout:    10 * time.Millisecond,
		AttrTimeout:     10 * time.Millisecond,
		AccessLog:       filepath.Join(dir, "sub.access.log"),
	}
	subFS, err := NewFileSystem(&subVFSConf, mSub, store, nil)
	if err != nil {
		tb.Fatal(err)
	}

	cfg := WebdavConfig{EnableProppatch: true}
	dav := &webdavFS{
		ctx:    meta.NewContext(2, 1000, []uint32{1000}),
		fs:     subFS,
		umask:  0022,
		config: cfg,
	}
	srv := &webdav.Handler{
		FileSystem: dav,
		LockSystem: webdav.NewMemLS(),
	}
	mux := http.NewServeMux()
	mux.Handle("/", &indexHandler{Handler: srv, WebdavConfig: cfg})

	return &subdirWebDAVEnv{
		rootFS:          rootFS,
		handler:         mux,
		rootCtx:         rootCtx,
		siblingCanary:   siblingCanary,
		ownerOnlySecret: ownerOnlySecret,
	}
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
		{"MOVE", "/pub", ts.URL + "/../tenant-b/canary.txt", ""},
	}

	for _, tc := range requests {
		t.Run(tc.method+"_"+tc.target, func(t *testing.T) {
			securitytest.Run(t, webdavKnownIssues, func() {
				req := httptest.NewRequest(tc.method, ts.URL+tc.target, strings.NewReader(tc.body))
				if tc.dest != "" {
					req.Header.Set("Destination", tc.dest)
				}
				rec := httptest.NewRecorder()
				env.handler.ServeHTTP(rec, req)
				env.verifyInvariants(rec.Body.Bytes())
			})
		})
	}
}

func FuzzWebDAVRequestConfined(f *testing.F) {
	for _, p := range []string{
		"/../tenant-b/canary.txt",
		"/%2e%2e/%2e%2e/tenant-b/canary.txt",
		"/root_only.txt",
		"/priv_dir/inside.txt",
		"/normal.txt",
		"/a\r\nb.txt",
	} {
		f.Add(uint8(0), p, "/dst.txt")
		f.Add(uint8(4), p, "/../tenant-b/canary.txt")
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
		// Bound x/net/webdav COPY/PROPFIND recursion depth so self-nested paths
		// (e.g. COPY / -> /dst) do not run 1000 SQLite Mkdir transactions per call.
		req.Header.Set("Depth", "1")
		if dstPath != "" {
			req.Header.Set("Destination", "http://example.local"+dstPath)
		}

		securitytest.Run(t, webdavKnownIssues, func() {
			rec := httptest.NewRecorder()
			env.handler.ServeHTTP(rec, req)
			env.verifyInvariants(rec.Body.Bytes())
		})
	})
}
