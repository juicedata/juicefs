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

package sync

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
	"unicode"

	"github.com/juicedata/juicefs/pkg/object"
	"github.com/juicedata/juicefs/pkg/utils"
)

var dstDelayDelMu sync.Mutex
var dstDelayDel []string
var srcDelayDelMu sync.Mutex
var srcDelayDel []string
var skipDeleteDst atomic.Bool

func markSkipDeleteDst() {
	if skipDeleteDst.CompareAndSwap(false, true) {
		logger.Warnf("Permission error encountered while listing source, skipping destination deletions")
	}
}

func handleExtraObject(sendTask func(object.Object) bool, dstobj object.Object, config *Config, checkpointMgr *CheckpointManager) bool {
	if checkpointMgr.isCheckpointKey(dstobj.Key()) {
		return false
	}
	if config.Limit == 0 {
		return true
	}
	if !config.DeleteDst || skipDeleteDst.Load() || !config.Dirs && dstobj.IsDir() {
		logger.Debug("Ignore extra object", dstobj.Key())
		extra.Increment()
		extraBytes.IncrInt64(dstobj.Size())
		return false
	}
	incrTotal(1)
	if dstobj.IsDir() {
		dstDelayDelMu.Lock()
		dstDelayDel = append(dstDelayDel, dstobj.Key())
		dstDelayDelMu.Unlock()
	} else if !sendTask(withSize(dstobj, markDeleteDst)) {
		return true
	}
	if config.Limit > 0 {
		config.Limit--
	}
	return config.Limit == 0
}

func startSingleProducer(ctx context.Context, tasks chan<- object.Object, src, dst object.ObjectStorage, prefix string, config *Config, checkpointMgr *CheckpointManager) error {
	checkpointMgr.RegisterChildPrefix(prefix, 0)
	start, end := config.Start, config.End
	logger.Debugf("maxResults: %d, defaultPartSize: %d, maxBlock: %d", maxResults, defaultPartSize, maxBlock)

	startAfter := start
	includeStart := true
	if lastKey := checkpointMgr.GetLastListedKey(prefix); lastKey != "" {
		startAfter = lastKey
		includeStart = false
	}

	listCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	srcCtx := listCtx
	if config.DeleteDst {
		srcCtx = object.WithOnPermissionError(listCtx, markSkipDeleteDst)
	}
	srckeys, err := listAll(srcCtx, src, prefix, startAfter, end, !config.Links, includeStart, config.ExternalSortDir)
	if err != nil {
		if errors.Is(err, os.ErrPermission) {
			logger.Warnf("skip %s%s: %s", src, prefix, err)
			if config.DeleteDst {
				markSkipDeleteDst()
			}
			if checkpointMgr != nil {
				checkpointMgr.MarkListDone(prefix)
			}
			return nil
		}
		return fmt.Errorf("list %s: %s", src, err)
	}

	var dstkeys <-chan object.Object
	if config.ForceUpdate && !config.DeleteDst {
		t := make(chan object.Object)
		close(t)
		dstkeys = t
	} else {
		dstkeys, err = listAll(listCtx, dst, prefix, startAfter, end, !config.Links, includeStart, config.ExternalSortDir)
		if err != nil {
			return fmt.Errorf("list %s: %s", dst, err)
		}
	}
	return produce(ctx, tasks, srckeys, dstkeys, config, checkpointMgr, prefix)
}

var errListFailed = fmt.Errorf("listing failed, stop syncing, waiting for pending ones")

// nextObj reads the next object from a listing channel.
// It returns (nil, nil) only on clean EOF; cancellation or a nil sentinel returns a non-nil error.
func nextObj(ctx context.Context, ch <-chan object.Object) (object.Object, error) {
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case o, ok := <-ch:
		if !ok {
			return nil, ctx.Err()
		}
		if o == nil {
			return nil, errListFailed
		}
		return o, nil
	}
}

