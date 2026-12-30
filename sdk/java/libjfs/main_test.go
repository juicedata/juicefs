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

package main

import (
	"os"
	"slices"
	"testing"
	"unsafe"

	"github.com/juicedata/juicefs/pkg/chunk"
	"github.com/juicedata/juicefs/pkg/fs"
	"github.com/juicedata/juicefs/pkg/meta"
	"github.com/juicedata/juicefs/pkg/vfs"
	"github.com/stretchr/testify/require"
)

func TestHandleGroupIsolation(t *testing.T) {
	name := t.Name()
	key := fsKey{name: name}
	m := newMapping(name)
	// Seed the shared filesystem so initialization needs no storage or metadata service.
	activefs[key] = []*wrapper{{FileSystem: &fs.FileSystem{}, volname: name, m: m}}
	t.Cleanup(func() {
		delete(activefs, key)
		delete(userGroupCache, name)
	})

	newHandle := func(user, groups string) *wrapper {
		h := getOrCreate(name, user, groups, "hdfs", "supergroup", javaConf{}, nil)
		t.Cleanup(func() { delete(handlers, h) })
		return handlers[h]
	}
	checkGroup := func(w *wrapper, group string) {
		t.Helper()
		want := []uint32{w.lookupGid(group)}
		if got := w.ctx.Gids(); !slices.Equal(got, want) {
			t.Errorf("groups for %s = %v, want %v (%s)", w.user, got, want, group)
		}
	}

	first := newHandle("test-user-a", "test-group-a")
	activefs[key] = activefs[key][1:]
	second := newHandle("test-user-b", "test-group-b")
	checkGroup(first, "test-group-a")
	checkGroup(second, "test-group-b")

	userGroupCache[name] = map[string][]string{first.user: {"test-group-a-mapped"}}
	updateAllCtx(name)
	checkGroup(first, "test-group-a-mapped")
	checkGroup(second, "test-group-b")

	// A refresh of an unchanged groups file leaves no cached groups;
	// a new handle must not reset existing handles to their initial groups.
	userGroupCache[name] = map[string][]string{}
	third := newHandle("test-user-c", "test-group-c")
	checkGroup(first, "test-group-a-mapped")
	checkGroup(second, "test-group-b")
	checkGroup(third, "test-group-c")

	userGroupCache[name] = map[string][]string{"test-user-d": {"test-group-d-mapped"}}
	fourth := newHandle("test-user-d", "test-group-d")
	checkGroup(fourth, "test-group-d-mapped")
	checkGroup(first, "test-group-a-mapped")
}

// Capture the SDK callback so we can run it during CloseSession without
// relying on heartbeat timing or a live Kerberos server.
type termReloadMeta struct {
	meta.Meta
	reload  func(*meta.Format) error
	onClose func()
}

func (m *termReloadMeta) Name() string                         { return "sqlite3" }
func (m *termReloadMeta) FlushSession()                        {}
func (m *termReloadMeta) OnReload(cb func(*meta.Format) error) { m.reload = cb }
func (m *termReloadMeta) CloseSession() error {
	if m.onClose != nil {
		m.onClose()
	}
	return nil
}

func TestTermDuringKerberosReload(t *testing.T) {
	name := t.Name()
	formats[name] = &meta.Format{KerbConf: name + ".superuser=initial"}
	kerbOnce.Do(func() { kerb.init() })
	t.Cleanup(func() {
		delete(formats, name)
		kerb.mu.Lock()
		delete(kerb.vols, name)
		kerb.mu.Unlock()
	})
	open := func(m *termReloadMeta) int64 {
		t.Helper()
		conf := &vfs.Config{Meta: meta.DefaultConf(), Chunk: &chunk.Config{BlockSize: 4 << 20}}
		jfs, err := fs.NewFileSystem(conf, m, nil, nil)
		require.NoError(t, err)
		h := getOrCreate(name, "user", "group", "root", "root", javaConf{}, func() (*fs.FileSystem, []*metricsPusher) {
			return jfs, nil
		})
		require.NotZero(t, h)
		return h
	}

	old := &termReloadMeta{}
	h := open(old)
	require.NotNil(t, old.reload)
	next := &termReloadMeta{}
	var h2 int64
	old.onClose = func() {
		// Fail immediately instead of deadlocking the test if the callback
		// cannot acquire fslock while CloseSession waits for refresh.
		if !fslock.TryLock() {
			t.Error("jfs_term holds fslock during CloseSession")
			return
		}
		fslock.Unlock()
		h2 = open(next)
		require.NotNil(t, next.reload)
		require.NoError(t, next.reload(&meta.Format{KerbConf: name + ".superuser=new"}))
		require.NoError(t, old.reload(&meta.Format{KerbConf: name + ".superuser=old"}))
		require.Equal(t, "new", kerb.getVol(name).superuser)
	}
	require.Zero(t, jfs_term(0, h, 1))
	require.NotZero(t, h2)
	defer jfs_term(0, h2, 1)
	require.Same(t, next, F(h2).Meta())
}

func TestToBufLargerThan1GiB(t *testing.T) {
	data := make([]byte, 1<<30+1)
	data[0], data[len(data)-1] = 'h', 't'

	buf := toBuf(uintptr(unsafe.Pointer(&data[0])), int32(len(data)))
	if len(buf) != len(data) || cap(buf) != len(data) {
		t.Fatalf("len=%d cap=%d, want %d", len(buf), cap(buf), len(data))
	}
	if buf[0] != 'h' || buf[len(buf)-1] != 't' {
		t.Fatalf("buf does not alias the source memory")
	}
}

func TestParseCacheMode(t *testing.T) {
	tests := []struct {
		in   string
		want os.FileMode
	}{
		{"", 0644},
		{"0600", 0600},
		{"600", 0600},
		{"0640", 0640},
		{"644", 0644},
		{"0", 0644},
		{"01000", 0644},
		{"invalid", 0644},
		{"-1", 0644},
	}
	for _, tc := range tests {
		if got := parseCacheMode(tc.in); got != tc.want {
			t.Errorf("parseCacheMode(%q) = %04o, want %04o", tc.in, got, tc.want)
		}
	}
}
