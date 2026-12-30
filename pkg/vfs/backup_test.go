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
	"fmt"
	"testing"
	"time"

	"github.com/juicedata/juicefs/pkg/meta"
	"github.com/juicedata/juicefs/pkg/object"
)

func TestRotate(t *testing.T) {
	format := func(ts time.Time) string {
		return "dump-" + ts.UTC().Format("2006-01-02-150405") + ".json.gz"
	}

	start := time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC)
	for _, interval := range []time.Duration{66 * time.Minute, 12 * time.Hour} {
		var objs []string
		count := func(from, to time.Time) (n int) {
			first, end := format(from), format(to)
			for _, o := range objs {
				if o >= first && o < end {
					n++
				}
			}
			return
		}
		for now := start; now.Before(start.AddDate(2, 5, 0)); now = now.Add(interval) {
			objs = append(objs, format(now))
			deleted := make(map[string]bool)
			for _, d := range rotate(objs, now) {
				deleted[d] = true
			}
			left := objs[:0]
			for _, o := range objs {
				if !deleted[o] {
					left = append(left, o)
				}
			}
			objs = left
			if now.Before(start.AddDate(2, 0, 0)) {
				continue
			}

			// check the periods that do not cross the edge of a rule
			today := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC)
			if n, expect := count(now.AddDate(0, 0, -2), now.Add(time.Second)), int(48*time.Hour/interval)+1; n != expect {
				t.Fatalf("%s: %d backups within 2 days, expect %d", now, n, expect)
			}
			for i := 3; i < 14; i++ {
				day := today.AddDate(0, 0, -i)
				if n := count(day, day.AddDate(0, 0, 1)); n != 1 {
					t.Fatalf("%s: %d backups in the day %s", now, n, day)
				}
			}
			monday := today.AddDate(0, 0, -21-int(today.Weekday()+6)%7)
			for ; !monday.Before(now.AddDate(0, 0, -60)); monday = monday.AddDate(0, 0, -7) {
				expect := 1
				if monday.AddDate(0, 0, 6).Month() != monday.Month() {
					expect = 2 // one for each month
				}
				if n := count(monday, monday.AddDate(0, 0, 7)); n != expect {
					t.Fatalf("%s: %d backups in the week of %s, expect %d", now, n, monday, expect)
				}
			}
			for i := 3; i < 24; i++ {
				month := time.Date(now.Year(), now.Month()-time.Month(i), 1, 0, 0, 0, 0, time.UTC)
				if n := count(month, month.AddDate(0, 1, 0)); n != 1 {
					t.Fatalf("%s: %d backups in the month of %s", now, n, month)
				}
				if count(month, month.Add(interval)) != 1 {
					t.Fatalf("%s: the earliest backup in the month of %s is deleted", now, month)
				}
			}
			if n := count(start, now.AddDate(-2, 0, 0)); n != 0 {
				t.Fatalf("%s: %d backups older than 2 years", now, n)
			}
		}
	}

	// unknown objects are kept
	if d := rotate([]string{"backup", "dump-2024-01-01-000000.bak.foo", "dump-2024-01-01-000000.000.json.gz", format(start)}, start.AddDate(3, 0, 0)); len(d) != 1 || d[0] != format(start) {
		t.Fatalf("delete %v, expect %s", d, format(start))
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
