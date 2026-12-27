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
	_ "net/http/pprof"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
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
	addr, stop, err := startManager(ctx, &conf, todo, nil)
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

	// a lost worker that comes back after the manager stops must not be able to report stats
	stop()
	// drop the keep-alive connection closed by the manager, then ECONNREFUSED makes the worker exit (see sendStats)
	http.DefaultClient.CloseIdleConnections()
	if _, err := httpRequest(ctx, "http://"+addr+"/stats", nil); !errors.Is(err, syscall.ECONNREFUSED) {
		t.Fatalf("manager should refuse stats after stopped, got %v", err)
	}
}

func TestSyncKeyRangeCancelRemoteWorker(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("requires a POSIX shell")
	}
	oldArgs := os.Args
	t.Cleanup(func() { os.Args = oldArgs })
	os.Args = []string{"./juicefs", "sync", "src", "dst"}
	config := &Config{Workers: []string{"worker"}}
	config.SetClusterStorage("src", "dst")
	for _, stalled := range []string{"rsync", "scp", "ssh"} {
		t.Run(stalled, func(t *testing.T) {
			dir := t.TempDir()
			t.Setenv("PATH", dir)
			scripts := map[string]string{"rsync": "exit 0", "scp": "exit 0", "ssh": "exit 0"}
			if stalled == "scp" {
				scripts["rsync"] = "exit 1"
			}
			// A transport child can keep the command's output pipes open.
			scripts[stalled] = `/bin/sleep 3 &
echo $! > "$0.started"
wait`
			for name, script := range scripts {
				if err := os.WriteFile(filepath.Join(dir, name), []byte("#!/bin/sh\n"+script+"\n"), 0755); err != nil {
					t.Fatal(err)
				}
			}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			var wg sync.WaitGroup
			launchWorker(ctx, "127.0.0.1:0", config, &wg)
			for deadline := time.Now().Add(5 * time.Second); ; {
				if _, err := os.Stat(filepath.Join(dir, stalled+".started")); err == nil {
					break
				}
				if time.Now().After(deadline) {
					t.Fatal("worker command did not start")
				}
				time.Sleep(10 * time.Millisecond)
			}
			start := time.Now()
			cancel()
			wg.Wait()
			if elapsed := time.Since(start); elapsed > 2*time.Second {
				t.Fatalf("waiting for %s after cancellation took %s", stalled, elapsed)
			}
		})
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
	if !strings.HasPrefix(command, "-o BatchMode=yes -o ServerAliveInterval=15 -o ServerAliveCountMax=4 worker.example.com ") {
		t.Fatalf("worker command should enable batch mode and ssh keepalive: %s", command)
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

type failPutStore struct{ object.ObjectStorage }

func (s failPutStore) Put(ctx context.Context, key string, in io.Reader, getters ...object.AttrGetter) error {
	return errors.New("put failed")
}

type inplaceStore struct{ object.ObjectStorage }

func (s inplaceStore) Limits() object.Limits { return object.Limits{PutInplace: true} }

func TestRetryUnfinished(t *testing.T) {
	// resumed objects were handled by previous runs and restored from the checkpoint
	setup := func(name string, total, resumed int64) (src, dst object.ObjectStorage, mgr *CheckpointManager, config *Config) {
		p := utils.NewProgress(true)
		handled = p.AddCountBar("Scanned objects", 0)
		copied = p.AddCountSpinner("Copied objects")
		copiedBytes = p.AddByteSpinner("Copied bytes")
		skipped = p.AddCountSpinner("Skipped objects")
		skippedBytes = p.AddByteSpinner("Skipped bytes")
		failed = p.AddCountSpinner("Failed objects")
		deleted = p.AddCountSpinner("Deleted objects")
		checked, checkedBytes = nil, nil
		totalHandled.Store(0)
		handled.SetTotal(resumed + total)
		handled.SetCurrent(resumed)

		config = newTestConfig()
		concurrent = make(chan int, config.Threads)
		src, _ = object.CreateStorage("mem", name+"-src", "", "", "")
		dst, _ = object.CreateStorage("mem", name+"-dst", "", "", "")
		mgr = NewCheckpointManager(src, dst, config)
		return
	}
	add := func(t *testing.T, src object.ObjectStorage, mgr *CheckpointManager, keys ...string) {
		putObjects(t, src, keys...)
		for _, key := range keys {
			o, err := src.Head(ctx, key)
			if err != nil {
				t.Fatalf("head %s: %v", key, err)
			}
			mgr.AddPendingKey("", o)
		}
	}

	t.Run("retry lost and failed keys", func(t *testing.T) {
		// 2 of 10 unfinished, at the 20% limit
		src, dst, mgr, config := setup("retry-unfinished", 10, 0)
		add(t, src, mgr, "done", "done2", "lost", "fail")
		mgr.MarkCompleted("done")
		mgr.MarkCompleted("done2")
		mgr.MarkFailed("fail")
		handled.IncrInt64(9) // all but lost were handled
		failed.Increment()

		retryUnfinished(ctx, src, dst, config, mgr, 0)

		assertDstHasKeys(t, dst, "lost", "fail")
		if objs, n := mgr.unfinishedObjects(); len(objs) != 0 || n != 0 {
			t.Fatalf("expect no unfinished objects, got %d (%d failed)", len(objs), n)
		}
		if n := failed.Current(); n != 0 {
			t.Fatalf("expect 0 failed, got %d", n)
		}
		incrHandled(0)
		if handled.Current() != handled.GetTotal() {
			t.Fatalf("handled %d != total %d", handled.Current(), handled.GetTotal())
		}
	})

	t.Run("give up when more than 20% unfinished", func(t *testing.T) {
		// 2 of 9 unfinished
		src, dst, mgr, config := setup("retry-unfinished-giveup", 9, 0)
		add(t, src, mgr, "done", "lost", "fail")
		mgr.MarkCompleted("done")
		mgr.MarkFailed("fail")

		retryUnfinished(ctx, src, dst, config, mgr, 0)

		for _, key := range []string{"lost", "fail"} {
			if _, err := dst.Head(ctx, key); err == nil {
				t.Fatalf("%s should not be retried", key)
			}
		}
		if objs, n := mgr.unfinishedObjects(); len(objs) != 2 || n != 1 {
			t.Fatalf("expect 2 unfinished objects (1 failed), got %d (%d failed)", len(objs), n)
		}
	})

	t.Run("failed again", func(t *testing.T) {
		src, dst, mgr, config := setup("retry-unfinished-again", 10, 0)
		add(t, src, mgr, "done", "done2", "lost", "fail")
		mgr.MarkCompleted("done")
		mgr.MarkCompleted("done2")
		mgr.MarkFailed("fail")
		handled.IncrInt64(9)
		failed.Increment()

		retryUnfinished(ctx, src, failPutStore{dst}, config, mgr, 0)

		if n := failed.Current(); n != 2 {
			t.Fatalf("expect 2 failed, got %d", n)
		}
		incrHandled(0)
		if handled.Current() != handled.GetTotal() {
			t.Fatalf("handled %d != total %d", handled.Current(), handled.GetTotal())
		}
		state := mgr.GetOrCreatePrefixState("")
		if len(state.PendingKeys) != 0 || len(state.FailedKeys) != 2 || state.FailedKeys["lost"] == nil || state.FailedKeys["fail"] == nil {
			t.Fatalf("expect lost and fail in failed keys, got pending %v, failed %v", state.PendingKeys, state.FailedKeys)
		}
	})

	t.Run("give up based on objects in this run when resumed", func(t *testing.T) {
		// 2 of 5 unfinished in this run, but only 2 of 11 including the resumed ones
		src, dst, mgr, config := setup("retry-unfinished-resumed", 5, 6)
		add(t, src, mgr, "done", "lost", "fail")
		mgr.MarkCompleted("done")
		mgr.MarkFailed("fail")
		handled.IncrInt64(4)
		failed.Increment()

		retryUnfinished(ctx, src, dst, config, mgr, 6)

		if _, err := dst.Head(ctx, "lost"); err == nil {
			t.Fatalf("lost should not be retried")
		}
	})

	t.Run("skip when writing in place", func(t *testing.T) {
		for name, inplace := range map[string]bool{"inplace": true, "backend": false} {
			src, dst, mgr, config := setup("retry-unfinished-skip-"+name, 5, 0)
			config.Inplace = inplace
			if name == "backend" {
				dst = object.WithPrefix(inplaceStore{dst}, "sub/")
			}
			add(t, src, mgr, "done", "lost")
			mgr.MarkCompleted("done")
			handled.IncrInt64(4)

			retryUnfinished(ctx, src, dst, config, mgr, 0)

			if _, err := dst.Head(ctx, "lost"); err == nil {
				t.Fatalf("lost should not be retried with %s", name)
			}
		}
	})

	t.Run("retry with delete-src-after", func(t *testing.T) {
		src, dst, mgr, config := setup("retry-unfinished-delete-src-after", 5, 0)
		config.DeleteSrcAfter = true
		add(t, src, mgr, "done", "lost")
		mgr.MarkCompleted("done")
		handled.IncrInt64(4)

		retryUnfinished(ctx, src, dst, config, mgr, 0)

		assertDstHasKeys(t, dst, "lost")
		if _, err := src.Head(ctx, "lost"); err == nil {
			t.Fatalf("lost should be deleted from src")
		}
	})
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
	addr, stop, err := startManager(mgrCtx, mgrCfg, todo, ckptMgr)
	if err != nil {
		t.Fatalf("startManager: %v", err)
	}
	defer stop()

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
	if unfinished, nFailed := ckptMgr.unfinishedObjects(); nFailed != 0 || len(unfinished) != 7 {
		t.Fatalf("expected 7 unfinished and 0 failed, got %d unfinished, %d failed", len(unfinished), nFailed)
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

	addr, stop, err := startManager(ctx, mgrCfg, todo, ckptMgr)
	if err != nil {
		t.Fatalf("startManager: %v", err)
	}
	defer stop()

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
	if unfinished, nFailed := ckptMgr.unfinishedObjects(); nFailed != 0 || len(unfinished) != 2 {
		t.Fatalf("expected 2 unfinished and 0 failed, got %d unfinished, %d failed", len(unfinished), nFailed)
	}

	t.Run("manager stopped", func(t *testing.T) {
		o, _ := src.Head(ctx, "k1")
		todo := make(chan object.Object, 1)
		todo <- o
		close(todo)
		addr, stop, err := startManager(ctx, mgrCfg, todo, nil)
		if err != nil {
			t.Fatalf("startManager: %v", err)
		}
		dstBase, _ := object.CreateStorage("mem", "", "", "", "")
		dst := &multipartHookStore{
			ObjectStorage: dstBase,
			onUploadPart: func() {
				stop()
				http.DefaultClient.CloseIdleConnections()
				time.Sleep(1200 * time.Millisecond)
			},
		}
		workerCfg := newTestConfig()
		workerCfg.Threads, workerCfg.Manager = 1, addr
		if err := Sync(context.Background(), src, dst, workerCfg); !errors.Is(err, context.Canceled) {
			t.Fatalf("expected context.Canceled, got %v", err)
		}
		if p, c, a := dst.parts.Load(), dst.completes.Load(), dst.aborts.Load(); p != 1 || c != 0 || a != 1 {
			t.Fatalf("got %d parts, %d completes, %d aborts", p, c, a)
		}
	})
}

func ensureSyncBars() {
	if handled != nil && copied != nil && copiedBytes != nil && skipped != nil && skippedBytes != nil {
		return
	}
	progress := utils.NewProgress(true)
	handled = progress.AddCountBar("Scanned objects", 0)
	copied = progress.AddCountSpinner("Copied objects")
	copiedBytes = progress.AddByteSpinner("Copied bytes")
	skipped = progress.AddCountSpinner("Skipped objects")
	skippedBytes = progress.AddByteSpinner("Skipped bytes")
}

func writeWorkerCommands(t *testing.T, dir, ssh string) {
	t.Helper()
	if strings.Contains(ssh, "python") {
		py, err := exec.LookPath("python3")
		if err != nil {
			if _, statErr := os.Stat("/usr/bin/python3"); statErr != nil {
				t.Skip("python3 is not available")
			}
			py = "/usr/bin/python3"
		}
		ssh = strings.Replace(ssh, "#!/usr/bin/python3", "#!"+py, 1)
	}
	for name, body := range map[string]string{
		"rsync": "#!/bin/sh\nexit 0\n",
		"scp":   "#!/bin/sh\nexit 0\n",
		"ssh":   ssh,
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o755); err != nil {
			t.Fatal(err)
		}
	}
}

func TestRemoteWorkerDrainsBeforeShutdown(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("requires a POSIX shell")
	}
	ensureSyncBars()
	oldArgs := os.Args
	t.Cleanup(func() { os.Args = oldArgs })
	os.Args = []string{"./juicefs", "sync", "src", "dst"}
	dir := t.TempDir()
	t.Setenv("PATH", dir)
	writeWorkerCommands(t, dir, `#!/usr/bin/python3
import json, sys, time, urllib.request
args = sys.argv[1:]
addr = None
for i, arg in enumerate(args):
    if arg == "--manager" and i + 1 < len(args):
        addr = args[i + 1]
open(sys.argv[0] + ".args", "w").write("\n".join(args))
if not addr:
    sys.exit(2)
body = b""
for _ in range(50):
    try:
        with urllib.request.urlopen("http://%s/fetch" % addr, timeout=5) as resp:
            body = resp.read()
        break
    except Exception:
        time.sleep(0.05)
else:
    sys.exit(3)
open(sys.argv[0] + ".job", "wb").write(body)
if body.strip() in (b"", b"[]", b"null"):
    sys.exit(0)
time.sleep(1.2)
stats = json.dumps({"completed_keys": ["k"]}).encode()
req = urllib.request.Request("http://%s/stats" % addr, data=stats, method="POST")
with urllib.request.urlopen(req, timeout=5) as resp:
    resp.read()
open(sys.argv[0] + ".stats", "w").write("ok")
`)
	src, _ := object.CreateStorage("mem", "", "", "", "")
	dst, _ := object.CreateStorage("mem", "", "", "", "")
	cfg := newTestConfig()
	cfg.Workers = []string{"worker"}
	cfg.ManagerAddr = "127.0.0.1:0"
	cfg.SetClusterStorage("src", "dst")
	ckpt := NewCheckpointManager(src, dst, cfg)
	ckpt.AddPendingKey("", &obj{key: "k", size: 1})
	tasks := make(chan object.Object, 1)
	tasks <- &obj{key: "k", size: 1}
	mgrCtx, cancel := context.WithCancel(context.Background())
	defer cancel()
	addr, stop, err := startManager(mgrCtx, cfg, tasks, ckpt)
	if err != nil {
		t.Fatal(err)
	}
	defer stop()
	var wg sync.WaitGroup
	launchWorker(mgrCtx, addr, cfg, &wg)
	job := filepath.Join(dir, "ssh.job")
	deadline := time.Now().Add(5 * time.Second)
	for {
		if b, err := os.ReadFile(job); err == nil && len(bytes.TrimSpace(b)) > 2 {
			break
		}
		if time.Now().After(deadline) {
			args, _ := os.ReadFile(filepath.Join(dir, "ssh.args"))
			t.Fatalf("worker did not fetch a job, args=%s", args)
		}
		time.Sleep(10 * time.Millisecond)
	}
	start := time.Now()
	cancel()
	wg.Wait()
	elapsed := time.Since(start)
	if _, err := os.Stat(filepath.Join(dir, "ssh.stats")); err != nil {
		t.Fatalf("wait returned after %s without remote stats: %v", elapsed, err)
	}
	if elapsed < time.Second {
		t.Fatalf("ssh ended before the in-flight copy reported stats: %s", elapsed)
	}
	if elapsed > 5*time.Second {
		t.Fatalf("remote drain took %s", elapsed)
	}
	state := ckpt.checkpoint.PrefixState[""]
	if state == nil {
		t.Fatal("prefix state missing")
	}
	state.RLock()
	_, pending := state.PendingKeys["k"]
	state.RUnlock()
	if pending {
		t.Fatal("remote completion was not recorded before shutdown returned")
	}
	if cfg.workerActivity.unconfirmed.Load() != 0 {
		t.Fatal("ssh that exited by itself was not a confirmed remote exit")
	}
}

func TestSilentRemoteWorkerShutdownIsBounded(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("requires a POSIX shell")
	}
	oldArgs := os.Args
	t.Cleanup(func() { os.Args = oldArgs })
	os.Args = []string{"./juicefs", "sync", "src", "dst"}
	dir := t.TempDir()
	t.Setenv("PATH", dir)
	writeWorkerCommands(t, dir, `#!/usr/bin/python3
import sys, time, urllib.request
args = sys.argv[1:]
addr = None
for i, arg in enumerate(args):
    if arg == "--manager" and i + 1 < len(args):
        addr = args[i + 1]
if not addr:
    sys.exit(2)
for _ in range(50):
    try:
        with urllib.request.urlopen("http://%s/fetch" % addr, timeout=5) as resp:
            body = resp.read()
        open(sys.argv[0] + ".job", "wb").write(body)
        break
    except Exception:
        time.sleep(0.05)
else:
    sys.exit(3)
time.sleep(30)
`)
	cfg := newTestConfig()
	cfg.Workers = []string{"worker"}
	cfg.ManagerAddr = "127.0.0.1:0"
	cfg.SetClusterStorage("src", "dst")
	cfg.workerActivity = &workerActivity{idleFor: 300 * time.Millisecond}
	tasks := make(chan object.Object, 1)
	tasks <- &obj{key: "k", size: 1}
	mgrCtx, cancel := context.WithCancel(context.Background())
	defer cancel()
	addr, stop, err := startManager(mgrCtx, cfg, tasks, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer stop()
	var wg sync.WaitGroup
	launchWorker(mgrCtx, addr, cfg, &wg)
	deadline := time.Now().Add(5 * time.Second)
	for {
		if _, err := os.Stat(filepath.Join(dir, "ssh.job")); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("worker did not fetch a job")
		}
		time.Sleep(10 * time.Millisecond)
	}
	start := time.Now()
	cancel()
	wg.Wait()
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("silent worker blocked shutdown for %s", elapsed)
	}
}

