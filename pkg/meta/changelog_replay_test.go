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
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	aclAPI "github.com/juicedata/juicefs/pkg/acl"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func newTestReplayer(t *testing.T) (*Replayer, *baseMeta) {
	dir := t.TempDir()
	uris := []string{"sqlite3://" + filepath.Join(dir, "src.db"), "sqlite3://" + filepath.Join(dir, "dst.db")}
	for _, uri := range uris {
		m := NewClient(uri, DefaultConf())
		if err := m.Init(&Format{Name: "test", UUID: "replay", Storage: "file", Bucket: dir + "/", BlockSize: 4096, DirStats: true, UserGroupQuota: true}, true); err != nil {
			t.Fatalf("init %s: %s", uri, err)
		}
		_ = m.Shutdown()
	}
	src := NewClient(uris[0], DefaultConf())
	if _, err := src.Load(true); err != nil {
		t.Fatalf("load source: %s", err)
	}
	r, err := NewReplayer(uris[1], src, false)
	if err != nil {
		t.Fatalf("new replayer: %s", err)
	}
	if r.progressLog, err = os.Create(filepath.Join(dir, "progress")); err != nil {
		t.Fatalf("create progress log: %s", err)
	}
	t.Cleanup(func() { _ = r.Close(); _ = src.Shutdown() })
	return r, r.dst.getBase()
}

func replayEntry(t *testing.T, r *Replayer, entry string) {
	t.Helper()
	e, err := ParseChangeEntry(1, "1.0|"+entry+"|(3,1)")
	if err != nil {
		t.Fatalf("parse %s: %s", entry, err)
	}
	if err = r.Replay(Background(), e); err != nil {
		t.Fatalf("replay %s: %s", entry, err)
	}
}

func TestMergeAttrReplayMode(t *testing.T) {
	srcMode := uint16(0640)
	replay := &replayState{Mode: &srcMode}
	for _, c := range []struct {
		name  string
		ctx   Context
		state *replayState
		set   uint16
		mode  uint16
	}{
		{"root chgrp keeps sgid", Background(), nil, SetAttrGID, 02644},
		{"replay chgrp keeps source mode", Background(), replay, SetAttrGID, srcMode},
		{"replay chown and chmod keep source mode", Background(), replay, SetAttrUID | SetAttrMode, srcMode},
	} {
		t.Run(c.name, func(t *testing.T) {
			cur := &Attr{Typ: TypeFile, Mode: 02644, Uid: 1000, Gid: 1000}
			attr := &Attr{Mode: srcMode, Uid: 1001, Gid: 1001}
			m := &baseMeta{}
			m.replay.Store(c.state)
			dirty, st := m.mergeAttr(c.ctx, 2, c.set, cur, attr, time.Now(), nil)
			require.Zero(t, st)
			require.NotNil(t, dirty)
			assert.Equal(t, c.mode, dirty.Mode)
		})
	}
}

func TestReplaySetQuotaRefreshesCache(t *testing.T) {
	r, dst := newTestReplayer(t)
	if _, err := dst.en.doSetQuota(Background(), UserQuotaType, 1000, &Quota{MaxSpace: -1, MaxInodes: 1, UsedSpace: 4096, UsedInodes: 1}); err != nil {
		t.Fatalf("set baseline quota: %s", err)
	}
	dst.loadQuotas()
	replayEntry(t, r, fmt.Sprintf("SETQUOTA(%d,1000,-1,100,-1,-1)", UserQuotaType))
	replayEntry(t, r, "CREATE(1,new,1000,1000,1,420,18,,Keep,true,0,420):5000")
}

func TestReplayDirStatWithPendingUpdates(t *testing.T) {
	r, dst := newTestReplayer(t)
	var d, e Ino
	var attr Attr
	if st := dst.Mkdir(Background(), RootInode, "d", 0755, 0, 0, &d, &attr); st != 0 {
		t.Fatalf("mkdir d: %s", st)
	}
	if st := dst.Mkdir(Background(), RootInode, "e", 0755, 0, 0, &e, &attr); st != 0 {
		t.Fatalf("mkdir e: %s", st)
	}
	dst.doFlushDirStat()
	replayEntry(t, r, fmt.Sprintf("CREATE(%d,f,0,0,1,420,18,,Keep,true,0,420):5000", d))
	replayEntry(t, r, fmt.Sprintf("DIRSTAT(%d,0,4096,1)", d))
	replayEntry(t, r, fmt.Sprintf("LINK(5000,%d,g,true):2", e))
	replayEntry(t, r, "WRITE(5000,0,0,1,4096,1716440753,0):1") // hard-linked: parents are resolved separately
	replayEntry(t, r, fmt.Sprintf("DIRSTAT(%d,4096,4096,1)", d))
	replayEntry(t, r, fmt.Sprintf("DIRSTAT(%d,4096,4096,1)", e))
	dst.doFlushDirStat()
	for _, ino := range []Ino{d, e} {
		if st, eno := dst.en.doGetDirStat(Background(), ino, false); eno != 0 || *st != (dirStat{4096, 4096, 1}) {
			t.Fatalf("dir stat of %d: %+v, %s", ino, st, eno)
		}
	}
}

