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
	"fmt"
	"math"
	"os"
	"strings"
	"syscall"
	"time"

	"github.com/juicedata/juicefs/pkg/object"
	"github.com/juicedata/juicefs/pkg/utils"
)

// Head may return the target's key (NFS) and still flag it as a link.
// A followed listing uses the link's key with the target's file metadata.
// Dangling links keep symlink mode; only a resolved target is normalized.
type followedFile struct {
	object.File
	key string
}

func (f *followedFile) Key() string { return f.key }

func (f *followedFile) IsSymlink() bool { return f.Mode()&os.ModeSymlink != 0 }

func listStalled(where string) error {
	return fmt.Errorf("listing %s did not advance", where)
}

// listStartLink reads the link's own metadata. List pages until the key
// appears; an empty page with a moving token is not proof that it is absent.
func listStartLink(ctx context.Context, store object.ObjectStorage, key string) (object.Object, error) {
	obj, err := findListedKey(ctx, store, key, key, "/", false, false)
	if errors.Is(err, utils.ErrNotSUP) {
		obj, err = findListedKey(ctx, store, key, key, "", false, false)
	}
	if err != nil {
		return nil, fmt.Errorf("list start link %q: %w", key, err)
	}
	if obj == nil || obj.Key() != key {
		return nil, fmt.Errorf("start link %q missing from listing", key)
	}
	return obj, nil
}

// Ordered probes need only the first key at or beyond the endpoint. An
// unordered probe must search every page until it finds the exact key.
func findListedKey(ctx context.Context, store object.ObjectStorage, prefix, key, delimiter string, follow, unordered bool) (object.Object, error) {
	var marker, token string
	limit := int64(1)
	if unordered {
		limit = maxResults
	}
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		objs, hasMore, next, err := store.List(ctx, prefix, marker, token, delimiter, limit, follow)
		if err != nil {
			return nil, err
		}
		for _, obj := range objs {
			if obj.Key() == key {
				return obj, nil
			}
			if !unordered && obj.Key() > key {
				return nil, os.ErrNotExist
			}
		}
		if !hasMore {
			return nil, os.ErrNotExist
		}
		last := marker
		if len(objs) > 0 {
			last = objs[len(objs)-1].Key()
		}
		if (next == "" || next == token) && last == marker {
			return nil, listStalled(key)
		}
		marker, token = last, next
	}
}

func parentPrefix(key string) string {
	trimmed := strings.TrimSuffix(key, "/")
	i := strings.LastIndex(trimmed, "/")
	if i < 0 {
		return ""
	}
	return trimmed[:i+1]
}

func listParentPage(ctx context.Context, store object.ObjectStorage, parent, marker, token string, follow bool) ([]object.Object, bool, string, error) {
	// Two names, not one. B2 starts at the marker inclusively and then drops
	// that name, so a single slot comes back empty and the ignored token
	// cannot move the probe forward.
	const limit int64 = 2
	objs, hasMore, next, err := store.List(ctx, parent, marker, token, "/", limit, follow)
	if errors.Is(err, utils.ErrNotSUP) {
		objs, hasMore, next, err = store.List(ctx, parent, marker, token, "", limit, follow)
	}
	return objs, hasMore, next, err
}

// findDirInParent locates a directory object whose own listing returns only
// children (WebDAV List("dir/") does not return "dir/").
func findDirInParent(ctx context.Context, store object.ObjectStorage, key string, follow bool) (object.Object, error) {
	parent := parentPrefix(key)
	marker := strings.TrimSuffix(key, "/")
	var token string
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		objs, hasMore, next, err := listParentPage(ctx, store, parent, marker, token, follow)
		if err != nil {
			return nil, err
		}
		if len(objs) > 0 {
			var last string
			for _, obj := range objs {
				got := obj.Key()
				if got == key {
					return obj, nil
				}
				if got > key {
					return nil, os.ErrNotExist
				}
				last = got
			}
			if !hasMore {
				return nil, os.ErrNotExist
			}
			if last <= marker && (next == "" || next == token) {
				return nil, listStalled(parent)
			}
			if last > marker {
				marker = last
			}
			if next != "" && next != token {
				token = next
			} else {
				token = ""
			}
			continue
		}
		if !hasMore {
			return nil, os.ErrNotExist
		}
		if next != "" && next != token {
			token = next
			continue
		}
		// The token did not move. Step just past an inclusive marker so the
		// next name is not filtered out of another one-entry page.
		if next != "" && marker != "" && strings.HasPrefix(next, marker) && next > marker {
			stepped := marker + "\x00"
			if stepped > marker && stepped <= key {
				marker = stepped
				token = ""
				continue
			}
			if next > key {
				return nil, os.ErrNotExist
			}
		}
		return nil, listStalled(parent)
	}
}

