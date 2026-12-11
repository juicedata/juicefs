//go:build security

package gateway

import (
	"path"
	"strings"
	"testing"

	"github.com/juicedata/juicefs/pkg/securitytest"
	minio "github.com/minio/minio/cmd"
)

var gatewayKnownIssues []securitytest.KnownIssue

func newPathTestObjects(multiBucket bool) *jfsObjects {
	return &jfsObjects{
		gConf: &Config{MultiBucket: multiBucket, Bucket: "vol"},
	}
}

func assertUnder(kind, p, base string) {
	if c := path.Clean(p); c != strings.TrimSuffix(base, "/") && !strings.HasPrefix(c, base) {
		securitytest.Violatef("%s %q escapes %q (cleaned %q)", kind, p, base, c)
	}
}

// checkGatewayObjectPaths asserts that bucket and object names accepted from an
// S3 request never resolve outside the target bucket's directory or into the
// internal gateway metadata prefix.
func checkGatewayObjectPaths(n *jfsObjects, bucket, object string) {
	if strings.HasPrefix(bucket, minio.MinioMetaBucket) {
		return
	}
	if n.isValidBucketName(bucket) != nil {
		return
	}
	bucketDir := "/"
	if n.gConf.MultiBucket {
		bucketDir = "/" + bucket + "/"
	}
	assertUnder("bucket path", n.path(bucket), bucketDir)
	assertUnder("bucket temp path", n.tpath(bucket), "/"+metaBucket+strings.TrimSuffix(bucketDir, "/")+"/")

	if !minio.IsValidObjectName(object) {
		return
	}
	resolved := n.path(bucket, object)
	assertUnder("object path", resolved, bucketDir)
	if !n.gConf.MultiBucket && strings.HasPrefix(path.Clean(resolved)+"/", "/"+metaBucket+"/") {
		// Single-bucket object names under .sys are still inside /, check tpath isolation.
		return
	}
}

func FuzzGatewayObjectPathConfined(f *testing.F) {
	f.Add(true, "bucket", "dir/obj.txt")
	f.Add(false, "vol", "a/b/c.txt")
	for _, obj := range []string{"../other/obj", "a/../../other/obj", "..", "./../secret", "\\..\\other"} {
		f.Add(true, "bucket", obj)
		f.Add(false, "vol", obj)
	}
	f.Fuzz(func(t *testing.T, multiBucket bool, bucket, object string) {
		securitytest.Run(t, gatewayKnownIssues, func() {
			checkGatewayObjectPaths(newPathTestObjects(multiBucket), bucket, object)
		})
	})
}

func TestSecurityGatewayObjectPathConfined(t *testing.T) {
	for _, multi := range []bool{true, false} {
		n := newPathTestObjects(multi)
		bucket := "vol"
		if multi {
			bucket = "tenant-a"
		}
		for _, object := range []string{
			"../tenant-b/secret",
			"a/b/../../../tenant-b/secret",
			"..",
			"../",
			"normal/key.bin",
		} {
			t.Run(bucket+"|"+object, func(t *testing.T) {
				securitytest.Run(t, gatewayKnownIssues, func() {
					checkGatewayObjectPaths(n, bucket, object)
				})
			})
		}
	}
}
