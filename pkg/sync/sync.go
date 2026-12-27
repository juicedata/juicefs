/*
 * JuiceFS, Copyright 2018 Juicedata, Inc.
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

package sync

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/juicedata/juicefs/pkg/object"
	"github.com/juicedata/juicefs/pkg/utils"
	"github.com/juju/ratelimit"
	"github.com/prometheus/client_golang/prometheus"
)

// The max number of key per listing request
const (
	maxResults                   = 1000
	defaultPartSize              = 5 << 20
	bufferSize                   = 32 << 10
	maxBlock                     = defaultPartSize * 2
	multipartCheckpointThreshold = 4 << 30
	markDeleteSrc                = -1
	markDeleteDst                = -2
	markCopyPerms                = -3
	markChecksum                 = -4
)

type objWithSize struct {
	object.Object
	nsize int64
}

func (o *objWithSize) Size() int64 {
	return o.nsize
}

type fileWithSize struct {
	object.File
	nsize int64
}

func (o *fileWithSize) Size() int64 {
	return o.nsize
}

type objWithMultipart struct {
	object.Object
	checkpoint *multipartUploadState
}

type fileWithMultipart struct {
	object.File
	checkpoint *multipartUploadState
}

func withSize(o object.Object, nsize int64) object.Object {
	if f, ok := o.(object.File); ok {
		return &fileWithSize{f, nsize}
	}
	return &objWithSize{o, nsize}
}

func withMultipart(o object.Object, checkpoint *multipartUploadState) object.Object {
	if f, ok := o.(object.File); ok {
		return &fileWithMultipart{f, checkpoint}
	}
	return &objWithMultipart{o, checkpoint}
}

func multipartCheckpoint(o object.Object) *multipartUploadState {
	switch w := o.(type) {
	case *objWithMultipart:
		return w.checkpoint
	case *fileWithMultipart:
		return w.checkpoint
	}
	return nil
}

func withoutMultipart(o object.Object) object.Object {
	switch w := o.(type) {
	case *objWithMultipart:
		return w.Object
	case *fileWithMultipart:
		return w.File
	}
	return o
}

func withoutSize(o object.Object) object.Object {
	switch w := o.(type) {
	case *objWithSize:
		return w.Object
	case *fileWithSize:
		return w.File
	}
	return o
}

var (
	handled                 *utils.Bar
	pending                 *utils.Bar
	copied, copiedBytes     *utils.Bar
	checked, checkedBytes   *utils.Bar
	skipped, skippedBytes   *utils.Bar
	excluded, excludedBytes *utils.Bar
	extra, extraBytes       *utils.Bar
	deleted, failed         *utils.Bar
	listedPrefix            *utils.Bar
	concurrent              = make(chan int, 10)
	limiter                 *mixedLimiter
	totalHandled            atomic.Int64
)

var logger = utils.GetLogger("juicefs")
var ctx = context.Background()

func incrTotal(n int64) {
	totalHandled.Add(n)
}

func incrHandled(n int) {
	old := totalHandled.Swap(0)
	handled.IncrTotal(old)
	handled.IncrBy(n)
}

// human readable bytes size
func formatSize(bytes int64) string {
	units := [7]string{" ", "K", "M", "G", "T", "P", "E"}
	if bytes < 1024 {
		return fmt.Sprintf("%v B", bytes)
	}
	z := 0
	v := float64(bytes)
	for v > 1024.0 {
		z++
		v /= 1024.0
	}
	return fmt.Sprintf("%.2f %siB", v, units[z])
}

var bufPool = sync.Pool{
	New: func() interface{} {
		buf := make([]byte, bufferSize)
		return &buf
	},
}

func shouldRetry(err error) bool {
	if err == nil || errors.Is(err, context.Canceled) || errors.Is(err, utils.ErrSkipped) || errors.Is(err, utils.ErrExtlink) || errors.Is(err, utils.ErrUnsafeKey) {
		return false
	}

	var opErr *net.OpError
	if errors.As(err, &opErr) {
		return true
	}

	var eno syscall.Errno
	if errors.As(err, &eno) {
		switch eno {
		case syscall.EAGAIN, syscall.EINTR, syscall.EBUSY, syscall.ETIMEDOUT, syscall.EIO,
			syscall.ECONNRESET, syscall.ECONNREFUSED, syscall.ECONNABORTED, syscall.EPIPE:
			return true
		default:
			return false
		}
	}
	return true
}

func try(n int, f func() error) (err error) {
	for i := 0; i < n; i++ {
		err = f()
		if !shouldRetry(err) {
			return
		}
		logger.Debugf("Try %d failed: %s", i+1, err)
		if i+1 < n {
			time.Sleep(time.Second * time.Duration(i*i))
		}
	}
	return
}

// Sync syncs all the keys between to object storage
func Sync(ctx context.Context, src, dst object.ObjectStorage, config *Config) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	skipDeleteDst.Store(false)

	var checkpointMgr *CheckpointManager
	var checkpoint *Checkpoint
	var uploads multipartUploads
	var workerUploads *workerMultipartUploads

	if config.EnableCheckpoint {
		if config.Manager == "" {
			checkpointMgr = NewCheckpointManager(src, dst, config)
			uploads = checkpointMgr
			if config.CheckpointForceReset {
				if err := checkpointMgr.DeleteCheckpoint(); err != nil && !errors.Is(err, os.ErrNotExist) {
					logger.Warnf("Failed to delete existing checkpoint: %v", err)
				}
				checkpointMgr.Reset(config)
				logger.Infof("Force reset checkpoint, starting fresh")
			} else if ckpt, err := checkpointMgr.Load(); err == nil {
				if checkpointMgr.ValidateConfig(config) {
					if len(ckpt.PrefixState) > 0 || len(ckpt.MultipartUploads) > 0 || len(ckpt.SrcDelayDel) > 0 || len(ckpt.DstDelayDel) > 0 {
						checkpoint = ckpt
						config.Limit = ckpt.Config.Limit
						ckpt.Config = config
						if len(ckpt.SrcDelayDel) > 0 {
							logger.Infof("Checkpoint has %d pending deletes in source", len(ckpt.SrcDelayDel))
							srcDelayDelMu.Lock()
							srcDelayDel = append([]string(nil), ckpt.SrcDelayDel...)
							srcDelayDelMu.Unlock()
						}
						if len(ckpt.DstDelayDel) > 0 {
							dstDelayDelMu.Lock()
							dstDelayDel = append([]string(nil), ckpt.DstDelayDel...)
							dstDelayDelMu.Unlock()
						}
						logger.Infof("Loaded checkpoint from %s", ckpt.UpdatedAt.Format(time.RFC3339))
					} else {
						logger.Infof("Loaded empty checkpoint, starting fresh")
					}
				} else {
					logger.Warnf("Checkpoint config mismatch, starting fresh")
					checkpointMgr.Reset(config)
				}
			} else {
				if !errors.Is(err, os.ErrNotExist) {
					logger.Warnf("Failed to load checkpoint: %v", err)
				} else {
					logger.Infof("No checkpoint found, starting fresh")
				}
			}
			checkpointMgr.StartPeriodicSave(config.CheckpointInterval)
		} else {
			workerUploads = newWorkerMultipartUploads()
			uploads = workerUploads
		}
	}
	if strings.HasPrefix(src.String(), "file://") && strings.HasPrefix(dst.String(), "file://") {
		major, minor := utils.GetKernelVersion()
		// copy_file_range() system call first appeared in Linux 4.5, and reworked in 5.3
		// Go requires kernel >= 5.3 to use copy_file_range(), see:
		// https://github.com/golang/go/blob/go1.17.11/src/internal/poll/copy_file_range_linux.go#L58-L66
		if major > 5 || (major == 5 && minor >= 3) {
			d1 := utils.GetDev(src.String()[7:]) // remove prefix "file://"
			d2 := utils.GetDev(dst.String()[7:])
			if d1 != -1 && d1 == d2 {
				object.TryCFR = true
			}
		}
	}

	if config.Inplace {
		object.PutInplace = true
	}

	var bufferSize = 10240
	if config.Manager != "" {
		// No support for work-stealing, so workers shouldnot buffer tasks to prevent piling up in their own queues, which could cause imbalance among workers.
		bufferSize = 1
	}
	tasks := make(chan object.Object, bufferSize)
	wg := sync.WaitGroup{}
	concurrent = make(chan int, config.Threads)
	var localLimit *ratelimit.Bucket
	if config.BWLimit > 0 {
		bps := float64(config.BWLimit*1e6/8) * 0.85 // 15% overhead
		localLimit = ratelimit.NewBucketWithRate(bps, int64(bps)/10)
	}
	var gLimit *globalLimit
	if config.TrafficControlURL != "" {
		gLimit = &globalLimit{address: config.TrafficControlURL, localBW: config.BWLimit}
		gLimit.healthy.Store(true)
		go func() {
			for {
				time.Sleep(time.Millisecond * 10)
				gLimit.checkBalance()
			}
		}()
	}
	if localLimit != nil || gLimit != nil {
		limiter = &mixedLimiter{
			global: gLimit,
			local:  localLimit,
		}
	}

	progress := utils.NewProgress(config.Verbose || config.Quiet || config.Manager != "")
	handled = progress.AddCountBar("Scanned objects", 0)
	excluded = progress.AddCountSpinner("Excluded objects")
	excludedBytes = progress.AddByteSpinner("Excluded bytes")
	skipped = progress.AddCountSpinner("Skipped objects")
	skippedBytes = progress.AddByteSpinner("Skipped bytes")
	extra = progress.AddCountSpinner("Extra objects")
	extraBytes = progress.AddByteSpinner("Extra bytes")
	pending = progress.AddCountSpinner("Pending objects")
	copied = progress.AddCountSpinner("Copied objects")
	copiedBytes = progress.AddByteSpinner("Copied bytes")
	if config.CheckAll || config.CheckNew || config.CheckChange {
		checked = progress.AddCountSpinner("Checked objects")
		checkedBytes = progress.AddByteSpinner("Checked bytes")
	}
	if config.DeleteSrc || config.DeleteDst || config.DeleteSrcAfter {
		deleted = progress.AddCountSpinner("Deleted objects")
	}

	var resumedHandled int64
	if checkpoint != nil {
		resumedHandled = checkpoint.Stats.Handled
		copied.SetCurrent(checkpoint.Stats.Copied)
		copiedBytes.SetCurrent(checkpoint.Stats.CopiedBytes)
		if checked != nil {
			checked.SetCurrent(checkpoint.Stats.Checked)
			checkedBytes.SetCurrent(checkpoint.Stats.CheckedBytes)
		}
		if deleted != nil {
			deleted.SetCurrent(checkpoint.Stats.Deleted)
		}
		skipped.SetCurrent(checkpoint.Stats.Skipped)
		skippedBytes.SetCurrent(checkpoint.Stats.SkippedBytes)
		// Restore handled bar: total = current = checkpoint value (scanned = handled)
		handled.SetTotal(checkpoint.Stats.Handled)
		handled.SetCurrent(checkpoint.Stats.Handled)
	}

	if checkpointMgr != nil {
		checkpointMgr.statsUpdater = func(stats *CheckpointStats) {
			stats.Copied = copied.Current()
			stats.CopiedBytes = copiedBytes.Current()
			if checked != nil {
				stats.Checked = checked.Current()
				stats.CheckedBytes = checkedBytes.Current()
			}
			if deleted != nil {
				stats.Deleted = deleted.Current()
			}
			stats.Skipped = skipped.Current()
			stats.SkippedBytes = skippedBytes.Current()
			stats.Handled = handled.Current()
			stats.Failed = 0
			checkpointMgr.checkpoint.RLock()
			for _, state := range checkpointMgr.checkpoint.PrefixState {
				state.RLock()
				stats.Failed += int64(len(state.FailedKeys))
				state.RUnlock()
			}
			checkpointMgr.checkpoint.RUnlock()
		}
	}

	syncExitFunc := func() error {
		if config.Manager == "" {
			val := atomic.LoadInt64(&ignoreFiles)
			if val > 0 {
				logger.Infof("Ignored %d non-existent paths from the file list", val)
			}
			pending.SetCurrent(0)
			incrHandled(0)
			total := handled.GetTotal()
			progress.Done()

			msg := fmt.Sprintf("Found: %d, excluded: %d (%s), skipped: %d (%s), copied: %d (%s), extra: %d (%s)", total,
				excluded.Current(), formatSize(excludedBytes.Current()),
				skipped.Current(), formatSize(skippedBytes.Current()),
				copied.Current(), formatSize(copiedBytes.Current()),
				extra.Current(), formatSize(extraBytes.Current()))
			if checked != nil {
				msg += fmt.Sprintf(", checked: %d (%s)", checked.Current(), formatSize(checkedBytes.Current()))
			}
			if deleted != nil {
				msg += fmt.Sprintf(", deleted: %d", deleted.Current())
			}
			if failed != nil {
				msg += fmt.Sprintf(", failed: %d", failed.Current())
			}
			if total-handled.Current() > 0 {
				msg += fmt.Sprintf(", lost: %d", total-handled.Current())
			}
			logger.Info(msg)

			if ctx.Err() != nil {
				persistCancelCheckpoint(config, checkpointMgr)
				return ctx.Err()
			}

			if failed != nil {
				if n := failed.Current(); n > 0 || total > handled.Current() {
					if checkpointMgr != nil {
						if e := checkpointMgr.Save(checkpointMgr.checkpoint); e != nil {
							logger.Warnf("Failed to save checkpoint after failure: %v", e)
						}
					}
					return fmt.Errorf("failed to handle %d objects", n+total-handled.Current())
				}
			}
			if skipDeleteDst.Load() {
				return fmt.Errorf("permission error encountered while listing source, skipped destination deletions")
			}
			if checkpointMgr != nil && !config.Dry {
				if e := try(3, func() error {
					return checkpointMgr.DeleteCheckpoint()
				}); e != nil {
					logger.Warnf("Failed to delete checkpoint after completion: %v", e)
				}
			}
		} else {
			if ctx.Err() != nil {
				_ = sendStats(config.Manager, workerUploads)
				return ctx.Err()
			}
			for {
				if err := sendStats(config.Manager, workerUploads); errors.Is(err, syscall.ECONNREFUSED) {
					return err
				}
				srcDelayDelMu.Lock()
				remaining := len(srcDelayDel)
				srcDelayDelMu.Unlock()
				if remaining == 0 {
					break
				}
				select {
				case <-time.After(time.Second):
				case <-ctx.Done():
					return ctx.Err()
				}
			}
			logger.Infof("This worker process has already completed its tasks")
		}
		return nil
	}

	if !config.Dry {
		failed = progress.AddCountSpinner("Failed objects")
		if config.MaxFailure > 0 {
			go func() {
				for {
					if failed.Current() >= config.MaxFailure {
						logger.Infof("the maximum error limit of %d was reached, stop now", config.MaxFailure)
						_ = syncExitFunc()
						os.Exit(1)
					}
					time.Sleep(time.Millisecond * 100)
				}
			}()
		}
	} else {
		failed = nil
	}

	if config.Manager == "" && config.FilesFrom != "" {
		listedPrefix = progress.AddCountSpinner("Prefix")
	}

	go func(pendingBar *utils.Bar) {
		ticker := time.NewTicker(time.Millisecond * 100)
		defer ticker.Stop()
		for {
			select {
			case <-ticker.C:
				pendingBar.SetCurrent(int64(len(tasks)))
			case <-ctx.Done():
				return
			}
		}
	}(pending)

	initSyncMetrics(config)
	for i := 0; i < config.Threads; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			worker(ctx, tasks, src, dst, config, checkpointMgr, uploads)
		}()
	}

	if len(config.Exclude) > 0 {
		config.rules = parseIncludeRules(os.Args)
	}

	var listErr error
	var stopManager func()
	var stopStats func()
	if config.Manager == "" {
		if len(config.Workers) > 0 {
			addr, stop, err := startManager(ctx, config, tasks, checkpointMgr)
			if err != nil {
				return err
			}
			stopManager = stop
			launchWorker(ctx, addr, config, &wg)
		}
		logger.Infof("Syncing from %q to %q", src, dst)
		if config.Start != "" {
			logger.Infof("first key: %q", config.Start)
		}
		if config.End != "" {
			logger.Infof("last key: %q", config.End)
		}
		config.concurrentList = make(chan int, config.ListThreads)

		var err error
		if config.FilesFrom != "" {
			err = produceFromList(ctx, tasks, src, dst, config, checkpointMgr)
		} else if checkpoint != nil {
			err = restoreFromCheckpoint(ctx, tasks, src, dst, config, checkpointMgr)
		} else {
			err = startProducer(ctx, tasks, src, dst, "", config.ListDepth, config, checkpointMgr)
		}
		if err != nil && ctx.Err() == nil {
			// A later page can fail while workers are still copying earlier keys.
			// Stop and join them before returning the listing error.
			listErr = err
			cancel()
		}
		close(tasks)
	} else {
		wg.Go(func() {
			fetchJobs(ctx, tasks, config, uploads)
		})
		statsStop := make(chan struct{})
		var statsWg sync.WaitGroup
		statsWg.Go(func() {
			ticker := time.NewTicker(time.Second)
			defer ticker.Stop()
			for {
				select {
				case <-ticker.C:
					if err := sendStats(config.Manager, workerUploads); errors.Is(err, syscall.ECONNREFUSED) {
						cancel()
						return
					}
				case <-statsStop:
					return
				}
			}
		})
		stopStats = func() {
			close(statsStop)
			statsWg.Wait()
		}
	}
	wg.Wait()
	if stopStats != nil {
		stopStats()
	}

	if stopManager != nil {
		stopManager()
	}
	if len(config.Workers) > 0 && checkpointMgr != nil && !config.Dry && ctx.Err() == nil {
		retryUnfinished(ctx, src, dst, config, checkpointMgr, resumedHandled)
	}

	if checkpointMgr != nil {
		checkpointMgr.Stop()
	}

	if config.Manager == "" && ctx.Err() == nil {
		delayDelFunc := func(storage object.ObjectStorage, keys []string) {
			if len(keys) > 0 {
				logger.Infof("delete %d dirs from %s", len(keys), storage)
				sort.Strings(keys)
			}
			for i := len(keys) - 1; i >= 0; i-- {
				incrHandled(1)
				_ = deleteObjWithLimit(storage, keys[i], config.Dry, config.Limit)
			}
		}
		delWg := sync.WaitGroup{}

		delWg.Add(1)
		go func() {
			delayDelFunc(src, srcDelayDel)
			delWg.Done()
		}()
		if skipDeleteDst.Load() {
			incrHandled(len(dstDelayDel))
		} else {
			delWg.Add(1)
			go func() {
				delayDelFunc(dst, dstDelayDel)
				delWg.Done()
			}()
		}
		delWg.Wait()
	}
	err := syncExitFunc()
	if listErr != nil {
		return listErr
	}
	return err
}

// persistCancelCheckpoint saves a checkpoint only when every remote SSH
// session exited by itself. A killed or failed session can leave the worker
// writing, so the previous checkpoint is removed instead of resumed.
func persistCancelCheckpoint(config *Config, checkpointMgr *CheckpointManager) {
	if checkpointMgr == nil {
		return
	}
	if config != nil && len(config.Workers) > 0 && !config.workerActivity.remoteExitConfirmed() {
		logger.Warnf("remote worker did not confirm it stopped; discarding checkpoint")
		if e := checkpointMgr.DeleteCheckpoint(); e != nil && !errors.Is(e, os.ErrNotExist) {
			logger.Warnf("Failed to delete checkpoint after unconfirmed remote exit: %v", e)
		}
		return
	}
	if e := checkpointMgr.Save(checkpointMgr.checkpoint); e != nil {
		logger.Warnf("Failed to save checkpoint on cancel: %v", e)
	} else {
		logger.Infof("Checkpoint saved successfully")
	}
}

func initSyncMetrics(config *Config) {
	if config.Registerer != nil {
		config.Registerer.MustRegister(
			prometheus.NewCounterFunc(prometheus.CounterOpts{
				Name: "scanned",
				Help: "Scanned objects",
			}, func() float64 {
				return float64(handled.Total())
			}),
			prometheus.NewCounterFunc(prometheus.CounterOpts{
				Name: "excluded",
				Help: "Excluded objects",
			}, func() float64 {
				return float64(excluded.Current())
			}),
			prometheus.NewCounterFunc(prometheus.CounterOpts{
				Name: "excluded_bytes",
				Help: "Excluded bytes",
			}, func() float64 {
				return float64(excludedBytes.Current())
			}),
			prometheus.NewCounterFunc(prometheus.CounterOpts{
				Name: "extra",
				Help: "Extra objects",
			}, func() float64 {
				return float64(extra.Current())
			}),
			prometheus.NewCounterFunc(prometheus.CounterOpts{
				Name: "extra_bytes",
				Help: "Extra bytes",
			}, func() float64 {
				return float64(extraBytes.Current())
			}),
			prometheus.NewCounterFunc(prometheus.CounterOpts{
				Name: "handled",
				Help: "Handled objects",
			}, func() float64 {
				return float64(handled.Current())
			}),
			prometheus.NewGaugeFunc(prometheus.GaugeOpts{
				Name: "pending",
				Help: "Pending objects",
			}, func() float64 {
				return float64(pending.Current())
			}),
			prometheus.NewCounterFunc(prometheus.CounterOpts{
				Name: "copied",
				Help: "Copied objects",
			}, func() float64 {
				return float64(copied.Current())
			}),
			prometheus.NewCounterFunc(prometheus.CounterOpts{
				Name: "copied_bytes",
				Help: "Copied bytes",
			}, func() float64 {
				return float64(copiedBytes.Current())
			}),
			prometheus.NewCounterFunc(prometheus.CounterOpts{
				Name: "skipped",
				Help: "Skipped objects",
			}, func() float64 {
				return float64(skipped.Current())
			}),
			prometheus.NewCounterFunc(prometheus.CounterOpts{
				Name: "skipped_bytes",
				Help: "Skipped bytes",
			}, func() float64 {
				return float64(skippedBytes.Current())
			}),
		)
		if failed != nil {
			config.Registerer.MustRegister(prometheus.NewCounterFunc(prometheus.CounterOpts{
				Name: "failed",
				Help: "Failed objects",
			}, func() float64 {
				return float64(failed.Current())
			}))
		}
		if deleted != nil {
			config.Registerer.MustRegister(prometheus.NewCounterFunc(prometheus.CounterOpts{
				Name: "deleted",
				Help: "Deleted objects",
			}, func() float64 {
				return float64(deleted.Current())
			}))
		}
		if checked != nil && checkedBytes != nil {
			config.Registerer.MustRegister(
				prometheus.NewCounterFunc(prometheus.CounterOpts{
					Name: "checked",
					Help: "Checked objects",
				}, func() float64 {
					return float64(checked.Current())
				}),
				prometheus.NewCounterFunc(prometheus.CounterOpts{
					Name: "checked_bytes",
					Help: "Checked bytes",
				}, func() float64 {
					return float64(checkedBytes.Current())
				}))
		}
		if listedPrefix != nil {
			config.Registerer.MustRegister(prometheus.NewCounterFunc(prometheus.CounterOpts{
				Name: "listed_prefix",
				Help: "listed prefix",
			}, func() float64 {
				return float64(listedPrefix.Current())
			}))
		}
	}
}
