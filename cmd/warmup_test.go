/*
 * JuiceFS, Copyright 2021 Juicedata, Inc.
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

package cmd

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/juicedata/juicefs/pkg/meta"
)

func TestWarmup(t *testing.T) {
	cacheDir := t.TempDir()
	mountTemp(t, nil, nil, []string{"--cache-dir", cacheDir})
	defer umountTemp(t)

	m := meta.NewClient(testMeta, nil)
	defer m.Shutdown()
	format, err := m.Load(true)
	if err != nil {
		t.Fatalf("load setting err: %s", err)
	}

	// Reserve the first slice ID so the test cannot rely on it.
	ctx := meta.Background()
	var id uint64
	if st := m.NewSlice(ctx, &id); st != 0 {
		t.Fatalf("reserve slice ID: %s", st)
	}

	const name = "f1.txt"
	data := []byte("test")
	if err := os.WriteFile(filepath.Join(testMountPoint, name), data, 0644); err != nil {
		t.Fatalf("write file failed: %s", err)
	}

	var inode meta.Ino
	var attr meta.Attr
	if st := m.Lookup(ctx, meta.RootInode, name, &inode, &attr, false); st != 0 {
		t.Fatalf("lookup %s: %s", name, st)
	}
	keys := getObjKeys(m, format, inode, attr.Length)
	if len(keys) != 1 || keys[0] == "" {
		t.Fatalf("expected one block for %s, got %q", name, keys)
	}
	filePath := filepath.Join(cacheDir, format.UUID, "raw", keys[0])
	waitCached := func(after string) {
		t.Helper()
		var content []byte
		var readErr error
		if !waitFor(func() bool {
			content, readErr = os.ReadFile(filePath)
			// The cached block may carry a checksum footer.
			return readErr == nil && bytes.HasPrefix(content, data)
		}) {
			t.Fatalf("cache block %s after %s: got %q, err %v", filePath, after, content, readErr)
		}
	}

	// The block is cached asynchronously while being uploaded. Wait until it has
	// been flushed into the disk cache, otherwise evicting it only cancels the
	// pending flush and the following warmup races with it. See #7464.
	waitCached("write")

	if err = Main([]string{"", "warmup", "--evict", testMountPoint}); err != nil {
		t.Fatalf("evict: %s", err)
	}
	if !waitFor(func() bool { _, err := os.Stat(filePath); return os.IsNotExist(err) }) {
		t.Fatalf("evict: cache block %s still exists", filePath)
	}

	if err = Main([]string{"", "warmup", testMountPoint}); err != nil {
		t.Fatalf("warmup: %s", err)
	}

	waitCached("warmup")
}

func waitFor(cond func() bool) bool {
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); {
		if cond() {
			return true
		}
		time.Sleep(100 * time.Millisecond)
	}
	return false
}

func TestWarmupWithRangeFile(t *testing.T) {
	mountTemp(t, nil, nil, nil)
	defer umountTemp(t)

	// Create a test file
	if err := os.WriteFile(fmt.Sprintf("%s/f1.txt", testMountPoint), []byte("hello world"), 0644); err != nil {
		t.Fatalf("write file failed: %s", err)
	}

	// Create a file list with path only (backward compatible)
	fileList := filepath.Join(t.TempDir(), "filelist.txt")
	if err := os.WriteFile(fileList, fmt.Appendf(nil, "%s/f1.txt\n", testMountPoint), 0644); err != nil {
		t.Fatalf("write filelist: %s", err)
	}

	// Warmup with file list (no ranges) - should work as before
	if err := Main([]string{"", "warmup", "-f", fileList, testMountPoint}); err != nil {
		t.Fatalf("warmup with file list: %s", err)
	}

	// Create a file list with ranges
	fileList2 := filepath.Join(t.TempDir(), "filelist2.txt")
	if err := os.WriteFile(fileList2, fmt.Appendf(nil, "%s/f1.txt [0-5]\n", testMountPoint), 0644); err != nil {
		t.Fatalf("write filelist2: %s", err)
	}

	// Warmup with file list containing ranges - should not panic
	if err := Main([]string{"", "warmup", "-f", fileList2, testMountPoint}); err != nil {
		t.Fatalf("warmup with range file list: %s", err)
	}
}
