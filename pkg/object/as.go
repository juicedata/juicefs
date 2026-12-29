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
	"context"
	"io"
	"os"
	"time"
)

type storageUnwrapper interface {
	Unwrap() ObjectStorage
}

// capRule describes which key- or payload-transforming wrappers a capability
// may pass through, and how to rebind it to the accumulated key prefix.
type capRule struct {
	acrossPrefix           bool
	acrossChunkedEncrypted bool
	acrossEncrypted        bool
	withPrefix             func(v any, prefix string) any
}

func ruleOf[T any]() capRule {
	switch any((*T)(nil)).(type) {
	case *KeyLookup:
		return capRule{acrossPrefix: true,
			withPrefix: func(v any, p string) any { return &prefixedLookup{v.(KeyLookup), p} }}
	case *FileSystem:
		return capRule{acrossPrefix: true, acrossChunkedEncrypted: true,
			withPrefix: func(v any, p string) any { return &prefixedFS{fs: v.(FileSystem), prefix: p} }}
	case *MtimeChanger:
		return capRule{acrossPrefix: true, acrossChunkedEncrypted: true,
			withPrefix: func(v any, p string) any { return &prefixedMtime{mc: v.(MtimeChanger), prefix: p} }}
	case *SupportSymlink:
		return capRule{acrossPrefix: true, acrossChunkedEncrypted: true,
			withPrefix: func(v any, p string) any { return &prefixedSymlink{sl: v.(SupportSymlink), prefix: p} }}
	case *SupportUploadPartStream:
		return capRule{acrossPrefix: true,
			withPrefix: func(v any, p string) any {
				return &prefixedUploadPartStream{ups: v.(SupportUploadPartStream), prefix: p}
			}}
	case *SupportTier, *Shutdownable, **withRetry:
		return capRule{acrossPrefix: true, acrossChunkedEncrypted: true, acrossEncrypted: true}
	}
	return capRule{}
}

// As returns the outermost layer in o's wrapper chain that implements T,
// applying any accumulated key prefixes and respecting wrapper boundaries.
//
// Passthrough wrappers that do not alter keys or payload layout should
// implement Unwrap() ObjectStorage.
func As[T any](o ObjectStorage) (T, bool) {
	rule := ruleOf[T]()
	var prefix string
	for o != nil {
		if v, ok := o.(T); ok {
			if prefix != "" && rule.withPrefix != nil {
				return rule.withPrefix(v, prefix).(T), true
			}
			return v, true
		}
		var pass bool
		switch t := o.(type) {
		case *withPrefix:
			pass, prefix, o = rule.acrossPrefix, t.prefix+prefix, t.os
		case *chunkedEncrypted:
			pass, o = rule.acrossChunkedEncrypted, t.ObjectStorage
		case *encrypted:
			pass, o = rule.acrossEncrypted, t.ObjectStorage
		case storageUnwrapper:
			pass, o = true, t.Unwrap()
		}
		if !pass {
			break
		}
	}
	var zero T
	return zero, false
}

type prefixedLookup struct {
	lookup KeyLookup
	prefix string
}

func (p *prefixedLookup) Lookup(ctx context.Context, key string, follow bool) (Object, error) {
	o, err := p.lookup.Lookup(ctx, p.prefix+key, follow)
	if err != nil || o == nil {
		return nil, err
	}
	return updateKey(o, p.prefix), nil
}

type prefixedFS struct {
	fs     FileSystem
	prefix string
}

func (p *prefixedFS) Chmod(path string, mode os.FileMode) error {
	return p.fs.Chmod(p.prefix+path, mode)
}

func (p *prefixedFS) Chown(path, owner, group string) error {
	return p.fs.Chown(p.prefix+path, owner, group)
}

func (p *prefixedFS) Chtimes(path string, mtime time.Time) error {
	return p.fs.Chtimes(p.prefix+path, mtime)
}

type prefixedMtime struct {
	mc     MtimeChanger
	prefix string
}

func (p *prefixedMtime) Chtimes(path string, mtime time.Time) error {
	return p.mc.Chtimes(p.prefix+path, mtime)
}

type prefixedSymlink struct {
	sl     SupportSymlink
	prefix string
}

func (p *prefixedSymlink) Symlink(oldName, newName string) error {
	return p.sl.Symlink(oldName, p.prefix+newName)
}

func (p *prefixedSymlink) Readlink(name string) (string, error) {
	return p.sl.Readlink(p.prefix + name)
}

type prefixedUploadPartStream struct {
	ups    SupportUploadPartStream
	prefix string
}

func (p *prefixedUploadPartStream) UploadPartStream(key string, uploadID string, num int, in io.Reader) (*Part, error) {
	return p.ups.UploadPartStream(p.prefix+key, uploadID, num, in)
}
