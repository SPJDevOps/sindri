//go:build integration

package storage_test

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"

	"github.com/spj/sindri/internal/storage"
	"github.com/spj/sindri/internal/storage/fsstore"
	"github.com/spj/sindri/internal/storage/s3store"
	"github.com/spj/sindri/internal/storage/storagetest"
	"github.com/spj/sindri/internal/testsupport"
)

// TestBlobStore_Conformance is the gate for milestone M1: one suite, run once
// per backend.
//
// "Choosing between them is configuration, never a code path"
// (ARCHITECTURE.md section 6) is a claim this test is the whole evidence for.
// Do not fork it into a per-backend suite: two suites drift, and the drift is
// invisible until a backend swap breaks a production registry.
func TestBlobStore_Conformance(t *testing.T) {
	minio := testsupport.StartMinIO(t)

	openFS := func(t *testing.T, root string) storage.BlobStore {
		s, err := fsstore.New(root)
		if err != nil {
			t.Fatalf("fsstore.New: %v", err)
		}
		return s
	}
	openS3With := func(t *testing.T, prefix string, copyThreshold int64) storage.BlobStore {
		cfg := minio.Config(prefix)
		cfg.CopyThreshold = copyThreshold
		s, err := s3store.New(t.Context(), cfg)
		if err != nil {
			t.Fatalf("s3store.New: %v", err)
		}
		return s
	}
	openS3 := func(t *testing.T, prefix string) storage.BlobStore { return openS3With(t, prefix, 0) }
	// A copy threshold under the suite's large blobs, so that committing one takes
	// the multipart copy an object over 5 GiB needs (SIN-131): CopyObject refuses
	// a larger source, and the suite cannot afford a 5 GiB blob per run.
	openS3MultipartCopy := func(t *testing.T, prefix string) storage.BlobStore { return openS3With(t, prefix, 6<<20) }

	backends := []struct {
		name     string
		newStore storagetest.NewStoreFunc
		reopen   storagetest.ReopenFunc
		peers    storagetest.PeersFunc
	}{
		{
			name:     "Filesystem",
			newStore: func(t *testing.T) storage.BlobStore { return openFS(t, t.TempDir()) },
			reopen: func(t *testing.T) (storage.BlobStore, func() storage.BlobStore) {
				root := t.TempDir()
				return openFS(t, root), func() storage.BlobStore { return openFS(t, root) }
			},
			peers: func(t *testing.T) (storage.BlobStore, storage.BlobStore) {
				root := t.TempDir()
				return openFS(t, root), openFS(t, root)
			},
		},
		{
			name: "S3",
			// One container, one prefix per case, so the cases stay
			// independent without paying for a container each.
			newStore: func(t *testing.T) storage.BlobStore { return openS3(t, prefixFor(t)) },
			reopen: func(t *testing.T) (storage.BlobStore, func() storage.BlobStore) {
				prefix := prefixFor(t)
				return openS3(t, prefix), func() storage.BlobStore {
					return openS3(t, prefix)
				}
			},
			peers: func(t *testing.T) (storage.BlobStore, storage.BlobStore) {
				prefix := prefixFor(t)
				return openS3(t, prefix), openS3(t, prefix)
			},
		},
		{
			name:     "S3WithMultipartCopy",
			newStore: func(t *testing.T) storage.BlobStore { return openS3MultipartCopy(t, prefixFor(t)) },
			reopen: func(t *testing.T) (storage.BlobStore, func() storage.BlobStore) {
				prefix := prefixFor(t)
				return openS3MultipartCopy(t, prefix), func() storage.BlobStore { return openS3MultipartCopy(t, prefix) }
			},
			peers: func(t *testing.T) (storage.BlobStore, storage.BlobStore) {
				prefix := prefixFor(t)
				return openS3MultipartCopy(t, prefix), openS3MultipartCopy(t, prefix)
			},
		},
	}

	for _, backend := range backends {
		t.Run(backend.name, func(t *testing.T) {
			storagetest.RunSuite(t, backend.newStore, storagetest.WithReopen(backend.reopen), storagetest.WithPeers(backend.peers))
		})
	}
}

var prefixCounter int

func prefixFor(t *testing.T) string {
	t.Helper()
	prefixCounter++
	return fmt.Sprintf("case-%d", prefixCounter)
}

// TestS3Store_PurgeAbortsAnAbandonedMultipartCopy: a multipart copy that died
// half way leaves an open multipart upload on the content addressed key, which
// holds storage until aborted. The purge that reaches staging leftovers reaches
// it too.
func TestS3Store_PurgeAbortsAnAbandonedMultipartCopy(t *testing.T) {
	minio := testsupport.StartMinIO(t)
	cfg := minio.Config("orphans")
	s, err := s3store.New(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	awsCfg, err := awsconfig.LoadDefaultConfig(t.Context(), awsconfig.WithRegion("us-east-1"),
		awsconfig.WithCredentialsProvider(credentials.NewStaticCredentialsProvider(cfg.AccessKeyID, cfg.SecretAccessKey, "")))
	if err != nil {
		t.Fatal(err)
	}
	client := s3.NewFromConfig(awsCfg, func(o *s3.Options) { o.BaseEndpoint = aws.String(cfg.Endpoint); o.UsePathStyle = true })
	key := "orphans/blobs/sha256/ab/cd/" + strings.Repeat("ab", 32)
	if _, err := client.CreateMultipartUpload(t.Context(), &s3.CreateMultipartUploadInput{Bucket: aws.String(cfg.Bucket), Key: aws.String(key)}); err != nil {
		t.Fatal(err)
	}
	open := func() int {
		out, err := client.ListMultipartUploads(t.Context(), &s3.ListMultipartUploadsInput{Bucket: aws.String(cfg.Bucket)})
		if err != nil {
			t.Fatal(err)
		}
		return len(out.Uploads)
	}
	if open() != 1 {
		t.Fatal("the orphan was not created")
	}
	if n, err := s.PurgeUploads(t.Context(), time.Now().Add(-time.Hour), nil); err != nil || n != 0 || open() != 1 {
		t.Fatalf("a recent orphan was purged: %d, %v", n, err)
	}
	if _, err := s.PurgeUploads(t.Context(), time.Now().Add(time.Hour), nil); err != nil {
		t.Fatal(err)
	}
	if open() != 0 {
		t.Fatal("the abandoned multipart copy survived the purge")
	}
}
