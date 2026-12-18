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
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/juicedata/juicefs/pkg/chunk"

	"github.com/juicedata/juicefs/pkg/meta"
)

type _file struct {
	ino    Ino
	size   uint64
	ranges []ByteRange // optional byte ranges for range-based warmup
}

type ByteRange struct {
	Start uint64
	End   uint64
}

// targetRe matches "path [start-end;...]"
var targetRe = regexp.MustCompile(`^(.*\S)\s+\[([0-9]+-[0-9]+(?:;[0-9]+-[0-9]+)*)\]$`)

// SplitTarget splits a warmup target into its path and byte ranges.
func SplitTarget(target string) (path, spec string, ranges []ByteRange, err error) {
	m := targetRe.FindStringSubmatch(target)
	if m == nil {
		return target, "", nil, nil
	}
	if ranges, err = parseRanges(m[2]); err != nil {
		return "", "", nil, err
	}
	return m[1], m[2], ranges, nil
}

// JoinTarget builds a warmup target from a path and an optional range spec.
func JoinTarget(path, spec string) string {
	if spec == "" {
		return path
	}
	return path + " [" + spec + "]"
}

type CacheAction uint8

func (act CacheAction) String() string {
	switch act {
	case WarmupCache:
		return "warmup cache"
	case EvictCache:
		return "evict cache"
	case CheckCache:
		return "check cache"
	}
	return "unknown operation"
}

const (
	WarmupCache CacheAction = iota
	EvictCache
	CheckCache = 2
)

type CacheFiller struct {
	conf  *Config
	meta  meta.Meta
	store chunk.ChunkStore
}

func NewCacheFiller(conf *Config, meta meta.Meta, store chunk.ChunkStore) *CacheFiller {
	return &CacheFiller{
		conf:  conf,
		meta:  meta,
		store: store,
	}
}

type token struct{}

func (c *CacheFiller) cacheFile(ctx meta.Context, action CacheAction, resp *CacheResponse, concurrent chan token, wg *sync.WaitGroup, f _file) {
	concurrent <- token{}
	wg.Add(1)
	go func() {
		defer func() {
			<-concurrent
			wg.Done()
		}()

		if f.ino == 0 {
			logger.Warnf("%s got inode 0", action)
			return
		}

		var handler sliceHandler
		switch action {
		case WarmupCache:
			handler = func(s meta.Slice, parts []chunk.Range) error {
				return c.store.FillCache(s.Id, s.Size, parts)
			}

			if c.conf.Meta.OpenCache > 0 {
				if err := c.meta.Open(ctx, f.ino, syscall.O_RDONLY, &meta.Attr{}); err != 0 {
					logger.Errorf("Inode %d could be opened: %s", f.ino, err)
				}
				_ = c.meta.Close(ctx, f.ino)
			}
		case EvictCache:
			handler = func(s meta.Slice, parts []chunk.Range) error {
				return c.store.EvictCache(s.Id, s.Size, parts)
			}
		case CheckCache:
			blockHandler := func(exists bool, loc string, size int) {
				if exists {
					resp.Lock()
					resp.Locations[loc] += uint64(size)
					resp.Unlock()
				} else {
					atomic.AddUint64(&resp.MissBytes, uint64(size))
				}
			}
			handler = func(s meta.Slice, parts []chunk.Range) error {
				return c.store.CheckCache(s.Id, s.Size, parts, blockHandler)
			}
		}

		iter := newSliceIterator(ctx, c.meta, f.ino, f.size, resp, f.ranges)
		err := iter.Iterate(handler, concurrent)
		if err != nil {
			logger.Errorf("%s error : %s", action, err)
		}

		atomic.AddUint64(&resp.FileCount, 1)
	}()
}

func (c *CacheFiller) Cache(ctx meta.Context, action CacheAction, paths []string, threads int, resp *CacheResponse) {
	if resp == nil {
		resp = &CacheResponse{Locations: make(map[string]uint64)}
	}
	start := time.Now()
	todo := make(chan _file, 20*threads)

	concurrent := make(chan token, threads)
	wg := sync.WaitGroup{}
	wg.Add(1)
	go func() {
		defer wg.Done()
		for f := range todo {
			if ctx.Canceled() {
				return
			}
			c.cacheFile(ctx, action, resp, concurrent, &wg, f)
		}
	}()

	var inode Ino
	var attr = &Attr{}
	for _, p := range paths {
		pathOnly, _, ranges, err := SplitTarget(p)
		if err != nil {
			logger.Warnf("Skipped %q: %s", p, err)
			continue
		}
		if st := c.resolve(ctx, pathOnly, &inode, attr); st != 0 {
			logger.Warnf("Failed to resolve path %s: %s", pathOnly, st)
			continue
		}
		logger.Debugf("path %s", pathOnly)
		if attr.Typ == meta.TypeDirectory {
			c.walkDir(ctx, inode, todo)
		} else if attr.Typ == meta.TypeFile {
			_ = sendFile(ctx, todo, _file{inode, attr.Length, ranges})
		}
		if ctx.Canceled() {
			break
		}
	}
	close(todo)
	wg.Wait()

	if ctx.Canceled() {
		logger.Infof("%s cancelled", action)
	}
	logger.Infof("%s %d paths in %s", action, len(paths), time.Since(start))
}

