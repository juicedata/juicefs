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

func ListAllWithDelimiter(ctx context.Context, store ObjectStorage, prefix, start, end string, followLink bool) (<-chan Object, error) {
	marker := start
	if start != "" && strings.HasPrefix(start, prefix) {
		remaining := start[len(prefix):]
		if idx := strings.Index(remaining, "/"); idx >= 0 {
			marker = prefix + remaining[:idx]
		}
	}
	entries, _, _, err := store.List(ctx, prefix, marker, "", "/", 1e9, followLink)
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
					if stopped.Load() {
						return
					}
					key := entries[i].Key()
					if end != "" && key >= end {
						break
					}
					if key < start && !strings.HasPrefix(start, key) {
						continue
					}
					if !entries[i].IsDir() || key == prefix {
						continue
					}
					t.entries, t.hasMore, t.nextToken, t.err = store.List(ctx, key, key, t.nextToken, "/", 1000, followLink) // exclude itself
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
				listed <- e
			} else if !strings.HasPrefix(start, key) {
				continue
			}
			if !e.IsDir() || key == prefix {
				continue
			}

			t := &threads[i%concurrent]
			t.Lock()
			for !t.ready {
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
				startAfter := t.entries[len(t.entries)-1].Key()
				more, t.hasMore, t.nextToken, t.err = store.List(ctx, key, startAfter, t.nextToken, "/", 1e9, followLink)
				if t.err != nil {
					err = t.err
					t.Unlock()
					if ctx.Err() == nil {
						logger.Errorf("list %s: %s", key, err)
					}
					return err
				}
				t.entries = append(t.entries, more...)
			}
			t.ready = false
			t.cond.Signal()
			children := t.entries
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
		err := walk(prefix, entries)
		if err != nil {
			listed <- nil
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
