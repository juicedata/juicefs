//go:build !noibmcos
// +build !noibmcos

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
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"sort"
	"strings"
	"time"

	"github.com/IBM/ibm-cos-sdk-go/aws"
	"github.com/IBM/ibm-cos-sdk-go/aws/awserr"
	"github.com/IBM/ibm-cos-sdk-go/aws/credentials/ibmiam"
	"github.com/IBM/ibm-cos-sdk-go/aws/request"
	"github.com/IBM/ibm-cos-sdk-go/aws/session"
	"github.com/IBM/ibm-cos-sdk-go/service/s3"
	"github.com/juicedata/juicefs/pkg/utils"
	"github.com/pkg/errors"
)

type ibmcos struct {
	bucket string
	s3     *s3.S3
	tierStorage
}

func (s *ibmcos) String() string {
	return fmt.Sprintf("ibmcos://%s/", s.bucket)
}

func (s *ibmcos) Create(ctx context.Context) error {
	input := &s3.CreateBucketInput{Bucket: &s.bucket}
	// https://cloud.ibm.com/docs/cloud-object-storage?topic=cloud-object-storage-classes&code=go

	if sc := s.tiers[0].Sc; sc != "" {
		input.CreateBucketConfiguration = &s3.CreateBucketConfiguration{
			LocationConstraint: &sc,
		}
	}
	_, err := s.s3.CreateBucket(input)
	if err != nil && isExists(err) {
		err = nil
	}
	return err
}

func (s *ibmcos) Limits() Limits {
	return Limits{
		IsSupportMultipartUpload: true,
		MinPartSize:              5 << 20,
		MaxPartSize:              5 << 30,
		MaxPartCount:             10000,
	}
}

func (s *ibmcos) Get(ctx context.Context, key string, off, limit int64, getters ...AttrGetter) (io.ReadCloser, error) {
	params := &s3.GetObjectInput{Bucket: &s.bucket, Key: &key}
	if off > 0 || limit > 0 {
		var r string
		if limit > 0 {
			r = fmt.Sprintf("bytes=%d-%d", off, off+limit-1)
		} else {
			r = fmt.Sprintf("bytes=%d-", off)
		}
		params.Range = &r
	}
	var reqID string
	resp, err := s.s3.GetObjectWithContext(ctx, params, request.WithGetResponseHeader(s3RequestIDKey, &reqID))
	attrs := ApplyGetters(getters...)
	attrs.SetRequestID(reqID)
	if err != nil {
		return nil, err
	}
	if resp.StorageClass != nil {
		attrs.SetStorageClass(*resp.StorageClass)
	}
	return resp.Body, nil
}

func (s *ibmcos) Restore(ctx context.Context, key string, days int32) error {
	_, err := s.s3.RestoreObject(&s3.RestoreObjectInput{
		Bucket:         aws.String(s.bucket),
		Key:            aws.String(key),
		RestoreRequest: &s3.RestoreRequest{Days: aws.Int64(int64(days))},
	})
	return err
}

func (s *ibmcos) Put(ctx context.Context, key string, in io.Reader, getters ...AttrGetter) error {
	t := s.getRuntimeTier(ctx)
	var body io.ReadSeeker
	if b, ok := in.(io.ReadSeeker); ok {
		body = b
	} else {
		data, err := io.ReadAll(in)
		if err != nil {
			return err
		}
		body = bytes.NewReader(data)
	}
	mimeType := utils.GuessMimeType(key)
	params := &s3.PutObjectInput{
		Bucket:      &s.bucket,
		Key:         &key,
		Body:        body,
		ContentType: &mimeType,
	}
	if t.Sc != "" {
		params.SetStorageClass(t.Sc)
	}
	if t.encodedTag != "" {
		params.Tagging = aws.String(t.encodedTag)
	}
	var reqID string
	_, err := s.s3.PutObjectWithContext(ctx, params, request.WithGetResponseHeader(s3RequestIDKey, &reqID))
	attrs := ApplyGetters(getters...)
	attrs.SetRequestID(reqID).SetStorageClass(t.Sc)
	return err
}

