/*
 * JuiceFS, Copyright 2024 Juicedata, Inc.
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

package meta

import (
	"encoding/json"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/dustin/go-humanize"
	"github.com/pkg/errors"
)

// stat of dir
type dirStat struct {
	length int64
	space  int64
	inodes int64
}

const (
	DirQuotaType = iota
	UserQuotaType
	GroupQuotaType
	AllQuotaType
)

type Quota struct {
	MaxSpace, MaxInodes   int64
	UsedSpace, UsedInodes int64
	newSpace, newInodes   int64
}

type iQuota struct {
	qtype uint32
	qkey  uint64 // ino/uid/gid
	quota *Quota
}

// Returns true if it will exceed the quota limit
func (q *Quota) check(space, inodes int64) bool {
	if space > 0 {
		max := atomic.LoadInt64(&q.MaxSpace)
		if max > 0 && atomic.LoadInt64(&q.UsedSpace)+atomic.LoadInt64(&q.newSpace)+space > max {
			return true
		}
	}
	if inodes > 0 {
		max := atomic.LoadInt64(&q.MaxInodes)
		if max > 0 && atomic.LoadInt64(&q.UsedInodes)+atomic.LoadInt64(&q.newInodes)+inodes > max {
			return true
		}
	}
	return false
}

func (q *Quota) update(space, inodes int64) {
	atomic.AddInt64(&q.newSpace, space)
	atomic.AddInt64(&q.newInodes, inodes)
}

func (q *Quota) snap() Quota {
	return Quota{
		MaxSpace:   atomic.LoadInt64(&q.MaxSpace),
		MaxInodes:  atomic.LoadInt64(&q.MaxInodes),
		UsedSpace:  atomic.LoadInt64(&q.UsedSpace),
		UsedInodes: atomic.LoadInt64(&q.UsedInodes),
		newSpace:   atomic.LoadInt64(&q.newSpace),
		newInodes:  atomic.LoadInt64(&q.newInodes),
	}
}

// not thread safe
func (q *Quota) sanitize() {
	if q.UsedSpace < 0 {
		q.UsedSpace = 0
	}
	if q.MaxSpace > 0 && q.MaxSpace < q.UsedSpace {
		q.MaxSpace = q.UsedSpace
	}
	if q.UsedInodes < 0 {
		q.UsedInodes = 0
	}
	if q.MaxInodes > 0 && q.MaxInodes < q.UsedInodes {
		q.MaxInodes = q.UsedInodes
	}
}

func (m *baseMeta) parallelSyncDirStat(ctx Context, inos map[Ino]bool) *sync.WaitGroup {
	var wg sync.WaitGroup
	for i := range inos {
		wg.Add(1)
		go func(ino Ino) {
			defer wg.Done()
			_, st := m.en.doSyncDirStat(ctx, ino)
			if st != 0 && st != syscall.ENOENT {
				logger.Warnf("sync dir stat for %d: %s", ino, st)
			}
		}(i)
	}
	return &wg
}

func (m *baseMeta) groupBatch(batch map[Ino]dirStat, size int) [][]Ino {
	var inos []Ino
	for ino := range batch {
		inos = append(inos, ino)
	}
	sort.Slice(inos, func(i, j int) bool {
		return inos[i] < inos[j]
	})
	var batches [][]Ino
	for i := 0; i < len(inos); i += size {
		end := i + size
		if end > len(inos) {
			end = len(inos)
		}
		batches = append(batches, inos[i:end])
	}
	return batches
}

func (m *baseMeta) calcDirStat(ctx Context, ino Ino) (*dirStat, syscall.Errno) {
	var entries []*Entry
	if eno := m.en.doReaddir(ctx, ino, 1, &entries, -1); eno != 0 {
		return nil, eno
	}

	stat := new(dirStat)
	for _, e := range entries {
		if ctx.Canceled() {
			return nil, syscall.EINTR
		}
		stat.inodes += 1
		var l uint64
		if e.Attr.Typ == TypeFile {
			l = e.Attr.Length
		}
		stat.length += int64(l)
		stat.space += align4K(l)
	}
	return stat, 0
}

func (m *baseMeta) GetDirStat(ctx Context, inode Ino) (stat *dirStat, st syscall.Errno) {
	stat, st = m.en.doGetDirStat(ctx, m.checkRoot(inode), !m.conf.ReadOnly)
	if st != 0 {
		return
	}
	if stat == nil {
		stat, st = m.calcDirStat(ctx, inode)
	} else {
		m.dirStatsLock.RLock()
		pending := m.dirStats[inode]
		m.dirStatsLock.RUnlock()
		stat.length += pending.length
		stat.space += pending.space
		stat.inodes += pending.inodes
	}
	return
}

func (m *baseMeta) updateDirStat(ctx Context, ino Ino, length, space, inodes int64) {
	if !m.getFormat().DirStats {
		return
	}
	m.dirStatsLock.Lock()
	defer m.dirStatsLock.Unlock()
	stat := m.dirStats[ino]
	stat.length += length
	stat.inodes += inodes
	stat.space += space
	if stat == (dirStat{}) {
		delete(m.dirStats, ino)
	} else {
		m.dirStats[ino] = stat
	}
}

func (m *baseMeta) updateParentStat(ctx Context, inode, parent Ino, nlink uint32, length, space int64) {
	if length == 0 && space == 0 {
		return
	}
	m.en.updateStats(space, 0)
	// an open file without links belongs to no directory until Link charges its full length
	if !m.getFormat().DirStats || nlink == 0 {
		return
	}
	if parent > 0 {
		m.updateDirStat(ctx, parent, length, space, 0)
		m.updateDirQuota(ctx, parent, space, 0)
		return
	}
	update := func() {
		for p, v := range m.en.doGetParents(ctx, inode) {
			m.updateDirStat(ctx, p, length*int64(v), space*int64(v), 0)
			m.updateDirQuota(ctx, p, space*int64(v), 0)
		}
	}
	// Replay must apply the update before the next entry, e.g. a DIRSTAT resync.
	if m.replay.Load() != nil {
		update()
	} else {
		go update()
	}
}

func (m *baseMeta) flushDirStat(ctx Context) {
	defer m.sessWG.Done()
	period := 1 * time.Second
	if m.conf.DirStatFlushPeriod != 0 {
		period = m.conf.DirStatFlushPeriod
	}

	ticker := time.NewTicker(period)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			m.doFlushDirStat()
		}
	}
}

func (m *baseMeta) doFlushDirStat() {
	if !m.getFormat().DirStats {
		return
	}
	m.dirStatsFlushLock.Lock()
	defer m.dirStatsFlushLock.Unlock()
	m.flushDirStatLocked()
}

// syncDirStat flushes pending updates before recalculating the stat of ino,
// so that they are not added again on top of the recalculated value.
func (m *baseMeta) syncDirStat(ctx Context, ino Ino) (*dirStat, syscall.Errno) {
	m.dirStatsFlushLock.Lock()
	defer m.dirStatsFlushLock.Unlock()
	m.flushDirStatLocked()
	return m.en.doSyncDirStat(ctx, ino)
}

func (m *baseMeta) flushDirStatLocked() {
	m.dirStatsLock.Lock()
	if len(m.dirStats) == 0 {
		m.dirStatsLock.Unlock()
		return
	}
	stats := m.dirStats
	m.dirStats = make(map[Ino]dirStat)
	m.dirStatsLock.Unlock()
	err := m.en.doUpdateDirStat(Background(), stats)
	if err != nil {
		logger.Errorf("update dir stat failed: %v", err)
	}
}

func (m *baseMeta) flushStats(ctx Context) {
	defer m.sessWG.Done()
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			m.doFlushStats()
		}
	}
}

func (m *baseMeta) doFlushStats() {
	m.fsStatsLock.Lock()
	m.en.doFlushStats()
	m.fsStatsLock.Unlock()
}

func (m *baseMeta) syncVolumeStat(ctx Context, used, inodes int64) error {
	return m.en.doSyncVolumeStat(ctx, used, inodes)
}

func (m *baseMeta) checkQuota(ctx Context, space, inodes int64, uid, gid uint32, parents ...Ino) syscall.Errno {
	if m.replay.Load() != nil || (space <= 0 && inodes <= 0) {
		return 0
	}
	if m.checkUserQuota(ctx, uint64(uid), space, inodes) {
		return syscall.EDQUOT
	}
	if m.checkGroupQuota(ctx, uint64(gid), space, inodes) {
		return syscall.EDQUOT
	}

	format := m.getFormat()
	if space > 0 && format.Capacity > 0 && atomic.LoadInt64(&m.usedSpace)+atomic.LoadInt64(&m.newSpace)+space > int64(format.Capacity) {
		return syscall.ENOSPC
	}
	if inodes > 0 && format.Inodes > 0 && atomic.LoadInt64(&m.usedInodes)+atomic.LoadInt64(&m.newInodes)+inodes > int64(format.Inodes) {
		return syscall.ENOSPC
	}
	if !format.DirStats {
		return 0
	}
	for _, ino := range parents {
		if m.checkDirQuota(ctx, ino, space, inodes) {
			return syscall.EDQUOT
		}
	}
	return 0
}

func (m *baseMeta) loadQuotas() {
	format := m.getFormat()
	if !format.DirStats && !format.UserGroupQuota {
		return
	}
	m.quotasFlushLock.Lock()
	defer m.quotasFlushLock.Unlock()

	dirQuotas, userQuotas, groupQuotas, err := m.en.doLoadQuotas(Background())
	if err != nil {
		logger.Warnf("Load quotas: %s", err)
		return
	}
	m.quotaMu.Lock()
	defer m.quotaMu.Unlock()

	m.syncQuotaMaps(m.dirQuotas, dirQuotas, "inode")
	m.syncQuotaMaps(m.userQuotas, userQuotas, "user")
	m.syncQuotaMaps(m.groupQuotas, groupQuotas, "group")
}

func (m *baseMeta) syncQuotaMaps(existing map[uint64]*Quota, loaded map[uint64]*Quota, quotaType string) {
	// add new or update existing
	for key, q := range loaded {
		logger.Debugf("Load quotas got %s %d -> %+v", quotaType, key, q)
		if quota, ok := existing[key]; ok {
			atomic.SwapInt64(&quota.MaxSpace, q.MaxSpace)
			atomic.SwapInt64(&quota.MaxInodes, q.MaxInodes)
			atomic.SwapInt64(&quota.UsedSpace, q.UsedSpace)
			atomic.SwapInt64(&quota.UsedInodes, q.UsedInodes)
		} else {
			existing[key] = q
		}
	}
	// delete that are not in loaded
	if quotaType == "inode" {
		for key := range existing {
			if _, ok := loaded[key]; !ok {
				logger.Infof("Quota for %s %d is deleted", quotaType, key)
				delete(existing, key)
			}
		}
	}
}

func (m *baseMeta) getDirParent(ctx Context, inode Ino) (Ino, syscall.Errno) {
	m.parentMu.Lock()
	parent, ok := m.dirParents[inode]
	m.parentMu.Unlock()
	if ok {
		return parent, 0
	}
	logger.Debugf("Get directory parent of inode %d: cache miss", inode)
	var attr Attr
	st := m.GetAttr(ctx, inode, &attr)
	return attr.Parent, st
}

// get inode of the first parent (or myself) with quota
func (m *baseMeta) getQuotaParent(ctx Context, inode Ino) (Ino, *Quota) {
	if !m.getFormat().DirStats {
		return 0, nil
	}
	var q *Quota
	var st syscall.Errno
	for {
		m.quotaMu.RLock()
		q = m.dirQuotas[uint64(inode)]
		m.quotaMu.RUnlock()
		if q != nil {
			return inode, q
		}
		if inode <= RootInode {
			break
		}
		lastInode := inode
		if inode, st = m.getDirParent(ctx, inode); st != 0 {
			logger.Warnf("Get directory parent of inode %d: %s", lastInode, st)
			break
		}
	}
	return 0, nil
}

func (m *baseMeta) checkDirQuota(ctx Context, inode Ino, space, inodes int64) bool {
	if m.replay.Load() != nil || !m.getFormat().DirStats {
		return false
	}
	var q *Quota
	var st syscall.Errno
	for {
		m.quotaMu.RLock()
		q = m.dirQuotas[uint64(inode)]
		m.quotaMu.RUnlock()
		if q != nil && q.check(space, inodes) {
			return true
		}
		if inode <= RootInode {
			break
		}
		lastInode := inode
		if inode, st = m.getDirParent(ctx, inode); st != 0 {
			logger.Warnf("Get directory parent of inode %d: %s", lastInode, st)
			break
		}
	}
	return false
}

func (m *baseMeta) checkUserQuota(ctx Context, uid uint64, space, inodes int64) bool {
	if m.replay.Load() != nil || !m.getFormat().UserGroupQuota {
		return false
	}

	var q *Quota
	m.quotaMu.RLock()
	q, ok := m.userQuotas[uid]
	m.quotaMu.RUnlock()

	if !ok {
		return false
	}
	return q.check(space, inodes)
}

func (m *baseMeta) checkGroupQuota(ctx Context, gid uint64, space, inodes int64) bool {
	if m.replay.Load() != nil || !m.getFormat().UserGroupQuota {
		return false
	}

	var q *Quota
	m.quotaMu.RLock()
	q, ok := m.groupQuotas[gid]
	m.quotaMu.RUnlock()

	if !ok {
		return false
	}
	return q.check(space, inodes)
}

func (m *baseMeta) updateDirQuota(ctx Context, inode Ino, space, inodes int64) {
	if !m.getFormat().DirStats {
		return
	}
	var q *Quota
	var st syscall.Errno
	for {
		m.quotaMu.RLock()
		q = m.dirQuotas[uint64(inode)]
		m.quotaMu.RUnlock()
		if q != nil {
			q.update(space, inodes)
		}
		if inode <= RootInode {
			break
		}
		lastInode := inode
		if inode, st = m.getDirParent(ctx, inode); st != 0 {
			logger.Warnf("Get directory parent of inode %d: %s", lastInode, st)
			break
		}
	}
}

func (m *baseMeta) updateUserGroupStat(ctx Context, uid, gid uint32, space, inodes int64) {
	if !m.getFormat().UserGroupQuota {
		return
	}
	if space == 0 && inodes == 0 {
		return
	}
	m.quotaMu.Lock()
	if uq := m.userQuotas[uint64(uid)]; uq != nil {
		uq.update(space, inodes)
	} else {
		m.userQuotas[uint64(uid)] = &Quota{
			UsedSpace:  0,
			UsedInodes: 0,
			MaxSpace:   -1, // No limit
			MaxInodes:  -1,
			newSpace:   space,
			newInodes:  inodes,
		}
	}
	if gq := m.groupQuotas[uint64(gid)]; gq != nil {
		gq.update(space, inodes)
	} else {
		m.groupQuotas[uint64(gid)] = &Quota{
			UsedSpace:  0,
			UsedInodes: 0,
			MaxSpace:   -1, // No limit
			MaxInodes:  -1,
			newSpace:   space,
			newInodes:  inodes,
		}
	}
	m.quotaMu.Unlock()
}

func (m *baseMeta) flushQuotas(ctx Context) {
	defer m.sessWG.Done()
	ticker := time.NewTicker(3 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			m.doFlushQuotas()
		}
	}
}

func (m *baseMeta) collectQuotas(qtype uint32, quotas map[uint64]*Quota) []*iQuota {
	var result []*iQuota
	for key, q := range quotas {
		newSpace := atomic.LoadInt64(&q.newSpace)
		newInodes := atomic.LoadInt64(&q.newInodes)
		if newSpace != 0 || newInodes != 0 {
			result = append(result, &iQuota{
				qtype: qtype,
				qkey:  key,
				quota: &Quota{newSpace: newSpace, newInodes: newInodes},
			})
		}
	}
	return result
}

func (m *baseMeta) updateQuota(q *Quota, newSpace, newInodes int64) {
	atomic.AddInt64(&q.newSpace, -newSpace)
	atomic.AddInt64(&q.UsedSpace, newSpace)
	atomic.AddInt64(&q.newInodes, -newInodes)
	atomic.AddInt64(&q.UsedInodes, newInodes)
}

func (m *baseMeta) doFlushQuotas() {
	if !m.getFormat().DirStats && !m.getFormat().UserGroupQuota {
		return
	}
	m.quotasFlushLock.Lock()
	defer m.quotasFlushLock.Unlock()

	var allQuotas []*iQuota
	m.quotaMu.RLock()
	allQuotas = append(allQuotas, m.collectQuotas(DirQuotaType, m.dirQuotas)...)
	allQuotas = append(allQuotas, m.collectQuotas(UserQuotaType, m.userQuotas)...)
	allQuotas = append(allQuotas, m.collectQuotas(GroupQuotaType, m.groupQuotas)...)
	m.quotaMu.RUnlock()

	if len(allQuotas) == 0 {
		return
	}
	if err := m.en.doFlushQuotas(Background(), allQuotas); err != nil {
		logger.Warnf("Flush quotas: %s", err)
		return
	}
	m.quotaMu.Lock()
	for _, snap := range allQuotas {
		var q *Quota
		switch snap.qtype {
		case DirQuotaType:
			q = m.dirQuotas[snap.qkey]
		case UserQuotaType:
			q = m.userQuotas[snap.qkey]
		case GroupQuotaType:
			q = m.groupQuotas[snap.qkey]
		}
		if q != nil {
			m.updateQuota(q, snap.quota.newSpace, snap.quota.newInodes)
		}
	}
	m.quotaMu.Unlock()

}

func (m *baseMeta) HandleQuota(ctx Context, cmd uint8, qkey string, qtype uint32, quotas map[string]*Quota, strict, repair bool, create bool) error {
	var inode Ino
	var dpath string
	var key uint64

	if qtype == DirQuotaType && cmd != QuotaList {
		dpath = qkey
		if st := m.resolve(ctx, dpath, &inode, create); st != 0 {
			return fmt.Errorf("resolve dir %s: %w", dpath, st)
		}
		if inode.IsTrash() {
			return errors.New("no quota for any trash directory")
		}
		key = uint64(inode)
	} else if qtype == UserQuotaType || qtype == GroupQuotaType {
		if cmd == QuotaCheck && (qkey == "" || repair) {
			qtype = AllQuotaType
		} else {
			id, err := strconv.ParseUint(qkey, 10, 64)
			if err != nil {
				return fmt.Errorf("parse quota key %q: %s: %w", qkey, err, syscall.EINVAL)
			}
			key = id
		}
	}

	switch cmd {
	case QuotaSet:
		return m.handleQuotaSet(ctx, qtype, key, dpath, quotas, strict)
	case QuotaGet:
		return m.handleQuotaGet(ctx, qtype, key, dpath, quotas)
	case QuotaDel:
		return m.en.doDelQuota(ctx, qtype, key)
	case QuotaList:
		return m.handleQuotaList(ctx, qtype, key, quotas)
	case QuotaCheck:
		return m.handleQuotaCheck(ctx, qtype, key, dpath, strict, repair, quotas)
	default:
		return fmt.Errorf("invalid quota command: %d: %w", cmd, syscall.EINVAL)
	}
}

// quotaEnableFormat changes only the requested feature in the stored document.
// Keeping unknown JSON fields avoids dropping settings written by newer clients.
func quotaEnableFormat(body []byte, expected *Format, qtype uint32) (*Format, []byte, error) {
	if len(body) == 0 {
		return nil, nil, ErrNotFormatted
	}
	var format Format
	if err := json.Unmarshal(body, &format); err != nil {
		return nil, nil, err
	}
	if format.UUID != expected.UUID || format.Name != expected.Name {
		return nil, nil, errors.New("volume changed while enabling quota")
	}
	if err := format.CheckVersion(); err != nil {
		return nil, nil, err
	}
	var field string
	switch qtype {
	case DirQuotaType:
		if format.DirStats {
			return &format, nil, nil
		}
		field, format.DirStats = "DirStats", true
	case UserQuotaType, GroupQuotaType:
		if format.UserGroupQuota {
			return &format, nil, nil
		}
		field, format.UserGroupQuota = "UserGroupQuota", true
	default:
		return nil, nil, syscall.EINVAL
	}
	var document map[string]json.RawMessage
	if err := json.Unmarshal(body, &document); err != nil {
		return nil, nil, err
	}
	if document == nil {
		return nil, nil, errors.New("invalid stored format")
	}
	for key := range document {
		if strings.EqualFold(key, field) {
			delete(document, key)
		}
	}
	document[field] = json.RawMessage("true")
	data, err := json.Marshal(document)
	return &format, data, err
}

func (m *baseMeta) enableQuota(ctx Context, qtype uint32) (bool, error) {
	m.quotaEnableMu.Lock()
	defer m.quotaEnableMu.Unlock()
	format, changed, err := m.en.doEnableQuota(ctx, qtype)
	if err == nil {
		// Leave unrelated cached settings for reloadFormat and its callbacks.
		for {
			current := m.getFormat()
			updated := current.Clone()
			if qtype == DirQuotaType {
				updated.DirStats = format.DirStats
			} else {
				updated.UserGroupQuota = format.UserGroupQuota
			}
			if m.fmt.CompareAndSwap(current, updated) {
				break
			}
		}
	}
	return changed, err
}

func (m *baseMeta) handleQuotaSet(ctx Context, qtype uint32, key uint64, dpath string, quotas map[string]*Quota, strict bool) error {
	format := m.getFormat()
	var quota *Quota
	var scan bool = false
	switch qtype {
	case DirQuotaType:
		if !format.DirStats {
			if _, err := m.enableQuota(ctx, qtype); err != nil {
				return fmt.Errorf("enable dir stats: %s (%w)", err, syscall.EIO)
			}
		}
		quota = quotas[dpath]
	case UserQuotaType, GroupQuotaType:
		if !format.UserGroupQuota {
			scan = true
			if _, err := m.enableQuota(ctx, qtype); err != nil {
				return fmt.Errorf("enable user group quota: %s (%w)", err, syscall.EIO)
			}
		}
		quota = quotas[fmt.Sprintf("%d", key)]
	}
	if quota == nil {
		return nil
	}

	created, err := m.en.doSetQuota(ctx, qtype, uint64(key), &Quota{
		MaxSpace:   quota.MaxSpace,
		MaxInodes:  quota.MaxInodes,
		UsedSpace:  -1,
		UsedInodes: -1,
	})
	if err != nil {
		return err
	}
	if created && qtype == DirQuotaType {
		return m.calcDirQuotaUsage(ctx, Ino(key), dpath, strict)
	} else if scan && (qtype == UserQuotaType || qtype == GroupQuotaType) {
		return m.ScanUserGroupUsage(ctx)
	} else {
		return nil
	}
}

func (m *baseMeta) calcDirQuotaUsage(ctx Context, ino Ino, dpath string, strict bool) error {
	wrapErr := func(e error) error {
		return errors.Wrapf(e, "set quota usage for file(%s), please repair it later", dpath)
	}

	var sum Summary
	if st := m.GetSummary(ctx, ino, &sum, true, strict); st != 0 {
		return wrapErr(st)
	}

	_, err := m.en.doSetQuota(ctx, DirQuotaType, uint64(ino), &Quota{
		UsedSpace:  int64(sum.Size) - align4K(0),
		UsedInodes: int64(sum.Dirs+sum.Files) - 1,
		MaxSpace:   -1,
		MaxInodes:  -1,
	})
	if err != nil {
		return wrapErr(err)
	}
	return nil
}

func (m *baseMeta) ScanUserGroupUsage(ctx Context) error {
	userUsage, groupUsage, err := m.scanGlobalUserGroupUsage(ctx)
	if err != nil {
		return fmt.Errorf("scan global user group usage: %v", err)
	}

	var userQuotasSnapshot map[uint64]*Quota
	var groupQuotasSnapshot map[uint64]*Quota

	m.quotaMu.Lock()
	// Reset user and group quotas
	m.userQuotas = make(map[uint64]*Quota)
	m.groupQuotas = make(map[uint64]*Quota)
	for uid, usage := range userUsage {
		m.userQuotas[uid] = &Quota{
			MaxSpace:   -1,
			MaxInodes:  -1,
			UsedSpace:  int64(usage.Size),
			UsedInodes: int64(usage.Files),
		}
	}
	for gid, usage := range groupUsage {
		m.groupQuotas[gid] = &Quota{
			MaxSpace:   -1,
			MaxInodes:  -1,
			UsedSpace:  int64(usage.Size),
			UsedInodes: int64(usage.Files),
		}
	}

	userQuotasSnapshot = make(map[uint64]*Quota)
	for uid, quota := range m.userQuotas {
		userQuotasSnapshot[uid] = &Quota{
			MaxSpace:   atomic.LoadInt64(&quota.MaxSpace),
			MaxInodes:  atomic.LoadInt64(&quota.MaxInodes),
			UsedSpace:  atomic.LoadInt64(&quota.UsedSpace),
			UsedInodes: atomic.LoadInt64(&quota.UsedInodes),
		}
	}

	groupQuotasSnapshot = make(map[uint64]*Quota)
	for gid, quota := range m.groupQuotas {
		groupQuotasSnapshot[gid] = &Quota{
			MaxSpace:   atomic.LoadInt64(&quota.MaxSpace),
			MaxInodes:  atomic.LoadInt64(&quota.MaxInodes),
			UsedSpace:  atomic.LoadInt64(&quota.UsedSpace),
			UsedInodes: atomic.LoadInt64(&quota.UsedInodes),
		}
	}
	m.quotaMu.Unlock()

	for uid, quota := range userQuotasSnapshot {
		_, err := m.en.doSetQuota(ctx, UserQuotaType, uid, quota)
		if err != nil {
			logger.Warnf("Failed to save user quota for uid %d: %v", uid, err)
		}
	}

	for gid, quota := range groupQuotasSnapshot {
		_, err := m.en.doSetQuota(ctx, GroupQuotaType, gid, quota)
		if err != nil {
			logger.Warnf("Failed to save group quota for gid %d: %v", gid, err)
		}
	}

	return nil
}

func (m *baseMeta) scanGlobalUserGroupUsage(ctx Context) (map[uint64]*Summary, map[uint64]*Summary, error) {
	userUsage := make(map[uint64]*Summary)
	groupUsage := make(map[uint64]*Summary)

	processedFiles := make(map[Ino]bool)
	visitedDirs := make(map[Ino]bool)

	dirQueue := []Ino{RootInode}
	if m.getFormat().TrashDays > 0 {
		var trashAttr Attr
		if st := m.en.doGetAttr(ctx, TrashInode, &trashAttr); st == 0 {
			dirQueue = append(dirQueue, TrashInode)
		}
	}

	for len(dirQueue) > 0 {
		currentDir := dirQueue[0]
		dirQueue = dirQueue[1:]

		var entries []*Entry
		visitedDirs[currentDir] = true
		err := m.en.doReaddir(ctx, currentDir, 1, &entries, -1)
		if err != 0 {
			logger.Warnf("readdir %d: %s", currentDir, err)
			continue
		}

		for _, e := range entries {
			if string(e.Name) == "." || string(e.Name) == ".." {
				continue
			}

			uid, gid := uint64(e.Attr.Uid), uint64(e.Attr.Gid)

			if userUsage[uid] == nil {
				userUsage[uid] = &Summary{}
			}
			if groupUsage[gid] == nil {
				groupUsage[gid] = &Summary{}
			}

			var space int64
			var inodes int64
			if e.Attr.Typ == TypeFile {
				if e.Attr.Nlink > 1 {
					if processedFiles[e.Inode] {
						space = 0
						inodes = 0
					} else {
						space = align4K(e.Attr.Length)
						inodes = 1
						processedFiles[e.Inode] = true
					}
				} else {
					space = align4K(e.Attr.Length)
					inodes = 1
				}
			} else if e.Attr.Typ == TypeDirectory {
				space = align4K(0)
				inodes = 1
				userUsage[uid].Dirs++
				groupUsage[gid].Dirs++
				if !visitedDirs[e.Inode] {
					dirQueue = append(dirQueue, e.Inode)
				}
			}

			userUsage[uid].Size += uint64(space)
			userUsage[uid].Files += uint64(inodes)
			groupUsage[gid].Size += uint64(space)
			groupUsage[gid].Files += uint64(inodes)

		}
	}

	if err := m.en.doScanSustainedInodes(ctx, func(uid, gid uint32, length uint64) error {
		u, g := uint64(uid), uint64(gid)
		if userUsage[u] == nil {
			userUsage[u] = &Summary{}
		}
		if groupUsage[g] == nil {
			groupUsage[g] = &Summary{}
		}
		space := align4K(length)
		userUsage[u].Size += uint64(space)
		userUsage[u].Files++
		groupUsage[g].Size += uint64(space)
		groupUsage[g].Files++
		return nil
	}); err != nil {
		logger.Warnf("scan sustained inodes for user/group quota: %v", err)
	}

	return userUsage, groupUsage, nil
}

func (m *baseMeta) handleQuotaGet(ctx Context, qtype uint32, key uint64, dpath string, quotas map[string]*Quota) error {
	q, err := m.en.doGetQuota(ctx, qtype, key)
	if err != nil {
		return err
	}
	if q == nil {
		return nil
	}
	switch qtype {
	case DirQuotaType:
		quotas[dpath] = q
	case UserQuotaType:
		quotas[fmt.Sprintf("%d", key)] = q
	case GroupQuotaType:
		quotas[fmt.Sprintf("%d", key)] = q
	}
	return nil
}

func (m *baseMeta) handleQuotaList(ctx Context, qtype uint32, key uint64, quotas map[string]*Quota) error {
	dirQuotas, userQuotas, groupQuotas, err := m.en.doLoadQuotas(ctx)
	if err != nil {
		return err
	}

	match := func(targetType uint32, k uint64, v *Quota) bool {
		if v.MaxInodes == -1 && v.MaxSpace == -1 {
			return false
		}
		if qtype == AllQuotaType {
			return true
		}
		return qtype == targetType && k == key
	}

	for ino, quota := range dirQuotas {
		if !match(DirQuotaType, ino, quota) {
			continue
		}
		if ps := m.GetPaths(ctx, Ino(ino)); len(ps) > 0 {
			quotas[ps[0]] = quota
		} else {
			quotas[fmt.Sprintf("inode:%d", ino)] = quota
		}
	}
	for uid, quota := range userQuotas {
		if match(UserQuotaType, uid, quota) {
			quotas[fmt.Sprintf("uid:%d", uid)] = quota
		}
	}
	for gid, quota := range groupQuotas {
		if match(GroupQuotaType, gid, quota) {
			quotas[fmt.Sprintf("gid:%d", gid)] = quota
		}
	}
	return nil
}

func (m *baseMeta) handleQuotaCheck(ctx Context, qtype uint32, key uint64, dpath string, strict, repair bool, quotas map[string]*Quota) error {
	if qtype == AllQuotaType || qtype == UserQuotaType || qtype == GroupQuotaType {
		return m.checkUGUsage(ctx, qtype, key, repair, quotas)
	}
	return m.checkDirUsage(ctx, qtype, key, dpath, strict, repair, quotas)
}

func (m *baseMeta) checkDirUsage(ctx Context, qtype uint32, key uint64, dpath string, strict, repair bool, quotas map[string]*Quota) error {
	q, err := m.en.doGetQuota(ctx, qtype, key)
	if err != nil {
		return err
	}
	if q == nil {
		return fmt.Errorf("no quota for inode %d path %s", key, dpath)
	}

	var sum Summary
	if st := m.GetSummary(ctx, Ino(key), &sum, true, strict); st != 0 {
		return st
	}

	usedInodes := int64(sum.Dirs+sum.Files) - 1
	usedSpace := int64(sum.Size) - align4K(0) // quota ignore root dir

	if q.UsedInodes == usedInodes && q.UsedSpace == usedSpace {
		logger.Infof("quota of %s is consistent", dpath)
		quotas[dpath] = q
		return nil
	}

	logger.Warnf(
		"%s: quota(%s, %s) != summary(%s, %s)", dpath,
		humanize.Comma(q.UsedInodes), humanize.IBytes(uint64(q.UsedSpace)),
		humanize.Comma(usedInodes), humanize.IBytes(uint64(usedSpace)),
	)

	if repair {
		q.UsedInodes = usedInodes
		q.UsedSpace = usedSpace
		quotas[dpath] = q
		logger.Info("repairing...")
		_, err = m.en.doSetQuota(ctx, qtype, key, &Quota{
			MaxInodes:  -1,
			MaxSpace:   -1,
			UsedInodes: q.UsedInodes,
			UsedSpace:  q.UsedSpace,
		})
		return err
	}

	return fmt.Errorf("quota of %s is inconsistent, please repair it with --repair flag", dpath)
}

func (m *baseMeta) compareUGUsage(usageMap map[uint64]*Summary, quotaMap map[uint64]*Quota, qtype uint32, onlyID *uint64, retQuotas map[string]*Quota) bool {
	var hasErr bool
	idType := "uid"
	if qtype == GroupQuotaType {
		idType = "gid"
	}
	for id, usage := range usageMap {
		if onlyID != nil && id != *onlyID {
			continue
		}
		usedSpace := int64(usage.Size)
		usedInodes := int64(usage.Files)
		q, ok := quotaMap[id]
		if !ok {
			logger.Warnf("%s:%d: quota not found, actual usage(%s, %s)",
				idType, id, humanize.Comma(usedInodes), humanize.IBytes(uint64(usedSpace)))
			hasErr = true
			continue
		}
		if q.UsedInodes != usedInodes || q.UsedSpace != usedSpace {
			logger.Warnf("%s:%d: usage(%s, %s) != actual usage(%s, %s)",
				idType, id,
				humanize.Comma(q.UsedInodes), humanize.IBytes(uint64(q.UsedSpace)),
				humanize.Comma(usedInodes), humanize.IBytes(uint64(usedSpace)))
			hasErr = true
			continue
		}
		retQuotas[fmt.Sprintf("%s:%d", idType, id)] = q
	}
	for id, q := range quotaMap {
		if onlyID != nil && id != *onlyID {
			continue
		}
		if _, ok := usageMap[id]; ok {
			continue
		}
		if q.UsedInodes != 0 || q.UsedSpace != 0 {
			logger.Warnf("%s:%d: usage missing, but quota usage is (%s, %s)",
				idType, id, humanize.Comma(q.UsedInodes), humanize.IBytes(uint64(q.UsedSpace)))
			hasErr = true
		}
	}
	return hasErr
}

func (m *baseMeta) repairUsage(ctx Context, usageMap map[uint64]*Summary, quotaMap map[uint64]*Quota, qtype uint32) error {
	for id, usage := range usageMap {
		quota := &Quota{
			MaxSpace:   -1,
			MaxInodes:  -1,
			UsedSpace:  int64(usage.Size),
			UsedInodes: int64(usage.Files),
		}
		if q, ok := quotaMap[id]; ok {
			quota.MaxSpace = q.MaxSpace
			quota.MaxInodes = q.MaxInodes
		}
		if _, err := m.en.doSetQuota(ctx, qtype, id, quota); err != nil {
			return err
		}
	}
	return nil
}

func (m *baseMeta) repairUgUsage(ctx Context, qtype uint32, usageMap map[uint64]*Summary, quotaMap map[uint64]*Quota) error {
	idType := "uid"
	if qtype == GroupQuotaType {
		idType = "gid"
	}
	if err := m.en.cleanUgUsage(ctx, qtype); err != nil {
		return fmt.Errorf("clean %s quotas: %w", idType, err)
	}
	if err := m.repairUsage(ctx, usageMap, quotaMap, qtype); err != nil {
		return fmt.Errorf("set %s quota: %w", idType, err)
	}
	return nil
}

func (m *baseMeta) checkUGUsage(ctx Context, qtype uint32, key uint64, repair bool, quotas map[string]*Quota) error {
	if !m.getFormat().UserGroupQuota {
		return nil
	}

	userUsage, groupUsage, err := m.scanGlobalUserGroupUsage(ctx)
	if err != nil {
		return fmt.Errorf("scan global user group usage: %w", err)
	}

	_, userQuotas, groupQuotas, err := m.en.doLoadQuotas(ctx)
	if err != nil {
		return fmt.Errorf("load user/group quotas: %w", err)
	}
	var onlyID *uint64
	if qtype != AllQuotaType {
		onlyID = &key
	}
	var hasErr bool
	if qtype != GroupQuotaType {
		hasErr = m.compareUGUsage(userUsage, userQuotas, UserQuotaType, onlyID, quotas)
	}
	if qtype != UserQuotaType {
		hasErr = m.compareUGUsage(groupUsage, groupQuotas, GroupQuotaType, onlyID, quotas) || hasErr
	}

	if !repair {
		if hasErr {
			return fmt.Errorf("user/group quota is inconsistent, please repair it with --repair flag")
		}
		return nil
	}

	logger.Infof("Begin to repair user/group quota.")
	if err = m.repairUgUsage(ctx, UserQuotaType, userUsage, userQuotas); err != nil {
		return err
	}
	if err = m.repairUgUsage(ctx, GroupQuotaType, groupUsage, groupQuotas); err != nil {
		return err
	}

	return nil
}

func (m *baseMeta) updateQuotaMetrics() {
	m.quotaMu.RLock()
	dirQuotasSnapshot := make(map[uint64]Quota)
	for inode, quota := range m.dirQuotas {
		dirQuotasSnapshot[inode] = quota.snap()
	}

	userQuotasSnapshot := make(map[uint64]Quota)
	for uid, quota := range m.userQuotas {
		userQuotasSnapshot[uid] = quota.snap()
	}

	groupQuotasSnapshot := make(map[uint64]Quota)
	for gid, quota := range m.groupQuotas {
		groupQuotasSnapshot[gid] = quota.snap()
	}
	m.quotaMu.RUnlock()
	m.updateDirQuotaMetrics(dirQuotasSnapshot)
	m.updateUserQuotaMetrics(userQuotasSnapshot)
	m.updateGroupQuotaMetrics(groupQuotasSnapshot)
}

func (m *baseMeta) updateDirQuotaMetrics(dirQuotas map[uint64]Quota) {
	m.quotaMetricMu.Lock()
	defer m.quotaMetricMu.Unlock()
	for inode, quota := range dirQuotas {
		inodeStr := strconv.FormatUint(inode, 10)
		m.dirQuotaMaxSpaceG.WithLabelValues(inodeStr).Set(float64(quota.MaxSpace))
		m.dirQuotaMaxInodesG.WithLabelValues(inodeStr).Set(float64(quota.MaxInodes))
		m.dirQuotaUsedSpaceG.WithLabelValues(inodeStr).Set(float64(quota.UsedSpace))
		m.dirQuotaUsedInodesG.WithLabelValues(inodeStr).Set(float64(quota.UsedInodes))
		m.dirQuotaMetricKeys[inode] = true
	}
}

func (m *baseMeta) updateUserQuotaMetrics(userQuotas map[uint64]Quota) {
	m.quotaMetricMu.Lock()
	defer m.quotaMetricMu.Unlock()
	for uid, quota := range userQuotas {
		uidStr := strconv.FormatUint(uid, 10)
		m.userQuotaMaxSpaceG.WithLabelValues(uidStr).Set(float64(quota.MaxSpace))
		m.userQuotaMaxInodesG.WithLabelValues(uidStr).Set(float64(quota.MaxInodes))
		m.userQuotaUsedSpaceG.WithLabelValues(uidStr).Set(float64(quota.UsedSpace))
		m.userQuotaUsedInodesG.WithLabelValues(uidStr).Set(float64(quota.UsedInodes))
		m.userQuotaMetricKeys[uid] = true
	}
}

func (m *baseMeta) updateGroupQuotaMetrics(groupQuotas map[uint64]Quota) {
	m.quotaMetricMu.Lock()
	defer m.quotaMetricMu.Unlock()
	for gid, quota := range groupQuotas {
		gidStr := strconv.FormatUint(gid, 10)
		m.groupQuotaMaxSpaceG.WithLabelValues(gidStr).Set(float64(quota.MaxSpace))
		m.groupQuotaMaxInodesG.WithLabelValues(gidStr).Set(float64(quota.MaxInodes))
		m.groupQuotaUsedSpaceG.WithLabelValues(gidStr).Set(float64(quota.UsedSpace))
		m.groupQuotaUsedInodesG.WithLabelValues(gidStr).Set(float64(quota.UsedInodes))
		m.groupQuotaMetricKeys[gid] = true
	}
}

func (m *baseMeta) cleanupQuotaMetrics() {
	m.quotaMu.RLock()
	dirQuotas := make(map[uint64]Quota, len(m.dirQuotas))
	for inode, q := range m.dirQuotas {
		dirQuotas[inode] = q.snap()
	}
	userQuotas := make(map[uint64]Quota, len(m.userQuotas))
	for uid, q := range m.userQuotas {
		userQuotas[uid] = q.snap()
	}
	groupQuotas := make(map[uint64]Quota, len(m.groupQuotas))
	for gid, q := range m.groupQuotas {
		groupQuotas[gid] = q.snap()
	}
	m.quotaMu.RUnlock()

	m.quotaMetricMu.Lock()
	defer m.quotaMetricMu.Unlock()

	// directory quotas
	for inode := range m.dirQuotaMetricKeys {
		q, ok := dirQuotas[inode]
		if !ok || (q.MaxSpace <= 0 && q.MaxInodes <= 0) {
			inodeStr := strconv.FormatUint(inode, 10)
			m.dirQuotaMaxSpaceG.DeleteLabelValues(inodeStr)
			m.dirQuotaMaxInodesG.DeleteLabelValues(inodeStr)
			m.dirQuotaUsedSpaceG.DeleteLabelValues(inodeStr)
			m.dirQuotaUsedInodesG.DeleteLabelValues(inodeStr)
			delete(m.dirQuotaMetricKeys, inode)
		}
	}

	// user quotas
	for uid := range m.userQuotaMetricKeys {
		q, ok := userQuotas[uid]
		if !ok || (q.MaxSpace <= 0 && q.MaxInodes <= 0) {
			uidStr := strconv.FormatUint(uid, 10)
			m.userQuotaMaxSpaceG.DeleteLabelValues(uidStr)
			m.userQuotaMaxInodesG.DeleteLabelValues(uidStr)
			m.userQuotaUsedSpaceG.DeleteLabelValues(uidStr)
			m.userQuotaUsedInodesG.DeleteLabelValues(uidStr)
			delete(m.userQuotaMetricKeys, uid)
		}
	}

	// group quotas
	for gid := range m.groupQuotaMetricKeys {
		q, ok := groupQuotas[gid]
		if !ok || (q.MaxSpace <= 0 && q.MaxInodes <= 0) {
			gidStr := strconv.FormatUint(gid, 10)
			m.groupQuotaMaxSpaceG.DeleteLabelValues(gidStr)
			m.groupQuotaMaxInodesG.DeleteLabelValues(gidStr)
			m.groupQuotaUsedSpaceG.DeleteLabelValues(gidStr)
			m.groupQuotaUsedInodesG.DeleteLabelValues(gidStr)
			delete(m.groupQuotaMetricKeys, gid)
		}
	}
}
