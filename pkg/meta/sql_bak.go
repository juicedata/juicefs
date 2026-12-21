//go:build !nosqlite || !nomysql || !nopg
// +build !nosqlite !nomysql !nopg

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
	"context"
	"database/sql"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"

	aclAPI "github.com/juicedata/juicefs/pkg/acl"
	"github.com/juicedata/juicefs/pkg/meta/pb"
	"github.com/pkg/errors"
	"golang.org/x/sync/errgroup"
	"google.golang.org/protobuf/proto"
	"xorm.io/xorm"
)

var (
	sqlDumpBatchSize = 100000
)

func (m *dbMeta) backupSource() pb.Footer_Engine {
	return pb.Footer_SQL
}

func (m *dbMeta) dump(ctx Context, opt *DumpOption, ch chan<- *dumpedResult) error {
	var dumps = []func(ctx Context, opt *DumpOption, ch chan<- *dumpedResult) error{
		m.dumpFormat,
		m.dumpCounters,
		m.dumpChangeLog,
		m.dumpNodes,
		m.dumpChunks,
		m.dumpEdges,
		m.dumpSymlinks,
		m.dumpSustained,
		m.dumpDelFiles,
		m.dumpDelayedSlices,
		m.dumpSliceRef,
		m.dumpACL,
		m.dumpXattr,
		m.dumpQuota,
		m.dumpDirStat,
	}

	ctx = ctx.WithValue(txMaxRetryKey{}, 3)
	if opt.Threads == 1 {
		// use same txn for all dumps
		sess := m.db.NewSession()
		defer sess.Close()

		opt := sql.TxOptions{
			Isolation: sql.LevelRepeatableRead,
			ReadOnly:  true,
		}
		err := sess.BeginTx(&opt)
		if err != nil && (strings.Contains(err.Error(), "READ") || strings.Contains(err.Error(), "driver does not support read-only transactions")) {
			logger.Warnf("the database does not support read-only transaction")
			opt = sql.TxOptions{} // use default level
			if err = sess.BeginTx(&opt); err != nil {
				return err
			}
		}
		defer sess.Rollback() //nolint:errcheck
		ctx = ctx.WithValue(txSessionKey{}, sess)
	} else {
		logger.Warnf("dump database with %d threads, please make sure that it's readonly, "+
			"otherwise the dumped metadata will be inconsistent", opt.Threads)
	}
	for _, f := range dumps {
		err := f(ctx, opt, ch)
		if err != nil {
			return err
		}
	}
	return nil
}

func (m *dbMeta) execTxn(ctx context.Context, f func(s *xorm.Session) error) error {
	if val := ctx.Value(txSessionKey{}); val != nil {
		return f(val.(*xorm.Session))
	}
	return m.roTxn(ctx, f)
}

func sqlQueryBatch(ctx Context, opt *DumpOption, maxId uint64, query func(ctx context.Context, start, end uint64) (int, error)) error {
	eg, egCtx := errgroup.WithContext(ctx)
	eg.SetLimit(opt.Threads)

	sum := int64(0)
	batch := uint64(sqlDumpBatchSize)
	for id := uint64(0); id <= maxId; id += batch {
		startId := id
		eg.Go(func() error {
			n, err := query(egCtx, startId, startId+batch)
			atomic.AddInt64(&sum, int64(n))
			return err
		})
	}
	err := eg.Wait()
	logger.Debugf("dump %d rows", sum)
	return err
}

func (m *dbMeta) dumpNodes(ctx Context, opt *DumpOption, ch chan<- *dumpedResult) error {
	pool := sync.Pool{New: func() interface{} { return &pb.Node{} }}
	release := func(p proto.Message) {
		for _, s := range p.(*pb.Batch).Nodes {
			pool.Put(s)
		}
	}

	var rows []node
	if err := m.execTxn(ctx, func(s *xorm.Session) error {
		return s.Where("inode >= ?", TrashInode).Find(&rows)
	}); err != nil {
		return err
	}
	nodes := make([]*pb.Node, 0, len(rows))
	var attr Attr
	for _, n := range rows {
		pn := pool.Get().(*pb.Node)
		pn.Inode = uint64(n.Inode)
		m.parseAttr(&n, &attr)
		pn.Data = m.marshal(&attr)
		nodes = append(nodes, pn)
	}
	if err := dumpResult(ctx, ch, &dumpedResult{&pb.Batch{Nodes: nodes}, release}); err != nil {
		return errors.Wrap(err, "dump trash nodes")
	}

	var maxInode uint64
	err := m.execTxn(ctx, func(s *xorm.Session) error {
		var row node
		ok, err := s.Select("max(inode) as inode").Where("inode < ?", TrashInode).Get(&row)
		if ok {
			maxInode = uint64(row.Inode)
		}
		return err
	})
	if err != nil {
		return errors.Wrap(err, "max inode")
	}

	return sqlQueryBatch(ctx, opt, maxInode, func(ctx context.Context, start, end uint64) (int, error) {
		var rows []node
		if err := m.execTxn(ctx, func(s *xorm.Session) error {
			return s.Where("inode >= ? AND inode < ?", start, end).Find(&rows)
		}); err != nil {
			return 0, err
		}
		nodes := make([]*pb.Node, 0, len(rows))
		var attr Attr
		for _, n := range rows {
			pn := pool.Get().(*pb.Node)
			pn.Inode = uint64(n.Inode)
			m.parseAttr(&n, &attr)
			pn.Data = m.marshal(&attr)
			nodes = append(nodes, pn)
		}
		return len(rows), dumpResult(ctx, ch, &dumpedResult{&pb.Batch{Nodes: nodes}, release})
	})
}

