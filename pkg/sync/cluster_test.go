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
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	_ "net/http/pprof"
	"os"
	"os/user"
	"strconv"
	"strings"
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

type headViewStore struct {
	object.ObjectStorage
	mtime func(time.Time) time.Time
	link  bool
}

func (s headViewStore) Head(ctx context.Context, key string) (object.Object, error) {
	o, err := s.ObjectStorage.Head(ctx, key)
	if err != nil {
		return nil, err
	}
	m := map[string]interface{}{"key": o.Key(), "size": float64(o.Size()), "mtime": strconv.FormatInt(s.mtime(o.Mtime()).UnixNano(), 10), "isdir": o.IsDir(), "isSymlink": s.link, "mode": float64(0644), "owner": "", "group": ""}
	return object.UnmarshalObject(m), nil
}

func TestCheckRetrySourceWithoutReadlink(t *testing.T) {
	config := newTestConfig()
	mem, _ := object.CreateStorage("mem", "retry-head-src", "", "", "")
	if err := mem.Put(ctx, "a", strings.NewReader("data")); err != nil {
		t.Fatal(err)
	}
	listed, err := mem.Head(ctx, "a")
	if err != nil {
		t.Fatal(err)
	}
	same := func(m time.Time) time.Time { return m }
	ceil := func(m time.Time) time.Time { return m.Add(time.Second - 1).Truncate(time.Second) }

	linked := headViewStore{mem, same, true}
	config.Links = false
	if err := checkRetrySource(ctx, linked, listed, config); err != nil {
		t.Fatalf("followed link: %s", err)
	}
	config.Links = true
	if err := checkRetrySource(ctx, linked, listed, config); err == nil {
		t.Fatal("expect an error for a file replaced by a link")
	}

	rounded := headViewStore{mem, ceil, false}
	for i := 0; i < 2; i++ {
		if err := checkRetrySource(ctx, rounded, listed, config); (err == nil) != (i == 0) {
			t.Fatalf("rounded Head time, round %d: %v", i, err)
		}
		time.Sleep(time.Millisecond)
		if err := mem.Put(ctx, "a", strings.NewReader("DATA")); err != nil {
			t.Fatal(err)
		}
	}
}

type abortStore struct {
	object.ObjectStorage
	aborted *[]string
}

func (s abortStore) AbortUpload(ctx context.Context, key, uploadID string) {
	*s.aborted = append(*s.aborted, key+":"+uploadID)
}

type badLinkStore struct{ object.ObjectStorage }

func (s badLinkStore) Readlink(name string) (string, error) {
	return "", errors.New("connection lost")
}

func (s badLinkStore) Symlink(oldName, newName string) error { return utils.ErrNotSUP }

type extLinkStore struct{ object.ObjectStorage }

func (s extLinkStore) Head(ctx context.Context, key string) (object.Object, error) {
	return nil, utils.ErrExtlink
}

func (s extLinkStore) Readlink(name string) (string, error) {
	return s.ObjectStorage.(object.SupportSymlink).Readlink(name)
}

func (s extLinkStore) Symlink(oldName, newName string) error { return utils.ErrNotSUP }

