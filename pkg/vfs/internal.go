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

package vfs

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/juicedata/juicefs/pkg/meta"
	"github.com/juicedata/juicefs/pkg/object"
	"github.com/juicedata/juicefs/pkg/utils"
	"github.com/prometheus/client_golang/prometheus"
	io_prometheus_client "github.com/prometheus/client_model/go"
)

const (
	minInternalNode  = 0x7FFFFFFF00000000
	logInode         = minInternalNode + 1
	controlInode     = minInternalNode + 2
	StatsInode       = minInternalNode + 3
	ConfigInode      = minInternalNode + 4
	trashInode       = meta.TrashInode
	controlInodeFlag = Ino(1) << 63
)

type controlHandleKey struct {
	pid uint32
	ino Ino
}

var controlMutex sync.Mutex
var controlHandlers = make(map[controlHandleKey]uint64)

func isControlNode(ino Ino) bool {
	return ino == controlInode || ino&controlInodeFlag != 0
}

func controlNodeForDir(parent Ino) Ino {
	if parent == rootID {
		return controlInode
	}
	return controlInodeFlag | parent
}

func controlScopeIno(ino Ino) Ino {
	if ino == controlInode {
		return rootID
	}
	if ino&controlInodeFlag != 0 {
		return ino &^ controlInodeFlag
	}
	return 0
}

func (v *VFS) getControlHandle(pid uint32, ino Ino) uint64 {
	controlMutex.Lock()
	defer controlMutex.Unlock()
	key := controlHandleKey{pid, ino}
	fh := controlHandlers[key]
	if fh == 0 {
		h := v.newHandle(ino, false, 0)
		fh = h.fh
		controlHandlers[key] = fh
	}
	return fh
}

func (v *VFS) releaseControlHandle(pid uint32, ino Ino) {
	controlMutex.Lock()
	defer controlMutex.Unlock()
	key := controlHandleKey{pid, ino}
	fh := controlHandlers[key]
	if fh != 0 {
		v.releaseHandle(ino, fh)
		delete(controlHandlers, key)
	}
}

type internalNode struct {
	inode Ino
	name  string
	attr  *Attr
}

var internalNodes = []*internalNode{
	{controlInode, ".control", &Attr{Mode: 0666}},
	{logInode, ".accesslog", &Attr{Mode: 0400}},
	{StatsInode, ".stats", &Attr{Mode: 0444}},
	{ConfigInode, ".config", &Attr{Mode: 0400}},
	{trashInode, meta.TrashName, &Attr{Mode: 0555}},
}

func init() {
	uid := uint32(utils.GetCurrentUID())
	gid := uint32(utils.GetCurrentGID())
	now := time.Now().Unix()
	for _, v := range internalNodes {
		if v.inode == trashInode {
			v.attr.Typ = meta.TypeDirectory
			v.attr.Nlink = 2
		} else {
			v.attr.Typ = meta.TypeFile
			v.attr.Nlink = 1
			v.attr.Uid = uid
			v.attr.Gid = gid
		}
		v.attr.Atime = now
		v.attr.Mtime = now
		v.attr.Ctime = now
		v.attr.Full = true
	}
}

func IsSpecialNode(ino Ino) bool {
	return ino >= minInternalNode
}

func IsSpecialName(name string) bool {
	if name[0] != '.' {
		return false
	}
	for _, n := range internalNodes {
		if name == n.name {
			return true
		}
	}
	return false
}

// isReservedName reports whether name can not be created under parent.
// The control file name is reserved in every directory because Lookup never resolves it to a regular entry.
func isReservedName(parent Ino, name string) bool {
	return name == internalNodes[0].name || parent == rootID && IsSpecialName(name)
}

func getInternalNode(ino Ino) *internalNode {
	if ino&controlInodeFlag != 0 {
		return internalNodes[0]
	}
	for _, n := range internalNodes {
		if ino == n.inode {
			return n
		}
	}
	return nil
}

func GetInternalNodeByName(name string) (Ino, *Attr) {
	n := getInternalNodeByName(name)
	if n != nil {
		return n.inode, n.attr
	}
	return 0, nil
}

func getInternalNodeByName(name string) *internalNode {
	if name[0] != '.' {
		return nil
	}
	for _, n := range internalNodes {
		if name == n.name {
			return n
		}
	}
	return nil
}

