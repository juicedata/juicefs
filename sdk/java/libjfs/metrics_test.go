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

package main

import (
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/golang/snappy"
	"github.com/juicedata/juicefs/pkg/chunk"
	"github.com/juicedata/juicefs/pkg/fs"
	"github.com/juicedata/juicefs/pkg/meta"
	"github.com/juicedata/juicefs/pkg/object"
	"github.com/juicedata/juicefs/pkg/vfs"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/push"
	"github.com/prometheus/common/expfmt"
	"github.com/prometheus/prometheus/prompb"
	"github.com/stretchr/testify/require"
)

func TestPushLabelsRegisterer(t *testing.T) {
	registry := prometheus.NewPedanticRegistry()
	reg := pushLabelsRegisterer{
		Registerer: prometheus.WrapRegistererWithPrefix("juicefs_", registry),
		labels:     prometheus.Labels{"store": "custom"},
	}
	reg.MustRegister(prometheus.NewGauge(prometheus.GaugeOpts{
		Name: "existing_metric", ConstLabels: prometheus.Labels{"store": "original"},
	}))
	require.NoError(t, reg.Register(prometheus.NewCounter(prometheus.CounterOpts{Name: "optional_metric_total"})))
	require.Equal(t, prometheus.Labels{"store": "custom"}, reg.PushLabels())
	families, err := registry.Gather()
	require.NoError(t, err)
	require.Len(t, families, 2)
	require.Equal(t, "juicefs_existing_metric", families[0].GetName())
	require.Len(t, families[0].Metric[0].Label, 1)
	require.Equal(t, "original", families[0].Metric[0].Label[0].GetValue())
	require.Equal(t, "juicefs_optional_metric_total", families[1].GetName())
	require.Empty(t, families[1].Metric[0].Label)
}

type metricsRoundTripper func(*http.Request) (*http.Response, error)

