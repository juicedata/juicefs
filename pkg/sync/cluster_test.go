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
package sync

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	_ "net/http/pprof"
	"os"
	"os/user"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/oliverisaac/shellescape"

	"github.com/juicedata/juicefs/pkg/object"
	"github.com/juicedata/juicefs/pkg/utils"
)

type obj struct {
	key       string
	size      int64
	mtime     time.Time
	isDir     bool
	isSymlink bool
}

func (o *obj) Key() string          { return o.key }
func (o *obj) Size() int64          { return o.size }
func (o *obj) Mtime() time.Time     { return o.mtime }
func (o *obj) IsDir() bool          { return o.isDir }
func (o *obj) IsSymlink() bool      { return o.isSymlink }
func (o *obj) StorageClass() string { return "" }
func (o *obj) Status() string       { return "" }

type file struct {
	obj
}

func (o *file) Owner() string     { return "" }
func (o *file) Group() string     { return "" }
func (o *file) Mode() os.FileMode { return 0 }

func TestCluster(t *testing.T) {
	// manager
	workerAddr := "127.0.0.1"
	if u, err := user.Current(); err != nil {
		logger.Warnf("Failed to get current user: %v", err)
	} else if u.Username != "" {
		workerAddr = u.Username + "@" + workerAddr
	}
	todo := make(chan object.Object, 100)
	var conf Config
	conf.Workers = []string{workerAddr}
	addr, err := startManager(ctx, &conf, todo, nil)
	if err != nil {
		t.Fatal(err)
	}
	if resp, err := http.Get("http://" + addr + "/debug/pprof/cmdline"); err != nil {
		t.Fatalf("get pprof: %s", err)
	} else {
		body, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusNotFound {
			t.Fatalf("manager exposed /debug/pprof: status %d", resp.StatusCode)
		}
		if strings.Contains(string(body), os.Args[0]) {
			t.Fatalf("manager leaked process command line via /debug/pprof/cmdline")
		}
	}
	// sendStats(addr)
	// worker
	conf.Manager = addr
	mytodo := make(chan object.Object, 100)
	go fetchJobs(ctx, mytodo, &conf, nil)

	todo <- &obj{key: "test"}
	close(todo)

	obj := <-mytodo
	if obj.Key() != "test" {
		t.Fatalf("expect test but got %s", obj.Key())
	}
	if _, ok := <-mytodo; ok {
		t.Fatalf("should end")
	}
}

func TestPrepareWorkerCommandRedactsSecretsInArgs(t *testing.T) {
	oldArgs := os.Args
	t.Cleanup(func() { os.Args = oldArgs })

	src := "oss://test-access-key:test-secret-key@test-bucket.oss.example.com/"
	dst := "/tmp/dst/"
	os.Args = []string{
		"/usr/local/bin/juicefs", "sync", src, dst,
		"--worker", "worker.example.com", "--debug", "--bwlimit", "10",
		"--start-time", "2026-07-13 07:25:05",
	}
	config := &Config{Env: map[string]string{
		"SECRET_KEY":     "env-secret-key",
		"SESSION_TOKEN":  "env-session-token",
		"JFS_PAGE_STACK": "1",
	}}
	config.SetClusterStorage(src, dst)

	args, payload, err := prepareWorkerCommand("worker.example.com", "10.0.0.1:12345", "/tmp/juicefs", config)
	if err != nil {
		t.Fatal(err)
	}
	command := strings.Join(args, " ")
	if !strings.HasPrefix(command, "-o BatchMode=yes worker.example.com ") {
		t.Fatalf("worker command should enable batch mode: %s", command)
	}
	for _, secret := range []string{"test-secret-key", "env-secret-key", "env-session-token"} {
		if strings.Contains(command, secret) {
			t.Fatalf("worker command leaked %q: %s", secret, command)
		}
	}
	for _, storageURL := range []string{src, dst} {
		redacted := shellescape.Escape(utils.RemovePassword(storageURL))
		if !strings.Contains(command, redacted) {
			t.Fatalf("worker command should use redacted storage URL %q: %s", redacted, command)
		}
	}
	if strings.Contains(command, "cluster-worker-source") || strings.Contains(command, "cluster-worker-destination") {
		t.Fatalf("worker command should not use fixed storage placeholders: %s", command)
	}
	if strings.Contains(command, "--worker-config-stdin") {
		t.Fatalf("worker command should read stdin without an extra flag: %s", command)
	}
	if strings.Contains(command, "JFS_PAGE_STACK") {
		t.Fatalf("worker command should not pass JFS_PAGE_STACK separately: %s", command)
	}
	if !strings.Contains(command, `2026-07-13\ 07:25:05`) || strings.Contains(command, `2026-07-13\\\ 07:25:05`) {
		t.Fatalf("worker command should escape arguments exactly once: %s", command)
	}

	gotSrc, gotDst, env, err := ReadClusterWorkerConfig(bytes.NewReader(payload))
	if err != nil {
		t.Fatal(err)
	}
	if gotSrc != src || gotDst != dst {
		t.Fatalf("unexpected worker storage config: %q -> %q", gotSrc, gotDst)
	}
	if env["SECRET_KEY"] != "env-secret-key" || env["SESSION_TOKEN"] != "env-session-token" {
		t.Fatalf("unexpected worker environment: %+v", env)
	}
}

