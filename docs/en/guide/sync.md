---
title: Data Synchronization
sidebar_position: 7
description: Learn how to use juicefs sync for efficient data synchronization across supported storage systems, including object storage, JuiceFS, and local file systems.
---

[`juicefs sync`](../reference/command_reference.mdx#sync) is a powerful data synchronization tool that can copy data across all supported storage systems, including object storage, JuiceFS, and local file systems. You can freely copy data between any of these systems. It also supports syncing remote directories accessed via SSH, HDFS, and WebDAV. Advanced features include incremental synchronization, pattern matching (like rsync), and distributed syncing.

:::tip Mixing Community and Enterprise Editions
`juicefs sync` shares code between Community and Enterprise Editions. Therefore, even when you use different editions of the JuiceFS client, `sync` works normally. The only exception is when the [`jfs://`](#sync-without-mount-point) protocol header is involved. Due to the different metadata engine implementations in the Community and Enterprise Editions, clients from different editions cannot be mixed when using the `jfs://` protocol header.
:::

`juicefs sync` works like this:

```shell
juicefs sync [command options] SRC DST

# Sync object from OSS to S3
juicefs sync oss://mybucket.oss-cn-shanghai.aliyuncs.com s3://mybucket.s3.us-east-2.amazonaws.com

# Sync objects from S3 to JuiceFS
juicefs sync s3://mybucket.s3.us-east-2.amazonaws.com/ jfs://VOL_NAME/

# Copy all files ending with .gz
juicefs sync --match-full-path --include='**.gz' --exclude='*' s3://xxx jfs://VOL_NAME/

# Copy all files that do not end with .gz
juicefs sync --match-full-path --exclude='**.gz' s3://xxx/ jfs://VOL_NAME/

# Copy all files except the subdirectory named tempdir
juicefs sync --match-full-path --include='*' s3://xxx/ jfs://VOL_NAME/
```

## Pattern matching {#pattern-matching}

You can use `--exclude` and `--include` for filtering. If no filtering rules are provided, all files are scanned and copied (`--include='*'` is the default). However, if you use the `--include` filter to match files with a specific pattern, you must also use `--exclude` to exclude other files. See the examples above for reference.

:::tip
When using multiple matching patterns, it may be difficult to determine whether a file will be synchronized due to the filtering logic. In such cases, it is recommended to add the `--dry --debug` option to preview the files selected for synchronization. If the results are not as expected, adjust the matching patterns accordingly.
:::

### Matching rules {#matching-rules}

You can use any word or substring for filtering, as well as these special patterns (similar to shell wildcards):

+ A single `*` matches any character, but terminates at `/`.
+ `**` matches any character, including `/`.
+ `?` matches any single character except `/`.
+ `[...]` matches a set of characters, such as `[a-z]` for any lowercase letter.
+ `[^...]` excludes specified characters. For example, `[^abc]` matches any character except `a`, `b`, and `c`.

In addition:

- If the matching pattern does not contain regex patterns, it tries to match the full file name. For example, `foo` matches `foo` and `xx/foo` but not `foo1`, `2foo`, or `foo/xx`, since none of them is a file named exactly `foo`.
- If the matching pattern ends with `/`, it only matches directories, not files.
- A pattern that starts with `/` stands for absolute path, so `/foo` matches the `foo` file at the root.

Here are some examples of matching patterns:

+ `--exclude='*.o'` excludes all files matching `*.o`.
+ `--exclude='/foo/*/bar'` excludes `bar` files located two levels under `/foo`, such as `/foo/spam/bar`, but not `/foo/spam/eggs/bar`.
+ `--exclude='/foo/**/bar'` excludes `bar` files at any level under `/foo`.

You can pass `--include` and `--exclude` patterns containing `=` either inline or as a separate argument. For example, `--exclude='dt=2026/*'` and `--exclude 'dt=2026/*'` both exclude `dt=2026/save`.

The `sync` command supports two filtering modes: *full path filtering* and *layer-by-layer filtering*. Both use `--include` and `--exclude` to filter files, but their behaviors are different. By default, `sync` employs the layer-by-layer filtering mode, which is more complicated but resembles rsync's usage. Therefore, it is only recommended for users familiar with rsync. For most people, `--match-full-path` is recommended because it is much easier to understand.

### Full path filtering (recommended) <VersionAdd>1.2.0</VersionAdd> {#full-path-filtering-mode}

Since v1.2.0, JuiceFS supports the `--match-full-path` option. This mode directly matches the full path of an object against all specified filters sequentially. Once a pattern matches, the result is returned (either "include" or "exclude"), and subsequent patterns are ignored.

Below is the workflow of full path filtering mode:

![Full path filtering workflow](../images/sync-full-path-filtering-mode-flow-chart.svg)

For example, consider a file located at `a1/b1/c1.txt` and three matching patterns `--include 'a*.txt' --include 'c1.txt' --exclude 'c*.txt'`. In full path filtering mode:
The string `a1/b1/c1.txt` is first matched against `--include 'a*.txt'`. This fails because `*` does not match the `/` character (see [matching rules](#matching-rules)).
`a1/b1/c1.txt` is then matched against `--include 'c1.txt'`, which succeeds. According to the mode's logic, subsequent patterns, such as `--exclude 'c*.txt'`, are ignored once a match is found. This file will be handled by the `sync` command.

Here are some more examples:

- `--exclude '/foo**'` excludes all files or directories whose root directory name starts with `foo`.
- `--exclude '**foo/**'` excludes all directories ending with `foo`.
- `--include '*/' --include '*.c' --exclude '*'` includes all directories and files with the `.c` extension while excluding everything else.
- `--include 'foo/bar.c' --exclude '*'` includes only the `foo` directory and the `foo/bar.c` file.

### Layer-by-layer filtering mode {#layer-by-layer-filtering-mode}

In layer-by-layer filtering mode, the full path is split into hierarchical levels, generating a sequence of strings. For example, a path like `a1/b1/c1.txt` is split into the sequence `a1`, `a1/b1`, and `a1/b1/c1.txt`. Each element in this sequence is processed as though in ["full path filtering"](#full-path-filtering-mode) mode.

If an element matches a certain pattern, two outcomes are possible:

- If it is an exclude pattern, the *exclude* behavior is immediately returned as the final result.
- If it is an include pattern, remaining patterns for that layer are skipped and the process moves on to the next layer.

If no patterns match at a particular layer, the process moves on to the next layer. **If "exclude" is not returned after all layers are processed, the scanned files are included (be "handled" by the `sync` command) by default.**

Below is the workflow for layer-by-layer filtering mode:

![Layer-by-layer filtering workflow](../images/sync-layer-by-layer-filtering-mode-flow-chart.svg)

For example, given the file `a1/b1/c1.txt` and the patterns `--include 'a*.txt' --include 'c1.txt' --exclude 'c*.txt'`, in layer-by-layer filtering mode, the sequence is `a1`, `a1/b1`, and `a1/b1/c1.txt`. The specific matching steps are:

1. At the first layer `a1`, no patterns match. Move on to the next layer.
2. At the second layer `a1/b1`, no patterns match. Move to the next level.
3. At the third layer `a1/b1/c1.txt`, the `--inlude 'c1.txt'` pattern matches. So as for the current state, this file will be handled, and the process will continue to the next layer.
4. Since there is no next layer, `a1/b1/c1.txt` will be included and handled by this command.

In the example above, the matching is successful until the last layer. In addition, there may be two situations:

- If the match is successful before the last layer, and the matching pattern is an exclude filter, the file is excluded as a final state, skipping all subsequent layers.
- If all layers are processed but no matches occur, this file will be included.

Essentially, this mode processes paths hierarchically, applying full path filtering at each layer. Each layer comes out with either a hit to exclude or a miss and continue to the next layer. The only way to get the file included is to process all layers of filtering.

Some more examples:

+ `--exclude /foo` excludes all files or directories named `foo` under the root directory.
+ `--exclude foo/` excludes all directories named `foo`.
+ For multi-level directories such as `dir_name/.../.../...`, all paths under `dir_name` will be processed according to the directory hierarchy. If the parent directory of a file is "excluded," the file will not be handled, even if an include rule is subsequently specified for it. If you want this file to be included, you must guarantee that all its parent directories are not excluded. For example, `/some/path/this-file-will-not-be-synced` in the following example will not be included because its parent directory `some` has been excluded by the rule `--exclude '*'`:

  ```shell
  --include '/some/path/this-file-will-not-be-synced' \
  --exclude '*'
  ```

One solution is to include all directories in the directory hierarchy by using the `--include '*/'` rule (which needs to be placed before the `--exclude '*'` rule). Alternatively, you can add include rules to each parent directory, for example:

  ```shell
  --include '/some/' \
  --include '/some/path/' \
  --include '/some/path/this-file-will-be-synced' \
  --exclude '*'
  ```

## Storage protocols {#storage-protocols}

You can sync data between any [supported storage system](../reference/how_to_set_up_object_storage.md), but note that if one of the endpoint is a JuiceFS volume, it it then recommended to [sync without mount point](#sync-without-mount-point) since it runs without FUSE overhead.

:::note Paths containing special characters
`juicefs sync` interprets both source and destination paths as URLs. Therefore, if a path contains characters with special meanings in URLs (such as `#`), they must be escaped (URL-encoded) before use. Otherwise, the path may be truncated or parsed incorrectly. For example, `#` must be written as `%23`, so the path `a/b#c/d` should be written as `a/b%23c/d`.
:::

### Sync without mount point <VersionAdd>1.1</VersionAdd> {#sync-without-mount-point}

For data migrations that involve JuiceFS, it's recommended use the `jfs://` protocol, rather than mount JuiceFS and access its local directory, which bypasses the FUSE mount point and access JuiceFS directly. Under large scale scenarios, bypassing FUSE can save precious resources and increase performance.

```shell
myfs=redis://10.10.0.8:6379/1 juicefs sync s3://ABCDEFG:HIJKLMN@aaa.s3.us-west-1.amazonaws.com/movies/ jfs://myfs/movies/
```

### Synchronize between object storage and JuiceFS {#synchronize-between-object-storage-and-juicefs}

The following command synchronizes `movies` directory from object storage to JuiceFS.

```shell
# mount JuiceFS
juicefs mount -d redis://10.10.0.8:6379/1 /mnt/jfs
# synchronize
juicefs sync s3://ABCDEFG:HIJKLMN@aaa.s3.us-west-1.amazonaws.com/movies/ /mnt/jfs/movies/
```

The following command synchronizes `images` directory from JuiceFS to object storage.

```shell
# mount JuiceFS
juicefs mount -d redis://10.10.0.8:6379/1 /mnt/jfs
# synchronization
juicefs sync /mnt/jfs/images/ s3://ABCDEFG:HIJKLMN@aaa.s3.us-west-1.amazonaws.com/images/
```

### Synchronize between object storages {#synchronize-between-object-storages}

The following command synchronizes all of the data from object storage to another bucket.

```shell
juicefs sync s3://ABCDEFG:HIJKLMN@aaa.s3.us-west-1.amazonaws.com oss://ABCDEFG:HIJKLMN@bbb.oss-cn-hangzhou.aliyuncs.com
```

### Synchronize between local and remote servers {#synchronize-between-local-and-remote-servers}

To copy files between directories on a local computer, simply specify the source and destination paths. For example, to synchronize the `/media/` directory with the `/backup/` directory:

```shell
juicefs sync /media/ /backup/
```

If you need to synchronize between servers, you can access the target server using the SFTP/SSH protocol. For example, to synchronize the local `/media/` directory with the `/backup/` directory on another server:

```shell
juicefs sync /media/ username@192.168.1.100:/backup/
# Specify password (optional)
juicefs sync /media/ "username:password"@192.168.1.100:/backup/
```

When using the SFTP/SSH protocol, if no password is specified, the sync task will prompt for the password. If you want to explicitly specify the username and password, you need to enclose them in double quotation marks, with a colon separating the username and password.

SFTP uploads pipeline multiple write requests for each file to reduce the impact of network latency, including when the source size is unknown. This concurrency is separate from the file-level concurrency controlled by `--threads`. With `--inplace`, writes remain sequential so a failed upload leaves only a prefix of the data rather than holes.

SFTP remote paths use the following formats:

- Default SSH port: `username@host:/path`
- Custom SSH port: `username@host:port:/path`
- IPv6 with a custom SSH port: `username@[2001:db8::1]:2022:/path`

When specifying a custom SSH port, the colon between the port and path is required and cannot be omitted. For example, use `username@192.168.1.100:2022:/backup/`, not `username@192.168.1.100:2022/backup/`. Colons after the remote path starts are treated as part of the path, so timestamped names such as `/backup/2026-07-23T05:53:21/` can be used without URL encoding.

## Sync behavior {#sync-behavior}

### Incremental and full synchronization {#incremental-and-full-synchronization}

By default, `juicefs sync` performs incremental synchronization. It only overwrites files if their sizes are different. You can also use [`--update`](../reference/command_reference.mdx#sync) to overwrite files when the `mtime` of the source file has been updated. For scenarios with higher demand for data integrity, use [`--check-new`](../reference/command_reference.mdx#sync) or [`--check-all`](../reference/command_reference.mdx#sync) to perform byte-by-byte comparison between the source and the destination.

For full synchronization (where all files are synchronized regardless of their presence on the destination path), use [`--force-update`](../reference/command_reference.mdx#sync).

### Unordered object listings {#external-sort}

For storages that do not list objects in lexicographic order, such as Ceph or TOS with hierarchical namespace enabled, use `--external-sort-dir` to sort the listings locally:

```shell
juicefs sync --external-sort-dir /data/juicefs-sync-sort SRC DST
```

This option is disabled by default. When enabled, it sorts both source and destination listings, using the specified local directory for temporary files when the listings exceed the in-memory sorting buffer. Ensure that the directory has enough free space. Each listing must finish before its sorted results can be processed, so synchronization may take longer to start.

### Resumable sync with checkpoint {#checkpoint}

For long-running sync jobs, use `--enable-checkpoint` to save progress to the destination storage. This allows an interrupted job to resume from the latest checkpoint:

```shell
juicefs sync --enable-checkpoint SRC DST
```

When you restart the same sync command with `--enable-checkpoint`, JuiceFS automatically loads the checkpoint whose source, destination, and sync options match the current run. The checkpoint records listed prefixes, pending and failed objects, delayed deletes, and progress statistics. By default, the checkpoint is saved every 10 seconds. You can adjust the interval using `--checkpoint-interval`:

```shell
juicefs sync --enable-checkpoint --checkpoint-interval 30s SRC DST
```

The checkpoint file is stored in the destination storage as a hidden object with a name like `.juicefs-sync-checkpoint.<hash>.json`. JuiceFS deletes it after the sync job completes successfully. If the process is interrupted, restarted, or exits with failed objects, the checkpoint is retained for the next run.

In [cluster mode](#distributed-sync), after all workers exit, the manager retries once, by itself, the objects that failed or were never acknowledged (for example, held by a lost worker). If these objects exceed 20% of the objects in this run, or the destination is written in place (`--inplace`, or backends that write in place such as GlusterFS, Ceph, and WebDAV), the retry is skipped and the checkpoint is kept for the next run. The latter is because a lost worker may still be copying the same objects, and could leave a partial object after the retry succeeded.

To ignore an existing checkpoint and start from scratch, use `--checkpoint-force-reset`:

```shell
juicefs sync --enable-checkpoint --checkpoint-force-reset SRC DST
```

### Directory structure and file permissions {#directory-structure-and-file-permissions}

By default, empty directories are not synchronized. To include them, use the `--dirs` option.

In addition, when migrating data between file systems such as local, SFTP, and HDFS, use the `--perms` option to synchronize file permissions.

### Copy symbolic links {#copy-symbolic-links}

For synchronization between **local directories**, the `--links` option allows symbolic links to be copied as is, instead of resolving their targets. The synchronized symbolic link retains the original path stored in the source, regardless of whether the path is valid before or after the synchronization.

Note:

* The `mtime` of a symbolic link is not synchronized.
* The `--check-new` and `--perms` options will be ignored when synchronizing symbolic links.

### Data sync and compaction {#sync-and-compaction}

For sequential write scenarios, ensure each file write has at least a 4M (the default block size) buffer available. If the write concurrency is too high or the buffer size is too small, the client will not be able to maintain the desired "writing by large chunks" pattern. Instead, it could only write by small slices, which combined with compaction, could really deteriorate performance due to write amplification.

Compaction can be monitored using `juicefs_compact_size_histogram_bytes`, If compaction traffic is substantial during a `sync` operation, consider the following optimizations:

* If the object storage bandwidth is limited, avoid setting high concurrency (`--threads`). Instead, start with low concurrency and gradually increase it until you get the desired speed.

* When the destination is a JuiceFS file system, use the `jfs://` protocol, because it bypasses the FUSE mount point (reducing overhead) and is already optimized for file fragmentation problems. See the next point for details.

* When the destination is a JuiceFS file system, ensure the destination has sufficient available [buffer](https://github.com/juicedata/docs/pull/662/cache.md#buffer-size) capacity. Each write file handler must have at least 4MB of reserved memory. This means the `--buffer-size` should be at least 4 times the `--threads` value. If higher write concurrency is needed, consider setting it to 8 or 12 times the value. Depending on the destination file system's deployment model, you will use different methods to configure buffer size:

  * When the destination starts with the `jfs://` protocol, the JuiceFS client is part of the `juicefs sync` command itself. In this case, `--buffer-size` needs to be appended to the `juicefs sync` command.
  * When the destination is a FUSE mount point, the JuiceFS client runs as the `juicefs mount` process on the host machine. In this case, `--buffer-size` needs to be added directly to the mount command.

* If you need to limit the bandwidth via `--bwlimit`, you must also lower the `--threads` value to avoid write fragmentation caused by concurrency congestion. Since storage systems come with different performance levels, exact calculations cannot be provided here. Therefore, it is recommended to start with low concurrency and adjust as needed.

### Delete selected files

Using filters, you can even delete files by pattern via `juicefs sync`, the trick is to create an empty directory and use it as `SRC`.

Below are some examples which uses `--dry --debug` just to be cautious, they will not delete anything as long as `--dry` is specified, after the behavior is verified, remove the option to actually execute.

```shell
mkdir empty-dir
# Delete all objects in mybucket except the .gz files
juicefs sync ./empty-dir/ s3://mybucket.s3.us-east-2.amazonaws.com/ --match-full-path --delete-dst --exclude='**.gz' --include='*' --dry --debug
# Delete all files ending with .gz in mybucket
juicefs sync ./empty-dir/ s3://mybucket.s3.us-east-2.amazonaws.com/ --match-full-path --delete-dst --include='**.gz' --exclude='*' --dry --debug
```

## Accelerate synchronization {#accelerate-sync}

By default, `juicefs sync` starts 10 threads to run syncing jobs. You can set the `--threads` option to increase or decrease the number of threads as needed. However, adding threads beyond a system's resource limits may cause issues like out-of-memory errors. If performance is still insufficient, consider:

* Check if `SRC` or `DST` storage systems have reached bandwidth limits. If either is constrained, increasing concurrency will not help.

* Performing `juicefs sync` on a single host may be limited by host resources, such as CPU or network throttle. If this is the case, consider the following:

  * If a node with better hardware resources (such as CPU or network bandwidth) is available in your environment, consider using that node to run `juicefs sync` and access the source data via SSH. For example, `juicefs sync root@src:/data /jfs/data`.
  * Use [distributed synchronization](#distributed-sync) (introduced below).

* If the synchronized data is mainly small files, and the `list` API of `SRC` storage system has excellent performance, the default single-threaded `list` of `juicefs sync` may become a bottleneck. You can enable [concurrent `list`](#concurrent-list) (introduced below).

### Concurrent `list` {#concurrent-list}

If `Pending objects` in `juicefs sync` output remains 0, it means consumption is faster than production. You can increase `--list-threads` to enable concurrent `list` and then use `--list-depth` to control directory depth of `list`.

For example, if you are dealing with an object storage bucket used by JuiceFS, the directory structure is `/<vol-name>/chunks/xxx/xxx/...`. In this case, setting `--list-depth=2` enables concurrent listing on `<vol-name>/chunks`.

### Distributed synchronization {#distributed-sync}

Synchronizing between two object storage services is essentially pulling data from one and pushing it to the other. The efficiency of the synchronization depends on the bandwidth between the client and the cloud.

![JuiceFS-sync-single](../images/juicefs-sync-single.png)

When copying large scale data, node bandwidth can easily bottleneck the synchronization process. For this scenario, `juicefs sync` provides a multi-machine concurrent solution, as shown in the figure below.

![JuiceFS-sync-worker](../images/juicefs-sync-worker.png)

The manager node executes the `sync` command as the master and defines multiple worker nodes by setting the `--worker` option (the manager node also serves as a worker node). JuiceFS splits the workload and distributes it to workers for distributed synchronization. This increases the amount of data that can be processed per unit time, and the total bandwidth is also multiplied.

When using distributed syncing, you should configure SSH logins so that the manager can access all worker nodes without a password. If the SSH port is not the default 22, you need to include that in the manager's `~/.ssh/config`. The manager will distribute the JuiceFS Client to all worker nodes, so they should all use the same architecture to avoid compatibility problems.

For example, to synchronize data between two object storage services:

```shell
juicefs sync --worker bob@192.168.1.20,tom@192.168.8.10 s3://ABCDEFG:HIJKLMN@aaa.s3.us-west-1.amazonaws.com oss://ABCDEFG:HIJKLMN@bbb.oss-cn-hangzhou.aliyuncs.com
```

The synchronization workload between the two object storage services is shared by the manager machine and two workers, `bob@192.168.1.20` and `tom@192.168.8.10`.

The above command demonstrates object → object synchronization, if you need to sync via FUSE mount points, then you need to mount the file system in all worker nodes, and then run the following command to achieve distributed sync:

```shell
# Source file system needs better read performance, increase its buffer-size
parallel-ssh -h hosts.txt -i juicefs mount -d redis://10.10.0.8:6379/1 /jfs-src --buffer-size=1024 --cache-size=0

# Destination file system needs better write performance
parallel-ssh -h hosts.txt -i juicefs mount -d redis://10.10.0.8:6379/1 /jfs-dst --buffer-size=1024 --cache-size=0 --max-uploads=50

# Copy data
juicefs sync --worker host1,host2 /jfs-src /jfs-dst
```

### Global traffic control {#global-traffic-control}

`--bwlimit` applies only to a single `juicefs sync` process. When multiple sync processes run concurrently (for example, when using [distributed synchronization](#distributed-sync)), each process enforces its own bandwidth limit independently, so the aggregate bandwidth of all processes may greatly exceed the expected limit.

`--traffic-control-url` solves this by pointing all sync processes to the same centralized traffic-control HTTP server that acts as a shared token-bucket. All processes request bandwidth tokens from the server before transferring data, ensuring that the total throughput across all running instances never exceeds the server-configured rate.

### HTTP API protocol

The sync client and your traffic-control server communicate via a simple JSON-over-HTTP protocol:

| Direction | Method | Path | Body | Description |
|-----------|--------|------|------|-------------|
| Request tokens | POST | `<url>` | `{"bytes": N}` | Ask for N bytes of bandwidth. N > 0. |
| Return unused tokens | POST | `<url>` | `{"bytes": -N}` | Return N bytes of unused tokens to the server. N < 0. |

**Response** (JSON):

| Field | Type | Description |
|-------|------|-------------|
| `granted` | int64 | Number of bytes actually granted (equal to the requested amount for a blocking server). |
| `expired` | int64 | Token validity period in **milliseconds**. After the token expires, the client returns any unused tokens, if it has no pending bandwidth requests. |

The client blocks on the POST request until the server responds, so the server's internal token bucket (or any other rate-limiting logic) is what enforces the global limit.

### Reference server implementation

The following is a minimal Go server that implements a global bandwidth limit with an average rate of 3 MB/s and a burst capacity of 10 MB using [`github.com/juju/ratelimit`](https://github.com/juju/ratelimit):

```go
package main

import (
    "encoding/json"
    "fmt"
    "io"
    "log"
    "net/http"

    "github.com/juju/ratelimit"
)

var limiter *ratelimit.Bucket

type req struct {
    // Positive: request tokens. Negative: return unused tokens.
    Bytes int64 `json:"bytes"`
}
type resp struct {
    Granted int64 `json:"granted"` // bytes granted
    Expired int64 `json:"expired"` // token validity in milliseconds
}

func tokenHandler(w http.ResponseWriter, r *http.Request) {
    body, _ := io.ReadAll(r.Body)
    var in req
    json.Unmarshal(body, &in)
    if in.Bytes > 0 {
        limiter.Wait(in.Bytes) // blocks until tokens are available
    }
    out, _ := json.Marshal(resp{Granted: in.Bytes, Expired: 1000})
    w.Header().Set("Content-Type", "application/json")
    w.Write(out)
}

func main() {
    // 3 MB/s average rate, 10 MB burst
    limiter = ratelimit.NewBucketWithRate(3<<20, 10<<20)
    http.HandleFunc("/token", tokenHandler)
    fmt.Println("Starting traffic control server on :8080")
    log.Fatal(http.ListenAndServe(":8080", nil))
}
```

### Usage

Start the server on a host reachable by all sync processes, and then pass its token endpoint to each `juicefs sync` call:

```shell
# Run the traffic control server (once, on any accessible host)
go run traffic_control_server.go

# Each sync process uses the same URL to share a global bandwidth cap
juicefs sync --traffic-control-url http://10.0.0.1:8080/token s3://src/ s3://dst/
```

`--bwlimit` and `--traffic-control-url` can be used together. On each rate-limiting check, sync tries the global traffic-control service first. If the service is unavailable, the current check falls back to the local `--bwlimit`. After the service recovers, subsequent checks use the global limit again. Ongoing waits that have already fallen back to `--bwlimit` are not interrupted when the service comes back. To make the fallback effective, set `--bwlimit` (per-process limit) to a value lower than the global cap.

If `--traffic-control-url` is set without `--bwlimit`, there is no local fallback. While the traffic-control service is unavailable, sync transfers without any rate limit (logged as `run without rate limit`), and resumes the global limit once the service recovers.

## Observation {#observation}

When using `sync` to transfer large files, the progress bar might move slowly or get stuck. If this happens, you can observe the progress using other methods.

`sync` is designed for scenarios involving a large number of files. Its progress bar only updates when a file has been transferred. In a large file scenario, each file is transferred slowly, so the progress bar updates infrequently or even appears stuck. This is worse for destinations without multipart upload support (such as `file`, `sftp`, and `jfs` schemes), where each file uses a single copy task. SFTP uploads still pipeline multiple write requests within that task to reduce the impact of network latency.

If you notice the progress bar is not changing, use the methods below for monitoring and troubleshooting:

* Add the [`--verbose` or `--debug`](../reference/command_reference.mdx#global-options) option to the `juicefs sync` command to print debug logs.

* If either end is a JuiceFS mount point:

  * Use [`juicefs stats`](../administration/fault_diagnosis_and_analysis.md#stats) to quickly check current I/O status.
  * Review the [client log](../administration/fault_diagnosis_and_analysis.md#client-log) (default path: `/var/log/juicefs.log`) for [slow requests or timeout errors](../administration/troubleshooting.md#io-error-object-storage).

* If the destination is a local disk, check the directory for temporary files with `.jfs.xxx.tmp.xxx`. During the synchronization process, the transfer results are written to these temporary files. Once the transfer is complete, they are renamed to finalize the write. By monitoring the size changes of the temporary files, you can determine the current I/O status.

* If both the source and destination are object storage systems, use tools like `nethogs` to check network I/O.

* If none of the above methods provide useful debug information, please collect its goroutine and send it to Juicedata engineers:

    ```shell
    # Replace <PID> with the actual PID of the stuck sync process
    # This command will print its pprof listen port
    lsof -p <PID> | grep TCP | grep LISTEN
    # pprof port is typically 6061, but in the face of port conflict,
    # port number will be automatically increased
    curl -s localhost:6061/debug/pprof/goroutine?debug=1
    ```

## Application scenarios {#application-scenarios}

### Geo-disaster recovery backup {#geo-disaster-recovery-backup}

Geo-disaster recovery backup backs up files, and thus the files stored in JuiceFS should be synchronized to other object storages. For example, synchronize files from JuiceFS to object storage:

```shell
# mount JuiceFS
juicefs mount -d redis://10.10.0.8:6379/1 /mnt/jfs
# synchronization
juicefs sync /mnt/jfs/ s3://ABCDEFG:HIJKLMN@aaa.s3.us-west-1.amazonaws.com/
```

### Build a JuiceFS data copy {#build-a-juicefs-data-copy}

Unlike the file-oriented disaster recovery backup, the purpose of creating a copy of JuiceFS data is to establish a mirror with exactly the same content and structure as the JuiceFS data storage. When the object storage in use fails, you can switch to the data copy by modifying the configurations. Note that only the file data of the JuiceFS file system is replicated, and the metadata stored in the metadata engine still needs to be backed up.

This requires manipulating the underlying object storage directly to synchronize it with the target object storage. For example, to take the object storage as the data copy of a JuiceFS volume:

```shell
juicefs sync cos://ABCDEFG:HIJKLMN@ccc-125000.cos.ap-beijing.myqcloud.com oss://ABCDEFG:HIJKLMN@bbb.oss-cn-hangzhou.aliyuncs.com
```

### Sync across regions using S3 Gateway {#sync-across-region}

When transferring a large number of small files across different regions via FUSE mount points, clients will inevitably talk to the metadata service in the opposite region via the public internet (or dedicated network connection with limited bandwidth). In such cases, metadata latency can become the bottleneck of the data transfer:

![sync via public metadata service](../images/sync-public-metadata.svg)

JuiceFS S3 Gateway is the solution in these scenarios: by deploying a gateway in the source region, metadata is accessed over a private network, minimizing metadata latency and delivering optimal performance for small-file-intensive workloads.

![sync via gateway](../images/sync-via-gateway.svg)

Read [S3 Gateway](../guide/gateway.md) to learn its deployment and use.

## Encryption and decryption {#encryption-and-decryption}

`juicefs sync` supports end-to-end encryption and decryption during synchronization. You can encrypt plaintext data before writing to the destination, decrypt encrypted data from the source, or perform re-encryption between different keys/algorithms.

It works by processing each file in 1 MiB chunks. Every chunk starts with a 4-byte header that records ciphertext length, followed by the encrypted data. This design enables random reads without downloading an entire file. The trade-off is that objects on the destination appear larger than the original plaintext and are not human-readable. `--check-all` and `--check-new` can still be used, but with additional overhead.

### Encryption algorithms {#encryption-algorithms}

The following encryption algorithms are supported:

| Algorithm | Description |
| ---- | ---- |
| `aes256gcm-rsa` | AES-256-GCM symmetric encryption with RSA key encryption (default) |
| `chacha20-rsa` | ChaCha20-Poly1305 symmetric encryption with RSA key encryption |
| `sm4gcm` | SM4-GCM symmetric encryption with SM2 key encryption |

### Generate key pair {#generate-key-pair}

Use OpenSSL to generate an RSA private key (the public key is embedded in the private key file and extracted automatically by JuiceFS):

```shell
openssl genrsa -out private.pem 2048
```

For password-protected private keys:

```shell
openssl genrsa -aes256 -out private.pem 2048
```

### Encrypt destination {#encrypt-destination}

Synchronize plaintext data to an encrypted destination:

```shell
juicefs sync /local/data s3://mybucket/backup \
    --encrypt-rsa-key /path/to/private.pem \
    --encrypt-algo aes256gcm-rsa
```

### Decrypt source {#decrypt-source}

Synchronize encrypted data to a plaintext destination:

```shell
juicefs sync s3://mybucket/backup /local/data \
    --decrypt-rsa-key /path/to/private.pem \
    --decrypt-algo aes256gcm-rsa
```

### Re-encrypt data {#re-encrypt-data}

Synchronize encrypted data from one storage to another, optionally changing the encryption algorithm or key:

```shell
juicefs sync s3://old-bucket/encrypted s3://new-bucket/re-encrypted \
    --decrypt-rsa-key /path/to/old-private.pem \
    --decrypt-algo aes256gcm-rsa \
    --encrypt-rsa-key /path/to/new-private.pem \
    --encrypt-algo aes256gcm-rsa
```

### Password-protected keys {#password-protected-keys}

If the private key is password-protected, set the corresponding environment variable before running the command:

- Use `JFS_ENCRYPT_RSA_PASSPHRASE` when specifying `--encrypt-rsa-key`
- Use `JFS_DECRYPT_RSA_PASSPHRASE` when specifying `--decrypt-rsa-key`

For example, to encrypt a destination with a password-protected key:

```shell
export JFS_ENCRYPT_RSA_PASSPHRASE="your-password"

juicefs sync /local/data s3://mybucket/backup \
    --encrypt-rsa-key /path/to/encrypted-private.pem
```
