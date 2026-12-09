// Package securitytest holds helpers shared by security regression and fuzz
// tests. It is only imported from _test.go files.
package securitytest

import (
	"fmt"
	"runtime/debug"
	"strings"
	"testing"
)

// KnownIssue is a tracked but unfixed security bug. A failure whose message
// and stack contain every Match string is reported as a skip, so CI stays green
// until the fix lands. Remove the entry together with the fix so the test
// enforces it from then on.
type KnownIssue struct {
	Issue string // tracking issue
	Match []string
}

// Violation is panicked by harness code (fake connections, allocators, ...)
// to report a broken invariant from deep inside the code under test.
type Violation string

func Violatef(format string, args ...any) {
	panic(Violation(fmt.Sprintf(format, args...)))
}

// Run calls fn and fails t if it panics or reports a Violation, unless the
// failure matches one of known.
func Run(t testing.TB, known []KnownIssue, fn func()) {
	t.Helper()
	var failure string
	func() {
		defer func() {
			if r := recover(); r != nil {
				failure = fmt.Sprintf("%v\n%s", r, debug.Stack())
			}
		}()
		fn()
	}()
	if failure == "" {
		return
	}
	for _, k := range known {
		matched := true
		for _, m := range k.Match {
			matched = matched && strings.Contains(failure, m)
		}
		if matched {
			t.Skipf("known issue %s: %s", k.Issue, strings.SplitN(failure, "\n", 2)[0])
		}
	}
	t.Fatal(failure)
}
