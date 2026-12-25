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
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/juicedata/juicefs/pkg/meta/pb"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
)

func newBackupTestMeta(t *testing.T, engine string) Meta {
	t.Helper()
	uri := engine + "://" + filepath.Join(t.TempDir(), "meta")
	if engine == "redis" {
		uri = os.Getenv("REDIS_ADDR")
		if uri == "" {
			uri = "redis://127.0.0.1:6379/14"
		}
	}
	m := NewClient(uri, nil)
	if err := m.Reset(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := m.Reset(); err != nil {
			t.Error(err)
		}
		if err := m.Shutdown(); err != nil {
			t.Error(err)
		}
	})
	return m
}

func TestDumpMetaV2RecordsSource(t *testing.T) {
	for engine, source := range map[string]pb.Footer_Engine{"redis": pb.Footer_REDIS, "sqlite3": pb.Footer_SQL, "badger": pb.Footer_KV} {
		t.Run(engine, func(t *testing.T) {
			m := newBackupTestMeta(t, engine)
			if err := m.Init(&Format{Name: "test"}, true); err != nil {
				t.Fatal(err)
			}
			var data bytes.Buffer
			if err := m.DumpMetaV2(Background(), &data, &DumpOption{Threads: 1}); err != nil {
				t.Fatal(err)
			}
			footer, err := (&BakFormat{}).ReadFooter(bytes.NewReader(data.Bytes()))
			if err != nil {
				t.Fatal(err)
			}
			if footer.Msg.Source != source {
				t.Fatalf("source: got %s, want %s", footer.Msg.Source, source)
			}
		})
	}
}

func TestDumpMetaV2SymlinkTargets(t *testing.T) {
	for _, engine := range []string{"redis", "sqlite3", "badger"} {
		t.Run(engine, func(t *testing.T) {
			ctx := Background()
			src := newBackupTestMeta(t, engine)
			if err := src.Init(&Format{Name: "test"}, true); err != nil {
				t.Fatal(err)
			}
			targets := []string{"item%41", "dir/a%20b%25", "%00", "100%", "plain", "\xff%2F"}
			inodes := make([]Ino, len(targets))
			for i, target := range targets {
				if st := src.Symlink(ctx, RootInode, fmt.Sprintf("link%d", i), target, &inodes[i], &Attr{}); st != 0 {
					t.Fatal(st)
				}
			}
			var data bytes.Buffer
			if err := src.DumpMetaV2(ctx, &data, &DumpOption{Threads: 1}); err != nil {
				t.Fatal(err)
			}
			dst := newBackupTestMeta(t, engine)
			if err := dst.LoadMetaV2(ctx, bytes.NewReader(data.Bytes()), &LoadOption{Threads: 1}); err != nil {
				t.Fatal(err)
			}
			for i, want := range targets {
				var got []byte
				if st := dst.ReadLink(ctx, inodes[i], &got); st != 0 {
					t.Fatal(st)
				}
				if string(got) != want {
					t.Errorf("readlink %d: got %q, want %q", inodes[i], got, want)
				}
				var attr Attr
				if st := dst.GetAttr(ctx, inodes[i], &attr); st != 0 {
					t.Fatal(st)
				}
				if attr.Length != uint64(len(got)) {
					t.Errorf("symlink %d: length %d, readlink returned %d bytes", inodes[i], attr.Length, len(got))
				}
			}
		})
	}
}

func makeCounterBackup(t *testing.T, source pb.Footer_Engine) []byte {
	t.Helper()
	var data bytes.Buffer
	bak := newBakFormat()
	bak.Footer.Msg.Source = source
	for _, batch := range []*pb.Batch{
		{Counters: []*pb.Counter{
			{Key: usedSpace, Value: 7}, {Key: totalInodes, Value: 8},
			{Key: "nextInode", Value: 9}, {Key: "nextChunk", Value: 10},
		}},
		{Nodes: []*pb.Node{{Inode: 23, Data: (&Attr{Typ: TypeFile, Length: 1, Nlink: 1}).Marshal()}}},
		{SliceRefs: []*pb.SliceRef{{Id: 30, Size: 1, Refs: 2}}},
		{Counters: []*pb.Counter{{Key: "nextSession", Value: 6}, {Key: "nextTrash", Value: 4}, {Key: "otherCounter", Value: 17}}},
	} {
		if err := bak.writeSegment(&data, newBakSegment(batch)); err != nil {
			t.Fatal(err)
		}
	}
	if err := bak.writeFooter(&data); err != nil {
		t.Fatal(err)
	}
	return data.Bytes()
}