func (m *dbMeta) dumpChunks(ctx Context, opt *DumpOption, ch chan<- *dumpedResult) error {
	pool := sync.Pool{New: func() interface{} { return &pb.Chunk{} }}
	release := func(p proto.Message) {
		for _, s := range p.(*pb.Batch).Chunks {
			pool.Put(s)
		}
	}

	var maxId uint64
	err := m.execTxn(ctx, func(s *xorm.Session) error {
		var row chunk
		ok, err := s.Select("MAX(id) as id").Get(&row)
		if ok {
			maxId = uint64(row.Id)
		}
		return err
	})
	if err != nil {
		return err
	}

	return sqlQueryBatch(ctx, opt, maxId, func(ctx context.Context, start, end uint64) (int, error) {
		var rows []chunk
		if err := m.execTxn(ctx, func(s *xorm.Session) error {
			return s.Where("id >= ? AND id < ?", start, end).Find(&rows)
		}); err != nil {
			return 0, err
		}
		chunks := make([]*pb.Chunk, 0, len(rows))
		for _, c := range rows {
			pc := pool.Get().(*pb.Chunk)
			pc.Inode = uint64(c.Inode)
			pc.Index = c.Indx
			pc.Slices = c.Slices
			chunks = append(chunks, pc)
		}
		return len(rows), dumpResult(ctx, ch, &dumpedResult{&pb.Batch{Chunks: chunks}, release})
	})
}

func (m *dbMeta) dumpEdges(ctx Context, opt *DumpOption, ch chan<- *dumpedResult) error {
	pool := sync.Pool{New: func() interface{} { return &pb.Edge{} }}
	release := func(p proto.Message) {
		for _, s := range p.(*pb.Batch).Edges {
			pool.Put(s)
		}
	}

	var maxId uint64
	err := m.execTxn(ctx, func(s *xorm.Session) error {
		var row edge
		ok, err := s.Select("MAX(id) as id").Get(&row)
		if ok {
			maxId = uint64(row.Id)
		}
		return err
	})
	if err != nil {
		return err
	}

	var mu sync.Mutex
	dumpParents := make(map[uint64][]uint64)
	err = sqlQueryBatch(ctx, opt, maxId, func(ctx context.Context, start, end uint64) (int, error) {
		var rows []edge
		if err := m.execTxn(ctx, func(s *xorm.Session) error {
			return s.Where("id >= ? AND id < ?", start, end).Find(&rows)
		}); err != nil {
			return 0, err
		}
		edges := make([]*pb.Edge, 0, len(rows))
		for _, e := range rows {
			pe := pool.Get().(*pb.Edge)
			pe.Parent = uint64(e.Parent)
			pe.Inode = uint64(e.Inode)
			pe.Name = e.Name
			pe.Type = uint32(e.Type)
			edges = append(edges, pe)
			mu.Lock()
			dumpParents[uint64(e.Inode)] = append(dumpParents[uint64(e.Inode)], uint64(e.Parent))
			mu.Unlock()
		}
		return len(rows), dumpResult(ctx, ch, &dumpedResult{&pb.Batch{Edges: edges}, release})
	})
	if err != nil {
		return err
	}

	parents := make([]*pb.Parent, 0, sqlDumpBatchSize)
	st := make(map[uint64]int64)
	for inode, ps := range dumpParents {
		if len(ps) > 1 {
			for k := range st {
				delete(st, k)
			}
			for _, p := range ps {
				st[p] = st[p] + 1
			}
			for parent, cnt := range st {
				parents = append(parents, &pb.Parent{Inode: inode, Parent: parent, Cnt: cnt})
			}
		}
		if len(parents) >= sqlDumpBatchSize {
			if err := dumpResult(ctx, ch, &dumpedResult{msg: &pb.Batch{Parents: parents}}); err != nil {
				return err
			}
			parents = make([]*pb.Parent, 0, sqlDumpBatchSize)
		}
	}
	return dumpResult(ctx, ch, &dumpedResult{msg: &pb.Batch{Parents: parents}})
}

