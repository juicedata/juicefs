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
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/juicedata/juicefs/pkg/meta/pb"
	"github.com/redis/go-redis/v9"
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

func TestChangelogBaselineWithDelayedSlices(t *testing.T) {
	m := newBackupTestMeta(t, "badger").(*kvMeta)
	f := testFormat()
	f.UUID, f.ChangeLog, f.TrashDays = "baseline", true, 1
	require.NoError(t, m.Init(f, false))
	require.NoError(t, m.client.txn(Background(), func(tx *kvTxn) error {
		tx.set(m.logKey(42), []byte("entry"))
		tx.set(m.delSliceKey(1, 12), m.encodeDelayedSlice(9, 4096))
		return nil
	}, 0))

	// Skipping trash changes the counter key, but not the replay baseline.
	for _, skipTrash := range []bool{true, false} {
		var buf bytes.Buffer
		require.NoError(t, m.DumpMeta(&buf, RootInode, 1, true, false, skipTrash))
		require.Equal(t, !skipTrash, bytes.Contains(buf.Bytes(), []byte(`"CountersV2"`)))
		format, from, seen, err := LoadChangelogBaseline(&buf)
		require.NoError(t, err)
		require.Equal(t, f.UUID, format.UUID)
		require.EqualValues(t, 42, from)
		require.Contains(t, seen, uint64(42))
	}
}

func TestDelayedSlicesRoundTrip(t *testing.T) {
	for _, driver := range []string{"badger", "sqlite3", "redis"} {
		for _, format := range []string{"binary", "json"} {
			t.Run(driver+"/"+format, func(t *testing.T) {
				src := newBackupTestMeta(t, driver)
				f := testFormat()
				f.TrashDays, f.BlockSize = 1, 4096
				require.NoError(t, src.Init(f, false))
				ctx := Background()
				var ino Ino
				require.Zero(t, src.Create(ctx, RootInode, "f", 0644, 0, 0, &ino, &Attr{}))
				for i := uint32(0); i < 2; i++ {
					var id uint64
					require.Zero(t, src.NewSlice(ctx, &id))
					require.Zero(t, src.Write(ctx, ino, 0, i*4096, Slice{Id: id, Size: 4096, Len: 4096}, time.Now()))
				}
				require.Zero(t, src.Close(ctx, ino))
				// The first old slice is still live through a second inode.
				var linked Ino
				require.Zero(t, src.Create(ctx, RootInode, "shared", 0644, 0, 0, &linked, &Attr{}))
				var copied, length uint64
				require.Zero(t, src.CopyFileRange(ctx, ino, 0, linked, 0, 4096, 0, &copied, &length))
				require.EqualValues(t, 4096, copied)
				require.Zero(t, src.Close(ctx, linked))
				src.OnMsg(CompactChunk, func(...interface{}) error { return nil })
				src.getBase().compactChunk(ino, 0, false, true, 0)
				list := func(m Meta) map[Ino][]Slice {
					out := make(map[Ino][]Slice)
					require.Zero(t, m.ScanSlices(ctx, &ScanSlicesOption{}, func(ino Ino, s Slice) error {
						out[ino] = append(out[ino], s)
						return nil
					}))
					return out
				}
				timestamp := func(m Meta) int64 {
					var deleted int64
					require.NoError(t, m.getBase().en.scanTrashSlices(ctx, func(ss []Slice, ts int64) (bool, error) {
						deleted = ts
						return false, nil
					}))
					return deleted
				}
				before := list(src)
				require.Len(t, before[ino], 1)
				require.Len(t, before[RootInode], 2)
				require.Equal(t, before[linked][0].Id, before[RootInode][0].Id)
				deleted := timestamp(src)
				require.Positive(t, deleted)
				var buf bytes.Buffer
				if format == "binary" {
					require.NoError(t, src.DumpMetaV2(ctx, &buf, &DumpOption{Threads: 1, KeepSecret: true}))
				} else {
					require.NoError(t, src.DumpMeta(&buf, RootInode, 1, true, false, true))
					require.NotContains(t, buf.String(), "DelayedSlices")
					require.Contains(t, buf.String(), `"Counters":`)
					buf.Reset()
					require.NoError(t, src.DumpMeta(&buf, RootInode, 1, true, false, false))
					// Legacy loaders must fail their mandatory Counters check.
					var legacy DumpedMeta
					require.NoError(t, json.Unmarshal(buf.Bytes(), &legacy))
					require.ErrorContains(t, legacy.validate(), "missing 'Counters'")
					require.NotNil(t, legacy.CountersV2)
				}

				dst := newBackupTestMeta(t, driver)
				if format == "binary" {
					require.NoError(t, dst.LoadMetaV2(ctx, &buf, &LoadOption{Threads: 2}))
				} else {
					require.NoError(t, dst.LoadMeta(&buf))
				}
				_, err := dst.Load(true)
				require.NoError(t, err)
				after := list(dst)
				t.Logf("active=%d->%d delayed=%d->%d", len(before[ino]), len(after[ino]), len(before[RootInode]), len(after[RootInode]))
				require.Equal(t, before, after)
				require.Equal(t, deleted, timestamp(dst))
				// Expiring the restored record must never delete the shared slice.
				var removed []uint64
				dst.OnMsg(DeleteSlice, func(args ...interface{}) error { removed = append(removed, args[0].(uint64)); return nil })
				_, err = dst.getBase().en.doCleanupDelayedSlices(ctx, deleted)
				require.NoError(t, err)
				require.Empty(t, removed)
				require.Equal(t, deleted, timestamp(dst))
				_, err = dst.getBase().en.doCleanupDelayedSlices(ctx, deleted+1)
				require.NoError(t, err)
				require.Equal(t, []uint64{before[RootInode][1].Id}, removed)
				require.Empty(t, list(dst)[RootInode])
			})
		}
	}
}