func produce(ctx context.Context, tasks chan<- object.Object, srckeys, dstkeys <-chan object.Object, config *Config, checkpointMgr *CheckpointManager, prefix string) (retErr error) {
	srckeys = filter(ctx, srckeys, config.rules, config)
	dstkeys = filter(ctx, dstkeys, config.rules, config)
	var dstobj object.Object
	var (
		skip, skipBytes int64
		lastUpdate      time.Time
	)
	flushProgress := func() {
		skipped.IncrInt64(skip)
		skippedBytes.IncrInt64(skipBytes)
		incrHandled(int(skip))
		skip, skipBytes = 0, 0
	}
	defer flushProgress()

	defer func() {
		if checkpointMgr != nil && retErr == nil {
			checkpointMgr.MarkListDone(prefix)
		}
	}()

	skipIt := func(obj object.Object) {
		if checkpointMgr != nil {
			checkpointMgr.UpdateLastListedKey(prefix, obj)
		}
		skip++
		skipBytes += obj.Size()
		if skip > 100 || time.Since(lastUpdate) > time.Millisecond*100 {
			lastUpdate = time.Now()
			flushProgress()
		}
	}

	sendTask := func(obj object.Object) bool {
		if checkpointMgr != nil {
			checkpointMgr.AddPendingKey(prefix, obj)
		}
		select {
		case tasks <- obj:
			return true
		case <-ctx.Done():
			return false
		}
	}

	for {
		obj, err := nextObj(ctx, srckeys)
		if err != nil {
			return err
		}
		if obj == nil {
			break
		}

		if !config.Dirs && obj.IsDir() && (!config.Links || !obj.IsSymlink()) {
			if checkpointMgr != nil {
				checkpointMgr.UpdateLastListedKey(prefix, obj)
			}
			logger.Debug("Ignore directory ", obj.Key())
			continue
		}

		if dstobj != nil && obj.Key() > dstobj.Key() {
			if handleExtraObject(sendTask, dstobj, config, checkpointMgr) {
				return ctx.Err()
			}
			dstobj = nil
		}
		if dstobj == nil {
			for {
				dstobj, err = nextObj(ctx, dstkeys)
				if err != nil {
					return err
				}
				if dstobj == nil || obj.Key() <= dstobj.Key() {
					break
				}
				if handleExtraObject(sendTask, dstobj, config, checkpointMgr) {
					return ctx.Err()
				}
				dstobj = nil
			}
		}

		if config.Limit >= 0 {
			if config.Limit == 0 {
				return nil
			}
			config.Limit--
		}
		incrTotal(1)
		// FIXME: there is a race when source is modified during coping
		if dstobj == nil || obj.Key() < dstobj.Key() {
			if config.Existing {
				skipIt(obj)
				continue
			}
			if !sendTask(obj) {
				return ctx.Err()
			}
		} else { // obj.key == dstobj.key
			if config.IgnoreExisting {
				skipIt(obj)
				dstobj = nil
				continue
			}
			if config.ForceUpdate ||
				(config.Update && obj.Mtime().Unix() > dstobj.Mtime().Unix()) ||
				(!config.Update && obj.Size() != dstobj.Size()) {
				if !sendTask(obj) {
					return ctx.Err()
				}
			} else if config.Update && obj.Mtime().Unix() < dstobj.Mtime().Unix() {
				skipIt(obj)
			} else if config.CheckAll { // two objects are likely the same
				if !sendTask(withSize(obj, markChecksum)) {
					return ctx.Err()
				}
			} else if config.DeleteSrc {
				if obj.IsDir() {
					srcDelayDelMu.Lock()
					srcDelayDel = append(srcDelayDel, obj.Key())
					srcDelayDelMu.Unlock()
					if checkpointMgr != nil {
						checkpointMgr.UpdateLastListedKey(prefix, obj)
					}
				} else {
					if !sendTask(withSize(obj, markDeleteSrc)) {
						return ctx.Err()
					}
				}
			} else if config.Perms && needCopyPerms(obj, dstobj) {
				if !sendTask(withSize(obj, markCopyPerms)) {
					return ctx.Err()
				}
			} else {
				skipIt(obj)
			}
			dstobj = nil
		}
	}
	if config.DeleteDst {
		if dstobj != nil {
			if handleExtraObject(sendTask, dstobj, config, checkpointMgr) {
				return ctx.Err()
			}
		}
		for {
			var err error
			dstobj, err = nextObj(ctx, dstkeys)
			if err != nil {
				return err
			}
			if dstobj == nil {
				break
			}
			if handleExtraObject(sendTask, dstobj, config, checkpointMgr) {
				return ctx.Err()
			}
		}
	}
	return nil
}

