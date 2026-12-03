//go:build integration

package registry_test

import (
	"bytes"
	"errors"
	"io"
	"strings"
	"testing"

	"github.com/spj/sindri/internal/model"
	"github.com/spj/sindri/internal/registry"
)

func newHFFixture(t *testing.T) *evictFixture {
	t.Helper()
	f := newEvictFixture(t)
	if _, err := f.reg.CreateRepository(t.Context(), registry.CreateRepositoryParams{
		Name: "hf-hosted", Type: model.RepoTypeHosted, Protocol: model.ProtocolHuggingFace,
	}); err != nil {
		t.Fatalf("CreateRepository: %v", err)
	}
	return f
}

func hfPut(path, body string) registry.HFPut {
	return registry.HFPut{Path: path, Body: strings.NewReader(body), Size: int64(len(body))}
}

func (f *evictFixture) commitHF(repo, id string, puts ...registry.HFPut) registry.CommitHFResult {
	f.t.Helper()
	res, err := f.reg.CommitHF(f.t.Context(), registry.CommitHFParams{
		Repo: repo, Kind: model.HFModels, ID: id, Put: puts, Actor: "alice", Message: "m",
	})
	if err != nil {
		f.t.Fatalf("CommitHF: %v", err)
	}
	return res
}

func TestCommitHF_CommitIdIsThePrefixOfTheManifestDigestAndTheSubjectIsRecorded(t *testing.T) {
	f := newHFFixture(t)
	res := f.commitHF("hf-hosted", "acme/widget", hfPut("config.json", "{}"), hfPut("onnx/model.onnx", "weights"))
	if !res.Created {
		t.Error("first commit: Created = false")
	}
	if got, want := res.Commit, res.Digest.Hex()[:40]; got != want {
		t.Errorf("commit = %s, want prefix of %s", got, res.Digest)
	}
	if n := f.count(`SELECT count(*) FROM subjects WHERE digest = $1 AND kind = 'hf-commit'`, res.Digest.String()); n != 1 {
		t.Errorf("hf-commit subjects = %d, want 1", n)
	}
	files, err := f.reg.HFCommitFiles(t.Context(), "hf-hosted", model.HFModels, "acme/widget", res.Commit)
	if err != nil {
		t.Fatal(err)
	}
	if len(files) != 2 || files[0].Path != "config.json" || files[1].Path != "onnx/model.onnx" {
		t.Fatalf("files = %+v", files)
	}
	if want := model.GitBlobOID([]byte("{}")); files[0].OID != want {
		t.Errorf("config.json oid = %s, want git blob id %s", files[0].OID, want)
	}
}

func TestCommitHF_IdenticalTreeIsReusedAndOnlyTheBranchMoves(t *testing.T) {
	f := newHFFixture(t)
	first := f.commitHF("hf-hosted", "acme/widget", hfPut("a.txt", "one"))
	second := f.commitHF("hf-hosted", "acme/widget", hfPut("a.txt", "one"))
	if second.Created || second.Commit != first.Commit {
		t.Errorf("second = %+v, want the first commit reused", second)
	}
	if n := f.count(`SELECT count(*) FROM versions`); n != 1 {
		t.Errorf("versions = %d, want 1", n)
	}
	if n := f.count(`SELECT count(*) FROM hf_ref_events WHERE ref = 'main'`); n != 2 {
		t.Errorf("ref events = %d, want one per commit", n)
	}
}

func TestCommitHF_ParentCommitMustBeTheHead(t *testing.T) {
	f := newHFFixture(t)
	first := f.commitHF("hf-hosted", "acme/widget", hfPut("a.txt", "one"))
	f.commitHF("hf-hosted", "acme/widget", hfPut("a.txt", "two"))
	_, err := f.reg.CommitHF(t.Context(), registry.CommitHFParams{
		Repo: "hf-hosted", Kind: model.HFModels, ID: "acme/widget", ParentCommit: first.Commit,
		Put: []registry.HFPut{hfPut("b.txt", "x")}, Actor: "alice",
	})
	if !errors.Is(err, registry.ErrHFParentMismatch) {
		t.Errorf("stale parent: error = %v, want ErrHFParentMismatch", err)
	}
}