type repeatedDelayedScan struct {
	redis.UniversalClient
}

func (repeatedDelayedScan) HScan(_ context.Context, _ string, cursor uint64, _ string, _ int64) *redis.ScanCmd {
	if cursor == 0 {
		return redis.NewScanCmdResult([]string{"1_10", "a"}, 1, nil)
	}
	return redis.NewScanCmdResult([]string{"1_10", "a", "2_20", "b"}, 0, nil)
}

func TestDelayedRedisRepeatedField(t *testing.T) {
	m := &redisMeta{rdb: repeatedDelayedScan{}}
	var ids []uint64
	require.NoError(t, m.scanDelayedSlices(Background(), func(d *pb.DelayedSlice) error {
		ids = append(ids, d.Id)
		return nil
	}))
	require.Equal(t, []uint64{1, 2}, ids)
}

type cleanupAfterScan struct {
	engine
	cleanup func() error
}

func (e cleanupAfterScan) scanDelayedSlices(ctx Context, visit delayedSliceVisitor) error {
	if err := e.engine.scanDelayedSlices(ctx, visit); err != nil {
		return err
	}
	return e.cleanup()
}

func TestDelayedSliceSnapshot(t *testing.T) {
	m := newBackupTestMeta(t, "badger").(*kvMeta)
	f := testFormat()
	f.TrashDays = 1
	require.NoError(t, m.Init(f, false))
	ctx := Background()
	// One live reference plus one retained reference. KV stores refs minus one.
	require.NoError(t, m.client.txn(ctx, func(tx *kvTxn) error {
		tx.set(m.delSliceKey(1, 12), m.encodeDelayedSlice(9, 4096))
		tx.set(m.sliceKey(9, 4096), packCounter(1))
		return nil
	}, 0))
	m.en = cleanupAfterScan{m.en, func() error {
		_, err := m.doCleanupDelayedSlices(ctx, 2)
		return err
	}}
	var buf bytes.Buffer
	require.NoError(t, m.DumpMetaV2(ctx, &buf, &DumpOption{Threads: 1}))
	dst := newBackupTestMeta(t, "badger").(*kvMeta)
	require.NoError(t, dst.LoadMetaV2(Background(), &buf, &LoadOption{Threads: 1}))
	_, err := dst.Load(true)
	require.NoError(t, err)
	refs := func(db *kvMeta) int64 {
		value, err := db.get(db.sliceKey(9, 4096))
		require.NoError(t, err)
		return parseCounter(value) + 1
	}
	require.EqualValues(t, 1, refs(m))
	require.EqualValues(t, 2, refs(dst))
	n, err := dst.doCleanupDelayedSlices(ctx, 2)
	require.NoError(t, err)
	require.Zero(t, n)
	require.EqualValues(t, 1, refs(dst))
}

type replayDelayedClient struct{ tkvClient }

func (c replayDelayedClient) txn(ctx context.Context, f func(*kvTxn) error, retry int) error {
	// Simulate a FoundationDB retry after the visitor received rows.
	if err := c.tkvClient.txn(ctx, f, retry); err != nil {
		return err
	}
	return c.tkvClient.txn(ctx, f, retry)
}

