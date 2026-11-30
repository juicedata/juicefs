/*
 * JuiceFS, Copyright 2018 Juicedata, Inc.
 *
 * Licensed under the Apache License, Version 2.0 (the "License");
 * you may not use this file except in compliance with the License.
 * You may obtain a copy of the License at
 *
 *     http://www.apache.org/licenses/LICENSE-2.0
 *
 * Unless required by applicable law or agreed to in writing, software
 * distributed under the License is distributed on an "AS IS" BASIS,
 * WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
 * See the License for the specific language governing permissions and
 * limitations under the License.
 */

package cmd

import (
	"errors"
	"fmt"
	"io"
	"net"
	_ "net/http/pprof"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"

	"github.com/juicedata/juicefs/pkg/fs"
	"github.com/juicedata/juicefs/pkg/metric"
	"github.com/juicedata/juicefs/pkg/object"
	"github.com/juicedata/juicefs/pkg/sync"
	"github.com/juicedata/juicefs/pkg/utils"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"
	"github.com/urfave/cli/v2"
)

func cmdSync() *cli.Command {
	return &cli.Command{
		Name:      "sync",
		Action:    doSync,
		Category:  "TOOL",
		Usage:     "Sync between two storages",
		ArgsUsage: "SRC DST",
		Description: `
This tool spawns multiple threads to concurrently syncs objects of two data storages.
SRC and DST should be [NAME://][ACCESS_KEY:SECRET_KEY[:TOKEN]@]BUCKET[.ENDPOINT][/PREFIX].

Include/exclude pattern rules:
The include/exclude rules each specify a pattern that is matched against the names of the files that are going to be transferred.  These patterns can take several forms:

- if the pattern ends with a / then it will only match a directory, not a file, link, or device.
- it chooses between doing a simple string match and wildcard matching by checking if the pattern contains one of these three wildcard characters: '*', '?', and '[' .
- a '*' matches any non-empty path component (it stops at slashes).
- a '?' matches any character except a slash (/).
- a '[' introduces a character class, such as [a-z] or [[:alpha:]].
- in a wildcard pattern, a backslash can be used to escape a wildcard character, but it is matched literally when no wildcards are present.
- it does a prefix match of pattern, i.e. always recursive

Examples:
# Sync object from OSS to S3
$ juicefs sync oss://mybucket.oss-cn-shanghai.aliyuncs.com s3://mybucket.s3.us-east-2.amazonaws.com

# Sync objects from S3 to JuiceFS
$ myfs=redis://localhost juicefs sync s3://mybucket.s3.us-east-2.amazonaws.com/ jfs://myfs/ -p 50

# SRC: a1/b1,a2/b2,aaa/b1   DST: empty   sync result: aaa/b1
$ juicefs sync --exclude='a?/b*' s3://mybucket.s3.us-east-2.amazonaws.com/ /mnt/jfs/

# SRC: a1/b1,a2/b2,aaa/b1   DST: empty   sync result: a1/b1,aaa/b1
$ juicefs sync --include='a1/b1' --exclude='a[1-9]/b*' s3://mybucket.s3.us-east-2.amazonaws.com/ /mnt/jfs/

# SRC: a1/b1,a2/b2,aaa/b1,b1,b2  DST: empty   sync result: b2
$ juicefs sync --include='a1/b1' --exclude='a*' --include='b2' --exclude='b?' s3://mybucket.s3.us-east-2.amazonaws.com/ /mnt/jfs/

Details: https://juicefs.com/docs/community/administration/sync
Supported storage systems: https://juicefs.com/docs/community/how_to_setup_object_storage#supported-object-storage`,

		Flags: expandFlags(
			selectionFlags(),
			syncActionFlags(),
			syncStorageFlags(),
			clusterFlags(),
			addCategories("METRICS", []cli.Flag{
				&cli.StringFlag{
					Name:  "metrics",
					Value: "127.0.0.1:9567",
					Usage: "address to export metrics",
				},
				&cli.StringFlag{
					Name:  "consul",
					Value: "127.0.0.1:8500",
					Usage: "consul address to register",
				},
			}),
		),
	}
}