func TestCommitHF_DeleteAndFolderDeleteComposeWithTheHeadTree(t *testing.T) {
	f := newHFFixture(t)
	f.commitHF("hf-hosted", "acme/widget", hfPut("a.txt", "a"), hfPut("d/b.txt", "b"), hfPut("d/e/c.txt", "c"))
	res, err := f.reg.CommitHF(t.Context(), registry.CommitHFParams{
		Repo: "hf-hosted", Kind: model.HFModels, ID: "acme/widget", DeleteFolders: []string{"d/"}, Actor: "alice",
	})
	if err != nil {
		t.Fatal(err)
	}
	files, _ := f.reg.HFCommitFiles(t.Context(), "hf-hosted", model.HFModels, "acme/widget", res.Commit)
	if len(files) != 1 || files[0].Path != "a.txt" {
		t.Errorf("files = %+v, want only a.txt", files)
	}
}

func TestCommitHF_RefsAreEitherBranchesOrTagsAndNeverHex(t *testing.T) {
	f := newHFFixture(t)
	res := f.commitHF("hf-hosted", "acme/widget", hfPut("a.txt", "a"))
	ctx := t.Context()
	if err := f.reg.CreateHFRef(ctx, "hf-hosted", model.HFModels, "acme/widget", "v1", "tag", res.Commit, "alice", ""); err != nil {
		t.Fatalf("tag: %v", err)
	}
	if err := f.reg.CreateHFRef(ctx, "hf-hosted", model.HFModels, "acme/widget", "v1", "branch", res.Commit, "alice", ""); !errors.Is(err, registry.ErrHFRefKind) {
		t.Errorf("branch over tag: error = %v, want ErrHFRefKind", err)
	}
	for _, name := range []string{strings.Repeat("a", 40), strings.Repeat("0", 64), "refs/tags/" + strings.Repeat("b", 40)} {
		err := f.reg.CreateHFRef(ctx, "hf-hosted", model.HFModels, "acme/widget", name, "tag", res.Commit, "alice", "")
		if !errors.Is(err, registry.ErrInvalidInput) {
			t.Errorf("ref %q: error = %v, want ErrInvalidInput", name, err)
		}
	}
	_, err := f.reg.CommitHF(ctx, registry.CommitHFParams{
		Repo: "hf-hosted", Kind: model.HFModels, ID: "acme/widget", Branch: "v1", Put: []registry.HFPut{hfPut("x", "x")}, Actor: "a",
	})
	if !errors.Is(err, registry.ErrInvalidInput) && !errors.Is(err, registry.ErrHFRefKind) {
		t.Errorf("commit to a tag: error = %v, want refusal", err)
	}
	rev, err := f.reg.ResolveHFRevision(ctx, "hf-hosted", model.HFModels, "acme/widget", "refs/tags/v1")
	if err != nil || rev.Commit != res.Commit || rev.RefKind != "tag" {
		t.Errorf("resolve refs/tags/v1 = %+v, %v", rev, err)
	}
	if _, err := f.reg.ResolveHFRevision(ctx, "hf-hosted", model.HFModels, "acme/widget", "refs/heads/v1"); !errors.Is(err, registry.ErrHFRevisionNotFound) {
		t.Errorf("resolve refs/heads/v1 (a tag): error = %v, want ErrHFRevisionNotFound", err)
	}
}

