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
	"errors"
	"os"
	"slices"
	"syscall"
	"testing"
	"unsafe"

	"github.com/juicedata/juicefs/pkg/chunk"
	"github.com/juicedata/juicefs/pkg/fs"
	"github.com/juicedata/juicefs/pkg/meta"
	"github.com/juicedata/juicefs/pkg/vfs"
	"github.com/prometheus/client_golang/prometheus"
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

type recordingMeta struct {
	meta.Meta
	calls       []string
	closeErr    error
	shutdownErr error
}

func (m *recordingMeta) Name() string { return "recording" }

func (m *recordingMeta) FlushSession() {
	m.calls = append(m.calls, "flush")
}

func (m *recordingMeta) CloseSession() error {
	m.calls = append(m.calls, "closeSession")
	return m.closeErr
}

func (m *recordingMeta) Shutdown() error {
	m.calls = append(m.calls, "shutdown")
	return m.shutdownErr
}

func newTestTermFS(t *testing.T, rm *recordingMeta) (fsKey, *fs.FileSystem, func() int64) {
	t.Helper()
	name := t.Name()
	key := fsKey{name: name}
	reg := prometheus.NewRegistry()
	conf := &vfs.Config{
		Meta:  meta.DefaultConf(),
		Chunk: &chunk.Config{BlockSize: 4 << 20},
	}
	jfs, err := fs.NewFileSystem(conf, rm, nil, reg)
	if err != nil {
		t.Fatalf("NewFileSystem: %s", err)
	}
	registries[jfs] = reg
	t.Cleanup(func() {
		fslock.Lock()
		delete(activefs, key)
		delete(registries, jfs)
		fslock.Unlock()
	})
	newHandle := func() int64 {
		h := getOrCreate(name, "u", "g", "root", "root", javaConf{}, func() (*fs.FileSystem, []*metricsPusher) {
			return jfs, nil
		})
		t.Cleanup(func() {
			fslock.Lock()
			delete(handlers, h)
			fslock.Unlock()
		})
		return h
	}
	return key, jfs, newHandle
}

func TestTermShutdownMeta(t *testing.T) {
	t.Run("shared wrappers", func(t *testing.T) {
		rm := &recordingMeta{}
		key, jfs, newHandle := newTestTermFS(t, rm)
		h1 := newHandle()
		h2 := newHandle()

		if ret := term(0, h1, true); ret != 0 {
			t.Fatalf("first term = %d, want 0", ret)
		}
		if len(rm.calls) != 0 {
			t.Fatalf("first term called meta: %v", rm.calls)
		}
		if len(activefs[key]) != 1 || registries[jfs] == nil {
			t.Fatalf("first term tore down shared fs: active=%d reg=%v", len(activefs[key]), registries[jfs] != nil)
		}

		if ret := term(0, h2, true); ret != 0 {
			t.Fatalf("last term = %d, want 0", ret)
		}
		if want := []string{"flush", "flush", "closeSession", "shutdown"}; !slices.Equal(rm.calls, want) {
			t.Fatalf("meta calls = %v, want %v", rm.calls, want)
		}
		if _, ok := activefs[key]; ok {
			t.Fatal("activefs entry was not removed")
		}
		if _, ok := registries[jfs]; ok {
			t.Fatal("registry entry was not removed")
		}
	})

	t.Run("non-terminating", func(t *testing.T) {
		rm := &recordingMeta{}
		key, jfs, newHandle := newTestTermFS(t, rm)
		h := newHandle()

		if ret := term(0, h, false); ret != 0 {
			t.Fatalf("term = %d, want 0", ret)
		}
		if want := []string{"flush"}; !slices.Equal(rm.calls, want) {
			t.Fatalf("meta calls = %v, want %v", rm.calls, want)
		}
		if len(activefs[key]) != 1 || registries[jfs] == nil {
			t.Fatal("non-terminating close removed cached fs")
		}
		_ = jfs.Close()
	})

	t.Run("shutdown error", func(t *testing.T) {
		rm := &recordingMeta{shutdownErr: errors.New("boom")}
		key, jfs, newHandle := newTestTermFS(t, rm)
		h := newHandle()

		if ret := term(0, h, true); ret != EIO {
			t.Fatalf("term = %d, want %d", ret, EIO)
		}
		if want := []string{"flush", "flush", "closeSession", "shutdown"}; !slices.Equal(rm.calls, want) {
			t.Fatalf("meta calls = %v, want %v", rm.calls, want)
		}
		if _, ok := activefs[key]; ok {
			t.Fatal("activefs entry was not removed")
		}
		if _, ok := registries[jfs]; ok {
			t.Fatal("registry entry was not removed")
		}
	})

	t.Run("close error still shuts down meta", func(t *testing.T) {
		rm := &recordingMeta{
			closeErr:    syscall.EACCES,
			shutdownErr: errors.New("boom"),
		}
		key, jfs, newHandle := newTestTermFS(t, rm)
		h := newHandle()

		if ret := term(0, h, true); ret != EACCES {
			t.Fatalf("term = %d, want %d", ret, EACCES)
		}
		if want := []string{"flush", "flush", "closeSession", "shutdown"}; !slices.Equal(rm.calls, want) {
			t.Fatalf("meta calls = %v, want %v", rm.calls, want)
		}
		if _, ok := activefs[key]; ok {
			t.Fatal("activefs entry was not removed")
		}
		if _, ok := registries[jfs]; ok {
			t.Fatal("registry entry was not removed")
		}
	})
}