func TestMultipartCheckpointFromManagerIsNotReportedAsDirty(t *testing.T) {
	uploads := newWorkerMultipartUploads()
	mtime := time.Now()
	state := &multipartUploadState{
		Upload: object.MultipartUpload{
			UploadID:    "upload-id",
			MinPartSize: 5 << 20,
			MaxCount:    10000,
		},
		Size:  maxBlock,
		Mtime: mtime,
		Parts: map[int]object.Part{
			1: {Num: 1, Size: 5 << 20, ETag: "part-1"},
		},
		Checksums: map[int]uint32{1: 123},
	}
	uploads.PutMultipartCheckpoint("large", state)

	if dirty := getMultipartUploads(uploads); dirty != nil {
		t.Fatalf("manager-provided multipart checkpoint should not be reported as dirty: %+v", dirty)
	}
	if part, chksum, ok := uploads.GetMultipartPart(uploads.uploads["large"], 1, true); !ok || part.ETag != "part-1" || chksum != 123 {
		t.Fatalf("manager-provided multipart checkpoint should remain available, part=%+v checksum=%d ok=%v", part, chksum, ok)
	}
}

func TestSentMultipartStatsClearOnlyDirtyMarks(t *testing.T) {
	uploads := newWorkerMultipartUploads()
	mtime := time.Now()
	upload := &object.MultipartUpload{UploadID: "upload-id", MinPartSize: 5 << 20, MaxCount: 10000}
	state := uploads.EnsureMultipartUploadState("large", maxBlock, mtime, 5<<20, upload)
	uploads.MarkMultipartPart("large", state, &object.Part{Num: 1, Size: 5 << 20, ETag: "part-1"}, 123, true)

	dirty := getMultipartUploads(uploads)
	state = dirty["large"]
	if len(dirty) != 1 || state == nil {
		t.Fatalf("expected dirty multipart part to be reported, got %+v", dirty)
	}
	if _, ok := state.Parts[1]; !ok {
		t.Fatalf("expected dirty multipart part to be reported, got %+v", dirty)
	}
	clearSentMultipartParts(uploads, dirty)
	if dirty := getMultipartUploads(uploads); dirty != nil {
		t.Fatalf("dirty multipart marks should be cleared after successful stats send: %+v", dirty)
	}
	if part, chksum, ok := uploads.GetMultipartPart(state, 1, true); !ok || part.ETag != "part-1" || chksum != 123 {
		t.Fatalf("clearing dirty marks should not remove local checkpoint part, part=%+v checksum=%d ok=%v", part, chksum, ok)
	}
}

