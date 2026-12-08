//go:build integration

package registry_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/spj/sindri/internal/cas"
	"github.com/spj/sindri/internal/db"
	"github.com/spj/sindri/internal/model"
	"github.com/spj/sindri/internal/registry"
	"github.com/spj/sindri/internal/storage"
	"github.com/spj/sindri/internal/storage/memstore"
	"github.com/spj/sindri/internal/testsupport"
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

// ---- staged xorbs ----

// xorbHash is a stand-in for the Xet hash: the registry never interprets it.
func xorbHash(body []byte) string {
	sum := sha256.Sum256(body)
	return "xh-" + hex.EncodeToString(sum[:8])
}

// verifyAll accepts any body and names its stand-in hash.
func verifyAll(r io.Reader) (registry.HFXorbIndex, error) {
	b, err := io.ReadAll(r)
	if err != nil {
		return registry.HFXorbIndex{}, err
	}
	return registry.HFXorbIndex{Hash: xorbHash(b), UncompressedSize: int64(len(b)) * 2, ChunkCount: 3, Index: []byte{1, 2, 3}}, nil
}

func (f *evictFixture) stageXorb(repo, actor string, body []byte, verify func(io.Reader) (registry.HFXorbIndex, error)) (bool, error) {
	f.t.Helper()
	return f.reg.StageHFXorb(f.t.Context(), registry.StageHFXorbParams{
		Repo: repo, Actor: actor, XorbHash: xorbHash(body), Size: int64(len(body)), Body: bytes.NewReader(body),
		Expires: time.Now().Add(time.Hour), Verify: verify,
	})
}

func TestStageHFXorb_StagingTwiceInOneScopeInsertsOnceAndKeepsTheFirstBlob(t *testing.T) {
	f := newHFFixture(t)
	body := []byte("a serialized xorb")
	inserted, err := f.stageXorb("hf-hosted", "alice", body, verifyAll)
	if err != nil || !inserted {
		t.Fatalf("first StageHFXorb = %v, %v, want inserted", inserted, err)
	}
	var first string
	if err := f.db.Pool().QueryRow(t.Context(), `SELECT blob_digest FROM hf_staged_xorbs`).Scan(&first); err != nil {
		t.Fatal(err)
	}
	// The second body is never read, so a verifier that would fail is not run.
	called := false
	inserted, err = f.stageXorb("hf-hosted", "alice", body, func(io.Reader) (registry.HFXorbIndex, error) {
		called = true
		return registry.HFXorbIndex{}, errors.New("must not run")
	})
	if err != nil || inserted || called {
		t.Fatalf("second StageHFXorb = %v, %v (verified %v), want not inserted and unread", inserted, err, called)
	}
	var second string
	if err := f.db.Pool().QueryRow(t.Context(), `SELECT blob_digest FROM hf_staged_xorbs`).Scan(&second); err != nil || second != first {
		t.Fatalf("blob after restaging = %q, %v, want %q", second, err, first)
	}
	got, err := f.reg.HFXorbsStaged(t.Context(), "hf-hosted", "alice", []string{xorbHash(body), "nope"})
	if err != nil || len(got) != 1 {
		t.Fatalf("HFXorbsStaged = %v, %v", got, err)
	}
	x := got[xorbHash(body)]
	if x.BlobDigest.String() != first || x.Size != int64(len(body)) || x.UncompressedSize != 2*int64(len(body)) || x.ChunkCount != 3 || !bytes.Equal(x.Index, []byte{1, 2, 3}) {
		t.Fatalf("staged xorb = %+v", x)
	}
}

func TestStageHFXorb_TheSameHashInAnotherActorOrRepositoryIsInsertedInItsOwnScope(t *testing.T) {
	f := newHFFixture(t)
	f.hostedRepo("hf-other", model.ProtocolHuggingFace)
	body := []byte("shared bytes")
	for _, c := range []struct{ repo, actor string }{{"hf-hosted", "alice"}, {"hf-hosted", "bob"}, {"hf-other", "alice"}} {
		inserted, err := f.stageXorb(c.repo, c.actor, body, verifyAll)
		if err != nil || !inserted {
			t.Fatalf("StageHFXorb(%s, %s) = %v, %v, want inserted", c.repo, c.actor, inserted, err)
		}
	}
	if n := f.count(`SELECT count(*) FROM hf_staged_xorbs`); n != 3 {
		t.Fatalf("%d rows, want 3", n)
	}
	if n := f.count(`SELECT count(DISTINCT blob_digest) FROM hf_staged_xorbs`); n != 1 {
		t.Fatalf("%d blobs, want the bytes deduplicated to 1", n)
	}
	got, err := f.reg.HFXorbsStaged(t.Context(), "hf-hosted", "mallory", []string{xorbHash(body)})
	if err != nil || len(got) != 0 {
		t.Fatalf("another actor sees %v, %v, want nothing", got, err)
	}
}

func TestStageHFXorb_ARefusedXorbLeavesNoRow(t *testing.T) {
	boom := errors.New("not a xorb")
	body := []byte("0123456789")
	cases := []struct {
		name   string
		body   []byte
		size   int64
		verify func(io.Reader) (registry.HFXorbIndex, error)
		want   error
	}{
		{name: "verifier error before reading", body: body, size: 10, want: boom,
			verify: func(io.Reader) (registry.HFXorbIndex, error) { return registry.HFXorbIndex{}, boom }},
		{name: "verifier error after a partial read", body: body, size: 10, want: boom,
			verify: func(r io.Reader) (registry.HFXorbIndex, error) {
				_, _ = io.ReadFull(r, make([]byte, 4))
				return registry.HFXorbIndex{}, boom
			}},
		{name: "hash mismatch", body: body, size: 10, want: registry.ErrXorbHashMismatch,
			verify: func(r io.Reader) (registry.HFXorbIndex, error) {
				_, err := io.Copy(io.Discard, r)
				return registry.HFXorbIndex{Hash: "other", UncompressedSize: 1, ChunkCount: 1, Index: []byte{1}}, err
			}},
		{name: "short body", body: body[:6], size: 10, want: cas.ErrSizeMismatch, verify: verifyAll},
		{name: "long body", body: append(bytes.Clone(body), 'x'), size: 10, want: cas.ErrSizeMismatch, verify: verifyAll},
		{name: "verifier leaves bytes unread", body: body, size: 10, want: cas.ErrSizeMismatch,
			verify: func(r io.Reader) (registry.HFXorbIndex, error) {
				_, err := io.ReadFull(r, make([]byte, 4))
				return registry.HFXorbIndex{Hash: xorbHash(body), UncompressedSize: 1, ChunkCount: 1, Index: []byte{1}}, err
			}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := newHFFixture(t)
			inserted, err := f.reg.StageHFXorb(t.Context(), registry.StageHFXorbParams{
				Repo: "hf-hosted", Actor: "alice", XorbHash: xorbHash(body), Size: c.size, Body: bytes.NewReader(c.body),
				Expires: time.Now().Add(time.Hour), Verify: c.verify,
			})
			if !errors.Is(err, c.want) || inserted {
				t.Fatalf("StageHFXorb = %v, %v, want %v", inserted, err, c.want)
			}
			if n := f.count(`SELECT count(*) FROM hf_staged_xorbs`); n != 0 {
				t.Fatalf("%d rows after a refusal", n)
			}
		})
	}
}

func TestStageHFXorb_RefusesAProxyRepositoryAndAMissingOne(t *testing.T) {
	f := newHFFixture(t)
	f.proxy("hf-proxy", model.ProtocolHuggingFace, 60, 60)
	for _, repo := range []string{"hf-proxy", "missing"} {
		want := registry.ErrReadOnly
		if repo == "missing" {
			want = registry.ErrNotFound
		}
		if _, err := f.stageXorb(repo, "alice", []byte("x"), verifyAll); !errors.Is(err, want) {
			t.Errorf("StageHFXorb into %s = %v, want %v", repo, err, want)
		}
	}
	if n := f.count(`SELECT count(*) FROM hf_staged_xorbs`); n != 0 {
		t.Fatalf("%d rows", n)
	}
}