// listedStart finds key without assuming every backend returns it from List(key).
// Filesystem stores can stat the path directly. Delimiter listings that are unsupported
// fall back to a flat list before Head. A parent listing may synthesize a
// common prefix, so use it only when flat listing is unavailable.
func listedStart(ctx context.Context, store object.ObjectStorage, key string, followLink, unordered bool) (object.Object, error) {
	if lu, ok := object.As[object.KeyLookup](store); ok {
		obj, err := lu.Lookup(ctx, key, followLink)
		if err == nil || errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ENOTDIR) {
			return obj, err
		}
		if !errors.Is(err, utils.ErrNotSUP) && !errors.Is(err, os.ErrPermission) {
			return nil, err
		}
	}
	obj, err := findListedKey(ctx, store, key, key, "/", followLink, unordered)
	missingDir := errors.Is(err, os.ErrNotExist) && strings.HasSuffix(key, "/")
	if unordered && missingDir {
		// Avoid scanning an unordered subtree to confirm a missing marker.
		if exact, headErr := store.Head(ctx, key); headErr == nil || errors.Is(headErr, os.ErrNotExist) {
			return exact, headErr
		}
	}
	if missingDir || errors.Is(err, utils.ErrNotSUP) {
		obj, err = findListedKey(ctx, store, key, key, "", followLink, unordered)
	}
	if missingDir && errors.Is(err, utils.ErrNotSUP) {
		if unordered {
			return findListedKey(ctx, store, parentPrefix(key), key, "/", followLink, true)
		}
		return findDirInParent(ctx, store, key, followLink)
	}
	if errors.Is(err, utils.ErrNotSUP) || errors.Is(err, os.ErrPermission) {
		probeCtx, cancel := context.WithCancel(ctx)
		defer cancel()
		ch, streamErr := store.ListAll(probeCtx, key, "", followLink)
		if streamErr != nil {
			if errors.Is(streamErr, utils.ErrNotSUP) {
				return nil, err
			}
			return nil, streamErr
		}
		defer drain(ch)
		for {
			o, e := nextObj(probeCtx, ch)
			if e != nil {
				return nil, e
			}
			if o == nil {
				return nil, os.ErrNotExist
			}
			if o.Key() == key {
				return o, nil
			}
			if !unordered {
				return nil, os.ErrNotExist
			}
		}
	}
	return obj, err
}

// A slash enters a directory, including the final slash of a listing prefix.
// Probe components from the root so no probe itself crosses a directory link.
func blockedByLink(ctx context.Context, store object.ObjectStorage, key string, follow bool) (bool, error) {
	if follow || !strings.Contains(key, "/") {
		return false, nil
	}
	sl, ok := object.As[object.SupportSymlink](store)
	if !ok {
		return false, nil
	}
	for i := range key {
		if key[i] != '/' || i == 0 {
			continue
		}
		dir := key[:i]
		if _, err := sl.Readlink(dir); err == nil {
			return true, nil
		} else if errors.Is(err, syscall.EINVAL) {
			continue // ordinary directory on POSIX
		}
		// SFTP may return a generic failure for Readlink on a directory.
		o, err := store.Head(ctx, dir)
		if errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ENOTDIR) {
			return true, nil
		}
		if err != nil {
			return false, err
		}
		if o.IsSymlink() || !o.IsDir() {
			return true, nil
		}
	}
	return false, nil
}

func emptyListing() <-chan object.Object {
	ch := make(chan object.Object)
	close(ch)
	return ch
}

