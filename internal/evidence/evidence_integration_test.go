//go:build integration

package evidence_test

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/spj/sindri/internal/cas"
	"github.com/spj/sindri/internal/db"
	"github.com/spj/sindri/internal/evidence"
	"github.com/spj/sindri/internal/model"
	"github.com/spj/sindri/internal/storage/memstore"
	"github.com/spj/sindri/internal/testsupport"
)

func TestAttach_MetadataRoundTripsAndDefaultsToEmpty(t *testing.T) {
	database := testsupport.MigratedDB(t)
	store := cas.New(memstore.New(), cas.WithReserver(db.NewBlobReserver(database, "memory")))
	svc := evidence.New(database, store, "memory")

	subject := model.NewDigest(model.AlgorithmSHA256, make([]byte, 32))
	if _, err := database.Queries().UpsertBlob(t.Context(), db.UpsertBlobParams{
		Digest: subject.String(), Size: 1, StorageBackend: "memory",
	}); err != nil {
		t.Fatalf("UpsertBlob: %v", err)
	}
	if err := database.Queries().UpsertSubject(t.Context(), db.UpsertSubjectParams{
		Digest: subject.String(), Size: 1, Kind: string(model.SubjectKindFile),
	}); err != nil {
		t.Fatalf("UpsertSubject: %v", err)
	}

	for _, tt := range []struct {
		name, metadata, want string
	}{
		{name: "NilStoresEmptyObject", metadata: "", want: `{}`},
		{name: "ObjectIsStored", metadata: `{"producer":"sindri","coverage":"image"}`, want: `{"coverage":"image","producer":"sindri"}`},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ev, err := svc.Attach(t.Context(), evidence.AttachParams{
				Subject: subject, Type: model.EvidenceType("sbom"), Body: strings.NewReader(tt.name),
				Size: -1, Actor: "system:scanner", Metadata: json.RawMessage(tt.metadata),
			})
			if err != nil {
				t.Fatalf("Attach: %v", err)
			}
			list, err := svc.List(t.Context(), subject, everyRepo)
			if err != nil {
				t.Fatalf("List: %v", err)
			}
			var got json.RawMessage
			for _, e := range list {
				if e.ID == ev.ID {
					got = e.Metadata
				}
			}
			var a, b any
			if json.Unmarshal(got, &a) != nil || json.Unmarshal([]byte(tt.want), &b) != nil || !jsonEqual(a, b) {
				t.Fatalf("listed metadata = %s, want %s", got, tt.want)
			}
		})
	}
}

func jsonEqual(a, b any) bool {
	x, _ := json.Marshal(a)
	y, _ := json.Marshal(b)
	return string(x) == string(y)
}

func TestAttach_InTxErrorRollsBackTheEvidenceRow(t *testing.T) {
	database := testsupport.MigratedDB(t)
	store := cas.New(memstore.New(), cas.WithReserver(db.NewBlobReserver(database, "memory")))
	svc := evidence.New(database, store, "memory")

	subject := model.NewDigest(model.AlgorithmSHA256, []byte("0123456789abcdef0123456789abcdef"))
	if _, err := database.Queries().UpsertBlob(t.Context(), db.UpsertBlobParams{
		Digest: subject.String(), Size: 1, StorageBackend: "memory",
	}); err != nil {
		t.Fatalf("UpsertBlob: %v", err)
	}
	if err := database.Queries().UpsertSubject(t.Context(), db.UpsertSubjectParams{
		Digest: subject.String(), Size: 1, Kind: string(model.SubjectKindFile),
	}); err != nil {
		t.Fatalf("UpsertSubject: %v", err)
	}

	boom := errors.New("hook failed")
	var seen evidence.Evidence
	_, err := svc.Attach(t.Context(), evidence.AttachParams{
		Subject: subject, Type: model.EvidenceType("sbom"), Body: strings.NewReader("doc"),
		Size: -1, Actor: "system:scanner",
		InTx: func(_ context.Context, _ *db.Queries, ev evidence.Evidence) error {
			seen = ev
			return boom
		},
	})
	if !errors.Is(err, boom) {
		t.Fatalf("Attach error = %v, want it to wrap the hook's error", err)
	}
	if seen.ID == "" {
		t.Error("hook did not receive the inserted evidence")
	}
	list, err := svc.List(t.Context(), subject, everyRepo)
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(list) != 0 {
		t.Errorf("evidence rows after a failed hook = %d, want 0", len(list))
	}

	var hooked bool
	ev, err := svc.Attach(t.Context(), evidence.AttachParams{
		Subject: subject, Type: model.EvidenceType("sbom"), Body: strings.NewReader("doc"),
		Size: -1, Actor: "system:scanner",
		InTx: func(_ context.Context, q *db.Queries, ev evidence.Evidence) error { hooked = true; return nil },
	})
	if err != nil || !hooked {
		t.Fatalf("Attach with a passing hook: %v (hooked=%v)", err, hooked)
	}
	if list, _ = svc.List(t.Context(), subject, everyRepo); len(list) != 1 || list[0].ID != ev.ID {
		t.Errorf("evidence rows after a passing hook = %d, want 1", len(list))
	}
}

// everyRepo reads every repository: these tests are about the documents, not
// about who may see a repository's verifications.
func everyRepo(context.Context, uuid.UUID) (bool, error) { return true, nil }