func TestOpenHFFile_ABlobPlacedOnlyInAnotherRepositoryIsNotFound(t *testing.T) {
	f := newHFFixture(t)
	if _, err := f.reg.CreateRepository(t.Context(), registry.CreateRepositoryParams{
		Name: "hf-other", Type: model.RepoTypeHosted, Protocol: model.ProtocolHuggingFace,
	}); err != nil {
		t.Fatal(err)
	}
	res := f.commitHF("hf-hosted", "acme/widget", hfPut("secret.bin", "tenant data"))
	// The same repository id and commit, asked of the other repository.
	_, rc, err := f.reg.OpenHFFile(t.Context(), "hf-other", model.HFModels, "acme/widget", res.Commit, "secret.bin", 0, -1)
	if err == nil {
		_ = rc.Close()
		t.Fatal("OpenHFFile served a file of another repository")
	}
	if !errors.Is(err, registry.ErrNotFound) {
		t.Errorf("error = %v, want ErrNotFound", err)
	}
	_, rc, err = f.reg.OpenHFFile(t.Context(), "hf-hosted", model.HFModels, "acme/widget", res.Commit, "secret.bin", 0, -1)
	if err != nil {
		t.Fatalf("own file: %v", err)
	}
	got, _ := io.ReadAll(rc)
	_ = rc.Close()
	if string(got) != "tenant data" {
		t.Errorf("body = %q", got)
	}
}

func TestOpenHFFile_RangeReadsPartOfTheFile(t *testing.T) {
	f := newHFFixture(t)
	res := f.commitHF("hf-hosted", "acme/widget", hfPut("w.bin", "0123456789"))
	_, rc, err := f.reg.OpenHFFile(t.Context(), "hf-hosted", model.HFModels, "acme/widget", res.Commit, "w.bin", 3, 4)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rc.Close() }()
	if got, _ := io.ReadAll(rc); string(got) != "3456" {
		t.Errorf("range = %q, want 3456", got)
	}
}

func TestPackageClaimed_AHostedHuggingFaceOrgClaimsModelsDatasetsAndRootNames(t *testing.T) {
	f := newHFFixture(t)
	f.commitHF("hf-hosted", "Acme/Widget", hfPut("a", "a"))
	tests := []struct {
		name string
		pkg  string
		want bool
	}{
		{"SameModel", "models/acme/widget", true},
		{"OtherModelInOrg", "models/acme/other", true},
		{"DatasetInOrg", "datasets/acme/data", true},
		{"RootModelNamedLikeOrg", "models/acme", true},
		{"RootDatasetNamedLikeOrg", "datasets/acme", true},
		{"OtherOrg", "models/acmecorp/widget", false},
		{"OtherOrgRoot", "models/gpt2", false},
		{"NotAHFName", "acme/widget", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := f.reg.PackageClaimed(t.Context(), "hf-hosted", tt.pkg)
			if err != nil || got != tt.want {
				t.Errorf("PackageClaimed(%s) = %v, %v; want %v", tt.pkg, got, err, tt.want)
			}
		})
	}
}

func TestHFRevisionFiles_AMissingManifestIsRebuiltByteForByteOnARead(t *testing.T) {
	f := newHFFixture(t)
	res := f.commitHF("hf-hosted", "acme/widget", hfPut("a.txt", "a"), hfPut("b.txt", "b"))
	if err := f.cas.Delete(t.Context(), res.Digest); err != nil {
		t.Fatalf("deleting the manifest bytes: %v", err)
	}
	if _, err := f.reg.HFRevisionFiles(t.Context(), "hf-hosted", model.HFModels, "acme/widget", res.Commit); err != nil {
		t.Fatalf("read: %v", err)
	}
	rc, err := f.cas.Get(t.Context(), res.Digest)
	if err != nil {
		t.Fatalf("manifest not rebuilt: %v", err)
	}
	defer func() { _ = rc.Close() }()
	got, _ := io.ReadAll(rc)
	if !bytes.HasPrefix(got, []byte(`{"files":[`)) {
		t.Errorf("rebuilt manifest = %s", got)
	}
}

func TestCommitHF_ASizeThatDoesNotMatchTheBodyIsRefused(t *testing.T) {
	f := newHFFixture(t)
	_, err := f.reg.CommitHF(t.Context(), registry.CommitHFParams{
		Repo: "hf-hosted", Kind: model.HFModels, ID: "acme/widget", Actor: "a",
		Put: []registry.HFPut{{Path: "a", Body: strings.NewReader("abc"), Size: 5}},
	})
	if !errors.Is(err, registry.ErrInvalidInput) {
		t.Errorf("error = %v, want ErrInvalidInput", err)
	}
}

