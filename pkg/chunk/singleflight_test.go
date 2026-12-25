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
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestSingleFlight(t *testing.T) {
	g := NewController()
	gp := &sync.WaitGroup{}
	var cache sync.Map
	var n int32
	var piggyback atomic.Int64
	iters := 100000
	errCh := make(chan error, iters)

	for i := 0; i < iters; i++ {
		gp.Add(2)
		go func(k int) {
			p, _ := g.Execute(context.Background(), strconv.Itoa(k/100), func() (*Page, error) {
				time.Sleep(time.Microsecond * 500000) // In most cases 500ms is enough to run 100 goroutines
				atomic.AddInt32(&n, 1)
				page := NewOffPage(100)
				copy(page.Data, make([]byte, 100)) // zeroed
				copy(page.Data, strconv.Itoa(k/100))
				return page, nil
			})
			p.Release()
			cache.LoadOrStore(strconv.Itoa(k/100), p)
			gp.Done()
		}(i)
		go func(k int) {
			defer gp.Done()
			page, _ := g.TryPiggyback(strconv.Itoa(k / 100))
			if page != nil {
				expected := make([]byte, 100)
				copy(expected, strconv.Itoa(k/100))
				if bytes.Compare(page.Data, expected) != 0 {
					errCh <- fmt.Errorf("got %x, want %x, key: %d", page.Data, expected, k/100)
				}
				page.Release()
				piggyback.Add(1)
			}
		}(i)
	}
	gp.Wait()
	close(errCh)

	for err := range errCh {
		t.Fatalf("Test failed: %v", err)
	}

	nv := int(atomic.LoadInt32(&n))
	if nv != iters/100 {
		t.Fatalf("singleflight doesn't take effect: %v", nv)
	}
	if piggyback.Load() == 0 {
		t.Fatal("never piggybacked?")
	}

	// verify the ref
	cache.Range(func(key any, value any) bool {
		if value.(*Page).refs != 0 {
			t.Fatalf("refs of page is not 0, got: %d, key: %s", value.(*Page).refs, key)
		}
		return true
	})
}

func waitForDups(t *testing.T, g *Controller, key string, dups int) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		g.Lock()
		c, ok := g.rs[key]
		joined := ok && c.dups == dups
		g.Unlock()
		if joined {
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatalf("waiters of %s did not reach %d", key, dups)
}

