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

package object

import (
	"context"
	"errors"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/juicedata/juicefs/pkg/utils"
)

const maxResults = 10000

// ListAll lists all keys that starts at marker from object storage. The keys are
// in order unless ctx is marked by WithUnorderedList.
func ListAll(ctx context.Context, store ObjectStorage, prefix, marker string, followLink bool) (<-chan Object, error) {
	store = WithRetry(store)
	sort := !isUnorderedList(ctx)
	if ch, err := store.ListAll(ctx, prefix, marker, followLink); err == nil {
		return ch, nil
	} else if !errors.Is(err, notSupported) {
		return nil, err
	}

	startTime := time.Now()
	out := make(chan Object, maxResults)
	logger.Debugf("Listing objects from %s marker %q", store, marker)
	objs, hasMore, nextToken, err := store.List(ctx, prefix, marker, "", "", maxResults, followLink)
	if errors.Is(err, notSupported) {
		return ListAllWithDelimiter(ctx, store, prefix, marker, "", followLink)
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
		for {
			for _, obj := range objs {
				key := obj.Key()
				if sort && !first && key <= lastkey {
					logger.Errorf("The keys are out of order: marker %q, last %q current %q", marker, lastkey, key)
					out <- nil
					return
				}
				lastkey = key
				out <- obj
				first = false
			}
			if !hasMore {
				break
			}

			marker = lastkey
			startTime = time.Now()
			logger.Debugf("Continue listing objects from %s marker %q", store, marker)
			var nextToken2 string
			objs, hasMore, nextToken2, err = store.List(ctx, prefix, marker, nextToken, "", maxResults, followLink)
			if err != nil {
				logger.Errorf("Stop listing %s at marker %q: %s", store, marker, err)
				out <- nil
				return
			}
			nextToken = nextToken2
			logger.Debugf("Found %d object from %s in %s", len(objs), store, time.Since(startTime))
		}
	}()
	return out, nil
}

type listThread struct {
	sync.Mutex
	cond      *utils.Cond
	ready     bool
	err       error
	entries   []Object
	nextToken string
	hasMore   bool
}

func (l *listThread) reset() {
	l.err = nil
	l.entries = nil
	l.nextToken = ""
	l.hasMore = false
}

type onPermissionErrorKey struct{}

// WithOnPermissionError returns a context that invokes fn whenever
// ListAllWithDelimiter skips a subdirectory due to a permission error.
func WithOnPermissionError(ctx context.Context, fn func()) context.Context {
	return context.WithValue(ctx, onPermissionErrorKey{}, fn)
}

func onPermissionError(ctx context.Context) func() {
	fn, _ := ctx.Value(onPermissionErrorKey{}).(func())
	return fn
}

// dirContainsEnd reports whether end falls strictly inside directory e.
// An inclusive sync end of "dir/" is passed as "dir/\x00", which is inside
// that directory; every later sibling sorts after all of its keys.
func dirContainsEnd(parent, end string, e Object) bool {
	if e == nil || end == "" || !e.IsDir() {
		return false
	}
	key := e.Key()
	return key != parent && strings.HasSuffix(key, "/") && strings.HasPrefix(end, key) && len(end) > len(key)
}