func TestStageHFXorb_AnExpiredRowIsNotReturnedIsReplacedByAFreshUploadAndIsPurged(t *testing.T) {
	f := newHFFixture(t)
	body := []byte("a xorb that lapses")
	if _, err := f.stageXorb("hf-hosted", "alice", body, verifyAll); err != nil {
		t.Fatal(err)
	}
	f.exec(`UPDATE hf_staged_xorbs SET expires_at = now() - interval '1 minute'`)
	got, err := f.reg.HFXorbsStaged(t.Context(), "hf-hosted", "alice", []string{xorbHash(body)})
	if err != nil || len(got) != 0 {
		t.Fatalf("an expired row is returned: %v, %v", got, err)
	}
	// A fresh upload of the lapsed hash stores its bytes again.
	inserted, err := f.stageXorb("hf-hosted", "alice", body, verifyAll)
	if err != nil || !inserted {
		t.Fatalf("restaging a lapsed xorb = %v, %v, want inserted", inserted, err)
	}
	f.exec(`UPDATE hf_staged_xorbs SET expires_at = now() - interval '1 minute'`)
	n, err := f.reg.PurgeExpiredHFStaging(t.Context())
	if err != nil || n != 1 {
		t.Fatalf("PurgeExpiredHFStaging = %d, %v, want 1", n, err)
	}
	if c := f.count(`SELECT count(*) FROM hf_staged_xorbs`); c != 0 {
		t.Fatalf("%d rows remain", c)
	}
}

// failingAppend is a blob store whose staged upload fails mid-body.
type failingAppend struct {
	*memstore.Store
	err error
}

func (s failingAppend) Append(ctx context.Context, id storage.UploadID, r io.Reader) (int64, error) {
	_, _ = io.CopyN(io.Discard, r, 4)
	return 0, s.err
}

func TestStageHFXorb_AStorageFailureMidAppendIsReportedAsStorageNotAsABadXorb(t *testing.T) {
	database := testsupport.MigratedDB(t)
	outage := errors.New("storage outage")
	store := cas.New(failingAppend{Store: memstore.New(), err: outage}, cas.WithReserver(db.NewBlobReserver(database, "memory")))
	reg := registry.New(database, store, "memory")
	if _, err := reg.CreateRepository(t.Context(), registry.CreateRepositoryParams{
		Name: "hf-hosted", Type: model.RepoTypeHosted, Protocol: model.ProtocolHuggingFace,
	}); err != nil {
		t.Fatal(err)
	}
	parse := errors.New("parse error")
	body := bytes.Repeat([]byte("x"), 64)
	_, err := reg.StageHFXorb(t.Context(), registry.StageHFXorbParams{
		Repo: "hf-hosted", Actor: "alice", XorbHash: "h", Size: int64(len(body)), Body: bytes.NewReader(body),
		Expires: time.Now().Add(time.Hour),
		// The verifier reads on, sees the pipe fail, and reports a parse error.
		Verify: func(r io.Reader) (registry.HFXorbIndex, error) {
			if _, err := io.Copy(io.Discard, r); err != nil {
				return registry.HFXorbIndex{}, parse
			}
			return registry.HFXorbIndex{Hash: "h"}, nil
		},
	})
	if !errors.Is(err, outage) || errors.Is(err, parse) || !errors.Is(err, registry.ErrStagingStorage) {
		t.Fatalf("StageHFXorb = %v, want the storage error and ErrStagingStorage, not the parse error", err)
	}
}

// A transport failure can wrap io.ErrUnexpectedEOF, which also names a client's
// truncated body. The sentinel is how an adapter tells the two apart.
func TestStageHFXorb_AStorageFaultWrappingUnexpectedEOFIsStillAStagingStorageError(t *testing.T) {
	database := testsupport.MigratedDB(t)
	outage := fmt.Errorf("s3 transport: %w", io.ErrUnexpectedEOF)
	store := cas.New(failingAppend{Store: memstore.New(), err: outage}, cas.WithReserver(db.NewBlobReserver(database, "memory")))
	reg := registry.New(database, store, "memory")
	if _, err := reg.CreateRepository(t.Context(), registry.CreateRepositoryParams{
		Name: "hf-hosted", Type: model.RepoTypeHosted, Protocol: model.ProtocolHuggingFace,
	}); err != nil {
		t.Fatal(err)
	}
	body := bytes.Repeat([]byte("x"), 64)
	_, err := reg.StageHFXorb(t.Context(), registry.StageHFXorbParams{
		Repo: "hf-hosted", Actor: "alice", XorbHash: "h", Size: int64(len(body)), Body: bytes.NewReader(body),
		Expires: time.Now().Add(time.Hour), Verify: verifyAll,
	})
	if !errors.Is(err, registry.ErrStagingStorage) || !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("StageHFXorb = %v, want ErrStagingStorage wrapping the store's error", err)
	}
}

// failingCommit is a blob store whose staged upload fails when it is committed.
type failingCommit struct {
	*memstore.Store
	err error
}

func (s failingCommit) CommitUpload(context.Context, storage.UploadID, model.Digest) error {
	return s.err
}

func TestStageHFXorb_AStoreFailureAtCommitIsReportedAsStorage(t *testing.T) {
	database := testsupport.MigratedDB(t)
	outage := errors.New("commit outage")
	store := cas.New(failingCommit{Store: memstore.New(), err: outage}, cas.WithReserver(db.NewBlobReserver(database, "memory")))
	reg := registry.New(database, store, "memory")
	if _, err := reg.CreateRepository(t.Context(), registry.CreateRepositoryParams{
		Name: "hf-hosted", Type: model.RepoTypeHosted, Protocol: model.ProtocolHuggingFace,
	}); err != nil {
		t.Fatal(err)
	}
	body := bytes.Repeat([]byte("x"), 64)
	_, err := reg.StageHFXorb(t.Context(), registry.StageHFXorbParams{
		Repo: "hf-hosted", Actor: "alice", XorbHash: xorbHash(body), Size: int64(len(body)), Body: bytes.NewReader(body),
		Expires: time.Now().Add(time.Hour), Verify: verifyAll,
	})
	if !errors.Is(err, outage) || !errors.Is(err, registry.ErrStagingStorage) {
		t.Fatalf("StageHFXorb = %v, want the commit error and ErrStagingStorage", err)
	}
}

func TestStageHFXorb_AContentErrorFromTheVerifierIsNotReportedAsAStorageError(t *testing.T) {
	f := newHFFixture(t)
	malformed := errors.New("malformed xorb")
	body := bytes.Repeat([]byte("x"), 64)
	_, err := f.reg.StageHFXorb(t.Context(), registry.StageHFXorbParams{
		Repo: "hf-hosted", Actor: "alice", XorbHash: "h", Size: int64(len(body)), Body: bytes.NewReader(body),
		Expires: time.Now().Add(time.Hour),
		Verify: func(r io.Reader) (registry.HFXorbIndex, error) {
			_, _ = io.ReadFull(r, make([]byte, 8))
			return registry.HFXorbIndex{}, malformed
		},
	})
	if !errors.Is(err, malformed) || !strings.Contains(err.Error(), "verifying xorb") || strings.Contains(err.Error(), "staging xorb") {
		t.Fatalf("StageHFXorb = %v, want the verifier's error attributed to verification", err)
	}
}

