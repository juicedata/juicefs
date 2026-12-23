/*
 * JuiceFS, Copyright 2020 Juicedata, Inc.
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
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/juicedata/juicefs/pkg/compress"
	"github.com/juicedata/juicefs/pkg/object"
	"github.com/juicedata/juicefs/pkg/utils"
	"github.com/juju/ratelimit"
	"github.com/prometheus/client_golang/prometheus"
)

const chunkSize = 1 << 26 // 64M
const pageSize = 1 << 16  // 64K
const SlowRequest = time.Second * time.Duration(10)

var (
	logger         = utils.GetLogger("juicefs")
	errStoreClosed = fmt.Errorf("chunk store: %w", os.ErrClosed)
)

type pendingItem struct {
	key       string
	fpath     string    // full path of local file corresponding to the key
	ts        time.Time // timestamp when this item is added
	uploading atomic.Bool
}

// slice for read and remove
type rSlice struct {
	id     uint64
	length int
	store  *cachedStore
}

func sliceForRead(id uint64, length int, store *cachedStore) *rSlice {
	return &rSlice{id, length, store}
}

func (s *rSlice) blockSize(indx int) int {
	bsize := s.length - indx*s.store.conf.BlockSize
	if bsize > s.store.conf.BlockSize {
		bsize = s.store.conf.BlockSize
	}
	return bsize
}

func (s *rSlice) key(indx int) string {
	if s.store.conf.HashPrefix {
		return fmt.Sprintf("chunks/%02X/%v/%v_%v_%v", s.id%256, s.id/1000/1000, s.id, indx, s.blockSize(indx))
	}
	return fmt.Sprintf("chunks/%v/%v/%v_%v_%v", s.id/1000/1000, s.id/1000, s.id, indx, s.blockSize(indx))
}

func (s *rSlice) index(off int) int {
	return off / s.store.conf.BlockSize
}

func (s *rSlice) ReadAt(ctx context.Context, page *Page, off int) (n int, err error) {
	p := page.Data
	if len(p) == 0 {
		return 0, nil
	}
	if off >= s.length {
		return 0, io.EOF
	}

	indx := s.index(off)
	boff := off % s.store.conf.BlockSize
	blockSize := s.blockSize(indx)
	if boff+len(p) > blockSize {
		// read beyond current page
		var got int
		for got < len(p) {
			// aligned to current page
			l := min(len(p)-got, s.blockSize(s.index(off))-off%s.store.conf.BlockSize)
			pp := page.Slice(got, l)
			n, err = s.ReadAt(ctx, pp, off)
			pp.Release()
			if err != nil {
				return got + n, err
			}
			if n == 0 {
				return got, io.EOF
			}
			got += n
			off += n
		}
		return got, nil
	}

	key := s.key(indx)
	if s.store.conf.CacheEnabled() {
		start := time.Now()
		r, err := s.store.bcache.load(key)
		if err == nil {
			n, err = r.ReadAt(p, int64(boff))
			if !s.store.conf.OSCache {
				dropOSCache(r)
			}
			_ = r.Close()
			if err == nil {
				s.store.cacheHits.Add(1)
				s.store.cacheHitBytes.Add(float64(n))
				s.store.cacheReadHist.Observe(time.Since(start).Seconds())
				return n, nil
			}
			logger.Warnf("remove partial cached block %s: %d %s", key, n, err)
			s.store.bcache.remove(key, false)
		}
	}

	s.store.cacheMiss.Add(1)
	s.store.cacheMissBytes.Add(float64(len(p)))

	if s.store.seekable &&
		(!s.store.conf.CacheEnabled() || (boff > 0 && len(p) <= blockSize/4)) {
		n, err = s.store.loadRange(ctx, key, page, boff)
		if err == nil || !errors.Is(err, errTryFullRead) {
			return n, err
		}
	}

	block, err := s.store.group.Execute(ctx, key, func() (*Page, error) {
		tmp := page
		if boff > 0 || len(p) < blockSize {
			tmp = NewOffPage(blockSize)
		} else {
			tmp.Acquire()
		}
		err = s.store.load(ctx, key, tmp, s.store.shouldCache(blockSize), false)
		return tmp, err
	})
	if block != nil {
		defer block.Release()
	}
	if err != nil {
		return 0, err
	}
	if block != page {
		copy(p, block.Data[boff:])
	}
	return len(p), nil
}

func (s *rSlice) remove(cleanup bool) error {
	if s.length == 0 {
		// no block
		return nil
	}

	lastIndx := (s.length - 1) / s.store.conf.BlockSize
	for i := 0; i <= lastIndx; i++ {
		// there could be multiple clients try to remove the same chunk in the same time,
		// any of them should succeed if any blocks is removed
		key := s.key(i)
		s.store.removePending(key)
		s.store.bcache.remove(key, true)
	}

	var err error
	for i := 0; i <= lastIndx; i++ {
		if e := s.store.delete(s.key(i), cleanup); e != nil {
			err = e
		}
	}
	return err
}

var pagePool = make(chan *Page, 128)

func allocPage(sz int) *Page {
	if sz != pageSize {
		return NewOffPage(sz)
	}
	select {
	case p := <-pagePool:
		return p
	default:
		return NewOffPage(pageSize)
	}
}

func freePage(p *Page) {
	if cap(p.Data) != pageSize {
		p.Release()
		return
	}
	select {
	case pagePool <- p:
	default:
		p.Release()
	}
}

// slice for write only
type wSlice struct {
	rSlice
	pages        [][]*Page
	uploaded     int
	errors       chan error
	uploadFailed atomic.Bool
	uploads      *uploadGroup
	pendings     int
	writeback    bool
	tierID       uint8
}

func sliceForWrite(id uint64, store *cachedStore, tierID uint8) *wSlice {
	return &wSlice{
		rSlice:    rSlice{id, 0, store},
		pages:     make([][]*Page, chunkSize/store.conf.BlockSize),
		errors:    make(chan error, chunkSize/store.conf.BlockSize),
		writeback: store.conf.Writeback,
		tierID:    tierID,
	}
}

// Track workers as well as requests which can outlive their worker's timeout.
type uploadGroup struct {
	sync.WaitGroup
	active atomic.Int32
}

// NewCompactionWriter reserves the store until Finish succeeds or Abort cleans up.
// The caller must Abort on any error, including a failed Finish.
func NewCompactionWriter(store ChunkStore, id uint64, tierID uint8) (Writer, error) {
	w := store.NewWriter(id, tierID)
	w.SetWriteback(false)
	if s, ok := w.(*wSlice); ok {
		if !s.store.beginJob() {
			return nil, errStoreClosed
		}
		// Reserve cleanup capacity before starting. Two concurrent failures
		// must never block a foreground Abort waiting for each other.
		select {
		case s.store.compactionSlots <- struct{}{}:
		default:
			s.store.jobs.RUnlock()
			return nil, fmt.Errorf("compaction capacity exhausted: %w", syscall.EBUSY)
		}
		s.uploads = new(uploadGroup)
	}
	return w, nil
}

func (s *wSlice) SetID(id uint64) {
	s.id = id
}

func (s *wSlice) SetWriteback(enabled bool) {
	s.writeback = enabled
}

func (s *wSlice) WriteAt(p []byte, off int64) (n int, err error) {
	if int(off)+len(p) > chunkSize {
		return 0, fmt.Errorf("write out of chunk boundary: %d > %d", int(off)+len(p), chunkSize)
	}
	if off < int64(s.uploaded) {
		return 0, fmt.Errorf("Cannot overwrite uploaded block: %d < %d", off, s.uploaded)
	}

	// Fill previous blocks with zeros
	if s.length < int(off) {
		zeros := make([]byte, int(off)-s.length)
		_, _ = s.WriteAt(zeros, int64(s.length))
	}

	for n < len(p) {
		indx := s.index(int(off) + n)
		boff := (int(off) + n) % s.store.conf.BlockSize
		var bs = pageSize
		if indx > 0 || bs > s.store.conf.BlockSize {
			bs = s.store.conf.BlockSize
		}
		bi := boff / bs
		bo := boff % bs
		var page *Page
		if bi < len(s.pages[indx]) {
			page = s.pages[indx][bi]
		} else {
			page = allocPage(bs)
			page.Data = page.Data[:0]
			s.pages[indx] = append(s.pages[indx], page)
		}
		left := len(p) - n
		if bo+left > bs {
			page.Data = page.Data[:bs]
		} else if len(page.Data) < bo+left {
			page.Data = page.Data[:bo+left]
		}
		n += copy(page.Data[bo:], p[n:])
	}
	if int(off)+n > s.length {
		s.length = int(off) + n
	}
	return n, nil
}

func (store *cachedStore) put(ctx context.Context, key string, p *Page, uploads *uploadGroup) error {
	if store.upLimit != nil {
		store.upLimit.Wait(int64(len(p.Data)))
	}
	if !store.beginRequest() {
		return errStoreClosed
	}
	p.Acquire()
	var (
		reqID string
		sc    = object.DefaultStorageClass
	)
	if uploads != nil {
		uploads.Add(1)
		uploads.active.Add(1)
	}
	return utils.WithTimeout(ctx, func(ctx context.Context) error {
		defer store.requests.RUnlock()
		if uploads != nil {
			defer uploads.Done()
			defer uploads.active.Add(-1)
		}
		defer p.Release()
		st := time.Now()
		err := store.storage.Put(ctx, key, bytes.NewReader(p.Data), object.WithRequestID(&reqID), object.WithStorageClass(&sc))
		used := time.Since(st)
		logRequest("PUT", key, "", reqID, err, used)
		store.objectDataBytes.WithLabelValues("PUT", sc).Add(float64(len(p.Data)))
		store.objectReqsHistogram.WithLabelValues("PUT", sc).Observe(used.Seconds())
		if err != nil {
			store.objectReqErrors.Add(1)
		}
		return err
	}, store.conf.PutTimeout)
}

func (store *cachedStore) delete(key string, cleanup bool) error {
	if !store.beginRequest() {
		return errStoreClosed
	}
	st := time.Now()
	var reqID string
	remove := func(ctx context.Context) error {
		defer store.requests.RUnlock()
		return store.storage.Delete(ctx, key, object.WithRequestID(&reqID))
	}
	var err error
	if cleanup {
		// The cleanup worker owns its slot until the actual request returns.
		ctx, cancel := context.WithTimeout(context.Background(), store.conf.PutTimeout)
		defer cancel()
		err = remove(ctx)
	} else {
		err = utils.WithTimeout(context.Background(), remove, store.conf.PutTimeout)
	}
	// A timed-out backend may still be writing its request ID.
	var loggedID string
	if !errors.Is(err, utils.ErrFuncTimeout) {
		loggedID = reqID
	}
	used := time.Since(st)
	if err != nil && (strings.Contains(err.Error(), "NoSuchKey") ||
		strings.Contains(err.Error(), "not found") ||
		strings.Contains(err.Error(), "No such file")) {
		err = nil
	}
	logRequest("DELETE", key, "", loggedID, err, used)
	store.objectReqsHistogram.WithLabelValues("DELETE", "").Observe(used.Seconds())
	if err != nil {
		store.objectReqErrors.Add(1)
	}
	return err
}

func (store *cachedStore) upload(ctx context.Context, key string, block *Page, s *wSlice, uploads *uploadGroup) error {
	blen := len(block.Data)
	if s != nil && (blen < store.conf.BlockSize || store.conf.CacheLargeWrite) {
		store.bcache.cache(key, block, false, false)
	}
	// Staging and cache writes can still be reading block. For uncompressed
	// uploads, pass it through without copying onto it or reslicing it.
	buf := block
	if bound := store.compressor.CompressBound(blen); bound > blen {
		buf = NewOffPage(bound)
		n, err := store.compressor.Compress(buf.Data, block.Data)
		block.Release()
		if err != nil {
			buf.Release()
			return fmt.Errorf("Compress block key %s: %s", key, err)
		}
		buf.Data = buf.Data[:n]
	}
	defer buf.Release()

	var err error
	try, max := 0, 3
	if s != nil {
		max = store.conf.MaxRetries + 1
	}
	for ; try < max; try++ {
		time.Sleep(time.Second * time.Duration(try*try))
		if s != nil && s.uploadFailed.Load() {
			err = fmt.Errorf("(cancelled) upload block %s: %s (after %d tries)", key, err, try)
			break
		}
		if err = store.put(ctx, key, buf, uploads); err == nil || errors.Is(err, errStoreClosed) {
			break
		}
		logger.Debugf("Upload %s: %s (try %d)", key, err, try+1)
	}
	if err != nil && try >= max {
		err = fmt.Errorf("(max tries) upload block %s: %s (after %d tries)", key, err, try)
	}
	return err
}

func (s *wSlice) upload(indx int) {
	blen := s.blockSize(indx)
	key := s.key(indx)
	pages := s.pages[indx]
	s.pages[indx] = nil
	s.pendings++
	if s.uploads != nil {
		s.uploads.Add(1)
	}

	go func() {
		if s.uploads != nil {
			defer s.uploads.Done()
		}
		var block *Page
		var off int
		if len(pages) == 1 {
			block = pages[0]
			off = len(block.Data)
		} else {
			block = NewOffPage(blen)
			for _, b := range pages {
				off += copy(block.Data[off:], b.Data)
				freePage(b)
			}
		}
		if off != blen {
			panic(fmt.Sprintf("block length does not match: %v != %v", off, blen))
		}
		ctx := context.WithValue(context.Background(), object.TierKey{}, s.tierID)
		if s.writeback && blen < s.store.conf.WritebackThresholdSize {
			// Admit staging before touching disk. Keep the job through the
			// acknowledgement or transfer it to the immediate uploader.
			if !s.store.beginJob() {
				block.Release()
				s.errors <- errStoreClosed
				return
			}
			block.Acquire()
			const (
				stagePending int32 = iota
				stageSucceeded
				stageAbandoned
			)
			stagingPath := "unknown"
			var stageState atomic.Int32
			stageState.Store(stagePending)
			// The job keeps the store open here, but a timed-out stage can
			// outlive the fallback PUT. Track it through removeStage so a
			// restarted client cannot pick up the abandoned file.
			s.store.requests.RLock()
			err := utils.WithTimeout(context.TODO(), func(context.Context) error {
				defer s.store.requests.RUnlock()
				defer block.Release()
				var stageErr error
				stagingPath, stageErr = s.store.bcache.stage(key, block.Data, s.tierID)
				if stageErr == nil && !stageState.CompareAndSwap(stagePending, stageSucceeded) {
					_ = s.store.bcache.removeStage(key)
				}
				return stageErr
			}, s.store.conf.PutTimeout)
			if err != nil {
				// The direct upload below still belongs to this write.
				defer s.store.jobs.RUnlock()
				if !stageState.CompareAndSwap(stagePending, stageAbandoned) {
					_ = s.store.bcache.removeStage(key)
				}
				if !errors.Is(err, errStageConcurrency) {
					s.store.stageBlockErrors.Add(1)
					logger.Warnf("write %s to disk: %s, upload it directly", key, err)
				}
			} else {
				if s.store.conf.UploadDelay == 0 && s.store.canUpload() {
					select {
					case s.store.currentUpload <- struct{}{}:
						// Publish the pending key before acknowledging the write:
						// Remove can run as soon as Finish returns.
						item := s.store.trackStaging(key, stagingPath, time.Now())
						if item.uploading.CompareAndSwap(false, true) {
							s.errors <- nil
							s.store.uploadStagedBlock(ctx, item, block)
						} else {
							<-s.store.currentUpload
							block.Release()
							s.errors <- nil
							s.store.jobs.RUnlock()
						}
						return
					default:
					}
				}
				block.Release()
				s.store.addDelayedStaging(key, stagingPath, time.Now(), false)
				s.errors <- nil
				s.store.jobs.RUnlock()
				return
			}
		}
		s.store.currentUpload <- struct{}{}
		defer func() { <-s.store.currentUpload }()
		s.errors <- s.store.upload(ctx, key, block, s, s.uploads)
	}()
}

func (s *wSlice) ID() uint64 {
	return s.id
}

func (s *wSlice) Len() int {
	return s.length
}

func (s *wSlice) FlushTo(offset int) error {
	if offset < s.uploaded {
		panic(fmt.Sprintf("Invalid offset: %d < %d", offset, s.uploaded))
	}
	for i, block := range s.pages {
		start := i * s.store.conf.BlockSize
		end := start + s.store.conf.BlockSize
		if start >= s.uploaded && end <= offset {
			if block != nil {
				s.upload(i)
			}
			s.uploaded = end
		}
	}

	return nil
}

func (s *wSlice) Finish(length int) error {
	if s.length != length {
		return fmt.Errorf("Length mismatch: %v != %v", s.length, length)
	}

	n := (length-1)/s.store.conf.BlockSize + 1
	if err := s.FlushTo(n * s.store.conf.BlockSize); err != nil {
		return err
	}
	for i := 0; i < s.pendings; i++ {
		if err := <-s.errors; err != nil {
			s.uploadFailed.Store(true)
			return err
		}
	}
	if s.uploads != nil {
		// A retry succeeded, but publishing its key while an old PUT can still
		// overwrite it would race later deletion, even from another client.
		if s.uploads.active.Load() != 0 {
			return fmt.Errorf("compaction PUT still running after retry: %w", utils.ErrFuncTimeout)
		}
		s.endCompaction()
	}
	return nil
}

func (s *wSlice) endCompaction() {
	<-s.store.compactionSlots
	s.store.jobs.RUnlock()
}

func (s *wSlice) Abort() {
	// upload detaches submitted pages before starting the worker. Free the
	// rest now so a stalled PUT cannot keep a sparse output in memory.
	for i := range s.pages {
		for _, b := range s.pages[i] {
			freePage(b)
		}
		s.pages[i] = nil
	}
	if s.uploads != nil {
		s.uploadFailed.Store(true)
		// A foreground write can be waiting for this compaction. Keep the
		// reservation through cleanup without holding up that write.
		go func() {
			defer s.endCompaction()
			s.uploads.Wait()
			s.abort()
		}()
		return
	}
	s.abort()
}

func (s *wSlice) abort() {
	// Delete only submitted blocks. The last key uses the actual length,
	// even though FlushTo rounds up to a block boundary.
	s.length = min(s.uploaded, s.length)
	if err := s.remove(s.uploads != nil); err != nil {
		logger.Warnf("remove aborted slice %d: %s", s.id, err)
	}
}

// Config contains options for cachedStore
type Config struct {
	CacheDir               string
	CacheMode              os.FileMode
	CacheSize              uint64
	CacheItems             int64
	CacheChecksum          string
	CacheEviction          string
	CacheScanInterval      time.Duration
	CacheExpire            time.Duration
	OSCache                bool
	FreeSpace              float32
	AutoCreate             bool
	Compress               string
	MaxUpload              int
	MaxDownload            int
	MaxStageWrite          int
	MaxRetries             int
	UploadLimit            int64 // bytes per second
	DownloadLimit          int64 // bytes per second
	Writeback              bool
	WritebackThresholdSize int
	UploadDelay            time.Duration
	UploadHours            string
	HashPrefix             bool
	BlockSize              int
	GetTimeout             time.Duration
	PutTimeout             time.Duration
	CacheFullBlock         bool
	CacheLargeWrite        bool
	BufferSize             uint64
	Readahead              int
	Prefetch               int
}

func (c *Config) SelfCheck(uuid string) {
	if !c.CacheEnabled() {
		if c.Writeback || c.Prefetch > 0 {
			logger.Warnf("cache-size is 0, writeback and prefetch will be disabled")
			c.Writeback = false
			c.Prefetch = 0
		}
		c.CacheDir = "memory"
	}
	if c.MaxUpload <= 0 {
		logger.Warnf("max-uploads should be greater than 0, set it to 1")
		c.MaxUpload = 1
	}
	if c.UploadLimit > 0 && int64(c.MaxUpload*c.BlockSize) > c.UploadLimit*int64(c.GetTimeout/time.Second)/2 {
		logger.Warnf("max-upload %d may exceed bandwidth limit (bw: %d Mbps)", c.MaxUpload, (c.UploadLimit*8)>>20)
	}
	if c.MaxDownload <= 0 {
		logger.Warnf("max-downloads should be greater than 0, set it to 200")
		c.MaxDownload = 200
	}
	if c.DownloadLimit > 0 && int64(c.MaxDownload*c.BlockSize) > c.DownloadLimit*int64(c.GetTimeout/time.Second)/2 {
		logger.Warnf("max-download %d may exceed bandwidth limit (bw: %d Mbps)", c.MaxDownload, (c.DownloadLimit*8)>>20)
	}
	if c.BufferSize <= 32<<20 {
		logger.Warnf("buffer-size is too small, setting it to 32 MiB")
		c.BufferSize = 32 << 20
	}
	if c.CacheDir != "memory" {
		ds := utils.SplitDir(c.CacheDir)
		for i := range ds {
			ds[i] = filepath.Join(ds[i], uuid)
		}
		c.CacheDir = strings.Join(ds, string(os.PathListSeparator))
		if cs := []string{CsNone, CsFull, CsShrink, CsExtend}; !utils.StringContains(cs, c.CacheChecksum) {
			logger.Warnf("verify-cache-checksum should be one of %v", cs)
			c.CacheChecksum = CsExtend
		}
	} else if c.Writeback {
		logger.Warnf("writeback is not supported in memory cache mode")
		c.Writeback = false
	}
	if c.Writeback {
		if !c.CacheFullBlock {
			logger.Warnf("cache-partial-only is ineffective for stage blocks with writeback enabled")
		}
		if c.WritebackThresholdSize == 0 {
			c.WritebackThresholdSize = c.BlockSize + 1
		}
	} else {
		if c.UploadDelay > 0 || c.UploadHours != "" {
			logger.Warnf("delayed upload is disabled in non-writeback mode")
			c.UploadDelay = 0
			c.UploadHours = ""
		}
	}
	if _, _, err := c.parseHours(); err != nil {
		logger.Warnf("invalid value (%s) for upload-hours: %s", c.UploadHours, err)
		c.UploadHours = ""
	}
	if c.CacheEviction == "" {
		c.CacheEviction = Eviction2Random
	} else if c.CacheEviction != Eviction2Random && c.CacheEviction != EvictionNone && c.CacheEviction != EvictionLRU {
		logger.Warnf("cache-eviction should be one of [%s, %s, %s]", EvictionNone, Eviction2Random, EvictionLRU)
		c.CacheEviction = Eviction2Random
	}
	if c.CacheDir == "memory" && c.CacheEviction == EvictionLRU {
		logger.Warnf("LRU eviction is not supported in memory cache mode yet, setting it to 2-random")
		c.CacheEviction = Eviction2Random
	}
	if c.CacheExpire > 0 && c.CacheExpire < time.Second {
		logger.Warnf("cache-expire it too short, setting it to 1 second")
		c.CacheExpire = time.Second
	}
}

func (c *Config) parseHours() (start, end int, err error) {
	if c.UploadHours == "" {
		return
	}
	split := ","
	if strings.Contains(c.UploadHours, "-") {
		split = "-"
	}
	ps := strings.Split(c.UploadHours, split)
	if len(ps) != 2 {
		err = errors.New("unexpected number of fields")
		return
	}
	if start, err = strconv.Atoi(ps[0]); err != nil {
		return
	}
	if end, err = strconv.Atoi(ps[1]); err != nil {
		return
	}
	if start < 0 || start > 23 || end < 0 || end > 23 {
		err = errors.New("invalid hour number")
	}
	return
}

func (c *Config) CacheEnabled() bool {
	return c.CacheSize > 0
}

type cachedStore struct {
	shutdown sync.Once
	// Shutdown holds both locks when setting closed. Either read lock
	// protects a check followed by admission of work.
	jobs            sync.RWMutex
	requests        sync.RWMutex
	compactionSlots chan struct{}
	lateWritebacks  chan struct{}
	closed          bool
	storage         object.ObjectStorage
	bcache          CacheManager
	fetcher         *prefetcher
	conf            Config
	group           *Controller
	currentUpload   chan struct{}
	currentDownload chan struct{}
	pendingCh       chan *pendingItem
	pendingKeys     map[string]*pendingItem
	pendingMutex    sync.Mutex
	startHour       int
	endHour         int
	compressor      compress.Compressor
	seekable        bool
	upLimit         *ratelimit.Bucket
	downLimit       *ratelimit.Bucket

	cacheHits           prometheus.Counter
	cacheMiss           prometheus.Counter
	cacheHitBytes       prometheus.Counter
	cacheMissBytes      prometheus.Counter
	cacheReadHist       prometheus.Histogram
	objectReqsHistogram *prometheus.HistogramVec
	objectReqErrors     prometheus.Counter
	objectDataBytes     *prometheus.CounterVec
	stageBlockDelay     prometheus.Counter
	stageBlockErrors    prometheus.Counter
}

func logRequest(typeStr, key, param, reqID string, err error, used time.Duration) {
	if used > SlowRequest {
		logger.Warnf("slow request: %s %s %s(req_id: %q, err: %v, cost: %s)", typeStr, key, param, reqID, err, used)
	} else {
		logger.Debugf("%s %s %s(req_id: %q, err: %v, cost: %s)", typeStr, key, param, reqID, err, used)
	}
}

var errTryFullRead = errors.New("try full read")

type getResult struct {
	n     int
	reqID string
	sc    string
}

func (store *cachedStore) loadRange(ctx context.Context, key string, page *Page, off int) (int, error) {
	p := page.Data
	fullPage, err := store.group.TryPiggyback(key)
	if fullPage != nil {
		defer fullPage.Release()
		if err == nil { // piggybacked a full read
			n := copy(p, fullPage.Data[off:])
			return n, nil
		}
	}

	store.currentDownload <- struct{}{}
	defer func() { <-store.currentDownload }()
	if store.downLimit != nil {
		store.downLimit.Wait(int64(len(p)))
	}

	tmp := getResult{sc: object.DefaultStorageClass}
	start := time.Now()
	if !store.beginRequest() {
		return 0, errStoreClosed
	}
	page.Acquire()
	err = utils.WithTimeout(ctx, func(cCtx context.Context) error {
		defer store.requests.RUnlock()
		defer page.Release()
		in, getErr := store.storage.Get(cCtx, key, int64(off), int64(len(p)), object.WithRequestID(&tmp.reqID), object.WithStorageClass(&tmp.sc))
		if getErr == nil {
			tmp.n, getErr = io.ReadFull(in, p)
			_ = in.Close()
		}
		return getErr
	}, store.conf.GetTimeout)

	used := time.Since(start)
	res := getResult{sc: object.DefaultStorageClass}
	if err == nil {
		res = tmp
	}
	logRequest("GET", key, fmt.Sprintf("RANGE(%d,%d) ", off, len(p)), res.reqID, err, used)
	if errors.Is(err, context.Canceled) {
		return 0, err
	}
	store.objectDataBytes.WithLabelValues("GET", res.sc).Add(float64(res.n))
	store.objectReqsHistogram.WithLabelValues("GET", res.sc).Observe(used.Seconds())
	if err == nil {
		store.fetcher.fetch(key)
		return res.n, nil
	}
	store.objectReqErrors.Add(1)
	if errors.Is(err, utils.ErrFuncTimeout) {
		return 0, err
	}
	// fall back to full read
	return 0, errTryFullRead
}

func (store *cachedStore) load(ctx context.Context, key string, page *Page, cache bool, forceCache bool) (err error) {
	defer func() {
		e := recover()
		if e != nil {
			err = fmt.Errorf("recovered from %s", e)
		}
	}()
	store.currentDownload <- struct{}{}
	defer func() { <-store.currentDownload }()
	needed := store.compressor.CompressBound(len(page.Data))
	compressed := needed > len(page.Data)
	// we don't know the actual size for compressed block
	if store.downLimit != nil && !compressed {
		store.downLimit.Wait(int64(len(page.Data)))
	}
	var (
		p     *Page
		start = time.Now()
	)
	if compressed {
		c := NewOffPage(needed)
		defer c.Release()
		p = c
	} else {
		p = page
	}
	tmp := getResult{sc: object.DefaultStorageClass}
	if !store.beginRequest() {
		return errStoreClosed
	}
	p.Acquire()
	err = utils.WithTimeout(ctx, func(cCtx context.Context) error {
		defer store.requests.RUnlock()
		defer p.Release()
		// it will be retried in the upper layer.
		in, getErr := store.storage.Get(cCtx, key, 0, -1, object.WithRequestID(&tmp.reqID), object.WithStorageClass(&tmp.sc))
		if getErr == nil {
			tmp.n, getErr = io.ReadFull(in, p.Data)
			_ = in.Close()
		}
		if compressed && getErr == io.ErrUnexpectedEOF {
			getErr = nil
		}
		return getErr
	}, store.conf.GetTimeout)
	if errors.Is(err, context.Canceled) {
		return err
	}
	used := time.Since(start)
	res := getResult{sc: object.DefaultStorageClass}
	if err == nil {
		res = tmp
	}
	logRequest("GET", key, "", res.reqID, err, used)
	if store.downLimit != nil && compressed {
		store.downLimit.Wait(int64(res.n))
	}
	store.objectDataBytes.WithLabelValues("GET", res.sc).Add(float64(res.n))
	store.objectReqsHistogram.WithLabelValues("GET", res.sc).Observe(used.Seconds())
	if err != nil {
		store.objectReqErrors.Add(1)
		return fmt.Errorf("get %s: %s", key, err)
	}
	if compressed {
		res.n, err = store.compressor.Decompress(page.Data, p.Data[:res.n])
	}
	if err != nil || res.n < len(page.Data) {
		return fmt.Errorf("read %s fully: %v (%d < %d) after %s", key, err, res.n, len(page.Data), used)
	}
	if cache {
		store.bcache.cache(key, page, forceCache, !store.conf.OSCache)
	}
	return nil
}

// NewCachedStore create a cached store.
func NewCachedStore(storage object.ObjectStorage, config Config, reg prometheus.Registerer) ChunkStore {
	compressor := compress.NewCompressor(config.Compress)
	if compressor == nil {
		logger.Fatalf("unknown compress algorithm: %s", config.Compress)
	}
	if config.MaxRetries == 0 {
		config.MaxRetries = 10
	}
	if config.GetTimeout == 0 {
		config.GetTimeout = time.Second * 60
	}
	if config.PutTimeout == 0 {
		config.PutTimeout = time.Second * 60
	}
	store := &cachedStore{
		storage:         storage,
		conf:            config,
		currentUpload:   make(chan struct{}, config.MaxUpload),
		compactionSlots: make(chan struct{}, max(1, config.MaxUpload)),
		lateWritebacks:  make(chan struct{}, config.MaxUpload),
		currentDownload: make(chan struct{}, config.MaxDownload),
		compressor:      compressor,
		seekable:        compressor.CompressBound(0) == 0,
		pendingCh:       make(chan *pendingItem, 100*config.MaxUpload),
		pendingKeys:     make(map[string]*pendingItem),
		group:           NewController(),
	}
	if config.UploadLimit > 0 {
		// there are overheads coming from HTTP/TCP/IP
		store.upLimit = ratelimit.NewBucketWithRate(float64(config.UploadLimit)*0.85, config.UploadLimit/10)
	}
	if config.DownloadLimit > 0 {
		store.downLimit = ratelimit.NewBucketWithRate(float64(config.DownloadLimit)*0.85, config.DownloadLimit/10)
	}
	store.initMetrics()
	if store.conf.Writeback {
		store.startHour, store.endHour, _ = config.parseHours()
		if store.startHour != store.endHour {
			logger.Infof("background upload at %d:00 ~ %d:00", store.startHour, store.endHour)
		}
	}
	store.bcache = newCacheManager(&config, reg, func(key, fpath string, force bool) bool {
		if !store.conf.Writeback {
			return false
		}
		if fi, err := os.Stat(fpath); err == nil {
			return store.addDelayedStaging(key, fpath, fi.ModTime(), force)
		} else {
			logger.Warnf("Stat staging block %s: %s", fpath, err)
			return false
		}
	})

	if mgr, ok := store.bcache.(*cacheManager); ok {
		fallbackConfig := config
		fallbackConfig.CacheSize = 100 << 20
		fallbackConfig.CacheDir = "memory"

		go func() {
			for !mgr.isEmpty() {
				time.Sleep(time.Second)
			}
			logger.Warn("cache store is empty, use memory cache")
			store.bcache = newMemStore(&fallbackConfig, mgr.getMetrics())
		}()
	}

	if !config.CacheEnabled() {
		config.Prefetch = 0 // disable prefetch if cache is disabled
	}
	store.fetcher = newPrefetcher(config.Prefetch, func(key string) {
		size := parseObjOrigSize(key)
		if size == 0 || size > store.conf.BlockSize {
			return
		}
		p := NewOffPage(size)
		defer p.Release()
		block, err := store.group.Execute(context.TODO(), key, func() (*Page, error) { // dedup requests with full read
			p.Acquire()
			err := store.load(context.TODO(), key, p, false, false) // delay writing cache until singleflight ends to prevent blocking waiters
			return p, err
		})
		if block != nil {
			defer block.Release()
		}
		if err == nil && block == p {
			store.bcache.cache(key, block, true, !store.conf.OSCache)
		}
	})

	if store.conf.Writeback {
		for i := 0; i < store.conf.MaxUpload; i++ {
			go store.uploader()
		}
		interval := time.Minute
		if d := store.conf.UploadDelay; d > 0 {
			if d < time.Minute {
				interval = d
				logger.Warnf("delay uploading by %s (this value is too small, and is not recommended)", d)
			} else {
				logger.Infof("delay uploading by %s", d)
			}
		}
		go func() {
			for {
				time.Sleep(interval)
				store.scanDelayedStaging()
			}
		}()
	}
	store.regMetrics(reg)
	return store
}

func (store *cachedStore) initMetrics() {
	store.cacheHits = prometheus.NewCounter(prometheus.CounterOpts{
		Name: "blockcache_hits",
		Help: "read from cached block",
	})
	store.cacheMiss = prometheus.NewCounter(prometheus.CounterOpts{
		Name: "blockcache_miss",
		Help: "missed read from cached block",
	})
	store.cacheHitBytes = prometheus.NewCounter(prometheus.CounterOpts{
		Name: "blockcache_hit_bytes",
		Help: "read bytes from cached block",
	})
	store.cacheMissBytes = prometheus.NewCounter(prometheus.CounterOpts{
		Name: "blockcache_miss_bytes",
		Help: "missed bytes from cached block",
	})
	store.cacheReadHist = prometheus.NewHistogram(prometheus.HistogramOpts{
		Name:    "blockcache_read_hist_seconds",
		Help:    "read cached block latency distribution",
		Buckets: prometheus.ExponentialBuckets(0.00001, 2, 20),
	})
	store.objectReqsHistogram = prometheus.NewHistogramVec(prometheus.HistogramOpts{
		Name:    "object_request_durations_histogram_seconds",
		Help:    "Object requests latency distributions.",
		Buckets: prometheus.ExponentialBuckets(0.01, 1.5, 25),
	}, []string{"method", "storage_class"})
	store.objectReqErrors = prometheus.NewCounter(prometheus.CounterOpts{
		Name: "object_request_errors",
		Help: "failed requests to object store",
	})
	store.objectDataBytes = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "object_request_data_bytes",
		Help: "Object requests size in bytes.",
	}, []string{"method", "storage_class"})
	store.stageBlockDelay = prometheus.NewCounter(prometheus.CounterOpts{
		Name: "staging_block_delay_seconds",
		Help: "Total seconds of delay for staging blocks",
	})
	store.stageBlockErrors = prometheus.NewCounter(prometheus.CounterOpts{
		Name: "staging_block_errors",
		Help: "Total errors when staging blocks",
	})
}

func (store *cachedStore) regMetrics(reg prometheus.Registerer) {
	if reg == nil {
		return
	}
	reg.MustRegister(store.cacheHits)
	reg.MustRegister(store.cacheHitBytes)
	reg.MustRegister(store.cacheMiss)
	reg.MustRegister(store.cacheMissBytes)
	reg.MustRegister(store.cacheReadHist)
	reg.MustRegister(store.objectReqsHistogram)
	reg.MustRegister(store.objectReqErrors)
	reg.MustRegister(store.objectDataBytes)
	reg.MustRegister(store.stageBlockDelay)
	reg.MustRegister(store.stageBlockErrors)
	reg.MustRegister(prometheus.NewGaugeFunc(
		prometheus.GaugeOpts{
			Name: "blockcache_blocks",
			Help: "number of cached blocks",
		},
		func() float64 {
			cnt, _ := store.bcache.stats()
			return float64(cnt)
		}))
	reg.MustRegister(prometheus.NewGaugeFunc(
		prometheus.GaugeOpts{
			Name: "blockcache_bytes",
			Help: "number of cached bytes",
		},
		func() float64 {
			_, used := store.bcache.stats()
			return float64(used)
		}))
	reg.MustRegister(prometheus.NewGaugeFunc(
		prometheus.GaugeOpts{
			Name: "object_request_uploading",
			Help: "number of uploading requests",
		},
		func() float64 {
			return float64(len(store.currentUpload))
		}))
}

func (store *cachedStore) shouldCache(size int) bool {
	return store.conf.CacheFullBlock || size < store.conf.BlockSize
}

func parseObjOrigSize(key string) int {
	p := strings.LastIndexByte(key, '_')
	l, _ := strconv.Atoi(key[p+1:])
	return l
}

func (store *cachedStore) readStagingFile(item *pendingItem) (*Page, uint8) {
	key, stagingPath := item.key, item.fpath
	if !store.canUpload() || !store.isPendingValid(key) {
		return nil, 0
	}

	blen := parseObjOrigSize(key)
	f, err := openCacheFile(stagingPath, blen, store.conf.CacheChecksum)
	if err != nil {
		if store.isPendingValid(key) {
			logger.Errorf("Open staging file %s: %s", stagingPath, err)
		} else {
			logger.Debugf("Key %s is not needed, drop it", key)
		}
		return nil, 0
	}
	block := NewOffPage(blen)
	_, err = f.ReadAt(block.Data, 0)
	tierID := uint8(0)
	if err == nil {
		footer := &stageFooter{}
		if ferr := footer.unmarshal(f); ferr != nil {
			logger.Warnf("Parse stage footer of %s failed, upload with default tier: %s", stagingPath, ferr)
		} else {
			tierID = footer.Tier
		}
	}
	_ = f.Close()
	if err != nil {
		block.Release()
		logger.Errorf("Read staging file %s: %s", stagingPath, err)
		return nil, 0
	}
	if !store.isPendingValid(key) {
		block.Release()
		logger.Debugf("Key %s is not needed, drop it", key)
		return nil, 0
	}
	store.stageBlockDelay.Add(time.Since(item.ts).Seconds())
	return block, tierID
}

// Both immediate and delayed writeback transfer the job, upload slot and
// pending item to this function. Only the slot can be released before cleanup.
func (store *cachedStore) uploadStagedBlock(ctx context.Context, item *pendingItem, block *Page) {
	blen := len(block.Data)
	var uploads uploadGroup
	err := store.upload(ctx, item.key, block, nil, &uploads)
	<-store.currentUpload

	// Keep the uploader available for other keys while a timed-out PUT
	// finishes. Fall back to waiting here if all cleanup slots are busy.
	if uploads.active.Load() != 0 {
		select {
		case store.lateWritebacks <- struct{}{}:
			go func() {
				defer func() { <-store.lateWritebacks }()
				uploads.Wait()
				store.finishWriteback(item, blen, err)
			}()
			return
		default:
		}
	}
	uploads.Wait()
	store.finishWriteback(item, blen, err)
}

func (store *cachedStore) finishWriteback(item *pendingItem, blen int, err error) {
	defer store.jobs.RUnlock()
	defer item.uploading.Store(false)
	key, stagingPath := item.key, item.fpath
	// A late PUT can recreate a removed block even after a successful retry.
	if !store.isPendingValid(key) {
		if err := store.delete(key, true); err != nil {
			logger.Warnf("remove abandoned block %s: %s", key, err)
		}
	} else if err == nil {
		store.bcache.uploaded(key, blen)
		store.removePending(key)
		if err := store.bcache.removeStage(key); err != nil {
			logger.Warnf("failed to remove stage %s, in upload staging file", stagingPath)
		}
	}
}

func (store *cachedStore) trackStaging(key, stagingPath string, added time.Time) *pendingItem {
	store.pendingMutex.Lock()
	item := store.pendingKeys[key]
	if item == nil {
		item = &pendingItem{key, stagingPath, added, atomic.Bool{}}
		store.pendingKeys[key] = item
	}
	store.pendingMutex.Unlock()
	return item
}

func (store *cachedStore) addDelayedStaging(key, stagingPath string, added time.Time, force bool) bool {
	item := store.trackStaging(key, stagingPath, added)
	if force || store.canUpload() && time.Since(added) > store.conf.UploadDelay {
		if item.uploading.CompareAndSwap(false, true) {
			select {
			case store.pendingCh <- item:
				return true
			default:
				item.uploading.Store(false)
			}
		} else {
			return true
		}
	}
	return false
}

func (store *cachedStore) removePending(key string) {
	store.pendingMutex.Lock()
	delete(store.pendingKeys, key)
	store.pendingMutex.Unlock()
}

func (store *cachedStore) isPendingValid(key string) bool {
	store.pendingMutex.Lock()
	defer store.pendingMutex.Unlock()
	_, ok := store.pendingKeys[key]
	return ok
}

func (store *cachedStore) scanDelayedStaging() {
	if !store.canUpload() {
		return
	}
	cutoff := time.Now().Add(-store.conf.UploadDelay)
	store.pendingMutex.Lock()
	defer store.pendingMutex.Unlock()
	for _, item := range store.pendingKeys {
		store.pendingMutex.Unlock()
		if item.ts.Before(cutoff) && item.uploading.CompareAndSwap(false, true) {
			store.pendingCh <- item
		}
		store.pendingMutex.Lock()
	}
}

func (store *cachedStore) uploader() {
	for item := range store.pendingCh {
		if !store.beginJob() {
			continue
		}
		block, tierID := store.readStagingFile(item)
		if block == nil {
			item.uploading.Store(false)
			store.jobs.RUnlock()
			continue
		}
		ctx := context.WithValue(context.Background(), object.TierKey{}, tierID)
		store.currentUpload <- struct{}{}
		store.uploadStagedBlock(ctx, item, block)
	}
}

func (store *cachedStore) canUpload() bool {
	if store.startHour == store.endHour {
		return true
	}
	h := time.Now().Hour()
	return store.startHour < store.endHour && h >= store.startHour && h < store.endHour ||
		store.startHour > store.endHour && (h >= store.startHour || h < store.endHour)
}

func (store *cachedStore) NewReader(id uint64, length int) Reader {
	return sliceForRead(id, length, store)
}

func (store *cachedStore) NewWriter(id uint64, tierID uint8) Writer {
	return sliceForWrite(id, store, tierID)
}

func (store *cachedStore) Remove(id uint64, length int) error {
	r := sliceForRead(id, length, store)
	return r.remove(false)
}

// blockIndexes returns the indexes of the blocks overlapping parts, in
// ascending order and without duplicates. Empty parts select the whole object.
func (s *rSlice) blockIndexes(parts []Range) []int {
	if s.length <= 0 {
		return nil
	}
	if len(parts) == 0 {
		parts = []Range{{Len: uint32(s.length)}}
	}
	var indexes []int
	next := 0
	for _, p := range parts {
		if p.Len == 0 || int(p.Off) >= s.length {
			continue
		}
		end := min(int(p.Off)+int(p.Len), s.length)
		// next skips the blocks already collected for an earlier part
		first := max(int(p.Off)/s.store.conf.BlockSize, next)
		last := (end - 1) / s.store.conf.BlockSize
		for i := first; i <= last; i++ {
			indexes = append(indexes, i)
		}
		next = max(next, last+1)
	}
	return indexes
}

func (store *cachedStore) FillCache(id uint64, size uint32, parts []Range) error {
	r := sliceForRead(id, int(size), store)
	var err error
	for _, i := range r.blockIndexes(parts) {
		k := r.key(i)
		if _, existed := store.bcache.exist(k); existed { // already cached
			continue
		}
		size := parseObjOrigSize(k)
		if size == 0 || size > store.conf.BlockSize {
			logger.Warnf("Invalid size: %s %d", k, size)
			continue
		}
		if shared, e := store.group.TryPiggyback(k); shared != nil {
			if e == nil {
				store.bcache.cache(k, shared, true, !store.conf.OSCache)
				shared.Release()
				continue
			}
			shared.Release()
		}
		p := NewOffPage(size)
		if e := store.load(context.TODO(), k, p, true, true); e != nil {
			logger.Warnf("Failed to load key: %s %s", k, e)
			err = e
		}
		p.Release()
	}
	return err
}

func (store *cachedStore) EvictCache(id uint64, size uint32, parts []Range) error {
	r := sliceForRead(id, int(size), store)
	for _, i := range r.blockIndexes(parts) {
		store.bcache.remove(r.key(i), false)
	}
	return nil
}

func (store *cachedStore) CheckCache(id uint64, size uint32, parts []Range, handler func(exists bool, loc string, size int)) error {
	r := sliceForRead(id, int(size), store)
	var loc string
	var existed bool
	for _, i := range r.blockIndexes(parts) {
		loc, existed = store.bcache.exist(r.key(i))
		if handler != nil {
			handler(existed, loc, r.blockSize(i))
		}
	}
	return nil
}

func (store *cachedStore) UsedMemory() int64 {
	return store.bcache.usedMemory()
}

func (store *cachedStore) UpdateLimit(upload, download int64) {
	if upload = upload * 1e6 / 8; upload != store.conf.UploadLimit {
		logger.Infof("Upload limit changed from %d to %d", store.conf.UploadLimit, upload)
		store.conf.UploadLimit = upload
		if upload > 0 {
			store.upLimit = ratelimit.NewBucketWithRate(float64(upload)*0.85, upload/10)
		} else {
			store.upLimit = nil
		}
	}
	if download = download * 1e6 / 8; download != store.conf.DownloadLimit {
		logger.Infof("Download limit changed from %d to %d", store.conf.DownloadLimit, download)
		store.conf.DownloadLimit = download
		if download > 0 {
			store.downLimit = ratelimit.NewBucketWithRate(float64(download)*0.85, download/10)
		} else {
			store.downLimit = nil
		}
	}
}

// Always admit a job before acquiring an upload slot. Shutdown waits for
// jobs first, so they can still submit their final requests.
func (store *cachedStore) beginJob() bool {
	store.jobs.RLock()
	if store.closed {
		store.jobs.RUnlock()
		return false
	}
	return true
}

// beginRequest pairs with RUnlock in the backend goroutine, not the timeout caller.
func (store *cachedStore) beginRequest() bool {
	store.requests.RLock()
	if store.closed {
		store.requests.RUnlock()
		return false
	}
	return true
}

// CanRestart checks for work that could stall the FUSE handoff. It does
// not stop admission; Shutdown still has to drain newly started work.
func CanRestart(store ChunkStore) bool {
	s, ok := store.(*cachedStore)
	if !ok {
		return true
	}
	if !s.jobs.TryLock() {
		return false
	}
	defer s.jobs.Unlock()
	if s.closed || !s.requests.TryLock() {
		return false
	}
	s.requests.Unlock()
	return true
}

// Drain waits for started jobs and their requests without closing the store.
// The caller must stop producing new work before relying on this barrier.
func Drain(store ChunkStore) {
	if s, ok := store.(*cachedStore); ok {
		s.drain(false)
	}
}

func (s *cachedStore) drain(shutdown bool) {
	s.jobs.Lock()
	s.requests.Lock()
	if shutdown {
		s.closed = true
	}
	s.requests.Unlock()
	s.jobs.Unlock()
}

// Shutdown drains jobs before stopping requests, since cleanup itself
// submits DELETEs. Call after shutting down the metadata session.
func Shutdown(store ChunkStore) {
	s, ok := store.(*cachedStore)
	if !ok {
		object.Shutdown(store.BlobStorage())
		return
	}
	s.shutdown.Do(func() {
		s.drain(true)
		object.Shutdown(s.storage)
	})
}

func (store *cachedStore) BlobStorage() object.ObjectStorage {
	return store.storage
}

var _ ChunkStore = (*cachedStore)(nil)