func TestCancelRemoteWorkerDetachedStderr(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("requires a POSIX shell")
	}
	oldArgs := os.Args
	t.Cleanup(func() { os.Args = oldArgs })
	os.Args = []string{"./juicefs", "sync", "src", "dst"}
	dir := t.TempDir()
	t.Setenv("PATH", dir)
	writeWorkerCommands(t, dir, `#!/usr/bin/python3
import os, sys, time
child = sys.argv[0] + ".child"
if os.fork() == 0:
    os.setsid()
    open(child, "w").write(str(os.getpid()))
    time.sleep(30)
    os._exit(0)
open(sys.argv[0] + ".started", "w").write("1")
time.sleep(30)
`)
	t.Cleanup(func() {
		b, err := os.ReadFile(filepath.Join(dir, "ssh.child"))
		if err != nil {
			return
		}
		var pid int
		if _, err := fmt.Sscanf(strings.TrimSpace(string(b)), "%d", &pid); err == nil && pid > 0 {
			if proc, err := os.FindProcess(pid); err == nil {
				_ = proc.Kill()
			}
		}
	})
	config := &Config{Workers: []string{"worker"}}
	config.SetClusterStorage("src", "dst")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var wg sync.WaitGroup
	launchWorker(ctx, "127.0.0.1:9", config, &wg)
	deadline := time.Now().Add(5 * time.Second)
	for {
		if _, err := os.Stat(filepath.Join(dir, "ssh.started")); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("worker command did not start")
		}
		time.Sleep(10 * time.Millisecond)
	}
	start := time.Now()
	cancel()
	wg.Wait()
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("detached stderr holder blocked shutdown for %s", elapsed)
	}
}