func sendFile(ctx meta.Context, todo chan _file, f _file) error {
	select {
	case todo <- f:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func parseRanges(spec string) ([]ByteRange, error) {
	var ranges []ByteRange
	for _, part := range strings.Split(spec, ";") {
		sep := strings.IndexByte(part, '-')
		if sep < 0 {
			return nil, fmt.Errorf("invalid range %q", part)
		}
		start, err := strconv.ParseUint(part[:sep], 10, 64)
		if err != nil {
			return nil, fmt.Errorf("invalid range %q: %w", part, err)
		}
		end, err := strconv.ParseUint(part[sep+1:], 10, 64)
		if err != nil {
			return nil, fmt.Errorf("invalid range %q: %w", part, err)
		}
		if end <= start {
			return nil, fmt.Errorf("invalid range %q: end must be greater than start", part)
		}
		ranges = append(ranges, ByteRange{Start: start, End: end})
	}
	sort.Slice(ranges, func(i, j int) bool { return ranges[i].Start < ranges[j].Start })
	merged := ranges[:0]
	for _, r := range ranges {
		if n := len(merged); n > 0 && r.Start <= merged[n-1].End {
			if r.End > merged[n-1].End {
				merged[n-1].End = r.End
			}
			continue
		}
		merged = append(merged, r)
	}
	return merged, nil
}

// maxSymlinkFollow is the number of symlinks followed while resolving a path, same as Linux.
const maxSymlinkFollow = 40

func (c *CacheFiller) resolve(ctx meta.Context, p string, inode *Ino, attr *Attr) syscall.Errno {
	var inodePrefix = "inode:"
	if strings.HasPrefix(p, inodePrefix) {
		i, err := strconv.ParseUint(p[len(inodePrefix):], 10, 64)
		if err == nil {
			*inode = meta.Ino(i)
			if !c.meta.IsUnderRoot(ctx, *inode) {
				return syscall.ENOENT
			}
			return c.meta.GetAttr(ctx, *inode, attr)
		}
	}
	p = strings.Trim(p, "/")
	err := c.meta.Resolve(ctx, 1, p, inode, attr, false)
	// Resolve doesn't follow a symlink in the last component (the Redis script returns
	// the symlink itself), so walk the path below to follow it.
	if err != syscall.ENOTSUP && (err != 0 || attr.Typ != meta.TypeSymlink) {
		return err
	}

	// Fallback to the default implementation that calls `meta.Lookup` for each directory along the path.
	// It might be slower for deep directories, but it works for every meta that implements `Lookup`.
	// A symlink target is resolved from the directory holding the link, like the kernel does.
	parent := Ino(1)
	names := strings.Split(p, "/")
	symlinks := 0
	for walked := false; len(names) > 0; {
		name := names[0]
		names = names[1:]
		if len(name) == 0 {
			continue
		}
		if parent == meta.RootInode && len(names) == 0 && IsSpecialName(name) {
			*inode, attr = GetInternalNodeByName(name)
			parent = *inode
			break
		}
		if walked {
			// Walking through a directory only needs search permission, like the
			// kernel. Readdir checks read permission when a directory is listed.
			if err = c.meta.Access(ctx, parent, MODE_MASK_X, attr); err != 0 {
				return err
			}
		}
		walked = true
		if err = c.meta.Lookup(ctx, parent, name, inode, attr, false); err != 0 {
			return err
		}
		if attr.Typ == meta.TypeSymlink {
			if symlinks++; symlinks > maxSymlinkFollow {
				return syscall.ELOOP
			}
			var buf []byte
			if err = c.meta.ReadLink(ctx, *inode, &buf); err != 0 {
				return err
			}
			target := string(buf)
			if strings.HasPrefix(target, "/") || strings.Contains(target, "://") {
				return syscall.ENOTSUP
			}
			names = append(strings.Split(target, "/"), names...)
			// attr holds the link now, so make Access reload the parent's attributes.
			attr.Full = false
			continue
		}
		parent = *inode
	}
	if parent == meta.RootInode {
		*inode = parent
		if err = c.meta.GetAttr(ctx, *inode, attr); err != 0 {
			return err
		}
	}
	return 0
}

func (c *CacheFiller) walkDir(ctx meta.Context, inode Ino, todo chan _file) {
	pending := make([]Ino, 1)
	pending[0] = inode
	for len(pending) > 0 {
		l := len(pending)
		l--
		inode = pending[l]
		pending = pending[:l]
		var entries []*meta.Entry
		r := c.meta.Readdir(ctx, inode, 1, &entries)
		if r == 0 {
			for _, f := range entries {
				name := string(f.Name)
				if name == "." || name == ".." {
					continue
				}
				if f.Attr.Typ == meta.TypeDirectory {
					pending = append(pending, f.Inode)
				} else if f.Attr.Typ != meta.TypeSymlink {
					_ = sendFile(ctx, todo, _file{f.Inode, f.Attr.Length, nil})
				}
				if ctx.Canceled() {
					return
				}
			}
		} else {
			logger.Warnf("readdir %d: %s", inode, r)
		}
	}
}

type sliceIterator struct {
	ctx      meta.Context
	mClient  meta.Meta
	ino      Ino
	chunkCnt uint32
	stat     *CacheResponse

	err            error
	nextChunkIndex uint32
	nextSliceIndex uint64
	sliceOffset    uint64 // offset within chunk
	slices         []meta.Slice
	ranges         []ByteRange // optional byte ranges for filtering
}

type sliceHandler func(s meta.Slice, parts []chunk.Range) error

func (iter *sliceIterator) overlapsRange(start, end uint64) bool {
	if len(iter.ranges) == 0 {
		return true // no ranges specified → warmup everything
	}
	for _, r := range iter.ranges {
		if start < r.End && end > r.Start {
			return true
		}
	}
	return false
}

func (iter *sliceIterator) hasNext() bool {
	if iter.err != nil {
		logger.Error(iter.err)
		iter.err = nil
	}

	if iter.ctx.Canceled() {
		iter.err = iter.ctx.Err()
		return false
	}

	for iter.nextSliceIndex >= uint64(len(iter.slices)) {
		// Skip chunks that don't overlap any range.
		for iter.nextChunkIndex < iter.chunkCnt &&
			!iter.overlapsRange(uint64(iter.nextChunkIndex)*meta.ChunkSize, uint64(iter.nextChunkIndex+1)*meta.ChunkSize) {
			iter.nextChunkIndex++
		}
		if iter.nextChunkIndex >= iter.chunkCnt {
			return false
		}

		iter.slices = nil
		iter.nextSliceIndex = 0
		iter.sliceOffset = 0
		if st := iter.mClient.Read(iter.ctx, iter.ino, iter.nextChunkIndex, &iter.slices); st != 0 {
			iter.err = fmt.Errorf("get slices of inode %d index %d error: %d", iter.ino, iter.nextChunkIndex, st)
			logger.Error(iter.err)
			return false
		}
		iter.nextChunkIndex++
	}

	return true
}

// next returns the next slice of the current chunk together with the parts of
// its object that must be processed.
func (iter *sliceIterator) next() (meta.Slice, []chunk.Range) {
	s := iter.slices[iter.nextSliceIndex]
	iter.nextSliceIndex++
	sliceStart := uint64(iter.nextChunkIndex-1)*meta.ChunkSize + iter.sliceOffset
	iter.sliceOffset += uint64(s.Len)
	if s.Id == 0 || s.Len == 0 {
		return s, nil
	}
	if len(iter.ranges) == 0 {
		return s, []chunk.Range{{Off: s.Off, Len: s.Len}}
	}

	var parts []chunk.Range
	for _, r := range iter.ranges {
		start := max(r.Start, sliceStart)
		end := min(r.End, sliceStart+uint64(s.Len))
		if start < end {
			parts = append(parts, chunk.Range{
				Off: s.Off + uint32(start-sliceStart),
				Len: uint32(end - start),
			})
		}
	}
	return s, parts
}

func (iter *sliceIterator) Iterate(handler sliceHandler, concurrent chan token) error {
	if handler == nil {
		return fmt.Errorf("handler not set")
	}
	var wg sync.WaitGroup
	for iter.hasNext() {
		s, parts := iter.next()
		if len(parts) == 0 {
			continue
		}
		var bytes uint64
		for _, p := range parts {
			bytes += uint64(p.Len)
		}
		atomic.AddUint64(&iter.stat.SliceCount, 1)
		atomic.AddUint64(&iter.stat.TotalBytes, bytes)

		select {
		case concurrent <- token{}:
			wg.Add(1)
			go func() {
				defer func() {
					<-concurrent
					wg.Done()
				}()
				if err := handler(s, parts); err != nil {
					iter.err = fmt.Errorf("inode %d slice %d : %w", iter.ino, s.Id, err)
				}
			}()
		default:
			if err := handler(s, parts); err != nil {
				iter.err = fmt.Errorf("inode %d slice %d : %w", iter.ino, s.Id, err)
			}
		}
	}
	wg.Wait()
	return iter.err
}

func newSliceIterator(ctx meta.Context, mClient meta.Meta, ino Ino, size uint64, stat *CacheResponse, ranges []ByteRange) *sliceIterator {
	return &sliceIterator{
		ctx:     ctx,
		mClient: mClient,
		ino:     ino,
		stat:    stat,
		ranges:  ranges,

		nextSliceIndex: 0,
		nextChunkIndex: 0,
		chunkCnt:       uint32((size + meta.ChunkSize - 1) / meta.ChunkSize),
	}
}