func ListAllWithDelimiter(ctx context.Context, store ObjectStorage, prefix, start, end string, followLink bool) (<-chan Object, error) {
	marker := start
	if start != "" && strings.HasPrefix(start, prefix) {
		remaining := start[len(prefix):]
		if idx := strings.Index(remaining, "/"); idx >= 0 {
			marker = prefix + remaining[:idx]
		}
	}
	listPage := func(dir, marker, token string, limit int64) ([]Object, bool, string, error) {
		if err := ctx.Err(); err != nil {
			return nil, false, "", err
		}
		objs, more, next, err := store.List(ctx, dir, marker, token, "/", limit, followLink)
		if err == nil && more && token == next && (len(objs) == 0 || objs[len(objs)-1].Key() == marker) {
			err = errors.New("delimiter listing did not advance")
		}
		return objs, more, next, err
	}
	// A continuation can include the last entry of the previous page.
	dropMarker := func(entries []Object, marker string) []Object {
		if len(entries) > 0 && entries[0].Key() == marker {
			return entries[1:]
		}
		return entries
	}
	entries, more, token, err := listPage(prefix, marker, "", 1e9)
	if err != nil {
		if !errors.Is(err, os.ErrPermission) {
			logger.Errorf("list %s: %s", prefix, err)
		}
		return nil, err
	}

	onPermErr := onPermissionError(ctx)
	listed := make(chan Object, 10240)
	var walk func(string, []Object) error
	walk = func(prefix string, entries []Object) error {
		// A directory may be in range even when its smallest possible child is not.
		shouldDescend := func(e Object) bool {
			return e.IsDir() && e.Key() != prefix && (end == "" || e.Key()+"\x00" < end)
		}
		var concurrent = 10
		var err error
		var stopped atomic.Bool
		defer stopped.Store(true)
		threads := make([]listThread, concurrent)
		for c := 0; c < concurrent; c++ {
			t := &threads[c]
			t.cond = utils.NewCond(t)
			go func(c int) {
				for i := c; i < len(entries); i += concurrent {
					if stopped.Load() || ctx.Err() != nil {
						return
					}
					key := entries[i].Key()
					if end != "" && key >= end {
						break
					}
					if key < start && !strings.HasPrefix(start, key) {
						continue
					}
					if !shouldDescend(entries[i]) {
						continue
					}
					t.entries, t.hasMore, t.nextToken, t.err = listPage(key, key, "", 1000) // exclude itself
					t.Lock()
					t.ready = true
					t.cond.Signal()
					for t.ready {
						t.cond.WaitWithTimeout(time.Second)
						if stopped.Load() {
							t.Unlock()
							return
						}
					}
					t.Unlock()
				}
			}(c)
		}

		for i, e := range entries {
			key := e.Key()
			if end != "" && key >= end {
				return nil
			}
			if key >= start {
				select {
				case listed <- e:
				case <-ctx.Done():
					return ctx.Err()
				}
			} else if !strings.HasPrefix(start, key) {
				continue
			}
			if !shouldDescend(e) {
				continue
			}

			t := &threads[i%concurrent]
			t.Lock()
			for !t.ready {
				if ctx.Err() != nil {
					t.Unlock()
					return ctx.Err()
				}
				t.cond.WaitWithTimeout(time.Millisecond * 10)
			}
			if t.err != nil {
				if errors.Is(t.err, os.ErrPermission) {
					logger.Warnf("skip %s: %s", key, t.err)
					if onPermErr != nil {
						onPermErr()
					}
					t.ready = false
					t.cond.Signal()
					t.reset()
					t.Unlock()
					continue
				}
				err = t.err
				t.Unlock()
				if ctx.Err() == nil {
					logger.Errorf("list %s: %s", key, err)
				}
				return err
			}
			for t.hasMore {
				var more []Object
				startAfter := key
				var last Object
				if len(t.entries) > 0 {
					last = t.entries[len(t.entries)-1]
					startAfter = last.Key()
				}
				// The last directory on this page already covers end, so the
				// next sibling page is past the range and must not be fetched.
				if end != "" && startAfter >= end || dirContainsEnd(key, end, last) {
					break
				}
				more, t.hasMore, t.nextToken, t.err = listPage(key, startAfter, t.nextToken, 1e9)
				if t.err != nil {
					err = t.err
					t.Unlock()
					if ctx.Err() == nil {
						logger.Errorf("list %s: %s", key, err)
					}
					return err
				}
				t.entries = append(t.entries, dropMarker(more, startAfter)...)
			}
			t.ready = false
			t.cond.Signal()
			children := t.entries
			// An inclusive backend can repeat the directory already emitted above.
			for len(children) > 0 && children[0].Key() == key {
				children = children[1:]
			}
			t.reset()
			t.Unlock()

			err = walk(key, children)
			if err != nil {
				return err
			}
		}
		return nil
	}

	go func() {
		defer close(listed)
		var last Object
		for err == nil {
			if err = walk(prefix, entries); err != nil {
				break
			}
			if len(entries) > 0 {
				last = entries[len(entries)-1]
				marker = last.Key()
			}
			if !more || ctx.Err() != nil || end != "" && marker >= end || dirContainsEnd(prefix, end, last) {
				return
			}
			entries, more, token, err = listPage(prefix, marker, token, 1e9)
			if last != nil {
				entries = dropMarker(entries, marker)
			}
		}
		select {
		case listed <- nil:
		case <-ctx.Done():
		}
	}()
	return listed, nil
}

// genNextKey returns the exclusive upper bound of a prefix, or "" if unbounded.
func genNextKey(prefix string) string {
	end := []byte(prefix)
	for i := len(end) - 1; i >= 0; i-- {
		if end[i] != 0xff {
			end[i]++
			return string(end[:i+1])
		}
	}
	return ""
}

func generateListResult(objs []Object, limit int64) ([]Object, bool, string, error) {
	var nextMarker string
	if len(objs) > 0 {
		nextMarker = objs[len(objs)-1].Key()
	}
	return objs, len(objs) == int(limit), nextMarker, nil
}