type backupShortReader struct{ io.Reader }

func (r *backupShortReader) Read(p []byte) (int, error) {
	if len(p) > 1 {
		p = p[:1]
	}
	return r.Reader.Read(p)
}

func backupTestReader(t *testing.T, data []byte, input string) io.Reader {
	t.Helper()
	switch input {
	case "seekable":
		return bytes.NewReader(data)
	case "reader":
		return bytes.NewBuffer(data)
	case "short reads":
		return &backupShortReader{bytes.NewReader(data)}
	case "pipe":
		r, w, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { r.Close() })
		if _, err := w.Write(data); err != nil {
			w.Close()
			t.Fatal(err)
		}
		if err := w.Close(); err != nil {
			t.Fatal(err)
		}
		return r
	default:
		t.Fatalf("unknown input %q", input)
		return nil
	}
}

func TestLoadMetaV2CountersBySource(t *testing.T) {
	for _, engine := range []string{"redis", "sqlite3", "badger"} {
		t.Run(engine, func(t *testing.T) {
			for _, source := range []pb.Footer_Engine{pb.Footer_REDIS, pb.Footer_SQL, pb.Footer_KV, pb.Footer_UNKNOWN} {
				t.Run(source.String(), func(t *testing.T) {
					for _, input := range []string{"seekable", "reader", "short reads", "pipe"} {
						t.Run(input, func(t *testing.T) {
							m := newBackupTestMeta(t, engine)
							if err := m.LoadMetaV2(Background(), backupTestReader(t, makeCounterBackup(t, source), input), &LoadOption{Threads: 2}); err != nil {
								t.Fatal(err)
							}
							want := map[string]int64{usedSpace: 4096, totalInodes: 1, "nextInode": 24, "nextChunk": 31, "nextSession": 6, "nextTrash": 4, "otherCounter": 17}
							if source == pb.Footer_REDIS {
								want[usedSpace] = 7
								want[totalInodes] = 8
								want["nextInode"] = 9
								want["nextChunk"] = 10
							}
							for name, expected := range want {
								if engine == "redis" && (name == "nextInode" || name == "nextChunk") {
									expected--
								}
								got, err := m.getBase().en.getCounter(name)
								if err != nil {
									t.Fatal(err)
								}
								if got != expected {
									t.Errorf("%s: got %d, want %d", name, got, expected)
								}
							}
						})
					}
				})
			}
		})
	}
}

func replaceBackupFooter(t *testing.T, data []byte, change func(*pb.Footer)) []byte {
	t.Helper()
	length := int(binary.BigEndian.Uint64(data[len(data)-8:]))
	offset := len(data) - 8 - length
	footer := &pb.Footer{}
	if err := proto.Unmarshal(data[offset:len(data)-8], footer); err != nil {
		t.Fatal(err)
	}
	change(footer)
	result := bytes.NewBuffer(append([]byte(nil), data[:offset]...))
	if err := (&BakFooter{Msg: footer}).Marshal(result); err != nil {
		t.Fatal(err)
	}
	return result.Bytes()
}

type backupErrorReader struct{ err error }

func (r backupErrorReader) Read([]byte) (int, error) { return 0, r.err }

