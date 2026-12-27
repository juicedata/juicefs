//go:build unix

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
	"math"
	"os"
	"syscall"
	"testing"
	"time"

	"github.com/juicedata/juicefs/pkg/object"
)

func TestSyncKeyRangeLinkUpdate(t *testing.T) {
	src, _ := object.CreateStorage("file", t.TempDir()+"/", "", "", "")
	dir := t.TempDir() + "/"
	dst, _ := object.CreateStorage("file", dir, "", "", "")
	for target, store := range map[string]object.ObjectStorage{"new": src, "old": dst} {
		putObjects(t, store, target)
		if err := store.(object.SupportSymlink).Symlink(target, "link"); err != nil {
			t.Fatal(err)
		}
	}
	if err := dst.(object.MtimeChanger).Chtimes("link", time.Unix(100, 0)); err != nil {
		t.Fatal(err)
	}
	mtime := time.Unix(200, 0)
	if err := src.(object.MtimeChanger).Chtimes("link", mtime); err != nil {
		t.Fatal(err)
	}
	cfg := &Config{Start: "link", End: "link", Links: true, Update: true, Threads: 1, ListThreads: 1, Limit: -1, MaxSize: math.MaxInt64, Quiet: true}
	if err := Sync(ctx, src, dst, cfg); err != nil {
		t.Fatal(err)
	}
	if got, err := dst.(object.SupportSymlink).Readlink("link"); err != nil || got != "new" {
		t.Fatalf("link target = %q, want new, err = %v", got, err)
	}
	if info, err := os.Lstat(dir + "link"); err != nil || !info.ModTime().Equal(mtime) {
		t.Fatalf("link mtime not preserved: %v, %v", info, err)
	}
}

func TestSyncKeyRangeFIFO(t *testing.T) {
	dir := t.TempDir() + "/"
	src, _ := object.CreateStorage("file", dir, "", "", "")
	if err := syscall.Mkfifo(dir+"fifo", 0600); err != nil {
		t.Fatal(err)
	}
	putObjects(t, src, "file")
	// Inspect the listing before a worker can block opening the FIFO.
	ch, err := ListAll(src, "", "fifo", "file", true)
	if err != nil {
		t.Fatal(err)
	}
	if got := collectKeys(t, ch); len(got) != 1 || got[0] != "file" {
		t.Fatalf("got %q, want only file", got)
	}
}
