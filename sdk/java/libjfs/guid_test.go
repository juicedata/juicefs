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
	"math"
	"slices"
	"strconv"
	"testing"

	"github.com/juicedata/juicefs/pkg/fs"
)

func TestGuidMask(t *testing.T) {
	cases := []struct {
		name     string
		mask     string
		metaName string
		want     uint32
		wantErr  bool
	}{
		{"explicit uint32 on mysql", "4294967295", "mysql", 0xFFFFFFFF, false},
		{"explicit uint32 on redis", "4294967295", "redis", 0xFFFFFFFF, false},
		{"explicit hex uint32 on mysql", "0xffffffff", "mysql", 0xFFFFFFFF, false},
		{"explicit uppercase hex uint32", "0XFFFFFFFF", "redis", 0xFFFFFFFF, false},
		{"explicit int31 on redis", "2147483647", "redis", 0x7FFFFFFF, false},
		{"explicit hex int31 on redis", "0x7fffffff", "redis", 0x7FFFFFFF, false},
		{"explicit int31 on sqlite", "2147483647", "sqlite3", 0x7FFFFFFF, false},
		{"octal mask with leading zero", "010", "redis", 8, false},
		{"explicit binary mask", "0b1111", "redis", 15, false},
		{"explicit octal mask", "0o17", "redis", 15, false},
		{"mask with separators", "0x00ff_ffff", "redis", 0x00FFFFFF, false},
		{"explicit arbitrary mask", "16777215", "redis", 0x00FFFFFF, false},
		{"explicit arbitrary hex mask", "0x00ffffff", "redis", 0x00FFFFFF, false},
		{"default mysql", "", "mysql", 0x7FFFFFFF, false},
		{"default postgres", "", "postgres", 0x7FFFFFFF, false},
		{"default sqlite3", "", "sqlite3", 0x7FFFFFFF, false},
		{"default redis", "", "redis", 0, false},
		{"default tikv", "", "tikv", 0, false},
		{"zero decimal mask", "0", "mysql", 0, true},
		{"zero hex mask", "0x0", "redis", 0, true},
		{"negative mask", "-1", "redis", 0, true},
		{"overflow mask", "0x100000000", "redis", 0, true},
		{"invalid octal mask", "08", "redis", 0, true},
		{"invalid mask", "invalid", "redis", 0, true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, err := guidMask(c.mask, c.metaName)
			if (err != nil) != c.wantErr {
				t.Fatalf("guidMask(%q, %q) error = %v, wantErr %v", c.mask, c.metaName, err, c.wantErr)
			}
			if got != c.want {
				t.Fatalf("guidMask(%q, %q) = %#x, want %#x", c.mask, c.metaName, got, c.want)
			}
		})
	}
}

// TestGenGuidRespectsMask makes sure the same volume+name yields a stable id and
// that the mask decides whether the full uint32 range is used. It also captures
// the cross-engine bug from issue #7338: a hash whose high bit is set differs
// between the uint32 and int31 masks.
func TestGenGuidRespectsMask(t *testing.T) {
	m := &mapping{salt: "uidcheck"}

	// Find a name whose raw uint32 hash exceeds MaxInt32 so int31 masking changes it.
	var name string
	var raw uint32
	for i := 0; i < 100000; i++ {
		n := "user" + strconv.Itoa(i)
		if id := m.genGuid(n); id > math.MaxInt32 {
			name, raw = n, id
			break
		}
	}
	if name == "" {
		t.Skip("no sample name with high-bit hash found")
	}

	m.mask = math.MaxUint32
	if got := m.genGuid(name); got != raw {
		t.Fatalf("uint32 mask is not deterministic: %d != %d", got, raw)
	}
	m.mask = 0x7FFFFFFF
	int31 := m.genGuid(name)
	if int31 > math.MaxInt32 {
		t.Fatalf("int31 mode produced out-of-range id: %d", int31)
	}
	if int31 == raw {
		t.Fatalf("expected int31 id to differ from uint32 id for high-bit hash")
	}
	if int31 != raw&0x7FFFFFFF {
		t.Fatalf("int31 id = %#x, want %#x", int31, raw&0x7FFFFFFF)
	}
}