func TestMarshal(t *testing.T) {
	mtime := time.Now()
	var objs = []object.Object{
		&obj{key: "test", mtime: mtime},
		withSize(&obj{key: "test1", size: 100}, -4),
		withSize(&file{obj{key: "test2", size: 200}}, -1),
		withSize(&file{obj{key: "test3", size: 200, isSymlink: true}}, -1),
	}
	d, err := marshalObjects(objs)
	if err != nil {
		t.Fatal(err)
	}
	objs2, e := unmarshalObjects(d)
	if e != nil {
		t.Fatal(e)
	}
	if objs2[0].Key() != "test" {
		t.Fatalf("expect test but got %s", objs2[0].Key())
	}
	if !objs2[0].Mtime().Equal(objs[0].Mtime()) {
		t.Fatalf("expect %s but got %s", mtime, objs2[0].Mtime())
	}
	if objs2[1].Key() != "test1" || objs2[1].Size() != -4 || withoutSize(objs2[1]).Size() != 100 {
		t.Fatalf("expect withSize but got %s", objs2[1].Key())
	}
	if objs2[2].Key() != "test2" || objs2[2].Size() != -1 || withoutSize(objs2[2]).Size() != 200 {
		t.Fatalf("expect withFSize but got %s", objs2[2].Key())
	}
	if objs2[3].Key() != "test3" || objs2[3].Size() != -1 || withoutSize(objs2[3]).Size() != 200 && objs2[3].IsSymlink() != true {
		t.Fatalf("expect withFSize but got %s", objs2[3].Key())
	}
}

func TestClusterCancelFinishesFetchedBatch(t *testing.T) {
	src, _ := object.CreateStorage("mem", "", "", "", "")
	dstBase, _ := object.CreateStorage("mem", "", "", "", "")
	mgrCfg := newTestConfig()
	mgrCfg.Threads, mgrCfg.Workers, mgrCfg.ManagerAddr = 1, []string{"127.0.0.1"}, "127.0.0.1:0"
	ckptMgr := NewCheckpointManager(src, dstBase, mgrCfg)

	todo := make(chan object.Object, 20)
	addJob := func(i int) string {
		key := fmt.Sprintf("k-%02d", i)
		putObjects(t, src, key)
		o, err := src.Head(ctx, key)
		if err != nil {
			t.Fatalf("head %s: %v", key, err)
		}
		ckptMgr.AddPendingKey("", o)
		todo <- o
		return key
	}
	// Seed 3 jobs so the first batch blocks fetchJobs on tasks (buffer 1) while k-00 is in flight.
	fetched := []string{addJob(0), addJob(1), addJob(2)}

	mgrCtx, mgrCancel := context.WithCancel(context.Background())
	addr, err := startManager(mgrCtx, mgrCfg, todo, ckptMgr)
	if err != nil {
		t.Fatalf("startManager: %v", err)
	}

	putStarted, putRelease := make(chan struct{}, 1), make(chan struct{})
	var puts atomic.Int32
	dst := &hookPutStore{
		ObjectStorage: dstBase,
		onPut: func(string) {
			if puts.Add(1) == 1 {
				putStarted <- struct{}{}
				<-putRelease
			}
		},
	}

	workerCfg := newTestConfig()
	workerCfg.Threads, workerCfg.Manager = 1, addr
	errCh := make(chan error, 1)
	go func() { errCh <- Sync(context.Background(), src, dst, workerCfg) }()

	<-putStarted
	for i := 3; i < 10; i++ {
		addJob(i)
	}
	mgrCancel()
	close(putRelease)

	if err := <-errCh; err != nil {
		t.Fatalf("worker Sync: %v", err)
	}
	if n := puts.Load(); n != 3 {
		t.Fatalf("expected 3 Puts, got %d", n)
	}
	assertDstHasKeys(t, dstBase, fetched...)
	state := ckptMgr.GetOrCreatePrefixState("")
	state.RLock()
	pendingCount, failedCount := len(state.PendingKeys), len(state.FailedKeys)
	state.RUnlock()
	if failedCount != 0 || pendingCount != 7 {
		t.Fatalf("expected 7 pending and 0 failed, got %d pending, %d failed", pendingCount, failedCount)
	}
}