func (m *dbMeta) dumpSymlinks(ctx Context, opt *DumpOption, ch chan<- *dumpedResult) error {
	var rows []symlink
	if err := m.execTxn(ctx, func(s *xorm.Session) error {
		return s.Find(&rows)
	}); err != nil {
		return err
	}

	symlinks := make([]*pb.Symlink, 0, min(len(rows), sqlDumpBatchSize))
	for i, r := range rows {
		symlinks = append(symlinks, &pb.Symlink{Inode: uint64(r.Inode), Target: r.Target})
		if len(symlinks) >= sqlDumpBatchSize {
			if err := dumpResult(ctx, ch, &dumpedResult{msg: &pb.Batch{Symlinks: symlinks}}); err != nil {
				return err
			}
			symlinks = make([]*pb.Symlink, 0, min(len(rows)-i-1, sqlDumpBatchSize))
		}
	}
	return dumpResult(ctx, ch, &dumpedResult{msg: &pb.Batch{Symlinks: symlinks}})
}

func (m *dbMeta) dumpCounters(ctx Context, opt *DumpOption, ch chan<- *dumpedResult) error {
	var rows []counter
	if err := m.execTxn(ctx, func(s *xorm.Session) error {
		return s.Find(&rows)
	}); err != nil {
		return err
	}
	var counters = make([]*pb.Counter, 0, len(rows)+1)
	for _, row := range rows {
		counters = append(counters, &pb.Counter{Key: row.Name, Value: row.Value})
	}
	if m.getFormat().ChangeLog {
		var maxLog changeLog
		if err := m.execTxn(ctx, func(s *xorm.Session) error {
			if ok, err := s.Desc("id").Limit(1).Get(&maxLog); err != nil {
				return err
			} else if ok {
				counters = append(counters, &pb.Counter{Key: "lastChangelog", Value: maxLog.Id})
			}
			return nil
		}); err != nil {
			return err
		}
	}
	logger.Debugf("dump counters %+v", counters)
	return dumpResult(ctx, ch, &dumpedResult{msg: &pb.Batch{Counters: counters}})
}

func (m *dbMeta) dumpSustained(ctx Context, opt *DumpOption, ch chan<- *dumpedResult) error {
	var rows []sustained
	if err := m.execTxn(ctx, func(s *xorm.Session) error {
		return s.Find(&rows)
	}); err != nil {
		return err
	}
	ss := make(map[uint64][]uint64)
	for _, row := range rows {
		ss[row.Sid] = append(ss[row.Sid], uint64(row.Inode))
	}
	sustained := make([]*pb.Sustained, 0, len(rows))
	for k, v := range ss {
		sustained = append(sustained, &pb.Sustained{Sid: k, Inodes: v})
	}
	return dumpResult(ctx, ch, &dumpedResult{msg: &pb.Batch{Sustained: sustained}})
}

func (m *dbMeta) dumpDelFiles(ctx Context, opt *DumpOption, ch chan<- *dumpedResult) error {
	var rows []delfile
	if err := m.execTxn(ctx, func(s *xorm.Session) error {
		return s.Find(&rows)
	}); err != nil {
		return err
	}
	delFiles := make([]*pb.DelFile, 0, min(sqlDumpBatchSize, len(rows)))
	for i, row := range rows {
		delFiles = append(delFiles, &pb.DelFile{Inode: uint64(row.Inode), Length: row.Length, Expire: row.Expire})
		if len(delFiles) >= sqlDumpBatchSize {
			if err := dumpResult(ctx, ch, &dumpedResult{msg: &pb.Batch{Delfiles: delFiles}}); err != nil {
				return err
			}
			delFiles = make([]*pb.DelFile, 0, min(sqlDumpBatchSize, len(rows)-i-1))
		}
	}
	return dumpResult(ctx, ch, &dumpedResult{msg: &pb.Batch{Delfiles: delFiles}})
}

func (m *dbMeta) scanDelayedSlices(ctx Context, visit delayedSliceVisitor) error {
	// A retry cannot retract rows already emitted by visit.
	return m.execTxn(ctx.WithValue(txMaxRetryKey{}, 1), func(s *xorm.Session) error {
		if ok, err := s.IsTableExist(&delslices{}); err != nil || !ok {
			return err
		}
		const batch = 512
		var last uint64
		for {
			var rows []delslices
			if err := s.Table(&delslices{}).Where("chunkid > ?", last).Asc("chunkid").Limit(batch).Find(&rows); err != nil {
				return err
			}
			for _, d := range rows {
				if err := visit(&pb.DelayedSlice{Id: d.Id, Deleted: d.Deleted, Slices: d.Slices}); err != nil {
					return err
				}
				last = d.Id
			}
			if len(rows) < batch {
				return nil
			}
		}
	})
}

