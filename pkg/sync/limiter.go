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

package sync

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"sync"
	"sync/atomic"
	"time"

	"github.com/juicedata/juicefs/pkg/utils"
	"github.com/juju/ratelimit"
)

type mixedLimiter struct {
	global *globalLimit
	local  *ratelimit.Bucket
}

func (l *mixedLimiter) Wait(count int64) {
	if l.global != nil && l.global.healthy.Load() {
		if l.global.wait(count) {
			return
		}
	}
	if l.local == nil {
		return
	}
	l.local.Wait(count)
}

type globalLimit struct {
	sync.Mutex
	balance int64
	due     time.Time
	need    int64
	waiters []*sync.Cond

	address   string
	localBW   int64
	healthy   atomic.Bool
	lastProbe time.Time
}
type req struct {
	// Positive numbers indicate a request, negative numbers indicate a payback.
	Bytes int64 `json:"bytes"`
}

type resp struct {
	Granted int64 `json:"granted"` // bytes
	Expired int64 `json:"expired"` // Millisecond
}

func (l *globalLimit) request(ask int64) (granted int64, expired int64, err error) {
	defer func() {
		ok := err == nil
		if prev := l.healthy.Swap(ok); prev && !ok {
			if l.localBW > 0 {
				logger.Warnf("traffic control %s is unavailable, switch to local bwlimit %s", l.address, utils.Mbps(l.localBW))
			} else {
				logger.Warnf("traffic control %s is unavailable, run without rate limit", l.address)
			}
		}
	}()
	r := req{Bytes: ask}
	data, err := json.Marshal(r)
	if err != nil {
		return 0, 0, err
	}
	result, err := http.Post(l.address, "application/json", bytes.NewReader(data))
	if err != nil || result.StatusCode != http.StatusOK {
		var status string
		if result != nil {
			status = http.StatusText(result.StatusCode)
		}
		logger.Warnf("request traffic control %s failed: %s, http status: %s", l.address, err, status)
		if err == nil {
			err = fmt.Errorf("http status: %s", status)
		}
		return 0, 0, err
	}
	defer result.Body.Close()
	content, err := io.ReadAll(result.Body)
	if err != nil {
		return 0, 0, err
	}
	res := resp{}
	if err = json.Unmarshal(content, &res); err != nil {
		return 0, 0, err
	}
	return res.Granted, res.Expired, nil
}

func (l *globalLimit) wait(bytes int64) bool {
	l.Lock()
	defer l.Unlock()
	if bytes <= 0 || l.balance >= bytes && len(l.waiters) == 0 {
		l.balance -= bytes
		return true
	}
	if !l.healthy.Load() {
		return false
	}
	l.need += bytes

	var me = sync.NewCond(l)
	l.waiters = append(l.waiters, me)
	for l.waiters[0] != me {
		me.Wait()
	}

	ok := l.balance >= bytes || l.requestMoreLocked(bytes)
	if ok {
		l.balance -= bytes
	}
	l.need -= bytes
	l.waiters = l.waiters[1:]
	if len(l.waiters) > 0 {
		l.waiters[0].Signal()
	}
	return ok
}

func (l *globalLimit) requestMoreLocked(bytes int64) bool {
	if !l.healthy.Load() {
		return false
	}
	// request credit for other waiters together
	ask := l.need - l.balance
	if ask >= bytes*10 {
		// don't wait for too long
		ask = bytes * 10
	}
	l.Unlock()
	granted, expire, err := l.request(ask)
	l.Lock()
	if err != nil {
		return false
	}
	l.balance += granted
	l.due = time.Now().Add(time.Millisecond * time.Duration(expire))
	logger.Debugf("grant %d from %s until %s", granted, l.address, l.due)
	return true
}

func (l *globalLimit) checkBalance() {
	now := time.Now()
	if !l.healthy.Load() {
		if time.Since(l.lastProbe) >= time.Second {
			l.lastProbe = now
			if _, _, err := l.request(0); err == nil {
				if l.localBW > 0 {
					logger.Infof("traffic control %s recovered, switch back to global limit from local bwlimit %s", l.address, utils.Mbps(l.localBW))
				} else {
					logger.Infof("traffic control %s recovered, switch back to global limit", l.address)
				}
			}
		}
		return
	}
	l.Lock()
	if l.balance > 0 && l.need == 0 && l.due.Before(now) {
		payback := l.balance
		if payback > 1<<30 {
			payback = 1 << 30
		}
		l.balance -= payback
		l.Unlock()
		_, _, _ = l.request(-payback)
	} else {
		l.Unlock()
	}
}