func TestLoadMetaV2InvalidFooter(t *testing.T) {
	data := makeCounterBackup(t, pb.Footer_REDIS)
	readErr := errors.New("backup read failed")
	invalidProto := append([]byte(nil), data...)
	footerStart := len(data) - 8 - int(binary.BigEndian.Uint64(data[len(data)-8:]))
	invalidProto[footerStart] = 0xff
	cases := []struct {
		name string
		data []byte
		err  string
	}{
		{"truncated", data[:len(data)-5], "footer length"},
		{"missing", data[:len(data)-8-int(binary.BigEndian.Uint64(data[len(data)-8:]))], "footer length"},
		{"oversized", append(append([]byte(nil), data[:len(data)-8]...), bytes.Repeat([]byte{255}, 8)...), "footer length"},
		{"magic", replaceBackupFooter(t, data, func(f *pb.Footer) { f.Magic = 0 }), "magic"},
		{"version", replaceBackupFooter(t, data, func(f *pb.Footer) { f.Version = BakVersion + 1 }), "version"},
		{"source", replaceBackupFooter(t, data, func(f *pb.Footer) { f.Source = 99 }), "source"},
		{"protobuf", invalidProto, "unmarshal footer"},
		{"read error", data, readErr.Error()},
	}
	for _, engine := range []string{"redis", "sqlite3", "badger"} {
		t.Run(engine, func(t *testing.T) {
			for _, tc := range cases {
				t.Run(tc.name, func(t *testing.T) {
					m := newBackupTestMeta(t, engine)
					var r io.Reader = bytes.NewBuffer(tc.data)
					if tc.name == "read error" {
						r = io.MultiReader(r, backupErrorReader{readErr})
					}
					ctx := Background()
					err := m.LoadMetaV2(ctx, r, &LoadOption{Threads: 2})
					if err == nil || !strings.Contains(err.Error(), tc.err) {
						t.Fatalf("got %v, want error containing %q", err, tc.err)
					}
					if tc.name == "read error" && !errors.Is(err, readErr) {
						t.Fatalf("lost read error: %v", err)
					}
					if !ctx.Canceled() {
						t.Fatal("load context was not canceled")
					}
					// LoadMetaV2 waits for its workers before returning; no counter task may escape.
					got, err := m.getBase().en.getCounter(usedSpace)
					if err != nil {
						t.Fatal(err)
					}
					if got != 0 {
						t.Fatalf("counter written before validating footer: %d", got)
					}
				})
			}
		})
	}
}

type backupTestSeeker struct {
	*bytes.Reader
	short   bool
	failAt  int
	seeks   int
	readErr error
}

func (r *backupTestSeeker) Seek(offset int64, whence int) (int64, error) {
	r.seeks++
	if r.seeks == r.failAt {
		return 0, errors.New("seek failed")
	}
	return r.Reader.Seek(offset, whence)
}
func (r *backupTestSeeker) Read(p []byte) (int, error) {
	if r.readErr != nil {
		return 0, r.readErr
	}
	if r.short && len(p) > 1 {
		p = p[:1]
	}
	return r.Reader.Read(p)
}

func TestBackupReadFooter(t *testing.T) {
	data := makeCounterBackup(t, pb.Footer_SQL)
	for _, tc := range []struct {
		name    string
		data    []byte
		failAt  int
		short   bool
		readErr error
		wantErr bool
	}{
		{name: "short reads", data: data, short: true},
		{name: "length seek", data: data, failAt: 1, wantErr: true},
		{name: "footer seek", data: data, failAt: 2, wantErr: true},
		{name: "read error", data: data, readErr: io.ErrUnexpectedEOF, wantErr: true},
		{name: "truncated", data: data[:4], wantErr: true},
		{name: "oversized", data: append(append([]byte(nil), data[:len(data)-8]...), bytes.Repeat([]byte{255}, 8)...), wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := &backupTestSeeker{Reader: bytes.NewReader(tc.data), short: tc.short, failAt: tc.failAt, readErr: tc.readErr}
			_, err := (&BakFormat{}).ReadFooter(r)
			if (err != nil) != tc.wantErr {
				t.Fatalf("got %v, want error: %t", err, tc.wantErr)
			}
		})
	}
}