func TestSingleFlightCancel(t *testing.T) {
	type result struct {
		p   *Page
		err error
	}
	execute := func(g *Controller, ctx context.Context, fn func() (*Page, error)) chan result {
		ch := make(chan result, 1)
		go func() {
			p, err := g.Execute(ctx, "k", fn)
			ch <- result{p, err}
		}()
		return ch
	}
	recv := func(t *testing.T, ch chan result) result {
		t.Helper()
		select {
		case r := <-ch:
			if r.p != nil {
				t.Cleanup(r.p.Release)
			}
			return r
		case <-time.After(5 * time.Second):
			t.Fatal("Execute did not return")
			return result{}
		}
	}

	t.Run("waiter takes over when owner is canceled", func(t *testing.T) {
		g := NewController()
		ownerCtx, cancelOwner := context.WithCancel(context.Background())
		started := make(chan struct{})
		ownerPage := NewOffPage(1)
		owner := execute(g, ownerCtx, func() (*Page, error) {
			close(started)
			<-ownerCtx.Done()
			return ownerPage, ownerCtx.Err()
		})
		<-started
		waiterPage := NewOffPage(1)
		waiter := execute(g, context.Background(), func() (*Page, error) {
			return waiterPage, nil
		})
		waitForDups(t, g, "k", 1)
		cancelOwner()

		r := recv(t, owner)
		if r.p != ownerPage || !errors.Is(r.err, context.Canceled) {
			t.Fatalf("owner got %v, %v", r.p, r.err)
		}
		r = recv(t, waiter)
		if r.p != waiterPage || r.err != nil {
			t.Fatalf("waiter got %v, %v, want its own page", r.p, r.err)
		}
		if ownerPage.refs != 1 || waiterPage.refs != 1 {
			t.Fatalf("refs: owner %d, waiter %d", ownerPage.refs, waiterPage.refs)
		}
	})

	t.Run("waiter leaves when its ctx is canceled", func(t *testing.T) {
		g := NewController()
		release := make(chan struct{})
		ownerPage := NewOffPage(1)
		owner := execute(g, context.Background(), func() (*Page, error) {
			<-release
			return ownerPage, nil
		})
		waitForDups(t, g, "k", 0)
		waiterCtx, cancelWaiter := context.WithCancel(context.Background())
		waiter := execute(g, waiterCtx, func() (*Page, error) {
			t.Error("canceled waiter should not run fn")
			return nil, nil
		})
		waitForDups(t, g, "k", 1)
		cancelWaiter()

		r := recv(t, waiter)
		if r.p != nil || !errors.Is(r.err, context.Canceled) {
			t.Fatalf("waiter got %v, %v", r.p, r.err)
		}
		close(release)
		r = recv(t, owner)
		if r.p != ownerPage || r.err != nil {
			t.Fatalf("owner got %v, %v", r.p, r.err)
		}
		if ownerPage.refs != 1 {
			t.Fatalf("refs of owner page: %d", ownerPage.refs)
		}
	})

	t.Run("range waiter leaves a shared read on cancellation", func(t *testing.T) {
		g := NewController()
		release := make(chan struct{})
		unblock := sync.OnceFunc(func() { close(release) })
		defer unblock()
		owner := execute(g, context.Background(), func() (*Page, error) {
			<-release
			return NewOffPage(1), nil
		})
		waitForDups(t, g, "k", 0)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		waiter := make(chan result, 1)
		go func() {
			p, err := g.tryPiggyback(ctx, "k")
			waiter <- result{p, err}
		}()
		waitForDups(t, g, "k", 1)
		cancel()
		if r := recv(t, waiter); r.p != nil || !errors.Is(r.err, context.Canceled) {
			t.Fatalf("canceled waiter got %v, %v", r.p, r.err)
		}
		unblock()
		if r := recv(t, owner); r.err != nil || r.p.refs != 1 {
			t.Fatalf("owner got %v, %v", r.p, r.err)
		}
	})

	t.Run("result is shared if fn succeeds before owner is canceled", func(t *testing.T) {
		g := NewController()
		ownerCtx, cancelOwner := context.WithCancel(context.Background())
		release := make(chan struct{})
		ownerPage := NewOffPage(1)
		owner := execute(g, ownerCtx, func() (*Page, error) {
			<-release
			cancelOwner()
			return ownerPage, nil
		})
		waitForDups(t, g, "k", 0)
		waiter := execute(g, context.Background(), func() (*Page, error) {
			t.Error("waiter should share the result")
			return nil, nil
		})
		waitForDups(t, g, "k", 1)
		close(release)

		for _, ch := range []chan result{owner, waiter} {
			r := recv(t, ch)
			if r.p != ownerPage || r.err != nil {
				t.Fatalf("got %v, %v", r.p, r.err)
			}
		}
		if ownerPage.refs != 2 {
			t.Fatalf("refs of shared page: %d", ownerPage.refs)
		}
	})

	t.Run("other errors are shared", func(t *testing.T) {
		g := NewController()
		release := make(chan struct{})
		ownerPage := NewOffPage(1)
		errFetch := errors.New("fetch failed")
		owner := execute(g, context.Background(), func() (*Page, error) {
			<-release
			return ownerPage, errFetch
		})
		waitForDups(t, g, "k", 0)
		waiter := execute(g, context.Background(), func() (*Page, error) {
			t.Error("waiter should share the error")
			return nil, nil
		})
		waitForDups(t, g, "k", 1)
		close(release)

		for _, ch := range []chan result{owner, waiter} {
			if r := recv(t, ch); r.err != errFetch {
				t.Fatalf("got %v", r.err)
			}
		}
	})

	t.Run("piggyback gets nothing when owner is canceled", func(t *testing.T) {
		g := NewController()
		ownerCtx, cancelOwner := context.WithCancel(context.Background())
		ownerPage := NewOffPage(1)
		owner := execute(g, ownerCtx, func() (*Page, error) {
			<-ownerCtx.Done()
			return ownerPage, ownerCtx.Err()
		})
		waitForDups(t, g, "k", 0)
		piggyback := make(chan result, 1)
		go func() {
			p, err := g.TryPiggyback("k")
			piggyback <- result{p, err}
		}()
		waitForDups(t, g, "k", 1)
		cancelOwner()

		if r := recv(t, piggyback); r.p != nil || r.err != nil {
			t.Fatalf("piggyback got %v, %v", r.p, r.err)
		}
		recv(t, owner)
		if ownerPage.refs != 1 {
			t.Fatalf("refs of owner page: %d", ownerPage.refs)
		}
	})
}
