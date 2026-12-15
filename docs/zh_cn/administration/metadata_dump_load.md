---
title: 元数据备份和恢复
sidebar_position: 2
slug: /metadata_dump_load
---

:::tip 提示

- JuiceFS v1.0.0 开始支持元数据自动备份
- JuiceFS v1.0.4 开始支持通过 `load` 命令恢复加密的元数据备份
- JuiceFS v1.3.0 开始支持二进制格式的元数据备份和恢复

:::

JuiceFS 支持[多种元数据引擎](../reference/how_to_set_up_metadata_engine.md)，且各引擎内部的数据管理格式各有不同。为了便于管理，JuiceFS 提供了 [`dump`](../reference/command_reference.mdx#dump) 命令允许将所有元数据以统一格式写入到 JSON 或二进制文件进行备份。同时，JuiceFS 也提供了 [`load`](../reference/command_reference.mdx#load) 命令，允许将备份恢复或迁移到任意元数据存储引擎。这个导出导入流程也可以用来将 JuiceFS 社区版文件系统迁移到企业版（参考[企业版文档](https://juicefs.com/docs/zh/cloud/administration/metadata_dump_load)），反之亦然。

## 快速上手视频

<div className="video-container">
  <iframe
    src="//player.bilibili.com/player.html?isOutside=true&aid=114267739133259&bvid=BV1eAfTYcE6h&cid=29198519414&p=1&autoplay=false"
    width="100%"
    height="360"
    scrolling="no"
    frameBorder="0"
    allowFullScreen
  ></iframe>
</div>

## 元数据备份 {#backup}

:::note 注意

* `juicefs dump` 不提供全局时间点快照的功能，如果在导出过程中业务仍在写入，最终结果会包含不同时间点的信息，对于特定应用（比如数据库），这可能意味着导出文件不可用。如果对一致性有更高要求，可能需要在导出前确保应用停写。
* 对大规模文件系统，如果直接在线上环境进行导出，可能影响业务稳定性。

:::

## 文件格式

JuiceFS 支持两种格式的元数据备份：JSON 格式和二进制格式。二进制格式在 v1.3.0 版本中引入，主要用于大规模文件系统的导入导出和迁移。二进制格式的备份体积更小，内存占用更低，并且支持并发导入导出。

| 格式类型     | 结构特点         | 适用场景           | 体积大小         | 内存占用         | 版本要求   |
|------------|------------------|--------------------|------------------|------------------|------------|
| **JSON 格式**   | 完整目录树结构，易读 | 中小规模文件系统；问题定位 | 较大             | 较高             | 所有版本   |
| **二进制格式**  | 扁平化结构，高效紧凑 | 大规模导入导出和迁移     | 约为 JSON 的 1/3 | < 1GiB（1 亿文件） | v1.3.0+    |

### 手动备份 {#backup-manually}

使用 JuiceFS 客户端提供的 `dump` 命令可以将元数据导出到文件，例如：

```shell
# 导出为 JSON 格式
juicefs dump redis://192.168.1.6:6379/1 meta-dump

# 导出为二进制格式
juicefs dump redis://192.168.1.6:6379/1 meta-dump --binary
```

上例中 `meta-dump` 是导出的备份文件，你可以随意调整它的文件名和扩展名。特别地，如果文件的扩展名为 `.gz`（如 `meta-dump.gz`），将会使用 Gzip 算法对导出的数据进行压缩。将会使用 Gzip 算法对导出的数据进行压缩。v1.3 版本之后也支持 Zstandard 压缩算法，使用 `.zstd` 作为扩展名。

`dump` 命令默认从根目录 `/` 开始，深度遍历目录树下所有文件，将每个文件的元数据信息按 JSON 格式进行输出。出于数据安全的考虑，对象存储的认证信息不会被导出，但可以通过 `--keep-secret-key` 选项保留。

`juicefs dump` 的价值在于它能将完整的元数据信息以统一的 JSON 格式导出，便于管理和保存，而且不同的元数据存储引擎都可以识别并导入。

在实际应用中，`dump` 命令与数据库自带的备份工具应该共同使用，相辅相成。比如，Redis 有 [Redis RDB](https://redis.io/topics/persistence#backing-up-redis-data)，MySQL 有 [`mysqldump`](https://dev.mysql.com/doc/mysql-backup-excerpt/5.7/en/mysqldump-sql-format.html) 等。

### 自动备份 {#backup-automatically}

从 JuiceFS v1.0.0 开始，不论文件系统通过 `mount` 命令挂载，还是通过 JuiceFS S3 网关及 Hadoop Java SDK 访问，客户端每小时都会自动备份元数据并拷贝到对象存储。

备份的文件存储在对象存储的 `meta` 目录中，它是一个独立于数据存储的目录，在挂载点中不可见，也不会与数据存储之间产生影响，用对象存储的文件浏览器即可查看和管理。

![meta-auto-backup-list](../images/meta-auto-backup-list.png)

默认情况下，JuiceFS 客户端每小时备份一次元数据，自动备份的频率可以在挂载文件系统时通过 `--backup-meta` 选项进行调整，例如，要设置为每 8 个小时执行一次自动备份：

```shell
juicefs mount -d --backup-meta 8h redis://127.0.0.1:6379/1 /mnt
```

备份频率可以精确到秒，支持的单位如下：

- `h`：精确到小时，如 `1h`；
- `m`：精确到分钟，如 `30m`、`1h30m`；
- `s`：精确到秒，如 `50s`、`30m50s`、`1h30m50s`;

值得一提的是，备份操作耗时会随着文件系统内文件数的增多而增加，因此当文件数较多（默认为达到一百万）且自动备份频率为默认值 1 小时的情况下 JuiceFS 会自动跳过元数据备份，并打印相应的告警日志。此时可以选择挂载一个新客户端并设置较大的 `--backup-meta` 参数来重新启用自动备份。

对于 PostgreSQL，自动备份还会检查包括待删除文件和 chunk 元数据在内的表行数估计值及表大小。此检查读取 PostgreSQL 统计信息，不会逐行计数。快速模式要求存活文件与待删除文件合计少于 10 万、每个检查的表少于 10 万行，且表数据总量小于 100 MiB（包含 TOAST）。统计信息不可用时使用普通模式。备份间隔不超过 1 小时且估计文件数或任一检查表的行数超过 100 万时，会跳过备份；增大备份间隔可启用普通模式备份。由于 PostgreSQL 删除数据后可能保留空闲空间，表大小本身不会导致跳过备份。估计值可能滞后于实际变化，因此不能保证备份一定能放入内存。

对于 SQL 元数据引擎，快速 JSON 导出会通过已加载到内存的 inode 记录丢弃 inode 已被删除的 chunk，不会增加 SQL 连接查询。快速和普通 JSON 导出都会流式写出待清理文件记录，避免在内存中保留整个删除积压列表。这些记录仍会保存在备份中，以兼容现有恢复格式。存活文件的 chunk、大目录的条目等其他元数据仍可能占用较多内存。此优化不会加快后台删除，也不会减少数据库中存储的积压记录。

作为参考，当使用 Redis 作为元数据引擎时，备份一百万文件的元数据大约需要 1 分钟，消耗约 1GB 内存。

:::caution 注意
使用 `--read-only` 只读挂载时，元数据不会自动备份。
:::

#### 自动备份策略

虽然自动备份元数据成为了客户端的默认动作，但在多主机共享挂载同一个文件系统时并不会发生备份冲突。

JuiceFS 维护了一个全局的时间戳，确保同一时刻只有一个客户端执行备份操作。当客户端之间设置了不同的备份周期，那么就会以周期最短的设置为准进行备份。

#### 备份清理策略

JuiceFS 会按照以下规则定期清理备份：

- 保留 2 天以内全部的备份；
- 超过 2 天不足 2 周的，保留每天中的 1 个备份；
- 超过 2 周不足 2 月的，保留每周中的 1 个备份；
- 超过 2 个月的，保留每个月中的 1 个备份。

## 元数据恢复与迁移 {#recovery-and-migration}

使用 [`load`](../reference/command_reference.mdx#load) 命令可以将 `dump` 命令导出的元数据恢复到一个空数据库中，比如：

```shell
# 从 JSON 文件导入
juicefs load redis://192.168.1.6:6379/1 meta-dump

# 从二进制备份导入
juicefs load redis://192.168.1.6:6379/1 meta-dump --binary
```

二进制备份可能包含重复记录，例如 Redis `SCAN` 多次返回同一个 key。将节点、目录项、chunk、符号链接和扩展属性加载到 SQLite、MySQL 或 PostgreSQL 时，JuiceFS 会跳过重复键，并为发生跳过的每个批次记录提交数、插入数和跳过数。加载过程保留已有记录，不比较内容；并发加载不保证保留备份中的哪一次记录。MySQL 使用 `INSERT IGNORE`，还可能将部分非法值转换为警告。

导入 JSON 备份时，JuiceFS 会重新计算空间使用量、inode 计数器等统计信息。导入二进制备份时，如果备份标明来源为 Redis，则保留备份中的计数器；SQL/KV 来源或没有来源信息的旧备份，则根据恢复的记录重建计数器。该策略适用于所有目标引擎，包括 Redis。如果你对 JuiceFS 的元数据设计有深入理解，还可以在恢复前对元数据备份文件进行修改，以此来进行调试。

二进制恢复也支持管道输入，读取并验证输入末尾的 footer 后才会写入计数器。如果 footer 损坏或导入失败，目标库中可能已经写入部分元数据，恢复操作不会回滚这些记录；重试时应使用空的目标库。

`dump` 命令导出的 JSON 格式数据是统一且通用的，所有元数据引擎都能识别和导入。因此，你不但可以把备份恢复到原有类型的数据库中，还可以恢复到其它数据库，从而实现元数据引擎的迁移。

例如将元数据从 Redis 迁移到 MySQL：

1. 从 Redis 导出元数据备份：

   ```shell
   juicefs dump redis://192.168.1.6:6379/1 meta-dump.json
   ```

1. 将元数据恢复到一个全新的 MySQL 数据库：

   ```shell
   juicefs load mysql://user:password@(192.168.1.6:3306)/juicefs meta-dump.json
   ```

另外，也可以通过系统的管道直接迁移：

```shell
juicefs dump redis://192.168.1.6:6379/1 | juicefs load mysql://user:password@(192.168.1.6:3306)/juicefs
```

需要注意的是，由于 `dump` 导出的备份中默认排除了对象存储的 API 访问密钥，不论恢复还是迁移元数据，完成操作后都需要使用 [`juicefs config`](../reference/command_reference.mdx#config) 命令把文件系统关联的对象存储的认证信息再添加回去，例如：

```shell
juicefs config --secret-key xxxxx mysql://user:password@(192.168.1.6:3306)/juicefs
```

### 加密文件系统 {#encrypted-file-system}

对于[加密的文件系统](../security/encryption.md)，所有文件都会在本地加密后才上传到后端对象存储，包括元数据自动备份文件，也会加密后才上传至对象存储。这与 `dump` 命令不同，`dump` 导出的元数据永远是明文的。

对于加密文件系统，在恢复自动备份的元数据时需要额外设置 `JFS_RSA_PASSPHRASE` 环境变量，以及指定 RSA 私钥和加密算法：

```shell
export JFS_RSA_PASSPHRASE=xxxxxx
juicefs load \
  --encrypt-rsa-key my-private.pem \
  --encrypt-algo aes256gcm-rsa \
  redis://192.168.1.6:6379/1 \
  dump-2023-03-16-090750.json.gz
```

## 元数据检视 {#inspection}

除了可以导出完整的元数据信息，`dump` 命令还支持导出特定子目录中的元数据。可以直观地查看到指定目录树下所有文件的内部信息，因此常被用来辅助排查问题。

```shell
juicefs dump redis://192.168.1.6:6379/1 meta-dump.json --subdir /path/in/juicefs
```

导出子目录时只保留该目录树内的目录配额，子目录自身的配额在导入后会成为根目录的配额；用户和组配额不会被导出。

另外，也可以使用 `jq` 等工具对导出文件进行分析。

### 二进制备份内容分析与排查

二进制备份还支持直接查看类型统计、分段（Segment）信息等：

```shell
# 查看备份元数据类型统计信息
juicefs load meta-dump --binary --stat

# 查看备份元数据 Segments 信息（获取 offset）
juicefs load meta-dump --binary --stat --offset=-1

# 查看备份元数据指定 Segment（指定 offset）信息
juicefs load meta-dump --binary --stat --offset=123416309
```

示例输出：

```
Backup Version: 1
-----------------------
Name      | Num
-----------------------
acl           | 0
chunk      | 1111179
counter    | 6
delFile     | 0
edge        | 1112124
format      | 1
…
Segment: format
Value: {
"Name": "test2",
"UUID": "15b92123-1395-40e4-a5aa-edb38918985a",
"Storage": "file",
"Bucket": "/home/hjf/.juicefs/local/",
"BlockSize": 4096,
"Compression": "none",
"EncryptAlgo": "aes256gcm-rsa",
"TrashDays": 1,
"MetaVersion": 1,
"MinClientVersion": "1.1.0-A",
"DirStats": true,
"EnableACL": false
}
```

> 二进制备份为 PB 格式，也可自定义工具对备份进行校验和查看。