func TestDelayedScanReplay(t *testing.T) {
	m := newBackupTestMeta(t, "badger").(*kvMeta)
	ctx := Background()
	require.NoError(t, m.client.txn(ctx, func(tx *kvTxn) error {
		tx.set(m.delSliceKey(1, 255), m.encodeDelayedSlice(1, 10))
		tx.set(m.delSliceKey(1, 256), m.encodeDelayedSlice(2, 10))
		return nil
	}, 0))
	scanner := &kvMeta{client: replayDelayedClient{m.client}}
	var ids []uint64
	require.NoError(t, scanner.scanDelayedSlices(ctx, func(d *pb.DelayedSlice) error {
		ids = append(ids, d.Id)
		return nil
	}))
	require.Equal(t, []uint64{255, 256}, ids)

	// Binary output also includes K. Resuming L at another revision is unsafe.
	m.client = replayDelayedClient{m.client}
	ch := make(chan *dumpedResult, 4)
	require.ErrorContains(t, m.dumpSliceRef(ctx, &DumpOption{}, ch), "cannot replay")
	require.Len(t, ch, 2)
}

type lockedDumpWriter struct{ calls int }

func (w *lockedDumpWriter) Write(p []byte) (int, error) {
	w.calls++
	if w.calls == 1 {
		return 0, errors.New("database is locked")
	}
	return len(p), nil
}

func TestDelayedSQLNoReplay(t *testing.T) {
	m := newBackupTestMeta(t, "sqlite3").(*dbMeta)
	require.NoError(t, m.Init(testFormat(), false))
	require.NoError(t, m.loadDelayedSlices([]*pb.DelayedSlice{{Id: 12, Deleted: 1, Slices: m.encodeDelayedSlice(9, 4096)}}))
	w := &lockedDumpWriter{}
	require.ErrorContains(t, m.DumpMeta(w, RootInode, 1, true, false, false), "database is locked")
	require.Equal(t, 1, w.calls)
	calls := 0
	err := m.scanDelayedSlices(Background().WithValue(txMaxRetryKey{}, 3), func(*pb.DelayedSlice) error {
		calls++
		return errors.New("database is locked")
	})
	require.ErrorContains(t, err, "database is locked")
	require.Equal(t, 1, calls)
}

func TestDelayedSliceValidation(t *testing.T) {
	m := &baseMeta{}
	ref := m.encodeDelayedSlice(9, 4096)
	good := &pb.DelayedSlice{Id: 12, Deleted: 1700000000, Slices: ref}
	bad := []*pb.DelayedSlice{
		{Id: 0, Deleted: 1, Slices: ref}, {Id: 12, Deleted: 0, Slices: ref},
		{Id: 12, Deleted: 1, Slices: ref[:11]}, {Id: 12, Deleted: 1},
		{Id: 12, Deleted: 1, Slices: m.encodeDelayedSlice(0, 4096)},
		{Id: 12, Deleted: 1, Slices: m.encodeDelayedSlice(9, 0)},
	}
	readJSON := func(rows ...*pb.DelayedSlice) (*DumpedCounters, map[chunkKey]int64, error) {
		data, err := json.Marshal(rows)
		require.NoError(t, err)
		r := bytes.NewBufferString(fmt.Sprintf("{\"Counters\":{},\"DelayedSlices\":%s}", data))
		_, cs, _, refs, err := m.loadEntries(r, nil, nil, func(uint64, int64, []byte) {})
		return cs, refs, err
	}
	for _, input := range []string{`{"CountersV2":{}}`, `{"Counters":{},"CountersV2":{}}`, `{"Counters":{}`, `{"Counters":null}`} {
		_, _, _, _, err := m.loadEntries(strings.NewReader(input), nil, nil, nil)
		require.Error(t, err, input)
	}
	for _, d := range bad {
		var buf bytes.Buffer
		seg := newBakSegment(&pb.Batch{DelayedSlices: []*pb.DelayedSlice{d}})
		_, err := seg.Marshal(&buf)
		require.NoError(t, err)
		require.Error(t, new(BakSegment).Unmarshal(&buf))
		_, _, err = readJSON(d)
		require.Error(t, err)
	}
	_, _, err := readJSON(good, good)
	require.Error(t, err)
	// Neither the old slice nor the compaction output need be in the live tree.
	cs, refs, err := readJSON(good)
	require.NoError(t, err)
	require.EqualValues(t, 13, cs.NextChunk)
	require.EqualValues(t, 1, refs[chunkKey{9, 4096}])

	// A retained reference can outlive the inode and its compaction output.
	seg := newBakSegment(&pb.Batch{DelayedSlices: []*pb.DelayedSlice{
		good, {Id: 13, Deleted: 1700000000, Slices: m.encodeDelayedSlice(15, 4096)},
	}})
	var counters DumpedCounters
	counters.updateFromSegment(seg, nil)
	require.EqualValues(t, 16, counters.NextChunk)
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