func TestUpdateUidGroupingPreservesGroupCache(t *testing.T) {
	name := t.Name()
	key := fsKey{name: name}
	m := newMapping(name)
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
	ptr := func(s string) *string { return &s }

	alice := newHandle("alice", "nogroup")
	activefs[key] = activefs[key][1:]
	ops := newHandle("ops", "nogroup")

	// Initial load from users and groups files.
	updateUidGrouping(name, ptr("alice:2001\nops:2002\n"), ptr("g1:3001:alice,carol\nsupergroup:3002:ops\n"))
	if got := alice.ctx.Uid(); got != 2001 {
		t.Fatalf("initial alice uid = %d, want 2001", got)
	}
	if got := alice.ctx.Gids(); !slices.Equal(got, []uint32{3001}) {
		t.Fatalf("initial alice gids = %v, want [3001]", got)
	}
	if got := ops.ctx.Uid(); got != 0 {
		t.Fatalf("initial ops uid = %d, want 0", got)
	}
	if got := ops.ctx.Gids(); !slices.Equal(got, []uint32{0}) {
		t.Fatalf("initial ops gids = %v, want [0]", got)
	}
	if got := userGroupCache[name]["alice"]; !slices.Equal(got, []string{"g1"}) {
		t.Fatalf("initial cached groups for alice = %v, want [g1]", got)
	}
	if got := userGroupCache[name]["carol"]; !slices.Equal(got, []string{"g1"}) {
		t.Fatalf("initial cached groups for carol = %v, want [g1]", got)
	}
	if got := userGroupCache[name]["ops"]; !slices.Equal(got, []string{"supergroup"}) {
		t.Fatalf("initial cached groups for ops = %v, want [supergroup]", got)
	}

	// Unchanged files tick passes nil for both uidstr and grouping.
	updateUidGrouping(name, nil, nil)
	if got := userGroupCache[name]["alice"]; !slices.Equal(got, []string{"g1"}) {
		t.Errorf("after unchanged refresh, cached groups for alice = %v, want [g1]", got)
	}
	if got := userGroupCache[name]["carol"]; !slices.Equal(got, []string{"g1"}) {
		t.Errorf("after unchanged refresh, cached groups for carol = %v, want [g1]", got)
	}
	if got := userGroupCache[name]["ops"]; !slices.Equal(got, []string{"supergroup"}) {
		t.Errorf("after unchanged refresh, cached groups for ops = %v, want [supergroup]", got)
	}
	if got := ops.ctx.Uid(); got != 0 {
		t.Errorf("after unchanged refresh, ops uid = %d, want 0", got)
	}
	if got := ops.ctx.Gids(); !slices.Equal(got, []uint32{0}) {
		t.Errorf("after unchanged refresh, ops gids = %v, want [0]", got)
	}
	if got := alice.ctx.Uid(); got != 2001 {
		t.Errorf("after unchanged refresh, alice uid = %d, want 2001", got)
	}
	if got := alice.ctx.Gids(); !slices.Equal(got, []uint32{3001}) {
		t.Errorf("after unchanged refresh, alice gids = %v, want [3001]", got)
	}

	// Users file updated while groups file is unchanged.
	updateUidGrouping(name, ptr("alice:2011\nops:2012\ncarol:2013\n"), nil)
	if got := alice.ctx.Uid(); got != 2011 {
		t.Errorf("after uid-only refresh, alice uid = %d, want 2011", got)
	}
	if got := alice.ctx.Gids(); !slices.Equal(got, []uint32{3001}) {
		t.Errorf("after uid-only refresh, alice gids = %v, want [3001]", got)
	}
	if got := ops.ctx.Uid(); got != 0 {
		t.Errorf("after uid-only refresh, ops uid = %d, want 0", got)
	}
	if got := ops.ctx.Gids(); !slices.Equal(got, []uint32{0}) {
		t.Errorf("after uid-only refresh, ops gids = %v, want [0]", got)
	}
	carol := newHandle("carol", "nogroup")
	if got := carol.ctx.Uid(); got != 2013 {
		t.Errorf("new handle carol uid = %d, want 2013", got)
	}
	if got := carol.ctx.Gids(); !slices.Equal(got, []uint32{3001}) {
		t.Errorf("new handle carol gids = %v, want [3001]", got)
	}

	// Groups file explicitly updated replaces the cached groups.
	updateUidGrouping(name, nil, ptr("g2:3003:alice\n"))
	if got := userGroupCache[name]["alice"]; !slices.Equal(got, []string{"g2"}) {
		t.Errorf("after group update, cached groups for alice = %v, want [g2]", got)
	}
	if got := userGroupCache[name]["ops"]; got != nil {
		t.Errorf("after group update, cached groups for ops = %v, want nil", got)
	}
	if got := userGroupCache[name]["carol"]; got != nil {
		t.Errorf("after group update, cached groups for carol = %v, want nil", got)
	}
	if got := alice.ctx.Gids(); !slices.Equal(got, []uint32{3003}) {
		t.Errorf("after group update, alice gids = %v, want [3003]", got)
	}
	if got := ops.ctx.Uid(); got != 2012 {
		t.Errorf("after group update, ops uid = %d, want 2012", got)
	}
}