// restorePrefixFromCheckpoint restores the pending keys of a prefix from checkpoint and restarts the producer if the listing of the prefix is not done.
// It returns true if the prefix is restored from checkpoint, otherwise false.
func restorePrefixFromCheckpoint(ctx context.Context, tasks chan<- object.Object, src, dst object.ObjectStorage, prefix string, config *Config, checkpointMgr *CheckpointManager) bool {
	objs, listDone, listDepth, found := checkpointMgr.RestorePrefix(prefix)
	if !found {
		return false
	}
	if objs == nil {
		// Already restored by another goroutine (dedup)
		return true
	}

	logger.Debugf("Restore prefix %q from checkpoint, restoreObjs: %d, listDone: %v", prefix, len(objs), listDone)
	var wg sync.WaitGroup
	for _, obj := range objs {
		incrTotal(1)
		select {
		case checkpointMgr.restoring <- struct{}{}:
		case <-ctx.Done():
		}
		if ctx.Err() != nil {
			break
		}
		wg.Go(func() {
			defer func() { <-checkpointMgr.restoring }()
			if !config.Dry {
				if err := checkRetrySource(ctx, src, obj, config); err != nil {
					if ctx.Err() == nil {
						settleUnrunTask(ctx, dst, obj.Key(), err, checkpointMgr)
					}
					return
				}
			}
			select {
			case tasks <- obj:
			case <-ctx.Done():
			}
		})
	}
	wg.Wait()
	if ctx.Err() != nil {
		return true
	}

	if !listDone {
		if err := startProducer(ctx, tasks, src, dst, prefix, listDepth, config, checkpointMgr); err != nil && ctx.Err() == nil {
			logger.Errorf("Failed to restart producer for prefix %s: %v", prefix, err)
			failed.Increment()
		}
	}
	return true
}

func produceFromList(ctx context.Context, tasks chan<- object.Object, src, dst object.ObjectStorage, config *Config, checkpointMgr *CheckpointManager) error {
	f, err := os.Open(config.FilesFrom)
	if err != nil {
		return fmt.Errorf("open %s: %s", config.FilesFrom, err)
	}
	defer f.Close()

	prefixs := make(chan string, config.Threads)
	var wg sync.WaitGroup
	wg.Add(config.Threads)
	for i := 0; i < config.Threads; i++ {
		go func() {
			defer wg.Done()
			for key := range prefixs {
				if ctx.Err() != nil {
					return
				}
				if !strings.HasSuffix(key, "/") {
					if err := produceSingleObject(ctx, tasks, src, dst, key, config, checkpointMgr); err == nil {
						listedPrefix.Increment()
						continue
					} else if errors.Is(err, errDirSuffix) {
						key += "/"
					} else if os.IsNotExist(err) {
						atomic.AddInt64(&ignoreFiles, 1)
						listedPrefix.Increment()
						continue
					} else if ctx.Err() != nil {
						return
					}
				}
				logger.Debugf("start listing prefix %s", key)
				if restorePrefixFromCheckpoint(ctx, tasks, src, dst, key, config, checkpointMgr) {
					listedPrefix.Increment()
					continue
				}
				err := startProducer(ctx, tasks, src, dst, key, config.ListDepth, config, checkpointMgr)
				if err != nil && ctx.Err() == nil {
					logger.Errorf("list prefix %s: %s", key, err)
					failed.Increment()
				}
				listedPrefix.Increment()
			}
		}()
	}

	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		if ctx.Err() != nil {
			break
		}
		key := scanner.Text()
		if key == "" {
			continue
		}
		trimKey := strings.TrimRightFunc(key, unicode.IsSpace)
		if trimKey != key {
			logger.Infof("found a prefix with a space character:%q", key)
		}
		select {
		case prefixs <- trimKey:
		case <-ctx.Done():
		}
	}
	close(prefixs)

	wg.Wait()
	listedPrefix.Done()
	return ctx.Err()
}

