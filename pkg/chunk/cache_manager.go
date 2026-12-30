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

package chunk

import (
	"errors"
	"fmt"
	"hash/fnv"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/davies/groupcache/consistenthash"
	"github.com/juicedata/juicefs/pkg/utils"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/twmb/murmur3"
)

var errNotCached = errors.New("not cached")

type cacheManager struct {
	sync.Mutex
	consistentMap *consistenthash.Map
	storeMap      map[string]*diskCache
	stores        []*diskCache
	metrics       *cacheManagerMetrics
}

func legacyKeyHash(s string) uint32 {
	hash := fnv.New32()
	_, _ = hash.Write([]byte(s))
	return hash.Sum32()
}

// hasMeta reports whether path contains any of the magic characters
// recognized by Match.
func hasMeta(path string) bool {
	magicChars := `*?[`
	if runtime.GOOS != "windows" {
		magicChars = `*?[\`
	}
	return strings.ContainsAny(path, magicChars)
}

var osPathSeparator = string([]byte{os.PathSeparator})

func expandDir(pattern string) (dirs []string, err error) {
	pattern = strings.TrimRight(pattern, "/")
	if runtime.GOOS == "windows" {
		pattern = strings.TrimRight(pattern, osPathSeparator)
	}
	if pattern == "" {
		return []string{"/"}, nil
	}
	if !hasMeta(pattern) {
		return []string{pattern}, nil
	}
	dir, name := filepath.Split(pattern)
	parents := []string{filepath.Dir(pattern)}
	if hasMeta(dir) {
		parents, err = expandDir(dir)
		if err == filepath.ErrBadPattern {
			return nil, err
		}
	}
	if !hasMeta(name) {
		for i := range parents {
			parents[i] = filepath.Join(parents[i], name)
		}
		return parents, err
	}
	if _, err := filepath.Match(pattern, ""); err != nil {
		return nil, err
	}

	// filepath.Glob silently drops unreadable branches, which can hide staged writes.
	for _, parent := range parents {
		entries, readErr := os.ReadDir(parent)
		if readErr != nil && !os.IsNotExist(readErr) && !errors.Is(readErr, syscall.ENOTDIR) {
			err = errors.Join(err, readErr)
		}
		for _, entry := range entries {
			ok, matchErr := filepath.Match(name, entry.Name())
			if matchErr != nil {
				return nil, matchErr
			}
			if ok && (entry.IsDir() || entry.Type()&os.ModeSymlink != 0) {
				dirs = append(dirs, filepath.Join(parent, entry.Name()))
			}
		}
	}
	return dirs, err
}

type CacheManager interface {
	cache(key string, p *Page, force, dropCache bool)
	remove(key string, staging bool)
	load(key string) (ReadCloser, error)
	exist(key string) (string, bool)
	uploaded(key string, size int)
	stage(key string, data []byte, tierID uint8) (string, error)
	removeStage(key string) error
	stats() (int64, int64)
	usedMemory() int64
	isEmpty() bool
	getMetrics() *cacheManagerMetrics
}

func (c *Config) cacheDirs() (dirs []string, err error) {
	for _, pattern := range utils.SplitDir(c.CacheDir) {
		matches, expandErr := expandDir(pattern)
		if expandErr == filepath.ErrBadPattern {
			logger.Errorf("glob %s: %s", pattern, expandErr)
			dirs = append(dirs, pattern)
			continue
		}
		if expandErr == nil && len(matches) == 0 {
			expandErr = fmt.Errorf("no cache directories matched %q", pattern)
		}
		if expandErr != nil {
			err = errors.Join(err, expandErr)
		}
		dirs = append(dirs, matches...)
	}
	return dirs, err
}

func (c *Config) StagingDirs() ([]string, error) {
	var dirs []string
	if c.ResolvedCacheDirs != nil {
		dirs = slices.Clone(*c.ResolvedCacheDirs)
	} else {
		var err error
		dirs, err = c.cacheDirs()
		if err != nil {
			return nil, err
		}
	}
	for i, d := range dirs {
		dirs[i] = filepath.Join(strings.TrimSpace(d), stagingDir)
	}
	return dirs, nil
}

func newCacheManager(config *Config, reg prometheus.Registerer, uploader func(key, path string, force bool) bool) CacheManager {
	getEnvs()
	metrics := newCacheManagerMetrics(reg)
	if config.CacheDir == "memory" || !config.CacheEnabled() {
		return newMemStore(config, metrics)
	}
	dirs, _ := config.cacheDirs()
	if !config.AutoCreate {
		dirs = slices.DeleteFunc(dirs, func(d string) bool {
			fi, err := os.Stat(d)
			return err != nil || !fi.IsDir()
		})
	}
	if len(dirs) == 0 {
		config.CacheSize = 100 << 20
		logger.Warnf("No cache dir existed, use memory cache instead, cache size: 100 MiB")
		return newMemStore(config, metrics)
	}
	sort.Strings(dirs)
	if config.ResolvedCacheDirs != nil {
		*config.ResolvedCacheDirs = dirs
	}
	dirCacheSize := int64(config.CacheSize) / int64(len(dirs))
	dirCacheItems := config.CacheItems / int64(len(dirs))
	m := &cacheManager{
		consistentMap: consistenthash.New(100, murmur3.Sum32),
		storeMap:      make(map[string]*diskCache, len(dirs)),
		stores:        make([]*diskCache, len(dirs)),
		metrics:       metrics,
	}

	// 20% of buffer could be used for pending pages
	pendingPages := int(config.BufferSize) * 2 / 10 / config.BlockSize / len(dirs)
	for i, d := range dirs {
		store := newDiskCache(metrics, strings.TrimSpace(d)+string(filepath.Separator), dirCacheSize, dirCacheItems, pendingPages, config, uploader)
		m.stores[i] = store
		m.storeMap[store.id] = store
		m.consistentMap.Add(store.id)
	}
	go m.cleanup()
	return m
}

func (m *cacheManager) getMetrics() *cacheManagerMetrics {
	return m.metrics
}

func (m *cacheManager) cleanup() {
	for !m.isEmpty() {
		var ids []string
		m.Lock()
		for id, s := range m.storeMap {
			if s == nil || !s.available() {
				ids = append(ids, id)
			}
		}
		m.Unlock()
		for _, id := range ids {
			m.removeStore(id)
		}
		time.Sleep(time.Second)
	}
}

func (m *cacheManager) isEmpty() bool {
	return m.length() == 0
}

func (m *cacheManager) length() int {
	m.Lock()
	defer m.Unlock()
	return len(m.storeMap)
}

func (m *cacheManager) removeStore(id string) {
	m.Lock()
	m.consistentMap.Remove(id)
	var dir string
	if s := m.storeMap[id]; s != nil {
		dir = s.dir
	}
	delete(m.storeMap, id)
	for i, c := range m.stores {
		if c != nil && c.id == id {
			m.stores[i] = nil
		}
	}
	m.Unlock()
	logger.Errorf("cache dir `%s`(%s) is unavailable, removed", dir, id)
}

func (m *cacheManager) getStore(key string) *diskCache {
	for {
		m.Lock()
		id := m.consistentMap.Get(key)
		s := m.storeMap[id]
		m.Unlock()
		if s == nil || s.available() {
			return s
		}
		m.removeStore(id)
	}
}

func (m *cacheManager) removeStage(key string) error {
	if s := m.getStore(key); s == nil {
		return errCacheDown
	} else {
		return s.removeStage(key)
	}
}

// Deprecated: use getStore instead
func (m *cacheManager) getStoreLegacy(key string) *diskCache {
	return m.stores[legacyKeyHash(key)%uint32(len(m.stores))]
}

func (m *cacheManager) usedMemory() int64 {
	var used int64
	for _, s := range m.stores {
		if s != nil {
			used += s.usedMemory()
		}
	}
	return used
}

func (m *cacheManager) stats() (int64, int64) {
	var cnt, used int64
	for _, s := range m.stores {
		if s != nil {
			c, u := s.stats()
			cnt += c
			used += u
		}
	}
	return cnt, used
}

func (m *cacheManager) cache(key string, p *Page, force, dropCache bool) {
	store := m.getStore(key)
	if store != nil {
		store.cache(key, p, force, dropCache)
	}
}

type ReadCloser interface {
	// io.Reader
	io.ReaderAt
	io.Closer
}

func (m *cacheManager) load(key string) (ReadCloser, error) {
	store := m.getStore(key)
	if store == nil {
		return nil, errors.New("no available cache dir")
	}
	r, err := store.load(key)
	if err == errNotCached {
		legacy := m.getStoreLegacy(key)
		if legacy != store && legacy != nil {
			r, err = legacy.load(key)
		}
	}
	return r, err
}

func (m *cacheManager) exist(key string) (string, bool) {
	store := m.getStore(key)
	if store == nil {
		return "", false
	}
	loc := store.dir
	existed, err := store.exist(key)
	if err == errNotCached {
		legacy := m.getStoreLegacy(key)
		if legacy != store && legacy != nil {
			existed, _ = legacy.exist(key)
			loc = legacy.dir
		}
	}
	return loc, existed
}

func (m *cacheManager) remove(key string, staging bool) {
	store := m.getStore(key)
	if store != nil {
		store.remove(key, staging)
	}
}

func (m *cacheManager) stage(key string, data []byte, tierID uint8) (string, error) {
	store := m.getStore(key)
	if store != nil {
		return store.stage(key, data, tierID)
	}
	return "", errors.New("no available cache dir")
}

func (m *cacheManager) uploaded(key string, size int) {
	store := m.getStore(key)
	if store != nil {
		store.uploaded(key, size)
	}
}
