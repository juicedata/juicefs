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

package meta

import (
	"sync"
	"syscall"
	"testing"
	"time"
)

type rootAccessTestEngine struct {
	engine
	attr  Attr
	delay time.Duration
	err   syscall.Errno
	done  chan struct{}
	once  sync.Once
}

func (e *rootAccessTestEngine) doGetAttr(_ Context, _ Ino, attr *Attr) syscall.Errno {
	time.Sleep(e.delay)
	*attr = e.attr
	e.once.Do(func() { close(e.done) })
	return e.err
}

func TestAccessRootRequiresRealAttr(t *testing.T) {
	for _, tc := range []struct {
		name  string
		delay time.Duration
		err   syscall.Errno
	}{
		{"lookup error", 0, syscall.EIO},
		{"lookup timeout", 350 * time.Millisecond, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := newBaseMeta("", testConfig())
			t.Cleanup(m.of.close)
			m.setFormat(testFormat())
			eng := &rootAccessTestEngine{delay: tc.delay, err: tc.err, done: make(chan struct{})}
			m.en = eng
			ctx := NewContext(1, 1000, []uint32{1000})
			if got := m.Access(ctx, RootInode, MODE_MASK_R, nil); got == 0 {
				t.Fatal("root access allowed without real attributes")
			}
			<-eng.done
		})
	}
}

func TestAccessRootUsesRealAttr(t *testing.T) {
	m := newBaseMeta("", testConfig())
	t.Cleanup(m.of.close)
	m.setFormat(testFormat())
	m.en = &rootAccessTestEngine{
		attr: Attr{Typ: TypeDirectory, Mode: 0750, Uid: 0, Gid: 0, Full: true},
		done: make(chan struct{}),
	}
	if got := m.Access(NewContext(1, 1000, []uint32{0}), RootInode, MODE_MASK_R, nil); got != 0 {
		t.Fatalf("group member read root: %s", got)
	}
	if got := m.Access(NewContext(1, 1000, []uint32{1000}), RootInode, MODE_MASK_R, nil); got != syscall.EACCES {
		t.Fatalf("other user read root = %s, want EACCES", got)
	}
}
