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

//nolint:errcheck
package meta

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"math/rand"
	"net"
	"net/url"
	"os"
	"path"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/go-sql-driver/mysql"
	aclAPI "github.com/juicedata/juicefs/pkg/acl"
	"github.com/juicedata/juicefs/pkg/utils"
	"xorm.io/xorm"
	xormlog "xorm.io/xorm/log"
)

func TestSQLACLTransactionRollback(t *testing.T) {
	for _, retry := range []bool{true, false} {
		t.Run(fmt.Sprintf("retry=%v", retry), func(t *testing.T) {
			raw, err := newSQLMeta("sqlite3", path.Join(t.TempDir(), "acl.db"), testConfig())
			if err != nil {
				t.Fatal(err)
			}
			m := raw.(*dbMeta)
			t.Cleanup(func() { _ = m.Shutdown() })
			format := testFormat()
			format.EnableACL = true
			if err := m.Init(format, true); err != nil {
				t.Fatal(err)
			}
			ctx := Background()
			var inode Ino
			if st := m.Create(ctx, RootInode, "child", 0666, 022, 0, &inode, nil); st != 0 {
				t.Fatal(st)
			}
			rule := &aclAPI.Rule{Owner: 6, Group: 5, Mask: 4, Other: 0, NamedUsers: []aclAPI.Entry{{Id: 1001, Perm: 4}}}
			attempts := 0
			var id uint32
			setACL := func(s *xorm.Session) error {
				attempts++
				var err error
				id, err = m.insertACL(s, rule)
				if err != nil {
					return err
				}
				if m.aclCache.GetId(rule) != aclAPI.None {
					t.Error("uncommitted ACL is visible to other transactions")
				}
				if _, err := s.Cols("access_acl_id").Update(&node{AccessACLId: id}, &node{Inode: inode}); err != nil {
					return err
				}
				if attempts == 1 {
					if retry {
						return errBusy
					}
					return syscall.EIO
				}
				return nil
			}
			err = m.txn(setACL, inode)
			if !retry {
				if err != syscall.EIO {
					t.Fatalf("first transaction: %v", err)
				}
				err = m.txn(setACL, inode)
			}
			if err != nil || attempts != 2 {
				t.Fatalf("transaction: %v, attempts: %d", err, attempts)
			}
			if m.aclCache.GetId(rule) != id {
				t.Fatal("committed ACL was not cached")
			}
			m.aclCache.Clear()
			var attr Attr
			if st := m.GetAttr(ctx, inode, &attr); st != 0 || attr.AccessACL != id {
				t.Fatalf("getattr: %s, ACL: %d, want %d", st, attr.AccessACL, id)
			}
			var got aclAPI.Rule
			if st := m.GetFacl(ctx, inode, aclAPI.TypeAccess, &got); st != 0 {
				t.Fatalf("getfacl after rollback and cache clear: %s", st)
			}
			if !got.IsEqual(rule) {
				t.Fatalf("ACL: %s, want %s", &got, rule)
			}
		})
	}
}

