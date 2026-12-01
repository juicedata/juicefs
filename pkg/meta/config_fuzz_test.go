//go:build security

package meta

import (
	"bytes"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/pem"
	"strings"
	"testing"

	"github.com/juicedata/juicefs/pkg/object"
	"github.com/juicedata/juicefs/pkg/securitytest"
)

var metaConfigKnownIssues []securitytest.KnownIssue

func TestSecurityFormatSecretRedaction(t *testing.T) {
	rsaKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	pemBytes := pem.EncodeToMemory(&pem.Block{
		Type:  "RSA PRIVATE KEY",
		Bytes: x509.MarshalPKCS1PrivateKey(rsaKey),
	})

	const (
		rawSK  = "fixture-secret-key-do-not-leak"
		rawTok = "fixture-session-token-do-not-leak"
	)
	orig := &Format{
		Name:         "secvol",
		UUID:         "8f4e2a10-1234-4abc-9def-0123456789ab",
		Storage:      "s3",
		Bucket:       "https://example.invalid/bucket",
		AccessKey:    "AKIAEXAMPLE",
		SecretKey:    rawSK,
		SessionToken: rawTok,
		EncryptAlgo:  object.AES256GCM_RSA,
		EncryptKey:   string(pemBytes),
	}

	// String() must redact all secret fields without mutating the original.
	rendered := orig.String()
	for _, secret := range []string{rawSK, rawTok, "BEGIN RSA PRIVATE KEY"} {
		if strings.Contains(rendered, secret) {
			t.Fatalf("Format.String() leaked plaintext secret %q", secret)
		}
	}

	// Encrypt() must conceal secrets at rest and round-trip via Decrypt().
	enc := orig.Clone()
	if err := enc.Encrypt(); err != nil {
		t.Fatalf("Format.Encrypt: %v", err)
	}
	if !enc.KeyEncrypted {
		t.Fatal("expected KeyEncrypted=true after Encrypt()")
	}
	for _, secret := range []string{rawSK, rawTok, "BEGIN RSA PRIVATE KEY"} {
		if strings.Contains(enc.SecretKey, secret) || strings.Contains(enc.SessionToken, secret) || strings.Contains(enc.EncryptKey, secret) {
			t.Fatalf("encrypted Format still contains plaintext %q", secret)
		}
	}

	// Tampering with ciphertext or UUID must fail authenticated decryption.
	tampered := enc.Clone()
	tampered.UUID = "00000000-0000-0000-0000-000000000000"
	if err := tampered.Decrypt(); err == nil {
		t.Fatal("Format.Decrypt succeeded with wrong UUID key")
	}

	if err := enc.Decrypt(); err != nil {
		t.Fatalf("Format.Decrypt: %v", err)
	}
	if enc.SecretKey != rawSK || enc.SessionToken != rawTok || enc.EncryptKey != string(pemBytes) {
		t.Fatal("decrypted Format secrets did not round-trip")
	}
}

// FuzzFormatDecrypt fuzzes Format.Decrypt across arbitrary ciphertexts,
// algorithms, and UUIDs, checking for absence of panics and rejecting "removed".
func FuzzFormatDecrypt(f *testing.F) {
	f.Add(object.AES256GCM_RSA, "uuid-1", "removed", "", "")
	f.Add("", "uuid-2", "YWJj", "ZGVm", "Z2hp")
	f.Add("chacha20-rsa", "", "not-base64!", "", "")

	f.Fuzz(func(t *testing.T, algo, uuid, sk, tok, ek string) {
		securitytest.Run(t, metaConfigKnownIssues, func() {
			cfg := &Format{
				UUID:         uuid,
				EncryptAlgo:  algo,
				SecretKey:    sk,
				SessionToken: tok,
				EncryptKey:   ek,
				KeyEncrypted: true,
			}
			err := cfg.Decrypt()
			if (sk == "removed" || tok == "removed" || ek == "removed") && err == nil {
				securitytest.Violatef("Format.Decrypt accepted literal 'removed' placeholder")
			}
		})
	})
}

// FuzzMetaSliceAndEscape fuzzes binary slice decoding/compaction and metadata
// dump string escaping/unescaping on arbitrary byte sequences.
func FuzzMetaSliceAndEscape(f *testing.F) {
	f.Add(make([]byte, sliceBytes*2))
	f.Add([]byte("normal/name\x00\xff\"\\\n\r\t"))
	f.Add([]byte(`\x41\u002f\u\xzz\`))
	f.Add([]byte{})

	f.Fuzz(func(t *testing.T, raw []byte) {
		if len(raw) > 64<<10 {
			return
		}
		securitytest.Run(t, metaConfigKnownIssues, func() {
			// 1. Metadata dump escape -> unescape must round-trip arbitrary bytes losslessly,
			// and unescape on arbitrary malformed input must never panic.
			escaped := escape(string(raw))
			if got := unescape(escaped); !bytes.Equal(got, raw) {
				securitytest.Violatef("unescape(escape(raw)) mismatch: got %x, want %x", got, raw)
			}
			_ = unescape(string(raw))

			// 2. Binary slice buffer decoding and interval tree construction.
			ss := readSliceBuf(raw)
			if len(raw)%sliceBytes != 0 && ss != nil {
				securitytest.Violatef("readSliceBuf accepted misaligned buffer of length %d", len(raw))
			}
			validBounds := len(ss) > 0 && len(ss) <= 256
			for _, s := range ss {
				if s.len == 0 || s.pos > ChunkSize || s.len > ChunkSize-s.pos || s.off > s.size || s.len > s.size-s.off {
					validBounds = false
					break
				}
			}
			if validBounds {
				_, _, compacted := compactChunk(ss)
				var total uint64
				for _, c := range compacted {
					total += uint64(c.Len)
				}
				if total > ChunkSize {
					securitytest.Violatef("compacted chunk total length %d exceeds ChunkSize %d", total, ChunkSize)
				}
			}
		})
	})
}
