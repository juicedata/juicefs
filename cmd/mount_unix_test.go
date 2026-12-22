//go:build !windows
// +build !windows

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

package cmd

import (
	"errors"
	"testing"
	"time"

	"github.com/juicedata/juicefs/pkg/chunk"
	"github.com/stretchr/testify/require"
)

func TestUpgradeStorageHandoff(t *testing.T) {
	conf := chunk.Config{CacheDir: "memory", BlockSize: 1 << 20, MaxUpload: 1, MaxDownload: 1, Compress: "lz4"}
	blob := &mountTestStore{}
	store := chunk.NewCachedStore(blob, conf, nil)
	w, err := chunk.NewCompactionWriter(store, 1, 0)
	require.NoError(t, err)
	stop := func() bool { blob.calls = append(blob.calls, "stop"); return true }
	save := func() error { blob.calls = append(blob.calls, "save"); return nil }
	ready, err := prepareUpgrade(store, stop, save, time.Second)
	require.NoError(t, err)
	require.False(t, ready)
	require.Empty(t, blob.calls, "busy storage must leave FUSE serving requests")
	w.Abort()
	chunk.Drain(store)
	ready, err = prepareUpgrade(store, func() bool { return false }, save, time.Second)
	require.NoError(t, err)
	require.False(t, ready)
	require.Empty(t, blob.calls)
	failed := errors.New("save failed")
	ready, err = prepareUpgrade(store, stop, func() error { return failed }, time.Second)
	require.ErrorIs(t, err, failed)
	require.False(t, ready)
	require.Equal(t, []string{"stop"}, blob.calls)
	blob.calls = nil
	ready, err = prepareUpgrade(store, stop, save, time.Second)
	require.NoError(t, err)
	require.True(t, ready)
	require.Equal(t, []string{"stop", "save", "shutdown"}, blob.calls)
}

func TestUpgradeBoundsLateWork(t *testing.T) {
	blob := &mountTestStore{}
	store := chunk.NewCachedStore(blob, chunk.Config{CacheDir: "memory", BlockSize: 1 << 20, MaxUpload: 1, MaxDownload: 1, Compress: "lz4"}, nil)
	var w chunk.Writer
	done := make(chan bool, 1)
	late := make(chan chunk.Writer, 1)
	go func() {
		ready, err := prepareUpgrade(store, func() bool { return true }, func() error {
			w, err := chunk.NewCompactionWriter(store, 2, 0)
			late <- w
			return err
		}, 30*time.Millisecond)
		done <- ready && err == nil
	}()
	select {
	case w = <-late:
		require.NotNil(t, w)
	case <-time.After(time.Second):
		t.Fatal("handoff did not save state")
	}
	select {
	case ok := <-done:
		require.True(t, ok)
	case <-time.After(time.Second):
		w.Abort()
		t.Fatal("blocked storage prevented handoff")
	}
	require.Empty(t, blob.calls, "the timeout must not close an active backend")
	w.Abort()
	chunk.Shutdown(store)
	require.Equal(t, []string{"shutdown"}, blob.calls)
}