func usageBackup(t *testing.T, source pb.Footer_Engine) []byte {
	t.Helper()
	var data bytes.Buffer
	bak := newBakFormat()
	bak.Footer.Msg.Source = source
	write := func(msg proto.Message) {
		t.Helper()
		require.NoError(t, bak.writeSegment(&data, newBakSegment(msg)))
	}
	node := func(id uint64, typ uint8, links uint32, length uint64) *pb.Node {
		a := Attr{Typ: typ, Nlink: links, Length: length, Uid: 10, Gid: 20}
		return &pb.Node{Inode: id, Data: a.Marshal()}
	}
	quota := func(key uint64) *pb.Quota {
		return &pb.Quota{Key: key, MaxSpace: 1 << 20, MaxInodes: 100, UsedSpace: 7, UsedInodes: 8}
	}
	stale := func(id uint64) *pb.Stat {
		return &pb.Stat{Inode: id, DataLength: 9, UsedSpace: 7, UsedInodes: 8}
	}
	const trash = uint64(TrashInode)
	write(&pb.Batch{Quotas: []*pb.Quota{quota(1), quota(2), quota(3)}, UserQuotas: []*pb.Quota{quota(10), quota(11)}})
	write(&pb.Batch{Dirstats: []*pb.Stat{stale(2), stale(3)}})
	write(&pb.Batch{Edges: []*pb.Edge{
		{Parent: 2, Inode: 3, Type: TypeDirectory, Name: []byte("empty")},
		{Parent: 2, Inode: 4, Type: TypeFile, Name: []byte("a")},
		{Parent: 2, Inode: 4, Type: TypeFile, Name: []byte("b")},
		{Parent: 2, Inode: 6, Type: TypeFile, Name: []byte("zero")},
	}})
	write(&pb.Batch{Nodes: []*pb.Node{node(1, TypeDirectory, 3, 4096), node(2, TypeDirectory, 3, 4096),
		node(3, TypeDirectory, 2, 4096), node(4, TypeFile, 3, 4097), node(5, TypeSymlink, 1, 12)}})
	write(&pb.Batch{Dirstats: []*pb.Stat{stale(1)}})
	write(&pb.Batch{Nodes: []*pb.Node{node(6, TypeFile, 1, 0), node(trash, TypeDirectory, 2, 4096),
		node(7, TypeFile, 1, 1), node(8, TypeFile, 0, 8192)}})
	write(&pb.Batch{Sustained: []*pb.Sustained{{Sid: 2, Inodes: []uint64{8}}}})
	write(&pb.Batch{Edges: []*pb.Edge{
		{Parent: 1, Inode: 2, Type: TypeDirectory, Name: []byte("dir")},
		{Parent: 1, Inode: 4, Type: TypeFile, Name: []byte("c")},
		{Parent: 1, Inode: 5, Type: TypeSymlink, Name: []byte("link")},
		{Parent: trash, Inode: 7, Type: TypeFile, Name: []byte("deleted")},
	}})
	legacy := quota(21)
	legacy.Type = GroupQuotaType
	write(&pb.Batch{Quotas: []*pb.Quota{legacy}, GroupQuotas: []*pb.Quota{quota(20)}})
	write(&pb.Format{Data: []byte(`{"DirStats":true,"UserGroupQuota":true,"TrashDays":1}`)})
	require.NoError(t, bak.writeFooter(&data))
	return data.Bytes()
}

func checkBackupStat(t *testing.T, m Meta, ino Ino, want dirStat) {
	t.Helper()
	got, st := m.getBase().en.doGetDirStat(Background(), ino, false)
	if st != 0 || got == nil || *got != want {
		t.Errorf("persisted stat %d: got %+v (%v), want %+v", ino, got, st, want)
	}
}

func checkBackupQuota(t *testing.T, m Meta, typ uint32, key uint64, space, inodes int64) {
	t.Helper()
	got, err := m.getBase().en.doGetQuota(Background(), typ, key)
	want := Quota{MaxSpace: 1 << 20, MaxInodes: 100, UsedSpace: space, UsedInodes: inodes}
	if err != nil || got == nil || *got != want {
		t.Errorf("persisted quota %d/%d: got %+v (%v), want %+v", typ, key, got, err, want)
	}
}

func TestLoadMetaV2Usage(t *testing.T) {
	for _, engine := range []string{"redis", "sqlite3", "badger"} {
		for _, source := range []pb.Footer_Engine{pb.Footer_SQL, pb.Footer_KV, pb.Footer_UNKNOWN, pb.Footer_REDIS} {
			data := usageBackup(t, source)
			for _, input := range []string{"seekable", "reader", "short reads", "pipe"} {
				t.Run(engine+"/"+source.String()+"/"+input, func(t *testing.T) {
					m := newBackupTestMeta(t, engine)
					require.NoError(t, m.LoadMetaV2(Background(), backupTestReader(t, data, input), &LoadOption{Threads: 3}))
					for ino, want := range map[Ino]dirStat{
						1: {length: 4097, space: 4 * 4096, inodes: 3},
						2: {length: 8194, space: 6 * 4096, inodes: 4},
						3: {},
					} {
						if source == pb.Footer_REDIS {
							want = dirStat{length: 9, space: 7, inodes: 8}
						}
						checkBackupStat(t, m, ino, want)
					}
					// Directory usage counts each link. Owners count each inode once,
					// including trash, sustained files and symlinks.
					for _, q := range []struct {
						typ           uint32
						key           uint64
						space, inodes int64
					}{
						{DirQuotaType, 1, 10 * 4096, 7}, {DirQuotaType, 2, 6 * 4096, 4}, {DirQuotaType, 3, 0, 0},
						{UserQuotaType, 10, 9 * 4096, 7}, {UserQuotaType, 11, 0, 0},
						{GroupQuotaType, 20, 9 * 4096, 7}, {GroupQuotaType, 21, 0, 0},
					} {
						if source == pb.Footer_REDIS {
							q.space, q.inodes = 7, 8
						}
						checkBackupQuota(t, m, q.typ, q.key, q.space, q.inodes)
					}
				})
			}
		}
	}
}