func (s *ibmcos) Copy(ctx context.Context, dst, src string) error {
	t := s.getRuntimeTier(ctx)
	sc := getOrDefaultScValue(t.Sc, DefaultStorageClass)
	src = encodeCopySource(s.bucket, src)
	params := &s3.CopyObjectInput{
		Bucket:     &s.bucket,
		Key:        &dst,
		CopySource: &src,
	}
	params.SetStorageClass(sc)
	if t.encodedTag != "" {
		params.SetTaggingDirective(s3.TaggingDirectiveReplace)
		params.SetTagging(t.encodedTag)
	}
	_, err := s.s3.CopyObjectWithContext(ctx, params)
	return err
}

func (s *ibmcos) Head(ctx context.Context, key string) (Object, error) {
	param := s3.HeadObjectInput{
		Bucket: &s.bucket,
		Key:    &key,
	}
	r, err := s.s3.HeadObjectWithContext(ctx, &param)
	if err != nil {
		if e, ok := err.(awserr.RequestFailure); ok && e.StatusCode() == http.StatusNotFound {
			err = os.ErrNotExist
		}
		return nil, err
	}
	return &obj{
		key,
		aws.Int64Value(r.ContentLength),
		aws.TimeValue(r.LastModified),
		strings.HasSuffix(key, "/"),
		aws.StringValue(r.StorageClass),
		aws.StringValue(r.Restore),
	}, nil
}

func (s *ibmcos) Delete(ctx context.Context, key string, getters ...AttrGetter) error {
	param := s3.DeleteObjectInput{
		Bucket: &s.bucket,
		Key:    &key,
	}
	var reqID string
	_, err := s.s3.DeleteObjectWithContext(ctx, &param, request.WithGetResponseHeader(s3RequestIDKey, &reqID))
	attrs := ApplyGetters(getters...)
	attrs.SetRequestID(reqID)
	return err
}

func (s *ibmcos) List(ctx context.Context, prefix, start, token, delimiter string, limit int64, followLink bool) ([]Object, bool, string, error) {
	param := s3.ListObjectsInput{
		Bucket:       &s.bucket,
		Prefix:       &prefix,
		Marker:       &start,
		MaxKeys:      &limit,
		EncodingType: aws.String("url"),
	}
	if delimiter != "" {
		param.Delimiter = &delimiter
	}
	resp, err := s.s3.ListObjectsWithContext(ctx, &param)
	if err != nil {
		return nil, false, "", err
	}
	n := len(resp.Contents)
	objs := make([]Object, n)
	for i := 0; i < n; i++ {
		o := resp.Contents[i]
		rawKey := aws.StringValue(o.Key)
		oKey, err := decodeKey(rawKey, resp.EncodingType)
		if err != nil {
			return nil, false, "", errors.WithMessagef(err, "failed to decode key %s", rawKey)
		}
		objs[i] = &obj{
			oKey,
			aws.Int64Value(o.Size),
			aws.TimeValue(o.LastModified),
			strings.HasSuffix(oKey, "/"),
			aws.StringValue(o.StorageClass),
			"",
		}
	}
	if delimiter != "" {
		for _, p := range resp.CommonPrefixes {
			rawPrefix := aws.StringValue(p.Prefix)
			prefix, err := decodeKey(rawPrefix, resp.EncodingType)
			if err != nil {
				return nil, false, "", errors.WithMessagef(err, "failed to decode commonPrefixes %s", rawPrefix)
			}
			objs = append(objs, &obj{prefix, 0, time.Unix(0, 0), true, "", ""})
		}
		sort.Slice(objs, func(i, j int) bool { return objs[i].Key() < objs[j].Key() })
	}
	return objs, aws.BoolValue(resp.IsTruncated), aws.StringValue(resp.NextMarker), nil
}

func (s *ibmcos) ListAll(ctx context.Context, prefix, marker string, followLink bool) (<-chan Object, error) {
	return nil, notSupported
}

func (s *ibmcos) CreateMultipartUpload(ctx context.Context, key string) (*MultipartUpload, error) {
	params := &s3.CreateMultipartUploadInput{
		Bucket: &s.bucket,
		Key:    &key,
	}
	if s.tiers[0].Sc != "" {
		params.SetStorageClass(s.tiers[0].Sc)
	}
	resp, err := s.s3.CreateMultipartUploadWithContext(ctx, params)
	if err != nil {
		return nil, err
	}
	uploadID := aws.StringValue(resp.UploadId)
	if uploadID == "" {
		return nil, fmt.Errorf("ibmcos: CreateMultipartUpload returned empty UploadId for %s", key)
	}
	return &MultipartUpload{UploadID: uploadID, MinPartSize: 5 << 20, MaxCount: 10000}, nil
}

