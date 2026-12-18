//go:build security

package object

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"io"
	"path/filepath"
	"sync"
	"testing"

	"github.com/juicedata/juicefs/pkg/securitytest"
)

var objectKnownIssues []securitytest.KnownIssue

var (
	fuzzRSAOnce sync.Once
	fuzzRSAKey  *rsa.PrivateKey
)

func getFuzzRSAKey(tb testing.TB) *rsa.PrivateKey {
	tb.Helper()
	fuzzRSAOnce.Do(func() {
		var err error
		fuzzRSAKey, err = rsa.GenerateKey(rand.Reader, 2048)
		if err != nil {
			tb.Fatal(err)
		}
	})
	return fuzzRSAKey
}

// FuzzFileStorePathConfined fuzzes CheckKey and filestore.path across arbitrary
// untrusted object keys, asserting accepted keys never escape the directory root.
func FuzzFileStorePathConfined(f *testing.F) {
	for _, k := range []string{
		"a/b/c.txt",
		"../outside",
		"a/../../outside",
		"..",
		"../",
		"a\x00b",
		".../valid",
		"dir..name/file..txt",
	} {
		f.Add(k)
	}
	base := filepath.Join(string(filepath.Separator), "tmp", "jfs-filestore")
	store := &filestore{root: base + dirSuffix}

	f.Fuzz(func(t *testing.T, key string) {
		if key == "" {
			return
		}
		securitytest.Run(t, objectKnownIssues, func() {
			p, err := store.path(key)
			if err != nil {
				return
			}
			rel, rerr := filepath.Rel(base, p)
			if rerr != nil || (rel != "." && !filepath.IsLocal(rel)) {
				securitytest.Violatef("filestore.path(%q) escaped %q -> %q (rel=%q)", key, base, p, rel)
			}
		})
	})
}

// FuzzDataEncryptorAndRangeGet fuzzes authenticated object encryption/decryption
// across algorithms, corrupted ciphertexts, bit flips, and range Get(off, limit).
func FuzzDataEncryptorAndRangeGet(f *testing.F) {
	f.Add(uint8(0), []byte("confidential object payload"), uint16(0), int16(10), uint16(0))
	f.Add(uint8(1), []byte("chacha20poly1305 encrypted data"), uint16(5), int16(-1), uint16(3))
	f.Add(uint8(0), []byte{}, uint16(0), int16(1), uint16(1))

	algos := []string{AES256GCM_RSA, CHACHA20_RSA}
	keyEnc := NewRSAEncryptor(getFuzzRSAKey(f))

	f.Fuzz(func(t *testing.T, algoIdx uint8, raw []byte, off uint16, limit int16, flipIdx uint16) {
		if len(raw) > 64<<10 {
			return
		}
		algo := algos[int(algoIdx)%len(algos)]
		enc, err := NewDataEncryptor(keyEnc, algo)
		if err != nil {
			t.Fatalf("NewDataEncryptor(%s): %v", algo, err)
		}

		securitytest.Run(t, objectKnownIssues, func() {
			// 1. Arbitrary untrusted bytes fed to Decrypt must never panic.
			_, _ = enc.Decrypt(raw)

			// 2. Encrypt -> bit-flip anywhere in ciphertext must fail authentication.
			ct, err := enc.Encrypt(raw)
			if err != nil {
				securitytest.Violatef("Encrypt(%s) failed: %v", algo, err)
			}
			tampered := append([]byte(nil), ct...)
			idx := 3 + int(flipIdx)%(len(tampered)-3)
			tampered[idx] ^= 0x01
			if _, err := enc.Decrypt(tampered); err == nil {
				securitytest.Violatef("Decrypt(%s) accepted tampered ciphertext flipped at byte %d/%d", algo, idx, len(tampered))
			}

			// 3. Encrypted storage Put -> range Get(off, limit) must match plaintext slice.
			mem, err := CreateStorage("mem", "", "", "", "")
			if err != nil {
				t.Fatal(err)
			}
			es := NewEncrypted(mem, enc)
			ctx := context.Background()
			if err := es.Put(ctx, "k", bytes.NewReader(raw)); err != nil {
				securitytest.Violatef("Encrypted.Put failed: %v", err)
			}
			lim := int64(-1)
			if limit >= 0 {
				lim = int64(limit)
			}
			rc, err := es.Get(ctx, "k", int64(off), lim)
			if err != nil {
				securitytest.Violatef("Encrypted.Get(%d, %d) failed: %v", off, lim, err)
			}
			got, rerr := io.ReadAll(rc)
			_ = rc.Close()
			if rerr != nil {
				securitytest.Violatef("ReadAll Encrypted.Get: %v", rerr)
			}
			sOff := int(off)
			if sOff > len(raw) {
				sOff = len(raw)
			}
			var want []byte
			if lim < 0 || sOff+int(lim) > len(raw) {
				want = raw[sOff:]
			} else {
				want = raw[sOff : sOff+int(lim)]
			}
			if !bytes.Equal(got, want) {
				securitytest.Violatef("Encrypted.Get range mismatch: got %d bytes, want %d bytes", len(got), len(want))
			}
		})
	})
}

// FuzzParsePrivateKeyFromPem fuzzes PEM private-key parsing and passphrase gating.
func FuzzParsePrivateKeyFromPem(f *testing.F) {
	rsaKey := getFuzzRSAKey(f)
	plainPEM := []byte(ExportRsaPrivateKeyToPem(rsaKey, ""))
	encPEM := []byte(ExportRsaPrivateKeyToPem(rsaKey, "s3cr3t-pass"))
	f.Add(plainPEM, []byte(""))
	f.Add(encPEM, []byte(""))
	f.Add(encPEM, []byte("wrong-pass"))
	f.Add(encPEM, []byte("s3cr3t-pass"))
	f.Add([]byte("-----BEGIN RSA PRIVATE KEY-----\ncorrupt\n-----END RSA PRIVATE KEY-----"), []byte("pw"))

	f.Fuzz(func(t *testing.T, pemBytes, passphrase []byte) {
		if len(pemBytes) > 32<<10 || len(passphrase) > 256 {
			return
		}
		securitytest.Run(t, objectKnownIssues, func() {
			_, _ = ParsePrivateKeyFromPem(pemBytes, passphrase)
		})
	})
}