func TestStageHFXorb_ALiveRowIsExtendedAndALapsedOneThatAppearsMidUploadIsReplaced(t *testing.T) {
	f := newHFFixture(t)
	body := []byte("a xorb whose row changes")
	if _, err := f.stageXorb("hf-hosted", "alice", body, verifyAll); err != nil {
		t.Fatal(err)
	}
	// The repeat path extends the expiry.
	f.exec(`UPDATE hf_staged_xorbs SET expires_at = now() + interval '1 minute'`)
	if inserted, err := f.stageXorb("hf-hosted", "alice", body, verifyAll); err != nil || inserted {
		t.Fatalf("restage = %v, %v", inserted, err)
	}
	if n := f.count(`SELECT count(*) FROM hf_staged_xorbs WHERE expires_at > now() + interval '30 minutes'`); n != 1 {
		t.Fatalf("the repeat did not extend expires_at (%d rows extended)", n)
	}

	// A row that lapses between the touch and the upsert is replaced, not revived.
	f.exec(`DELETE FROM hf_staged_xorbs`)
	old, err := f.cas.PutBytes(t.Context(), []byte("the old bytes"))
	if err != nil {
		t.Fatal(err)
	}
	inserted, err := f.stageXorb("hf-hosted", "alice", body, func(r io.Reader) (registry.HFXorbIndex, error) {
		f.exec(`INSERT INTO hf_staged_xorbs (repo_id, actor, xorb_hash, blob_digest, size, uncompressed_size, chunk_count, chunk_index, expires_at)
			SELECT id, 'alice', $1, $2, 13, 1, 1, '\x09', now() - interval '1 minute' FROM repositories WHERE name = 'hf-hosted'`, xorbHash(body), old.Digest.String())
		return verifyAll(r)
	})
	if err != nil || !inserted {
		t.Fatalf("StageHFXorb over a lapsed row = %v, %v, want inserted", inserted, err)
	}
	if n := f.count(`SELECT count(*) FROM hf_staged_xorbs WHERE blob_digest <> $1 AND chunk_count = 3 AND expires_at > now()`, old.Digest.String()); n != 1 {
		t.Fatalf("the lapsed row was not replaced with the new bytes")
	}
}

func TestStageHFXorb_ConcurrentUploadsOfOneHashInsertOnce(t *testing.T) {
	f := newHFFixture(t)
	body := bytes.Repeat([]byte("concurrent"), 1000)
	const n = 6
	results := make(chan bool, n)
	errs := make(chan error, n)
	for range n {
		go func() {
			inserted, err := f.reg.StageHFXorb(t.Context(), registry.StageHFXorbParams{
				Repo: "hf-hosted", Actor: "alice", XorbHash: xorbHash(body), Size: int64(len(body)), Body: bytes.NewReader(body),
				Expires: time.Now().Add(time.Hour), Verify: verifyAll,
			})
			results <- inserted
			errs <- err
		}()
	}
	won := 0
	for range n {
		if <-results {
			won++
		}
		if err := <-errs; err != nil {
			t.Errorf("StageHFXorb: %v", err)
		}
	}
	if won != 1 {
		t.Fatalf("%d calls inserted, want exactly 1", won)
	}
}

// stageRebuilt stages a file rebuilt from the given xorb hashes and returns its digest.
func (f *evictFixture) stageRebuilt(actor string, content string, xorbs ...string) (model.Digest, error) {
	f.t.Helper()
	return f.reg.StageHFRebuilt(f.t.Context(), registry.StageHFRebuiltParams{
		Repo: "hf-hosted", Actor: actor, Size: int64(len(content)), Want: sha256Digest([]byte(content)),
		Body: strings.NewReader(content), XorbHashes: xorbs, Expires: time.Now().Add(time.Hour),
	})
}

func (f *evictFixture) xorbRows(actor string) int {
	f.t.Helper()
	return f.count(`SELECT count(*) FROM hf_staged_xorbs WHERE actor = $1`, actor)
}

func TestLeaseHFXorbs_ALeaseIsVisibleAndExtendsTheExpiry(t *testing.T) {
	f := newHFFixture(t)
	body := []byte("a leased xorb")
	if _, err := f.stageXorb("hf-hosted", "alice", body, verifyAll); err != nil {
		t.Fatal(err)
	}
	until := time.Now().Add(6 * time.Hour)
	_, got, err := f.reg.LeaseHFXorbs(t.Context(), "hf-hosted", "alice", []string{xorbHash(body), "absent"}, until)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[xorbHash(body)].Size != int64(len(body)) || got[xorbHash(body)].ChunkCount != 3 {
		t.Fatalf("LeaseHFXorbs = %+v, want only the staged xorb", got)
	}
	if n := f.count(`SELECT count(*) FROM hf_staged_xorb_leases l JOIN hf_staged_xorbs x USING (repo_id, actor, xorb_hash)
		WHERE l.leased_until > now() + interval '5 hours' AND x.expires_at >= l.leased_until`); n != 1 {
		t.Fatalf("%d leases with the expiry lifted, want 1", n)
	}
}

func TestLeaseHFXorbs_SkipsExpiredRowsAndOtherScopes(t *testing.T) {
	f := newHFFixture(t)
	body := []byte("an expired xorb")
	for _, actor := range []string{"alice", "bob"} {
		if _, err := f.stageXorb("hf-hosted", actor, body, verifyAll); err != nil {
			t.Fatal(err)
		}
	}
	f.exec(`UPDATE hf_staged_xorbs SET expires_at = now() - interval '1 minute' WHERE actor = 'alice'`)
	_, got, err := f.reg.LeaseHFXorbs(t.Context(), "hf-hosted", "alice", []string{xorbHash(body)}, time.Now().Add(time.Hour))
	if err != nil || len(got) != 0 {
		t.Fatalf("LeaseHFXorbs of an expired row = %v, %v, want nothing", got, err)
	}
	if n := f.count(`SELECT count(*) FROM hf_staged_xorb_leases`); n != 0 {
		t.Fatalf("%d rows leased, want 0 (expired and other-actor rows must not lease)", n)
	}
}