func selectionFlags() []cli.Flag {
	return addCategories("SELECTION", []cli.Flag{
		&cli.StringFlag{
			Name:    "start",
			Aliases: []string{"s"},
			Usage:   "the first `KEY` to sync",
		},
		&cli.StringFlag{
			Name:    "end",
			Aliases: []string{"e"},
			Usage:   "the last `KEY` to sync",
		},
		&cli.StringSliceFlag{
			Name:  "exclude",
			Usage: "exclude Key matching PATTERN",
		},
		&cli.StringSliceFlag{
			Name:  "include",
			Usage: "don't exclude Key matching PATTERN, need to be used with \"--exclude\" option",
		},
		&cli.BoolFlag{
			Name:  "match-full-path",
			Usage: "match filters again the full path",
		},
		&cli.StringFlag{
			Name:  "max-size",
			Usage: "skip files larger than `SIZE`",
		},
		&cli.StringFlag{
			Name:  "min-size",
			Usage: "skip files smaller than `SIZE`",
		},
		&cli.StringFlag{
			Name:  "max-age",
			Usage: "skip files older than `DURATION`",
		},
		&cli.StringFlag{
			Name:  "min-age",
			Usage: "skip files newer than `DURATION`",
		},
		&cli.StringFlag{
			Name:  "start-time",
			Usage: "skip files modified before start-time. example: 2006-01-02 15:04:05",
		},
		&cli.StringFlag{
			Name:  "end-time",
			Usage: "skip files modified after end-time. example: 2006-01-02 15:04:05",
		},
		&cli.Int64Flag{
			Name:  "limit",
			Usage: "limit the number of objects that will be processed (-1 is unlimited, 0 is to process nothing)",
			Value: -1,
		},
		&cli.BoolFlag{
			Name:    "update",
			Aliases: []string{"u"},
			Usage:   "update existing files only when the source mtime is newer; ignore size differences",
		},
		&cli.BoolFlag{
			Name:    "force-update",
			Aliases: []string{"f"},
			Usage:   "always update existing files",
		},
		&cli.BoolFlag{
			Name:    "existing",
			Aliases: []string{"ignore-non-existing"},
			Usage:   "skip creating new files on destination",
		},
		&cli.BoolFlag{
			Name:  "ignore-existing",
			Usage: "skip updating files that already exist on destination",
		},
		&cli.StringFlag{
			Name:  "files-from",
			Usage: "read list of files or dirs to sync from FILE",
		},
	})
}

func syncActionFlags() []cli.Flag {
	return addCategories("ACTION", []cli.Flag{
		&cli.BoolFlag{
			Name:  "dirs",
			Usage: "sync directories or holders",
		},
		&cli.BoolFlag{
			Name:  "perms",
			Usage: "preserve permissions",
		},
		&cli.BoolFlag{
			Name:    "links",
			Aliases: []string{"l"},
			Usage:   "copy symlinks as symlinks",
		},
		&cli.BoolFlag{
			Name:  "inplace",
			Usage: "put directly to destination file instead of atomic download to temp/rename",
		},
		&cli.BoolFlag{
			Name:    "delete-src",
			Aliases: []string{"deleteSrc"},
			Usage:   "delete objects from source those already exist in destination",
		},
		&cli.BoolFlag{
			Name:  "delete-src-after",
			Usage: "delete the source object after successful processing",
		},
		&cli.BoolFlag{
			Name:    "delete-dst",
			Aliases: []string{"deleteDst"},
			Usage:   "delete extraneous objects from destination",
		},
		&cli.BoolFlag{
			Name:  "check-all",
			Usage: "verify integrity of all files in source and destination",
		},
		&cli.BoolFlag{
			Name:  "check-new",
			Usage: "verify integrity of newly copied files",
		},
		&cli.BoolFlag{
			Name:  "check-change",
			Usage: "check if source file changes after sync",
		},
		&cli.Int64Flag{
			Name:  "max-failure",
			Value: -1,
			Usage: "max number of allowed failed files (-1 for unlimited)",
		},
		&cli.BoolFlag{
			Name:  "dry",
			Usage: "don't copy file",
		},
		&cli.StringFlag{
			Name:  "mountpoint",
			Usage: "the mount point for current volume (to follow symlink)",
		},
		&cli.BoolFlag{
			Name:  "enable-checkpoint",
			Usage: "enable checkpoint for resumable sync",
		},
		&cli.BoolFlag{
			Name:  "checkpoint-force-reset",
			Usage: "start from scratch and overwrite existing checkpoint",
		},
		&cli.StringFlag{
			Name:  "checkpoint-interval",
			Value: "10s",
			Usage: "interval to save checkpoint (default: 10s)",
		},
	})
}