func TestRemoteStatsDoNotHoldShutdown(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("requires a POSIX shell")
	}
	oldArgs := os.Args
	t.Cleanup(func() { os.Args = oldArgs })
	os.Args = []string{"./juicefs", "sync", "src", "dst"}
	dir := t.TempDir()
	t.Setenv("PATH", dir)
	writeWorkerCommands(t, dir, `#!/usr/bin/python3
import json, sys, time, urllib.request
args = sys.argv[1:]
addr = None
for i, arg in enumerate(args):
    if arg == "--manager" and i + 1 < len(args):
        addr = args[i + 1]
if not addr:
    sys.exit(2)
for _ in range(50):
    try:
        with urllib.request.urlopen("http://%s/fetch" % addr, timeout=5) as resp:
            open(sys.argv[0] + ".job", "wb").write(resp.read())
        break
    except Exception:
        time.sleep(0.05)
else:
    sys.exit(3)
deadline = time.time() + 30
while time.time() < deadline:
    try:
        req = urllib.request.Request("http://%s/stats" % addr, data=b"{}", method="POST")
        with urllib.request.urlopen(req, timeout=5) as resp:
            resp.read()
    except Exception:
        pass
    time.sleep(0.05)
`)
	cfg := newTestConfig()
	cfg.Workers = []string{"worker"}
	cfg.ManagerAddr = "127.0.0.1:0"
	cfg.SetClusterStorage("src", "dst")
	cfg.workerActivity = &workerActivity{idleFor: 300 * time.Millisecond}
	tasks := make(chan object.Object, 1)
	tasks <- &obj{key: "k", size: 1}
	mgrCtx, cancel := context.WithCancel(context.Background())
	defer cancel()
	addr, stop, err := startManager(mgrCtx, cfg, tasks, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer stop()
	var wg sync.WaitGroup
	launchWorker(mgrCtx, addr, cfg, &wg)
	deadline := time.Now().Add(5 * time.Second)
	for {
		if _, err := os.Stat(filepath.Join(dir, "ssh.job")); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("worker did not fetch a job")
		}
		time.Sleep(10 * time.Millisecond)
	}
	start := time.Now()
	cancel()
	wg.Wait()
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("stats kept the remote session open for %s", elapsed)
	}
	if cfg.workerActivity.unconfirmed.Load() == 0 {
		t.Fatal("killing ssh after the idle budget was treated as a confirmed remote exit")
	}
}

