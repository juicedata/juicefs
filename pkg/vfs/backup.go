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
			fast, skip := backupMode(m, iused, interval)
			if skip {
				logger.Warnf("backup metadata skipped because the metadata workload exceeds the hourly backup limit (inodes=%d, interval=%s); "+
					"you may increase `--backup-meta` to enable it again", iused, interval)
				continue
			}
			if st := m.SetXattr(ctx, 0, key, []byte(now.Format(time.RFC3339)), meta.XattrCreateOrReplace); st != 0 {
				logger.Warnf("setxattr inode 1 key %s: %s", key, st)
				continue
			}
			if !fast {
				logger.Infof("backup metadata started, inodes=%d", iused)
			}
			if fpath, err := backup(m, blob, now, fast, skipTrash); err == nil {
				go cleanupBackups(blob, now) // only cleanup on success
				LastBackupTimeG.Set(float64(now.UnixNano()) / 1e9)
				logger.Infof("backup metadata succeed, fast mode: %v, path: %q, used %s", fast, fpath, time.Since(now))
			} else {
				logger.Warnf("backup metadata failed: %s", err)
			}
			LastBackupDurationG.Set(time.Since(now).Seconds())
		} else {
			LastBackupDurationG.Set(0)
		}
	}
}

func backupMode(m meta.Meta, inodes uint64, interval time.Duration) (fast, skip bool) {
	fast = inodes < 1e5
	skip = interval <= time.Hour && inodes > 1e6
	if provider, ok := m.(meta.BackupStatsProvider); ok {
		stats, err := provider.GetBackupStats(meta.Background())
		if err != nil {
			logger.Warnf("cannot estimate metadata backup workload; using normal mode: %s", err)
			return false, skip
		}
		if stats != nil {
			files := max(inodes, stats.Inodes) + stats.PendingFiles
			// Disk usage is only a conservative fast-mode signal: PostgreSQL can
			// retain free space after cleanup, so bytes alone do not skip backups.
			fast = fast && files < 1e5 && stats.MaxTableRows < 1e5 && stats.DataBytes < 100<<20
			skip = skip || interval <= time.Hour && (files > 1e6 || stats.MaxTableRows > 1e6)
			logger.Debugf("metadata backup estimate: inodes=%d, pending files=%d, largest table=%d rows, data=%d bytes",
				stats.Inodes, stats.PendingFiles, stats.MaxTableRows, stats.DataBytes)
		}
	}
	return fast, skip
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

// Cleanup policy:
// 1. keep all backups within 2 days
// 2. keep one backup each day within 2 weeks
// 3. keep one backup each week within 2 months
// 4. keep one backup each month within 2 years
// 5. delete backups older than 2 years
func rotate(objs []string, now time.Time) []string {
	var days = 2
	cutoff := now.UTC().AddDate(-2, 0, 0)
	edge := now.UTC().AddDate(0, 0, -days)
	next := func() {
		if days < 14 {
			days++
			edge = edge.AddDate(0, 0, -1)
		} else if days < 60 {
			days += 7
			edge = edge.AddDate(0, 0, -7)
		} else {
			days += 30
			edge = edge.AddDate(0, 0, -30)
		}
	}

	var toDel, within []string
	sort.Strings(objs)
	for i := len(objs) - 1; i >= 0; i-- {
		if len(objs[i]) != 30 { // len("dump-2006-01-02-150405.json.gz")
			logger.Warnf("bad object for metadata backup %s: length %d", objs[i], len(objs[i]))
			continue
		}
		ts, err := time.Parse("2006-01-02-150405", objs[i][5:22])
		if err != nil {
			logger.Warnf("bad object for metadata backup %s: %s", objs[i], err)
			continue
		}

		if ts.Before(cutoff) {
			toDel = append(toDel, objs[:i+1]...)
			break
		}

		if ts.Before(edge) {
			if l := len(within); l > 0 { // keep the earliest one
				toDel = append(toDel, within[:l-1]...)
				within = within[:0]
			}
			for next(); ts.Before(edge); next() {
			}
			within = append(within, objs[i])
		} else if days > 2 {
			within = append(within, objs[i])
		}
	}
	if l := len(within); l > 0 {
		toDel = append(toDel, within[:l-1]...)
	}
	return toDel
}