func TestLoadMetaV2BufferedUsage(t *testing.T) {
	for _, engine := range []string{"sqlite3", "badger"} {
		t.Run(engine, func(t *testing.T) {
			m := newBackupTestMeta(t, engine)
			require.NoError(t, m.Init(&Format{Name: "test", DirStats: true, UserGroupQuota: true}, true))
			// Without NewSession no background flush can race the dump.
			ctx := Background()
			var dir, file Ino
			require.Zero(t, m.Mkdir(ctx, 1, "dir", 0777, 0, 0, &dir, nil))
			b := m.getBase()
			_, st := b.en.doSyncDirStat(ctx, dir)
			require.Zero(t, st)
			rules := map[uint32]uint64{DirQuotaType: uint64(dir), UserQuotaType: 10, GroupQuotaType: 20}
			for typ, key := range rules {
				_, err := b.en.doSetQuota(ctx, typ, key, &Quota{MaxSpace: 1 << 20, MaxInodes: 100})
				require.NoError(t, err)
			}
			b.loadQuotas()
			owner := NewContext(0, 10, []uint32{20})
			require.Zero(t, m.Mknod(owner, dir, "file", TypeFile, 0644, 0, 0, "", &file, nil))
			require.Zero(t, m.Truncate(owner, file, 0, 4097, nil, false))
			require.Equal(t, dirStat{length: 4097, space: 8192, inodes: 1}, b.dirStats[dir])
			for _, q := range []*Quota{b.dirQuotas[uint64(dir)], b.userQuotas[10], b.groupQuotas[20]} {
				require.NotNil(t, q)
				require.Equal(t, int64(8192), q.snap().newSpace)
				require.Equal(t, int64(1), q.snap().newInodes)
			}
			checkBackupStat(t, m, dir, dirStat{})
			for typ, key := range rules {
				checkBackupQuota(t, m, typ, key, 0, 0)
			}
			var data bytes.Buffer
			require.NoError(t, m.DumpMetaV2(ctx, &data, &DumpOption{Threads: 1}))
			for _, dstEngine := range []string{engine, "redis"} {
				t.Run(dstEngine, func(t *testing.T) {
					dst := newBackupTestMeta(t, dstEngine)
					require.NoError(t, dst.LoadMetaV2(ctx, bytes.NewReader(data.Bytes()), &LoadOption{Threads: 2}))
					checkBackupStat(t, dst, dir, dirStat{length: 4097, space: 8192, inodes: 1})
					for typ, key := range rules {
						checkBackupQuota(t, dst, typ, key, 8192, 1)
					}
				})
			}
		})
	}
}

func TestLoadMetaV2TruncatedUsage(t *testing.T) {
	data := usageBackup(t, pb.Footer_SQL)
	for _, engine := range []string{"redis", "sqlite3", "badger"} {
		t.Run(engine, func(t *testing.T) {
			m := newBackupTestMeta(t, engine)
			ctx := Background()
			require.Error(t, m.LoadMetaV2(ctx, bytes.NewBuffer(data[:len(data)-1]), &LoadOption{Threads: 3}))
			require.True(t, ctx.Canceled())
			en := m.getBase().en
			q, err := en.doGetQuota(Background(), DirQuotaType, 1)
			require.NoError(t, err)
			require.Nil(t, q)
			s, st := en.doGetDirStat(Background(), 1, false)
			require.Zero(t, st)
			require.Nil(t, s)
		})
	}
}

