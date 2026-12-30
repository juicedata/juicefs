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
	"compress/gzip"
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"time"

	"github.com/juicedata/juicefs/pkg/meta"
	"github.com/juicedata/juicefs/pkg/object"
	osync "github.com/juicedata/juicefs/pkg/sync"
	"github.com/juicedata/juicefs/pkg/utils"
	"github.com/prometheus/client_golang/prometheus"
)

var (
	LastBackupTimeG = prometheus.NewGauge(prometheus.GaugeOpts{
		Name: "last_successful_backup",
		Help: "Last successful backup.",
	})
	LastBackupDurationG = prometheus.NewGauge(prometheus.GaugeOpts{
		Name: "last_backup_duration",
		Help: "Last backup duration.",
	})
)

// Backup metadata periodically in the object storage
func Backup(m meta.Meta, blob object.ObjectStorage, interval time.Duration, skipTrash bool) {
	ctx := meta.Background()
	key := "lastBackup"
	for {
		utils.SleepWithJitter(interval / 10)
		var value []byte
		if st := m.GetXattr(ctx, 0, key, &value); st != 0 && st != meta.ENOATTR {
			logger.Warnf("getxattr inode 1 key %s: %s", key, st)
			continue
		}
		var last time.Time
		var err error
		if len(value) > 0 {
			last, err = time.Parse(time.RFC3339, string(value))
		}
		if err != nil {
			logger.Warnf("parse time value %s: %s", value, err)
			continue
		}
		if now := time.Now(); now.Sub(last) >= interval {
			var iused, dummy uint64
			// Use inode 0 to count the whole volume even with --subdir.
			_ = m.StatFS(ctx, 0, &dummy, &dummy, &iused, &dummy)
			if interval <= time.Hour {
				if iused > 1e6 {
					logger.Warnf("backup metadata skipped because of too many inodes: %d %s; "+
						"you may increase `--backup-meta` to enable it again", iused, interval)
					continue
				}
			}
			if st := m.SetXattr(ctx, 0, key, []byte(now.Format(time.RFC3339)), meta.XattrCreateOrReplace); st != 0 {
				logger.Warnf("setxattr inode 1 key %s: %s", key, st)
				continue
			}
			if iused >= 1e5 {
				logger.Infof("backup metadata started, inodes=%d", iused)
			}
			if fpath, err := backup(m, blob, now, iused < 1e5, skipTrash); err == nil {
				go cleanupBackups(blob, now) // only cleanup on success
				LastBackupTimeG.Set(float64(now.UnixNano()) / 1e9)
				logger.Infof("backup metadata succeed, fast mode: %v, path: %q, used %s", iused < 1e5, fpath, time.Since(now))
			} else {
				logger.Warnf("backup metadata failed: %s", err)
			}
			LastBackupDurationG.Set(time.Since(now).Seconds())
		} else {
			LastBackupDurationG.Set(0)
		}
	}
}

func backup(m meta.Meta, blob object.ObjectStorage, now time.Time, fast, skipTrash bool) (string, error) {
	name := "dump-" + now.UTC().Format("2006-01-02-150405") + ".json.gz"
	// Other volumes may back up in the same second on this host.
	localDir, err := os.MkdirTemp("", "juicefs-backup-")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(localDir)
	if err = os.Mkdir(filepath.Join(localDir, "meta"), 0755); err != nil {
		return "", err
	}
	fp, err := os.Create(filepath.Join(localDir, "meta", name))
	if err != nil {
		return "", err
	}
	defer fp.Close()
	zw, _ := gzip.NewWriterLevel(fp, gzip.BestSpeed)
	var threads = 2
	if m.Name() == "tikv" {
		threads = 10
	}
	if err = m.DumpMeta(zw, 0, threads, false, fast, skipTrash); err != nil { // force dump the whole tree
		return "", err
	}
	if err = zw.Close(); err != nil {
		return "", err
	}
	size, err := fp.Seek(0, io.SeekCurrent)
	if err != nil {
		return "", err
	}

	fpath := "meta/" + name
	disk, err := object.CreateStorage("file", localDir+"/", "", "", "")
	if err != nil {
		return "", err
	}
	_, err = osync.CopyData(disk, blob, fpath, size, true)
	return blob.String() + fpath, err
}

func cleanupBackups(blob object.ObjectStorage, now time.Time) {
	blob = object.WithPrefix(object.WithRetry(blob), "meta/")
	ch, err := object.ListAll(object.WithUnorderedList(context.TODO()), blob, "", "", true)
	if err != nil {
		logger.Warnf("listAll prefix meta/: %s", err)
		return
	}
	var objs []string
	for o := range ch {
		if o == nil {
			logger.Warnf("list failed, skip cleanup")
			return
		}
		if !o.IsDir() {
			objs = append(objs, o.Key())
		}
	}

	toDel := rotate(objs, now)
	for _, o := range toDel {
		if err = blob.Delete(context.Background(), o); err != nil {
			logger.Warnf("delete object %s: %s", o, err)
		}
	}
}

// Cleanup policy, where days, weeks and months are calendar periods in UTC:
// 1. keep all backups within 2 days
// 2. keep the earliest backup of each day within 2 weeks
// 3. keep the earliest backup of each week within 2 months (60 days)
// 4. keep the earliest backup of each month within 2 years
// 5. delete backups older than 2 years
//
// The periods must not be relative to now, or a backup kept by one cleanup could fall
// into the period of an older one in the next cleanup and be deleted. For the same reason
// a week that crosses two months is split, and 2 months are 60 days: AddDate(0, -2, 0)
// goes back from March 2 to March 1 between April 30 and May 1.
func rotate(objs []string, now time.Time) []string {
	now = now.UTC()
	var toDel []string
	var last string // period of the previous backup
	sort.Strings(objs)
	for _, o := range objs {
		const layout = "dump-2006-01-02-150405.json.gz"
		ts, err := time.Parse(layout, o)
		if err != nil || ts.Format(layout) != o { // Parse also accepts fractional seconds
			logger.Warnf("bad object for metadata backup %s: %v", o, err)
			continue
		}

		var period string
		switch {
		case ts.Before(now.AddDate(-2, 0, 0)):
			toDel = append(toDel, o)
			continue
		case ts.Before(now.AddDate(0, 0, -60)):
			period = ts.Format("2006-01")
		case ts.Before(now.AddDate(0, 0, -14)):
			_, week := ts.ISOWeek()
			period = fmt.Sprintf("%s-W%d", ts.Format("2006-01"), week)
		case ts.Before(now.AddDate(0, 0, -2)):
			period = ts.Format("2006-01-02")
		default:
			continue
		}
		if period == last {
			toDel = append(toDel, o)
		}
		last = period
	}
	return toDel
}