type blockingDirStatFlushEngine struct {
	engine
	once             sync.Once
	entered, release chan struct{}
}

func (e *blockingDirStatFlushEngine) doUpdateDirStat(ctx Context, batch map[Ino]dirStat) error {
	e.once.Do(func() { close(e.entered); <-e.release })
	return e.engine.doUpdateDirStat(ctx, batch)
}

func TestReplayMoveInheritsMetadata(t *testing.T) {
	rule := &aclAPI.Rule{
		Owner: 7, Group: 5, Mask: 5,
		NamedUsers: []aclAPI.Entry{{Id: 1001, Perm: 5}},
	}
	t.Run("default ACL", func(t *testing.T) {
		testReplayInheritedMove(t, rule, rule.ChildAccessACL(0666).GetMode())
	})
	t.Run("umask", func(t *testing.T) { testReplayInheritedMove(t, nil, 0600) })
}

func testReplayInheritedMove(t *testing.T, rule *aclAPI.Rule, wantMode uint16) {
	t.Helper()
	r, _ := newTestReplayer(t)
	ctx := Background()
	const stageName = "staged,upload"
	const targetName = "target"
	const finalName = "renamed,upload"
	var target, staged Ino
	for _, m := range []Meta{r.src, r.dst} {
		target = setupRenameInheritanceTarget(t, m, targetName, rule)
		if st := m.SetAttr(ctx, target, SetAttrMode, 0, &Attr{Mode: 0777}); st != 0 {
			t.Fatalf("set target mode: %s", st)
		}
		staged = createRenameStage(t, m, stageName)
	}

	src := r.src.(*dbMeta)
	format := src.getFormat().Clone()
	format.ChangeLog = true
	if err := src.Init(format, false); err != nil {
		t.Fatalf("enable source changelog: %s", err)
	}
	// Without setgid, the source resolves GID from the caller. Replay runs as
	// a different caller and must use the logged GID.
	caller := NewContext(0, 0, []uint32{9876}).WithValue(CtxKey("behavior"), "linux")
	if st := src.RenameWithInheritedMetadata(caller, RootInode, stageName, target, finalName, 0, 0666, 077, nil, nil); st != 0 {
		t.Fatalf("rename staged file on source: %s", st)
	}
	var logs []changeLog
	if err := src.db.Find(&logs); err != nil {
		t.Fatalf("read source changelog: %s", err)
	}
	var moves int
	for _, log := range logs {
		entry, err := ParseChangeEntry(log.Id, log.Entry)
		if err != nil {
			t.Fatal(err)
		}
		if entry.Op != OpMoveInherit {
			continue
		}
		moves++
		if err := entry.Validate(); err != nil {
			t.Fatal(err)
		}
		if err := r.Replay(ctx, entry); err != nil {
			t.Fatal(err)
		}
	}
	if moves != 1 {
		t.Fatalf("got %d inherited MOVE records, want one", moves)
	}

	for _, m := range []Meta{r.src, r.dst} {
		var inode Ino
		var attr Attr
		if st := m.Lookup(ctx, target, finalName, &inode, &attr, false); st != 0 || inode != staged || attr.Gid != 9876 || attr.Mode != wantMode {
			t.Fatalf("%s result inode=%d mode=%#o GID=%d status=%s", m.Name(), inode, attr.Mode, attr.Gid, st)
		}
		got := &aclAPI.Rule{}
		st := m.GetFacl(ctx, inode, aclAPI.TypeAccess, got)
		if rule == nil {
			if st != ENOATTR {
				t.Fatalf("%s unexpected access ACL: status=%s ACL=%s", m.Name(), st, got)
			}
		} else if wantACL := rule.ChildAccessACL(0666); st != 0 || !got.IsEqual(wantACL) {
			t.Fatalf("%s result ACL=%s status=%s, want %s", m.Name(), got, st, wantACL)
		}
	}
}