func TestLoadMetaV2UsageFlags(t *testing.T) {
	for _, engine := range []string{"sqlite3", "badger"} {
		for _, tc := range []struct {
			name              string
			enabled, dirQuota bool
		}{
			{name: "enabled", enabled: true},
			{name: "disabled"},
			{name: "disabled with dir quota", dirQuota: true},
		} {
			t.Run(engine+"/"+tc.name, func(t *testing.T) {
				// No stats or quota rows have been flushed for these owners.
				src := newBackupTestMeta(t, engine)
				require.NoError(t, src.Init(&Format{Name: "test", DirStats: tc.enabled, UserGroupQuota: tc.enabled}, true))
				if tc.dirQuota {
					_, err := src.getBase().en.doSetQuota(Background(), DirQuotaType, 1, &Quota{MaxSpace: 1 << 20, MaxInodes: 100})
					require.NoError(t, err)
				}
				var file Ino
				owner := NewContext(0, 12, []uint32{34})
				require.Zero(t, src.Mknod(owner, 1, "file", TypeFile, 0644, 0, 0, "", &file, nil))
				var data bytes.Buffer
				require.NoError(t, src.DumpMetaV2(Background(), &data, &DumpOption{Threads: 1}))
				for _, dstEngine := range []string{engine, "redis"} {
					t.Run(dstEngine, func(t *testing.T) {
						m := newBackupTestMeta(t, dstEngine)
						ctx := Background()
						require.NoError(t, m.LoadMetaV2(ctx, bytes.NewReader(data.Bytes()), &LoadOption{Threads: 2}))
						en := m.getBase().en
						s, st := en.doGetDirStat(ctx, 1, false)
						require.Zero(t, st)
						var wantStat *dirStat
						var wantQuota *Quota
						if tc.enabled {
							wantStat = &dirStat{space: 4096, inodes: 1}
							wantQuota = &Quota{MaxSpace: -1, MaxInodes: -1, UsedSpace: 4096, UsedInodes: 1}
						}
						require.Equal(t, wantStat, s)
						for typ, key := range map[uint32]uint64{UserQuotaType: 12, GroupQuotaType: 34} {
							q, err := en.doGetQuota(ctx, typ, key)
							require.NoError(t, err)
							require.Equal(t, wantQuota, q)
						}
						if tc.dirQuota {
							checkBackupQuota(t, m, DirQuotaType, 1, 4096, 1)
						}
					})
				}
			})
		}
	}
}

