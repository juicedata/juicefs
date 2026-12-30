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

// Execute may return a nil page when the caller's context is canceled.
// The caller must release any non-nil page, even when an error is returned.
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

		if err := con.wait(ctx, key, c); err != nil {
			return nil, err
		}
		if c.err != errOwnerCanceled {
			return c.val, c.err
		}
	}
}

func (con *Controller) wait(ctx context.Context, key string, c *request) error {
	select {
	case <-c.done:
	case <-ctx.Done():
		con.Lock()
		if con.rs[key] == c {
			c.dups--
			con.Unlock()
			return ctx.Err()
		}
		con.Unlock()
	}
	return nil
}

func (con *Controller) TryPiggyback(key string) (*Page, error) {
	return con.tryPiggyback(context.Background(), key)
}

func (con *Controller) tryPiggyback(ctx context.Context, key string) (*Page, error) {
	con.Lock()
	if c, ok := con.rs[key]; ok {
		c.dups++
		con.Unlock()
		if err := con.wait(ctx, key, c); err != nil {
			return nil, err
		}
		if c.err == errOwnerCanceled {
			return nil, nil
		}
		return c.val, c.err
	}
	con.Unlock()
	return nil, nil
}
