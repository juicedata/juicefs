/*
 * JuiceFS, Copyright 2021 Juicedata, Inc.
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
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/juicedata/juicefs/pkg/object"
	"github.com/juicedata/juicefs/pkg/utils"
	"github.com/stretchr/testify/require"
)

func writeSmallBlocks(mountDir string) error {
	file, err := os.OpenFile(
		filepath.Join(mountDir, "test.txt"),
		os.O_WRONLY|os.O_TRUNC|os.O_CREATE,
		0666,
	)
	if err != nil {
		return err
	}
	defer file.Close()

	content := []byte(strings.Repeat("aaaaaaaabbbbbbbb", 256))
	for k := 0; k < 64; k++ {
		if _, err = file.Write(content); err != nil {
			return err
		}
		if err = file.Sync(); err != nil {
			return err
		}
	}

	return nil
}

func getFileCount(dir string) int {
	files, _ := os.ReadDir(dir)
	count := 0
	for _, f := range files {
		if f.IsDir() {
			count += getFileCount(filepath.Join(dir, f.Name()))
		} else {
			count++
		}
	}

	return count
}

func TestGc(t *testing.T) {
	var bucket string
	mountTemp(t, &bucket, []string{"--trash-days=0", "--hash-prefix"}, nil)
	defer umountTemp(t)

	if err := writeSmallBlocks(testMountPoint); err != nil {
		t.Fatalf("write small blocks failed: %s", err)
	}
	dataDir := filepath.Join(bucket, testVolume, "chunks")
	beforeCompactFileNum := getFileCount(dataDir)
	if err := Main([]string{"", "gc", "--compact", testMeta}); err != nil {
		t.Fatalf("gc compact failed: %s", err)
	}
	afterCompactFileNum := getFileCount(dataDir)
	if beforeCompactFileNum <= afterCompactFileNum {
		t.Fatalf("blocks before gc compact %d <= after %d", beforeCompactFileNum, afterCompactFileNum)
	}

	for i := 0; i < 10; i++ {
		filename := fmt.Sprintf("%s/f%d.txt", testMountPoint, i)
		if err := os.WriteFile(filename, []byte("test"), 0644); err != nil {
			t.Fatalf("write file failed: %s", err)
		}
	}

	os.Setenv("JFS_GC_SKIPPEDTIME", "0")
	defer os.Unsetenv("JFS_GC_SKIPPEDTIME")
	t.Logf("JFS_GC_SKIPPEDTIME is %s", os.Getenv("JFS_GC_SKIPPEDTIME"))

	const leakedID = 123456789
	leaked := filepath.Join(
		dataDir,
		fmt.Sprintf("%02X", leakedID%256),
		fmt.Sprintf("%d", leakedID/1000/1000),
		fmt.Sprintf("%d_0_1048576", leakedID),
	)
	require.NoError(t, os.MkdirAll(filepath.Dir(leaked), 0755))
	leakedData := []byte(strings.Repeat("aaaaaaaabbbbbbbb", 64*1024))
	require.NoError(t, os.WriteFile(leaked, leakedData, 0644))
	time.Sleep(time.Second * 3)

	if err := Main([]string{"", "gc", "--delete", testMeta}); err != nil {
		t.Fatalf("gc delete failed: %s", err)
	}

	require.False(t, utils.Exists(leaked))

	if err := Main([]string{"", "gc", testMeta}); err != nil {
		t.Fatalf("gc failed: %s", err)
	}

	require.NoError(t, os.WriteFile(leaked, leakedData, 0644))
	beforeExternalGc := getFileCount(dataDir)
	workDir := t.TempDir()
	if err := Main([]string{"", "gc", "--external-sort-dir", workDir, testMeta}); err != nil {
		t.Fatalf("gc external sort failed: %s", err)
	}
	require.True(t, utils.Exists(leaked))

	if err := Main([]string{"", "gc", "--external-sort-dir", workDir, "--delete", testMeta}); err != nil {
		t.Fatalf("gc external sort delete failed: %s", err)
	}
	require.False(t, utils.Exists(leaked))
	require.Equal(t, beforeExternalGc-1, getFileCount(dataDir))
	entries, err := os.ReadDir(workDir)
	require.NoError(t, err)
	require.Empty(t, entries)
}

func TestMergeGcSortedRecords(t *testing.T) {
	const externalSortChunkSize = 1 << 20

	ctx := context.Background()
	metaSorter, objSorter, err := newGcExternalSorters(ctx, t.TempDir(), 2)
	require.NoError(t, err)

	// Fill one chunk in each sorter so asserted records are merged from disk-backed second chunks.
	for i := 0; i < externalSortChunkSize; i++ {
		metaSorter.Input() <- gcMetaRecord{sliceID: uint64(i + 100), size: 4, state: gcStateUsed}
	}
	for _, record := range []gcMetaRecord{
		{sliceID: 3, size: 4, state: gcStateTrash},
		{sliceID: 1, size: 5, state: gcStateUsed},
		{sliceID: 2, size: 8, state: gcStatePending},
	} {
		metaSorter.Input() <- record
	}
	metaSorter.CloseInput()

	for i := 0; i < externalSortChunkSize; i++ {
		objSorter.Input() <- gcObjectRecord{sliceID: uint64(i + 100), blockSize: 4, objectSize: 4}
	}
	for _, record := range []gcObjectRecord{
		{sliceID: 9, index: 0, blockSize: 4, objectSize: 9, key: "9_0_4"},
		{sliceID: 1, index: 1, blockSize: 4, objectSize: 4, key: "1_1_4"},
		{sliceID: 3, index: 0, blockSize: 4, objectSize: 3, key: "3_0_4"},
		{sliceID: 2, index: 1, blockSize: 4, objectSize: 4, key: "2_1_4"},
		{sliceID: 1, index: 0, blockSize: 4, objectSize: 4, key: "1_0_4"},
		{sliceID: 1, index: 1, blockSize: 1, objectSize: 1, key: "1_1_1"},
	} {
		objSorter.Input() <- record
	}
	objSorter.CloseInput()

	progress := utils.NewProgress(true)
	t.Cleanup(progress.Done)
	valid := progress.AddDoubleSpinner("valid")
	pending := progress.AddDoubleSpinner("pending")
	compacted := progress.AddDoubleSpinner("compacted")
	leaked := progress.AddDoubleSpinner("leaked")
	leakedKeys := make(chan string, 6)
	gcStats := &gcStats{valid: valid, pending: pending, compacted: compacted, leaked: leaked}

	err = mergeGcSortedRecords(ctx, metaSorter, objSorter, 4, gcStats, leakedKeys)
	require.NoError(t, err)
	count, bytes := valid.Current()
	require.EqualValues(t, externalSortChunkSize+2, count)
	require.EqualValues(t, externalSortChunkSize*4+5, bytes)
	count, bytes = pending.Current()
	require.EqualValues(t, 1, count)
	require.EqualValues(t, 4, bytes)
	count, bytes = compacted.Current()
	require.EqualValues(t, 1, count)
	require.EqualValues(t, 3, bytes)
	count, bytes = leaked.Current()
	require.EqualValues(t, 2, count)
	require.EqualValues(t, 13, bytes)

	close(leakedKeys)
	var keys []string
	for key := range leakedKeys {
		keys = append(keys, key)
	}
	require.ElementsMatch(t, []string{"1_1_4", "9_0_4"}, keys)
}

func TestScanGcChunkObjects(t *testing.T) {
	tests := []struct {
		name           string
		hashPrefix     bool
		keys           []string
		listedPrefixes int64
	}{
		{
			name:       "hash prefix",
			hashPrefix: true,
			keys: []string{
				"01/0/1_0_4",
				"01/0/257_0_4",
				"02/0/2_0_4",
			},
			listedPrefixes: 2,
		},
		{
			name: "normal prefix",
			keys: []string{
				"0/0/1_0_4",
				"0/1/1000_0_4",
				"1/1000/1000000_0_4",
			},
			listedPrefixes: 3,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			base, err := object.CreateStorage("mem", test.name, "", "", "")
			require.NoError(t, err)
			blob := object.WithPrefix(base, "chunks/")
			for _, key := range test.keys {
				require.NoError(t, blob.Put(context.Background(), key, bytes.NewReader([]byte("data"))))
			}

			progress := utils.NewProgress(true)
			t.Cleanup(progress.Done)
			prefixSpin := progress.AddCountBar("prefixes", 0)
			var mu sync.Mutex
			var got []string
			err = scanGcChunkObjects(context.Background(), blob, 2, test.hashPrefix, prefixSpin, func() {}, func(obj object.Object) error {
				mu.Lock()
				got = append(got, obj.Key())
				mu.Unlock()
				return nil
			})
			require.NoError(t, err)

			sort.Strings(got)
			want := append([]string(nil), test.keys...)
			sort.Strings(want)
			require.Equal(t, want, got)
			require.Equal(t, test.listedPrefixes, prefixSpin.GetTotal())
			require.Equal(t, test.listedPrefixes, prefixSpin.Current())
		})
	}
}

type listErrStore struct {
	object.ObjectStorage
	errs map[string]error
}

func (s *listErrStore) List(ctx context.Context, prefix, marker, token, delimiter string, limit int64, followLink bool) ([]object.Object, bool, string, error) {
	if err := s.errs[prefix]; err != nil && delimiter == "/" {
		return nil, false, "", err
	}
	return s.ObjectStorage.List(ctx, prefix, marker, token, delimiter, limit, followLink)
}

func TestScanGcChunkObjectsListError(t *testing.T) {
	denied := fmt.Errorf("%w: forbidden", os.ErrPermission)
	broken := errors.New("broken disk")
	normal := []string{"0/0/1_0_4", "0/1/1000_0_4", "1/1000/1000000_0_4"}
	hashed := []string{"01/0/1_0_4", "01/1/257_0_4", "02/0/2_0_4"}
	tests := []struct {
		name       string
		hashPrefix bool
		keys       []string
		errs       map[string]error
		want       []string
		skipped    int64
		wantErr    error
	}{
		{name: "leaf prefix denied", keys: normal, errs: map[string]error{"0/1/": denied}, want: []string{"0/0/1_0_4", "1/1000/1000000_0_4"}, skipped: 1},
		{name: "parent prefix denied", keys: normal, errs: map[string]error{"0/": denied}, want: []string{"1/1000/1000000_0_4"}, skipped: 1},
		{name: "hash prefix denied", hashPrefix: true, keys: hashed, errs: map[string]error{"01/": denied}, want: []string{"02/0/2_0_4"}, skipped: 1},
		{name: "nested hash prefix denied", hashPrefix: true, keys: hashed, errs: map[string]error{"01/1/": denied}, want: []string{"01/0/1_0_4", "02/0/2_0_4"}, skipped: 1},
		{name: "root denied", keys: normal, errs: map[string]error{"": denied}, wantErr: os.ErrPermission},
		{name: "leaf prefix broken", keys: normal, errs: map[string]error{"0/1/": broken}, wantErr: broken},
		{name: "parent prefix broken", keys: normal, errs: map[string]error{"0/": broken}, wantErr: broken},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			base, err := object.CreateStorage("file", t.TempDir()+"/", "", "", "")
			require.NoError(t, err)
			for _, key := range test.keys {
				require.NoError(t, base.Put(context.Background(), key, bytes.NewReader([]byte("data"))))
			}
			blob := &listErrStore{ObjectStorage: base, errs: test.errs}

			progress := utils.NewProgress(true)
			t.Cleanup(progress.Done)
			var mu sync.Mutex
			var got []string
			var skipped atomic.Int64
			err = scanGcChunkObjects(context.Background(), blob, 2, test.hashPrefix, progress.AddCountBar("prefixes", 0), func() { skipped.Add(1) }, func(obj object.Object) error {
				mu.Lock()
				defer mu.Unlock()
				if !obj.IsDir() {
					got = append(got, obj.Key())
				}
				return nil
			})
			if test.wantErr != nil {
				require.ErrorContains(t, err, test.wantErr.Error())
				return
			}
			require.NoError(t, err)
			require.ElementsMatch(t, test.want, got)
			require.Equal(t, test.skipped, skipped.Load())
		})
	}
}