func TestReplayMoveDuringDirStatFlush(t *testing.T) {
	r, dst := newTestReplayer(t)
	ctx := Background()
	var q, a, b Ino
	var attr Attr
	if st := dst.Mkdir(ctx, RootInode, "q", 0755, 0, 0, &q, &attr); st != 0 {
		t.Fatalf("mkdir q: %s", st)
	}
	if st := dst.Mkdir(ctx, RootInode, "a", 0755, 0, 0, &a, &attr); st != 0 {
		t.Fatalf("mkdir a: %s", st)
	}
	if st := dst.Mkdir(ctx, a, "b", 0755, 0, 0, &b, &attr); st != 0 {
		t.Fatalf("mkdir b: %s", st)
	}
	if _, err := dst.en.doSetQuota(ctx, DirQuotaType, uint64(q), &Quota{MaxSpace: -1, MaxInodes: -1, UsedSpace: 0, UsedInodes: 0}); err != nil {
		t.Fatalf("set quota: %s", err)
	}
	dst.loadQuotas()
	dst.doFlushDirStat()

	blocking := &blockingDirStatFlushEngine{engine: dst.en, entered: make(chan struct{}), release: make(chan struct{})}
	dst.en = blocking
	replayEntry(t, r, fmt.Sprintf("CREATE(%d,f,0,0,1,420,18,,Keep,true,0,420):5000", b))
	flushed := make(chan struct{})
	go func() { dst.doFlushDirStat(); close(flushed) }() // a background flush takes the pending update of b
	<-blocking.entered
	go func() { time.Sleep(100 * time.Millisecond); close(blocking.release) }()
	replayEntry(t, r, fmt.Sprintf("MOVE(1,a,%d,a,0,0,0,false,true,true):%d", q, a))
	<-flushed
	dst.doFlushQuotas()

	quotas, _, _, err := dst.en.doLoadQuotas(ctx)
	if err != nil {
		t.Fatalf("load quotas: %s", err)
	}
	// a, b and f
	if got := quotas[uint64(q)]; got.UsedSpace != 3*align4K(0) || got.UsedInodes != 3 {
		t.Fatalf("quota usage of q: %+v", got)
	}
}

func TestReplayCloneStats(t *testing.T) {
	r, dst := newTestReplayer(t)
	ctx := Background()
	var s, d, f, l, q Ino
	var attr Attr
	if st := dst.Mkdir(ctx, RootInode, "s", 0755, 0, 0, &s, &attr); st != 0 {
		t.Fatalf("mkdir s: %s", st)
	}
	if st := dst.Mkdir(ctx, s, "d", 0755, 0, 0, &d, &attr); st != 0 {
		t.Fatalf("mkdir d: %s", st)
	}
	if st := dst.Mknod(ctx, s, "f", TypeFile, 0644, 0, 0, "", &f, &attr); st != 0 {
		t.Fatalf("mknod f: %s", st)
	}
	if st := dst.Fallocate(ctx, f, 0, 0, 5000, nil); st != 0 {
		t.Fatalf("fallocate f: %s", st)
	}
	if st := dst.Symlink(ctx, s, "l", "f", &l, &attr); st != 0 {
		t.Fatalf("symlink l: %s", st)
	}
	if st := dst.Mkdir(ctx, RootInode, "q", 0755, 0, 0, &q, &attr); st != 0 {
		t.Fatalf("mkdir q: %s", st)
	}
	if _, err := dst.en.doSetQuota(ctx, DirQuotaType, uint64(q), &Quota{MaxSpace: -1, MaxInodes: -1}); err != nil {
		t.Fatalf("set quota: %s", err)
	}
	dst.loadQuotas()
	dst.doFlushDirStat()

	// clone s to q/c, and l to q/lc
	replayEntry(t, r, fmt.Sprintf("CLONE(%d,%d,c,6000,0,0,true,0,0):6000", s, q))
	replayEntry(t, r, fmt.Sprintf("CLONEBATCH(6000,0,0,0,0,%d,f,%d,l):6001,6002", f, l))
	replayEntry(t, r, fmt.Sprintf("CLONE(%d,6000,d,6003,0,0,false,0,0):6003", d))
	replayEntry(t, r, fmt.Sprintf("ATTACH(6000,%d,c)", q))
	replayEntry(t, r, fmt.Sprintf("CLONE(%d,%d,lc,6004,0,0,true,0,0):6004", l, q))
	dst.doFlushDirStat()
	dst.doFlushQuotas()

	for ino, expect := range map[Ino]dirStat{
		q:    {0, 2 * align4K(0), 2},
		6000: {5000, align4K(5000) + 2*align4K(0), 3},
		6003: {},
	} {
		if st, eno := dst.en.doGetDirStat(ctx, ino, false); eno != 0 || st == nil || *st != expect {
			t.Fatalf("dir stat of %d: expect %+v, got %+v (%s)", ino, expect, st, eno)
		}
	}
	quotas, _, _, err := dst.en.doLoadQuotas(ctx)
	if err != nil {
		t.Fatalf("load quotas: %s", err)
	}
	// c, c/d, c/f, c/l and lc
	if got := quotas[uint64(q)]; got.UsedSpace != 4*align4K(0)+align4K(5000) || got.UsedInodes != 5 {
		t.Fatalf("quota usage of q: %+v", got)
	}
}

