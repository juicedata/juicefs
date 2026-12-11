/*
 * JuiceFS, Copyright 2026 Juicedata, Inc.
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

package object

import (
	"net/url"
	"strings"
)

// SplitBucketPrefix splits an optional key prefix off a path-style S3 bucket URL.
func SplitBucketPrefix(storage, bucket string) (string, string) {
	if !strings.EqualFold(storage, "s3") {
		return bucket, ""
	}
	schemeEnd := strings.Index(bucket, "://")
	if schemeEnd <= 0 {
		return bucket, ""
	}
	scheme := bucket[:schemeEnd]
	if !strings.EqualFold(scheme, "http") && !strings.EqualFold(scheme, "https") {
		return bucket, ""
	}
	rest := bucket[schemeEnd+3:]
	suffix := ""
	if q := strings.IndexAny(rest, "?#"); q >= 0 {
		suffix = rest[q:]
		rest = rest[:q]
	}
	hostEnd := strings.IndexByte(rest, '/')
	if hostEnd <= 0 {
		return bucket, ""
	}
	host := rest[:hostEnd]
	path := strings.TrimRight(rest[hostEnd+1:], "/")
	parts := strings.SplitN(path, "/", 2)
	if len(parts) < 2 || parts[0] == "" {
		return bucket, ""
	}
	prefix := strings.Trim(parts[1], "/")
	if prefix == "" {
		return bucket, ""
	}
	if unescaped, err := url.PathUnescape(prefix); err == nil {
		prefix = strings.Trim(unescaped, "/")
		if prefix == "" {
			return bucket, ""
		}
	}
	return bucket[:schemeEnd+3] + host + "/" + parts[0] + suffix, prefix
}