func (m *dbMeta) dumpSliceRef(ctx Context, opt *DumpOption, ch chan<- *dumpedResult) error {
	var rows []sliceRef
	if err := m.execTxn(ctx, func(s *xorm.Session) error {
		return s.Where("refs != 1").Find(&rows) // skip default refs
	}); err != nil {
		return err
	}
	sliceRefs := make([]*pb.SliceRef, 0, min(sqlDumpBatchSize, len(rows)))
	for i, sr := range rows {
		sliceRefs = append(sliceRefs, &pb.SliceRef{Id: sr.Id, Size: sr.Size, Refs: int64(sr.Refs)})
		if len(sliceRefs) >= sqlDumpBatchSize {
			if err := dumpResult(ctx, ch, &dumpedResult{msg: &pb.Batch{SliceRefs: sliceRefs}}); err != nil {
				return err
			}
			sliceRefs = make([]*pb.SliceRef, 0, min(sqlDumpBatchSize, len(rows)-i-1))
		}
	}
	return dumpResult(ctx, ch, &dumpedResult{msg: &pb.Batch{SliceRefs: sliceRefs}})
}

func (m *dbMeta) dumpACL(ctx Context, opt *DumpOption, ch chan<- *dumpedResult) error {
	var rows []acl
	if err := m.execTxn(ctx, func(s *xorm.Session) error {
		return s.Find(&rows)
	}); err != nil {
		return err
	}
	acls := make([]*pb.Acl, 0, len(rows))
	for _, row := range rows {
		acls = append(acls, &pb.Acl{
			Id:   row.Id,
			Data: row.toRule().Encode(),
		})
	}
	return dumpResult(ctx, ch, &dumpedResult{msg: &pb.Batch{Acls: acls}})
}

func (m *dbMeta) dumpXattr(ctx Context, opt *DumpOption, ch chan<- *dumpedResult) error {
	var rows []xattr
	if err := m.execTxn(ctx, func(s *xorm.Session) error {
		return s.Find(&rows)
	}); err != nil {
		return err
	}
	xattrs := make([]*pb.Xattr, 0, min(sqlDumpBatchSize, len(rows)))
	for i, x := range rows {
		xattrs = append(xattrs, &pb.Xattr{
			Inode: uint64(x.Inode),
			Name:  x.Name,
			Value: x.Value,
		})
		if len(xattrs) >= sqlDumpBatchSize {
			if err := dumpResult(ctx, ch, &dumpedResult{msg: &pb.Batch{Xattrs: xattrs}}); err != nil {
				return err
			}
			xattrs = make([]*pb.Xattr, 0, min(sqlDumpBatchSize, len(rows)-i-1))
		}
	}
	return dumpResult(ctx, ch, &dumpedResult{msg: &pb.Batch{Xattrs: xattrs}})
}

func (m *dbMeta) dumpQuota(ctx Context, opt *DumpOption, ch chan<- *dumpedResult) error {
	var dirQuotas []*pb.Quota
	var dirRows []dirQuota
	if err := m.execTxn(ctx, func(s *xorm.Session) error {
		return s.Find(&dirRows)
	}); err != nil {
		return err
	}
	for _, q := range dirRows {
		dirQuotas = append(dirQuotas, &pb.Quota{
			Type:       uint32(DirQuotaType),
			Key:        uint64(q.Inode),
			MaxSpace:   q.MaxSpace,
			MaxInodes:  q.MaxInodes,
			UsedSpace:  q.UsedSpace,
			UsedInodes: q.UsedInodes,
		})
	}

	var userQuotas, groupQuotas []*pb.Quota
	for _, qtype := range []uint32{UserQuotaType, GroupQuotaType} {
		var rows []userGroupQuota
		if err := m.execTxn(ctx, func(s *xorm.Session) error {
			return s.Where("qtype = ?", qtype).Find(&rows)
		}); err != nil {
			return err
		}
		for _, q := range rows {
			pq := &pb.Quota{
				Type:       uint32(qtype),
				Key:        q.Qkey,
				MaxSpace:   q.MaxSpace,
				MaxInodes:  q.MaxInodes,
				UsedSpace:  q.UsedSpace,
				UsedInodes: q.UsedInodes,
			}
			if qtype == UserQuotaType {
				userQuotas = append(userQuotas, pq)
			} else {
				groupQuotas = append(groupQuotas, pq)
			}
		}
	}

	return dumpResult(ctx, ch, &dumpedResult{msg: &pb.Batch{
		Quotas:      dirQuotas,
		UserQuotas:  userQuotas,
		GroupQuotas: groupQuotas,
	}})
}