func CollectMetrics(registry *prometheus.Registry) []byte {
	if registry == nil {
		return []byte("")
	}
	mfs, err := registry.Gather()
	if err != nil {
		logger.Errorf("collect metrics: %s", err)
		return nil
	}
	w := bytes.NewBuffer(nil)
	format := func(v float64) string {
		return strconv.FormatFloat(v, 'f', -1, 64)
	}
	for _, mf := range mfs {
		for _, m := range mf.Metric {
			var name = *mf.Name
			for _, l := range m.Label {
				if *l.Name == "method" || *l.Name == "errno" {
					name += "_" + *l.Value
				}
			}
			switch *mf.Type {
			case io_prometheus_client.MetricType_GAUGE:
				_, _ = fmt.Fprintf(w, "%s %s\n", name, format(*m.Gauge.Value))
			case io_prometheus_client.MetricType_COUNTER:
				_, _ = fmt.Fprintf(w, "%s %s\n", name, format(*m.Counter.Value))
			case io_prometheus_client.MetricType_HISTOGRAM:
				_, _ = fmt.Fprintf(w, "%s_total %d\n", name, *m.Histogram.SampleCount)
				_, _ = fmt.Fprintf(w, "%s_sum %s\n", name, format(*m.Histogram.SampleSum))
			case io_prometheus_client.MetricType_SUMMARY:
			}
		}
	}
	return w.Bytes()
}

func writeProgress(item1, item2 *uint64, out io.Writer, done chan struct{}) {
	wb := utils.NewBuffer(17)
	wb.Put8(meta.CPROGRESS)
	if item2 == nil {
		item2 = new(uint64)
	}
	ticker := time.NewTicker(time.Millisecond * 300)
	for {
		select {
		case <-ticker.C:
			wb.Put64(atomic.LoadUint64(item1))
			wb.Put64(atomic.LoadUint64(item2))
			_, _ = out.Write(wb.Bytes())
			wb.Seek(1)
		case <-done:
			ticker.Stop()
			if *item1 > 0 || *item2 > 0 {
				wb.Put64(atomic.LoadUint64(item1))
				wb.Put64(atomic.LoadUint64(item2))
				_, _ = out.Write(wb.Bytes())
			}
			return
		}
	}
}

type Obj struct {
	Key            string
	Size, Off, Len uint32
}

func CalcObjects(format meta.Format, id uint64, size, offset, length uint32) []*Obj {
	if id == 0 {
		return []*Obj{{"", size, offset, length}}
	}
	if length == 0 || offset+length > size {
		logger.Warnf("Corrupt slice id %d size %d offset %d length %d", id, size, offset, length)
		return nil
	}
	bsize := uint32(format.BlockSize * 1024)
	var prefix string
	if format.HashPrefix {
		prefix = fmt.Sprintf("%s/chunks/%02X/%v/%v", format.Name, id%256, id/1000/1000, id)
	} else {
		prefix = fmt.Sprintf("%s/chunks/%v/%v/%v", format.Name, id/1000/1000, id/1000, id)
	}
	first := offset / bsize
	last := (offset + length - 1) / bsize
	objs := make([]*Obj, 0, last-first+1)
	for indx := first; indx <= last; indx++ {
		objs = append(objs, &Obj{fmt.Sprintf("%s_%d_%d", prefix, indx, bsize), bsize, 0, bsize})
	}
	fo, lo := objs[0], objs[len(objs)-1]
	fo.Off = offset - first*bsize
	fo.Len = fo.Size - fo.Off
	if (last+1)*bsize > size {
		lo.Size = size - last*bsize
		lo.Key = fmt.Sprintf("%s_%d_%d", prefix, last, lo.Size)
	}
	lo.Len = (offset + length) - last*bsize - lo.Off

	return objs
}

type InfoResponse struct {
	Ino           Ino
	Failed        bool
	Reason        string
	Summary       meta.Summary
	Paths         []string
	Chunks        []*chunkSlice
	Objects       []*chunkObj
	PLocks        []meta.PLockItem
	FLocks        []meta.FLockItem
	Tier          object.Tier
	RestoreStatus string
}