func TestConsumeHFStaged_ReleasingTheLeaseThenConsumingDeletesAXorbOnlyThatBlobUsed(t *testing.T) {
	f := newHFFixture(t)
	body := []byte("a xorb for one file")
	if _, err := f.stageXorb("hf-hosted", "alice", body, verifyAll); err != nil {
		t.Fatal(err)
	}
	if _, err := f.stageXorb("hf-hosted", "bob", body, verifyAll); err != nil {
		t.Fatal(err)
	}
	lease, _, err := f.reg.LeaseHFXorbs(t.Context(), "hf-hosted", "alice", []string{xorbHash(body)}, time.Now().Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	d, err := f.stageRebuilt("alice", "the rebuilt file", xorbHash(body))
	if err != nil {
		t.Fatal(err)
	}
	if err := f.reg.ReleaseHFXorbs(t.Context(), "hf-hosted", "alice", lease); err != nil {
		t.Fatal(err)
	}
	if err := f.reg.ConsumeHFStaged(t.Context(), "hf-hosted", "alice", []model.Digest{d}); err != nil {
		t.Fatal(err)
	}
	if n := f.xorbRows("alice"); n != 0 {
		t.Fatalf("alice has %d xorb rows, want 0", n)
	}
	if n := f.xorbRows("bob"); n != 1 {
		t.Fatalf("bob has %d xorb rows, want 1", n)
	}
	if n := f.count(`SELECT count(*) FROM hf_staged_blobs WHERE actor = 'alice'`) + f.count(`SELECT count(*) FROM hf_staged_blob_xorbs`); n != 0 {
		t.Fatalf("%d staged blob or link rows remain", n)
	}
}

func TestConsumeHFStaged_AXorbSharedWithAnotherStagedBlobSurvives(t *testing.T) {
	f := newHFFixture(t)
	shared, only := []byte("shared xorb"), []byte("only xorb")
	for _, b := range [][]byte{shared, only} {
		if _, err := f.stageXorb("hf-hosted", "alice", b, verifyAll); err != nil {
			t.Fatal(err)
		}
	}
	d1, err := f.stageRebuilt("alice", "file one", xorbHash(shared), xorbHash(only))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.stageRebuilt("alice", "file two", xorbHash(shared)); err != nil {
		t.Fatal(err)
	}
	if err := f.reg.ConsumeHFStaged(t.Context(), "hf-hosted", "alice", []model.Digest{d1}); err != nil {
		t.Fatal(err)
	}
	if n := f.count(`SELECT count(*) FROM hf_staged_xorbs WHERE xorb_hash = $1`, xorbHash(shared)); n != 1 {
		t.Fatalf("the shared xorb has %d rows, want 1", n)
	}
	if n := f.count(`SELECT count(*) FROM hf_staged_xorbs WHERE xorb_hash = $1`, xorbHash(only)); n != 0 {
		t.Fatalf("the unshared xorb has %d rows, want 0", n)
	}
}

func TestConsumeHFStaged_ALeasedXorbSurvives(t *testing.T) {
	f := newHFFixture(t)
	body := []byte("a xorb another shard leases")
	if _, err := f.stageXorb("hf-hosted", "alice", body, verifyAll); err != nil {
		t.Fatal(err)
	}
	d, err := f.stageRebuilt("alice", "a file", xorbHash(body))
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := f.reg.LeaseHFXorbs(t.Context(), "hf-hosted", "alice", []string{xorbHash(body)}, time.Now().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	if err := f.reg.ConsumeHFStaged(t.Context(), "hf-hosted", "alice", []model.Digest{d}); err != nil {
		t.Fatal(err)
	}
	if n := f.xorbRows("alice"); n != 1 {
		t.Fatalf("the leased xorb has %d rows, want 1", n)
	}
}

func TestConsumeHFStaged_OverlappingLeasesProtectUntilTheLastIsReleasedOrLapses(t *testing.T) {
	cases := []struct {
		name     string
		release  []int // indexes of leases to release
		lapse    bool  // age every remaining lease past its end
		wantRows int
	}{
		{"one of two released is still protected", []int{0}, false, 1},
		{"the shorter released leaves the longer protecting", []int{1}, false, 1},
		{"both released is consumed", []int{0, 1}, false, 0},
		{"lapsed leases do not protect", nil, true, 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newHFFixture(t)
			body := []byte("a xorb two shards lease")
			if _, err := f.stageXorb("hf-hosted", "alice", body, verifyAll); err != nil {
				t.Fatal(err)
			}
			d, err := f.stageRebuilt("alice", "a file", xorbHash(body))
			if err != nil {
				t.Fatal(err)
			}
			var leases []uuid.UUID
			for _, dur := range []time.Duration{6 * time.Hour, time.Hour} { // the shorter lease comes second
				id, _, err := f.reg.LeaseHFXorbs(t.Context(), "hf-hosted", "alice", []string{xorbHash(body)}, time.Now().Add(dur))
				if err != nil {
					t.Fatal(err)
				}
				leases = append(leases, id)
			}
			for _, i := range tc.release {
				if err := f.reg.ReleaseHFXorbs(t.Context(), "hf-hosted", "alice", leases[i]); err != nil {
					t.Fatal(err)
				}
			}
			if tc.lapse {
				f.exec(`UPDATE hf_staged_xorb_leases SET leased_until = now() - interval '1 minute'`)
			}
			if err := f.reg.ConsumeHFStaged(t.Context(), "hf-hosted", "alice", []model.Digest{d}); err != nil {
				t.Fatal(err)
			}
			if n := f.xorbRows("alice"); n != tc.wantRows {
				t.Fatalf("%d xorb rows after consume, want %d", n, tc.wantRows)
			}
		})
	}
}

func TestConsumeHFStaged_ALeaseCommittedWhileConsumeWaitsOnTheXorbLockStillProtectsIt(t *testing.T) {
	f := newHFFixture(t)
	ctx := t.Context()
	body := []byte("a xorb leased mid-consume")
	if _, err := f.stageXorb("hf-hosted", "alice", body, verifyAll); err != nil {
		t.Fatal(err)
	}
	d, err := f.stageRebuilt("alice", "a file", xorbHash(body))
	if err != nil {
		t.Fatal(err)
	}
	// A lease in flight: it holds the xorb row's lock and has inserted its lease.
	tx, err := f.db.Pool().Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
	if _, err := tx.Exec(ctx, `UPDATE hf_staged_xorbs SET expires_at = expires_at + interval '6 hours' WHERE xorb_hash = $1`, xorbHash(body)); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, `INSERT INTO hf_staged_xorb_leases (repo_id, actor, xorb_hash, lease_id, leased_until)
		SELECT repo_id, actor, xorb_hash, gen_random_uuid(), now() + interval '6 hours' FROM hf_staged_xorbs WHERE xorb_hash = $1`, xorbHash(body)); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- f.reg.ConsumeHFStaged(ctx, "hf-hosted", "alice", []model.Digest{d}) }()
	// Wait until the consume is blocked on the lease's row lock.
	deadline := time.Now().Add(10 * time.Second)
	for f.count(`SELECT count(*) FROM pg_stat_activity WHERE wait_event_type = 'Lock' AND query LIKE '%hf_staged_xorbs%'`) == 0 {
		if time.Now().After(deadline) {
			t.Fatal("the consume never blocked on the xorb row lock")
		}
		select {
		case err := <-done:
			t.Fatalf("the consume finished without waiting: %v", err)
		case <-time.After(20 * time.Millisecond):
		}
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if n := f.xorbRows("alice"); n != 1 {
		t.Fatalf("the xorb leased while the consume waited has %d rows, want 1", n)
	}
	if n := f.count(`SELECT count(*) FROM hf_staged_xorb_leases`); n != 1 {
		t.Fatalf("%d lease rows remain, want 1", n)
	}
}

func TestPurgeExpiredHFStaging_RemovesLapsedLeaseRowsOnly(t *testing.T) {
	f := newHFFixture(t)
	body := []byte("a xorb")
	if _, err := f.stageXorb("hf-hosted", "alice", body, verifyAll); err != nil {
		t.Fatal(err)
	}
	for _, dur := range []time.Duration{time.Hour, 2 * time.Hour} {
		if _, _, err := f.reg.LeaseHFXorbs(t.Context(), "hf-hosted", "alice", []string{xorbHash(body)}, time.Now().Add(dur)); err != nil {
			t.Fatal(err)
		}
	}
	f.exec(`UPDATE hf_staged_xorb_leases SET leased_until = now() - interval '1 minute' WHERE leased_until < now() + interval '90 minutes'`)
	if _, err := f.reg.PurgeExpiredHFStaging(t.Context()); err != nil {
		t.Fatal(err)
	}
	if n := f.count(`SELECT count(*) FROM hf_staged_xorb_leases`); n != 1 {
		t.Fatalf("%d lease rows remain, want the one unexpired lease", n)
	}
}

func TestPurgeExpiredHFStaging_ExpiringAStagedBlobDropsItsLinks(t *testing.T) {
	f := newHFFixture(t)
	body := []byte("a xorb")
	if _, err := f.stageXorb("hf-hosted", "alice", body, verifyAll); err != nil {
		t.Fatal(err)
	}
	if _, err := f.stageRebuilt("alice", "a file", xorbHash(body)); err != nil {
		t.Fatal(err)
	}
	if n := f.count(`SELECT count(*) FROM hf_staged_blob_xorbs`); n != 1 {
		t.Fatalf("%d links, want 1", n)
	}
	f.exec(`UPDATE hf_staged_blobs SET expires_at = now() - interval '1 minute'`)
	if _, err := f.reg.PurgeExpiredHFStaging(t.Context()); err != nil {
		t.Fatal(err)
	}
	if n := f.count(`SELECT count(*) FROM hf_staged_blob_xorbs`); n != 0 {
		t.Fatalf("%d links remain after the staged blob expired", n)
	}
}

