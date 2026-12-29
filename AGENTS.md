# AGENTS.md

Read and follow [CONTRIBUTING.md](CONTRIBUTING.md) before starting work.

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

```sh
make juicefs                 # standard build -> ./juicefs
STATIC=1 make juicefs        # static binary (needs musl-gcc)
make BUILD=debug all         # debug build (-N -l)
make juicefs.lite            # minimal build, most backends disabled
make juicefs.ceph            # -tags ceph
make juicefs.fdb             # -tags fdb (FoundationDB)
```

Local volume for manual testing (SQLite metadata):

```sh
./juicefs format sqlite3://test.db myjfs    # create a volume
./juicefs mount  sqlite3://test.db /tmp/jfs # mount it
```

## Test

Use the smallest [Makefile](Makefile) target covering your change.
See [CI](.github/workflows/unittests.yml) for setup.

- `pkg/meta/` — run `make test.meta.core`.
  - For engine-specific changes, also run `make test.meta.non-core` (Redis Cluster, PostgreSQL, etcd and KeyDB).
  - For FoundationDB, also run `make test.fdb` (`-tags fdb`).
- Other packages under `pkg/` — run `make test.pkg` (`-tags gluster`).
- `cmd/` — run `make test.cmd` (requires MinIO and `sudo`).

## Agent boundaries

- Prioritize correctness and data integrity. Verify APIs, defaults and behavior
  against the code. Never bypass safety checks.
- Do not hand-edit generated code or vendored dependencies.
- Match existing conventions in the file you are editing.
- Confirm before destructive or hard-to-reverse actions (deleting files, force pushes,
  schema/data changes).
- Keep single-use logic inline unless a helper isolates a complex operation
  or gives it a name that makes the caller easier to read.
