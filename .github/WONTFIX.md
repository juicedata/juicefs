# Out of Scope / Wontfix

Issues and PRs matching the categories below are generally not accepted.

## General

- **Unverified source-code hypotheses**: Theoretical bugs from static analysis or AI without reproduction, logs, or a failing test (use [Discussions](https://github.com/juicedata/juicefs/discussions)).
- **Mock-only backend bugs**: Metadata or object storage bugs reproduced only against mocks/emulators, not the real backend.
- **Speculative refactors or micro-optimizations**: Style churn, mechanical rewrites, or defensive guards without a real bug or benchmark evidence.
- **EOL versions**: Non-security issues that only affect unsupported releases.
- **Usage questions**: Setup or troubleshooting questions belong in [Discussions](https://github.com/juicedata/juicefs/discussions) or [Discord](https://go.juicefs.com/discord).

## `sync`

- **Worker cluster trust model** (#8029, #8033, #8034, #8035): `sync --worker` assumes trusted internal networks and worker hosts; no auth/TLS on internal manager-worker HTTP endpoints (e.g., `/stats`), and `StrictHostKeyChecking=no` is intentional.
- **One-shot CLI exit cleanup** (#7607, #7609): Residual goroutines after a one-shot `Sync()` CLI call are not bugs unless they affect CLI execution.
- **URL syntax** (#7130): `SRC`/`DST` are URLs; encode reserved characters like `#` as `%23`.

## `gc`

- **Unreadable `chunks/` prefix** (#8113): Permission errors fail early by design instead of silently skipping.

## `meta`

- **Inode gaps on failures** (#6569): Non-contiguous inode numbers after failed operations are expected.

## `mount` / `vfs` / `fuse`

- **`.trash` readability** (#8049): Deleted files remain readable in `.trash` with original POSIX permissions by design (set `--trash-days=0` to disable).
- **Windows smooth upgrade** (#5859): Not supported on Windows.
- **FUSE `cp --reflink`** (#1832): Requires Linux kernel FUSE `remap_file_range` support; cannot be implemented in JuiceFS alone.
- **macOS `chflags` user flags** (#6042): Only system flags (`sappend`/`schange`) are supported, not user flags (`uappend`/`uchange`).

## `object`

- **Data deduplication** (#6535, #6456, #2629): Not on the roadmap; handled at the object storage layer.