func TestCheckRetrySourceFailedLookup(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir() + "/"
	src, err := object.CreateStorage("file", dir, "", "", "")
	if err != nil {
		t.Fatal(err)
	}
	if err := src.Put(ctx, "file", strings.NewReader("data")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("file", dir+"link"); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("nowhere", dir+"dangling"); err != nil {
		t.Fatal(err)
	}
	file, err := src.Head(ctx, "file")
	if err != nil {
		t.Fatal(err)
	}
	link, err := src.Head(ctx, "link")
	if err != nil {
		t.Fatal(err)
	}
	listed := object.NewSymlink("dangling", "nowhere")

	bad := badLinkStore{src}
	for _, links := range []bool{false, true} {
		config := &Config{Links: links}
		if err := checkRetrySource(ctx, bad, withSize(file, file.Size()), config); err != nil {
			t.Fatalf("unchanged file, links %v: %s", links, err)
		}
		if err := checkRetrySource(ctx, bad, withSize(link, link.Size()), config); err == nil {
			t.Fatalf("expect a failed readlink to fail a link, links %v", links)
		}
		for _, size := range []int64{listed.Size(), markDeleteSrc} {
			err := checkRetrySource(ctx, bad, withSize(listed, size), config)
			if err == nil || errors.Is(err, errSourceGone) {
				t.Fatalf("expect a failed readlink to fail a dangling link, links %v, got %v", links, err)
			}
		}
		err := checkRetrySource(ctx, extLinkStore{src}, withSize(file, file.Size()), config)
		if err == nil || errors.Is(err, errSourceGone) {
			t.Fatalf("expect an external ancestor to fail the check, links %v, got %v", links, err)
		}
		if err := checkRetrySource(ctx, extLinkStore{src}, withSize(file, markDeleteDst), config); err == nil {
			t.Fatalf("expect an external ancestor to fail the delete check, links %v", links)
		}
	}
	if err := checkRetrySource(ctx, extLinkStore{src}, withSize(object.NewSymlink("link", "file"), 4), &Config{}); err != nil {
		t.Fatalf("a listed external link is left to the worker: %s", err)
	}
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

	for _, c := range []struct {
		name    string
		resume  bool
		marker  int64
		config  func(*Config)
		content string
	}{
		{"delete-src-after", false, 0, func(c *Config) { c.DeleteSrcAfter = true }, "recreated source"},
		{"delete-src", false, markDeleteSrc, func(c *Config) { c.DeleteSrc = true }, "recreated source"},
		{"checksum", false, markChecksum, func(c *Config) { c.CheckAll, c.DeleteSrc = true, true }, "recreated source"},
		{"same size", false, markDeleteSrc, func(c *Config) { c.DeleteSrc = true }, "newdata"},
		{"resumed delete-src-after", true, 0, func(c *Config) { c.DeleteSrcAfter = true }, "recreated source"},
		{"resumed delete-src", true, markDeleteSrc, func(c *Config) { c.DeleteSrc = true }, "recreated source"},
	} {
		t.Run("keep changed source: "+c.name, func(t *testing.T) {
			src, dst, mgr, config := setup("retry-changed-"+c.name, 5, 0)
			c.config(config)
			if config.CheckAll {
				p := utils.NewProgress(true)
				checked = p.AddCountSpinner("Checked objects")
				checkedBytes = p.AddByteSpinner("Checked bytes")
			}
			if err := dst.Put(ctx, "lost", strings.NewReader("olddata")); err != nil {
				t.Fatal(err)
			}
			if err := src.Put(ctx, "lost", strings.NewReader("olddata")); err != nil {
				t.Fatal(err)
			}
			o, err := src.Head(ctx, "lost")
			if err != nil {
				t.Fatal(err)
			}
			data, err := json.Marshal(object.MarshalObject(o))
			if err != nil {
				t.Fatal(err)
			}
			var m map[string]interface{}
			if err := json.Unmarshal(data, &m); err != nil {
				t.Fatal(err)
			}
			m["mtime"] = "1000000000"
			task := object.UnmarshalObject(m)
			if c.marker != 0 {
				task = withSize(task, c.marker)
			}
			mgr.AddPendingKey("", task)
			handled.IncrInt64(4)
			if err := src.Put(ctx, "lost", strings.NewReader(c.content)); err != nil {
				t.Fatal(err)
			}

			if c.resume {
				mgr.MarkListDone("")
				mgr.GetOrCreatePrefixState("").isNew = false
				handled.SetTotal(4)
				tasks := make(chan object.Object, 1)
				restorePrefixFromCheckpoint(ctx, tasks, src, dst, "", config, mgr)
				close(tasks)
				worker(ctx, tasks, src, dst, config, mgr, mgr)
			} else {
				retryUnfinished(ctx, src, dst, config, mgr, 0)
			}

			assertContent(t, src, "lost", c.content)
			assertContent(t, dst, "lost", "olddata")
			if n := failed.Current(); n != 1 {
				t.Fatalf("expect 1 failed, got %d", n)
			}
			incrHandled(0)
			if handled.Current() != handled.GetTotal() {
				t.Fatalf("handled %d != total %d", handled.Current(), handled.GetTotal())
			}
			if state := mgr.GetOrCreatePrefixState(""); state.FailedKeys["lost"] == nil {
				t.Fatalf("expect lost in failed keys, got %v", state.FailedKeys)
			}
		})
	}

	for _, resume := range []bool{false, true} {
		for _, c := range []struct {
			name   string
			marker int64
			config func(*Config)
		}{
			{"copy", 0, func(c *Config) {}},
			{"delete-src-after", 0, func(c *Config) { c.DeleteSrcAfter = true }},
			{"delete-src", markDeleteSrc, func(c *Config) { c.DeleteSrc = true }},
			{"checksum", markChecksum, func(c *Config) { c.CheckAll = true }},
			{"permissions", markCopyPerms, func(c *Config) { c.Perms = true }},
		} {
			t.Run(fmt.Sprintf("skip missing source: %s, resume %v", c.name, resume), func(t *testing.T) {
				src, dst, mgr, config := setup(fmt.Sprintf("retry-missing-%s-%v", c.name, resume), 5, 0)
				c.config(config)
				if err := src.Put(ctx, "lost", strings.NewReader("")); err != nil {
					t.Fatal(err)
				}
				task, err := src.Head(ctx, "lost")
				if err != nil {
					t.Fatal(err)
				}
				if c.marker != 0 {
					task = withSize(task, c.marker)
				}
				mgr.AddPendingKey("", task)
				mgr.EnsureMultipartUploadState("lost", 5<<30, task.Mtime(), 8<<20, &object.MultipartUpload{UploadID: "upload-id", MinPartSize: 5 << 20, MaxCount: 10000})
				var aborted []string
				dst = abortStore{dst, &aborted}
				handled.IncrInt64(4)
				if err := src.Delete(ctx, "lost"); err != nil {
					t.Fatal(err)
				}
				if err := dst.Put(ctx, "lost", strings.NewReader("olddata")); err != nil {
					t.Fatal(err)
				}

				if resume {
					mgr.MarkListDone("")
					mgr.GetOrCreatePrefixState("").isNew = false
					handled.SetTotal(4)
					tasks := make(chan object.Object, 1)
					restorePrefixFromCheckpoint(ctx, tasks, src, dst, "", config, mgr)
					close(tasks)
					worker(ctx, tasks, src, dst, config, mgr, mgr)
				} else {
					retryUnfinished(ctx, src, dst, config, mgr, 0)
				}

				assertContent(t, dst, "lost", "olddata")
				if len(aborted) != 1 || aborted[0] != "lost:upload-id" || mgr.recordedUploadID("lost") != "" {
					t.Fatalf("expect the recorded upload to be aborted and dropped, got %v", aborted)
				}
				if failed.Current() != 0 || skipped.Current() != 1 {
					t.Fatalf("expect 0 failed and 1 skipped, got %d and %d", failed.Current(), skipped.Current())
				}
				if objs, n := mgr.unfinishedObjects(); len(objs) != 0 || n != 0 {
					t.Fatalf("expect no unfinished objects, got %d (%d failed)", len(objs), n)
				}
			})
		}
	}

	for _, c := range []struct {
		name            string
		links           bool
		before, after   string
		marker          int64
		expected        string
		failed, deleted int64
	}{
		{"same link", true, "nowhere", "nowhere", 0, "", 0, 1},
		{"changed link", true, "nowhere", "elsewhere", 0, "elsewhere", 1, 0},
		{"changed deleted link", true, "nowhere", "elsewhere", markDeleteSrc, "elsewhere", 1, 0},
		{"changed dangling link without --links", false, "nowhere", "elsewhere", markDeleteSrc, "elsewhere", 1, 0},
		{"file replaced by link", true, "", "nowhere", 0, "nowhere", 1, 0},
		{"file replaced by link without --links", false, "", "nowhere", 0, "nowhere", 1, 0},
		{"deleted file replaced by link", true, "", "nowhere", markDeleteSrc, "nowhere", 1, 0},
		{"deleted file replaced by link without --links", false, "", "nowhere", markDeleteSrc, "nowhere", 1, 0},
	} {
		t.Run("links: "+c.name, func(t *testing.T) {
			_, _, _, config := setup("retry-links", 5, 0)
			config.Links = c.links
			config.DeleteSrcAfter = true
			srcDir := t.TempDir() + "/"
			src, err := object.CreateStorage("file", srcDir, "", "", "")
			if err != nil {
				t.Fatal(err)
			}
			dst, err := object.CreateStorage("file", t.TempDir()+"/", "", "", "")
			if err != nil {
				t.Fatal(err)
			}
			mgr := NewCheckpointManager(src, dst, config)
			var task object.Object
			if c.before != "" {
				task = object.NewSymlink("lost", c.before)
			} else {
				if err := src.Put(ctx, "lost", strings.NewReader("olddata")); err != nil {
					t.Fatal(err)
				}
				if task, err = src.Head(ctx, "lost"); err != nil {
					t.Fatal(err)
				}
				if err := os.Remove(srcDir + "lost"); err != nil {
					t.Fatal(err)
				}
			}
			if c.marker != 0 {
				task = withSize(task, c.marker)
			}
			mgr.AddPendingKey("", task)
			handled.IncrInt64(4)
			if err := os.Symlink(c.after, srcDir+"lost"); err != nil {
				t.Fatal(err)
			}

			retryUnfinished(ctx, src, dst, config, mgr, 0)

			if target, _ := os.Readlink(srcDir + "lost"); target != c.expected {
				t.Fatalf("expect link to %q in src, got %q", c.expected, target)
			}
			if failed.Current() != c.failed || deleted.Current() != c.deleted {
				t.Fatalf("expect %d failed and %d deleted, got %d and %d", c.failed, c.deleted, failed.Current(), deleted.Current())
			}
		})
	}

	t.Run("single link recorded with its target", func(t *testing.T) {
		_, _, _, config := setup("retry-single-link", 5, 0)
		config.Links = true
		srcDir := t.TempDir() + "/"
		src, err := object.CreateStorage("file", srcDir, "", "", "")
		if err != nil {
			t.Fatal(err)
		}
		for name, data := range map[string]string{"target": "olddata", "replacement": "recreated source"} {
			if err := os.WriteFile(srcDir+name, []byte(data), 0644); err != nil {
				t.Fatal(err)
			}
		}
		if err := os.Symlink("target", srcDir+"lost"); err != nil {
			t.Fatal(err)
		}
		task, err := src.Head(ctx, "lost")
		if err != nil {
			t.Fatal(err)
		}
		if err := checkRetrySource(ctx, src, task, config); err != nil {
			t.Fatalf("unchanged link: %s", err)
		}
		if err := os.Remove(srcDir + "lost"); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink("replacement", srcDir+"lost"); err != nil {
			t.Fatal(err)
		}
		if err := checkRetrySource(ctx, src, task, config); err == nil {
			t.Fatal("expect an error for a changed link")
		}
	})

	for _, resume := range []bool{false, true} {
		for _, c := range []struct {
			name   string
			source string
			kept   bool
		}{
			{"source absent", "", false},
			{"source exists", "file", true},
			{"source is a dangling link", "link", true},
			{"source link lookup fails", "badlink", true},
		} {
			t.Run(fmt.Sprintf("delete-dst: %s, resume %v", c.name, resume), func(t *testing.T) {
				_, _, _, config := setup("retry-delete-dst", 5, 0)
				config.DeleteDst = true
				srcDir, dstDir := t.TempDir()+"/", t.TempDir()+"/"
				src, err := object.CreateStorage("file", srcDir, "", "", "")
				if err != nil {
					t.Fatal(err)
				}
				dst, err := object.CreateStorage("file", dstDir, "", "", "")
				if err != nil {
					t.Fatal(err)
				}
				mgr := NewCheckpointManager(src, dst, config)
				if err := dst.Put(ctx, "lost", strings.NewReader("olddata")); err != nil {
					t.Fatal(err)
				}
				o, err := dst.Head(ctx, "lost")
				if err != nil {
					t.Fatal(err)
				}
				mgr.AddPendingKey("", withSize(o, markDeleteDst))
				handled.IncrInt64(4)
				switch c.source {
				case "file":
					err = src.Put(ctx, "lost", strings.NewReader("newdata"))
				case "link":
					err = os.Symlink("nowhere", srcDir+"lost")
				case "badlink":
					err = os.Symlink("nowhere", srcDir+"lost")
					src = badLinkStore{src}
				}
				if err != nil {
					t.Fatal(err)
				}

				if resume {
					mgr.MarkListDone("")
					mgr.GetOrCreatePrefixState("").isNew = false
					handled.SetTotal(4)
					tasks := make(chan object.Object, 1)
					restorePrefixFromCheckpoint(ctx, tasks, src, dst, "", config, mgr)
					close(tasks)
					worker(ctx, tasks, src, dst, config, mgr, mgr)
				} else {
					retryUnfinished(ctx, src, dst, config, mgr, 0)
				}

				_, err = dst.Head(ctx, "lost")
				if kept := err == nil; kept != c.kept {
					t.Fatalf("expect kept %v in dst, got %v", c.kept, kept)
				}
				if state := mgr.GetOrCreatePrefixState(""); (state.FailedKeys["lost"] != nil) != c.kept {
					t.Fatalf("unexpected failed keys %v", state.FailedKeys)
				}
			})
		}
	}

	t.Run("links compared by record kind", func(t *testing.T) {
		_, _, _, config := setup("retry-link-kind", 5, 0)
		config.Links = true
		srcDir := t.TempDir() + "/"
		src, err := object.CreateStorage("file", srcDir, "", "", "")
		if err != nil {
			t.Fatal(err)
		}
		for name, mtime := range map[string]int64{"olddata": 1000, "replacement": 2000, "11 bytes xx": 3000} {
			if err := os.WriteFile(srcDir+name, []byte("11 bytes xx"), 0644); err != nil {
				t.Fatal(err)
			}
			if err := os.Chtimes(srcDir+name, time.Unix(mtime, 0), time.Unix(mtime, 0)); err != nil {
				t.Fatal(err)
			}
		}
		relink := func(target string) {
			_ = os.Remove(srcDir + "lost")
			if err := os.Symlink(target, srcDir+"lost"); err != nil {
				t.Fatal(err)
			}
		}
		relink("olddata")
		single, err := src.Head(ctx, "lost")
		if err != nil {
			t.Fatal(err)
		}
		relink("replacement")
		if err := checkRetrySource(ctx, src, withSize(single, markDeleteSrc), config); err == nil {
			t.Fatal("expect an error for a link whose length equals the old referent size")
		}
		listed := object.NewSymlink("lost", "olddata")
		relink("11 bytes xx")
		if err := checkRetrySource(ctx, src, listed, config); err == nil {
			t.Fatal("expect an error for a listed link with a different length")
		}
		config.Links = false
		if err := os.Remove(srcDir + "lost"); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(srcDir+"lost", []byte("olddata"), 0644); err != nil {
			t.Fatal(err)
		}
		cur, err := src.Head(ctx, "lost")
		if err != nil {
			t.Fatal(err)
		}
		m := object.MarshalObject(object.NewSymlink("lost", "olddata"))
		m["mtime"] = fmt.Sprint(cur.Mtime().UnixNano())
		m["size"], m["mode"] = float64(7), float64(m["mode"].(os.FileMode))
		if err := checkRetrySource(ctx, src, withSize(object.UnmarshalObject(m), markDeleteSrc), config); err == nil {
			t.Fatal("expect an error for a listed link replaced by a file without --links")
		}
	})

	t.Run("do not delete a source which cannot be found", func(t *testing.T) {
		src, dst, mgr, config := setup("retry-unseen", 5, 0)
		config.DeleteSrc = true
		add(t, src, mgr, "done", "lost")
		mgr.MarkCompleted("done")
		o, err := src.Head(ctx, "lost")
		if err != nil {
			t.Fatal(err)
		}
		mgr.AddPendingKey("", withSize(o, markDeleteSrc))
		handled.IncrInt64(4)

		retryUnfinished(ctx, missingHeadStore{src}, dst, config, mgr, 0)

		assertDstHasKeys(t, src, "lost")
		if objs, _ := mgr.unfinishedObjects(); len(objs) != 0 || failed.Current() != 0 {
			t.Fatalf("expect nothing unfinished or failed, got %d (%d failed)", len(objs), failed.Current())
		}
		incrHandled(0)
		if handled.Current() != handled.GetTotal() {
			t.Fatalf("handled %d != total %d", handled.Current(), handled.GetTotal())
		}
	})

	t.Run("directory replaced by file", func(t *testing.T) {
		_, _, _, config := setup("retry-dir", 5, 0)
		srcDir := t.TempDir() + "/"
		src, err := object.CreateStorage("file", srcDir, "", "", "")
		if err != nil {
			t.Fatal(err)
		}
		if err := os.Mkdir(srcDir+"lost", 0755); err != nil {
			t.Fatal(err)
		}
		task, err := src.Head(ctx, "lost/")
		if err != nil {
			t.Fatal(err)
		}
		if err := checkRetrySource(ctx, src, task, config); err != nil {
			t.Fatalf("unchanged directory: %s", err)
		}
		if err := os.Remove(srcDir + "lost"); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(srcDir+"lost", []byte("newdata"), 0644); err != nil {
			t.Fatal(err)
		}
		if err := checkRetrySource(ctx, src, task, config); err == nil {
			t.Fatal("expect an error for a directory replaced by a file")
		}
	})

	t.Run("source metadata", func(t *testing.T) {
		mem, _, _, config := setup("retry-head", 5, 0)
		if err := mem.Put(ctx, "lost", strings.NewReader("olddata")); err != nil {
			t.Fatal(err)
		}
		task, err := mem.Head(ctx, "lost")
		if err != nil {
			t.Fatal(err)
		}
		noMtime := headStore{mem, func(o object.Object) object.Object {
			time.Sleep(time.Millisecond)
			return &nowObject{o, time.Now().Add(time.Hour)}
		}}
		if err := checkRetrySource(ctx, noMtime, withSize(task, markDeleteSrc), config); err != nil {
			t.Fatalf("storage without mtime: %s", err)
		}
		if err := mem.Put(ctx, "lost", strings.NewReader("recreated source")); err != nil {
			t.Fatal(err)
		}
		if err := checkRetrySource(ctx, noMtime, withSize(task, markDeleteSrc), config); err == nil {
			t.Fatal("expect an error for a different size")
		}
		if err := checkRetrySource(ctx, mem, withSize(task, markCopyPerms), config); err == nil {
			t.Fatal("expect an error for changed permissions task")
		}
		noHead := headStore{mem, func(object.Object) object.Object { return nil }}
		if err := checkRetrySource(ctx, noHead, task, config); err == nil {
			t.Fatal("expect an error without metadata")
		}
	})

	t.Run("saved size", func(t *testing.T) {
		src, _, mgr, config := setup("retry-saved", 5, 0)
		if err := src.Put(ctx, "lost", strings.NewReader("olddata")); err != nil {
			t.Fatal(err)
		}
		o, err := src.Head(ctx, "lost")
		if err != nil {
			t.Fatal(err)
		}
		mgr.AddPendingKey("", withSize(o, markDeleteSrc))
		data, err := json.Marshal(mgr.GetOrCreatePrefixState(""))
		if err != nil {
			t.Fatal(err)
		}
		var state PrefixState
		if err := json.Unmarshal(data, &state); err != nil {
			t.Fatal(err)
		}
		task := state.PendingKeys["lost"]
		if task.Size() != markDeleteSrc || withoutSize(task).Size() != 7 {
			t.Fatalf("expect marker %d and size 7, got %d and %d", markDeleteSrc, task.Size(), withoutSize(task).Size())
		}
		if err := checkRetrySource(ctx, src, task, config); err != nil {
			t.Fatalf("unchanged source: %s", err)
		}
		if !bytes.Contains(data, []byte(`"size":-1`)) {
			t.Fatalf("expect the marker as size: %s", data)
		}
		data = bytes.Replace(data, []byte(`"osize":7,`), nil, 1)
		if err := json.Unmarshal(data, &state); err != nil {
			t.Fatal(err)
		}
		if err := checkRetrySource(ctx, src, state.PendingKeys["lost"], config); err == nil {
			t.Fatal("expect an error for a task saved without its size")
		}
	})

	t.Run("finish move when source is gone", func(t *testing.T) {
		for name, marker := range map[string]int64{"copy": 0, "delete": markDeleteSrc} {
			src, dst, mgr, config := setup("retry-gone-"+name, 5, 0)
			config.DeleteSrcAfter = true
			add(t, src, mgr, "done", "lost")
			mgr.MarkCompleted("done")
			if marker != 0 {
				o, err := src.Head(ctx, "lost")
				if err != nil {
					t.Fatal(err)
				}
				mgr.AddPendingKey("", withSize(o, marker))
			}
			handled.IncrInt64(4)
			if err := src.Delete(ctx, "lost"); err != nil {
				t.Fatal(err)
			}

			retryUnfinished(ctx, src, dst, config, mgr, 0)

			if objs, n := mgr.unfinishedObjects(); len(objs) != 0 || n != 0 || failed.Current() != 0 {
				t.Fatalf("%s: expect nothing unfinished or failed, got %d (%d failed)", name, len(objs), failed.Current())
			}
		}
	})
}

type missingHeadStore struct{ object.ObjectStorage }

func (s missingHeadStore) Head(context.Context, string) (object.Object, error) {
	return nil, os.ErrNotExist
}

type nowObject struct {
	object.Object
	now time.Time
}

func (o *nowObject) Mtime() time.Time { return o.now }

type headStore struct {
	object.ObjectStorage
	change func(object.Object) object.Object
}

func (s headStore) Head(ctx context.Context, key string) (object.Object, error) {
	o, err := s.ObjectStorage.Head(ctx, key)
	if err != nil {
		return nil, err
	}
	return s.change(o), nil
}

func assertContent(t *testing.T, store object.ObjectStorage, key, expected string) {
	t.Helper()
	r, err := store.Get(ctx, key, 0, -1)
	if err != nil {
		t.Fatalf("get %s from %s: %v", key, store, err)
	}
	defer r.Close()
	data, err := io.ReadAll(r)
	if err != nil {
		t.Fatalf("read %s from %s: %v", key, store, err)
	}
	if string(data) != expected {
		t.Fatalf("%s in %s: expected %q, got %q", key, store, expected, data)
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