func (m *dbMeta) dumpDirStat(ctx Context, opt *DumpOption, ch chan<- *dumpedResult) error {
	var rows []dirStats
	if err := m.execTxn(ctx, func(s *xorm.Session) error {
		return s.Find(&rows)
	}); err != nil {
		return err
	}
	dirStats := make([]*pb.Stat, 0, min(sqlDumpBatchSize, len(rows)))
	for i, st := range rows {
		dirStats = append(dirStats, &pb.Stat{
			Inode:      uint64(st.Inode),
			DataLength: st.DataLength,
			UsedInodes: st.UsedInodes,
			UsedSpace:  st.UsedSpace,
		})
		if len(dirStats) >= sqlDumpBatchSize {
			if err := dumpResult(ctx, ch, &dumpedResult{msg: &pb.Batch{Dirstats: dirStats}}); err != nil {
				return err
			}
			dirStats = make([]*pb.Stat, 0, min(sqlDumpBatchSize, len(rows)-i-1))
		}
	}
	return dumpResult(ctx, ch, &dumpedResult{msg: &pb.Batch{Dirstats: dirStats}})
}

func (m *dbMeta) dumpChangeLog(ctx Context, opt *DumpOption, ch chan<- *dumpedResult) error {
	if !m.getFormat().ChangeLog {
		return nil
	}
	var logs []changeLog
	if err := m.execTxn(ctx, func(s *xorm.Session) error {
		var maxLog changeLog
		if ok, err := s.Desc("id").Limit(1).Get(&maxLog); err != nil {
			return err
		} else if !ok {
			return nil
		}
		start := max(int64(0), maxLog.Id-int64(m.sqlChangelogRewind()))
		return s.Where("id > ? AND id <= ?", start, maxLog.Id).Asc("id").Find(&logs)
	}); err != nil {
		return err
	}
	if len(logs) == 0 {
		return nil
	}
	changelogs := make([]*pb.ChangeLog, 0, len(logs))
	for _, log := range logs {
		changelogs = append(changelogs, &pb.ChangeLog{
			Version: log.Id,
			Entry:   []byte(log.Entry),
		})
	}
	return dumpResult(ctx, ch, &dumpedResult{msg: &pb.Batch{Changelogs: changelogs}})
}

func (m *dbMeta) load(ctx Context, typ int, opt *LoadOption, val proto.Message) error {
	switch typ {
	case segTypeFormat:
		return m.loadFormat(ctx, val)
	case segTypeCounter:
		return m.loadCounters(ctx, val)
	case segTypeNode:
		return m.loadNodes(ctx, val)
	case segTypeChunk:
		return m.loadChunks(ctx, val)
	case segTypeEdge:
		return m.loadEdges(ctx, val)
	case segTypeSymlink:
		return m.loadSymlinks(ctx, val)
	case segTypeSustained:
		return m.loadSustained(ctx, val)
	case segTypeDelFile:
		return m.loadDelFiles(ctx, val)
	case segTypeDelayedSlice:
		return m.loadDelayedSlices(val.(*pb.Batch).DelayedSlices)
	case segTypeSliceRef:
		return m.loadSliceRefs(ctx, val)
	case segTypeAcl:
		return m.loadAcl(ctx, val)
	case segTypeXattr:
		return m.loadXattrs(ctx, val)
	case segTypeQuota:
		return m.loadQuota(ctx, val)
	case segTypeStat:
		return m.loadDirStats(ctx, val)
	case segTypeParent:
		return nil // skip
	default:
		logger.Warnf("skip segment type %d", typ)
		return nil
	}
}

func (m *dbMeta) loadFormat(ctx Context, msg proto.Message) error {
	return m.insertRows([]interface{}{
		&setting{
			Name:  "format",
			Value: string(msg.(*pb.Format).Data),
		},
	})
}

func (m *dbMeta) loadCounters(ctx Context, msg proto.Message) error {
	var rows []interface{}
	for _, c := range msg.(*pb.Batch).Counters {
		rows = append(rows, counter{Name: c.Key, Value: c.Value})
	}
	return m.insertRows(rows)
}

func (m *dbMeta) loadNodes(ctx Context, msg proto.Message) error {
	nodes := msg.(*pb.Batch).Nodes
	b := m.getBase()
	rows := make([]interface{}, 0, len(nodes))
	ns := make([]node, len(nodes))
	attr := &Attr{}
	for i, n := range nodes {
		pn := &ns[i]
		pn.Inode = Ino(n.Inode)
		attr.reset()
		b.parseAttr(n.Data, attr)
		m.parseNode(attr, pn)
		rows = append(rows, pn)
	}
	return m.insertRowsIdempotent(rows)
}

func genMultiSQL(stmt string, num int) string {
	if num <= 0 {
		return ""
	}
	if num == 1 {
		return stmt
	}
	pattern := "(?,?,?)"
	idx := strings.Index(stmt, pattern)
	if idx == -1 {
		return stmt
	}
	values := strings.Repeat(pattern+",", num)
	values = values[:len(values)-1]
	return stmt[:idx] + values + stmt[idx+len(pattern):]
}

