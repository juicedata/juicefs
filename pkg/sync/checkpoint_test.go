/*
 * JuiceFS, Copyright 2026 Juicedata, Inc.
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
	"encoding/json"
	"io"
	"math"
	"os"
	"reflect"
	"slices"
	"strings"
	gosync "sync"
	"testing"
	"time"

	"github.com/juicedata/juicefs/pkg/object"
)

func TestCheckpointManagerSaveAndLoad(t *testing.T) {
	srcStore, _ := object.CreateStorage("mem", "src", "", "", "")
	store, _ := object.CreateStorage("mem", "", "", "", "")
	if err := store.Put(ctx, "pending", bytes.NewReader([]byte("pending"))); err != nil {
		t.Fatalf("put pending object: %v", err)
	}
	pendingObj, err := store.Head(ctx, "pending")
	if err != nil {
		t.Fatalf("head pending object: %v", err)
	}

	manager := NewCheckpointManager(srcStore, store, nil)
	manager.statsUpdater = func(stats *CheckpointStats) {
		stats.Handled = 9
	}

	ckpt := &Checkpoint{
		PrefixState: map[string]*PrefixState{
			"prefix/": {
				ListDone:      true,
				LastListedKey: "pending",
				ListDepth:     1,
				PendingKeys: map[string]object.Object{
					"pending": pendingObj,
				},
				FailedKeys: make(map[string]object.Object),
			},
		},
		Config: &Config{
			Start:     "a",
			End:       "z",
			Include:   []string{"a*"},
			Exclude:   []string{"b*"},
			DeleteDst: true,
		},
		Stats: CheckpointStats{
			Copied: 3,
		},
	}

	beforeSave := time.Now()
	if err := manager.Save(ckpt); err != nil {
		t.Fatalf("save checkpoint: %v", err)
	}
	if ckpt.UpdatedAt.Before(beforeSave) {
		t.Fatalf("checkpoint UpdatedAt was not refreshed: %s", ckpt.UpdatedAt)
	}

	loader := NewCheckpointManager(srcStore, store, nil)
	loaded, err := loader.Load()
	if err != nil {
		t.Fatalf("load checkpoint: %v", err)
	}

	if loaded.Stats.Copied != 3 || loaded.Stats.Handled != 9 {
		t.Fatalf("unexpected checkpoint stats: %+v", loaded.Stats)
	}
	if loaded.Config == nil || loaded.Config.Start != "a" || loaded.Config.End != "z" || !loaded.Config.DeleteDst {
		t.Fatalf("unexpected loaded config: %+v", loaded.Config)
	}
	if !reflect.DeepEqual(loaded.Config.Include, []string{"a*"}) || !reflect.DeepEqual(loaded.Config.Exclude, []string{"b*"}) {
		t.Fatalf("unexpected loaded filters: include=%v exclude=%v", loaded.Config.Include, loaded.Config.Exclude)
	}
	if loader.checkpoint != loaded {
		t.Fatalf("checkpoint manager should keep loaded checkpoint")
	}

	state := loaded.PrefixState["prefix/"]
	if state == nil || !state.ListDone || state.LastListedKey != "pending" || state.ListDepth != 1 {
		t.Fatalf("unexpected loaded prefix state: %+v", state)
	}
	if len(state.PendingKeys) != 1 || state.PendingKeys["pending"] == nil {
		t.Fatalf("unexpected loaded pending keys: %+v", state.PendingKeys)
	}
}

func TestCheckpointManagerSaveDelayDeletes(t *testing.T) {
	srcStore, _ := object.CreateStorage("mem", "delay-delete-src", "", "", "")
	store, _ := object.CreateStorage("mem", "delay-delete-dst", "", "", "")

	srcDelayDelMu.Lock()
	savedSrcDelayDel := srcDelayDel
	srcDelayDel = []string{"src-dir-a"}
	srcDelayDelMu.Unlock()
	dstDelayDelMu.Lock()
	savedDstDelayDel := dstDelayDel
	dstDelayDel = []string{"dst-dir-a"}
	dstDelayDelMu.Unlock()
	t.Cleanup(func() {
		srcDelayDelMu.Lock()
		srcDelayDel = savedSrcDelayDel
		srcDelayDelMu.Unlock()
		dstDelayDelMu.Lock()
		dstDelayDel = savedDstDelayDel
		dstDelayDelMu.Unlock()
	})

	manager := NewCheckpointManager(srcStore, store, nil)
	if err := manager.Save(manager.checkpoint); err != nil {
		t.Fatalf("save initial checkpoint: %v", err)
	}

	srcDelayDelMu.Lock()
	srcDelayDel = append(srcDelayDel, "src-dir-b")
	srcDelayDelMu.Unlock()
	dstDelayDelMu.Lock()
	dstDelayDel = append(dstDelayDel, "dst-dir-b")
	dstDelayDelMu.Unlock()
	if err := manager.Save(manager.checkpoint); err != nil {
		t.Fatalf("save final checkpoint: %v", err)
	}

	loaded, err := NewCheckpointManager(srcStore, store, nil).Load()
	if err != nil {
		t.Fatalf("load checkpoint: %v", err)
	}
	if !reflect.DeepEqual(loaded.SrcDelayDel, []string{"src-dir-a", "src-dir-b"}) {
		t.Fatalf("unexpected source delayed deletes: %v", loaded.SrcDelayDel)
	}
	if !reflect.DeepEqual(loaded.DstDelayDel, []string{"dst-dir-a", "dst-dir-b"}) {
		t.Fatalf("unexpected destination delayed deletes: %v", loaded.DstDelayDel)
	}
}

func TestCheckpointManagerPrefixStateLifecycle(t *testing.T) {
	srcStore, _ := object.CreateStorage("mem", "src", "", "", "")
	store, _ := object.CreateStorage("mem", "", "", "", "")
	if err := store.Put(ctx, "prefix/file", bytes.NewReader([]byte("data"))); err != nil {
		t.Fatalf("put object: %v", err)
	}
	obj, err := store.Head(ctx, "prefix/file")
	if err != nil {
		t.Fatalf("head object: %v", err)
	}

	manager := NewCheckpointManager(srcStore, store, nil)
	manager.checkpoint = &Checkpoint{
		PrefixState: make(map[string]*PrefixState),
	}

	manager.AddPendingKey("prefix/", obj)

	state := manager.checkpoint.PrefixState["prefix/"]
	if state == nil {
		t.Fatalf("prefix state should be created")
	}
	if state.LastListedKey != "prefix/file" {
		t.Fatalf("unexpected last listed key: %s", state.LastListedKey)
	}
	if len(state.PendingKeys) != 1 || state.PendingKeys["prefix/file"] == nil {
		t.Fatalf("unexpected pending keys after AddPendingKey: %+v", state.PendingKeys)
	}
	prefix, ok := manager.keyPrefix.Load("prefix/file")
	if !ok || prefix.(string) != "prefix/" {
		t.Fatalf("unexpected key prefix mapping: %v %v", prefix, ok)
	}

	manager.MarkFailed("prefix/file")

	state = manager.checkpoint.PrefixState["prefix/"]
	if len(state.PendingKeys) != 0 || len(state.FailedKeys) != 1 || state.FailedKeys["prefix/file"] == nil {
		t.Fatalf("unexpected state after MarkFailed: pending=%v failed=%v", state.PendingKeys, state.FailedKeys)
	}

	manager.MarkCompleted("prefix/file")

	state = manager.checkpoint.PrefixState["prefix/"]
	if len(state.PendingKeys) != 0 || len(state.FailedKeys) != 0 {
		t.Fatalf("unexpected state after MarkCompleted: pending=%v failed=%v", state.PendingKeys, state.FailedKeys)
	}
	if _, ok := manager.keyPrefix.Load("prefix/file"); ok {
		t.Fatalf("key prefix mapping should be removed after completion")
	}

	manager.MarkListDone("prefix/")
	if _, ok := manager.checkpoint.PrefixState["prefix/"]; ok {
		t.Fatalf("empty completed prefix state should be removed")
	}
}

func TestCheckpointManagerUnfinishedObjects(t *testing.T) {
	src, _ := object.CreateStorage("mem", "unfinished-src", "", "", "")
	dst, _ := object.CreateStorage("mem", "unfinished-dst", "", "", "")
	putObjects(t, src, "a/x", "a/y", "stale/z", "d/s/k")
	head := func(key string) object.Object {
		o, err := src.Head(ctx, key)
		if err != nil {
			t.Fatalf("head %s: %v", key, err)
		}
		return o
	}
	keys := func(ks ...string) map[string]object.Object {
		m := make(map[string]object.Object)
		for _, k := range ks {
			m[k] = head(k)
		}
		return m
	}

	mgr := NewCheckpointManager(src, dst, nil)
	mgr.checkpoint = &Checkpoint{PrefixState: map[string]*PrefixState{
		"a/": {PendingKeys: keys("a/x"), FailedKeys: keys("a/y")},
		// loaded from the checkpoint but not restored in this run (not in --files-from anymore)
		"stale/": {PendingKeys: keys("stale/z"), FailedKeys: keys()},
		// overlapping prefixes in --files-from
		"d/":   {PendingKeys: keys("d/s/k"), FailedKeys: keys()},
		"d/s/": {PendingKeys: keys("d/s/k"), FailedKeys: keys()},
	}}
	mgr.TrackKey("a/x", "a/")
	mgr.TrackKey("a/y", "a/")
	mgr.TrackKey("d/s/k", "d/")
	mgr.TrackKey("d/s/k", "d/s/")

	objs, nFailed := mgr.unfinishedObjects()
	var got []string
	for _, o := range objs {
		got = append(got, o.Key())
	}
	slices.Sort(got)
	if want := []string{"a/x", "a/y", "d/s/k"}; !slices.Equal(got, want) || nFailed != 1 {
		t.Fatalf("expect %v (1 failed), got %v (%d failed)", want, got, nFailed)
	}
}

func TestCheckpointManagerValidateConfig(t *testing.T) {
	base := &Config{
		Start:          "a",
		End:            "z",
		Include:        []string{"a*"},
		Exclude:        []string{"b*"},
		DeleteSrc:      true,
		DeleteDst:      true,
		Update:         true,
		ForceUpdate:    true,
		Existing:       true,
		IgnoreExisting: true,
		Links:          true,
		CheckAll:       true,
		CheckNew:       true,
		CheckChange:    true,
		Perms:          true,
		Dirs:           true,
		MaxSize:        100,
		MinSize:        10,
		MaxAge:         2 * time.Hour,
		MinAge:         time.Minute,
	}
	manager := &CheckpointManager{
		checkpoint: &Checkpoint{Config: base},
	}

	testCases := []struct {
		name   string
		mutate func(*Config)
		want   bool
	}{
		{
			name: "match",
			want: true,
		},
		{
			name: "start_end",
			mutate: func(c *Config) {
				c.Start = "b"
			},
			want: false,
		},
		{
			name: "include_exclude",
			mutate: func(c *Config) {
				c.Include = []string{"c*"}
			},
			want: false,
		},
		{
			name: "delete_options",
			mutate: func(c *Config) {
				c.DeleteDst = false
			},
			want: false,
		},
		{
			name: "update_strategy",
			mutate: func(c *Config) {
				c.ForceUpdate = false
			},
			want: false,
		},
		{
			name: "check_options",
			mutate: func(c *Config) {
				c.CheckChange = false
			},
			want: false,
		},
		{
			name: "perms_dirs",
			mutate: func(c *Config) {
				c.Dirs = false
			},
			want: false,
		},
		{
			name: "size_age_filters",
			mutate: func(c *Config) {
				c.MaxAge = time.Hour
			},
			want: false,
		},
	}

	for _, tc := range testCases {
		current := *base
		current.Include = append([]string(nil), base.Include...)
		current.Exclude = append([]string(nil), base.Exclude...)
		if tc.mutate != nil {
			tc.mutate(&current)
		}
		if got := manager.ValidateConfig(&current); got != tc.want {
			t.Fatalf("%s: got %v, want %v", tc.name, got, tc.want)
		}
	}
}

// newTestConfig returns a Config suitable for mem-to-mem checkpoint tests.
func newTestConfig() *Config {
	return &Config{
		Threads:            4,
		ListThreads:        2,
		ListDepth:          2,
		Update:             true,
		Limit:              -1,
		MaxSize:            math.MaxInt64,
		Quiet:              true,
		EnableCheckpoint:   true,
		CheckpointInterval: time.Minute,
	}
}

// seedCheckpoint creates a checkpoint in dst that simulates an interrupted sync:
//   - "dir/" listing not done, last listed key "dir/a"
//   - "dir/sub/" listing not done, last listed key "dir/sub/x",
//     with "dir/sub/pending" as pending and "dir/sub/y" as failed
func seedCheckpoint(t *testing.T, src, dst object.ObjectStorage, config *Config) {
	t.Helper()
	pendingObj, err := src.Head(ctx, "dir/sub/pending")
	if err != nil {
		t.Fatalf("head dir/sub/pending: %v", err)
	}
	failedObj, err := src.Head(ctx, "dir/sub/y")
	if err != nil {
		t.Fatalf("head dir/sub/y: %v", err)
	}

	mgr := NewCheckpointManager(src, dst, config)
	ckpt := &Checkpoint{
		PrefixState: map[string]*PrefixState{
			"dir/": {
				ListDone:      false,
				LastListedKey: "dir/a",
				ListDepth:     2,
				PendingKeys:   make(map[string]object.Object),
				FailedKeys:    make(map[string]object.Object),
			},
			"dir/sub/": {
				ListDone:      false,
				LastListedKey: "dir/sub/x",
				ListDepth:     1,
				PendingKeys:   map[string]object.Object{"dir/sub/pending": pendingObj},
				FailedKeys:    map[string]object.Object{"dir/sub/y": failedObj},
			},
		},
		Config: config,
	}
	if err := mgr.Save(ckpt); err != nil {
		t.Fatalf("save checkpoint: %v", err)
	}
}

func putObjects(t *testing.T, store object.ObjectStorage, keys ...string) {
	t.Helper()
	for _, key := range keys {
		if err := store.Put(ctx, key, bytes.NewReader([]byte(key))); err != nil {
			t.Fatalf("put %s: %v", key, err)
		}
	}
}

func collectTasks(tasks <-chan object.Object) []string {
	var keys []string
	for obj := range tasks {
		keys = append(keys, obj.Key())
	}
	return keys
}

func assertDstHasKeys(t *testing.T, dst object.ObjectStorage, keys ...string) {
	t.Helper()
	for _, key := range keys {
		if _, err := dst.Head(ctx, key); err != nil {
			t.Errorf("expected dst to have %q, but Head returned: %v", key, err)
		}
	}
}

// TestRestoreFromCheckpointChildPrefixKeys tests the restoreFromCheckpoint path:
// checkpoint has "dir/" (not done) and "dir/sub/" (with pending/failed keys).
// Verifies that child prefix pending/failed keys are properly restored and synced.
func TestRestoreFromCheckpointChildPrefixKeys(t *testing.T) {
	src, _ := object.CreateStorage("mem", "ckpt-restore-src", "", "", "")
	dst, _ := object.CreateStorage("mem", "ckpt-restore-dst", "", "", "")

	putObjects(t, src, "dir/a", "dir/b", "dir/sub/x", "dir/sub/y", "dir/sub/pending")

	config := newTestConfig()
	seedCheckpoint(t, src, dst, config)

	if err := Sync(ctx, src, dst, config); err != nil {
		t.Fatalf("Sync: %v", err)
	}

	// dir/sub/'s pending and failed keys must be synced to dst
	assertDstHasKeys(t, dst, "dir/sub/y", "dir/sub/pending")
}

// TestProduceFromListChildPrefixKeys tests the produceFromList path:
// files-from has only "dir/", checkpoint has "dir/" and "dir/sub/" (with pending/failed keys).
// Verifies that child prefix pending/failed keys are not lost.
func TestProduceFromListChildPrefixKeys(t *testing.T) {
	src, _ := object.CreateStorage("mem", "ckpt-produce-src", "", "", "")
	dst, _ := object.CreateStorage("mem", "ckpt-produce-dst", "", "", "")

	putObjects(t, src, "dir/a", "dir/b", "dir/sub/x", "dir/sub/y", "dir/sub/pending")

	// Write a files-from file with just "dir/"
	tmpFile, err := os.CreateTemp("", "files-from-*.txt")
	if err != nil {
		t.Fatalf("create temp: %v", err)
	}
	defer os.Remove(tmpFile.Name())
	if _, err := tmpFile.WriteString("dir/\n"); err != nil {
		t.Fatalf("write temp: %v", err)
	}
	tmpFile.Close()

	config := newTestConfig()
	config.FilesFrom = tmpFile.Name()
	seedCheckpoint(t, src, dst, config)

	if err := Sync(ctx, src, dst, config); err != nil {
		t.Fatalf("Sync: %v", err)
	}

	// dir/sub/'s pending and failed keys must be synced to dst
	assertDstHasKeys(t, dst, "dir/sub/y", "dir/sub/pending")
}

// TestRestorePrefixDedup verifies that concurrent calls to restorePrefixFromCheckpoint
// for the same prefix only restore pending/failed keys once.
func TestRestorePrefixDedup(t *testing.T) {
	src, _ := object.CreateStorage("mem", "dedup-src", "", "", "")
	dst, _ := object.CreateStorage("mem", "dedup-dst", "", "", "")

	putObjects(t, src, "p/file1")
	obj, _ := src.Head(ctx, "p/file1")

	mgr := NewCheckpointManager(src, dst, nil)
	mgr.checkpoint = &Checkpoint{
		PrefixState: map[string]*PrefixState{
			"p/": {
				ListDone:    true,
				ListDepth:   1,
				PendingKeys: map[string]object.Object{"p/file1": obj},
				FailedKeys:  make(map[string]object.Object),
			},
		},
	}

	tasks := make(chan object.Object, 100)
	config := newTestConfig()
	config.concurrentList = make(chan int, config.ListThreads)

	// Call concurrently — only one should actually restore
	var wg gosync.WaitGroup
	for i := 0; i < 10; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			restorePrefixFromCheckpoint(ctx, tasks, src, dst, "p/", config, mgr)
		}()
	}
	wg.Wait()
	close(tasks)

	keys := collectTasks(tasks)
	if len(keys) != 1 || keys[0] != "p/file1" {
		t.Fatalf("expected exactly 1 task [p/file1], got %d: %v", len(keys), keys)
	}
}

// TestRestoreListDonePrefix verifies that a prefix with ListDone=true restores
// pending/failed keys but does NOT restart listing.
func TestRestoreListDonePrefix(t *testing.T) {
	src, _ := object.CreateStorage("mem", "listdone-src", "", "", "")
	dst, _ := object.CreateStorage("mem", "listdone-dst", "", "", "")

	putObjects(t, src, "dir/a", "dir/b", "dir/sub/x", "dir/sub/pending")
	pendingObj, _ := src.Head(ctx, "dir/sub/pending")

	config := newTestConfig()

	mgr := NewCheckpointManager(src, dst, config)
	ckpt := &Checkpoint{
		PrefixState: map[string]*PrefixState{
			"dir/": {
				ListDone:    true,
				ListDepth:   2,
				PendingKeys: make(map[string]object.Object),
				FailedKeys:  make(map[string]object.Object),
			},
			"dir/sub/": {
				ListDone:    true,
				ListDepth:   1,
				PendingKeys: map[string]object.Object{"dir/sub/pending": pendingObj},
				FailedKeys:  make(map[string]object.Object),
			},
		},
		Config: config,
	}
	if err := mgr.Save(ckpt); err != nil {
		t.Fatalf("save checkpoint: %v", err)
	}

	Sync(ctx, src, dst, config)

	// Only the pending key should be synced
	assertDstHasKeys(t, dst, "dir/sub/pending")

	// ListDone=true means no new listing — these should NOT be in dst
	for _, key := range []string{"dir/a", "dir/b", "dir/sub/x"} {
		if _, err := dst.Head(ctx, key); err == nil {
			t.Errorf("dst should NOT have %q (listing should not have restarted)", key)
		}
	}
}

func TestSyncCheckpointForceResetStartsFresh(t *testing.T) {
	src, _ := object.CreateStorage("mem", "force-reset-src", "", "", "")
	dst, _ := object.CreateStorage("mem", "force-reset-dst", "", "", "")

	putObjects(t, src, "dir/a", "dir/b", "dir/sub/x", "dir/sub/pending")
	pendingObj, err := src.Head(ctx, "dir/sub/pending")
	if err != nil {
		t.Fatalf("head pending object: %v", err)
	}

	seedConfig := newTestConfig()
	mgr := NewCheckpointManager(src, dst, seedConfig)
	ckpt := &Checkpoint{
		PrefixState: map[string]*PrefixState{
			"dir/": {
				ListDone:    true,
				ListDepth:   2,
				PendingKeys: make(map[string]object.Object),
				FailedKeys:  make(map[string]object.Object),
			},
			"dir/sub/": {
				ListDone:    true,
				ListDepth:   1,
				PendingKeys: map[string]object.Object{"dir/sub/pending": pendingObj},
				FailedKeys:  make(map[string]object.Object),
			},
		},
		Config: seedConfig,
	}
	if err := mgr.Save(ckpt); err != nil {
		t.Fatalf("save checkpoint: %v", err)
	}

	config := newTestConfig()
	config.CheckpointForceReset = true
	if err := Sync(ctx, src, dst, config); err != nil {
		t.Fatalf("Sync with checkpoint force reset: %v", err)
	}

	assertDstHasKeys(t, dst, "dir/a", "dir/b", "dir/sub/x", "dir/sub/pending")
	if _, err := dst.Head(ctx, generateCheckpointKey(src.String(), dst.String(), config)); !os.IsNotExist(err) {
		t.Fatalf("checkpoint file should be removed after successful force-reset sync, got err=%v", err)
	}
}

// TestProduceFromListOverlappingPrefixes verifies that when files-from contains
// both "dir/" and "dir/sub/", and both are in checkpoint, each is restored exactly once.
func TestProduceFromListOverlappingPrefixes(t *testing.T) {
	src, _ := object.CreateStorage("mem", "overlap-src", "", "", "")
	dst, _ := object.CreateStorage("mem", "overlap-dst", "", "", "")

	putObjects(t, src, "dir/a", "dir/b", "dir/sub/x", "dir/sub/y", "dir/sub/pending")

	tmpFile, err := os.CreateTemp("", "files-from-overlap-*.txt")
	if err != nil {
		t.Fatalf("create temp: %v", err)
	}
	defer os.Remove(tmpFile.Name())
	if _, err := tmpFile.WriteString("dir/\ndir/sub/\n"); err != nil {
		t.Fatalf("write temp: %v", err)
	}
	tmpFile.Close()

	config := newTestConfig()
	config.FilesFrom = tmpFile.Name()
	seedCheckpoint(t, src, dst, config)

	if err := Sync(ctx, src, dst, config); err != nil {
		t.Fatalf("Sync: %v", err)
	}

	assertDstHasKeys(t, dst, "dir/sub/y", "dir/sub/pending")
}

func TestCheckpointPlacedAtParentForFileDst(t *testing.T) {
	src, _ := object.CreateStorage("mem", "src", "", "", "")
	base, _ := object.CreateStorage("mem", "base", "", "", "")
	fileDst := object.WithPrefix(base, "subdir/target")

	mgr := NewCheckpointManager(src, fileDst, nil)

	if strings.HasPrefix(mgr.checkpointKey, "/") {
		t.Errorf("checkpoint key should not start with '/': %q", mgr.checkpointKey)
	}
	if !strings.HasSuffix(mgr.dst.String(), "/") {
		t.Errorf("checkpointMgr.dst should be a directory (end with /): %q", mgr.dst.String())
	}

	ckpt := &Checkpoint{PrefixState: make(map[string]*PrefixState)}
	if err := mgr.Save(ckpt); err != nil {
		t.Fatalf("Save: %v", err)
	}

	loader := NewCheckpointManager(src, fileDst, nil)
	if _, err := loader.Load(); err != nil {
		t.Errorf("Load via file-like dst should succeed: %v", err)
	}

	expectedBaseKey := "subdir/" + mgr.checkpointKey
	if _, err := base.Head(ctx, expectedBaseKey); err != nil {
		t.Errorf("checkpoint not found at expected base path %q: %v", expectedBaseKey, err)
	}
	wrongBaseKey := "subdir/target" + mgr.checkpointKey
	if _, err := base.Head(ctx, wrongBaseKey); err == nil {
		t.Errorf("checkpoint should NOT exist at wrong path %q", wrongBaseKey)
	}
}

func TestCheckpointSaveAndLoadWithSizeMarkers(t *testing.T) {
	src, _ := object.CreateStorage("mem", "marker-src", "", "", "")
	dst, _ := object.CreateStorage("mem", "marker-dst", "", "", "")

	mgr := NewCheckpointManager(src, dst, nil)
	ckpt := &Checkpoint{
		PrefixState: map[string]*PrefixState{
			"": {
				ListDone: true,
				PendingKeys: map[string]object.Object{
					"check": withSize(&obj{key: "check", size: 4096}, markChecksum),
					"perms": withSize(&file{obj{key: "perms", size: 512, isSymlink: true}}, markCopyPerms),
				},
				FailedKeys: map[string]object.Object{
					"del-src": withSize(&obj{key: "del-src", size: 128}, markDeleteSrc),
					"del-dst": withSize(&obj{key: "del-dst", size: 256}, markDeleteDst),
				},
			},
		},
	}

	if err := mgr.Save(ckpt); err != nil {
		t.Fatalf("save checkpoint: %v", err)
	}

	// Verify the serialized JSON keeps the negative marker in "size" (so older clients
	// still recognize sentinel tasks after a rollback) and stores real size in "real_size".
	rawBytes := readObjectBytes(t, dst, mgr.checkpointKey)
	var rawCkpt struct {
		PrefixState map[string]prefixStateJSON `json:"prefix_state"`
	}
	if err := json.Unmarshal(rawBytes, &rawCkpt); err != nil {
		t.Fatalf("unmarshal raw checkpoint: %v", err)
	}
	rawRoot := rawCkpt.PrefixState[""]
	if got := int64(rawRoot.PendingKeys["check"]["size"].(float64)); got != markChecksum {
		t.Fatalf("raw check size = %d, want %d", got, markChecksum)
	}
	if got := int64(rawRoot.PendingKeys["check"]["real_size"].(float64)); got != 4096 {
		t.Fatalf("raw check real_size = %d, want 4096", got)
	}
	if got := int64(rawRoot.FailedKeys["del-dst"]["size"].(float64)); got != markDeleteDst {
		t.Fatalf("raw del-dst size = %d, want %d", got, markDeleteDst)
	}
	if legacyObj := object.UnmarshalObject(rawRoot.FailedKeys["del-dst"]); legacyObj.Size() != markDeleteDst {
		t.Fatalf("legacy unmarshal del-dst size = %d, want %d", legacyObj.Size(), markDeleteDst)
	}

	loaded, err := NewCheckpointManager(src, dst, nil).Load()
	if err != nil {
		t.Fatalf("load checkpoint: %v", err)
	}
	state := loaded.PrefixState[""]
	if state == nil {
		t.Fatalf("missing root prefix state")
	}

	checkMarker := func(name string, got object.Object, wantMarker, wantSize int64) {
		t.Helper()
		if got == nil {
			t.Fatalf("%s: missing restored object", name)
		}
		if got.Size() != wantMarker {
			t.Fatalf("%s: marker size = %d, want %d", name, got.Size(), wantMarker)
		}
		if baseSize := withoutSize(got).Size(); baseSize != wantSize {
			t.Fatalf("%s: underlying size = %d, want %d", name, baseSize, wantSize)
		}
	}

	checkMarker("check", state.PendingKeys["check"], markChecksum, 4096)
	checkMarker("perms", state.PendingKeys["perms"], markCopyPerms, 512)
	if f, ok := withoutSize(state.PendingKeys["perms"]).(object.File); !ok || !f.IsSymlink() {
		t.Fatalf("perms: expected underlying object.File symlink, got %T (isSymlink=%v)", withoutSize(state.PendingKeys["perms"]), state.PendingKeys["perms"].IsSymlink())
	}
	checkMarker("del-src", state.FailedKeys["del-src"], markDeleteSrc, 128)
	checkMarker("del-dst", state.FailedKeys["del-dst"], markDeleteDst, 256)
}

func readObjectBytes(t *testing.T, store object.ObjectStorage, key string) []byte {
	t.Helper()
	r, err := store.Get(ctx, key, 0, -1)
	if err != nil {
		t.Fatalf("get %s: %v", key, err)
	}
	defer r.Close()
	data, err := io.ReadAll(r)
	if err != nil {
		t.Fatalf("read %s: %v", key, err)
	}
	return data
}

func TestCheckpointResumeCheckAll(t *testing.T) {
	const fileSize = 1024
	srcDiffContent := bytes.Repeat([]byte("A"), fileSize)
	dstDiffContent := bytes.Repeat([]byte("B"), fileSize)
	sameContent := bytes.Repeat([]byte("C"), fileSize)

	t.Run("preserve_real_size", func(t *testing.T) {
		src, _ := object.CreateStorage("mem", "checkall-ckpt-src", "", "", "")
		dst, _ := object.CreateStorage("mem", "checkall-ckpt-dst", "", "", "")

		if err := src.Put(ctx, "diff.bin", bytes.NewReader(srcDiffContent)); err != nil {
			t.Fatalf("put src diff.bin: %v", err)
		}
		if err := dst.Put(ctx, "diff.bin", bytes.NewReader(dstDiffContent)); err != nil {
			t.Fatalf("put dst diff.bin: %v", err)
		}
		if err := src.Put(ctx, "same.bin", bytes.NewReader(sameContent)); err != nil {
			t.Fatalf("put src same.bin: %v", err)
		}
		if err := dst.Put(ctx, "same.bin", bytes.NewReader(sameContent)); err != nil {
			t.Fatalf("put dst same.bin: %v", err)
		}

		srcDiff, err := src.Head(ctx, "diff.bin")
		if err != nil {
			t.Fatalf("head src diff.bin: %v", err)
		}
		srcSame, err := src.Head(ctx, "same.bin")
		if err != nil {
			t.Fatalf("head src same.bin: %v", err)
		}

		config := newTestConfig()
		config.Update = false
		config.CheckAll = true
		config.Threads = 1

		mgr := NewCheckpointManager(src, dst, config)
		ckpt := &Checkpoint{
			PrefixState: map[string]*PrefixState{
				"": {
					ListDone:      true,
					LastListedKey: "same.bin",
					PendingKeys: map[string]object.Object{
						"diff.bin": withSize(srcDiff, markChecksum),
					},
					FailedKeys: map[string]object.Object{
						"same.bin": withSize(srcSame, markChecksum),
					},
				},
			},
			Config: config,
		}
		if err := mgr.Save(ckpt); err != nil {
			t.Fatalf("save checkpoint: %v", err)
		}

		if err := Sync(ctx, src, dst, config); err != nil {
			t.Fatalf("Sync: %v", err)
		}

		if got := readObjectBytes(t, dst, "diff.bin"); !bytes.Equal(got, srcDiffContent) {
			t.Fatalf("diff.bin was not overwritten on check-all checkpoint resume")
		}
		if got := readObjectBytes(t, dst, "same.bin"); !bytes.Equal(got, sameContent) {
			t.Fatalf("same.bin content mismatch")
		}
		if copied.Current() != 1 || copiedBytes.Current() != fileSize {
			t.Fatalf("unexpected copied stats: count=%d bytes=%d", copied.Current(), copiedBytes.Current())
		}
		if skipped.Current() != 1 || skippedBytes.Current() != fileSize {
			t.Fatalf("unexpected skipped stats: count=%d bytes=%d", skipped.Current(), skippedBytes.Current())
		}
		// 1 check for same.bin + 1 check for diff.bin + 1 post-copy check for diff.bin
		if checked.Current() != 3 || checkedBytes.Current() != 3*fileSize {
			t.Fatalf("unexpected checked stats: count=%d bytes=%d", checked.Current(), checkedBytes.Current())
		}
	})

	writeLegacyCheckpoint := func(t *testing.T, src, dst object.ObjectStorage, config *Config, key string, entry map[string]interface{}) *CheckpointManager {
		t.Helper()
		mgr := NewCheckpointManager(src, dst, config)
		legacy := map[string]interface{}{
			"prefix_state": map[string]interface{}{
				"": map[string]interface{}{
					"list_done":       true,
					"last_listed_key": key,
					"list_depth":      0,
					"pending_keys": map[string]interface{}{
						key: entry,
					},
					"failed_keys": map[string]interface{}{},
				},
			},
			"config":     config,
			"stats":      CheckpointStats{},
			"updated_at": time.Now(),
		}
		raw, err := json.Marshal(legacy)
		if err != nil {
			t.Fatalf("marshal legacy checkpoint: %v", err)
		}
		if err := dst.Put(ctx, mgr.checkpointKey, bytes.NewReader(raw)); err != nil {
			t.Fatalf("put legacy checkpoint: %v", err)
		}
		return mgr
	}

	t.Run("legacy_checkpoint_without_real_size", func(t *testing.T) {
		src, _ := object.CreateStorage("mem", "checkall-legacy-src", "", "", "")
		dst, _ := object.CreateStorage("mem", "checkall-legacy-dst", "", "", "")

		if err := src.Put(ctx, "diff.bin", bytes.NewReader(srcDiffContent)); err != nil {
			t.Fatalf("put src diff.bin: %v", err)
		}
		if err := dst.Put(ctx, "diff.bin", bytes.NewReader(dstDiffContent)); err != nil {
			t.Fatalf("put dst diff.bin: %v", err)
		}

		config := newTestConfig()
		config.Update = false
		config.CheckAll = true
		config.Threads = 1

		writeLegacyCheckpoint(t, src, dst, config, "diff.bin", map[string]interface{}{
			"key":   "diff.bin",
			"size":  markChecksum,
			"mtime": "0",
			"isdir": false,
		})

		if err := Sync(ctx, src, dst, config); err != nil {
			t.Fatalf("Sync: %v", err)
		}

		if got := readObjectBytes(t, dst, "diff.bin"); !bytes.Equal(got, srcDiffContent) {
			t.Fatalf("diff.bin was not overwritten on legacy check-all checkpoint resume")
		}
		if checked.Current() != 2 || checkedBytes.Current() != 2*fileSize {
			t.Fatalf("unexpected checked stats: count=%d bytes=%d", checked.Current(), checkedBytes.Current())
		}
	})

	t.Run("legacy_checkpoint_shrunk_src_with_delete_src", func(t *testing.T) {
		src, _ := object.CreateStorage("mem", "checkall-shrunk-src", "", "", "")
		dst, _ := object.CreateStorage("mem", "checkall-shrunk-dst", "", "", "")

		shortContent := bytes.Repeat([]byte("A"), fileSize/2)
		longContent := append(bytes.Repeat([]byte("A"), fileSize/2), bytes.Repeat([]byte("B"), fileSize/2)...)
		if err := src.Put(ctx, "shrunk.bin", bytes.NewReader(shortContent)); err != nil {
			t.Fatalf("put src: %v", err)
		}
		if err := dst.Put(ctx, "shrunk.bin", bytes.NewReader(longContent)); err != nil {
			t.Fatalf("put dst: %v", err)
		}

		config := newTestConfig()
		config.Update = false
		config.CheckAll = true
		config.DeleteSrc = true
		config.Threads = 1

		writeLegacyCheckpoint(t, src, dst, config, "shrunk.bin", map[string]interface{}{
			"key":   "shrunk.bin",
			"size":  markChecksum,
			"mtime": "0",
			"isdir": false,
		})

		if err := Sync(ctx, src, dst, config); err != nil {
			t.Fatalf("Sync: %v", err)
		}
		if got := readObjectBytes(t, dst, "shrunk.bin"); !bytes.Equal(got, shortContent) {
			t.Fatalf("dst was not overwritten with shrunk src: got len=%d, want %d", len(got), len(shortContent))
		}
		if _, err := src.Head(ctx, "shrunk.bin"); err != nil {
			t.Fatalf("src was unexpectedly deleted despite unequal content: %v", err)
		}
	})

	t.Run("legacy_checkpoint_truncated_dst", func(t *testing.T) {
		src, _ := object.CreateStorage("mem", "checkall-trunc-src", "", "", "")
		dst, _ := object.CreateStorage("mem", "checkall-trunc-dst", "", "", "")

		if err := src.Put(ctx, "trunc.bin", bytes.NewReader(srcDiffContent)); err != nil {
			t.Fatalf("put src: %v", err)
		}
		if err := dst.Put(ctx, "trunc.bin", bytes.NewReader(srcDiffContent[:256])); err != nil {
			t.Fatalf("put dst: %v", err)
		}

		config := newTestConfig()
		config.Update = false
		config.CheckAll = true
		config.Threads = 1

		writeLegacyCheckpoint(t, src, dst, config, "trunc.bin", map[string]interface{}{
			"key":   "trunc.bin",
			"size":  markChecksum,
			"mtime": "0",
			"isdir": false,
		})

		if err := Sync(ctx, src, dst, config); err != nil {
			t.Fatalf("Sync: %v", err)
		}
		if got := readObjectBytes(t, dst, "trunc.bin"); !bytes.Equal(got, srcDiffContent) {
			t.Fatalf("truncated dst was not overwritten: got len=%d, want %d", len(got), len(srcDiffContent))
		}
	})

	t.Run("legacy_checkpoint_missing_src_stays_retryable", func(t *testing.T) {
		src, _ := object.CreateStorage("mem", "checkall-missing-src", "", "", "")
		dst, _ := object.CreateStorage("mem", "checkall-missing-dst", "", "", "")

		if err := dst.Put(ctx, "gone.bin", bytes.NewReader(dstDiffContent)); err != nil {
			t.Fatalf("put dst: %v", err)
		}

		config := newTestConfig()
		config.Update = false
		config.CheckAll = true
		config.Threads = 1

		mgr := writeLegacyCheckpoint(t, src, dst, config, "gone.bin", map[string]interface{}{
			"key":   "gone.bin",
			"size":  markChecksum,
			"mtime": "0",
			"isdir": false,
		})

		if err := Sync(ctx, src, dst, config); err == nil {
			t.Fatalf("expected Sync to fail when legacy checksum source is missing")
		}
		loaded, err := mgr.Load()
		if err != nil {
			t.Fatalf("expected checkpoint to be retained after missing-source failure: %v", err)
		}
		state := loaded.PrefixState[""]
		if state == nil || state.FailedKeys["gone.bin"] == nil {
			t.Fatalf("expected gone.bin to remain in failed_keys for retry, got state=%+v", state)
		}
	})

	t.Run("legacy_checkpoint_symlink_links", func(t *testing.T) {
		srcDir := t.TempDir()
		dstDir := t.TempDir()
		target := "target-name"
		if err := os.Symlink(target, srcDir+"/link"); err != nil {
			t.Fatalf("create src symlink: %v", err)
		}
		if err := os.Symlink(target, dstDir+"/link"); err != nil {
			t.Fatalf("create dst symlink: %v", err)
		}

		src, err := object.CreateStorage("file", srcDir+"/", "", "", "")
		if err != nil {
			t.Fatalf("create src storage: %v", err)
		}
		dst, err := object.CreateStorage("file", dstDir+"/", "", "", "")
		if err != nil {
			t.Fatalf("create dst storage: %v", err)
		}

		config := newTestConfig()
		config.Update = false
		config.CheckAll = true
		config.Links = true
		config.Threads = 1

		writeLegacyCheckpoint(t, src, dst, config, "link", map[string]interface{}{
			"key":       "link",
			"size":      markChecksum,
			"mtime":     "0",
			"isdir":     false,
			"owner":     "",
			"group":     "",
			"mode":      float64(os.ModeSymlink | 0777),
			"isSymlink": true,
		})

		if err := Sync(ctx, src, dst, config); err != nil {
			t.Fatalf("Sync: %v", err)
		}
		if skipped.Current() != 1 || skippedBytes.Current() != int64(len(target)) {
			t.Fatalf("unexpected skipped stats for legacy symlink: count=%d bytes=%d (want %d)", skipped.Current(), skippedBytes.Current(), len(target))
		}
		if checked.Current() != 1 || checkedBytes.Current() != int64(len(target)) {
			t.Fatalf("unexpected checked stats for legacy symlink: count=%d bytes=%d (want %d)", checked.Current(), checkedBytes.Current(), len(target))
		}
	})
}