func startObject(ctx context.Context, store object.ObjectStorage, key string, followLink, unordered bool) (object.Object, error) {
	if blocked, err := blockedByLink(ctx, store, key, followLink); blocked || err != nil {
		return nil, err
	}
	dir := strings.HasSuffix(key, "/")
	if unordered {
		ctx = object.WithUnorderedList(ctx)
	}
	obj, err := listedStart(ctx, store, key, followLink, unordered)
	// Permission denied on List can still be a single visible key (Head),
	// while a list-only bucket is handled above when List succeeds.
	if errors.Is(err, utils.ErrNotSUP) || errors.Is(err, os.ErrPermission) {
		obj, err = store.Head(ctx, key)
		if dir && !followLink {
			if err == nil && obj.IsSymlink() {
				return nil, nil
			}
			// A trailing slash can force even Lstat to resolve the link.
			if sl, ok := object.As[object.SupportSymlink](store); ok {
				if _, e := sl.Readlink(strings.TrimSuffix(key, "/")); e == nil {
					return nil, nil
				}
			}
		} else if err != nil && !dir {
			// Listings retain unresolved links even when following links.
			if sl, ok := object.As[object.SupportSymlink](store); ok {
				if _, e := sl.Readlink(key); e == nil {
					return listStartLink(ctx, store, key)
				} else if errors.Is(err, os.ErrNotExist) {
					err = e
				}
			}
		}
		if errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ENOTDIR) {
			return nil, nil
		}
		if err != nil {
			return nil, fmt.Errorf("look up start key %q: %w", key, err)
		}
	} else if errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ENOTDIR) {
		if dir && !followLink {
			if sl, ok := object.As[object.SupportSymlink](store); ok {
				if _, e := sl.Readlink(strings.TrimSuffix(key, "/")); e == nil {
					return nil, nil
				}
			}
		}
		return nil, nil
	} else if err != nil {
		return nil, fmt.Errorf("look up start key %q: %w", key, err)
	}
	if obj == nil {
		return nil, nil
	}
	if dir && !followLink {
		if obj.IsSymlink() {
			return nil, nil
		}
		if sl, ok := object.As[object.SupportSymlink](store); ok {
			if _, e := sl.Readlink(strings.TrimSuffix(key, "/")); e == nil {
				return nil, nil
			}
		}
	} else if !followLink && obj.IsSymlink() {
		if obj.Key() == key {
			return obj, nil
		}
		return listStartLink(ctx, store, key)
	}
	if obj.IsDir() != dir {
		return nil, nil
	}
	if f, ok := obj.(object.File); ok {
		symlink := f.Mode()&os.ModeSymlink != 0
		if !dir && !f.Mode().IsRegular() && !f.IsSymlink() && !symlink {
			return nil, nil
		}
		// Keep a dangling link's own metadata. Rewrite only a resolved target
		// whose key or symlink flag came from the other end of the link.
		if symlink && f.Key() == key {
			return f, nil
		}
		if f.IsSymlink() || symlink || f.Key() != key {
			return &followedFile{f, key}, nil
		}
	}
	return obj, nil
}

var errStartLookup = errors.New("inclusive start lookup failed")