func insertSliceRefs(m *dbMeta, ss []*sliceRef) error {
	driver := m.Name()
	var stmt string
	if driver == "sqlite3" || driver == "postgres" {
		stmt = m.sqlConv(`INSERT INTO chunk_ref (chunkid, size, refs) VALUES (?,?,?) ON CONFLICT DO NOTHING`)
	} else {
		stmt = m.sqlConv(`INSERT IGNORE INTO chunk_ref (chunkid, size, refs) VALUES (?,?,?)`)
	}

	batch := m.getTxnBatchNum()
	for len(ss) > 0 {
		bs := min(batch, len(ss))
		err := m.txn(func(s *xorm.Session) error {
			nStmt := genMultiSQL(stmt, bs)
			rows := make([]interface{}, 0, 1+bs*3)
			rows = append(rows, nStmt)
			for i := 0; i < bs; i++ {
				rows = append(rows, ss[i].Id, ss[i].Size, ss[i].Refs)
			}
			_, err := s.Exec(rows...)
			return err
		})
		if err != nil {
			logger.Errorf("write %d slice ref: %s", bs, err)
			return err
		}
		ss = ss[bs:]
	}
	return nil
}

func (m *dbMeta) loadChunks(ctx Context, msg proto.Message) error {
	chunks := msg.(*pb.Batch).Chunks
	chkRows := make([]interface{}, 0, len(chunks))
	srRows := make([]*sliceRef, 0, len(chunks))
	cs := make([]chunk, len(chunks))
	for i, c := range chunks {
		pc := &cs[i]
		pc.Inode = Ino(c.Inode)
		pc.Indx = c.Index
		pc.Slices = c.Slices
		chkRows = append(chkRows, pc)

		ss := readSliceBuf(c.Slices)
		for _, s := range ss {
			srRows = append(srRows, &sliceRef{Id: s.id, Size: s.size, Refs: 1})
		}
	}
	if err := m.insertRowsIdempotent(chkRows); err != nil {
		return err
	}
	return insertSliceRefs(m, srRows)
}

func (m *dbMeta) loadEdges(ctx Context, msg proto.Message) error {
	edges := msg.(*pb.Batch).Edges
	rows := make([]interface{}, 0, len(edges))
	es := make([]edge, len(edges))
	for i, e := range edges {
		pe := &es[i]
		pe.Parent = Ino(e.Parent)
		pe.Inode = Ino(e.Inode)
		pe.Name = e.Name
		pe.Type = uint8(e.Type)
		rows = append(rows, pe)
	}
	return m.insertRowsIdempotent(rows)
}

func (m *dbMeta) loadSymlinks(ctx Context, msg proto.Message) error {
	symlinks := msg.(*pb.Batch).Symlinks
	rows := make([]interface{}, 0, len(symlinks))
	for _, sl := range symlinks {
		rows = append(rows, &symlink{Ino(sl.Inode), sl.Target})
	}
	return m.insertRowsIdempotent(rows)
}

func (m *dbMeta) loadSustained(ctx Context, msg proto.Message) error {
	sustaineds := msg.(*pb.Batch).Sustained
	rows := make([]interface{}, 0, len(sustaineds))
	for _, s := range sustaineds {
		for _, inode := range s.Inodes {
			rows = append(rows, sustained{Sid: s.Sid, Inode: Ino(inode)})
		}
	}
	return m.insertRows(rows)
}

func (m *dbMeta) loadDelFiles(ctx Context, msg proto.Message) error {
	delfiles := msg.(*pb.Batch).Delfiles
	rows := make([]interface{}, 0, len(delfiles))
	for _, f := range delfiles {
		rows = append(rows, &delfile{Inode: Ino(f.Inode), Length: f.Length, Expire: f.Expire})
	}
	return m.insertRows(rows)
}

func (m *dbMeta) loadDelayedSlices(ds []*pb.DelayedSlice) error {
	rows := make([]interface{}, 0, len(ds))
	var refs []*sliceRef
	var ss []Slice
	for _, d := range ds {
		rows = append(rows, &delslices{Id: d.Id, Deleted: d.Deleted, Slices: d.Slices})
		ss = ss[:0]
		m.decodeDelayedSlices(d.Slices, &ss)
		for _, s := range ss {
			refs = append(refs, &sliceRef{Id: s.Id, Size: s.Size, Refs: 1})
		}
	}
	if err := m.insertRows(rows); err != nil {
		return err
	}
	// Only materialize implicit defaults. SliceRef segments carry absolute counts.
	return insertSliceRefs(m, refs)
}