func TestSQLACLCacheMissingRecord(t *testing.T) {
	raw, err := newSQLMeta("sqlite3", path.Join(t.TempDir(), "acl.db"), testConfig())
	if err != nil {
		t.Fatal(err)
	}
	m := raw.(*dbMeta)
	t.Cleanup(func() { _ = m.Shutdown() })
	if err := m.Init(testFormat(), true); err != nil {
		t.Fatal(err)
	}
	rule := &aclAPI.Rule{Owner: 6, Group: 5, Mask: 4, Other: 0, NamedUsers: []aclAPI.Entry{{Id: 1001, Perm: 4}}}
	// ACL IDs can commit out of order across concurrent transactions.
	val := newSQLAcl(rule)
	val.Id = 2
	if _, err := m.db.Insert(val); err != nil {
		t.Fatal(err)
	}
	m.aclCache.Put(val.Id, rule)
	if err := m.txn(m.tryLoadMissACLs); err != nil {
		t.Fatal(err)
	}
	if m.aclCache.Get(1) != nil {
		t.Error("missing ACL was cached before it committed")
	}
	val = newSQLAcl(rule)
	val.Id = 1
	if _, err := m.db.Insert(val); err != nil {
		t.Fatal(err)
	}
	if err := m.txn(func(s *xorm.Session) error {
		got, err := m.getACL(s, 1)
		if err == nil && !got.IsEqual(rule) {
			t.Errorf("ACL: %s, want %s", got, rule)
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
}

func TestSQLQueryBatch(t *testing.T) {
	queryErr := errors.New("query failed")
	for _, threads := range []int{1, 4} {
		for _, wantErr := range []error{nil, queryErr} {
			t.Run(fmt.Sprintf("threads=%d/error=%v", threads, wantErr), func(t *testing.T) {
				var completed atomic.Int64
				err := sqlQueryBatch(Background(), &DumpOption{Threads: threads}, 3*uint64(sqlDumpBatchSize), func(ctx context.Context, start, end uint64) (int, error) {
					completed.Add(1)
					if start == 3*uint64(sqlDumpBatchSize) {
						return 7, wantErr
					}
					return 7, nil
				})
				if !errors.Is(err, wantErr) {
					t.Fatalf("query error: got %v, want %v", err, wantErr)
				}
				if got := completed.Load(); got != 4 {
					t.Fatalf("completed queries: got %d, want 4", got)
				}
			})
		}
	}
}

func TestSQLiteClient(t *testing.T) {
	m, err := newSQLMeta("sqlite3", path.Join(t.TempDir(), "jfs-unit-test.db"), testConfig())
	if err != nil || m.Name() != "sqlite3" {
		t.Fatalf("create meta: %s", err)
	}
	testMeta(t, m)
}

func TestSQLiteRenameOverRelinkedHardlink(t *testing.T) {
	m, err := newSQLMeta("sqlite3", path.Join(t.TempDir(), "jfs-rename-relink.db"), testConfig())
	if err != nil || m.Name() != "sqlite3" {
		t.Fatalf("create meta: %s", err)
	}
	if err := m.Reset(); err != nil {
		t.Fatalf("reset meta: %s", err)
	}
	testRenameOverRelinkedHardlink(t, m)
}

type commitOnSQLiteBusyLogger struct {
	xormlog.ContextLogger
	commit    func() error
	committed bool
	commitErr error
}

func (l *commitOnSQLiteBusyLogger) AfterSQL(ctx xormlog.LogContext) {
	l.ContextLogger.AfterSQL(ctx)
	if !l.committed && ctx.Err != nil && strings.Contains(strings.ToLower(ctx.Err.Error()), "locked") {
		l.committed = true
		l.commitErr = l.commit()
	}
}

func TestSQLiteBatchUnlinkRetryDiscardsFailedAttemptDeletes(t *testing.T) {
	metaClient, err := newSQLMeta("sqlite3", path.Join(t.TempDir(), "jfs-batch-unlink-retry.db")+"?_timeout=1", testConfig())
	if err != nil {
		t.Fatalf("create meta: %s", err)
	}
	m := metaClient.(*dbMeta)
	t.Cleanup(func() { _ = m.Shutdown() })
	if err := m.Reset(); err != nil {
		t.Fatalf("reset meta: %s", err)
	}
	if err := m.Init(testFormat(), true); err != nil {
		t.Fatalf("init meta: %s", err)
	}

	ctx := Background()
	var inode Ino
	var attr Attr
	if st := m.Mknod(ctx, RootInode, "victim", TypeFile, 0644, 022, 0, "", &inode, &attr); st != 0 {
		t.Fatalf("mknod victim: %s", st)
	}
	m.sid = 1
	m.of.Open(inode, &attr)
	t.Cleanup(func() { m.of.Close(inode) })

	writer := m.db.NewSession()
	t.Cleanup(func() { _ = writer.Close() })
	if err := writer.Begin(); err != nil {
		t.Fatalf("begin concurrent writer: %s", err)
	}
	t.Cleanup(func() { _ = writer.Rollback() })
	if _, err := writer.Insert(&edge{Parent: RootInode, Name: []byte("survivor"), Inode: inode, Type: TypeFile}); err != nil {
		t.Fatalf("insert concurrent hardlink: %s", err)
	}
	if n, err := writer.Cols("nlink").Update(&node{Nlink: 2}, &node{Inode: inode}); err != nil || n != 1 {
		t.Fatalf("update concurrent hardlink nlink: rows=%d err=%v", n, err)
	}

	retryLogger := &commitOnSQLiteBusyLogger{
		ContextLogger: m.db.Logger(),
		commit:        writer.Commit,
	}
	m.db.SetLogger(retryLogger)
	m.db.ShowSQL(true)

	delta := dirStat{}
	entry := &Entry{Inode: inode, Name: []byte("victim"), Attr: &attr}
	if st := m.doBatchUnlink(ctx, RootInode, []*Entry{entry}, &delta, true); st != 0 {
		t.Fatalf("batch unlink after retry: %s", st)
	}
	if !retryLogger.committed {
		t.Fatal("expected SQLite BUSY retry was not triggered")
	}
	if retryLogger.commitErr != nil {
		t.Fatalf("commit concurrent hardlink: %s", retryLogger.commitErr)
	}

	var survivor Ino
	var survivorAttr Attr
	if st := m.Lookup(ctx, RootInode, "survivor", &survivor, &survivorAttr, false); st != 0 {
		t.Fatalf("lookup surviving hardlink: %s", st)
	}
	if survivor != inode || survivorAttr.Nlink != 1 {
		t.Fatalf("surviving hardlink: inode=%d nlink=%d, want inode=%d nlink=1", survivor, survivorAttr.Nlink, inode)
	}

	m.Lock()
	removed := m.removedFiles[inode]
	m.Unlock()
	if removed {
		t.Fatalf("live inode %d retained delete state from failed transaction attempt", inode)
	}
}

func TestSQLiteRenameRetryResetsTarget(t *testing.T) {
	metaClient, err := newSQLMeta("sqlite3", path.Join(t.TempDir(), "jfs-rename-retry.db")+"?_timeout=1", testConfig())
	if err != nil {
		t.Fatalf("create meta: %s", err)
	}
	m := metaClient.(*dbMeta)
	t.Cleanup(func() { _ = m.Shutdown() })
	if err := m.Reset(); err != nil {
		t.Fatalf("reset meta: %s", err)
	}
	if err := m.Init(testFormat(), true); err != nil {
		t.Fatalf("init meta: %s", err)
	}

	ctx := Background()
	var dir, src, dst Ino
	var attr Attr
	if st := m.Mkdir(ctx, RootInode, "dir", 0755, 022, 0, &dir, &attr); st != 0 {
		t.Fatalf("mkdir dir: %s", st)
	}
	if st := m.Mknod(ctx, dir, "a", TypeFile, 0644, 022, 0, "", &src, &attr); st != 0 {
		t.Fatalf("mknod a: %s", st)
	}
	if st := m.Mknod(ctx, dir, "c", TypeFile, 0644, 022, 0, "", &dst, &attr); st != 0 {
		t.Fatalf("mknod c: %s", st)
	}
	m.dirStatsLock.Lock()
	m.dirStats = make(map[Ino]dirStat)
	m.dirStatsLock.Unlock()

	// The first rename attempt chooses c as the target, then hits SQLITE_BUSY.
	// Its retry sees c renamed to d by this transaction and replaces nothing.
	writer := m.db.NewSession()
	t.Cleanup(func() { _ = writer.Close() })
	if err := writer.Begin(); err != nil {
		t.Fatalf("begin concurrent writer: %s", err)
	}
	t.Cleanup(func() { _ = writer.Rollback() })
	if n, err := writer.Cols("name").Update(&edge{Name: []byte("d")}, &edge{Parent: dir, Name: []byte("c")}); err != nil || n != 1 {
		t.Fatalf("rename c to d concurrently: rows=%d err=%v", n, err)
	}

	retryLogger := &commitOnSQLiteBusyLogger{
		ContextLogger: m.db.Logger(),
		commit:        writer.Commit,
	}
	m.db.SetLogger(retryLogger)
	m.db.ShowSQL(true)

	var inode Ino
	if st := m.Rename(ctx, dir, "a", dir, "c", 0, &inode, &attr); st != 0 {
		t.Fatalf("rename a to c after retry: %s", st)
	}
	if !retryLogger.committed {
		t.Fatal("expected SQLite BUSY retry was not triggered")
	}
	if retryLogger.commitErr != nil {
		t.Fatalf("commit concurrent rename: %s", retryLogger.commitErr)
	}

	var got Ino
	if st := m.Lookup(ctx, dir, "d", &got, &attr, false); st != 0 || got != dst {
		t.Fatalf("lookup d: inode=%d st=%s, want %d", got, st, dst)
	}
	m.dirStatsLock.Lock()
	stat := m.dirStats[dir]
	m.dirStatsLock.Unlock()
	if stat != (dirStat{}) {
		t.Fatalf("dir stat changed by %+v although rename replaced nothing", stat)
	}
}

func TestSQLiteUnlinkRetryResetsTrash(t *testing.T) {
	metaClient, err := newSQLMeta("sqlite3", path.Join(t.TempDir(), "jfs-unlink-trash-retry.db")+"?_timeout=1", testConfig())
	if err != nil {
		t.Fatalf("create meta: %s", err)
	}
	m := metaClient.(*dbMeta)
	t.Cleanup(func() { _ = m.Shutdown() })
	if err := m.Reset(); err != nil {
		t.Fatalf("reset meta: %s", err)
	}
	format := testFormat()
	format.TrashDays = 1
	if err := m.Init(format, true); err != nil {
		t.Fatalf("init meta: %s", err)
	}

	ctx := Background()
	var trash Ino
	if st := m.checkTrash(RootInode, &trash); st != 0 {
		t.Fatalf("check trash: %s", st)
	}

	var inode Ino
	var attr Attr
	if st := m.Mknod(ctx, RootInode, "victim", TypeFile, 0644, 022, 0, "", &inode, &attr); st != 0 {
		t.Fatalf("mknod victim: %s", st)
	}
	saved := node{Inode: inode}
	if ok, err := m.db.Get(&saved); err != nil || !ok {
		t.Fatalf("get victim node: ok=%t err=%v", ok, err)
	}
	if n, err := m.db.Delete(&node{Inode: inode}); err != nil || n != 1 {
		t.Fatalf("delete victim node: rows=%d err=%v", n, err)
	}

	// The first unlink attempt sees the missing node and disables trash, then
	// hits SQLITE_BUSY. Its retry sees the node restored by this transaction.
	writer := m.db.NewSession()
	t.Cleanup(func() { _ = writer.Close() })
	if err := writer.Begin(); err != nil {
		t.Fatalf("begin concurrent writer: %s", err)
	}
	t.Cleanup(func() { _ = writer.Rollback() })
	if _, err := writer.Insert(&saved); err != nil {
		t.Fatalf("restore victim node: %s", err)
	}

	retryLogger := &commitOnSQLiteBusyLogger{
		ContextLogger: m.db.Logger(),
		commit:        writer.Commit,
	}
	m.db.SetLogger(retryLogger)
	m.db.ShowSQL(true)

	if st := m.Unlink(ctx, RootInode, "victim"); st != 0 {
		t.Fatalf("unlink after retry: %s", st)
	}
	if !retryLogger.committed {
		t.Fatal("expected SQLite BUSY retry was not triggered")
	}
	if retryLogger.commitErr != nil {
		t.Fatalf("commit concurrent node restore: %s", retryLogger.commitErr)
	}

	var got Ino
	var gotAttr Attr
	trashName := m.trashEntry(RootInode, inode, "victim")
	if st := m.Lookup(ctx, trash, trashName, &got, &gotAttr, false); st != 0 {
		t.Fatalf("lookup victim in trash: %s", st)
	}
	if got != inode {
		t.Fatalf("victim in trash: inode=%d, want %d", got, inode)
	}
}

func TestSQLiteBatchUpdateChunkRefs(t *testing.T) {
	metaClient, err := newSQLMeta("sqlite3", path.Join(t.TempDir(), "jfs-batch-chunk-refs.db"), testConfig())
	if err != nil {
		t.Fatalf("create meta: %s", err)
	}
	m := metaClient.(*dbMeta)
	t.Cleanup(func() { _ = m.Shutdown() })
	if err := m.Reset(); err != nil {
		t.Fatalf("reset meta: %s", err)
	}
	if err := m.Init(testFormat(), true); err != nil {
		t.Fatalf("init meta: %s", err)
	}

	ctx := Background()
	var srcDir, dstDir Ino
	if st := m.Mkdir(ctx, RootInode, "src_refs", 0777, 022, 0, &srcDir, nil); st != 0 {
		t.Fatalf("mkdir src_refs: %s", st)
	}
	if st := m.Mkdir(ctx, RootInode, "dst_refs", 0777, 022, 0, &dstDir, nil); st != 0 {
		t.Fatalf("mkdir dst_refs: %s", st)
	}

	var srcFile Ino
	if st := m.Mknod(ctx, srcDir, "file", TypeFile, 0644, 022, 0, "", &srcFile, nil); st != 0 {
		t.Fatalf("mknod file: %s", st)
	}
	var slice1, slice2 uint64
	if st := m.NewSlice(ctx, &slice1); st != 0 {
		t.Fatalf("new slice1: %s", st)
	}
	if st := m.NewSlice(ctx, &slice2); st != 0 {
		t.Fatalf("new slice2: %s", st)
	}
	const sliceSize = uint32(4096)
	if st := m.Write(ctx, srcFile, 0, 0, Slice{Id: slice1, Size: sliceSize, Len: sliceSize}, time.Now()); st != 0 {
		t.Fatalf("write slice1: %s", st)
	}
	if st := m.Write(ctx, srcFile, 0, sliceSize, Slice{Id: slice2, Size: sliceSize, Len: sliceSize}, time.Now()); st != 0 {
		t.Fatalf("write slice2: %s", st)
	}
	if got := sqlSliceRefCount(t, m, slice1, sliceSize); got != 1 {
		t.Fatalf("slice1 refs before clone: got %d, want 1", got)
	}
	if got := sqlSliceRefCount(t, m, slice2, sliceSize); got != 1 {
		t.Fatalf("slice2 refs before clone: got %d, want 1", got)
	}

	var entries []*Entry
	if st := m.Readdir(ctx, srcDir, 1, &entries); st != 0 {
		t.Fatalf("readdir src_refs: %s", st)
	}
	var batchEntries []*Entry
	for _, e := range entries {
		name := string(e.Name)
		if name != "." && name != ".." {
			batchEntries = append(batchEntries, e)
		}
	}
	var cloned uint64
	if st := m.getBase().BatchClone(ctx, srcDir, dstDir, batchEntries, CLONE_MODE_PRESERVE_ATTR, 022, &cloned); st != 0 {
		t.Fatalf("batch clone: %s", st)
	}
	if cloned != 1 {
		t.Fatalf("batch clone count: got %d, want 1", cloned)
	}
	if got := sqlSliceRefCount(t, m, slice1, sliceSize); got != 2 {
		t.Fatalf("slice1 refs after clone: got %d, want 2", got)
	}
	if got := sqlSliceRefCount(t, m, slice2, sliceSize); got != 2 {
		t.Fatalf("slice2 refs after clone: got %d, want 2", got)
	}

	var dstFile Ino
	var dstAttr Attr
	if st := m.Lookup(ctx, dstDir, "file", &dstFile, &dstAttr, false); st != 0 {
		t.Fatalf("lookup cloned file: %s", st)
	}
	m.OnMsg(DeleteSlice, func(args ...interface{}) error {
		t.Fatalf("slice %d should still have a reference", args[0].(uint64))
		return nil
	})
	if err := m.deleteChunk(dstFile, 0); err != nil {
		t.Fatalf("delete cloned chunk: %s", err)
	}
	if got := sqlSliceRefCount(t, m, slice1, sliceSize); got != 1 {
		t.Fatalf("slice1 refs after deleting clone chunk: got %d, want 1", got)
	}
	if got := sqlSliceRefCount(t, m, slice2, sliceSize); got != 1 {
		t.Fatalf("slice2 refs after deleting clone chunk: got %d, want 1", got)
	}
}

func sqlSliceRefCount(t *testing.T, m *dbMeta, id uint64, size uint32) int {
	t.Helper()
	ref := sliceRef{Id: id}
	ok, err := m.db.Get(&ref)
	if err != nil {
		t.Fatalf("get slice ref %d: %s", id, err)
	}
	if !ok {
		return 0
	}
	if ref.Size != size {
		t.Fatalf("slice ref %d size: got %d, want %d", id, ref.Size, size)
	}
	return ref.Refs
}

type insertCountingLogger struct {
	xormlog.ContextLogger
	table  *regexp.Regexp
	mu     sync.Mutex
	counts map[string]int
}

func (l *insertCountingLogger) BeforeSQL(xormlog.LogContext) {}

func (l *insertCountingLogger) AfterSQL(ctx xormlog.LogContext) {
	if m := l.table.FindStringSubmatch(ctx.SQL); m != nil && ctx.Err == nil {
		l.mu.Lock()
		l.counts[m[1]]++
		l.mu.Unlock()
	}
}

func (l *insertCountingLogger) IsShowSQL() bool { return true }

func TestSQLiteBatchCloneMultiRowInsert(t *testing.T) {
	metaClient, err := newSQLMeta("sqlite3", path.Join(t.TempDir(), "jfs-batch-clone-insert.db"), testConfig())
	if err != nil {
		t.Fatalf("create meta: %s", err)
	}
	m := metaClient.(*dbMeta)
	t.Cleanup(func() { _ = m.Shutdown() })
	if err := m.Reset(); err != nil {
		t.Fatalf("reset meta: %s", err)
	}
	if err := m.Init(testFormat(), true); err != nil {
		t.Fatalf("init meta: %s", err)
	}

	ctx := Background()
	var srcDir, dstDir Ino
	if st := m.Mkdir(ctx, RootInode, "src_insert", 0777, 022, 0, &srcDir, nil); st != 0 {
		t.Fatalf("mkdir src_insert: %s", st)
	}
	if st := m.Mkdir(ctx, RootInode, "dst_insert", 0777, 022, 0, &dstDir, nil); st != 0 {
		t.Fatalf("mkdir dst_insert: %s", st)
	}

	// Enough rows for several multi-row statements per table.
	batch := min(200, m.getTxnBatchNum())
	files, symlinks := 3*batch+7, batch+1
	const sliceSize = uint32(4096)
	slices := make(map[string]uint64, files)
	xattrs := make(map[string]bool)
	for i := 0; i < files; i++ {
		name := fmt.Sprintf("f%d", i)
		var ino Ino
		if st := m.Mknod(ctx, srcDir, name, TypeFile, 0644, 022, 0, "", &ino, nil); st != 0 {
			t.Fatalf("mknod %s: %s", name, st)
		}
		var id uint64
		if st := m.NewSlice(ctx, &id); st != 0 {
			t.Fatalf("new slice: %s", st)
		}
		if st := m.Write(ctx, ino, 0, 0, Slice{Id: id, Size: sliceSize, Len: sliceSize}, time.Now()); st != 0 {
			t.Fatalf("write %s: %s", name, st)
		}
		slices[name] = id
		if i%3 == 0 {
			if st := m.SetXattr(ctx, ino, "user.name", []byte(name), XattrCreateOrReplace); st != 0 {
				t.Fatalf("setxattr %s: %s", name, st)
			}
			xattrs[name] = true
		}
	}
	for i := 0; i < symlinks; i++ {
		var ino Ino
		if st := m.Symlink(ctx, srcDir, fmt.Sprintf("s%d", i), fmt.Sprintf("/target/%d", i), &ino, nil); st != 0 {
			t.Fatalf("symlink s%d: %s", i, st)
		}
	}

	var entries []*Entry
	if st := m.Readdir(ctx, srcDir, 1, &entries); st != 0 {
		t.Fatalf("readdir src_insert: %s", st)
	}
	var batchEntries []*Entry
	for _, e := range entries {
		if name := string(e.Name); name != "." && name != ".." {
			batchEntries = append(batchEntries, e)
		}
	}

	counter := &insertCountingLogger{
		ContextLogger: m.db.Logger(),
		table:         regexp.MustCompile(`(?i)^\s*INSERT\s+INTO\s+\W?` + regexp.QuoteMeta(m.tablePrefix) + `(\w+)`),
		counts:        make(map[string]int),
	}
	m.db.SetLogger(counter)
	var cloned uint64
	st := m.getBase().BatchClone(ctx, srcDir, dstDir, batchEntries, CLONE_MODE_PRESERVE_ATTR, 022, &cloned)
	m.db.SetLogger(counter.ContextLogger)
	if st != 0 {
		t.Fatalf("batch clone: %s", st)
	}
	if int(cloned) != files+symlinks {
		t.Fatalf("batch clone count: got %d, want %d", cloned, files+symlinks)
	}
	for table, rows := range map[string]int{
		"node":    files + symlinks,
		"edge":    files + symlinks,
		"chunk":   files,
		"symlink": symlinks,
		"xattr":   len(xattrs),
	} {
		if got, want := counter.counts[table], (rows+batch-1)/batch; got != want {
			t.Fatalf("INSERT statements for %d %s rows: got %d, want %d", rows, table, got, want)
		}
	}

	var cloneEntries []*Entry
	if st := m.Readdir(ctx, dstDir, 1, &cloneEntries); st != 0 {
		t.Fatalf("readdir dst_insert: %s", st)
	}
	var seen int
	for _, e := range cloneEntries {
		name := string(e.Name)
		if name == "." || name == ".." {
			continue
		}
		seen++
		if e.Attr.Typ == TypeSymlink {
			var target []byte
			if st := m.ReadLink(ctx, e.Inode, &target); st != 0 || string(target) != "/target/"+name[1:] {
				t.Fatalf("readlink cloned %s: %s %q", name, st, target)
			}
			continue
		}
		var got []Slice
		if st := m.Read(ctx, e.Inode, 0, &got); st != 0 || len(got) != 1 || got[0].Id != slices[name] {
			t.Fatalf("read cloned %s: %s %+v", name, st, got)
		}
		if refs := sqlSliceRefCount(t, m, slices[name], sliceSize); refs != 2 {
			t.Fatalf("refs of slice in %s: got %d, want 2", name, refs)
		}
		var value []byte
		st := m.GetXattr(ctx, e.Inode, "user.name", &value)
		if xattrs[name] && (st != 0 || string(value) != name) {
			t.Fatalf("getxattr cloned %s: %s %q", name, st, value)
		} else if !xattrs[name] && st != ENOATTR {
			t.Fatalf("getxattr cloned %s: got %s, want ENOATTR", name, st)
		}
	}
	if seen != files+symlinks {
		t.Fatalf("cloned entries: got %d, want %d", seen, files+symlinks)
	}
}

func TestMySQLClient(t *testing.T) { //skip mutate
	m, err := newSQLMeta("mysql", "root:@/dev", testConfig())
	if err != nil || m.Name() != "mysql" {
		t.Fatalf("create meta: %s", err)
	}
	testMeta(t, m)
}

func TestMySQLRetryDialError(t *testing.T) { //skip mutate
	var failDials atomic.Int32
	mysql.RegisterDialContext("jfs-flaky-tcp", func(ctx context.Context, addr string) (net.Conn, error) {
		var d net.Dialer
		if failDials.Add(-1) >= 0 {
			addr = "127.0.0.1:1" // nothing listens here: a real "connect: connection refused" dial error
		}
		return d.DialContext(ctx, "tcp", addr)
	})
	m, err := newSQLMeta("mysql", "root:@jfs-flaky-tcp(127.0.0.1:3306)/dev", testConfig())
	if err != nil {
		t.Fatalf("create meta: %s", err)
	}
	t.Cleanup(func() { _ = m.Shutdown() })
	if err := m.Reset(); err != nil {
		t.Fatalf("reset meta: %s", err)
	}
	if err := m.Init(testFormat(), true); err != nil {
		t.Fatalf("init meta: %s", err)
	}
	ctx := Background()
	var inode Ino
	var attr Attr
	if st := m.Create(ctx, RootInode, "f", 0644, 022, 0, &inode, &attr); st != 0 {
		t.Fatalf("create: %s", st)
	}
	t.Cleanup(func() { m.Close(ctx, inode) })

	m.(*dbMeta).db.DB().SetMaxIdleConns(0) // every statement opens a new connection
	failDials.Store(3)
	if st := m.Write(ctx, inode, 0, 0, Slice{Id: 1, Size: 100, Len: 100}, time.Now()); st != 0 {
		t.Fatalf("write during a short connect outage: %s", st)
	}
	if failDials.Load() >= 0 {
		t.Fatalf("dial failures were not injected")
	}
	dnsErr := &net.OpError{Op: "dial", Net: "tcp", Err: &net.DNSError{Err: "Temporary failure in name resolution", Name: "db", IsTemporary: true}}
	if !m.(*dbMeta).shouldRetry(dnsErr) {
		t.Fatalf("DNS lookup failure should be retried")
	}
	// an established connection may have executed the statement already
	if m.(*dbMeta).shouldRetry(&net.OpError{Op: "read", Net: "tcp", Err: syscall.ECONNRESET}) {
		t.Fatalf("read error on an established connection should not be retried")
	}
}

func TestSQLBackupStatsUnsupported(t *testing.T) {
	client, err := newSQLMeta("sqlite3", path.Join(t.TempDir(), "stats.db"), testConfig())
	if err != nil {
		t.Fatal(err)
	}
	m := client.(*dbMeta)
	t.Cleanup(func() { _ = m.Shutdown() })
	if stats, err := m.GetBackupStats(Background()); err != nil || stats != nil {
		t.Fatalf("SQLite must keep its existing backup policy: stats=%+v, err=%v", stats, err)
	}
}

func TestPostgreSQLClientBackupStats(t *testing.T) {
	if os.Getenv("SKIP_NON_CORE") == "true" {
		t.Skip("skip non-core test")
	}
	// Identical table names in two schemas must resolve to the volume selected
	// by search_path. Each schema also exercises a custom table prefix.
	client, err := newSQLMeta("postgres", "localhost:5432/test?sslmode=disable&table_prefix=backup_stats", testConfig())
	if err != nil {
		t.Fatal(err)
	}
	public := client.(*dbMeta)
	t.Cleanup(func() { _ = public.Reset(); _ = public.Shutdown() })
	schema := fmt.Sprintf("backup_stats_%d", time.Now().UnixNano())
	if _, err := public.db.Exec("CREATE SCHEMA " + public.db.Quote(schema)); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = public.db.Exec("DROP SCHEMA " + public.db.Quote(schema) + " CASCADE") })
	parent := t
	for _, tt := range []struct {
		name    string
		pending int
	}{
		{"public", 3},
		{schema, 7},
	} {
		t.Run(tt.name, func(t *testing.T) {
			client, err := newSQLMeta("postgres", "localhost:5432/test?sslmode=disable&table_prefix=backup_stats&search_path="+tt.name, testConfig())
			if err != nil {
				t.Fatal(err)
			}
			m := client.(*dbMeta)
			parent.Cleanup(func() { _ = m.Reset(); _ = m.Shutdown() })
			if err := m.Reset(); err != nil {
				t.Fatal(err)
			}
			if err := m.Init(testFormat(), true); err != nil {
				t.Fatal(err)
			}
			var live Ino
			if st := m.Mknod(Background(), RootInode, "live", TypeFile, 0644, 0, 0, "", &live, nil); st != 0 {
				t.Fatal(st)
			}
			if st := m.Write(Background(), live, 0, 0, Slice{Id: 1, Size: 4096, Len: 4096}, time.Now()); st != 0 {
				t.Fatal(st)
			}
			// A valid chunk history large enough to exercise PostgreSQL TOAST.
			rng := rand.New(rand.NewSource(1))
			var value []byte
			for i := 0; i < 2048; i++ {
				value = append(value, marshalSlice(uint32(rng.Intn(ChunkSize-4096)), 1, 4096, 0, 4096)...)
			}
			if err := m.txn(func(s *xorm.Session) error {
				if _, err := s.Where("inode = ?", live).Cols("slices").Update(&chunk{Slices: value}); err != nil {
					return err
				}
				if _, err := s.ID(1).Cols("refs").Update(&sliceRef{Refs: 2048}); err != nil {
					return err
				}
				for i := 0; i < tt.pending; i++ {
					inode := Ino(10000 + i)
					id := uint64(i + 2)
					if _, err := s.Insert(&delfile{Inode: inode, Length: 4096, Expire: 1},
						&chunk{Inode: inode, Slices: marshalSlice(0, id, 4096, 0, 4096)},
						&sliceRef{Id: id, Size: 4096, Refs: 1}); err != nil {
						return err
					}
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			for _, name := range []string{"node", "delfile", "chunk", "chunk_ref"} {
				if _, err := m.db.Exec("ANALYZE " + m.db.Quote(m.tablePrefix+name)); err != nil {
					t.Fatal(err)
				}
			}
			stats, err := m.GetBackupStats(Background())
			if err != nil {
				t.Fatal(err)
			}
			if stats.Inodes != 2 || stats.PendingFiles != uint64(tt.pending) || stats.MaxTableRows != uint64(tt.pending+1) {
				t.Fatalf("unexpected workload estimate: %+v", stats)
			}
			var heapBytes, toastBytes uint64
			for _, name := range []string{"node", "delfile", "chunk", "chunk_ref"} {
				var size struct{ HeapBytes, ToastBytes uint64 }
				query := "SELECT pg_relation_size(oid) AS heap_bytes, " +
					"CASE WHEN reltoastrelid = 0 THEN 0 ELSE pg_relation_size(reltoastrelid) END AS toast_bytes " +
					"FROM pg_catalog.pg_class WHERE oid = to_regclass(?)"
				if ok, err := m.db.SQL(query, m.db.Quote(m.tablePrefix+name)).Get(&size); err != nil || !ok {
					t.Fatalf("read table sizes for %s: found=%v, err=%v", name, ok, err)
				}
				heapBytes += size.HeapBytes
				toastBytes += size.ToastBytes
			}
			if toastBytes == 0 || stats.DataBytes < heapBytes+toastBytes {
				t.Fatalf("missing TOAST data: stats=%+v, heap=%d, toast=%d", stats, heapBytes, toastBytes)
			}
			if _, err := m.db.Exec("DROP TABLE " + m.db.Quote(m.tablePrefix+"chunk_ref")); err != nil {
				t.Fatal(err)
			}
			if _, err := m.GetBackupStats(Background()); err == nil {
				t.Fatal("missing table must not produce a small-volume estimate")
			}
		})
	}
}

func testSQLMakeSnapRetainsExistingNodes(t *testing.T, m *dbMeta) {
	t.Helper()
	if err := m.Init(testFormat(), true); err != nil {
		t.Fatal(err)
	}
	ctx := Background()
	var live, opened Ino
	if st := m.Mknod(ctx, RootInode, "live", TypeFile, 0644, 0, 0, "", &live, nil); st != 0 {
		t.Fatal(st)
	}
	liveSlices := marshalSlice(0, 1, 4096, 0, 4096)
	if st := m.Write(ctx, live, 0, 0, Slice{Id: 1, Size: 4096, Len: 4096}, time.Now()); st != 0 {
		t.Fatal(st)
	}

	m.sid = 1 // Exercise sustained files without starting background cleanup.
	if st := m.Create(ctx, RootInode, "opened", 0644, 0, 0, &opened, nil); st != 0 {
		t.Fatal(st)
	}
	t.Cleanup(func() { m.of.Close(opened) })
	openedSlices := marshalSlice(0, 2, 4096, 0, 4096)
	if st := m.Write(ctx, opened, 0, 0, Slice{Id: 2, Size: 4096, Len: 4096}, time.Now()); st != 0 {
		t.Fatal(st)
	}
	if st := m.Unlink(ctx, RootInode, "opened"); st != 0 {
		t.Fatal(st)
	}

	const pending = 1000
	// Insert pending chunks directly so asynchronous cleanup cannot remove them.
	if err := m.txn(func(s *xorm.Session) error {
		for start := 0; start < pending; start += 100 {
			var files []delfile
			var chunks []chunk
			var refs []sliceRef
			for i := start; i < min(start+100, pending); i++ {
				inode := Ino(10000 + i)
				id := uint64(i + 3)
				files = append(files, delfile{Inode: inode, Length: 4096, Expire: 1})
				chunks = append(chunks, chunk{Inode: inode, Slices: marshalSlice(0, id, 4096, 0, 4096)})
				refs = append(refs, sliceRef{Id: id, Size: 4096, Refs: 1})
			}
			if _, err := s.Insert(&files); err != nil {
				return err
			}
			if _, err := s.Insert(&chunks); err != nil {
				return err
			}
			if _, err := s.Insert(&refs); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	progress := utils.NewProgress(true)
	defer progress.Done()
	defer func() { m.snap = nil }()
	if err := m.roTxn(ctx, func(s *xorm.Session) error {
		return m.makeSnap(s, progress.AddCountBar("Snapshot keys", 0))
	}); err != nil {
		t.Fatal(err)
	}
	if len(m.snap.chunk) != 2 {
		t.Fatalf("snapshot retained %d chunks; want only the live and open-but-unlinked chunks", len(m.snap.chunk))
	}
	for inode, want := range map[Ino][]byte{live: liveSlices, opened: openedSlices} {
		c := m.snap.chunk[fmt.Sprintf("%d-0", inode)]
		if c == nil || !bytes.Equal(c.Slices, want) {
			t.Fatalf("snapshot lost or changed chunk data for inode %d", inode)
		}
	}
	if n := m.snap.node[opened]; n == nil || n.Nlink != 0 {
		t.Fatal("fixture must retain an open-but-unlinked inode with zero links")
	}
	for _, tt := range []struct {
		bean interface{}
		want int64
	}{
		{&node{}, 3}, {&chunk{}, pending + 2}, {&delfile{}, pending}, {&sustained{}, 1},
	} {
		if got, err := m.db.Count(tt.bean); err != nil || got != tt.want {
			t.Fatalf("snapshot changed %T records: got=%d, want=%d, err=%v", tt.bean, got, tt.want, err)
		}
	}
}

func TestSQLMakeSnapRetainsExistingNodes(t *testing.T) {
	client, err := newSQLMeta("sqlite3", path.Join(t.TempDir(), "snapshot.db"), testConfig())
	if err != nil {
		t.Fatal(err)
	}
	m := client.(*dbMeta)
	t.Cleanup(func() { _ = m.Shutdown() })
	testSQLMakeSnapRetainsExistingNodes(t, m)
}

func TestPostgreSQLClientMakeSnapRetainsExistingNodes(t *testing.T) {
	if os.Getenv("SKIP_NON_CORE") == "true" {
		t.Skip("skip non-core test")
	}
	prefix := fmt.Sprintf("snapshot_nodes_%d", time.Now().UnixNano())
	client, err := newSQLMeta("postgres", "localhost:5432/test?sslmode=disable&table_prefix="+prefix, testConfig())
	if err != nil {
		t.Fatal(err)
	}
	m := client.(*dbMeta)
	t.Cleanup(func() { _ = m.Reset(); _ = m.Shutdown() })
	if err := m.Reset(); err != nil {
		t.Fatal(err)
	}
	testSQLMakeSnapRetainsExistingNodes(t, m)
}

type transientDumpWriter struct {
	buf   bytes.Buffer
	calls int
}

func (w *transientDumpWriter) Write(p []byte) (int, error) {
	w.calls++
	if w.calls == 1 && len(p) > 0 {
		n, _ := w.buf.Write(p[:1])
		return n, io.EOF
	}
	return w.buf.Write(p)
}

func TestPostgreSQLClientDumpMetaNoRetryOnOutputError(t *testing.T) {
	if os.Getenv("SKIP_NON_CORE") == "true" {
		t.Skip("skip non-core test")
	}

	prefix := fmt.Sprintf("dump_retry_%d", time.Now().UnixNano())
	client, err := newSQLMeta("postgres",
		"localhost:5432/test?sslmode=disable&table_prefix="+prefix, testConfig())
	if err != nil {
		t.Fatal(err)
	}
	m := client.(*dbMeta)
	t.Cleanup(func() { _ = m.Reset(); _ = m.Shutdown() })
	if err := m.Reset(); err != nil {
		t.Fatal(err)
	}
	if err := m.Init(testFormat(), true); err != nil {
		t.Fatal(err)
	}

	for _, fast := range []bool{true, false} {
		t.Run(fmt.Sprintf("fast=%v", fast), func(t *testing.T) {
			w := &transientDumpWriter{}
			err := m.DumpMeta(w, RootInode, 1, false, fast, true)
			if !errors.Is(err, io.EOF) || w.calls != 1 || w.buf.Len() != 1 {
				t.Fatalf("got error=%v, writer calls=%d, output bytes=%d; want io.EOF, one call and one byte",
					err, w.calls, w.buf.Len())
			}
		})
	}
}

func TestPostgreSQLClient(t *testing.T) { //skip mutate
	if os.Getenv("SKIP_NON_CORE") == "true" {
		t.Skipf("skip non-core test")
	}
	m, err := newSQLMeta("postgres", "localhost:5432/test?sslmode=disable", testConfig())
	if err != nil || m.Name() != "postgres" {
		t.Fatalf("create meta: %s", err)
	}
	testMeta(t, m)
}

func TestPostgreSQLClientWithSearchPath(t *testing.T) { //skip mutate
	_, err := newSQLMeta("postgres", "localhost:5432/test?sslmode=disable&search_path=juicefs,public", testConfig())
	if !strings.Contains(err.Error(), "currently, only one schema is supported in search_path") {
		t.Fatalf("TestPostgreSQLClientWithSearchPath error: %s", err)
	}
}

func TestRecoveryMysqlPwd(t *testing.T) { //skip mutate
	testCase := []struct {
		addr   string
		expect string
	}{
		// no password
		{"root@(localhost:3306)/db1",
			"root@(localhost:3306)/db1",
		},
		// no password
		{"root:@(localhost:3306)/db1",
			"root:@(localhost:3306)/db1",
		},

		{"root::@@(localhost:3306)/db1",
			"root::@@(localhost:3306)/db1",
		},

		{"root:@:@(localhost:3306)/db1",
			"root:@:@(localhost:3306)/db1",
		},

		// no special char
		{"root:password@(localhost:3306)/db1",
			"root:password@(localhost:3306)/db1",
		},

		// set from env @
		{"root:pass%40word@(localhost:3306)/db1",
			"root:pass@word@(localhost:3306)/db1",
		},

		// direct pass special char @
		{"root:pass@word@(localhost:3306)/db1",
			"root:pass@word@(localhost:3306)/db1",
		},

		// set from env |
		{"root:pass%7Cword@(localhost:3306)/db1",
			"root:pass|word@(localhost:3306)/db1",
		},

		// direct pass special char |
		{"root:pass|word@(localhost:3306)/db1",
			"root:pass|word@(localhost:3306)/db1",
		},

		// set from env :
		{"root:pass%3Aword@(localhost:3306)/db1",
			"root:pass:word@(localhost:3306)/db1",
		},

		// direct pass special char :
		{"root:pass:word@(localhost:3306)/db1",
			"root:pass:word@(localhost:3306)/db1",
		},
	}
	for _, tc := range testCase {
		if got := recoveryMysqlPwd(tc.addr); got != tc.expect {
			t.Fatalf("recoveryMysqlPwd error: expect %s but got %s", tc.expect, got)
		}
	}
}

func TestGetCustomConfig(t *testing.T) {
	u := "mysql://root:password@tcp(localhost:3306)/db1?max_open_conns=100&notDefine=str"
	_, after, _ := strings.Cut(u, "?")
	query, err := url.ParseQuery(after)
	if err != nil {
		t.Fatalf("url parse query error: %s", err)
	}
	maxOpenConns, err := extractCustomConfig(&query, "max_open_conns", 1)
	if err != nil {
		t.Fatalf("getCustomConfig error: %s", err)
	}
	if maxOpenConns != 100 {
		t.Fatalf("getCustomConfig error: expect 100 but got %d", maxOpenConns)
	}
	if query.Has("max_open_conns") {
		t.Fatalf("getCustomConfig error: expect not found but found")
	}

	not, err := extractCustomConfig(&query, "notSetKey", "default")
	if err != nil {
		t.Fatalf("getCustomConfig error: %s", err)
	}
	if not != "default" {
		t.Fatalf("getCustomConfig error: expect default but got %s", not)
	}
	if !query.Has("notDefine") {
		t.Fatalf("getCustomConfig error: expect found but not")
	}

}