func TestStageHFRebuilt_AWrongDigestOrSizeStagesNothing(t *testing.T) {
	cases := []struct {
		name string
		want model.Digest
		size int64
		is   error
	}{
		{"wrong digest", sha256Digest([]byte("something else")), int64(len("the bytes")), cas.ErrDigestMismatch},
		{"wrong size", model.Digest{}, int64(len("the bytes")) + 1, cas.ErrSizeMismatch},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newHFFixture(t)
			_, err := f.reg.StageHFRebuilt(t.Context(), registry.StageHFRebuiltParams{
				Repo: "hf-hosted", Actor: "alice", Size: tc.size, Want: tc.want, Body: strings.NewReader("the bytes"),
				XorbHashes: []string{"x"}, Expires: time.Now().Add(time.Hour),
			})
			if !errors.Is(err, tc.is) || errors.Is(err, registry.ErrStagingStorage) {
				t.Fatalf("StageHFRebuilt = %v, want %v as a content error", err, tc.is)
			}
			if n := f.count(`SELECT count(*) FROM hf_staged_blobs`) + f.count(`SELECT count(*) FROM hf_staged_blob_xorbs`); n != 0 {
				t.Fatalf("%d rows staged after a refusal", n)
			}
		})
	}
}

func TestLinkHFBlobXorbs_LinksAStagedBlobAndRefusesAnUnstagedOne(t *testing.T) {
	f := newHFFixture(t)
	d, err := f.stageRebuilt("alice", "a file")
	if err != nil {
		t.Fatal(err)
	}
	exp := time.Now().Add(registry.HFStagedBlobTTL)
	if err := f.reg.LinkHFBlobXorbs(t.Context(), "hf-hosted", "alice", d, []string{"a", "b"}, exp); err != nil {
		t.Fatal(err)
	}
	if err := f.reg.LinkHFBlobXorbs(t.Context(), "hf-hosted", "alice", d, []string{"a", "b"}, exp); err != nil {
		t.Fatalf("linking twice: %v", err)
	}
	if n := f.count(`SELECT count(*) FROM hf_staged_blob_xorbs`); n != 2 {
		t.Fatalf("%d links, want 2", n)
	}
	err = f.reg.LinkHFBlobXorbs(t.Context(), "hf-hosted", "bob", d, []string{"a"}, exp)
	if !errors.Is(err, registry.ErrHFNotStaged) {
		t.Fatalf("LinkHFBlobXorbs for another actor = %v, want ErrHFNotStaged", err)
	}
}

