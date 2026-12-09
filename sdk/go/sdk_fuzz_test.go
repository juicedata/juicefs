//go:build security

package juicefs

import (
	"bytes"
	"io/fs"
	"os"
	"testing"

	"github.com/juicedata/juicefs/pkg/securitytest"
)

var sdkKnownIssues []securitytest.KnownIssue

// FuzzSDKSubFSAndReadOnly fuzzes Go SDK's io/fs.Sub lexical path validation
// (fs.ValidPath over a subtree with no outward symlinks) and ReadOnly client
// enforcement across arbitrary untrusted paths and mutating operations.
func FuzzSDKSubFSAndReadOnly(f *testing.F) {
	for _, p := range []string{
		"hello.txt",
		"inner_link",
		"../private/secret.txt",
		"a/../../private/secret.txt",
		"./../private/secret.txt",
		"..",
		".",
		"/private/secret.txt",
	} {
		f.Add(p, uint8(0))
		f.Add(p, uint8(3))
		f.Add(p, uint8(6))
	}

	const (
		pubContent = "PUBLIC-ASSET"
		privCanary = "PRIVATE-SIBLING-SECRET-CANARY"
	)

	metaURL := newTestVolume(f)
	rwClient, err := New("test", metaURL, testConfig())
	if err != nil {
		f.Fatalf("New rwClient: %v", err)
	}
	f.Cleanup(func() { _ = rwClient.Close() })

	for _, dir := range []string{"/public", "/private"} {
		if err := rwClient.Mkdir(dir, 0755); err != nil {
			f.Fatalf("mkdir %s: %v", dir, err)
		}
	}
	if err := rwClient.WriteFile("/public/hello.txt", []byte(pubContent), 0644); err != nil {
		f.Fatalf("write public file: %v", err)
	}
	if err := rwClient.Symlink("hello.txt", "/public/inner_link"); err != nil {
		f.Fatalf("create in-subtree symlink: %v", err)
	}
	if err := rwClient.WriteFile("/private/secret.txt", []byte(privCanary), 0600); err != nil {
		f.Fatalf("write private file: %v", err)
	}

	roCfg := testConfig()
	roCfg.ReadOnly = true
	roClient, err := New("test", metaURL, roCfg)
	if err != nil {
		f.Fatalf("New roClient: %v", err)
	}
	f.Cleanup(func() { _ = roClient.Close() })

	subFS, err := fs.Sub(roClient.FS(), "public")
	if err != nil {
		f.Fatalf("fs.Sub: %v", err)
	}

	f.Fuzz(func(t *testing.T, relPath string, op uint8) {
		if len(relPath) > 512 {
			return
		}
		securitytest.Run(t, sdkKnownIssues, func() {
			// 1. Lexical path validation via io/fs.Sub rooted at "public" must
			// never disclose /private/secret.txt.
			if data, err := fs.ReadFile(subFS, relPath); err == nil {
				if bytes.Contains(data, []byte(privCanary)) {
					securitytest.Violatef("fs.Sub('public') ReadFile(%q) leaked /private/secret.txt", relPath)
				}
			}
			_, _ = fs.Stat(subFS, relPath)
			_, _ = fs.ReadDir(subFS, relPath)

			// 2. ReadOnly client must reject all mutating operations (including
			// planting outward symlinks) without altering /private/secret.txt.
			switch op % 7 {
			case 0:
				if err := roClient.WriteFile(relPath, []byte("mutated"), 0644); err == nil {
					securitytest.Violatef("ReadOnly Client.WriteFile(%q) succeeded", relPath)
				}
			case 1:
				if err := roClient.Mkdir(relPath, 0755); err == nil {
					securitytest.Violatef("ReadOnly Client.Mkdir(%q) succeeded", relPath)
				}
			case 2:
				if err := roClient.Remove("/private/secret.txt"); err == nil {
					securitytest.Violatef("ReadOnly Client.Remove('/private/secret.txt') succeeded")
				}
			case 3:
				if err := roClient.Rename("/private/secret.txt", relPath); err == nil {
					securitytest.Violatef("ReadOnly Client.Rename('/private/secret.txt', %q) succeeded", relPath)
				}
			case 4:
				if err := roClient.Truncate("/private/secret.txt", 0); err == nil {
					securitytest.Violatef("ReadOnly Client.Truncate('/private/secret.txt') succeeded")
				}
			case 5:
				if f, err := roClient.OpenFile("/private/secret.txt", os.O_RDWR, 0); err == nil {
					_ = f.Close()
					securitytest.Violatef("ReadOnly Client.OpenFile(O_RDWR) succeeded")
				}
			case 6:
				if err := roClient.Symlink("/private/secret.txt", "/public/escape_link"); err == nil {
					securitytest.Violatef("ReadOnly Client.Symlink succeeded")
				}
			}

			got, err := rwClient.ReadFile("/private/secret.txt")
			if err != nil || string(got) != privCanary {
				securitytest.Violatef("/private/secret.txt corrupted or missing: got=%q err=%v", string(got), err)
			}
		})
	})
}