func listAll(ctx context.Context, store object.ObjectStorage, prefix, start, end string, followLink, includeStart bool, sortDir string) (<-chan object.Object, error) {
	if blocked, err := blockedByLink(ctx, store, prefix, followLink); blocked || err != nil {
		return emptyListing(), err
	}
	// A parallel walk can reach the end directory as a separate prefix.
	// Only the directory itself can match, even if the start is earlier.
	onlyPrefix := prefix != "" && prefix == end
	if onlyPrefix && start < prefix {
		start, includeStart = prefix, true
	}
	if sortDir != "" && !onlyPrefix {
		return listAllWithExternalSort(ctx, store, prefix, start, end, followLink, includeStart, sortDir)
	}
	startTime := time.Now()
	logger.Debugf("Iterating objects from %s with prefix %s start %q", store, prefix, start)

	out := make(chan object.Object, maxResults*10)

	// List excludes the marker, but the user-specified start is inclusive.
	if includeStart && start != "" && (end == "" || start <= end) && strings.HasPrefix(start, prefix) {
		obj, err := startObject(ctx, store, start, followLink, sortDir != "")
		if err != nil {
			return nil, fmt.Errorf("%w: %w", errStartLookup, err)
		}
		if obj != nil {
			logger.Debugf("Found start key: %s from %s in %s", start, store, time.Since(startTime))
			out <- obj
			includeStart = false
		}
	}
	if onlyPrefix {
		close(out)
		return out, nil
	}

	forward := func(ch <-chan object.Object) <-chan object.Object {
		go func() {
			defer close(out)
			for obj := range ch {
				// A delimiter walk can return the marker again when it descends
				// into a directory. It was either queued above or already synced.
				if obj != nil && !includeStart && start != "" && obj.Key() == start {
					continue
				}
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
		return out
	}
	if ch, err := store.ListAll(ctx, prefix, start, followLink); err == nil {
		return forward(ch), nil
	} else if !errors.Is(err, utils.ErrNotSUP) {
		return nil, err
	}

	marker := start
	logger.Debugf("Listing objects from %s marker %q", store, marker)

	objs, hasMore, nextToken, err := store.List(ctx, prefix, marker, "", "", maxResults, followLink)
	if errors.Is(err, utils.ErrNotSUP) {
		// The walk stops at an exclusive upper bound. The immediate
		// successor of a key in byte order includes only that key.
		stop := end
		if stop != "" {
			stop += "\x00"
		}
		ch, err := object.ListAllWithDelimiter(ctx, store, prefix, start, stop, followLink)
		if err != nil || start == "" || includeStart {
			return ch, err
		}
		return forward(ch), nil
	}
	if err != nil {
		logger.Errorf("Can't list %s: %s", store, err.Error())
		return nil, err
	}
	logger.Debugf("Found %d object from %s in %s", len(objs), store, time.Since(startTime))
	go func() {
		defer close(out)
		lastkey := ""
		var requestToken string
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
				// Flat listings and exclusive resumes can see the marker again
				// (GCS StartOffset is inclusive). Skip that copy, but keep it
				// as lastkey when it is the only object so the next page does
				// not restart.
				if !includeStart && start != "" && key == start {
					first = false
					continue
				}
				// logger.Debugf("key: %s", key)
				select {
				case out <- obj:
				case <-ctx.Done():
					break END
				}
				first = false
			}
			if !hasMore || ctx.Err() != nil || !first && end != "" && lastkey >= end {
				break
			}
			if len(objs) == 0 && (nextToken == "" || nextToken == requestToken) {
				logger.Errorf("Listing %s at marker %q did not advance", store, marker)
				select {
				case out <- nil:
				case <-ctx.Done():
				}
				break
			}

			// A filtered page can advance only the token. Keep its lower bound.
			marker = max(marker, lastkey)
			requestToken = nextToken
			startTime = time.Now()
			logger.Debugf("Continue listing objects from %s marker %q", store, marker)
			objs, hasMore, nextToken, err = store.List(ctx, prefix, marker, requestToken, "", maxResults, followLink)
			count := 0
			for err != nil && count < 3 && ctx.Err() == nil {
				logger.Warnf("Fail to list: %s, retry again", err.Error())
				// slow down
				time.Sleep(time.Millisecond * 100)

				objs, hasMore, nextToken, err = store.List(ctx, prefix, marker, requestToken, "", maxResults, followLink)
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
			if !first && len(objs) > 0 && objs[0].Key() == marker {
				objs = objs[1:]
			}
		}
	}()
	return out, nil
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

// A child prefix may contain the start key even when the directory
// itself sorts before it. Only emit the directory itself if it is in range.
func (c *Config) shouldList(prefix, startAfter string, o object.Object) bool {
	key := o.Key()
	return inListRange(key, startAfter, c.End, false) &&
		(key >= c.Start || o.IsDir() && key > prefix && strings.HasPrefix(c.Start, key))
}

func listPrefixPage(ctx context.Context, store object.ObjectStorage, prefix, marker, token string, limit int64, followLink bool) ([]object.Object, bool, string, error) {
	if err := ctx.Err(); err != nil {
		return nil, false, "", err
	}
	objs, more, next, err := store.List(ctx, prefix, marker, token, "/", limit, followLink)
	if err == nil && more && token == next && (len(objs) == 0 || objs[len(objs)-1].Key() == marker) {
		err = errors.New("delimiter listing did not advance")
	}
	return objs, more, next, err
}

func listCommonPrefix(ctx context.Context, store object.ObjectStorage, prefix string, cp chan object.Object, startAfter string, onChildPrefix func(string), config *Config) (<-chan object.Object, error) {
	if blocked, err := blockedByLink(ctx, store, prefix, !config.Links); blocked || err != nil {
		return emptyListing(), err
	}
	if config.ExternalSortDir != "" {
		return listCommonPrefixWithExternalSort(ctx, store, prefix, cp, startAfter, onChildPrefix, config)
	}
	var total []object.Object
	var token string
	marker := startAfter
	// Seek to the parent of a nested start without skipping that directory.
	if rest, ok := strings.CutPrefix(config.Start, prefix); ok {
		if name, _, nested := strings.Cut(rest, "/"); nested {
			marker = max(marker, prefix+name)
		}
	}
	limit := delimiterListLimit(store)
	for {
		objs, hasMore, nextToken, err := listPrefixPage(ctx, store, prefix, marker, token, limit, !config.Links)
		if err != nil {
			return nil, err
		}
		token = nextToken
		if len(objs) > 0 {
			for _, o := range objs {
				if config.shouldList(prefix, startAfter, o) {
					total = append(total, o)
				}
			}
			marker = objs[len(objs)-1].Key()
		}
		if !hasMore || (config.End != "" && marker >= config.End) {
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