var errDirSuffix = errors.New("dir miss suffix '/'")
var ignoreFiles int64

func produceSingleObject(ctx context.Context, tasks chan<- object.Object, src, dst object.ObjectStorage, key string, config *Config, checkpointMgr *CheckpointManager) error {
	obj, err := src.Head(ctx, key)
	if err != nil {
		if config.Links && (errors.Is(err, utils.ErrExtlink) || errors.Is(err, syscall.ENOTSUP) || errors.Is(err, os.ErrNotExist)) {
			if sl, ok := object.As[object.SupportSymlink](src); ok {
				if target, e := sl.Readlink(key); e == nil {
					obj, err = object.NewSymlink(key, target), nil
				} else {
					err = fmt.Errorf("readlink %s from %s: %w", key, src, e)
				}
			}
		}
		if err != nil {
			logger.Warnf("head %s from %s: %s", key, src, err)
			return err
		}
	}
	if obj.IsDir() && (!config.Links || !obj.IsSymlink()) {
		// only `files-from` will hit this case
		if !strings.HasSuffix(key, "/") {
			return errDirSuffix
		}
		if !config.Dirs {
			return nil
		}
	}
	var srckeys = make(chan object.Object, 1)
	srckeys <- obj
	close(srckeys)
	if dobj, e := dst.Head(ctx, key); e == nil || os.IsNotExist(e) {
		var dstkeys = make(chan object.Object, 1)
		if dobj != nil {
			dstkeys <- dobj
		}
		close(dstkeys)
		logger.Debugf("produce single key %s", key)
		return produce(ctx, tasks, srckeys, dstkeys, config, checkpointMgr, key)
	} else {
		logger.Warnf("head %s from %s: %s", key, dst, e)
		err = e
	}
	return err
}

func restoreFromCheckpoint(ctx context.Context, tasks chan<- object.Object, src, dst object.ObjectStorage, config *Config, checkpointMgr *CheckpointManager) error {
	var wg sync.WaitGroup
	sem := make(chan struct{}, max(config.Threads, 1))
	prefixes := checkpointMgr.ListPrefixes()
	for _, prefix := range prefixes {
		select {
		case sem <- struct{}{}:
		case <-ctx.Done():
			wg.Wait()
			return ctx.Err()
		}
		wg.Add(1)
		go func(prefix string) {
			defer wg.Done()
			defer func() { <-sem }()
			restorePrefixFromCheckpoint(ctx, tasks, src, dst, prefix, config, checkpointMgr)
		}(prefix)
	}
	wg.Wait()
	return ctx.Err()
}