func syncStorageFlags() []cli.Flag {
	return addCategories("STORAGE", []cli.Flag{
		&cli.IntFlag{
			Name:    "threads",
			Aliases: []string{"p"},
			Value:   10,
			Usage:   "number of concurrent threads",
		},
		&cli.IntFlag{
			Name:  "list-threads",
			Value: 1,
			Usage: "number of threads to list objects",
		},
		&cli.IntFlag{
			Name:  "list-depth",
			Value: 1,
			Usage: "list the top N level of directories in parallel",
		},
		&cli.StringFlag{
			Name:  "external-sort-dir",
			Usage: "directory for external sorting of unordered object listings",
		},
		&cli.BoolFlag{
			Name:  "no-https",
			Usage: "donot use HTTPS",
		},
		&cli.StringFlag{
			Name:  "storage-class",
			Usage: "the storage class for destination",
		},
		&cli.StringFlag{
			Name:  "bwlimit",
			Usage: "limit bandwidth in Mbps (0 means unlimited)",
		},
		&cli.StringFlag{
			Name:  "traffic-control-url",
			Usage: "the url of the traffic control",
		},
		&cli.StringFlag{
			Name:  "encrypt-rsa-key",
			Usage: "path to RSA/SM2 private key (PEM) for encrypting destination",
		},
		&cli.StringFlag{
			Name:  "decrypt-rsa-key",
			Usage: "path to RSA/SM2 private key (PEM) for decrypting source",
		},
		&cli.StringFlag{
			Name:  "encrypt-algo",
			Value: object.AES256GCM_RSA,
			Usage: "encrypt algorithm (aes256gcm-rsa, chacha20-rsa, sm4gcm)",
		},
		&cli.StringFlag{
			Name:  "decrypt-algo",
			Value: object.AES256GCM_RSA,
			Usage: "decrypt algorithm (aes256gcm-rsa, chacha20-rsa, sm4gcm)",
		},
	})
}

func clusterFlags() []cli.Flag {
	return addCategories("CLUSTER", []cli.Flag{
		&cli.StringFlag{
			Name:   "manager",
			Usage:  "the manager address used only by the worker node",
			Hidden: true,
		},
		&cli.StringSliceFlag{
			Name:  "worker",
			Usage: "hosts (separated by comma) to launch worker",
		},
		&cli.StringFlag{
			Name:  "manager-addr",
			Usage: "the IP address to communicate with workers",
		},
	})
}

func supportHTTPS(name, endpoint string) bool {
	switch name {
	case "ufile":
		return !(strings.Contains(endpoint, ".internal-") || strings.HasSuffix(endpoint, ".ucloud.cn"))
	case "oss":
		return !(strings.Contains(endpoint, ".vpc100-oss") || strings.Contains(endpoint, "internal.aliyuncs.com"))
	case "s3":
		ps := strings.SplitN(strings.Split(endpoint, ":")[0], ".", 2)
		if len(ps) > 1 && net.ParseIP(ps[1]) != nil {
			return false
		}
	case "minio":
		return false
	}
	return true
}

// Check if uri is local file path
func isFilePath(uri string) bool {
	// check drive pattern when running on Windows
	if runtime.GOOS == "windows" &&
		len(uri) > 1 && (('a' <= uri[0] && uri[0] <= 'z') ||
		('A' <= uri[0] && uri[0] <= 'Z')) && uri[1] == ':' {
		return true
	}
	return !strings.Contains(uri, ":")
}

// hasTrailingSlash reports whether the path of a sync URL ends with "/",
// ignoring any query such as swift's path-style=true or Keystone settings.
func hasTrailingSlash(uri string) bool {
	if strings.Contains(uri, "://") {
		if u, err := url.Parse(uri); err == nil && u.RawQuery != "" {
			return strings.HasSuffix(u.Path, "/")
		}
	}
	return strings.HasSuffix(uri, "/")
}

func extractToken(uri string) (string, string) {
	if submatch := regexp.MustCompile(`^.*:.*:.*(:.*)@.*$`).FindStringSubmatch(uri); len(submatch) == 2 {
		return strings.ReplaceAll(uri, submatch[1], ""), strings.TrimLeft(submatch[1], ":")
	}
	return uri, ""
}

