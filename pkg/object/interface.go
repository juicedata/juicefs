/*
 * JuiceFS, Copyright 2020 Juicedata, Inc.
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

type Object interface {
	Key() string
	Size() int64
	Mtime() time.Time
	IsDir() bool
	IsSymlink() bool
	StorageClass() string
	Status() string
}

type obj struct {
	key    string
	size   int64
	mtime  time.Time
	isDir  bool
	sc     string
	status string
}

func (o *obj) Key() string          { return o.key }
func (o *obj) Size() int64          { return o.size }
func (o *obj) Mtime() time.Time     { return o.mtime }
func (o *obj) IsDir() bool          { return o.isDir }
func (o *obj) IsSymlink() bool      { return false }
func (o *obj) StorageClass() string { return o.sc }
func (o *obj) Status() string       { return o.status }

type MultipartUpload struct {
	MinPartSize int64
	MaxCount    int64
	UploadID    string
}

type Part struct {
	Num  int
	Size int
	ETag string
}

type PendingPart struct {
	Key      string
	UploadID string
	Created  time.Time
}

type Limits struct {
	IsSupportMultipartUpload bool
	IsSupportUploadPartCopy  bool
	PutInplace               bool
	IsFileSystem             bool
	SupportSymlink           bool
	MinPartSize              int64
	MaxPartSize              int64
	MaxPartCount             int64
}

// ObjectStorage is the interface for object storage.
// all of these API should be idempotent.
type ObjectStorage interface {
	// Description of the object storage.
	String() string
	// Limits of the object storage.
	Limits() Limits
	// Create the bucket if not existed.
	Create(ctx context.Context) error
	// Get the data for the given object specified by key.
	Get(ctx context.Context, key string, off, limit int64, getters ...AttrGetter) (io.ReadCloser, error)
	// Put data read from a reader to an object specified by key.
	Put(ctx context.Context, key string, in io.Reader, getters ...AttrGetter) error
	// Copy an object from src to dst.
	Copy(ctx context.Context, dst, src string) error
	// Delete a object.
	Delete(ctx context.Context, key string, getters ...AttrGetter) error

	// Head returns some information about the object or an error if not found.
	Head(ctx context.Context, key string) (Object, error)
	// List returns a list of objects using ListObjectV2.
	List(ctx context.Context, prefix, startAfter, token, delimiter string, limit int64, followLink bool) ([]Object, bool, string, error)
	// ListAll returns all the objects as a channel. The channel is closed when
	// the listing ends; a nil object received before that means the listing
	// failed and the result is incomplete.
	ListAll(ctx context.Context, prefix, marker string, followLink bool) (<-chan Object, error)

	// CreateMultipartUpload starts to upload a large object part by part.
	CreateMultipartUpload(ctx context.Context, key string) (*MultipartUpload, error)
	// UploadPart upload a part of an object.
	UploadPart(ctx context.Context, key string, uploadID string, num int, body []byte) (*Part, error)
	// UploadPartStream uploads a part of an object from a reader when supported.
	UploadPartStream(key string, uploadID string, num int, in io.Reader) (*Part, error)
	// UploadPartCopy Uploads a part by copying data from an existing object as data source.
	UploadPartCopy(ctx context.Context, key string, uploadID string, num int, srcKey string, off, size int64) (*Part, error)
	// AbortUpload abort a multipart upload.
	AbortUpload(ctx context.Context, key string, uploadID string)
	// CompleteUpload finish a multipart upload.
	CompleteUpload(ctx context.Context, key string, uploadID string, parts []*Part) error
	// ListUploads lists existing multipart uploads.
	ListUploads(ctx context.Context, marker string) ([]*PendingPart, string, error)
	// Restore restores an archived object to be available for read.
	Restore(ctx context.Context, key string, days int32) error

	// Chmod changes the mode of path on file-system storages.
	Chmod(path string, mode os.FileMode) error
	// Chown changes the owner and group of path on file-system storages.
	Chown(path, owner, group string) error
	// Chtimes updates the modification time of path when supported.
	Chtimes(path string, mtime time.Time) error
	// Symlink creates newName as a symbolic link to oldName when supported.
	Symlink(oldName, newName string) error
	// Readlink returns the destination of the named symbolic link when supported.
	Readlink(name string) (string, error)

	// InitTiers configures storage tiers when supported.
	InitTiers(init Tiers) error
	// GetTier returns the runtime tier for ctx when supported.
	GetTier(ctx context.Context) Tier
	// Shutdown releases resources held by the object storage.
	Shutdown()
}

func Shutdown(o ObjectStorage) {
	if o != nil {
		o.Shutdown()
	}
}
