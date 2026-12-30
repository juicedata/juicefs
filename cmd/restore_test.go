package cmd

import (
	"errors"
	"fmt"
	"os"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/juicedata/juicefs/pkg/meta"
)

type restoreMetaStub struct {
	meta.Meta
	lookupErr  syscall.Errno
	readdirErr syscall.Errno
	renameErr  syscall.Errno
	entries    []*meta.Entry
	renamed    []string
}

func (m *restoreMetaStub) NewSession(bool) error { return nil }
func (m *restoreMetaStub) CloseSession() error   { return nil }
func (m *restoreMetaStub) Lookup(meta.Context, meta.Ino, string, *meta.Ino, *meta.Attr, bool) syscall.Errno {
	return m.lookupErr
}
func (m *restoreMetaStub) Readdir(_ meta.Context, _ meta.Ino, _ uint8, entries *[]*meta.Entry) syscall.Errno {
	*entries = m.entries
	return m.readdirErr
}
func (m *restoreMetaStub) Rename(_ meta.Context, _ meta.Ino, oldName string, _ meta.Ino, _ string, _ uint32, _ *meta.Ino, _ *meta.Attr) syscall.Errno {
	m.renamed = append(m.renamed, oldName)
	return m.renameErr
}

func TestDoRestoreReturnsLookupAndListErrors(t *testing.T) {
	for _, tc := range []struct {
		name string
		meta *restoreMetaStub
		want error
	}{
		{name: "lookup", meta: &restoreMetaStub{lookupErr: syscall.ENOENT}, want: syscall.ENOENT},
		{name: "list", meta: &restoreMetaStub{readdirErr: syscall.EIO}, want: syscall.EIO},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := doRestore(tc.meta, "2026-01-01-00", true, 1); !errors.Is(err, tc.want) {
				t.Fatalf("doRestore error = %v, want %v", err, tc.want)
			}
		})
	}
}

func TestDoRestoreReturnsEntryFailuresButIgnoresConflicts(t *testing.T) {
	entries := []*meta.Entry{{}, {}, {Name: []byte("2-3-file")}}
	t.Run("entry failure", func(t *testing.T) {
		m := &restoreMetaStub{entries: entries, renameErr: syscall.ENOENT}
		if err := doRestore(m, "2026-01-01-00", true, 1); !errors.Is(err, syscall.ENOENT) {
			t.Fatalf("doRestore error = %v, want %v", err, syscall.ENOENT)
		}
	})
	t.Run("conflict", func(t *testing.T) {
		m := &restoreMetaStub{entries: entries, renameErr: syscall.EEXIST}
		if err := doRestore(m, "2026-01-01-00", true, 1); err != nil {
			t.Fatalf("doRestore returned an error for a conflict: %v", err)
		}
	})
}

func TestDoRestoreReturnsMalformedEntryErrorsAndContinues(t *testing.T) {
	for _, tc := range []struct {
		name string
		bad  string
	}{
		{name: "missing separators", bad: "bad-entry"},
		{name: "nonnumeric parent", bad: "not-a-number-3-file"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := &restoreMetaStub{entries: []*meta.Entry{
				{}, {},
				{Name: []byte(tc.bad)},
				{Name: []byte("2-3-file")},
			}}

			if err := doRestore(m, "2026-01-01-00", true, 1); err == nil {
				t.Fatal("doRestore returned nil for a malformed entry")
			}
			if len(m.renamed) != 1 || m.renamed[0] != "2-3-file" {
				t.Fatalf("Rename calls = %v, want [2-3-file]", m.renamed)
			}
		})
	}
}

func TestRestore(t *testing.T) {
	mountTemp(t, nil, nil, nil)
	defer umountTemp(t)

	paths := []string{"/jfs-dir", "/jfs-dir/a"}
	if err := os.Mkdir(fmt.Sprintf("%s%s", testMountPoint, "/jfs-dir"), 0777); err != nil {
		t.Fatalf("mkdirAll err: %s", err)
	}

	filename := fmt.Sprintf("%s%s", testMountPoint, "/jfs-dir/a")
	if err := os.WriteFile(filename, []byte("test"), 0644); err != nil {
		t.Fatalf("write file failed: %s", err)
	}

	for i := len(paths) - 1; i >= 0; i-- {
		path := paths[i]
		if err := os.Remove(fmt.Sprintf("%s%s", testMountPoint, path)); err != nil {
			t.Fatalf("removeAll err: %s", err)
		}
	}

	hour := time.Now().UTC().Format("2006-01-02-15")
	restoreArgs := []string{"", "restore", testMeta, "1999-01-01-00", hour}
	if err := Main(restoreArgs); err == nil {
		t.Fatal("restore should report the missing hour")
	}

	hourDir := fmt.Sprintf("%s/%s/%s", testMountPoint, ".trash", hour)
	child, err := os.ReadDir(hourDir)
	if err != nil {
		t.Fatalf("read dir failed: %s", err)
	}
	for _, entry := range child {
		if strings.Contains(entry.Name(), "jfs-dir") {
			fileInfo, err := os.Stat(fmt.Sprintf("%s/%s/%s", hourDir, entry.Name(), "a"))
			if err != nil {
				t.Fatalf("stat failed: %s", err)
			}
			if fileInfo.IsDir() {
				t.Fatalf("restore failed, file: %v is dir", fileInfo)
			}
			return
		}
	}
	t.Fatalf("restore failed, cannot find file: %s in trash", "jfs-dir")
}

func TestRestorePutBack(t *testing.T) {
	mountTemp(t, nil, nil, nil)
	defer umountTemp(t)

	paths := []string{"/jfs-dir1", "/jfs-dir1/a"}
	if err := os.Mkdir(fmt.Sprintf("%s%s", testMountPoint, "/jfs-dir1"), 0777); err != nil {
		t.Fatalf("mkdirAll err: %s", err)
	}

	filename := fmt.Sprintf("%s%s", testMountPoint, "/jfs-dir1/a")
	if err := os.WriteFile(filename, []byte("test"), 0644); err != nil {
		t.Fatalf("write file failed: %s", err)
	}

	for i := len(paths) - 1; i >= 0; i-- {
		path := paths[i]
		if err := os.Remove(fmt.Sprintf("%s%s", testMountPoint, path)); err != nil {
			t.Fatalf("removeAll err: %s", err)
		}
	}

	hour := time.Now().UTC().Format("2006-01-02-15")
	restoreArgs := []string{"", "restore", testMeta, hour, "--put-back=true"}
	if err := Main(restoreArgs); err != nil {
		t.Fatalf("restore failed: %s", err)
	}

	fileInfo, err := os.Stat(fmt.Sprintf("%s%s", testMountPoint, "/jfs-dir1/a"))
	if err != nil {
		t.Fatalf("stat failed: %s", err)
	}
	if fileInfo.IsDir() {
		t.Fatalf("restore failed, file: %v is dir", fileInfo)
	}
}