// withPrefixAndDir returns base with prefix, and the storage of the prefix's parent
// directory (sharing base) used to place the checkpoint of a single-file sync.
func withPrefixAndDir(base object.ObjectStorage, prefix string) (object.ObjectStorage, object.ObjectStorage) {
	store := object.WithPrefix(base, prefix)
	if prefix == "" || strings.HasSuffix(prefix, "/") {
		return store, store
	}
	dir := path.Clean(path.Dir(prefix))
	if dir == "." {
		return store, base
	}
	return store, object.WithPrefix(base, strings.TrimRight(dir, "/")+"/")
}

func createSyncStorage(uri string, conf *sync.Config) (object.ObjectStorage, error) {
	store, _, err := createSyncStorageWithDir(uri, conf)
	return store, err
}

// createSyncStorageWithDir also returns the storage of the parent directory of uri,
// which is the storage itself if uri denotes a directory.
func createSyncStorageWithDir(uri string, conf *sync.Config) (object.ObjectStorage, object.ObjectStorage, error) {
	// nolint:staticcheck
	uri = strings.TrimPrefix(uri, "sftp://")
	if !strings.Contains(uri, "://") {
		if isFilePath(uri) {
			absPath, err := filepath.Abs(uri)
			if err != nil {
				logger.Fatalf("invalid path %q: %s", uri, err.Error())
			}
			if !strings.HasPrefix(absPath, "/") { // Windows path
				absPath = "/" + strings.ReplaceAll(absPath, "\\", "/")
			}
			if strings.HasSuffix(uri, "/") {
				absPath += "/"
			}

			// Windows: file:///C:/a/b/c, Unix: file:///a/b/c
			uri = "file://" + absPath
		} else { // sftp
			var user string
			if strings.Contains(uri, "@") {
				parts := strings.Split(uri, "@")
				user = parts[0]
				uri = parts[1]
			}
			var pass string
			if strings.Contains(user, ":") {
				parts := strings.Split(user, ":")
				user = parts[0]
				pass = parts[1]
			}
			store, err := object.CreateStorage("sftp", uri, user, pass, "")
			if err != nil {
				return nil, nil, err
			}
			store = object.WithRetry(store)
			return store, store, nil
		}
	}
	uri, token := extractToken(uri)
	u, err := url.Parse(uri)
	if err != nil {
		logger.Fatalf("Can't parse %q: %s", utils.RemovePassword(uri), utils.RemovePassword(err.Error()))
	}
	user := u.User
	var accessKey, secretKey string
	if user != nil {
		accessKey = user.Username()
		secretKey, _ = user.Password()
	}
	name := strings.ToLower(u.Scheme)

	var endpoint string
	if name == "file" {
		endpoint = u.Path
	} else if name == "hdfs" {
		endpoint = u.Host
	} else if name == "jfs" {
		endpoint, err = url.PathUnescape(u.Host)
		if err != nil {
			return nil, nil, fmt.Errorf("unescape %s: %s", u.Host, err)
		}
		if os.Getenv(endpoint) != "" {
			conf.Env[endpoint] = os.Getenv(endpoint)
		}
	} else if name == "nfs" {
		endpoint = u.Host + u.Path
	} else if !conf.NoHTTPS && supportHTTPS(name, u.Host) {
		endpoint = "https://" + u.Host
	} else {
		endpoint = "http://" + u.Host
	}

	isS3PathTypeUrl := isS3PathType(u.Host)
	if name == "minio" || name == "s3" && isS3PathTypeUrl {
		// bucket name is part of path
		endpoint += u.Path
	}
	// swift://<container>.<host>/prefix, or swift://<host>/<container>/prefix?path-style=true
	// for a container whose name contains dots or "@". Keystone settings
	// (auth-url, ...) are passed through in the query.
	if name == "swift" {
		q := u.Query()
		if pathStyle, _ := strconv.ParseBool(q.Get("path-style")); pathStyle {
			container, prefix, _ := strings.Cut(strings.TrimPrefix(u.Path, "/"), "/")
			if container == "" {
				return nil, nil, fmt.Errorf("path-style swift URL %s has no container", utils.RemovePassword(uri))
			}
			endpoint += "/" + url.PathEscape(container)
			u.Path = "/" + prefix
		}
		q.Del("path-style")
		if len(q) > 0 {
			endpoint += "?" + q.Encode()
		}
	}

	store, err := object.CreateStorage(name, endpoint, accessKey, secretKey, token)
	dirStore := store
	var nfsPrefixed bool
	if name == "nfs" && err != nil {
		p := u.Path
		for err != nil && strings.Contains(err.Error(), "MNT3ERR_NOENT") {
			p = filepath.Dir(p)
			store, err = object.CreateStorage(name, u.Host+p, accessKey, secretKey, token)
		}
		if err == nil {
			store = object.WithRetry(store)
			store, dirStore = withPrefixAndDir(store, u.Path[len(p):])
			nfsPrefixed = true
		}
	}
	if err != nil {
		return nil, nil, fmt.Errorf("create %s %s: %s", name, endpoint, err)
	}
	// jfs retries in its own chunk store
	if name != "jfs" && !nfsPrefixed {
		store = object.WithRetry(store)
		dirStore = store
	}

	if conf.Links {
		if !store.Limits().SupportSymlink {
			logger.Warnf("storage %q does not support symlink, ignore it", utils.RemovePassword(uri))
			conf.Links = false
		}
	}

	if conf.Perms {
		if !store.Limits().IsFileSystem {
			logger.Warnf("%q is not a file system, can not preserve permissions", store)
			conf.Perms = false
		}
	}
	switch name {
	case "file":
		if !strings.HasSuffix(endpoint, "/") {
			dir := strings.TrimRight(path.Clean(path.Dir(endpoint)), "/") + "/"
			if dirStore, err = object.CreateStorage(name, dir, accessKey, secretKey, token); err != nil {
				return nil, nil, fmt.Errorf("create %s %s: %s", name, dir, err)
			}
			dirStore = object.WithRetry(dirStore)
		}
	case "nfs":
	case "minio":
		if strings.Count(u.Path, "/") > 1 {
			// skip bucket name
			store, dirStore = withPrefixAndDir(store, strings.SplitN(u.Path[1:], "/", 2)[1])
		}
	case "s3":
		if isS3PathTypeUrl && strings.Count(u.Path, "/") > 1 {
			store, dirStore = withPrefixAndDir(store, strings.SplitN(u.Path[1:], "/", 2)[1])
		} else if len(u.Path) > 1 {
			store, dirStore = withPrefixAndDir(store, u.Path[1:])
		}
	default:
		if len(u.Path) > 1 {
			store, dirStore = withPrefixAndDir(store, u.Path[1:])
		}
	}
	object.InitStorageTiers(store, object.NewTiers(""))
	return store, dirStore, nil
}