func TestLinkHFBlobXorbs_ExtendsTheStagedBlobExpiryAndNeverShortensIt(t *testing.T) {
	f := newHFFixture(t)
	d, err := f.stageRebuilt("alice", "a file")
	if err != nil {
		t.Fatal(err)
	}
	f.exec(`UPDATE hf_staged_blobs SET expires_at = now() + interval '1 minute'`)
	if err := f.reg.LinkHFBlobXorbs(t.Context(), "hf-hosted", "alice", d, []string{"a"}, time.Now().Add(registry.HFStagedBlobTTL)); err != nil {
		t.Fatal(err)
	}
	if n := f.count(`SELECT count(*) FROM hf_staged_blobs WHERE expires_at > now() + interval '23 hours'`); n != 1 {
		t.Fatalf("the link did not extend the staged blob's expiry (%d rows extended)", n)
	}
	if err := f.reg.LinkHFBlobXorbs(t.Context(), "hf-hosted", "alice", d, []string{"a"}, time.Now().Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	if n := f.count(`SELECT count(*) FROM hf_staged_blobs WHERE expires_at > now() + interval '23 hours'`); n != 1 {
		t.Fatal("a link with an earlier expiry shortened the staged blob's")
	}
	f.exec(`UPDATE hf_staged_blobs SET expires_at = now() - interval '1 minute'`)
	err = f.reg.LinkHFBlobXorbs(t.Context(), "hf-hosted", "alice", d, []string{"a"}, time.Now().Add(registry.HFStagedBlobTTL))
	if !errors.Is(err, registry.ErrHFNotStaged) {
		t.Fatalf("LinkHFBlobXorbs of an expired blob = %v, want ErrHFNotStaged", err)
	}
}

func TestHFXorbChunkCounts_CountsOnlyThisScopesUnexpiredXorbs(t *testing.T) {
	f := newHFFixture(t)
	body := []byte("a counted xorb")
	if _, err := f.stageXorb("hf-hosted", "alice", body, verifyAll); err != nil {
		t.Fatal(err)
	}
	got, err := f.reg.HFXorbChunkCounts(t.Context(), "hf-hosted", "alice", []string{xorbHash(body), "absent"})
	if err != nil || len(got) != 1 || got[xorbHash(body)] != 3 {
		t.Fatalf("HFXorbChunkCounts = %v, %v, want one count of 3", got, err)
	}
	if got, err := f.reg.HFXorbChunkCounts(t.Context(), "hf-hosted", "bob", []string{xorbHash(body)}); err != nil || len(got) != 0 {
		t.Fatalf("another actor's counts = %v, %v, want none", got, err)
	}
	f.exec(`UPDATE hf_staged_xorbs SET expires_at = now() - interval '1 minute'`)
	if got, err := f.reg.HFXorbChunkCounts(t.Context(), "hf-hosted", "alice", []string{xorbHash(body)}); err != nil || len(got) != 0 {
		t.Fatalf("an expired xorb's counts = %v, %v, want none", got, err)
	}
}

func TestOpenHFBlobRange_ReadsTheRequestedBytes(t *testing.T) {
	f := newHFFixture(t)
	info, err := f.cas.PutBytes(t.Context(), []byte("0123456789"))
	if err != nil {
		t.Fatal(err)
	}
	rc, err := f.reg.OpenHFBlobRange(t.Context(), info.Digest, 3, 4)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rc.Close() }()
	got, err := io.ReadAll(rc)
	if err != nil || string(got) != "3456" {
		t.Fatalf("range = %q, %v, want 3456", got, err)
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

func sha256Digest(b []byte) model.Digest {
	sum := sha256.Sum256(b)
	return model.NewDigest(model.AlgorithmSHA256, sum[:])
}

// ---- xorb knowledge (dedup across uploads) ----

// consumeWithRanges stages a xorb and a file rebuilt from it with one range,
// places the file in "hf-hosted", and consumes the staging. It returns the
// file's digest.
func (f *evictFixture) consumeWithRanges(actor, content string, xorb []byte) model.Digest {
	f.t.Helper()
	if _, err := f.stageXorb("hf-hosted", actor, xorb, verifyAll); err != nil {
		f.t.Fatal(err)
	}
	d, err := f.reg.StageHFRebuilt(f.t.Context(), registry.StageHFRebuiltParams{
		Repo: "hf-hosted", Actor: actor, Size: int64(len(content)), Want: sha256Digest([]byte(content)),
		Body: strings.NewReader(content), XorbHashes: []string{xorbHash(xorb)}, Expires: time.Now().Add(time.Hour),
		Ranges: []registry.HFFileRange{{XorbHash: xorbHash(xorb), ChunkStart: 0, ChunkEnd: 3, FileOffset: 5}},
	})
	if err != nil {
		f.t.Fatal(err)
	}
	f.exec(`INSERT INTO repository_blobs (repo_id, digest) SELECT id, $1 FROM repositories WHERE name = 'hf-hosted'`, d.String())
	if err := f.reg.ConsumeHFStaged(f.t.Context(), "hf-hosted", actor, []model.Digest{d}); err != nil {
		f.t.Fatal(err)
	}
	return d
}

func TestConsumeHFStaged_PromotesTheRangesAndKeepsTheChunkListOfTheConsumedXorb(t *testing.T) {
	f := newHFFixture(t)
	body := []byte("a xorb whose knowledge is kept")
	var staged []byte
	f.consumeWithRanges("alice", "the rebuilt file", body)
	if err := f.db.Pool().QueryRow(t.Context(), `SELECT chunk_index FROM hf_xorb_chunks WHERE xorb_hash = $1`, xorbHash(body)).Scan(&staged); err != nil {
		t.Fatalf("no kept chunk list: %v", err)
	}
	if len(staged) == 0 {
		t.Fatal("the kept chunk list is empty")
	}
	if n := f.count(`SELECT count(*) FROM hf_xorb_ranges WHERE xorb_hash = $1 AND chunk_start = 0 AND chunk_end = 3 AND file_offset = 5`, xorbHash(body)); n != 1 {
		t.Fatalf("%d promoted ranges, want 1", n)
	}
	if n := f.xorbRows("alice"); n != 0 {
		t.Fatalf("the consumed xorb still has %d staged rows", n)
	}
	got, err := f.reg.HFXorbKnowledge(t.Context(), "hf-hosted", wholeXorbTerms(xorbHash(body)))
	if err != nil {
		t.Fatal(err)
	}
	k, ok := got[xorbHash(body)]
	if !ok || !bytes.Equal(k.ChunkIndex, staged) || k.ChunkCount != 3 || len(k.Ranges) != 1 || k.Ranges[0].FileOffset != 5 || k.Ranges[0].ChunkEnd != 3 {
		t.Fatalf("HFXorbKnowledge = %+v, want the xorb with its list and one range", got)
	}
}

func TestHFXorbKnowledge_IsTheRepositorysForAnyActorAndNoOtherRepositorys(t *testing.T) {
	f := newHFFixture(t)
	if _, err := f.reg.CreateRepository(t.Context(), registry.CreateRepositoryParams{
		Name: "hf-other", Type: model.RepoTypeHosted, Protocol: model.ProtocolHuggingFace,
	}); err != nil {
		t.Fatal(err)
	}
	body := []byte("a xorb known to one repository")
	f.consumeWithRanges("alice", "a file", body)
	got, err := f.reg.HFXorbKnowledge(t.Context(), "hf-hosted", wholeXorbTerms(xorbHash(body), "absent"))
	if err != nil || len(got) != 1 {
		t.Fatalf("knowledge for the repository = %v, %v, want one xorb (the actor plays no part)", got, err)
	}
	if got, err := f.reg.HFXorbKnowledge(t.Context(), "hf-other", wholeXorbTerms(xorbHash(body))); err != nil || len(got) != 0 {
		t.Fatalf("knowledge for another repository = %v, %v, want none", got, err)
	}
}

func TestHFXorbKnowledge_AnUnplacedBlobHidesItsRangesAndThePurgeRemovesThem(t *testing.T) {
	f := newHFFixture(t)
	body := []byte("a xorb whose file is unplaced")
	f.consumeWithRanges("alice", "a file", body)
	f.exec(`DELETE FROM repository_blobs`)
	if got, err := f.reg.HFXorbKnowledge(t.Context(), "hf-hosted", wholeXorbTerms(xorbHash(body))); err != nil || len(got) != 0 {
		t.Fatalf("knowledge after unplacing = %v, %v, want none", got, err)
	}
	if got, err := f.reg.HFXorbKnowledgeCounts(t.Context(), "hf-hosted", []string{xorbHash(body)}); err != nil || len(got) != 0 {
		t.Fatalf("counts after unplacing = %v, %v, want none", got, err)
	}
	// The range goes at once; the chunk list is under a grace period, so a sweep
	// whose snapshot predates a consume cannot take a list that consume just kept.
	n, err := f.reg.PurgeExpiredHFStaging(t.Context())
	if err != nil || n != 1 {
		t.Fatalf("PurgeExpiredHFStaging = %d, %v, want the range only (1)", n, err)
	}
	if n := f.count(`SELECT count(*) FROM hf_xorb_chunks`); n != 1 {
		t.Fatalf("%d chunk lists inside the grace period, want 1", n)
	}
	f.exec(`UPDATE hf_xorb_chunks SET created_at = now() - interval '2 hours'`)
	if n, err := f.reg.PurgeExpiredHFStaging(t.Context()); err != nil || n != 1 {
		t.Fatalf("PurgeExpiredHFStaging after the grace period = %d, %v, want the chunk list (1)", n, err)
	}
	if n := f.count(`SELECT count(*) FROM hf_xorb_ranges`) + f.count(`SELECT count(*) FROM hf_xorb_chunks`); n != 0 {
		t.Fatalf("%d knowledge rows remain after the purge", n)
	}
}

func TestPurgeExpiredHFStaging_KeepsKnowledgeOfAPlacedBlob(t *testing.T) {
	f := newHFFixture(t)
	body := []byte("a xorb whose file stays placed")
	f.consumeWithRanges("alice", "a file", body)
	if _, err := f.reg.PurgeExpiredHFStaging(t.Context()); err != nil {
		t.Fatal(err)
	}
	if n := f.count(`SELECT count(*) FROM hf_xorb_ranges`) + f.count(`SELECT count(*) FROM hf_xorb_chunks`); n != 2 {
		t.Fatalf("%d knowledge rows remain, want 2", n)
	}
}

func TestHFXorbKnowledgeCounts_ReturnsChunkCountsWithoutTheIndex(t *testing.T) {
	f := newHFFixture(t)
	body := []byte("a counted known xorb")
	f.consumeWithRanges("alice", "a file", body)
	got, err := f.reg.HFXorbKnowledgeCounts(t.Context(), "hf-hosted", []string{xorbHash(body), "absent"})
	if err != nil || len(got) != 1 || got[xorbHash(body)] != 3 {
		t.Fatalf("HFXorbKnowledgeCounts = %v, %v, want one count of 3", got, err)
	}
	if got, err := f.reg.HFXorbKnowledgeCounts(t.Context(), "hf-hosted", nil); err != nil || len(got) != 0 {
		t.Fatalf("counts of no hashes = %v, %v, want none", got, err)
	}
}

func TestLinkHFBlobXorbs_RecordsNoRangesAndRepeatsHarmlessly(t *testing.T) {
	f := newHFFixture(t)
	d, err := f.stageRebuilt("alice", "a file")
	if err != nil {
		t.Fatal(err)
	}
	exp := time.Now().Add(registry.HFStagedBlobTTL)
	for range 2 {
		if err := f.reg.LinkHFBlobXorbs(t.Context(), "hf-hosted", "alice", d, []string{"a", "b"}, exp); err != nil {
			t.Fatal(err)
		}
	}
	if n := f.count(`SELECT count(*) FROM hf_staged_blob_xorbs`); n != 2 {
		t.Fatalf("%d links, want 2", n)
	}
	if n := f.count(`SELECT count(*) FROM hf_staged_blob_ranges`); n != 0 {
		t.Fatalf("%d staged ranges, want none: a retry skip checks no bytes", n)
	}
}
func TestStageHFRebuilt_RecordsRangesAndDroppingTheStagedBlobDropsThem(t *testing.T) {
	f := newHFFixture(t)
	if _, err := f.reg.StageHFRebuilt(t.Context(), registry.StageHFRebuiltParams{
		Repo: "hf-hosted", Actor: "alice", Size: 4, Want: sha256Digest([]byte("file")), Body: strings.NewReader("file"),
		Expires: time.Now().Add(time.Hour), Ranges: []registry.HFFileRange{{XorbHash: "a", ChunkStart: 0, ChunkEnd: 1, FileOffset: 0}},
	}); err != nil {
		t.Fatal(err)
	}
	if n := f.count(`SELECT count(*) FROM hf_staged_blob_ranges`); n != 1 {
		t.Fatalf("%d staged ranges, want 1", n)
	}
	f.exec(`UPDATE hf_staged_blobs SET expires_at = now() - interval '1 minute'`)
	if _, err := f.reg.PurgeExpiredHFStaging(t.Context()); err != nil {
		t.Fatal(err)
	}
	if n := f.count(`SELECT count(*) FROM hf_staged_blob_ranges`); n != 0 {
		t.Fatalf("%d staged ranges remain, want 0", n)
	}
}

func TestHFXorbKnowledge_ABlobPlacedOnlyInAnotherRepositoryIsNotKnowledge(t *testing.T) {
	f := newHFFixture(t)
	if _, err := f.reg.CreateRepository(t.Context(), registry.CreateRepositoryParams{
		Name: "hf-other", Type: model.RepoTypeHosted, Protocol: model.ProtocolHuggingFace,
	}); err != nil {
		t.Fatal(err)
	}
	body := []byte("a xorb whose file moved repositories")
	d := f.consumeWithRanges("alice", "a file", body)
	f.exec(`DELETE FROM repository_blobs WHERE digest = $1`, d.String())
	f.exec(`INSERT INTO repository_blobs (repo_id, digest) SELECT id, $1 FROM repositories WHERE name = 'hf-other'`, d.String())
	if got, err := f.reg.HFXorbKnowledge(t.Context(), "hf-hosted", wholeXorbTerms(xorbHash(body))); err != nil || len(got) != 0 {
		t.Fatalf("knowledge with the blob placed elsewhere = %v, %v, want none", got, err)
	}
	if got, err := f.reg.HFXorbKnowledgeCounts(t.Context(), "hf-hosted", []string{xorbHash(body)}); err != nil || len(got) != 0 {
		t.Fatalf("counts with the blob placed elsewhere = %v, %v, want none", got, err)
	}
}

func TestConsumeHFStaged_PromotesACoveredRangeSoDeletingTheOlderFileKeepsTheKnowledge(t *testing.T) {
	f := newHFFixture(t)
	body := []byte("a xorb covered twice")
	first := f.consumeWithRanges("alice", "first file", body) // places [0,3)
	// A second file takes [1,2) of the same xorb, which the first covers.
	if _, err := f.stageXorb("hf-hosted", "alice", body, verifyAll); err != nil {
		t.Fatal(err)
	}
	d2, err := f.reg.StageHFRebuilt(t.Context(), registry.StageHFRebuiltParams{
		Repo: "hf-hosted", Actor: "alice", Size: 11, Want: sha256Digest([]byte("second file")), Body: strings.NewReader("second file"),
		XorbHashes: []string{xorbHash(body)}, Expires: time.Now().Add(time.Hour),
		Ranges: []registry.HFFileRange{{XorbHash: xorbHash(body), ChunkStart: 1, ChunkEnd: 2, FileOffset: 0}},
	})
	if err != nil {
		t.Fatal(err)
	}
	f.exec(`INSERT INTO repository_blobs (repo_id, digest) SELECT id, $1 FROM repositories WHERE name = 'hf-hosted'`, d2.String())
	if err := f.reg.ConsumeHFStaged(t.Context(), "hf-hosted", "alice", []model.Digest{d2}); err != nil {
		t.Fatal(err)
	}
	if n := f.count(`SELECT count(*) FROM hf_xorb_ranges WHERE blob_digest = $1 AND chunk_start = 1 AND chunk_end = 2`, d2.String()); n != 1 {
		t.Fatalf("%d promoted ranges from the second file, want 1: a covered range is still knowledge", n)
	}
	f.exec(`DELETE FROM repository_blobs WHERE digest = $1`, first.String())
	if _, err := f.reg.PurgeExpiredHFStaging(t.Context()); err != nil {
		t.Fatal(err)
	}
	got, err := f.reg.HFXorbKnowledge(t.Context(), "hf-hosted", []registry.HFXorbTerm{{Xorb: xorbHash(body), ChunkStart: 1, ChunkEnd: 2}})
	if err != nil {
		t.Fatal(err)
	}
	rs := got[xorbHash(body)].Ranges
	if len(rs) != 1 || rs[0].Blob != d2 {
		t.Fatalf("knowledge after deleting the older file = %+v, want the newer file's range", rs)
	}
}

func TestConsumeHFStaged_PromotesNoMoreRangesToAXorbThatIsAtTheCap(t *testing.T) {
	f := newHFFixture(t)
	body := []byte("a xorb a hostile writer fills")
	first := f.consumeWithRanges("alice", "first file", body)
	// Fill the xorb to the cap (4096) with one-chunk ranges of the first file.
	f.addSingleChunkRanges(xorbHash(body), first, 10, 4095)
	if n := f.count(`SELECT count(*) FROM hf_xorb_ranges`); n != 4096 {
		t.Fatalf("%d ranges, want the cap (4096) before the second consume", n)
	}
	f.consumeWithRanges("alice", "second file, other bytes", body)
	if n := f.count(`SELECT count(*) FROM hf_xorb_ranges`); n != 4096 {
		t.Fatalf("%d ranges after the second consume, want the cap (4096)", n)
	}
}

func TestConsumeHFStaged_RefreshesAKeptChunkListSoThePurgeGraceStartsOver(t *testing.T) {
	f := newHFFixture(t)
	body := []byte("a xorb whose list is old")
	f.consumeWithRanges("alice", "first file", body)
	f.exec(`UPDATE hf_xorb_chunks SET created_at = now() - interval '2 hours'`)
	f.consumeWithRanges("alice", "second file, other bytes", body)
	if n := f.count(`SELECT count(*) FROM hf_xorb_chunks WHERE created_at > now() - interval '1 hour'`); n != 1 {
		t.Fatalf("%d chunk lists refreshed, want 1", n)
	}
}
func (f *evictFixture) placeOnly(mode string, d model.Digest) {
	f.t.Helper()
	f.exec(`DELETE FROM repository_blobs`)
	f.exec(`DELETE FROM files`)
	gone := "NULL"
	switch mode {
	case "repository_blobs":
		f.exec(`INSERT INTO repository_blobs (repo_id, digest) SELECT id, $1 FROM repositories WHERE name = 'hf-hosted'`, d.String())
		return
	case "neither":
		return
	case "files-gone-upstream":
		gone = "now()"
	}
	f.exec(`INSERT INTO packages (repo_id, normalized_name, display_name) SELECT id, 'acme-widget', 'acme/widget' FROM repositories WHERE name = 'hf-hosted' ON CONFLICT DO NOTHING`)
	f.exec(`INSERT INTO versions (package_id, version) SELECT id, 'main' FROM packages WHERE normalized_name = 'acme-widget' ON CONFLICT DO NOTHING`)
	f.exec(`INSERT INTO files (version_id, blob_digest, filename, media_type, upstream_gone_at) SELECT id, $1, 'm.bin', 'application/octet-stream', `+gone+` FROM versions WHERE version = 'main'`, d.String())
}

func TestHFXorbKnowledge_PlacementIsAFilesRowOrARepositoryBlobsRowAndNothingElse(t *testing.T) {
	tests := []struct {
		mode   string
		placed bool
	}{
		{"files", true},
		{"repository_blobs", true},
		{"neither", false},
		{"files-gone-upstream", false},
	}
	for _, tc := range tests {
		t.Run(tc.mode, func(t *testing.T) {
			f := newHFFixture(t)
			body := []byte("a xorb whose file is placed one way")
			first := f.consumeWithRanges("alice", "the first file", body)
			f.placeOnly(tc.mode, first)

			want := 0
			if tc.placed {
				want = 1
			}
			if got, err := f.reg.HFXorbKnowledge(t.Context(), "hf-hosted", wholeXorbTerms(xorbHash(body))); err != nil || len(got) != want {
				t.Fatalf("HFXorbKnowledge = %v, %v, want %d xorbs", got, err, want)
			}
			if got, err := f.reg.HFXorbKnowledgeCounts(t.Context(), "hf-hosted", []string{xorbHash(body)}); err != nil || len(got) != want {
				t.Fatalf("HFXorbKnowledgeCounts = %v, %v, want %d xorbs", got, err, want)
			}
			// Promote: a second file with the same range is kept whether or not the
			// first is placed, so deleting the older file loses nothing.
			f.consumeWithRanges("alice", "the second file, other bytes", body)
			if n := f.count(`SELECT count(*) FROM hf_xorb_ranges`); n != 2 {
				t.Fatalf("%d ranges after the second consume, want 2", n)
			}
			// Purge: the first file's range goes when it is unplaced.
			f.placeOnly(tc.mode, first)
			if _, err := f.reg.PurgeExpiredHFStaging(t.Context()); err != nil {
				t.Fatal(err)
			}
			if tc.placed {
				if n := f.count(`SELECT count(*) FROM hf_xorb_ranges WHERE blob_digest = $1`, first.String()); n != 1 {
					t.Errorf("the placed first file's range was purged")
				}
			} else if n := f.count(`SELECT count(*) FROM hf_xorb_ranges WHERE blob_digest = $1`, first.String()); n != 0 {
				t.Errorf("the unplaced first file's range survived the purge")
			}
			// The second file is placed in every case, so the list stays.
			if n := f.count(`SELECT count(*) FROM hf_xorb_chunks`); n != 1 {
				t.Errorf("chunk lists = %d, want 1", n)
			}
		})
	}
}

func TestDeleteHFXorbRange_DropsOneRangeOfOneRepositoryOnly(t *testing.T) {
	f := newHFFixture(t)
	body := []byte("a xorb with a range to drop")
	d := f.consumeWithRanges("alice", "a file", body)
	rng := registry.HFPlacedRange{ChunkStart: 0, ChunkEnd: 3, Blob: d, FileOffset: 5}
	if _, err := f.reg.CreateRepository(t.Context(), registry.CreateRepositoryParams{
		Name: "hf-other", Type: model.RepoTypeHosted, Protocol: model.ProtocolHuggingFace,
	}); err != nil {
		t.Fatal(err)
	}
	if err := f.reg.DeleteHFXorbRange(t.Context(), "hf-other", xorbHash(body), rng); err != nil {
		t.Fatal(err)
	}
	if n := f.count(`SELECT count(*) FROM hf_xorb_ranges`); n != 1 {
		t.Fatalf("another repository's delete removed a range (%d left)", n)
	}
	if err := f.reg.DeleteHFXorbRange(t.Context(), "hf-hosted", xorbHash(body), rng); err != nil {
		t.Fatal(err)
	}
	if n := f.count(`SELECT count(*) FROM hf_xorb_ranges`); n != 0 {
		t.Fatalf("%d ranges left, want 0", n)
	}
}

// wholeXorbTerms names a term over chunks [0, 3) of each xorb, the extent of
// the three-chunk xorbs these tests stage.
func wholeXorbTerms(hashes ...string) []registry.HFXorbTerm {
	out := make([]registry.HFXorbTerm, len(hashes))
	for i, h := range hashes {
		out[i] = registry.HFXorbTerm{Xorb: h, ChunkStart: 0, ChunkEnd: 3}
	}
	return out
}

// addSingleChunkRanges places n one-chunk ranges of a xorb, [first+i, first+i+1),
// each at its own offset in blob d.
func (f *evictFixture) addSingleChunkRanges(xorb string, d model.Digest, first, n int) {
	f.t.Helper()
	f.exec(`INSERT INTO hf_xorb_ranges (repo_id, xorb_hash, chunk_start, chunk_end, blob_digest, file_offset)
		SELECT r.id, $1, $2::int + g, $2::int + g + 1, $3, 1000 + g FROM repositories r, generate_series(0, $4::int - 1) g WHERE r.name = 'hf-hosted'`,
		xorb, first, d.String(), n)
}

func TestHFXorbKnowledge_ReturnsEveryRangeATermNeedsHoweverManyThereAre(t *testing.T) {
	tests := []struct {
		name       string
		start, end uint32
		want       int
	}{
		{"AWideTermGetsAllFortyDisjointRanges", 100, 140, 40},
		{"ANarrowTermGetsOnlyTheRangesItIntersects", 110, 115, 5},
		{"ATermBeyondEveryRangeGetsNone", 200, 210, 0},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			f := newHFFixture(t)
			body := []byte("a xorb fragmented by sparse edits")
			d := f.consumeWithRanges("alice", "a file", body)
			f.addSingleChunkRanges(xorbHash(body), d, 100, 40)
			// The read clamps a term to the kept list, so the list must reach the ranges.
			f.exec(`UPDATE hf_xorb_chunks SET chunk_count = 200`)
			got, err := f.reg.HFXorbKnowledge(t.Context(), "hf-hosted", []registry.HFXorbTerm{{Xorb: xorbHash(body), ChunkStart: tc.start, ChunkEnd: tc.end}})
			if err != nil {
				t.Fatal(err)
			}
			if n := len(got[xorbHash(body)].Ranges); n != tc.want {
				t.Fatalf("%d ranges, want %d", n, tc.want)
			}
		})
	}
}