type SummaryReponse struct {
	Errno syscall.Errno
	Tree  meta.TreeSummary
}

type CacheResponse struct {
	sync.Mutex
	FileCount  uint64
	SliceCount uint64
	TotalBytes uint64
	MissBytes  uint64 // for check op
	Locations  map[string]uint64
}

func (resp *CacheResponse) Add(other *CacheResponse) {
	resp.FileCount += other.FileCount
	resp.TotalBytes += other.TotalBytes
	resp.SliceCount += other.SliceCount
	resp.MissBytes += other.MissBytes
	for k, bytes := range other.Locations {
		resp.Locations[k] += bytes
	}
}

type chunkSlice struct {
	ChunkIndex uint64
	meta.Slice
}

type chunkObj struct {
	ChunkIndex     uint64
	Key            string
	Size, Off, Len uint32
}

const outsideRootMsg = "path not shown because it's outside of the mounted root"

func isUnderDir(ctx meta.Context, m meta.Meta, inode, dir Ino) bool {
	if dir == 0 {
		return false
	}
	if dir == rootID {
		return m.IsUnderRoot(ctx, inode)
	}
	if !m.IsUnderRoot(ctx, dir) {
		return false
	}
	if inode == dir {
		return true
	}
	if inode == 0 || inode == rootID {
		return false
	}
	var attr Attr
	for p, count := range m.GetParents(ctx, inode) {
		if count <= 0 {
			continue
		}
		for p > rootID && p != dir {
			if st := m.GetAttr(ctx, p, &attr); st != 0 || attr.Parent == p {
				p = 0
				break
			}
			p = attr.Parent
		}
		if p == dir {
			return true
		}
	}
	return false
}

func getPathsUnder(ctx meta.Context, m meta.Meta, inode, dir Ino) []string {
	if dir == rootID {
		return m.GetPaths(ctx, inode)
	}
	if dir == 0 || !m.IsUnderRoot(ctx, dir) {
		return nil
	}
	scopePaths := m.GetPaths(ctx, dir)
	if len(scopePaths) != 1 || !strings.HasPrefix(scopePaths[0], "/") {
		return nil
	}
	prefix := scopePaths[0]
	if prefix == "/" {
		return m.GetPaths(ctx, inode)
	}
	paths := m.GetPaths(ctx, inode)
	res := make([]string, 0, len(paths))
	for _, p := range paths {
		if p == prefix {
			res = append(res, "/")
		} else if strings.HasPrefix(p, prefix+"/") {
			res = append(res, p[len(prefix):])
		} else {
			res = append(res, outsideRootMsg)
		}
	}
	return res
}

func (v *VFS) handleInternalMsg(ctx meta.Context, cmd uint32, r *utils.Buffer, out io.Writer) {
	v.handleScopedInternalMsg(ctx, rootID, cmd, r, out)
}