func TestLoadMetaV2TrashDisabledAndSustainedDedup(t *testing.T) {
	var data bytes.Buffer
	bak := newBakFormat()
	bak.Footer.Msg.Source = pb.Footer_SQL
	write := func(msg proto.Message) {
		t.Helper()
		require.NoError(t, bak.writeSegment(&data, newBakSegment(msg)))
	}
	node := func(id uint64, typ uint8, links uint32, length uint64) *pb.Node {
		a := Attr{Typ: typ, Nlink: links, Length: length, Uid: 10, Gid: 20}
		return &pb.Node{Inode: id, Data: a.Marshal()}
	}
	const (
		trash     = uint64(TrashInode)
		hourlyDir = trash + 1
	)
	// Trash is disabled (TrashDays == 0) and TrashInode has no saved stat row,
	// but an existing hourly trash subdir still holds a deleted file.
	// Inode 8 is sustained by two sessions (deduped to 1), while inode 9 was
	// relinked into root (Nlink == 1) with a lingering sustained hold from another session.
	write(&pb.Batch{Dirstats: []*pb.Stat{{Inode: hourlyDir, DataLength: 999, UsedSpace: 999, UsedInodes: 99}}})
	write(&pb.Batch{
		UserQuotas:  []*pb.Quota{{Type: UserQuotaType, Key: 10, MaxSpace: 1 << 20, MaxInodes: 100, UsedSpace: 1, UsedInodes: 1}},
		GroupQuotas: []*pb.Quota{{Type: GroupQuotaType, Key: 20, MaxSpace: 1 << 20, MaxInodes: 100, UsedSpace: 1, UsedInodes: 1}},
	})
	write(&pb.Batch{Nodes: []*pb.Node{
		node(1, TypeDirectory, 2, 4096),
		node(trash, TypeDirectory, 3, 4096),
		node(hourlyDir, TypeDirectory, 2, 4096),
		node(7, TypeFile, 1, 5000),
		node(8, TypeFile, 0, 8192),
		node(9, TypeFile, 1, 4096),
	}})
	write(&pb.Batch{Edges: []*pb.Edge{
		{Parent: trash, Inode: hourlyDir, Type: TypeDirectory, Name: []byte("2026-12-18-00")},
		{Parent: hourlyDir, Inode: 7, Type: TypeFile, Name: []byte("1-trashed")},
		{Parent: 1, Inode: 9, Type: TypeFile, Name: []byte("relinked")},
	}})
	write(&pb.Batch{Sustained: []*pb.Sustained{
		{Sid: 2, Inodes: []uint64{8}},
		{Sid: 3, Inodes: []uint64{8, 9}},
	}})
	write(&pb.Format{Data: []byte(`{"DirStats":true,"UserGroupQuota":true,"TrashDays":0}`)})
	require.NoError(t, bak.writeFooter(&data))

	for _, engine := range []string{"sqlite3", "badger", "redis"} {
		t.Run(engine, func(t *testing.T) {
			m := newBackupTestMeta(t, engine)
			require.NoError(t, m.LoadMetaV2(Background(), bytes.NewReader(data.Bytes()), &LoadOption{Threads: 2}))
			checkBackupStat(t, m, Ino(hourlyDir), dirStat{length: 5000, space: 2 * 4096, inodes: 1})
			checkBackupStat(t, m, TrashInode, dirStat{length: 0, space: 4096, inodes: 1})
			checkBackupStat(t, m, RootInode, dirStat{length: 4096, space: 4096, inodes: 1})
			// Owner counts: hourlyDir (4K, 1) + trashed file 7 (8K, 1) + relinked file 9 (4K, 1)
			// + deduped sustained file 8 (8K, 1) = 6*4096 space, 4 inodes.
			checkBackupQuota(t, m, UserQuotaType, 10, 6*4096, 4)
			checkBackupQuota(t, m, GroupQuotaType, 20, 6*4096, 4)
		})
	}
}

func TestLoadMetaV2OnlineDumpUsage(t *testing.T) {
	const batch = 4096 // DirBatchNum["db"] on SQLite
	var data bytes.Buffer
	bak := newBakFormat()
	bak.Footer.Msg.Source = pb.Footer_SQL
	write := func(msg proto.Message) {
		t.Helper()
		require.NoError(t, bak.writeSegment(&data, newBakSegment(msg)))
	}
	node := func(id uint64, typ uint8, links uint32, length uint64) *pb.Node {
		a := Attr{Typ: typ, Nlink: links, Length: length, Uid: 10, Gid: 20}
		return &pb.Node{Inode: id, Data: a.Marshal()}
	}
	// Other clients keep changing the volume while a multi-threaded dump runs.
	// The first page of the root holds an edge whose node was not dumped, and
	// a directory with a file sorts after that page.
	const missing, sub, child, unlinked, linked = 2, 3, 4, 5, 6
	nodes := []*pb.Node{
		node(1, TypeDirectory, 3, 4096), node(sub, TypeDirectory, 2, 4096), node(child, TypeFile, 1, 4097),
		// Both inodes are sustained and were saved with Nlink == 1. The edge
		// of the first one was removed before edges were dumped.
		node(unlinked, TypeFile, 1, 8192), node(linked, TypeFile, 1, 4096),
	}
	edges := []*pb.Edge{
		{Parent: 1, Inode: missing, Type: TypeFile, Name: []byte("a")},
		{Parent: 1, Inode: linked, Type: TypeFile, Name: []byte("b")},
		{Parent: 1, Inode: sub, Type: TypeDirectory, Name: []byte("z")},
		{Parent: sub, Inode: child, Type: TypeFile, Name: []byte("child")},
	}
	for i := 0; i < batch; i++ {
		ino := uint64(100 + i)
		nodes = append(nodes, node(ino, TypeFile, 1, 1))
		edges = append(edges, &pb.Edge{Parent: 1, Inode: ino, Type: TypeFile, Name: []byte(fmt.Sprintf("f%05d", i))})
	}
	write(&pb.Batch{
		Quotas:      []*pb.Quota{{Type: DirQuotaType, Key: 1, MaxSpace: 1 << 20, MaxInodes: 100}},
		UserQuotas:  []*pb.Quota{{Type: UserQuotaType, Key: 10, MaxSpace: 1 << 20, MaxInodes: 100}},
		GroupQuotas: []*pb.Quota{{Type: GroupQuotaType, Key: 20, MaxSpace: 1 << 20, MaxInodes: 100}},
	})
	write(&pb.Batch{Nodes: nodes})
	write(&pb.Batch{Edges: edges})
	write(&pb.Batch{Sustained: []*pb.Sustained{{Sid: 2, Inodes: []uint64{missing, unlinked, linked}}}})
	write(&pb.Format{Data: []byte(`{"DirStats":true,"UserGroupQuota":true}`)})
	require.NoError(t, bak.writeFooter(&data))

	for _, engine := range []string{"sqlite3", "badger", "redis"} {
		t.Run(engine, func(t *testing.T) {
			m := newBackupTestMeta(t, engine)
			require.NoError(t, m.LoadMetaV2(Background(), bytes.NewReader(data.Bytes()), &LoadOption{Threads: 2}))
			const n = int64(batch)
			checkBackupStat(t, m, RootInode, dirStat{length: n + 4096, space: (n + 2) * 4096, inodes: n + 2})
			checkBackupStat(t, m, sub, dirStat{length: 4097, space: 2 * 4096, inodes: 1})
			checkBackupQuota(t, m, DirQuotaType, 1, (n+4)*4096, n+3)
			// The unlinked inode adds two blocks and the linked one is not charged again.
			checkBackupQuota(t, m, UserQuotaType, 10, (n+6)*4096, n+4)
			checkBackupQuota(t, m, GroupQuotaType, 20, (n+6)*4096, n+4)
			// The missing node has no known owner.
			q, err := m.getBase().en.doGetQuota(Background(), UserQuotaType, 0)
			require.NoError(t, err)
			require.Nil(t, q)
		})
	}
}