func TestNormalizeName_HuggingFaceFoldsOnlyASCIICase(t *testing.T) {
	for in, want := range map[string]string{
		"models/Acme/My_Model": "models/acme/my_model",
		"models/acme/my-model": "models/acme/my-model",
		"models/Acme/K":        "models/acme/K",
	} {
		if got := registry.NormalizeName(model.ProtocolHuggingFace, in); got != want {
			t.Errorf("NormalizeName(%q) = %q, want %q", in, got, want)
		}
	}
}

// A rollback to a binary from before migration 00023 can leave a version with
// no recorded manifest. The next read rebuilds it from the rows, checks it gives
// the commit id the version carries, and records it (ADR 37).
func TestHFRevisionFiles_AnUnrecordedManifestIsRebuiltCheckedAgainstTheCommitAndBackfilled(t *testing.T) {
	f := newHFFixture(t)
	res := f.commitHF("hf-hosted", "acme/widget", hfPut("a.txt", "a"), hfPut("b.txt", "b"))
	f.exec(`UPDATE versions SET manifest_digest = NULL`)
	f.exec(`DELETE FROM provenance WHERE digest = $1`, res.Digest.String())
	f.exec(`DELETE FROM subject_owners WHERE digest = $1`, res.Digest.String())
	f.exec(`DELETE FROM subjects WHERE digest = $1`, res.Digest.String())
	if err := f.cas.Delete(t.Context(), res.Digest); err != nil {
		t.Fatal(err)
	}
	if _, err := f.reg.HFRevisionFiles(t.Context(), "hf-hosted", model.HFModels, "acme/widget", res.Commit); err != nil {
		t.Fatalf("read: %v", err)
	}
	var got string
	if err := f.db.Pool().QueryRow(t.Context(), `SELECT manifest_digest FROM versions`).Scan(&got); err != nil {
		t.Fatal(err)
	}
	if got != res.Digest.String() {
		t.Errorf("backfilled manifest_digest = %q, want %s", got, res.Digest)
	}
	if rc, err := f.cas.Get(t.Context(), res.Digest); err != nil {
		t.Errorf("the manifest was not written again: %v", err)
	} else {
		_ = rc.Close()
	}
	if n := f.count(`SELECT count(*) FROM subjects WHERE digest = $1 AND kind = 'hf-commit'`, res.Digest.String()); n != 1 {
		t.Errorf("hf-commit subjects = %d, want the subject recorded again", n)
	}
}

func TestHFRevisionFiles_ARowsetThatDoesNotGiveTheCommitIdIsNotBackfilled(t *testing.T) {
	f := newHFFixture(t)
	res := f.commitHF("hf-hosted", "acme/widget", hfPut("a.txt", "a"), hfPut("b.txt", "b"))
	f.exec(`UPDATE versions SET manifest_digest = NULL`)
	f.exec(`DELETE FROM files WHERE filename = 'b.txt'`)
	if _, err := f.reg.HFRevisionFiles(t.Context(), "hf-hosted", model.HFModels, "acme/widget", res.Commit); err == nil {
		t.Fatal("a version whose rows no longer hash to its commit id was backfilled")
	}
	if n := f.count(`SELECT count(*) FROM versions WHERE manifest_digest IS NOT NULL`); n != 0 {
		t.Errorf("manifest_digest was recorded for a tree that is not the commit's")
	}
}

func TestDeleteFile_AHostedHuggingFaceCommitIsImmutable(t *testing.T) {
	f := newHFFixture(t)
	res := f.commitHF("hf-hosted", "acme/widget", hfPut("a.txt", "a"))
	err := f.reg.DeleteFile(t.Context(), "hf-hosted", "models/acme/widget", res.Commit, "a.txt", "alice")
	if !errors.Is(err, registry.ErrInvalidInput) {
		t.Errorf("DeleteFile on a hosted commit: error = %v, want ErrInvalidInput", err)
	}
	if n := f.count(`SELECT count(*) FROM files`); n != 1 {
		t.Errorf("files = %d, want the file kept", n)
	}
}