func (m *dbMeta) upsertSliceRef(s *xorm.Session, id uint64, size uint32, refs int) error {
	var err error
	driver := m.Name()
	if driver == "sqlite3" || driver == "postgres" {
		state := m.sqlConv(`
			 INSERT INTO chunk_ref (chunkid, size, refs)
			 VALUES (?, ?, ?)
			 ON CONFLICT (chunkid)
			 DO UPDATE SET size=?, refs=?`)
		_, err = s.Exec(state, id, size, refs, size, refs)
	} else {
		_, err = s.Exec(m.sqlConv(`
			 INSERT INTO chunk_ref (chunkid, size, refs)
			 VALUES (?, ?, ?)
			 ON DUPLICATE KEY UPDATE
			 size=?, refs=?`), id, size, refs, size, refs)
	}
	return err
}

func (m *dbMeta) loadSliceRefs(ctx Context, msg proto.Message) error {
	batch := m.getTxnBatchNum()
	srs := msg.(*pb.Batch).SliceRefs
	for len(srs) > 0 {
		num := min(batch, len(srs))
		err := m.txn(func(s *xorm.Session) error {
			var err error
			for i := 0; i < num; i++ {
				if err = m.upsertSliceRef(s, srs[i].Id, srs[i].Size, int(srs[i].Refs)); err != nil {
					return err
				}
			}
			return nil
		})
		if err != nil {
			logger.Errorf("Write %d beans: %s", num, err)
			return err
		}
		srs = srs[num:]
	}
	return nil
}

func (m *dbMeta) loadAcl(ctx Context, msg proto.Message) error {
	acls := msg.(*pb.Batch).Acls
	rows := make([]interface{}, 0, len(acls))
	for _, pa := range acls {
		rule := &aclAPI.Rule{}
		rule.Decode(pa.Data)
		acl := newSQLAcl(rule)
		acl.Id = pa.Id
		rows = append(rows, acl)
	}
	return m.insertRows(rows)
}

func (m *dbMeta) loadXattrs(ctx Context, msg proto.Message) error {
	xattrs := msg.(*pb.Batch).Xattrs
	rows := make([]interface{}, 0, len(xattrs))
	for _, x := range xattrs {
		rows = append(rows, &xattr{Inode: Ino(x.Inode), Name: x.Name, Value: x.Value})
	}
	return m.insertRowsIdempotent(rows)
}

func (m *dbMeta) loadQuota(ctx Context, msg proto.Message) error {
	batch := msg.(*pb.Batch)
	dirRows := make([]interface{}, 0)
	userRows := make([]interface{}, 0)
	groupRows := make([]interface{}, 0)

	for _, q := range batch.Quotas {
		switch q.Type {
		case uint32(DirQuotaType):
			dirRows = append(dirRows, &dirQuota{
				Inode:      Ino(q.Key),
				MaxSpace:   q.MaxSpace,
				MaxInodes:  q.MaxInodes,
				UsedSpace:  q.UsedSpace,
				UsedInodes: q.UsedInodes,
			})
		case uint32(UserQuotaType):
			userRows = append(userRows, &userGroupQuota{
				Qtype:      UserQuotaType,
				Qkey:       q.Key,
				MaxSpace:   q.MaxSpace,
				MaxInodes:  q.MaxInodes,
				UsedSpace:  q.UsedSpace,
				UsedInodes: q.UsedInodes,
			})
		case uint32(GroupQuotaType):
			groupRows = append(groupRows, &userGroupQuota{
				Qtype:      GroupQuotaType,
				Qkey:       q.Key,
				MaxSpace:   q.MaxSpace,
				MaxInodes:  q.MaxInodes,
				UsedSpace:  q.UsedSpace,
				UsedInodes: q.UsedInodes,
			})
		default:
			logger.Warnf("unknown quota type: %d", q.Type)
		}
	}
	for _, q := range batch.UserQuotas {
		userRows = append(userRows, &userGroupQuota{
			Qtype:      UserQuotaType,
			Qkey:       q.Key,
			MaxSpace:   q.MaxSpace,
			MaxInodes:  q.MaxInodes,
			UsedSpace:  q.UsedSpace,
			UsedInodes: q.UsedInodes,
		})
	}
	for _, q := range batch.GroupQuotas {
		groupRows = append(groupRows, &userGroupQuota{
			Qtype:      GroupQuotaType,
			Qkey:       q.Key,
			MaxSpace:   q.MaxSpace,
			MaxInodes:  q.MaxInodes,
			UsedSpace:  q.UsedSpace,
			UsedInodes: q.UsedInodes,
		})
	}

	if len(dirRows) > 0 {
		if err := m.insertRows(dirRows); err != nil {
			return err
		}
	}
	if len(userRows) > 0 {
		if err := m.insertRows(userRows); err != nil {
			return err
		}
	}
	if len(groupRows) > 0 {
		if err := m.insertRows(groupRows); err != nil {
			return err
		}
	}
	return nil
}

