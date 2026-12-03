# Security checks

`.github/workflows/security.yml` runs deterministic baseline scans (`govulncheck`,
`gosec`) and `-race` security regression / seed-corpus tests on PRs and pushes
touching Go code, dependencies, security checks, or fuzz corpora. Extended
random fuzzing (15m per target by default) runs nightly on `main` via `schedule`
and on demand via `workflow_dispatch`. Static semantic taint analysis across Go,
Java (`sdk/java`), and Python (`sdk/python`) also runs in
`.github/workflows/codeql-analysis.yml` using the `security-extended` query
suite.

| Job | What it does | Fails on |
|-----|--------------|----------|
| govulncheck | Known CVEs reachable from our code | Findings missing from `govulncheck-baseline.txt` |
| gosec | High-signal rules only (see `GOSEC_RULES`) | Findings exceeding per-`(rule, file)` counts in `gosec-baseline.txt` |
| regression | `TestSecurity*` tests and checked-in fuzz corpora (with `-race`) | Any failure or data race |
| fuzz | Every `Fuzz*` target (nightly / manual `workflow_dispatch`), corpus cached across runs | Any invariant violation or panic |

Regenerate a baseline after fixing or accepting findings:

```bash
python3 .github/scripts/security/check_baseline.py gosec gosec.json .github/scripts/security/gosec-baseline.txt --update
python3 .github/scripts/security/check_baseline.py govulncheck govulncheck.json .github/scripts/security/govulncheck-baseline.txt --update
```

## Where the tests live

Fuzz targets and security regression tests stay next to the code they test
(`**/*_fuzz_test.go`, `**/*_security_test.go`) because they exercise
unexported package internals. They carry `//go:build security`, so regular unit
test workflows do not build or run them; only `security.yml` does. Shared
helpers live in `pkg/securitytest`.

Run them locally without external services:

```bash
go test ./cmd/... ./pkg/... ./sdk/... -race -tags security -run '^(TestSecurity|Fuzz)'
go test ./pkg/gateway -tags security -run '^$' -fuzz '^FuzzGatewayObjectPathConfined$' -fuzztime 1m
```

## Writing a target

- Put `//go:build security` as the first line of new security/fuzz test files.
- Fuzz code that parses or maps untrusted input: S3/WebDAV request paths,
  `sync` / `file://` object keys, `.jfs.control` messages, disk cache files,
  handle/restart state files, metadata `dump`/`load` streams, and binary
  changelog/slice decoders.
- Assert a concrete security invariant, not just "no panic" (for example,
  "accepted object keys stay confined under the configured prefix",
  "unauthenticated/non-owner callers are rejected", or "malformed headers do not
  trigger unbounded allocations").
- Wrap assertions in `securitytest.Run` so panics and `securitytest.Violatef`
  reports fail the test cleanly.