func TestCancelCheckpointRequiresRemoteExit(t *testing.T) {
	src, _ := object.CreateStorage("mem", "ckpt-src-unconfirmed", "", "", "")
	dst, _ := object.CreateStorage("mem", "ckpt-dst-unconfirmed", "", "", "")
	cfg := newTestConfig()
	cfg.Workers = []string{"w"}
	cfg.workerActivity = &workerActivity{}
	mgr := NewCheckpointManager(src, dst, cfg)
	if err := mgr.Save(mgr.checkpoint); err != nil {
		t.Fatal(err)
	}
	cfg.workerActivity.unconfirmed.Store(1)
	persistCancelCheckpoint(cfg, mgr)
	if _, err := mgr.Load(); err != nil {
		t.Fatalf("cancel discarded an existing checkpoint without remote confirmation: %v", err)
	}

	src, _ = object.CreateStorage("mem", "ckpt-src-confirmed", "", "", "")
	dst, _ = object.CreateStorage("mem", "ckpt-dst-confirmed", "", "", "")
	cfg = newTestConfig()
	cfg.Workers = []string{"w"}
	cfg.workerActivity = &workerActivity{}
	mgr = NewCheckpointManager(src, dst, cfg)
	persistCancelCheckpoint(cfg, mgr)
	if _, err := mgr.Load(); err != nil {
		t.Fatalf("confirmed remote exit should save a checkpoint: %v", err)
	}
}