func TestReplayTruncateAndFallocateBounds(t *testing.T) {
	r, dst := newTestReplayer(t)
	ctx := Background()
	replayEntry(t, r, "CREATE(1,f,0,0,1,420,18,,Keep,true,0,420):5000")
	replayEntry(t, r, "WRITE(5000,0,0,1,4096,1716440753,0):1")

	entries := []string{
		fmt.Sprintf("TRUNCATE(5000,4096,%d,0)", uint64(maxFileSize)),
		fmt.Sprintf("TRUNCATE(5000,4096,%d,0)", uint64(math.MaxUint64)),
		fmt.Sprintf("FALLOCATE(5000,%d,1,%d)", uint64(maxFileSize), fallocKeepSize),
		fmt.Sprintf("FALLOCATE(5000,100,%d,%d)", uint64(math.MaxUint64-50), fallocPunchHole|fallocKeepSize),
	}
	for _, entry := range entries {
		e, err := ParseChangeEntry(1, "1.0|"+entry+"|(3,1)")
		if err != nil {
			t.Fatalf("parse %s: %s", entry, err)
		}
		err = r.Replay(ctx, e)
		if err == nil || !strings.Contains(err.Error(), syscall.EFBIG.Error()) {
			t.Fatalf("replay %s: got %v, want %v", entry, err, syscall.EFBIG)
		}
	}

	// Guard against uint64 addition overflow even if doFallocate is called directly.
	var delta dirStat
	var attr Attr
	if st := dst.en.doFallocate(ctx, 5000, fallocPunchHole|fallocKeepSize, 100, math.MaxUint64-50, &delta, &attr); st != 0 {
		t.Fatalf("doFallocate: %s", st)
	}
	var slices []Slice
	if st := dst.Read(ctx, 5000, 0, &slices); st != 0 {
		t.Fatalf("read chunk: %s", st)
	}
	if len(slices) != 2 || slices[0].Len != 100 || slices[1].Id != 0 || slices[1].Len != 3996 {
		t.Fatalf("unexpected slices after doFallocate clamp: %+v", slices)
	}
}

func TestReplayCompactChunkBounds(t *testing.T) {
	r, _ := newTestReplayer(t)
	ctx := Background()
	replayEntry(t, r, "CREATE(1,f,0,0,1,420,18,,Keep,true,0,420):5000")
	replayEntry(t, r, "WRITE(5000,0,0,1,4096,1716440753,0):1")

	cases := []struct {
		name    string
		skipped int64
		nslices int64
		wantErr string
	}{
		{"negative skipped", -1, 1, "argument 2"},
		{"overflow skipped", math.MaxInt32 + 1, 1, "argument 2"},
		{"zero nslices", 0, 0, "argument 3"},
		{"negative nslices", 0, -1, "argument 3"},
		{"overflow nslices", 0, math.MaxInt32 + 1, "argument 3"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			entry := fmt.Sprintf("COMPACTCHUNK(5000,0,%d,%d,0,2,4096)", tc.skipped, tc.nslices)
			e, err := ParseChangeEntry(1, "1.0|"+entry+"|(3,1)")
			if err != nil {
				t.Fatalf("parse %s: %s", entry, err)
			}
			err = r.Replay(ctx, e)
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("replay %s: got %v, want error containing %q", entry, err, tc.wantErr)
			}
		})
	}

	if st := r.applyCompactChunk(ctx, 5000, 0, math.MaxInt, 1, 0, 2, 4096); st != syscall.EINVAL {
		t.Fatalf("applyCompactChunk overflow: got %v, want EINVAL", st)
	}
}