func startProducer(ctx context.Context, tasks chan<- object.Object, src, dst object.ObjectStorage, prefix string, listDepth int, config *Config, checkpointMgr *CheckpointManager) error {
	select {
	case config.concurrentList <- 1:
	case <-ctx.Done():
		return ctx.Err()
	}
	defer func() {
		<-config.concurrentList
	}()
	if config.Limit == 1 && len(config.rules) == 0 {
		if err := produceSingleObject(ctx, tasks, src, dst, prefix, config, checkpointMgr); err == nil || ctx.Err() != nil {
			return err
		}
	}
	if config.ListThreads <= 1 || listDepth <= 0 {
		return startSingleProducer(ctx, tasks, src, dst, prefix, config, checkpointMgr)
	}
	// register the prefix before listing, otherwise a checkpoint saved before its first pending key
	// only has the discovered child prefixes, and the rest of this prefix is skipped on resume
	checkpointMgr.RegisterChildPrefix(prefix, listDepth)

	commonPrefix := make(chan object.Object, 1000)
	startAfter := checkpointMgr.GetLastListedKey(prefix)

	var onChildPrefix func(string)
	if checkpointMgr != nil {
		onChildPrefix = func(key string) {
			if (len(config.rules) == 0 || matchLeveledPath(config.rules, key)) &&
				key >= config.Start &&
				(config.End == "" || key <= config.End) {
				checkpointMgr.RegisterChildPrefix(key, listDepth-1)
			}
		}
	}

	listCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	srckeys, err := listCommonPrefix(listCtx, src, prefix, commonPrefix, !config.Links, startAfter, onChildPrefix, config.ExternalSortDir)
	if err == utils.ErrNotSUP {
		return startSingleProducer(ctx, tasks, src, dst, prefix, config, checkpointMgr)
	} else if errors.Is(err, os.ErrPermission) {
		logger.Warnf("skip %s%s: %s", src, prefix, err)
		if config.DeleteDst {
			markSkipDeleteDst()
		}
		if checkpointMgr != nil {
			checkpointMgr.MarkListDone(prefix)
		}
		return nil
	} else if err != nil {
		return fmt.Errorf("list %s with delimiter: %s", src, err)
	}
	var dcp chan object.Object
	var dstOnChildPrefix func(string)
	if config.DeleteDst {
		dcp = commonPrefix // search common prefix in dst
		dstOnChildPrefix = onChildPrefix
	}
	var dstkeys <-chan object.Object
	if config.ForceUpdate && !config.DeleteDst {
		t := make(chan object.Object)
		close(t)
		dstkeys = t
	} else {
		dstkeys, err = listCommonPrefix(listCtx, dst, prefix, dcp, !config.Links, startAfter, dstOnChildPrefix, config.ExternalSortDir)
		if err != nil {
			cancel()
			for range srckeys {
			}
			if err == utils.ErrNotSUP {
				return startSingleProducer(ctx, tasks, src, dst, prefix, config, checkpointMgr)
			}
			return fmt.Errorf("list %s with delimiter: %s", dst, err)
		}
	}

	done := make(chan bool)
	go func() {
		defer close(done)
		var mu sync.Mutex
		processing := make(map[string]bool)
		var wg sync.WaitGroup
		defer wg.Wait()
		for c := range commonPrefix {
			if ctx.Err() != nil {
				continue
			}
			mu.Lock()
			if processing[c.Key()] {
				mu.Unlock()
				continue
			}
			processing[c.Key()] = true
			mu.Unlock()

			if len(config.rules) > 0 && !matchLeveledPath(config.rules, c.Key()) {
				logger.Infof("exclude prefix %s", c.Key())
				continue
			}
			if c.Key() < config.Start {
				logger.Infof("ignore prefix %s", c.Key())
				continue
			}
			if config.End != "" && c.Key() > config.End {
				logger.Infof("ignore prefix %s", c.Key())
				continue
			}
			wg.Add(1)
			go func(prefix string) {
				defer wg.Done()
				// In the produceFromList, only the top-level prefix from the file gets restored.
				// Child prefixes in the checkpoint must be restored here, otherwise their pending/failed keys are lost.
				if restorePrefixFromCheckpoint(ctx, tasks, src, dst, prefix, config, checkpointMgr) {
					return
				}
				err := startProducer(ctx, tasks, src, dst, prefix, listDepth-1, config, checkpointMgr)
				if err != nil && ctx.Err() == nil {
					logger.Errorf("list prefix %s: %s", prefix, err)
					failed.Increment()
				}
			}(c.Key())
		}
	}()

	// sync returned objects
	err = produce(ctx, tasks, srckeys, dstkeys, config, checkpointMgr, prefix)
	if err != nil {
		cancel()
		for range srckeys {
		}
	}
	// consume all the keys from dst
	for range dstkeys {
	}
	close(commonPrefix)

	<-config.concurrentList
	<-done
	config.concurrentList <- 1
	return err
}