func TestClusterWorkerCancel(t *testing.T) {
	src, _ := object.CreateStorage("mem", "", "", "", "")
	dstBase, _ := object.CreateStorage("mem", "", "", "", "")
	mgrCfg := newTestConfig()
	mgrCfg.Threads, mgrCfg.Workers, mgrCfg.ManagerAddr = 1, []string{"127.0.0.1"}, "127.0.0.1:0"
	ckptMgr := NewCheckpointManager(src, dstBase, mgrCfg)

	todo := make(chan object.Object, 10)
	for _, item := range []struct {
		key  string
		data []byte
	}{
		{"k0", []byte("small")},
		{"k1", make([]byte, 3*defaultPartSize)},
		{"k2", []byte("queued")},
	} {
		if err := src.Put(ctx, item.key, bytes.NewReader(item.data)); err != nil {
			t.Fatalf("put %s: %v", item.key, err)
		}
		o, err := src.Head(ctx, item.key)
		if err != nil {
			t.Fatalf("head %s: %v", item.key, err)
		}
		ckptMgr.AddPendingKey("", o)
		todo <- o
	}

	addr, err := startManager(ctx, mgrCfg, todo, ckptMgr)
	if err != nil {
		t.Fatalf("startManager: %v", err)
	}

	workerCtx, workerCancel := context.WithCancel(context.Background())
	defer workerCancel()
	dst := &multipartHookStore{ObjectStorage: dstBase, onUploadPart: workerCancel}

	workerCfg := newTestConfig()
	workerCfg.Threads, workerCfg.Manager = 1, addr
	if err := Sync(workerCtx, src, dst, workerCfg); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}
	if p, c, a := dst.parts.Load(), dst.completes.Load(), dst.aborts.Load(); p != 1 || c != 0 || a != 1 {
		t.Fatalf("got %d parts, %d completes, %d aborts", p, c, a)
	}
	assertDstHasKeys(t, dstBase, "k0")
	if _, err := dstBase.Head(ctx, "k2"); !os.IsNotExist(err) {
		t.Fatalf("queued k2 should not be copied after cancel, got err: %v", err)
	}
	state := ckptMgr.GetOrCreatePrefixState("")
	state.RLock()
	pendingCount, failedCount := len(state.PendingKeys), len(state.FailedKeys)
	state.RUnlock()
	if failedCount != 0 || pendingCount != 2 {
		t.Fatalf("expected 2 pending and 0 failed, got %d pending, %d failed", pendingCount, failedCount)
	}

	t.Run("manager stopped", func(t *testing.T) {
		o, _ := src.Head(ctx, "k1")
		var fetched atomic.Bool
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/fetch" {
				if fetched.CompareAndSwap(false, true) {
					d, _ := marshalObjects([]object.Object{o})
					_, _ = w.Write(d)
				} else {
					_, _ = w.Write([]byte("[]"))
				}
				return
			}
			_, _ = w.Write([]byte("OK"))
		}))
		defer srv.Close()
		dstBase, _ := object.CreateStorage("mem", "", "", "", "")
		dst := &multipartHookStore{
			ObjectStorage: dstBase,
			onUploadPart: func() {
				srv.Close()
				http.DefaultClient.CloseIdleConnections()
				time.Sleep(1200 * time.Millisecond)
			},
		}
		workerCfg := newTestConfig()
		workerCfg.Threads, workerCfg.Manager = 1, srv.Listener.Addr().String()
		if err := Sync(context.Background(), src, dst, workerCfg); !errors.Is(err, context.Canceled) {
			t.Fatalf("expected context.Canceled, got %v", err)
		}
		if p, c, a := dst.parts.Load(), dst.completes.Load(), dst.aborts.Load(); p != 1 || c != 0 || a != 1 {
			t.Fatalf("got %d parts, %d completes, %d aborts", p, c, a)
		}
	})
}
