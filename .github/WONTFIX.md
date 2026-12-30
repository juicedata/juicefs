# Out of Scope / Wontfix

Issues and PRs matching the categories below are generally not accepted.

## `sync`

- **Worker cluster trust model** (#8029, #8033, #8034, #8035): `sync --worker` assumes trusted internal networks and worker hosts; no auth/TLS on internal manager-worker HTTP endpoints (e.g., `/stats`), and `StrictHostKeyChecking=no` is intentional.
- **One-shot CLI exit cleanup** (#7607, #7609): Residual goroutines after a one-shot `Sync()` CLI call are not bugs unless they affect CLI execution.
- **URL syntax** (#7130): `SRC`/`DST` are URLs; encode reserved characters like `#` as `%23`.

## `gc`

- **Unreadable `chunks/` prefix** (#8113): Permission errors fail early by design instead of silently skipping.

## `meta`

- **Inode gaps on failures** (#6569): Non-contiguous inode numbers after failed operations are expected.

## `gateway`

- **`.trash` readability** (#8028, #8049): Deleted files remain readable under the `.trash/` prefix with their original POSIX permissions by design; set `--trash-days=0` to disable trash or restrict the `.trash/` prefix with IAM policies.

## `mount` / `vfs` / `fuse`

- **Windows smooth upgrade** (#5859): Not supported on Windows.
- **FUSE `cp --reflink`** (#1832): Requires Linux kernel FUSE `remap_file_range` support; cannot be implemented in JuiceFS alone.
- **macOS `chflags`** (#6042): File flags set by `chflags` (e.g., `uchg`, `uappnd`) are not supported on macOS mounts.

## `object`

- **Data deduplication** (#6535, #6456, #2629): Not on the roadmap; handled at the object storage layer.
