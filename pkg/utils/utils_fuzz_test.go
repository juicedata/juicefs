//go:build security

package utils

import (
	"fmt"
	"math"
	"strings"
	"testing"

	"github.com/juicedata/juicefs/pkg/securitytest"
)

var utilsKnownIssues []securitytest.KnownIssue

// FuzzRemovePasswordAndParseID fuzzes URI password redaction and UID/GID string
// parsing bounds (uint32 range enforcement).
func FuzzRemovePasswordAndParseID(f *testing.F) {
	f.Add("redis", "default", "s3cr3tPass", "127.0.0.1:6379/1", "1000")
	f.Add("postgres", "admin", "p!a#s$s%w^d", "db.internal:5432/jfs", "4294967296")
	f.Add("mysql", "", "onlypass", "localhost:3306/meta", "-1")
	f.Add("", "user", "pw", "host", "4294967295")
	f.Add("0", "0", "****", "0", "0")

	f.Fuzz(func(t *testing.T, scheme, user, secret, hostPath, rawID string) {
		if len(scheme)+len(user)+len(secret)+len(hostPath)+len(rawID) > 2048 {
			return
		}
		securitytest.Run(t, utilsKnownIssues, func() {
			// 1. Arbitrary input to RemovePassword must never panic.
			_ = RemovePassword(rawID)

			// 2. Structured URI with a non-trivial password (free of URL delimiter
			// characters ':' and '@' and distinct from the redaction mask "****")
			// must never retain the plaintext password.
			if len(secret) >= 4 &&
				!strings.Contains(":****@", secret) &&
				!strings.ContainsAny(secret, ":@/") &&
				!strings.ContainsAny(user, ":@/") &&
				!strings.ContainsAny(scheme, ":/@") &&
				len(hostPath) > 0 && !strings.Contains(hostPath, "@") && !strings.Contains(hostPath, "://") &&
				!strings.Contains(user, secret) && !strings.Contains(hostPath, secret) && !strings.Contains(scheme, secret) {

				var uri string
				if scheme != "" {
					uri = fmt.Sprintf("%s://%s:%s@%s", scheme, user, secret, hostPath)
				} else {
					uri = fmt.Sprintf("%s:%s@%s", user, secret, hostPath)
				}
				redacted := RemovePassword(uri)
				if strings.Contains(redacted, secret) {
					securitytest.Violatef("RemovePassword(%q) leaked secret %q in %q", uri, secret, redacted)
				}
			}

			// 3. parseID must only accept decimal integers within [0, math.MaxUint32].
			if id, ok := parseID(rawID); ok {
				if id < 0 || uint64(id) > math.MaxUint32 {
					securitytest.Violatef("parseID(%q) accepted out-of-uint32-range value %d", rawID, id)
				}
			}
		})
	})
}