func TestHFXorbKnowledge_LimitsATermToItsWidthWidestOverlapFirst(t *testing.T) {
	f := newHFFixture(t)
	body := []byte("a xorb with more ranges than a term needs")
	d := f.consumeWithRanges("alice", "a file", body) // [0,3)
	f.addSingleChunkRanges(xorbHash(body), d, 0, 3)   // [0,1) [1,2) [2,3)
	// All four ranges intersect [1,2), each by one chunk; the term is one chunk
	// wide, so one range comes back.
	got, err := f.reg.HFXorbKnowledge(t.Context(), "hf-hosted", []registry.HFXorbTerm{{Xorb: xorbHash(body), ChunkStart: 1, ChunkEnd: 2}})
	if err != nil {
		t.Fatal(err)
	}
	if n := len(got[xorbHash(body)].Ranges); n != 1 {
		t.Fatalf("%d ranges for a one-chunk term, want 1", n)
	}
	// A term the wide range overlaps by three chunks and each narrow one by one
	// puts the wide range first.
	got, err = f.reg.HFXorbKnowledge(t.Context(), "hf-hosted", []registry.HFXorbTerm{{Xorb: xorbHash(body), ChunkStart: 0, ChunkEnd: 1}, {Xorb: xorbHash(body), ChunkStart: 0, ChunkEnd: 3}})
	if err != nil {
		t.Fatal(err)
	}
	var wide bool
	for _, r := range got[xorbHash(body)].Ranges {
		wide = wide || (r.ChunkStart == 0 && r.ChunkEnd == 3)
	}
	if !wide {
		t.Fatalf("ranges = %+v, want the wide [0,3) among them", got[xorbHash(body)].Ranges)
	}
}