func isS3PathType(endpoint string) bool {
	//localhost[:8080] 127.0.0.1[:8080]  s3.ap-southeast-1.amazonaws.com[:8080] s3-ap-southeast-1.amazonaws.com[:8080]
	//br-xxx.storage.c-1.us-east-2.aws.neon.tech (Neon Object Storage only supports path-style)
	pattern := `^((localhost)|(s3[.-].*\.amazonaws\.com)|([^.]+\.storage\.[^.]+\.[^.]+\.aws\.neon\.tech)|((1\d{2}|2[0-4]\d|25[0-5]|[1-9]\d|[1-9])\.((1\d{2}|2[0-4]\d|25[0-5]|[1-9]\d|\d)\.){2}(1\d{2}|2[0-4]\d|25[0-5]|[1-9]\d|\d)))?(:\d*)?$`
	return regexp.MustCompile(pattern).MatchString(endpoint)
}

func wrapSyncEncryptedStore(store object.ObjectStorage, keyPath, passphraseEnv, mode, algo string) (object.ObjectStorage, error) {
	if keyPath == "" {
		return store, nil
	}

	privKey, err := object.ParseRsaPrivateKeyFromPath(keyPath, os.Getenv(passphraseEnv))
	if err != nil {
		if errors.Is(err, object.ErrKeyNeedPasswd) {
			logger.Fatalf("%s key is password protected, please set %s environment variable", mode, passphraseEnv)
		}
		return nil, fmt.Errorf("load %s key: %w", mode, err)
	}

	encryptor, err := object.NewDataEncryptor(object.NewKeyEncryptor(privKey), algo)
	if err != nil {
		return nil, fmt.Errorf("create %sor: %w", mode, err)
	}

	return object.NewChunkedEncrypted(store, encryptor), nil
}

func loadClusterWorkerConfig(r io.Reader) (string, string, error) {
	src, dst, env, err := sync.ReadClusterWorkerConfig(r)
	if err != nil {
		return "", "", err
	}
	for key, value := range env {
		if err := os.Setenv(key, value); err != nil {
			return "", "", fmt.Errorf("set worker environment %q: %s", key, err)
		}
	}
	return src, dst, nil
}