func TestLoadMetaV2MatchesLiveOwnerUsage(t *testing.T) {
	ctx := Background()
	owner := NewContext(0, 10, []uint32{20})
	check := func(m Meta) error {
		return m.HandleQuota(ctx, QuotaCheck, "", UserQuotaType, make(map[string]*Quota), false, false, false)
	}
	for _, engine := range []string{"sqlite3", "badger"} {
		for _, tc := range []struct {
			name string
			typ  uint8
		}{{"file", TypeFile}, {"symlink", TypeSymlink}, {"fifo", TypeFIFO}} {
			t.Run(engine+"/"+tc.name, func(t *testing.T) {
				src := newBackupTestMeta(t, engine)
				require.NoError(t, src.Init(&Format{Name: "test", DirStats: true, UserGroupQuota: true}, true))
				_, err := src.Load(false)
				require.NoError(t, err)
				for typ, key := range map[uint32]uint64{UserQuotaType: 10, GroupQuotaType: 20} {
					_, err := src.getBase().en.doSetQuota(ctx, typ, key, &Quota{MaxSpace: 1 << 20, MaxInodes: 100})
					require.NoError(t, err)
				}
				src.getBase().loadQuotas()
				var ino Ino
				require.Zero(t, src.Mknod(owner, 1, "entry", tc.typ, 0644, 0, 0, "target", &ino, nil))
				src.getBase().doFlushQuotas()
				var data bytes.Buffer
				require.NoError(t, src.DumpMetaV2(ctx, &data, &DumpOption{Threads: 1}))
				for _, dstEngine := range []string{engine, "redis"} {
					t.Run(dstEngine, func(t *testing.T) {
						dst := newBackupTestMeta(t, dstEngine)
						require.NoError(t, dst.LoadMetaV2(ctx, bytes.NewReader(data.Bytes()), &LoadOption{Threads: 2}))
						_, err := dst.Load(false)
						require.NoError(t, err)
						for _, m := range []Meta{src, dst} {
							checkBackupQuota(t, m, UserQuotaType, 10, 4096, 1)
							checkBackupQuota(t, m, GroupQuotaType, 20, 4096, 1)
						}
						// A restore must not change the verdict of quota check.
						require.Equal(t, check(src), check(dst))
						if tc.typ == TypeFile {
							require.NoError(t, check(dst))
						}
					})
				}
			})
		}
	}
}
