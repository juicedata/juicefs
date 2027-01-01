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
	"context"
	"errors"
	"math"
	"strings"
	"time"

	"github.com/juicedata/juicefs/pkg/object"
	"github.com/juicedata/juicefs/pkg/utils"
)

func listAll(ctx context.Context, store object.ObjectStorage, prefix, start, end string, followLink, includeStart bool, sortDir string) (<-chan object.Object, error) {
	if sortDir != "" {
		return listAllWithExternalSort(ctx, store, prefix, start, end, followLink, includeStart, sortDir)
	}
	startTime := time.Now()
	logger.Debugf("Iterating objects from %s with prefix %s start %q", store, prefix, start)

	out := make(chan object.Object, maxResults*10)

	emittedStart := false

	// As the result of object storage's List method doesn't include the marker key,
	// we try List the marker key separately.
	if includeStart && start != "" && strings.HasPrefix(start, prefix) {
		if obj, err := store.Head(ctx, start); err == nil && inListRange(obj.Key(), start, end, true) {
			walkAsDir := obj.IsDir() && (!obj.IsSymlink() || followLink)
			if !walkAsDir || strings.HasSuffix(obj.Key(), "/") {
				logger.Debugf("Found start key: %s from %s in %s", start, store, time.Since(startTime))
				out <- obj
				emittedStart = true
			}
		}
	}

	if ch, err := store.ListAll(ctx, prefix, start, followLink); err == nil {
		go func() {
			defer close(out)
			for obj := range ch {
				if obj != nil && end != "" && obj.Key() > end {
					break
				}
				select {
				case out <- obj:
				case <-ctx.Done():
					return
				}
			}
		}()
		return out, nil
	} else if !errors.Is(err, utils.ErrNotSUP) {
		return nil, err
	}

	marker := start
	logger.Debugf("Listing objects from %s marker %q", store, marker)

	objs, hasMore, nextToken, err := store.List(ctx, prefix, marker, "", "", maxResults, followLink)
	if errors.Is(err, utils.ErrNotSUP) {
		exclusiveEnd := end
		if end != "" {
			exclusiveEnd += "\x00"
		}
		walk, err := object.ListAllWithDelimiter(ctx, store, prefix, start, exclusiveEnd, followLink)
		if err != nil {
			return nil, err
		}
		go forwardListRange(ctx, walk, out, start, end, includeStart && !emittedStart)
		return out, nil
	}
	if err != nil {
		logger.Errorf("Can't list %s: %s", store, err.Error())
		return nil, err
	}
	logger.Debugf("Found %d object from %s in %s", len(objs), store, time.Since(startTime))
	go func() {
		defer close(out)
		lastkey := ""
		first := true
	END:
		for {
			for _, obj := range objs {
				key := obj.Key()
				if !first && key <= lastkey {
					logger.Errorf("The keys are out of order: marker %q, last %q current %q, try --external-sort-dir to sort them", marker, lastkey, key)
					select {
					case out <- nil:
					case <-ctx.Done():
					}
					break END
				}
				if end != "" && key > end {
					break END
				}
				lastkey = key
				// logger.Debugf("key: %s", key)
				select {
				case out <- obj:
				case <-ctx.Done():
					break END
				}
				first = false
			}
			if !hasMore || ctx.Err() != nil {
				break
			}

			marker = lastkey
			startTime = time.Now()
			logger.Debugf("Continue listing objects from %s marker %q", store, marker)
			var nextToken2 string
			objs, hasMore, nextToken2, err = store.List(ctx, prefix, marker, nextToken, "", maxResults, followLink)
			count := 0
			for err != nil && count < 3 && ctx.Err() == nil {
				logger.Warnf("Fail to list: %s, retry again", err.Error())
				// slow down
				time.Sleep(time.Millisecond * 100)

				objs, hasMore, nextToken2, err = store.List(ctx, prefix, marker, nextToken, "", maxResults, followLink)
				count++
			}
			logger.Debugf("Found %d object from %s in %s", len(objs), store, time.Since(startTime))
			if err != nil {
				if ctx.Err() != nil {
					break
				}
				// Telling that the listing has failed
				select {
				case out <- nil:
				case <-ctx.Done():
				}
				logger.Errorf("Fail to list after %s: %s", marker, err.Error())
				break
			}
			nextToken = nextToken2
			if len(objs) > 0 && objs[0].Key() == marker {
				// workaround from a object store that is not compatible to S3.
				objs = objs[1:]
			}
		}
	}()
	return out, nil
}

func forwardListRange(ctx context.Context, keys <-chan object.Object, out chan<- object.Object, start, end string, includeStart bool) {
	defer close(out)
	for obj := range keys {
		if obj != nil && !inListRange(obj.Key(), start, end, includeStart) {
			continue
		}
		select {
		case out <- obj:
		case <-ctx.Done():
			for range keys {
			}
			return
		}
	}
}

// ListAll on all the keys that starts at marker from object storage.
func ListAll(store object.ObjectStorage, prefix, start, end string, followLink bool) (<-chan object.Object, error) {
	return listAll(ctx, store, prefix, start, end, followLink, true, "")
}

// delimiterListLimit returns the page size to list a level of store with delimiter.
func delimiterListLimit(store object.ObjectStorage) int64 {
	if strings.HasPrefix(store.String(), "file://") || strings.HasPrefix(store.String(), "nfs://") ||
		strings.HasPrefix(store.String(), "gluster://") || strings.HasPrefix(store.String(), "jfs://") ||
		strings.HasPrefix(store.String(), "hdfs://") || strings.HasPrefix(store.String(), "webdav://") {
		return math.MaxInt64
	}
	return maxResults
}

func listCommonPrefix(ctx context.Context, store object.ObjectStorage, prefix string, cp chan object.Object, followLink bool, startAfter string, onChildPrefix func(string), sortDir string) (<-chan object.Object, error) {
	if sortDir != "" {
		return listCommonPrefixWithExternalSort(ctx, store, prefix, cp, followLink, startAfter, onChildPrefix, sortDir)
	}
	var total []object.Object
	var objs []object.Object
	var err error
	var nextToken string
	marker := startAfter
	var hasMore bool
	thisListMaxResults := delimiterListLimit(store)
	for {
		objs, hasMore, nextToken, err = store.List(ctx, prefix, marker, nextToken, "/", thisListMaxResults, followLink)
		if err != nil {
			return nil, err
		}
		if len(objs) > 0 {
			total = append(total, objs...)
			marker = objs[len(objs)-1].Key()
		}
		if !hasMore {
			break
		}
	}
	srckeys := make(chan object.Object, 1000)
	go func() {
		defer close(srckeys)
		for _, o := range total {
			if o.IsDir() && o.Key() > prefix {
				if cp != nil {
					if onChildPrefix != nil {
						onChildPrefix(o.Key())
					}
					select {
					case cp <- o:
					case <-ctx.Done():
						return
					}
				}
			} else {
				select {
				case srckeys <- o:
				case <-ctx.Done():
					return
				}
			}
		}
	}()
	return srckeys, nil
}