func (m *dbMeta) loadDirStats(ctx Context, msg proto.Message) error {
	stats := msg.(*pb.Batch).Dirstats
	rows := make([]interface{}, 0, len(stats))
	for _, st := range stats {
		rows = append(rows, &dirStats{
			Inode:      Ino(st.Inode),
			DataLength: st.DataLength,
			UsedInodes: st.UsedInodes,
			UsedSpace:  st.UsedSpace,
		})
	}
	return m.insertRows(rows)
}

func (m *dbMeta) insertRows(beans []interface{}) error {
	batch := m.getTxnBatchNum()
	for len(beans) > 0 {
		bs := min(batch, len(beans))
		err := m.txn(func(s *xorm.Session) error {
			n, err := s.Insert(beans[:bs])
			if err == nil && int(n) != bs {
				err = fmt.Errorf("only %d records inserted", n)
			}
			return err
		})
		if err != nil {
			logger.Errorf("Write %d beans: %s", bs, err)
			return err
		}
		beans = beans[bs:]
	}
	return nil
}

func (m *dbMeta) insertRowsIdempotent(beans []interface{}) error {
	if len(beans) == 0 {
		return nil
	}
	blob := func(b []byte) []byte {
		if b == nil {
			return []byte{}
		}
		return b
	}
	var columns string
	var values func(interface{}) []interface{}
	switch beans[0].(type) {
	case *node:
		columns = "inode,type,flags,mode,uid,gid,atime,mtime,ctime,atimensec,mtimensec,ctimensec,nlink,length,rdev,parent,access_acl_id,default_acl_id,tier_id"
		values = func(bean interface{}) []interface{} {
			n := bean.(*node)
			return []interface{}{n.Inode, n.Type, n.Flags, n.Mode, n.Uid, n.Gid, n.Atime, n.Mtime, n.Ctime,
				n.Atimensec, n.Mtimensec, n.Ctimensec, n.Nlink, n.Length, n.Rdev, n.Parent, n.AccessACLId, n.DefaultACLId, n.Tier}
		}
	case *edge:
		columns = "parent,name,inode,type"
		values = func(bean interface{}) []interface{} {
			e := bean.(*edge)
			return []interface{}{e.Parent, blob(e.Name), e.Inode, e.Type}
		}
	case *chunk:
		columns = "inode,indx,slices"
		values = func(bean interface{}) []interface{} {
			c := bean.(*chunk)
			return []interface{}{c.Inode, c.Indx, blob(c.Slices)}
		}
	case *symlink:
		columns = "inode,target"
		values = func(bean interface{}) []interface{} {
			s := bean.(*symlink)
			return []interface{}{s.Inode, blob(s.Target)}
		}
	case *xattr:
		columns = "inode,name,value"
		values = func(bean interface{}) []interface{} {
			x := bean.(*xattr)
			return []interface{}{x.Inode, x.Name, blob(x.Value)}
		}
	default:
		return fmt.Errorf("unsupported backup record type %T", beans[0])
	}
	cols := strings.Split(columns, ",")
	for i := range cols {
		cols[i] = m.db.Quote(cols[i])
	}
	table := m.db.TableName(beans[0])
	prefix, suffix := "INSERT INTO ", " ON CONFLICT DO NOTHING"
	if m.Name() == "mysql" {
		prefix, suffix = "INSERT IGNORE INTO ", ""
	}
	prefix += m.db.Quote(table) + " (" + strings.Join(cols, ",") + ") VALUES "
	placeholder := "(" + strings.TrimSuffix(strings.Repeat("?,", len(cols)), ",") + ")"
	batch := m.getTxnBatchNum()
	for len(beans) > 0 {
		bs := min(batch, len(beans))
		args := make([]interface{}, 1, 1+bs*len(cols))
		args[0] = prefix + strings.TrimSuffix(strings.Repeat(placeholder+",", bs), ",") + suffix
		for _, bean := range beans[:bs] {
			args = append(args, values(bean)...)
		}
		var inserted int64
		err := m.txn(func(s *xorm.Session) error {
			result, err := s.Exec(args...)
			if err != nil {
				return err
			}
			inserted, err = result.RowsAffected()
			return err
		})
		if err != nil {
			logger.Errorf("Write %d beans: %s", bs, err)
			return err
		}
		if inserted < int64(bs) {
			logger.Warnf("Load backup rows: table=%s submitted=%d inserted=%d skipped=%d", table, bs, inserted, int64(bs)-inserted)
		}
		beans = beans[bs:]
	}
	return nil
}

func (m *dbMeta) prepareLoad(ctx Context, opt *LoadOption) error {
	opt.check()
	if err := m.checkAddr(); err != nil {
		return err
	}
	if err := m.syncAllTables(); err != nil {
		return err
	}
	return nil
}
