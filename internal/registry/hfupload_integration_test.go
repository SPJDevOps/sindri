//go:build integration

package registry_test

import (
	"bytes"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/spj/sindri/internal/cas"
	"github.com/spj/sindri/internal/model"
	"github.com/spj/sindri/internal/registry"
)

// ---- signing keys ----

func TestHFSigningKeys_TheFirstCallCreatesOneKeyAndEveryCallSeesIt(t *testing.T) {
	f := newHFFixture(t)
	a, err := f.reg.HFSigningKeys(t.Context())
	if err != nil || len(a) != 1 || len(a[0].Secret) < 32 || a[0].ID == "" {
		t.Fatalf("HFSigningKeys = %+v, %v, want one key with a secret", a, err)
	}
	b, err := f.reg.HFSigningKeys(t.Context())
	if err != nil || len(b) != 1 || b[0].ID != a[0].ID || !bytes.Equal(b[0].Secret, a[0].Secret) {
		t.Fatalf("a second call = %+v, %v, want the same key", b, err)
	}
}

func TestRotateHFSigningKey_KeepsThePreviousKeysForTheOverlapAndThenRemovesThem(t *testing.T) {
	f := newHFFixture(t)
	first, err := f.reg.HFSigningKeys(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	age := func(id string, by time.Duration) {
		t.Helper()
		if _, err := f.db.Pool().Exec(t.Context(), `UPDATE hf_signing_keys SET created_at = created_at - $2::bigint * interval '1 second' WHERE id = $1`, id, int64(by/time.Second)); err != nil {
			t.Fatal(err)
		}
	}
	ids := func() []string {
		keys, err := f.reg.HFSigningKeys(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		out := make([]string, len(keys))
		for i, k := range keys {
			out[i] = k.ID
		}
		return out
	}

	// A scheduled run leaves a young key alone.
	rot, err := f.reg.RotateHFSigningKey(t.Context(), false, registry.HFKeyRotateAfter)
	if err != nil || rot.Rotated || rot.KeyID != first[0].ID {
		t.Fatalf("a scheduled rotation of a young key = %+v, %v, want no rotation", rot, err)
	}
	// An administrator forces one, and the old key still verifies.
	rot, err = f.reg.RotateHFSigningKey(t.Context(), true, 0)
	if err != nil || !rot.Rotated || rot.KeyID == first[0].ID || rot.Keys != 2 || rot.Removed != 0 {
		t.Fatalf("a forced rotation = %+v, %v, want a second key and nothing removed", rot, err)
	}
	second := rot.KeyID
	if got := ids(); !slices.Equal(got, []string{second, first[0].ID}) {
		t.Fatalf("keys = %v, want the new key first and the old one still valid", got)
	}
	// Rotating again at once does not drop the first key: its successor has been
	// current for no time at all, and a URL it signed may be alive for a week.
	rot, err = f.reg.RotateHFSigningKey(t.Context(), true, 0)
	if err != nil || rot.Keys != 3 || rot.Removed != 0 {
		t.Fatalf("a second forced rotation = %+v, %v, want three keys", rot, err)
	}
	third := rot.KeyID
	// A key goes only once the next one has been current for longer than the
	// overlap, which is longer than any URL lives.
	age(second, registry.HFKeyOverlap-time.Hour)
	age(first[0].ID, registry.HFKeyOverlap-time.Hour)
	if rot, err = f.reg.RotateHFSigningKey(t.Context(), false, registry.HFKeyRotateAfter); err != nil || rot.Rotated || rot.Removed != 0 {
		t.Fatalf("a rotation before the overlap ended = %+v, %v, want nothing removed", rot, err)
	}
	age(second, 2*time.Hour)
	age(first[0].ID, 2*time.Hour)
	rot, err = f.reg.RotateHFSigningKey(t.Context(), false, registry.HFKeyRotateAfter)
	if err != nil || rot.Removed != 1 {
		t.Fatalf("a rotation after the overlap = %+v, %v, want the first key removed", rot, err)
	}
	if got := ids(); !slices.Equal(got, []string{third, second}) {
		t.Fatalf("keys = %v, want %v: the newest and its predecessor", got, []string{third, second})
	}
	if registry.HFKeyOverlap <= registry.HFMaxURLLifetime {
		t.Fatalf("the overlap %v does not exceed the longest URL life %v", registry.HFKeyOverlap, registry.HFMaxURLLifetime)
	}
}

// ---- staging ----

func TestStageHFBlob_RefusesBytesThatAreNotTheOIDEvenWhenTheBlobExists(t *testing.T) {
	f := newHFFixture(t)
	existing := []byte("another tenant's bytes")
	info, err := f.cas.PutBytes(t.Context(), existing)
	if err != nil {
		t.Fatal(err)
	}
	err = f.reg.StageHFBlob(t.Context(), registry.StageHFBlobParams{
		Repo: "hf-hosted", Actor: "mallory", Oid: info.Digest, Size: info.Size,
		Body: bytes.NewReader(bytes.Repeat([]byte("x"), int(info.Size))), Expires: time.Now().Add(time.Hour),
	})
	if !errors.Is(err, cas.ErrDigestMismatch) {
		t.Fatalf("StageHFBlob of other bytes for an existing oid = %v, want ErrDigestMismatch", err)
	}
	if n := f.count(`SELECT count(*) FROM hf_staged_blobs`); n != 0 {
		t.Fatalf("%d staged rows after a mismatch", n)
	}
}

// ---- repository ids and claims ----

func TestDeleteHFRepoID_EmptiesAnIDSoItsOrganisationClaimCanBeReleased(t *testing.T) {
	f := newHFFixture(t)
	if _, err := f.reg.CreateHFRepoID(t.Context(), "hf-hosted", model.HFModels, "openai/x"); err != nil {
		t.Fatal(err)
	}
	f.commitHF("hf-hosted", "openai/x", hfPut("config.json", "{}"))
	if err := f.reg.AddHFRef(t.Context(), "hf-hosted", model.HFModels, "openai/x", "dev", "branch", "", "alice", "m"); err != nil {
		t.Fatalf("AddHFRef: %v", err)
	}
	f.commitHF("hf-hosted", "openai/y", hfPut("a", "a"))

	// The claim holds while a commit does: it names the organisation.
	if _, err := f.reg.ReleaseClaim(t.Context(), "hf-hosted", "openai", "admin", "mistake"); !errors.Is(err, registry.ErrClaimInUse) {
		t.Fatalf("ReleaseClaim of an organisation with commits = %v, want ErrClaimInUse", err)
	}
	if got, err := f.reg.DeleteHFRepoID(t.Context(), "hf-hosted", model.HFModels, "openai/x", "admin"); err != nil || got != 1 {
		t.Fatalf("DeleteHFRepoID = %d, %v, want 1 commit removed", got, err)
	}
	if n := f.count(`SELECT count(*) FROM hf_refs`); n != 1 {
		t.Errorf("%d refs remain, want only openai/y's main", n)
	}
	if n := f.count(`SELECT count(*) FROM hf_ref_events WHERE message = 'repository removed'`); n != 2 {
		t.Errorf("%d removal events, want one for each of the two refs", n)
	}
	// openai/y still holds a commit, so the organisation is still in use.
	if _, err := f.reg.ReleaseClaim(t.Context(), "hf-hosted", "openai", "admin", "mistake"); !errors.Is(err, registry.ErrClaimInUse) {
		t.Fatalf("ReleaseClaim with a sibling holding a commit = %v, want ErrClaimInUse", err)
	}
	if _, err := f.reg.DeleteHFRepoID(t.Context(), "hf-hosted", model.HFModels, "openai/y", "admin"); err != nil {
		t.Fatal(err)
	}
	rel, err := f.reg.ReleaseClaim(t.Context(), "hf-hosted", "OpenAI", "admin", "mistake")
	if err != nil {
		t.Fatalf("ReleaseClaim = %v", err)
	}
	if !slices.Equal(rel.Released, []string{"models/openai/x", "models/openai/y"}) {
		t.Errorf("released %v, want both packages of the organisation", rel.Released)
	}
	if n := f.count(`SELECT count(*) FROM packages`); n != 0 {
		t.Errorf("%d packages remain after the release", n)
	}
	// The bytes are the collector's: deleting an id deleted none.
	if n := f.count(`SELECT count(*) FROM blobs`); n == 0 {
		t.Error("blobs were deleted by the registry")
	}
	// The id can be created again.
	if created, err := f.reg.CreateHFRepoID(t.Context(), "hf-hosted", model.HFModels, "openai/x"); err != nil || !created {
		t.Fatalf("CreateHFRepoID after the release = %v, %v, want a new id", created, err)
	}
}

func TestReleaseClaim_HuggingFaceNamesAreExactOrAWholeOrganisation(t *testing.T) {
	f := newHFFixture(t)
	for _, id := range []string{"acme/a", "acme/b", "other/c"} {
		if _, err := f.reg.CreateHFRepoID(t.Context(), "hf-hosted", model.HFModels, id); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := f.reg.CreateHFRepoID(t.Context(), "hf-hosted", model.HFDatasets, "acme/data"); err != nil {
		t.Fatal(err)
	}
	if _, err := f.reg.ReleaseClaim(t.Context(), "hf-hosted", "models/acme/a", "admin", ""); err != nil {
		t.Fatalf("releasing one package: %v", err)
	}
	if n := f.count(`SELECT count(*) FROM packages WHERE normalized_name LIKE '%acme%'`); n != 2 {
		t.Errorf("%d acme packages remain, want 2 after releasing one", n)
	}
	rel, err := f.reg.ReleaseClaim(t.Context(), "hf-hosted", "acme", "admin", "")
	if err != nil || !slices.Equal(rel.Released, []string{"datasets/acme/data", "models/acme/b"}) {
		t.Fatalf("releasing the organisation = %+v, %v, want the dataset and the model", rel, err)
	}
	if n := f.count(`SELECT count(*) FROM packages`); n != 1 {
		t.Errorf("%d packages remain, want other/c", n)
	}
	for _, bad := range []string{"acme/a", "a/b/c", "models"} {
		if _, err := f.reg.ReleaseClaim(t.Context(), "hf-hosted", bad, "admin", ""); err == nil {
			t.Errorf("ReleaseClaim(%q) succeeded, want an error", bad)
		}
	}
}

func TestCreateHFRepoID_RefusesAProxyAnIDWithoutANamespaceAndAnotherProtocol(t *testing.T) {
	f := newHFFixture(t)
	f.proxy("hf-proxy", model.ProtocolHuggingFace, 3600, 300)
	if _, err := f.reg.CreateHFRepoID(t.Context(), "hf-proxy", model.HFModels, "acme/x"); !errors.Is(err, registry.ErrReadOnly) {
		t.Errorf("a proxy = %v, want ErrReadOnly", err)
	}
	if _, err := f.reg.CreateHFRepoID(t.Context(), "hf-hosted", model.HFModels, "gpt2"); !errors.Is(err, registry.ErrInvalidInput) {
		t.Errorf("an id with no namespace = %v, want ErrInvalidInput", err)
	}
	if _, err := f.reg.CreateHFRepoID(t.Context(), "no-such", model.HFModels, "acme/x"); !errors.Is(err, registry.ErrNotFound) {
		t.Errorf("a missing repository = %v, want ErrNotFound", err)
	}
}