func TestHFXorbKnowledge_AnUnplacedBlobsRangesAreNotReturnedForATerm(t *testing.T) {
	f := newHFFixture(t)
	body := []byte("a xorb whose file is unplaced")
	d := f.consumeWithRanges("alice", "a file", body)
	f.addSingleChunkRanges(xorbHash(body), d, 100, 3)
	f.exec(`UPDATE hf_xorb_chunks SET chunk_count = 200`)
	f.exec(`DELETE FROM repository_blobs`)
	got, err := f.reg.HFXorbKnowledge(t.Context(), "hf-hosted", []registry.HFXorbTerm{{Xorb: xorbHash(body), ChunkStart: 100, ChunkEnd: 103}})
	if err != nil || len(got) != 0 {
		t.Fatalf("knowledge = %v, %v, want none", got, err)
	}
}

func TestHFXorbKnowledge_ATermOverAXorbWithNoChunkListReturnsNoRows(t *testing.T) {
	f := newHFFixture(t)
	body := []byte("a xorb whose list is gone")
	d := f.consumeWithRanges("alice", "a file", body)
	f.exec(`DELETE FROM hf_xorb_chunks`)
	got, err := f.reg.HFXorbKnowledge(t.Context(), "hf-hosted", []registry.HFXorbTerm{{Xorb: xorbHash(body), ChunkStart: 0, ChunkEnd: 3}})
	if err != nil || len(got) != 0 {
		t.Fatalf("knowledge = %v, %v, want none", got, err)
	}
	_ = d
}

func TestHFXorbKnowledge_AHugeTermIsLimitedToTheKeptListNotTheClaimedWidth(t *testing.T) {
	f := newHFFixture(t)
	body := []byte("a xorb with many ranges and a short list")
	d := f.consumeWithRanges("alice", "a file", body) // list of 3 chunks
	f.addSingleChunkRanges(xorbHash(body), d, 0, 40)
	got, err := f.reg.HFXorbKnowledge(t.Context(), "hf-hosted", []registry.HFXorbTerm{{Xorb: xorbHash(body), ChunkStart: 1, ChunkEnd: 1 << 30}})
	if err != nil {
		t.Fatal(err)
	}
	if n := len(got[xorbHash(body)].Ranges); n > 2 {
		t.Fatalf("%d ranges for a term spanning 2 chunks of the list, want at most 2", n)
	}
}
