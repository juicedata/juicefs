# AGENTS.md

Read and follow [CONTRIBUTING.md](CONTRIBUTING.md) before starting work.
Follow the relevant [issue template](.github/ISSUE_TEMPLATE) or
[PR template](.github/PULL_REQUEST_TEMPLATE.md).

JuiceFS is a POSIX-compatible distributed file system written in Go
(`module github.com/juicedata/juicefs`). A client coordinates a **metadata engine**
and **object storage**, exposing POSIX (FUSE) and an S3 gateway, plus Java/Hadoop
(`sdk/java/`) and Python (`sdk/python/`) SDKs.

## Repository map

- `main.go` and `cmd/main.go` — CLI entry points. Subcommands live in `cmd/`.
- `pkg/meta/` — metadata interface and engine implementations
  - `redisMeta` in `redis.go` — Redis and KeyDB
  - `dbMeta` in `sql.go` — MySQL, PostgreSQL and SQLite
  - `kvMeta` in `tkv.go` — TiKV, etcd, BadgerDB and FoundationDB
- `pkg/vfs/` — virtual file system and POSIX semantics
- `pkg/fuse/` and `pkg/winfsp/` — FUSE on Linux and macOS, WinFsp on Windows
- `pkg/fs/` — high-level file system operations
- `pkg/chunk/` — chunk, slice and block management and caching
- `pkg/object/` — object storage backends
- `pkg/gateway/` — S3-compatible gateway
- `pkg/sync/` — data synchronization (`juicefs sync`)
- `pkg/acl/` — POSIX ACLs
- `docs/en/` and `docs/zh_cn/` — English and Chinese documentation

## Build

Run `make juicefs` to build `./juicefs`. See the [Makefile](Makefile)
for other build targets.

For local testing with SQLite metadata:

```sh
./juicefs format sqlite3://test.db myjfs
./juicefs mount sqlite3://test.db /tmp/jfs
```

## Test

Use the smallest [Makefile](Makefile) target covering your change.
See [CI](.github/workflows/unittests.yml) for setup.

- `pkg/meta/` — run `make test.meta.core`.
  - For engine-specific changes, also run `make test.meta.non-core` (Redis Cluster, PostgreSQL, etcd and KeyDB).
  - For FoundationDB, also run `make test.fdb` (`-tags fdb`).
- Other packages under `pkg/` — run `make test.pkg` (`-tags gluster`).
- `cmd/` — run `make test.cmd` (requires MinIO and `sudo`).

Changes in `pkg/meta/` must behave identically on Redis, SQL and KV; verify them with
the shared tests. Keep related test cases together by extending existing tests.

## Agent boundaries

- Prioritize correctness and data integrity. Verify claims against the code. Distinguish observations from hypotheses.
- Keep metadata formats, dump/load formats and configurations backward and forward
  compatible where possible; otherwise, state the incompatibility explicitly in the PR.
  If mixed client versions are unsafe, raise (never lower) `MinClientVersion`.
- Report only checks you actually ran and their results.
- Keep issue and PR descriptions and comments concise: state the problem, the key
  evidence and the change.
- Do not hand-edit generated code or vendored dependencies.
- Match existing conventions in the file you are editing.
- Do not extract single-use helpers unless they make the caller clearer.
