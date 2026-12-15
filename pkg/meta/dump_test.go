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

package meta

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path"
	"runtime"
	"testing"
	"time"

	"github.com/juicedata/juicefs/pkg/utils"
	"xorm.io/xorm"
)

func prepareSQLDumpBacklog(tb testing.TB, m *dbMeta, pending int) (Ino, Ino) {
	tb.Helper()
	if err := m.Init(testFormat(), true); err != nil {
		tb.Fatal(err)
	}
	ctx := Background()
	var live, opened Ino
	if st := m.Mknod(ctx, RootInode, "live", TypeFile, 0644, 0, 0, "", &live, nil); st != 0 {
		tb.Fatal(st)
	}
	if st := m.Write(ctx, live, 0, 0, Slice{Id: 1, Size: 4096, Len: 4096}, time.Now()); st != 0 {
		tb.Fatal(st)
	}
	m.sid = 1 // Keep the open inode sustained after unlink, without background jobs.
	if st := m.Create(ctx, RootInode, "opened", 0644, 0, 0, &opened, nil); st != 0 {
		tb.Fatal(st)
	}
	tb.Cleanup(func() { m.of.Close(opened) })
	if st := m.Write(ctx, opened, 0, 0, Slice{Id: 2, Size: 4096, Len: 4096}, time.Now()); st != 0 {
		tb.Fatal(st)
	}
	if st := m.Unlink(ctx, RootInode, "opened"); st != 0 {
		tb.Fatal(st)
	}
	if err := m.txn(func(s *xorm.Session) error {
		for start := 0; start < pending; start += 100 {
			var files []delfile
			var chunks []chunk
			for i := start; i < min(start+100, pending); i++ {
				ino := Ino(10000 + i)
				files = append(files, delfile{Inode: ino, Length: 4096, Expire: int64(i)})
				chunks = append(chunks, chunk{Inode: ino, Slices: marshalSlice(0, uint64(i+3), 4096, 0, 4096)})
			}
			if _, err := s.Insert(&files); err != nil {
				return err
			}
			if _, err := s.Insert(&chunks); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		tb.Fatal(err)
	}
	return live, opened
}

func TestSQLDumpPendingFiles(t *testing.T) {
	for _, prefix := range []string{"", "custom"} {
		for _, pending := range []int{0, 1500} {
			t.Run(fmt.Sprintf("prefix=%s/pending=%d", prefix, pending), func(t *testing.T) {
				client, err := newSQLMeta("sqlite3", path.Join(t.TempDir(), "dump.db")+"?table_prefix="+prefix, testConfig())
				if err != nil {
					t.Fatal(err)
				}
				m := client.(*dbMeta)
				t.Cleanup(func() { _ = m.Shutdown() })
				testSQLDumpPendingFiles(t, m, pending)
			})
		}
	}
}

type failedDumpWriter struct {
	err   error
	calls int
}

func (w *failedDumpWriter) Write(p []byte) (int, error) {
	w.calls++
	if w.calls > 1 {
		return 0, io.ErrClosedPipe
	}
	return len(p) / 2, w.err
}

func testSQLDumpPendingFiles(t *testing.T, m *dbMeta, pending int) {
	t.Helper()
	live, opened := prepareSQLDumpBacklog(t, m, pending)
	progress := utils.NewProgress(true)
	defer progress.Done()
	if err := m.roTxn(Background(), func(s *xorm.Session) error {
		return m.makeSnap(s, progress.AddCountBar("Snapshot keys", 0))
	}); err != nil {
		t.Fatal(err)
	}
	if len(m.snap.chunk) != 2 || m.snap.chunk[fmt.Sprintf("%d-0", live)] == nil || m.snap.chunk[fmt.Sprintf("%d-0", opened)] == nil {
		t.Fatalf("snapshot must keep live and sustained chunks only: %d chunks", len(m.snap.chunk))
	}
	m.snap = nil
	var dumped []byte
	for _, fast := range []bool{false, true} {
		var data bytes.Buffer
		if err := m.DumpMeta(&data, RootInode, 1, true, fast, false); err != nil {
			t.Fatalf("fast=%v: %s", fast, err)
		}
		var dm DumpedMeta
		if err := json.Unmarshal(data.Bytes(), &dm); err != nil {
			t.Fatalf("fast=%v: invalid JSON: %s", fast, err)
		}
		if bytes.Count(data.Bytes(), []byte(`"DelFiles"`)) != 1 || len(dm.DelFiles) != pending {
			t.Fatalf("fast=%v: pending files=%d, want %d", fast, len(dm.DelFiles), pending)
		}
		seen := make(map[Ino]bool)
		for _, file := range dm.DelFiles {
			i := int64(file.Inode) - 10000
			if i < 0 || i >= int64(pending) || seen[file.Inode] || file.Length != 4096 || file.Expire != i {
				t.Fatalf("unexpected deleted file: %+v", file)
			}
			seen[file.Inode] = true
		}
		if dm.FSTree == nil || len(dm.FSTree.Entries) != 1 || dm.FSTree.Entries["live"] == nil || len(dm.FSTree.Entries["live"].Chunks) != 1 {
			t.Fatal("dump must contain only the live file with its data")
		}
		if pending > 0 { // Flush the output buffer while still streaming deleted files.
			for _, writeErr := range []error{io.ErrClosedPipe, io.EOF} {
				writer := &failedDumpWriter{err: writeErr}
				if err := m.DumpMeta(writer, RootInode, 1, true, fast, false); !errors.Is(err, writeErr) || writer.calls != 1 {
					t.Fatalf("fast=%v: writer failure=%v, calls=%d, want %v without retry", fast, err, writer.calls, writeErr)
				}
			}
			if m.snap != nil {
				t.Fatal("failed dump retained its snapshot")
			}
		}
		dumped = append([]byte(nil), data.Bytes()...)
	}
	// Restore using the existing JSON loader, including its cleanup bookkeeping.
	if err := m.Reset(); err != nil {
		t.Fatal(err)
	}
	if err := m.LoadMeta(bytes.NewReader(dumped)); err != nil {
		t.Fatal(err)
	}
	var restored []delfile
	if err := m.db.Find(&restored); err != nil || len(restored) != pending {
		t.Fatalf("restored pending files=%d, err=%v", len(restored), err)
	}
	var inode Ino
	if st := m.Lookup(Background(), RootInode, "live", &inode, &Attr{}, false); st != 0 {
		t.Fatalf("lookup restored live file: %s", st)
	}
	var slices []Slice
	if st := m.Read(Background(), inode, 0, &slices); st != 0 || len(slices) != 1 || slices[0].Id != 1 {
		t.Fatalf("restored live file: %s, slices=%+v", st, slices)
	}
}

func BenchmarkSQLDumpDeletedBacklog(b *testing.B) {
	for _, pending := range []int{0, 10000} {
		b.Run(fmt.Sprintf("pending=%d", pending), func(b *testing.B) {
			client, err := newSQLMeta("sqlite3", path.Join(b.TempDir(), "dump.db"), testConfig())
			if err != nil {
				b.Fatal(err)
			}
			m := client.(*dbMeta)
			b.Cleanup(func() { _ = m.Shutdown() })
			prepareSQLDumpBacklog(b, m, pending)
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				if err := m.DumpMeta(io.Discard, RootInode, 1, true, true, false); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

func settleGoroutines() {
	runtime.GC()
	time.Sleep(300 * time.Millisecond)
	runtime.GC()
}

func testDumpMetaNoGoroutineLeakOnFailure(t *testing.T, setup func(t *testing.T) Meta, breakMeta func(t *testing.T, m Meta)) {
	t.Helper()
	m := setup(t)
	t.Cleanup(func() { _ = m.Shutdown() })
	breakMeta(t, m)

	settleGoroutines()
	base := runtime.NumGoroutine()

	const cycles = 50
	for i := 0; i < cycles; i++ {
		if err := m.DumpMeta(io.Discard, RootInode, 1, false, true, true); err == nil {
			t.Fatal("expected DumpMeta to fail")
		}
	}

	settleGoroutines()
	if leaked := runtime.NumGoroutine() - base; leaked > cycles/10 {
		t.Fatalf("leaked %d goroutines after %d failed DumpMeta calls", leaked, cycles)
	}
}

func TestSQLDumpMetaNoGoroutineLeakOnFailure(t *testing.T) {
	testDumpMetaNoGoroutineLeakOnFailure(t,
		func(t *testing.T) Meta {
			t.Helper()
			metaClient, err := newSQLMeta("sqlite3", path.Join(t.TempDir(), "dump-leak.db"), testConfig())
			if err != nil {
				t.Fatalf("create meta: %s", err)
			}
			if err := metaClient.Reset(); err != nil {
				t.Fatalf("reset meta: %s", err)
			}
			if err := metaClient.Init(testFormat(), true); err != nil {
				t.Fatalf("init meta: %s", err)
			}
			return metaClient
		},
		func(t *testing.T, m Meta) {
			t.Helper()
			dm := m.(*dbMeta)
			if _, err := dm.db.Exec("DROP TABLE " + dm.tablePrefix + "node"); err != nil {
				t.Fatalf("drop node table: %s", err)
			}
		},
	)
}

type failFastDumpScan struct {
	tkvClient
}

func (c *failFastDumpScan) scan(prefix []byte, handler func(key, value []byte) bool) error {
	// DumpMeta scans deleted files with a non-nil prefix before creating progress,
	// then fast dump scans the whole keyspace with prefix=nil after progress is ready.
	if prefix != nil {
		return c.tkvClient.scan(prefix, handler)
	}
	return io.ErrClosedPipe
}

func TestMemKVDumpMetaNoGoroutineLeakOnFailure(t *testing.T) {
	testDumpMetaNoGoroutineLeakOnFailure(t,
		func(t *testing.T) Meta {
			t.Helper()
			m, err := newKVMeta("memkv", "jfs-dump-leak", testConfig())
			if err != nil {
				t.Fatalf("create meta: %s", err)
			}
			if err := m.Reset(); err != nil {
				t.Fatalf("reset meta: %s", err)
			}
			if err := m.Init(testFormat(), true); err != nil {
				t.Fatalf("init meta: %s", err)
			}
			return m
		},
		func(t *testing.T, m Meta) {
			t.Helper()
			km := m.(*kvMeta)
			km.client = &failFastDumpScan{tkvClient: km.client}
		},
	)
}