func (f metricsRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func TestMetricsPushLabels(t *testing.T) {
	registry := prometheus.NewPedanticRegistry()
	reg := pushLabelsRegisterer{
		Registerer: prometheus.WrapRegistererWithPrefix("juicefs_", registry),
		labels:     prometheus.Labels{"store": "custom"},
	}
	gauge := prometheus.NewGauge(prometheus.GaugeOpts{Name: "existing_metric"})
	gauge.Set(3)
	reg.MustRegister(gauge)
	counter := prometheus.NewCounter(prometheus.CounterOpts{Name: "optional_metric_total"})
	counter.Add(7)
	require.NoError(t, reg.Register(counter))

	t.Run("Pushgateway", func(t *testing.T) {
		requests := 0
		client := &http.Client{Transport: metricsRoundTripper(func(req *http.Request) (*http.Response, error) {
			defer req.Body.Close()
			requests++
			require.Contains(t, req.URL.Path, "/store/custom")
			body, err := io.ReadAll(req.Body)
			require.NoError(t, err)
			require.Equal(t, 1, strings.Count(string(body), "\njuicefs_existing_metric 3\n"))
			require.Equal(t, 1, strings.Count(string(body), "\njuicefs_optional_metric_total 7\n"))
			return &http.Response{StatusCode: http.StatusAccepted, Body: http.NoBody}, nil
		})}
		pusher := push.New("http://unused.invalid", "juicefs").Gatherer(registry).
			Client(client).Format(expfmt.NewFormat(expfmt.TypeTextPlain))
		for name, value := range reg.PushLabels() {
			pusher.Grouping(name, value)
		}
		require.NoError(t, pusher.Push())
		require.Equal(t, 1, requests)
	})

	t.Run("Graphite", func(t *testing.T) {
		server, err := newMockGraphite("127.0.0.1:0")
		require.NoError(t, err)
		defer server.Close()
		bridge, err := NewBridge(&Config{
			URL: server.Addr().String(), Gatherer: registry, UseTags: true, CommonLabels: reg.PushLabels(),
		})
		require.NoError(t, err)
		require.NoError(t, bridge.Push())
		select {
		case body := <-server.readc:
			require.Len(t, strings.Split(strings.TrimSpace(body), "\n"), 2)
			require.Equal(t, 1, strings.Count(body, "juicefs_existing_metric;store=custom 3 "))
			require.Equal(t, 1, strings.Count(body, "juicefs_optional_metric_total;store=custom 7 "))
		case err := <-server.errc:
			t.Fatal(err)
		case <-time.After(time.Second):
			t.Fatal("no metrics received by Graphite")
		}
	})

	t.Run("remote write", func(t *testing.T) {
		writer, err := NewRemoteWriter(&RemoteWriteConfig{
			URL: "http://unused.invalid", Gatherer: registry, CommonLabels: reg.PushLabels(),
		})
		require.NoError(t, err)
		requests := 0
		writer.client.Transport = metricsRoundTripper(func(req *http.Request) (*http.Response, error) {
			defer req.Body.Close()
			requests++
			body, err := io.ReadAll(req.Body)
			require.NoError(t, err)
			body, err = snappy.Decode(nil, body)
			require.NoError(t, err)
			var batch prompb.WriteRequest
			require.NoError(t, batch.Unmarshal(body))
			require.Len(t, batch.Timeseries, 2)
			values := make(map[string]float64)
			for _, series := range batch.Timeseries {
				labels := make(map[string]string)
				for _, label := range series.Labels {
					require.NotContains(t, labels, label.Name)
					labels[label.Name] = label.Value
				}
				require.Len(t, labels, 2)
				require.Equal(t, "custom", labels["store"])
				require.NotContains(t, values, labels["__name__"])
				require.Len(t, series.Samples, 1)
				values[labels["__name__"]] = series.Samples[0].Value
			}
			require.Equal(t, map[string]float64{"juicefs_existing_metric": 3, "juicefs_optional_metric_total": 7}, values)
			return &http.Response{StatusCode: http.StatusOK, Body: http.NoBody}, nil
		})
		require.NoError(t, writer.Push())
		require.Equal(t, 1, requests)
	})
}

func TestMetricsPusherDefaultInterval(t *testing.T) {
	p0 := newMetricsPusher("PushGateway", 0, func() error { return nil })
	require.Equal(t, defaultPushInterval, p0.interval)
	pNeg := newMetricsPusher("PushGateway", -time.Second, func() error { return nil })
	require.Equal(t, defaultPushInterval, pNeg.interval)
}

func TestMetricsPusherFlushCloseOrdering(t *testing.T) {
	t.Run("flush after markClosing skips", func(t *testing.T) {
		var count atomic.Int32
		p := newMetricsPusher("PushGateway", time.Hour, func() error {
			count.Add(1)
			return nil
		})
		p.start()

		p.markClosing()
		p.close()
		require.Equal(t, int32(1), count.Load())

		// A stale flush scheduled before close must not push after close completes.
		p.flush()
		require.Equal(t, int32(1), count.Load())
	})

	t.Run("close waits for inflight flush then pushes last", func(t *testing.T) {
		entered := make(chan struct{})
		release := make(chan struct{})
		var mu sync.Mutex
		var order []int
		var calls atomic.Int32

		p := newMetricsPusher("PushGateway", time.Hour, func() error {
			n := int(calls.Add(1))
			if n == 1 {
				close(entered)
				<-release
			}
			mu.Lock()
			order = append(order, n)
			mu.Unlock()
			return nil
		})
		p.start()

		flushDone := make(chan struct{})
		go func() {
			defer close(flushDone)
			p.flush()
		}()
		<-entered

		// Another handle terminates the filesystem while the first flush is in flight.
		p.markClosing()
		closeDone := make(chan struct{})
		go func() {
			defer close(closeDone)
			p.close()
		}()

		// A third handle's delayed flush must skip even if it contends for mu.
		lateFlushDone := make(chan struct{})
		go func() {
			defer close(lateFlushDone)
			p.flush()
		}()

		select {
		case <-closeDone:
			t.Fatal("close returned while an in-flight flush was still running")
		case <-time.After(30 * time.Millisecond):
		}

		close(release)
		<-flushDone
		<-closeDone
		<-lateFlushDone

		mu.Lock()
		defer mu.Unlock()
		require.Equal(t, []int{1, 2}, order)
	})
}

func TestMetricsPusherFaultIsolationAndParallelClose(t *testing.T) {
	slowEntered := make(chan struct{})
	slowRelease := make(chan struct{})
	var slowOnce sync.Once
	slow := newMetricsPusher("Graphite", 15*time.Millisecond, func() error {
		slowOnce.Do(func() { close(slowEntered) })
		<-slowRelease
		return nil
	})
	var fastCount atomic.Int32
	fast := newMetricsPusher("PushGateway", 15*time.Millisecond, func() error {
		fastCount.Add(1)
		return nil
	})
	slow.start()
	fast.start()

	<-slowEntered
	require.Eventually(t, func() bool {
		return fastCount.Load() >= 3
	}, time.Second, 10*time.Millisecond, "healthy target must keep ticking while another target blocks")

	close(slowRelease)
	runPushers([]*metricsPusher{slow, fast}, (*metricsPusher).close)

	// Verify parallel close across targets does not stack timeouts serially.
	sleepPush := func() error {
		time.Sleep(120 * time.Millisecond)
		return nil
	}
	p1 := newMetricsPusher("PushGateway", time.Hour, sleepPush)
	p2 := newMetricsPusher("RemoteWrite", time.Hour, sleepPush)
	p1.start()
	p2.start()

	start := time.Now()
	runPushers([]*metricsPusher{p1, p2}, (*metricsPusher).close)
	require.Less(t, time.Since(start), 220*time.Millisecond)
}

func newTestLibjfsFS(t *testing.T, name string) *fs.FileSystem {
	t.Helper()
	dir := t.TempDir()
	metaURL := "sqlite3://" + filepath.Join(dir, "meta.db")
	m := meta.NewClient(metaURL, meta.DefaultConf())
	format := &meta.Format{
		Name:      name,
		UUID:      "test-" + name,
		Storage:   "file",
		Bucket:    filepath.Join(dir, "chunks") + "/",
		BlockSize: 4096,
	}
	require.NoError(t, m.Init(format, true))
	require.NoError(t, m.NewSession(false))
	blob, err := object.CreateStorage(format.Storage, format.Bucket, "", "", "")
	require.NoError(t, err)
	chunkConf := chunk.Config{
		BlockSize:  format.BlockSize * 1024,
		CacheDir:   "memory",
		BufferSize: 32 << 20,
		MaxUpload:  1,
		AutoCreate: true,
	}
	store := chunk.NewCachedStore(blob, chunkConf, nil)
	vfsConf := &vfs.Config{
		Meta:   meta.DefaultConf(),
		Format: *format,
		Chunk:  &chunkConf,
	}
	jfs, err := fs.NewFileSystem(vfsConf, m, store, prometheus.NewRegistry())
	require.NoError(t, err)
	t.Cleanup(func() { _ = m.Shutdown() })
	return jfs
}

func TestMetricsPusherPerFilesystemLifecycle(t *testing.T) {
	var mu sync.Mutex
	counts := make(map[string]int)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		for _, vol := range []string{"slow", "fast"} {
			if strings.Contains(r.URL.Path, "/vol_name/"+vol) {
				counts[vol]++
			}
		}
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(server.Close)

	countOf := func(vol string) int {
		mu.Lock()
		defer mu.Unlock()
		return counts[vol]
	}

	makeFactory := func(vol string, interval time.Duration) func() (*fs.FileSystem, []*metricsPusher) {
		return func() (*fs.FileSystem, []*metricsPusher) {
			jfs := newTestLibjfsFS(t, vol)
			reg := prometheus.NewRegistry()
			g := prometheus.NewGauge(prometheus.GaugeOpts{Name: "juicefs_test_metric"})
			g.Set(1)
			reg.MustRegister(g)
			p := newGatewayPusher(server.URL, "", interval, reg, map[string]string{"vol_name": vol})
			return jfs, []*metricsPusher{p}
		}
	}

	// First filesystem uses a 1-hour interval; a second filesystem with a short interval
	// must push at its own interval rather than inheriting the first client's interval.
	slowConf := javaConf{PushGateway: server.URL, PushInterval: "1h"}
	hSlow := getOrCreate("slow", "u", "g", "root", "root", slowConf, makeFactory("slow", time.Hour))
	require.NotZero(t, hSlow)
	slowKey := fsKey{name: "slow", conf: cleanConf(slowConf)}
	t.Cleanup(func() {
		fslock.Lock()
		ws := activefs[slowKey]
		delete(activefs, slowKey)
		fslock.Unlock()
		if len(ws) > 0 {
			for _, p := range ws[0].pushers {
				p.markClosing()
			}
			_ = ws[0].Close()
			runPushers(ws[0].pushers, (*metricsPusher).close)
		}
	})

	fastConf := javaConf{PushGateway: server.URL, PushInterval: "30ms"}
	hFast1 := getOrCreate("fast", "u1", "g", "root", "root", fastConf, makeFactory("fast", 30*time.Millisecond))
	require.NotZero(t, hFast1)
	t.Cleanup(func() { jfs_term(0, hFast1, 1) })
	// Second handle with identical config shares the same FileSystem and pusher.
	hFast2 := getOrCreate("fast", "u2", "g", "root", "root", fastConf, func() (*fs.FileSystem, []*metricsPusher) {
		t.Fatal("shared filesystem should not invoke factory twice")
		return nil, nil
	})
	require.NotZero(t, hFast2)
	t.Cleanup(func() { jfs_term(0, hFast2, 1) })

	require.Eventually(t, func() bool {
		return countOf("fast") >= 2
	}, 2*time.Second, 15*time.Millisecond, "second filesystem must use its own short interval")
	require.Zero(t, countOf("slow"), "first filesystem with 1h interval should not have ticked")

	// Closing the first shared handle flushes once and keeps periodic pushes alive.
	require.Zero(t, jfs_term(0, hFast1, 1))
	afterFirst := countOf("fast")
	require.Eventually(t, func() bool {
		return countOf("fast") > afterFirst
	}, 2*time.Second, 15*time.Millisecond, "pusher must keep running while another handle is open")

	// Closing the last shared handle with terminate=1 does one final push and stops.
	beforeFinal := countOf("fast")
	require.Zero(t, jfs_term(0, hFast2, 1))
	afterFinal := countOf("fast")
	require.Greater(t, afterFinal, beforeFinal, "final push must run on terminate=1")
	time.Sleep(120 * time.Millisecond)
	require.Equal(t, afterFinal, countOf("fast"), "pushing must stop after last sharing handle terminates")

	// Closing with terminate=0 triggers a flush push and keeps the filesystem/pusher reusable;
	// terminating the reopened handle with terminate=1 must close the filesystem and stop pushers.
	require.Zero(t, jfs_term(0, hSlow, 0))
	require.Equal(t, 1, countOf("slow"), "terminate=0 must flush once")
	hSlowReuse := getOrCreate("slow", "u2", "g", "root", "root", slowConf, func() (*fs.FileSystem, []*metricsPusher) {
		t.Fatal("terminate=0 should keep filesystem reusable")
		return nil, nil
	})
	require.NotZero(t, hSlowReuse)
	t.Cleanup(func() { jfs_term(0, hSlowReuse, 1) })
	slowPushers := F(hSlowReuse).pushers
	require.Len(t, slowPushers, 1)

	require.Zero(t, jfs_term(0, hSlowReuse, 1))
	require.Equal(t, 2, countOf("slow"), "terminating reopened handle must run final push")
	require.True(t, slowPushers[0].closing.Load(), "reopened handle's pusher must be closed on terminate=1")
	select {
	case <-slowPushers[0].done:
	default:
		t.Fatal("reopened handle's pusher goroutine must have exited")
	}
	fslock.Lock()
	_, stillActive := activefs[slowKey]
	fslock.Unlock()
	require.False(t, stillActive, "activefs entry must be removed after terminating reopened handle")
}

func TestMetricsPusherInitFailureDoesNotStart(t *testing.T) {
	var pushed atomic.Int32
	conf := javaConf{PushGateway: "http://unused.invalid", PushInterval: "10ms"}

	// Factory returns nil: no pusher started.
	h := getOrCreate("fail-init", "u", "g", "root", "root", conf, func() (*fs.FileSystem, []*metricsPusher) {
		_ = newMetricsPusher("PushGateway", 10*time.Millisecond, func() error {
			pushed.Add(1)
			return nil
		})
		return nil, nil
	})
	require.Zero(t, h)

	// Factory succeeds but guidMask fails: returned pusher must not be started.
	badMaskConf := javaConf{GuidMask: "invalid-mask", PushInterval: "10ms"}
	jfs := newTestLibjfsFS(t, "fail-mask")
	defer func() { _ = jfs.Close() }()
	h = getOrCreate("fail-mask", "u", "g", "root", "root", badMaskConf, func() (*fs.FileSystem, []*metricsPusher) {
		p := newMetricsPusher("PushGateway", 10*time.Millisecond, func() error {
			pushed.Add(1)
			return nil
		})
		return jfs, []*metricsPusher{p}
	})
	require.Zero(t, h)

	time.Sleep(50 * time.Millisecond)
	require.Zero(t, pushed.Load())
}

func TestMetricsPusherGraphiteStalledWriteClose(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer ln.Close()

	accepted := make(chan struct{}, 8)
	var mu sync.Mutex
	var conns []net.Conn
	t.Cleanup(func() {
		mu.Lock()
		for _, c := range conns {
			_ = c.Close()
		}
		mu.Unlock()
	})
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			if tc, ok := c.(*net.TCPConn); ok {
				_ = tc.SetReadBuffer(4096)
			}
			mu.Lock()
			conns = append(conns, c)
			mu.Unlock()
			select {
			case accepted <- struct{}{}:
			default:
			}
		}
	}()

	// Register enough metric payload (~4 MiB) to fill TCP send/receive buffers on a non-reading peer.
	reg := prometheus.NewRegistry()
	gv := prometheus.NewGaugeVec(prometheus.GaugeOpts{Name: "juicefs_stalled_write_test"}, []string{"k", "pad"})
	reg.MustRegister(gv)
	pad := strings.Repeat("x", 2048)
	for i := 0; i < 2000; i++ {
		gv.WithLabelValues(strconv.Itoa(i), pad).Set(float64(i))
	}

	bridge, err := NewBridge(&Config{
		URL:           ln.Addr().String(),
		Gatherer:      reg,
		UseTags:       true,
		Timeout:       50 * time.Millisecond,
		ErrorHandling: ContinueOnError,
	})
	require.NoError(t, err)

	err = bridge.Push()
	var netErr net.Error
	require.ErrorAs(t, err, &netErr)
	require.True(t, netErr.Timeout(), "expected write timeout error, got: %v", err)
	<-accepted

	p := newMetricsPusher("Graphite", 10*time.Millisecond, bridge.Push)
	p.start()
	select {
	case <-accepted:
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for periodic Graphite push to connect")
	}

	closeDone := make(chan struct{})
	go func() {
		defer close(closeDone)
		p.close()
	}()
	select {
	case <-closeDone:
	case <-time.After(time.Second):
		t.Fatal("metricsPusher.close blocked on stalled Graphite write")
	}
}