func (s *ibmcos) UploadPart(ctx context.Context, key string, uploadID string, num int, body []byte) (*Part, error) {
	n := int64(num)
	params := &s3.UploadPartInput{
		Bucket:     &s.bucket,
		Key:        &key,
		UploadId:   &uploadID,
		Body:       bytes.NewReader(body),
		PartNumber: &n,
	}
	resp, err := s.s3.UploadPartWithContext(ctx, params)
	if err != nil {
		return nil, err
	}
	return &Part{Num: num, ETag: aws.StringValue(resp.ETag)}, nil
}

func (s *ibmcos) UploadPartCopy(ctx context.Context, key string, uploadID string, num int, srcKey string, off, size int64) (*Part, error) {
	return nil, notSupported
}

func (s *ibmcos) AbortUpload(ctx context.Context, key string, uploadID string) {
	params := &s3.AbortMultipartUploadInput{
		Bucket:   &s.bucket,
		Key:      &key,
		UploadId: &uploadID,
	}
	_, _ = s.s3.AbortMultipartUploadWithContext(ctx, params)
}

func (s *ibmcos) CompleteUpload(ctx context.Context, key string, uploadID string, parts []*Part) error {
	var s3Parts []*s3.CompletedPart
	for i := range parts {
		n := new(int64)
		*n = int64(parts[i].Num)
		s3Parts = append(s3Parts, &s3.CompletedPart{ETag: &parts[i].ETag, PartNumber: n})
	}
	params := &s3.CompleteMultipartUploadInput{
		Bucket:          &s.bucket,
		Key:             &key,
		UploadId:        &uploadID,
		MultipartUpload: &s3.CompletedMultipartUpload{Parts: s3Parts},
	}
	_, err := s.s3.CompleteMultipartUploadWithContext(ctx, params)
	return err
}

func (s *ibmcos) ListUploads(ctx context.Context, marker string) ([]*PendingPart, string, error) {
	input := &s3.ListMultipartUploadsInput{
		Bucket:    aws.String(s.bucket),
		KeyMarker: aws.String(marker),
	}
	// FIXME: parsing time "2018-08-23T12:23:26.046+08:00" as "2006-01-02T15:04:05Z"
	result, err := s.s3.ListMultipartUploadsWithContext(ctx, input)
	if err != nil {
		return nil, "", err
	}
	parts := make([]*PendingPart, len(result.Uploads))
	for i, u := range result.Uploads {
		parts[i] = &PendingPart{aws.StringValue(u.Key), aws.StringValue(u.UploadId), aws.TimeValue(u.Initiated)}
	}
	return parts, aws.StringValue(result.NextKeyMarker), nil
}

func newIBMCOS(endpoint, apiKey, serviceInstanceID, token string) (ObjectStorage, error) {
	if !strings.Contains(endpoint, "://") {
		endpoint = fmt.Sprintf("https://%s", endpoint)
	}
	uri, err := url.ParseRequestURI(endpoint)
	if err != nil {
		return nil, fmt.Errorf("invalid endpoint %s: %w", endpoint, err)
	}
	hostParts := strings.Split(uri.Host, ".")
	if len(hostParts) < 3 || hostParts[0] == "" {
		return nil, fmt.Errorf("invalid endpoint %s: expected <bucket>.<service>.<region>...", endpoint)
	}
	bucket := hostParts[0]
	region := hostParts[2]
	authEndpoint := "https://iam.cloud.ibm.com/identity/token"
	serviceEndpoint := "https://" + strings.SplitN(uri.Host, ".", 2)[1]
	conf := aws.NewConfig().
		WithRegion(region).
		WithEndpoint(serviceEndpoint).
		WithCredentials(ibmiam.NewStaticCredentials(aws.NewConfig(),
			authEndpoint, apiKey, serviceInstanceID)).
		WithS3ForcePathStyle(defaultPathStyle())
	sess := session.Must(session.NewSession())
	sess.Handlers.Build.PushBack(request.MakeAddToUserAgentFreeFormHandler(UserAgent))
	client := s3.New(sess, conf)
	return &ibmcos{bucket: bucket, s3: client}, nil
}

func init() {
	Register("ibmcos", newIBMCOS)
}
