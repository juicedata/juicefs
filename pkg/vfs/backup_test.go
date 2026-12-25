/*
 * JuiceFS, Copyright 2021 Juicedata, Inc.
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

package vfs

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/juicedata/juicefs/pkg/meta"
	"github.com/juicedata/juicefs/pkg/object"
)

type backupStatsMeta struct {
	meta.Meta
	stats *meta.BackupStats
	err   error
	calls int
}

func (m *backupStatsMeta) GetBackupStats(meta.Context) (*meta.BackupStats, error) {
	m.calls++
	return m.stats, m.err
}

func TestBackupMode(t *testing.T) {
	for _, tc := range []struct {
		name     string
		inodes   uint64
		interval time.Duration
		stats    *meta.BackupStats
		err      error
		fast     bool
		skip     bool
	}{
		{name: "unsupported-small", inodes: 12, fast: true},
		{name: "unsupported-large", inodes: 1e6 + 1, skip: true},
		{name: "small", inodes: 12, stats: &meta.BackupStats{Inodes: 12, PendingFiles: 3, MaxTableRows: 20, DataBytes: 1 << 20}, fast: true},
		{name: "pending-below-fast-limit", inodes: 12, stats: &meta.BackupStats{Inodes: 12, PendingFiles: 1e5 - 13}, fast: true},
		{name: "pending-at-fast-limit", inodes: 12, stats: &meta.BackupStats{Inodes: 12, PendingFiles: 1e5 - 12}},
		{name: "live-inodes-not-added-twice", inodes: 50000, stats: &meta.BackupStats{Inodes: 50000, PendingFiles: 49999}, fast: true},
		{name: "chunk-at-fast-limit", inodes: 12, stats: &meta.BackupStats{Inodes: 12, MaxTableRows: 1e5}},
		{name: "bytes-below-fast-limit", inodes: 12, stats: &meta.BackupStats{Inodes: 12, DataBytes: (100 << 20) - 1}, fast: true},
		{name: "bytes-at-fast-limit", inodes: 12, stats: &meta.BackupStats{Inodes: 12, DataBytes: 100 << 20}},
		{name: "bloat-does-not-skip-backup", inodes: 12, stats: &meta.BackupStats{Inodes: 12, DataBytes: 1 << 40}},
		{name: "stale-statfs", inodes: 12, stats: &meta.BackupStats{Inodes: 1e6 + 1}, skip: true},
		{name: "pending-backlog", inodes: 12, stats: &meta.BackupStats{Inodes: 12, PendingFiles: 860e6}, skip: true},
		{name: "large-reference-table", inodes: 12, stats: &meta.BackupStats{Inodes: 12, MaxTableRows: 860e6}, skip: true},
		{name: "exact-hourly-limit", inodes: 12, stats: &meta.BackupStats{Inodes: 12, MaxTableRows: 1e6}},
		{name: "explicit-long-interval", inodes: 12, interval: 2 * time.Hour, stats: &meta.BackupStats{Inodes: 12, PendingFiles: 860e6, MaxTableRows: 860e6, DataBytes: 122 << 30}},
		{name: "missing-statistics", inodes: 12, err: errors.New("statistics unavailable")},
		{name: "error-preserves-inode-limit", inodes: 1e6 + 1, err: errors.New("statistics unavailable"), skip: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			interval := tc.interval
			if interval == 0 {
				interval = time.Hour
			}
			m := &backupStatsMeta{stats: tc.stats, err: tc.err}
			fast, skip := backupMode(m, tc.inodes, interval)
			if fast != tc.fast || skip != tc.skip || m.calls != 1 {
				t.Fatalf("fast=%v, skip=%v, calls=%d; want fast=%v, skip=%v, calls=1", fast, skip, m.calls, tc.fast, tc.skip)
			}
		})
	}
	// Engines without the optional capability retain the existing decisions.
	for _, inodes := range []uint64{12, 1e5, 1e6, 1e6 + 1} {
		fast, skip := backupMode(struct{ meta.Meta }{}, inodes, time.Hour)
		if fast != (inodes < 1e5) || skip != (inodes > 1e6) {
			t.Fatalf("unsupported engine: inodes=%d, fast=%v, skip=%v", inodes, fast, skip)
		}
	}
}

func TestRotate(t *testing.T) {
	format := func(ts time.Time) string {
		return "dump-" + ts.UTC().Format("2006-01-02-150405") + ".json.gz"
	}

	now := time.Now()
	objs := make([]string, 0, 25)
	for cursor, i := now.AddDate(0, 0, -100), 0; i <= 200; i++ { // one backup for every half day
		objs = append(objs, format(cursor))
		toDel := rotate(objs, cursor)
		for _, d := range toDel {
			for j, k := range objs {
				if k == d {
					objs = append(objs[:j], objs[j+1:]...)
					break
				}
			}
		}
		cursor = cursor.Add(time.Duration(12) * time.Hour)
	}

	expect := make([]string, 0, 25)
	expect = append(expect, format(now.AddDate(0, 0, -100)))
	for days := 65; days > 14; days -= 7 {
		expect = append(expect, format(now.AddDate(0, 0, -days)))
	}
	for days := 13; days > 2; days-- {
		expect = append(expect, format(now.AddDate(0, 0, -days)))
	}
	for i := 4; i >= 0; i-- {
		expect = append(expect, format(now.Add(time.Duration(-i*12)*time.Hour)))
	}

	if len(objs) != len(expect) {
		t.Fatalf("length of objs %d != length of expect %d", len(objs), len(expect))
	}
	for i, o := range objs {
		if o != expect[i] {
			t.Fatalf("obj %s != expect %s", o, expect[i])
		}
	}
}

func TestBackup(t *testing.T) {
	v, blob := createTestVFS(nil, "")
	go Backup(v.Meta, blob, time.Millisecond*100, false)
	time.Sleep(time.Millisecond * 100)

	blob = object.WithPrefix(blob, "meta/")
	kc, _ := object.ListAll(object.WithUnorderedList(context.TODO()), blob, "", "", true)
	var keys []string
	for obj := range kc {
		keys = append(keys, obj.Key())
	}
	if len(keys) < 1 {
		t.Fatalf("there should be at least 1 backup file")
	}
}

func TestUsedInodesWithSubdir(t *testing.T) {
	v, _ := createTestVFS(nil, "")
	m := v.Meta
	ctx := meta.Background()
	var inode meta.Ino
	var attr meta.Attr
	if st := m.Mkdir(ctx, meta.RootInode, "sub", 0755, 0, 0, &inode, &attr); st != 0 {
		t.Fatalf("mkdir sub: %s", st)
	}
	for i := 0; i < 5; i++ {
		if st := m.Create(ctx, meta.RootInode, fmt.Sprintf("f%d", i), 0644, 0, 0, &inode, &attr); st != 0 {
			t.Fatalf("create f%d: %s", i, st)
		}
	}
	quotas := map[string]*meta.Quota{"/sub": {MaxSpace: 1 << 30, MaxInodes: -1}}
	if err := m.HandleQuota(ctx, meta.QuotaSet, "/sub", meta.DirQuotaType, quotas, false, false, false); err != nil {
		t.Fatalf("set quota: %s", err)
	}
	// quotas are loaded into the client cache with a new session
	if err := m.NewSession(false); err != nil {
		t.Fatalf("new session: %s", err)
	}
	defer m.CloseSession()

	var dummy, want uint64
	_ = m.StatFS(ctx, 0, &dummy, &dummy, &want, &dummy)
	if st := m.Chroot(ctx, "sub", false); st != 0 {
		t.Fatalf("chroot sub: %s", st)
	}
	var subUsed uint64
	_ = m.StatFS(ctx, meta.RootInode, &dummy, &dummy, &subUsed, &dummy)
	if subUsed >= want {
		t.Fatalf("used inodes of the subdir quota = %d, want less than %d (the whole volume)", subUsed, want)
	}
	var got uint64
	_ = m.StatFS(ctx, 0, &dummy, &dummy, &got, &dummy)
	if got != want {
		t.Fatalf("used inodes with subdir = %d, want %d (the whole volume)", got, want)
	}
}
