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

package meta

import (
	"context"
	"time"
)

type CtxKey string

type Context interface {
	context.Context
	Gid() uint32
	Gids() []uint32
	Uid() uint32
	Pid() uint32
	WithValue(k, v interface{}) Context // should remain const semantics, so user can chain it
	Cancel()
	Canceled() bool
	CheckPermission() bool
}

func Background() Context {
	return WrapWithCancel(context.Background(), 0, 0, []uint32{0})
}

type wrapContext struct {
	context.Context
	cancel func()
	pid    uint32
	uid    uint32
	gids   []uint32
}

func (c *wrapContext) Uid() uint32 {
	return c.uid
}

func (c *wrapContext) Gid() uint32 {
	if len(c.gids) == 0 {
		return 0
	}
	return c.gids[0]
}

func (c *wrapContext) Gids() []uint32 {
	return c.gids
}

func (c *wrapContext) Pid() uint32 {
	return c.pid
}

func (c *wrapContext) Cancel() {
	if c.cancel != nil {
		c.cancel()
	}
}

func (c *wrapContext) Canceled() bool {
	return c.Err() != nil
}

func (c *wrapContext) WithValue(k, v interface{}) Context {
	wc := *c // gids is a const, so it's safe to shallow copy
	wc.Context = context.WithValue(c.Context, k, v)
	return &wc
}

func (c *wrapContext) CheckPermission() bool {
	return true
}

func NewContext(pid, uid uint32, gids []uint32) Context {
	return WrapWithCancel(context.Background(), pid, uid, gids)
}

func WrapWithCancel(ctx context.Context, pid, uid uint32, gids []uint32) Context {
	c, cancel := context.WithCancel(ctx)
	return &wrapContext{c, cancel, pid, uid, gids}
}

func WrapWithTimeout(ctx Context, timeout time.Duration) Context {
	c, cancel := context.WithTimeout(ctx, timeout)
	return &wrapContext{c, cancel, ctx.Pid(), ctx.Uid(), ctx.Gids()}
}

func WrapWithoutCancel(ctx context.Context, pid, uid uint32, gids []uint32) Context {
	return &wrapContext{ctx, nil, pid, uid, gids}
}

type cancelCauseContext struct {
	Context
	ctx    context.Context
	cancel context.CancelCauseFunc
}

func (c *cancelCauseContext) Done() <-chan struct{} { return c.ctx.Done() }
func (c *cancelCauseContext) Err() error            { return c.ctx.Err() }
func (c *cancelCauseContext) Value(key interface{}) interface{} {
	return c.ctx.Value(key)
}
func (c *cancelCauseContext) Cancel() { c.cancel(nil) }

func (c *cancelCauseContext) Canceled() bool {
	if c.Err() != nil {
		return true
	}
	// FUSE contexts can signal cancellation through Canceled alone.
	if c.Context.Canceled() {
		c.Cancel()
		return true
	}
	return false
}

func (c *cancelCauseContext) WithValue(k, v interface{}) Context {
	child := *c
	child.ctx = context.WithValue(c.ctx, k, v)
	return &child
}

func containsGid(ctx Context, gid uint32) bool {
	for _, g := range ctx.Gids() {
		if g == gid {
			return true
		}
	}
	return false
}

type writebackSetAttrKey struct{}

// WithWritebackSetAttr marks a SetAttr context as coming from a FUSE mount
// with writeback_cache enabled, where the kernel sends FATTR_MTIME|FATTR_CTIME
// for dirty writeback flushes and omits FATTR_MTIME_NOW on utimensat(NULL).
func WithWritebackSetAttr(ctx Context) Context {
	return ctx.WithValue(writebackSetAttrKey{}, true)
}

func isWritebackSetAttr(ctx Context) bool {
	ok, _ := ctx.Value(writebackSetAttrKey{}).(bool)
	return ok
}