func TestDryCancelKeepsCheckpoint(t *testing.T) {
	src, _ := object.CreateStorage("mem", "ckpt-src-dry-cancel", "", "", "")
	dst, _ := object.CreateStorage("mem", "ckpt-dst-dry-cancel", "", "", "")
	cfg := newTestConfig()
	cfg.Workers = []string{"w"}
	cfg.workerActivity = &workerActivity{}
	mgr := NewCheckpointManager(src, dst, cfg)
	mgr.AddPendingKey("", &obj{key: "keep", size: 1})
	if err := mgr.Save(mgr.checkpoint); err != nil {
		t.Fatal(err)
	}
	before := readCheckpoint(t, dst, mgr.checkpointKey)
	cfg.Dry = true
	cfg.workerActivity.unconfirmed.Store(1)
	persistCancelCheckpoint(cfg, mgr)
	after := readCheckpoint(t, dst, mgr.checkpointKey)
	if !bytes.Equal(before, after) {
		t.Fatal("dry cancel saved or deleted the existing checkpoint")
	}
	loaded, err := mgr.Load()
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := loaded.PrefixState[""].PendingKeys["keep"]; !ok {
		t.Fatal("dry cancel dropped pending checkpoint state")
	}
}

func readCheckpoint(t *testing.T, store object.ObjectStorage, key string) []byte {
	t.Helper()
	r, err := store.Get(ctx, key, 0, -1)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	data, err := io.ReadAll(r)
	if err != nil {
		t.Fatal(err)
	}
	return data
}
