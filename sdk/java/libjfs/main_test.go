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

type rollbackRecordingMeta struct {
	meta.Meta
	calls []string
}

func (m *rollbackRecordingMeta) Name() string { return "recording" }

func (m *rollbackRecordingMeta) FlushSession() {
	m.calls = append(m.calls, "flush")
}

func (m *rollbackRecordingMeta) CloseSession() error {
	m.calls = append(m.calls, "closeSession")
	return nil
}

func (m *rollbackRecordingMeta) Shutdown() error {
	m.calls = append(m.calls, "shutdown")
	return nil
}

func TestGetOrCreateGuidMaskRollback(t *testing.T) {
	rm := &rollbackRecordingMeta{}
	jfs, err := fs.NewFileSystem(&vfs.Config{
		Meta:  meta.DefaultConf(),
		Chunk: &chunk.Config{BlockSize: 4 << 20},
	}, rm, nil, prometheus.NewRegistry())
	if err != nil {
		t.Fatalf("NewFileSystem: %s", err)
	}
	h := getOrCreate(t.Name(), "u", "g", "root", "root", javaConf{GuidMask: "invalid"}, func() (*fs.FileSystem, []*metricsPusher) {
		return jfs, nil
	})
	if h != 0 {
		t.Fatalf("getOrCreate = %d, want 0", h)
	}
	if want := []string{"flush", "closeSession", "shutdown"}; !slices.Equal(rm.calls, want) {
		t.Fatalf("meta calls = %v, want %v", rm.calls, want)
	}
}
