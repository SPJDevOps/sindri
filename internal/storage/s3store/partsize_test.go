package s3store

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/service/s3/types"

	"github.com/spj/sindri/internal/storage"
)

var partPlaceholder = types.CompletedPart{}

func TestPartSizeFor_KeepsEveryObjectUnderTheS3PartLimit(t *testing.T) {
	const mib, gib, tib = int64(1 << 20), int64(1 << 30), int64(1 << 40)
	tests := []struct {
		name string
		hint int64
	}{
		{"UnknownSize", -1},
		{"Empty", 0},
		{"Small", 3 * mib},
		{"FiveGiB", 5 * gib},
		{"JustUnderTheTargetParts", 70 * gib},
		{"AboveTheOldCeiling", 90 * gib},
		{"OneTiB", tib},
		{"FiveTiB", 5 * tib},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			size := partSizeFor(DefaultPartSize, tc.hint)
			if size < DefaultPartSize || size < MinPartSize {
				t.Fatalf("part size %d is below the configured %d", size, DefaultPartSize)
			}
			if tc.hint > 0 {
				if parts := (tc.hint + int64(size) - 1) / int64(size); parts > MaxParts {
					t.Errorf("%d bytes in parts of %d is %d parts, over S3's %d", tc.hint, size, parts, MaxParts)
				}
			}
			if tc.hint <= 70*gib && size != DefaultPartSize {
				t.Errorf("part size = %d, want the configured %d for %d bytes", size, DefaultPartSize, tc.hint)
			}
		})
	}
}

// TestThreshold_AnObjectOfUnknownSizeStillFitsInTenThousandParts walks the part
// sizes an unhinted upload would flush and checks they reach past the old 80 GB
// ceiling within S3's limit.
func TestThreshold_AnObjectOfUnknownSizeStillFitsInTenThousandParts(t *testing.T) {
	u := &upload{partSize: DefaultPartSize}
	var total int64
	for len(u.parts) < MaxParts {
		total += int64(u.threshold())
		u.parts = append(u.parts, partPlaceholder)
	}
	const gb = int64(1_000_000_000)
	if total < 400*gb {
		t.Fatalf("ten thousand parts hold %d bytes, want over 400 GB", total/gb)
	}
}

func TestThreshold_NeverExceedsTheLargestPartS3Takes(t *testing.T) {
	u := &upload{partSize: 4 << 30}
	for range 6 * growEvery {
		u.parts = append(u.parts, partPlaceholder)
	}
	if got := u.threshold(); got > maxPart {
		t.Fatalf("threshold = %d, over S3's largest part %d", got, int64(maxPart))
	}
}

func TestCreateUpload_LargePartsShareABoundedBufferBudgetAndOrdinaryUploadsNeverWait(t *testing.T) {
	s, err := New(t.Context(), Config{
		Bucket: "b", Region: "us-east-1", Endpoint: "http://127.0.0.1:1", UsePathStyle: true,
		AccessKeyID: "a", SecretAccessKey: "s", MaxBufferBytes: 200 << 20,
	})
	if err != nil {
		t.Fatal(err)
	}
	// A hint for 1 TiB makes parts of about 117 MiB, which no memory is allocated
	// for until bytes arrive; what is bounded is how many such uploads run at once.
	big := storage.WithSizeHint(t.Context(), 1<<40)
	first, err := s.CreateUpload(big)
	if err != nil {
		t.Fatalf("first large upload: %v", err)
	}
	// Ordinary uploads are not held up by it.
	for range 100 {
		if _, err := s.CreateUpload(t.Context()); err != nil {
			t.Fatalf("an ordinary upload waited: %v", err)
		}
	}
	waiting, cancel := context.WithTimeout(big, 100*time.Millisecond)
	defer cancel()
	if _, err := s.CreateUpload(waiting); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("a second large upload over the budget = %v, want it to wait until its context ends", err)
	}
	if err := s.AbortUpload(t.Context(), first); err != nil {
		t.Fatal(err)
	}
	if _, err := s.CreateUpload(big); err != nil {
		t.Fatalf("a large upload after the first ended: %v", err)
	}
}
