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
	"context"
	"errors"
	"sync"
)

// errOwnerCanceled marks a request whose owner gave up because its own context was canceled.
// Waiters must not inherit that cancellation, so they retry and one of them becomes the new owner.
var errOwnerCanceled = errors.New("singleflight owner canceled")

type request struct {
	done chan struct{}
	val  *Page
	dups int
	err  error
}

type Controller struct {
	sync.Mutex
	rs map[string]*request
}

func NewController() *Controller {
	return &Controller{
		rs: make(map[string]*request),
	}
}

// Execute runs fn for key, or waits for the running one and shares its result.
// If the owner's ctx is canceled before fn succeeds, the owner returns its own error
// and a waiter takes over; a waiter whose ctx is canceled returns nil and ctx.Err().
func (con *Controller) Execute(ctx context.Context, key string, fn func() (*Page, error)) (*Page, error) {
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		con.Lock()
		c, ok := con.rs[key]
		if !ok {
			c = &request{done: make(chan struct{})}
			con.rs[key] = c
			con.Unlock()

			val, err := fn()

			con.Lock()
			delete(con.rs, key)
			if err != nil && ctx.Err() != nil {
				c.err = errOwnerCanceled
			} else {
				c.val, c.err = val, err
				for i := 0; i < c.dups; i++ {
					// Acquire for the pending Execute
					c.val.Acquire()
				}
			}
			close(c.done)
			con.Unlock()
			return val, err
		}
		c.dups++
		con.Unlock()

		select {
		case <-c.done:
		case <-ctx.Done():
			con.Lock()
			select {
			case <-c.done:
				// finished concurrently, the owner may have acquired the page for us
				con.Unlock()
				if c.err != errOwnerCanceled {
					c.val.Release()
				}
			default:
				c.dups--
				con.Unlock()
			}
			return nil, ctx.Err()
		}
		if c.err != errOwnerCanceled {
			return c.val, c.err
		}
	}
}

// TryPiggyback waits for the running request of key and shares its result.
// It returns nil, nil if there is none or its owner was canceled.
func (con *Controller) TryPiggyback(key string) (*Page, error) {
	con.Lock()
	if c, ok := con.rs[key]; ok {
		c.dups++
		con.Unlock()
		<-c.done
		if c.err == errOwnerCanceled {
			return nil, nil
		}
		return c.val, c.err
	}
	con.Unlock()
	return nil, nil
}