func doSync(c *cli.Context) error {
	isWorker := c.String("manager") != ""
	var workerSrcURL, workerDstURL string
	if isWorker {
		var err error
		// need init before NewConfigFromCli, otherwise the env will not be applied(umask)
		workerSrcURL, workerDstURL, err = loadClusterWorkerConfig(os.Stdin)
		if err != nil {
			return fmt.Errorf("load worker config: %s", err)
		}
	}
	setup(c, 2)
	if c.IsSet("include") && !c.IsSet("exclude") {
		logger.Warnf("The include option needs to be used with the exclude option, otherwise the result of the current sync may not match your expectations")
	}
	config := sync.NewConfigFromCli(c)
	object.Register("jfs", func(endpoint, accessKey, secretKey, token string) (object.ObjectStorage, error) {
		return fs.NewJFS(endpoint, c.String("mountpoint"))
	})
	if config.Manager != "" {
		logger.Debugf("worker process start")
	}
	// Windows support `\` and `/` as its separator, Unix only use `/`
	srcURL, dstURL := c.Args().Get(0), c.Args().Get(1)
	if isWorker {
		srcURL, dstURL = workerSrcURL, workerDstURL
	} else {
		config.SetClusterStorage(srcURL, dstURL)
	}
	removePassword(srcURL, dstURL)
	if runtime.GOOS == "windows" {
		if !strings.Contains(srcURL, "://") {
			srcURL = strings.ReplaceAll(srcURL, "\\", "/")
		}
		if !strings.Contains(dstURL, "://") {
			dstURL = strings.ReplaceAll(dstURL, "\\", "/")
		}
	}
	if hasTrailingSlash(srcURL) != hasTrailingSlash(dstURL) {
		logger.Fatalf("SRC and DST should both end with path separator or not!")
	}
	src, err := createSyncStorage(srcURL, config)
	if err != nil {
		return err
	}
	dst, ckptDst, err := createSyncStorageWithDir(dstURL, config)
	if err != nil {
		return err
	}
	defer func() {
		object.Shutdown(src)
		object.Shutdown(dst)
	}()
	if config.StorageClass != "" {
		object.InitStorageTiers(dst, object.NewTiers(config.StorageClass))
	}
	src, err = wrapSyncEncryptedStore(src, c.String("decrypt-rsa-key"), "JFS_DECRYPT_RSA_PASSPHRASE", "decrypt", c.String("decrypt-algo"))
	if err != nil {
		return err
	}
	if config.EnableCheckpoint && config.Manager == "" && ckptDst != dst {
		// ckptDst shares the underlying storage with dst, so only wrap encryption here.
		if config.CheckpointStorage, err = wrapSyncEncryptedStore(ckptDst, c.String("encrypt-rsa-key"), "JFS_ENCRYPT_RSA_PASSPHRASE", "encrypt", c.String("encrypt-algo")); err != nil {
			return err
		}
	}
	dst, err = wrapSyncEncryptedStore(dst, c.String("encrypt-rsa-key"), "JFS_ENCRYPT_RSA_PASSPHRASE", "encrypt", c.String("encrypt-algo"))
	if err != nil {
		return err
	}

	if config.Manager == "" && !config.Dry {
		var srcPath, dstPath string
		if strings.HasPrefix(src.String(), "file://") {
			srcPath = src.String()
		}
		if strings.HasPrefix(dst.String(), "file://") {
			dstPath = dst.String()
		}
		srcPath = utils.RemovePassword(srcPath)
		dstPath = utils.RemovePassword(dstPath)
		registry := prometheus.NewRegistry()
		config.Registerer = prometheus.WrapRegistererWithPrefix("juicefs_sync_",
			prometheus.WrapRegistererWith(prometheus.Labels{"cmd": "sync", "pid": strconv.Itoa(os.Getpid())}, registry))
		config.Registerer.MustRegister(collectors.NewProcessCollector(collectors.ProcessCollectorOpts{}))
		config.Registerer.MustRegister(collectors.NewGoCollector())
		object.InitMetrics(config.Registerer)
		metricsAddr := exposeMetrics(c, config.Registerer, registry)
		if c.IsSet("consul") {
			metadata := make(map[string]string)
			metadata["src"] = srcPath
			metadata["dst"] = dstPath
			metadata["pid"] = strconv.Itoa(os.Getpid())
			metric.RegisterToConsul(c.String("consul"), metricsAddr, metadata)
		}
	}
	return sync.Sync(src, dst, config)
}