func (v *VFS) handleScopedInternalMsg(ctx meta.Context, scope Ino, cmd uint32, r *utils.Buffer, out io.Writer) {
	switch cmd {
	case meta.Rmr:
		done := make(chan struct{})
		inode := Ino(r.Get64())
		name := string(r.Get(int(r.Get8())))
		var skipTrash bool
		var numThreads int = meta.RmrDefaultThreads
		if r.HasMore() {
			skipTrash = r.Get8()&1 != 0
		}
		if r.HasMore() {
			numThreads = int(r.Get8())
		}
		if !isUnderDir(ctx, v.Meta, inode, scope) {
			_, _ = out.Write([]byte{uint8(syscall.ENOENT)})
			return
		}
		var count uint64
		var st syscall.Errno
		go func() {
			logger.Infof("Start to rmr %d/%s, workers=%d, skipTrash=%v", inode, name, numThreads, skipTrash)
			st = v.Meta.Remove(ctx, inode, name, skipTrash, numThreads, &count)
			if st != 0 {
				logger.Errorf("remove %d/%s: %s", inode, name, st)
			}
			close(done)
		}()
		writeProgress(&count, nil, out, done)
		if st == 0 && v.InvalidateEntry != nil {
			if st := v.InvalidateEntry(inode, name); st != 0 {
				logger.Warnf("Invalidate entry %d/%s: %s", inode, name, st)
			}
		}
		_, _ = out.Write([]byte{uint8(st)})
	case meta.Clone:
		done := make(chan struct{})
		srcIno := Ino(r.Get64())
		srcParentIno := Ino(r.Get64())
		dstParentIno := Ino(r.Get64())
		dstName := string(r.Get(int(r.Get8())))
		umask := r.Get16()
		cmode := r.Get8()
		var concurrency uint8 = meta.CLONE_DEFAULT_CONCURRENCY // default for backward compatibility
		if r.HasMore() {
			concurrency = r.Get8()
		}
		if !isUnderDir(ctx, v.Meta, srcIno, scope) || !isUnderDir(ctx, v.Meta, srcParentIno, scope) || !isUnderDir(ctx, v.Meta, dstParentIno, scope) {
			_, _ = out.Write([]byte{uint8(syscall.ENOENT)})
			return
		}
		var count, total uint64
		var eno syscall.Errno
		go func() {
			logger.Infof("Start to clone %d/%d to %d/%s, cmode=%d, umask=%d, concurrency=%d", srcParentIno, srcIno, dstParentIno, dstName, cmode, umask, concurrency)
			if eno = v.Meta.Clone(ctx, srcParentIno, srcIno, dstParentIno, dstName, cmode, umask, concurrency, &count, &total); eno != 0 {
				logger.Errorf("clone failed srcIno:%d,dstParentIno:%d,dstName:%s,cmode:%d,umask:%d,concurrency:%d,eno:%v", srcIno, dstParentIno, dstName, cmode, umask, concurrency, eno)
			}
			close(done)
		}()

		writeProgress(&count, &total, out, done)
		_, _ = out.Write([]byte{uint8(eno)})

	case meta.LegacyInfo:
		var summary meta.Summary
		inode := Ino(r.Get64())
		var recursive uint8 = 1
		if r.HasMore() {
			recursive = r.Get8()
		}
		var raw bool
		if r.HasMore() {
			raw = r.Get8() != 0
		}
		logger.Infof("Start to get legacy info of %d, recursive=%d", inode, recursive)

		wb := utils.NewBuffer(4)
		r := syscall.ENOENT
		if isUnderDir(ctx, v.Meta, inode, scope) {
			r = v.Meta.GetSummary(ctx, inode, &summary, recursive != 0, true)
		}
		if r != 0 {
			msg := r.Error()
			wb.Put32(uint32(len(msg)))
			_, _ = out.Write(append(wb.Bytes(), msg...))
			return
		}
		var w = bytes.NewBuffer(nil)
		fmt.Fprintf(w, "  inode: %d\n", inode)
		fmt.Fprintf(w, "  files: %d\n", summary.Files)
		fmt.Fprintf(w, "   dirs: %d\n", summary.Dirs)
		fmt.Fprintf(w, " length: %s\n", utils.FormatBytes(summary.Length))
		fmt.Fprintf(w, "   size: %s\n", utils.FormatBytes(summary.Size))
		ps := getPathsUnder(ctx, v.Meta, inode, scope)
		switch len(ps) {
		case 0:
			fmt.Fprintf(w, "   path: %s\n", "unknown")
		case 1:
			fmt.Fprintf(w, "   path: %s\n", ps[0])
		default:
			fmt.Fprintf(w, "  paths:\n")
			for _, p := range ps {
				fmt.Fprintf(w, "\t%s\n", p)
			}
		}
		if summary.Files == 1 && summary.Dirs == 0 {
			if raw {
				fmt.Fprintf(w, " chunks:\n")
			} else {
				fmt.Fprintf(w, "objects:\n")
			}
			for indx := uint64(0); indx*meta.ChunkSize < summary.Length; indx++ {
				var cs []meta.Slice
				_ = v.Meta.Read(ctx, inode, uint32(indx), &cs)
				for _, c := range cs {
					if raw {
						fmt.Fprintf(w, "\t%d:\t%d\t%d\t%d\t%d\n", indx, c.Id, c.Size, c.Off, c.Len)
					} else {
						for _, o := range CalcObjects(v.Conf.Format, c.Id, c.Size, c.Off, c.Len) {
							fmt.Fprintf(w, "\t%d:\t%s\t%d\t%d\t%d\n", indx, o.Key, o.Size, o.Off, o.Len)
						}
					}
				}
			}
		}
		wb.Put32(uint32(w.Len()))
		_, _ = out.Write(append(wb.Bytes(), w.Bytes()...))
	case meta.InfoV2:
		inode := Ino(r.Get64())
		info := &InfoResponse{
			Ino: inode,
		}

		var recursive uint8 = 1
		if r.HasMore() {
			recursive = r.Get8()
		}
		var raw bool
		if r.HasMore() {
			raw = r.Get8() != 0
		}
		var strict bool
		if r.HasMore() {
			strict = r.Get8() != 0
		}

		done := make(chan struct{})
		var r syscall.Errno
		go func() {
			logger.Infof("Start to get info v2 of %d, recursive=%d", inode, recursive)
			if isUnderDir(ctx, v.Meta, inode, scope) {
				r = v.Meta.GetSummary(ctx, inode, &info.Summary, recursive != 0, strict)
			} else {
				r = syscall.ENOENT
			}
			close(done)
		}()
		writeProgress(&info.Summary.Files, &info.Summary.Size, out, done)
		if r != 0 {
			info.Failed = true
			info.Reason = r.Error()
		} else {
			var attr meta.Attr
			eno := v.Meta.GetAttr(ctx, inode, &attr)
			info.Tier = object.Tier{}
			if eno != 0 {
				logger.Warnf("GetAttr of %d: %s", inode, eno)
				info.Tier.ID = 0
				info.Tier.Sc = "unknown"
			} else {
				if t, ok := v.Meta.GetFormat().Tiers[attr.Tier]; ok {
					info.Tier.ID = t.ID
					info.Tier.Sc = t.Sc
					info.Tier.Tag = t.Tag
				} else {
					logger.Warnf("unknown tier id %d of inode %d", attr.Tier, inode)
					info.Tier.Sc = "unknown"
					info.Tier.ID = attr.Tier
				}
			}
			info.Paths = getPathsUnder(ctx, v.Meta, inode, scope)
			if info.Summary.Files == 1 && info.Summary.Dirs == 0 {
				for indx := uint64(0); indx*meta.ChunkSize < info.Summary.Length; indx++ {
					var cs []meta.Slice
					_ = v.Meta.Read(ctx, inode, uint32(indx), &cs)
					for _, c := range cs {
						if raw {
							info.Chunks = append(info.Chunks, &chunkSlice{indx, c})
						} else {
							for _, o := range CalcObjects(v.Conf.Format, c.Id, c.Size, c.Off, c.Len) {
								info.Objects = append(info.Objects, &chunkObj{indx, o.Key, o.Size, o.Off, o.Len})
							}
						}
					}
				}
			}
			if len(info.Objects) > 0 {
				var lastObjKey string
				for i := len(info.Objects) - 1; i >= 0; i-- {
					if info.Objects[i].Key != "" {
						lastObjKey = strings.TrimPrefix(info.Objects[i].Key, v.Conf.Format.Name+"/")
						break
					}
				}
				if lastObjKey != "" {
					if objInfo, err := v.Store.BlobStorage().Head(context.Background(), lastObjKey); err == nil {
						info.RestoreStatus = objInfo.Status()
						if info.Tier.ID != 0 && objInfo.StorageClass() != info.Tier.Sc ||
							(info.Tier.ID == 0 && info.Tier.Sc != "" && objInfo.StorageClass() != info.Tier.Sc) {
							info.Tier.Sc = fmt.Sprintf("expected(%s),actual(%s)", info.Tier.Sc, objInfo.StorageClass())
						}
						if info.Tier.ID == 0 && info.Tier.Sc == "" {
							info.Tier.Sc = fmt.Sprintf("actual(%s)", objInfo.StorageClass())
						}
					} else {
						logger.Warnf("Failed to get object info by Head for key %q (get restore status): %v", lastObjKey, err)
					}
				}
			}

			var err error
			if info.PLocks, info.FLocks, err = v.Meta.ListLocks(ctx, inode); err != nil {
				info.Failed = true
				info.Reason = err.Error()
			}
		}
		data, err := json.Marshal(info)
		if err != nil {
			logger.Errorf("marshal info response: %v", err)
			_, _ = out.Write([]byte{byte(syscall.EIO & 0xff)})
			return
		}
		w := utils.NewBuffer(uint32(1 + 4 + len(data)))
		w.Put8(meta.CDATA)
		w.Put32(uint32(len(data)))
		w.Put(data)
		_, _ = out.Write(w.Bytes())
	case meta.OpSummary:
		inode := Ino(r.Get64())
		tree := meta.TreeSummary{
			Inode: inode,
			Path:  "",
			Type:  meta.TypeDirectory,
		}

		var depth uint8 = 3
		if r.HasMore() {
			depth = r.Get8()
		}
		var topN uint8 = 10
		if r.HasMore() {
			topN = r.Get8()
		}
		var strict bool
		if r.HasMore() {
			strict = r.Get8() != 0
		}
		sortBy := meta.SortBySize
		if r.HasMore() {
			sortBy = meta.TreeSort(r.Get8())
		}

		done := make(chan struct{})
		var files, size uint64
		var r syscall.Errno
		go func() {
			logger.Infof("Start to get summary of %d, depth=%d, topN=%d", inode, depth, topN)
			if isUnderDir(ctx, v.Meta, inode, scope) {
				r = v.Meta.GetTreeSummary(ctx, &tree, depth, topN, strict, sortBy,
					func(count, bytes uint64) {
						atomic.AddUint64(&files, count)
						atomic.AddUint64(&size, bytes)
					})
			} else {
				r = syscall.ENOENT
			}
			close(done)
		}()
		writeProgress(&files, &size, out, done)
		data, err := json.Marshal(&SummaryReponse{r, tree})
		if err != nil {
			logger.Errorf("marshal summary response: %v", err)
			_, _ = out.Write([]byte{byte(syscall.EIO & 0xff)})
			return
		}
		w := utils.NewBuffer(uint32(1 + 4 + len(data)))
		w.Put8(meta.CDATA)
		w.Put32(uint32(len(data)))
		w.Put(data)
		_, _ = out.Write(w.Bytes())
	case meta.CompactPath:
		inode := Ino(r.Get64())
		coCnt := r.Get16()
		if !isUnderDir(ctx, v.Meta, inode, scope) {
			_, _ = out.Write([]byte{uint8(syscall.ENOENT)})
			return
		}

		done := make(chan struct{})
		var totalChunks, currChunks uint64
		var eno syscall.Errno
		go func() {
			logger.Infof("Start to compact %d with %d workers", inode, coCnt)
			eno = v.Meta.Compact(ctx, inode, int(coCnt), func() {
				atomic.AddUint64(&totalChunks, 1)
			}, func() {
				atomic.AddUint64(&currChunks, 1)
			})
			close(done)
		}()

		writeProgress(&totalChunks, &currChunks, out, done)
		_, _ = out.Write([]byte{uint8(eno)})

	case meta.FillCache:
		paths := strings.Split(string(r.Get(int(r.Get32()))), "\n")
		concurrent := r.Get16()
		background := r.Get8()

		action := WarmupCache
		if r.HasMore() {
			action = CacheAction(r.Get8())
		}

		logger.Infof("Start to %s %d paths with %d workers, background=%d", action, len(paths), concurrent, background)
		stat := &CacheResponse{Locations: make(map[string]uint64)}
		if background == 0 {
			done := make(chan struct{})
			go func() {
				v.cacheFiller.cacheUnder(ctx, scope, action, paths, int(concurrent), stat)
				close(done)
			}()
			writeProgress(&stat.FileCount, &stat.TotalBytes, out, done)
		} else {
			go v.cacheFiller.cacheUnder(meta.NewContext(ctx.Pid(), ctx.Uid(), ctx.Gids()), scope, action, paths, int(concurrent), nil)
		}
		data, err := json.Marshal(stat)
		if err != nil {
			logger.Errorf("marshal response error: %v", err)
			_, _ = out.Write([]byte{byte(syscall.EIO & 0xff)})
			return
		}
		w := utils.NewBuffer(uint32(1 + 4 + len(data)))
		w.Put8(meta.CDATA)
		w.Put32(uint32(len(data)))
		w.Put(data)
		_, _ = out.Write(w.Bytes())
	default:
		logger.Warnf("unknown message type: %d", cmd)
		_, _ = out.Write([]byte{byte(syscall.EINVAL & 0xff)})
	}
}
