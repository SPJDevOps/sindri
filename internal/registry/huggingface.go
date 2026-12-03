package registry

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"io"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/spj/sindri/internal/cas"
	"github.com/spj/sindri/internal/db"
	"github.com/spj/sindri/internal/model"
	"github.com/spj/sindri/internal/storage"
)

var (
	// ErrHFRevisionNotFound means the repository exists but the revision does
	// not: no such ref and no such commit. The adapter answers RevisionNotFound.
	ErrHFRevisionNotFound = errors.New("revision not found")

	// ErrHFParentMismatch means a commit named a parent that is not the branch's
	// current commit. The Hub answers 412.
	ErrHFParentMismatch = errors.New("parent commit is not the head of the branch")

	// ErrHFCommitCollision means two different trees share a 40-hex commit id.
	// About 2^80 work to produce on purpose; refused rather than served.
	ErrHFCommitCollision = errors.New("commit id belongs to a different tree")

	// ErrHFRefKind means a ref name is already a branch where a tag was asked
	// for, or the reverse.
	ErrHFRefKind = errors.New("ref exists with another kind")
)

// hfMediaType is the media type of every file in a commit.
const hfMediaType = "application/octet-stream"

// HFFile is one file of a commit: where it is in the tree, what it weighs, and
// which blob holds it.
type HFFile struct {
	Path   string
	Size   int64
	Digest model.Digest // sha256 of the content
	// OID is the git blob id the Hub shows for the file. For an LFS file it is
	// the id of the pointer, not of the content.
	OID string
	LFS bool
}

// Entry is the tree-document form of the file.
func (f HFFile) Entry() model.HFEntry {
	e := model.HFEntry{Type: "file", Path: f.Path, Size: f.Size, OID: f.OID}
	if f.LFS {
		e.LFS = &model.HFLFS{
			OID: f.Digest, Size: f.Size,
			PointerSize: int64(len(model.HFLFSPointer(f.Digest.Hex(), f.Size))),
		}
	}
	return e
}

// hfFileMeta is what a files row's metadata holds for a Hugging Face file.
type hfFileMeta struct {
	OID string `json:"oid"`
	LFS bool   `json:"lfs"`
}

// HFRevisionRef is a revision resolved inside one hosted repository.
type HFRevisionRef struct {
	Commit string
	// Ref is the ref name when the revision was one, empty for a commit id.
	Ref string
	// RefKind is "branch" or "tag" with Ref.
	RefKind string
}

// HFRepoRef is a branch or tag and the commit it points at.
type HFRepoRef struct {
	Name   string
	Kind   string
	Commit string
}

// HFCommit is a commit as the UI lists it.
type HFCommit struct {
	ID          string
	Manifest    model.Digest // the manifest's sha256; the zero Digest for a proxied commit
	PublishedAt time.Time
	Files       int64
	Size        int64
	Refs        []HFRepoRef
}

// RequireHFRepository returns the named Hugging Face repository, or ErrNotFound
// or ErrWrongProtocol.
func (r *Registry) RequireHFRepository(ctx context.Context, name string) (model.Repository, error) {
	repo, err := r.requireHFRepo(ctx, r.q, name)
	if err != nil {
		return model.Repository{}, err
	}
	return repositoryFromRow(repo), nil
}

func (r *Registry) requireHFRepo(ctx context.Context, q *db.Queries, name string) (db.Repository, error) {
	repo, err := q.GetRepositoryByName(ctx, name)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return db.Repository{}, ErrNotFound
		}
		return db.Repository{}, fmt.Errorf("looking up repository %s: %w", name, err)
	}
	if repo.Protocol != string(model.ProtocolHuggingFace) {
		return db.Repository{}, ErrWrongProtocol
	}
	return repo, nil
}

// hfPackage loads the package a repository id names, in a repository of the
// protocol. It is ErrNotFound when the id was never committed or cached.
func (r *Registry) hfPackage(ctx context.Context, q *db.Queries, repoName string, kind model.HFKind, id string) (db.Repository, db.Package, error) {
	repo, err := r.requireHFRepo(ctx, q, repoName)
	if err != nil {
		return db.Repository{}, db.Package{}, err
	}
	if !kind.Valid() || id == "" {
		return db.Repository{}, db.Package{}, ErrNotFound
	}
	pkg, err := q.GetPackageByRepoAndName(ctx, db.GetPackageByRepoAndNameParams{
		RepoID: repo.ID, NormalizedName: NormalizeName(model.ProtocolHuggingFace, kind.Package(id)),
	})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return db.Repository{}, db.Package{}, ErrNotFound
		}
		return db.Repository{}, db.Package{}, fmt.Errorf("looking up %s: %w", kind.Package(id), err)
	}
	return repo, pkg, nil
}

// HFRepoExists reports whether a hosted repository has a package for the id.
func (r *Registry) HFRepoExists(ctx context.Context, repoName string, kind model.HFKind, id string) (bool, error) {
	_, _, err := r.hfPackage(ctx, r.q, repoName, kind, id)
	if errors.Is(err, ErrNotFound) {
		return false, nil
	}
	return err == nil, err
}

// ResolveHFRevision resolves a revision, a branch or tag name (refs/heads/X and
// refs/tags/X included) or a 40-hex commit id, inside one repository. A repository
// without the id is ErrNotFound; one without the revision, ErrHFRevisionNotFound.
func (r *Registry) ResolveHFRevision(ctx context.Context, repoName string, kind model.HFKind, id, rev string) (HFRevisionRef, error) {
	_, pkg, err := r.hfPackage(ctx, r.q, repoName, kind, id)
	if err != nil {
		return HFRevisionRef{}, err
	}
	return r.resolveHFRevision(ctx, r.q, pkg, rev)
}

func (r *Registry) resolveHFRevision(ctx context.Context, q *db.Queries, pkg db.Package, rev string) (HFRevisionRef, error) {
	if model.IsCommitID(rev) {
		if _, err := q.GetVersion(ctx, db.GetVersionParams{PackageID: pkg.ID, Version: rev}); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return HFRevisionRef{}, ErrHFRevisionNotFound
			}
			return HFRevisionRef{}, fmt.Errorf("looking up commit %s: %w", rev, err)
		}
		return HFRevisionRef{Commit: rev}, nil
	}
	ref, err := model.ParseHFRef(rev)
	if err != nil {
		return HFRevisionRef{}, ErrHFRevisionNotFound
	}
	row, err := q.GetHFRef(ctx, db.GetHFRefParams{PackageID: pkg.ID, Ref: ref.Name})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return HFRevisionRef{}, ErrHFRevisionNotFound
		}
		return HFRevisionRef{}, fmt.Errorf("looking up ref %s: %w", ref.Name, err)
	}
	if ref.Kind != "" && ref.Kind != row.Kind {
		return HFRevisionRef{}, ErrHFRevisionNotFound
	}
	return HFRevisionRef{Commit: row.Version, Ref: row.Ref, RefKind: row.Kind}, nil
}

// HFCommitFiles lists the files of one commit of a repository, sorted by path.
// It reads rows only and does not look at the manifest: a route that needs one
// file must not pay for the whole tree, and one that needs the tree reads it
// here. HFRevisionFiles is the read that also keeps the manifest whole.
func (r *Registry) HFCommitFiles(ctx context.Context, repoName string, kind model.HFKind, id, commit string) ([]HFFile, error) {
	_, files, _, err := r.hfCommit(ctx, repoName, kind, id, commit)
	return files, err
}

func (r *Registry) hfCommit(ctx context.Context, repoName string, kind model.HFKind, id, commit string) (db.Repository, []HFFile, db.Version, error) {
	repo, pkg, err := r.hfPackage(ctx, r.q, repoName, kind, id)
	if err != nil {
		return db.Repository{}, nil, db.Version{}, err
	}
	ver, err := r.q.GetVersion(ctx, db.GetVersionParams{PackageID: pkg.ID, Version: commit})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return db.Repository{}, nil, db.Version{}, ErrHFRevisionNotFound
		}
		return db.Repository{}, nil, db.Version{}, fmt.Errorf("looking up commit %s: %w", commit, err)
	}
	files, err := r.hfFilesOf(ctx, r.q, ver.ID)
	if err != nil {
		return db.Repository{}, nil, db.Version{}, err
	}
	return repo, files, ver, nil
}

// HFRevisionFiles is HFCommitFiles for the revision route, which also makes sure
// a hosted commit's manifest is whole: the manifest is a pure function of the
// commit's rows, so one the garbage collector took, or one a rollback left
// unrecorded, is written again byte for byte (ADR 37 decision 3). It is the only
// read that does this, so a file request stays one row.
func (r *Registry) HFRevisionFiles(ctx context.Context, repoName string, kind model.HFKind, id, commit string) ([]HFFile, error) {
	repo, files, ver, err := r.hfCommit(ctx, repoName, kind, id, commit)
	if err != nil {
		return nil, err
	}
	if repo.Type == string(model.RepoTypeHosted) {
		if err := r.ensureHFManifest(ctx, repo, ver, files); err != nil {
			return nil, err
		}
	}
	return files, nil
}

func (r *Registry) hfFilesOf(ctx context.Context, q *db.Queries, versionID uuid.UUID) ([]HFFile, error) {
	rows, err := q.ListHFCommitFiles(ctx, versionID)
	if err != nil {
		return nil, fmt.Errorf("listing files of a commit: %w", err)
	}
	out := make([]HFFile, 0, len(rows))
	for _, row := range rows {
		digest, err := model.ParseDigest(row.BlobDigest)
		if err != nil {
			return nil, fmt.Errorf("stored digest %q: %w", row.BlobDigest, err)
		}
		var meta hfFileMeta
		if len(row.Metadata) > 0 {
			if err := json.Unmarshal(row.Metadata, &meta); err != nil {
				return nil, fmt.Errorf("metadata of %s: %w", row.Filename, err)
			}
		}
		out = append(out, HFFile{Path: row.Filename, Size: row.BlobSize, Digest: digest, OID: meta.OID, LFS: meta.LFS})
	}
	return out, nil
}

// hfManifest is the canonical manifest of a tree and its digest.
func hfManifest(files []HFFile) (manifest []byte, digest model.Digest) {
	mf := make([]model.HFManifestFile, len(files))
	for i, f := range files {
		mf[i] = model.HFManifestFile{Path: f.Path, SHA256: f.Digest, Size: f.Size}
	}
	manifest = model.CanonicalHFManifest(mf)
	d := model.NewDigester(model.AlgorithmSHA256)
	_, _ = d.Write(manifest)
	return manifest, d.Digest()
}

// ensureHFManifest makes a hosted commit's manifest whole. A manifest that no
// longer hashes to the recorded digest means the rows changed under it, which is
// an error and never silently repaired. When the digest was never recorded, as
// after a rollback to a binary that does not know the column, the manifest is
// rebuilt from the rows, must give the commit id the version carries, and is
// recorded.
func (r *Registry) ensureHFManifest(ctx context.Context, repo db.Repository, ver db.Version, files []HFFile) error {
	manifest, got := hfManifest(files)
	if ver.ManifestDigest.Valid {
		want, err := model.ParseDigest(ver.ManifestDigest.String)
		if err != nil {
			return fmt.Errorf("stored manifest digest %q: %w", ver.ManifestDigest.String, err)
		}
		if got != want {
			return fmt.Errorf("rebuilding manifest %s: the commit's rows hash to %s", want, got)
		}
		if _, err := r.cas.Stat(ctx, want); err == nil {
			return nil
		} else if !errors.Is(err, storage.ErrNotFound) {
			return fmt.Errorf("checking manifest %s: %w", want, err)
		}
		if _, err := r.cas.PutBytes(ctx, manifest); err != nil {
			return fmt.Errorf("rebuilding manifest %s: %w", want, err)
		}
		return nil
	}
	if model.HFCommitID(got) != ver.Version {
		return fmt.Errorf("backfilling the manifest of %s: its rows hash to commit %s", ver.Version, model.HFCommitID(got))
	}
	info, err := r.cas.PutBytes(ctx, manifest)
	if err != nil {
		return fmt.Errorf("backfilling the manifest of %s: %w", ver.Version, err)
	}
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("beginning manifest backfill: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	q := r.q.WithTx(tx)
	if _, err := q.UpsertBlob(ctx, db.UpsertBlobParams{Digest: info.Digest.String(), Size: info.Size, StorageBackend: r.backend}); err != nil {
		return fmt.Errorf("recording manifest %s: %w", info.Digest, err)
	}
	if err := q.SetVersionManifest(ctx, db.SetVersionManifestParams{ID: ver.ID, ManifestDigest: textCursor(info.Digest.String())}); err != nil {
		return fmt.Errorf("recording the manifest of %s: %w", ver.Version, err)
	}
	prov := model.Provenance{SourceType: model.ProvenanceHFCommit}
	if err := r.recordSubject(ctx, q, repo, info.Digest, info.Size, model.SubjectKindHFCommit, prov, false); err != nil {
		return err
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("committing manifest backfill: %w", err)
	}
	return nil
}

// OpenHFFile opens one file of a commit through the placement check (I2). length
// below zero reads to the end. The file's row is looked up by repository, id,
// commit and path, so a blob placed only in another repository is not found here.
// ErrNotFound means no such file; ErrNotPlaced, a row whose blob is not placed.
func (r *Registry) OpenHFFile(ctx context.Context, repoName string, kind model.HFKind, id, commit, path string, off, length int64) (HFFile, io.ReadCloser, error) {
	if _, err := r.requireHFRepo(ctx, r.q, repoName); err != nil {
		return HFFile{}, nil, err
	}
	row, err := r.q.GetHFFile(ctx, db.GetHFFileParams{
		Name: repoName, NormalizedName: NormalizeName(model.ProtocolHuggingFace, kind.Package(id)),
		Version: commit, Filename: path,
	})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return HFFile{}, nil, ErrNotFound
		}
		return HFFile{}, nil, fmt.Errorf("resolving %s in %s: %w", path, commit, err)
	}
	pf, rc, err := r.openPlacedFileRange(ctx, repoName, db.GetFileByFilenameRow(row), off, length)
	if err != nil {
		return HFFile{}, nil, err
	}
	var meta hfFileMeta
	if len(pf.Metadata) > 0 {
		if err := json.Unmarshal(pf.Metadata, &meta); err != nil {
			_ = rc.Close()
			return HFFile{}, nil, fmt.Errorf("metadata of %s: %w", path, err)
		}
	}
	return HFFile{Path: path, Size: pf.Size, Digest: pf.Digest, OID: meta.OID, LFS: meta.LFS}, rc, nil
}

// openPlacedFileRange is openPlacedFile for part of a file. The whole read goes
// through openPlacedFile, so the placement check stays in one place.
func (r *Registry) openPlacedFileRange(ctx context.Context, repo string, row db.GetFileByFilenameRow, off, length int64) (PackageFile, io.ReadCloser, error) {
	if off == 0 && length < 0 {
		return r.openPlacedFile(ctx, repo, row)
	}
	digest, err := model.ParseDigest(row.BlobDigest)
	if err != nil {
		return PackageFile{}, nil, fmt.Errorf("stored digest %q: %w", row.BlobDigest, err)
	}
	if err := r.CheckPlacement(ctx, repo, digest); err != nil {
		return PackageFile{}, nil, err
	}
	rc, err := r.cas.GetRange(ctx, digest, off, length)
	if err != nil {
		return PackageFile{}, nil, fmt.Errorf("reading blob %s: %w", digest, err)
	}
	return PackageFile{
		ID: row.ID.String(), VersionID: row.VersionID.String(), Version: row.Version, Digest: digest,
		Filename: row.Filename, MediaType: row.MediaType, Size: row.BlobSize, Metadata: row.Metadata,
	}, rc, nil
}

// HFRefs lists the branches and tags of one repository id.
func (r *Registry) HFRefs(ctx context.Context, repoName string, kind model.HFKind, id string) ([]HFRepoRef, error) {
	_, pkg, err := r.hfPackage(ctx, r.q, repoName, kind, id)
	if err != nil {
		return nil, err
	}
	rows, err := r.q.ListHFRefs(ctx, pkg.ID)
	if err != nil {
		return nil, fmt.Errorf("listing refs of %s: %w", kind.Package(id), err)
	}
	out := make([]HFRepoRef, len(rows))
	for i, row := range rows {
		out[i] = HFRepoRef{Name: row.Ref, Kind: row.Kind, Commit: row.Version}
	}
	return out, nil
}

// HFCommits lists the commits of a repository id, newest first, with the refs
// that point at each.
func (r *Registry) HFCommits(ctx context.Context, repoName string, kind model.HFKind, id string) ([]HFCommit, error) {
	_, pkg, err := r.hfPackage(ctx, r.q, repoName, kind, id)
	if err != nil {
		return nil, err
	}
	rows, err := r.q.ListHFCommits(ctx, pkg.ID)
	if err != nil {
		return nil, fmt.Errorf("listing commits of %s: %w", kind.Package(id), err)
	}
	refs, err := r.q.ListHFRefs(ctx, pkg.ID)
	if err != nil {
		return nil, fmt.Errorf("listing refs of %s: %w", kind.Package(id), err)
	}
	out := make([]HFCommit, len(rows))
	for i, row := range rows {
		c := HFCommit{ID: row.Version, PublishedAt: row.PublishedAt.Time, Files: row.FileCount, Size: row.TotalSize}
		if row.ManifestDigest.Valid {
			if d, err := model.ParseDigest(row.ManifestDigest.String); err == nil {
				c.Manifest = d
			}
		}
		for _, ref := range refs {
			if ref.Version == row.Version {
				c.Refs = append(c.Refs, HFRepoRef{Name: ref.Ref, Kind: ref.Kind, Commit: ref.Version})
			}
		}
		out[i] = c
	}
	return out, nil
}

// HFPut is one file a commit adds or replaces. Give it bytes (Body and Size), or,
// for an LFS file whose blob is already stored, its Existing digest and Size. The
// caller of the second form has already decided the blob may be used (I2); this
// function only refuses a blob it cannot find.
type HFPut struct {
	Path string
	Body io.Reader
	Size int64
	// Existing, when valid, names a stored blob instead of Body. Only an LFS file
	// can use it: a regular file's git id needs its bytes.
	Existing model.Digest
	LFS      bool
}

// CommitHFParams describes one commit to a hosted Hugging Face repository.
type CommitHFParams struct {
	Repo string
	Kind model.HFKind
	// ID is the repository id as written, "namespace/name".
	ID string
	// Branch defaults to main. A repository's first commit creates it.
	Branch string
	// ParentCommit, when set, must be the branch's current commit.
	ParentCommit string
	Message      string
	Actor        string

	Put           []HFPut
	DeleteFiles   []string
	DeleteFolders []string // directory paths, with or without a trailing slash

	Provenance model.Provenance
}

// CommitHFResult says what a commit did.
type CommitHFResult struct {
	// Commit is the 40-hex id clients see; Digest is the manifest's sha256 and
	// the subject's identity.
	Commit string
	Digest model.Digest
	// Created is false when the tree already existed and was reused.
	Created bool
}

// CommitHF creates a commit in a hosted Hugging Face repository: it stores the
// bytes through the content-addressed store, computes the new tree from the
// branch's current one plus the operations, writes the canonical manifest, and
// moves the branch. A tree that already exists is reused and only the branch
// moves. It is what tests and seeding call, and what the upload routes will call
// once they have decided which blobs a caller may commit.
func (r *Registry) CommitHF(ctx context.Context, p CommitHFParams) (CommitHFResult, error) {
	if !p.Kind.Valid() {
		return CommitHFResult{}, fmt.Errorf("%w: repository kind %q", ErrInvalidInput, p.Kind)
	}
	if err := model.ValidHFRepoID(p.ID, true); err != nil {
		return CommitHFResult{}, fmt.Errorf("%w: %w", ErrInvalidInput, err)
	}
	branch := p.Branch
	if branch == "" {
		branch = "main"
	}
	ref, err := model.ParseHFRef(branch)
	if err != nil {
		return CommitHFResult{}, fmt.Errorf("%w: %w", ErrInvalidInput, err)
	}
	if ref.Kind == "tag" {
		return CommitHFResult{}, fmt.Errorf("%w: a commit goes to a branch, not the tag %s", ErrInvalidInput, ref.Name)
	}
	repo, err := r.requireHFRepo(ctx, r.q, p.Repo)
	if err != nil {
		return CommitHFResult{}, err
	}
	if repo.Type != string(model.RepoTypeHosted) {
		return CommitHFResult{}, fmt.Errorf("%w: %s is %s", ErrReadOnly, p.Repo, repo.Type)
	}

	puts, err := r.storeHFPuts(ctx, p.Put)
	if err != nil {
		return CommitHFResult{}, err
	}

	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return CommitHFResult{}, fmt.Errorf("beginning commit transaction: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	q := r.q.WithTx(tx)

	for _, f := range puts {
		if _, err := q.UpsertBlob(ctx, db.UpsertBlobParams{Digest: f.Digest.String(), Size: f.Size, StorageBackend: r.backend}); err != nil {
			return CommitHFResult{}, fmt.Errorf("recording blob %s: %w", f.Digest, err)
		}
	}
	pkg, err := q.GetOrCreatePackage(ctx, db.GetOrCreatePackageParams{
		RepoID: repo.ID, NormalizedName: NormalizeName(model.ProtocolHuggingFace, p.Kind.Package(p.ID)),
		DisplayName: p.Kind.Package(p.ID),
	})
	if err != nil {
		return CommitHFResult{}, fmt.Errorf("ensuring %s: %w", p.Kind.Package(p.ID), err)
	}
	if _, err := q.LockPackage(ctx, pkg.ID); err != nil {
		return CommitHFResult{}, fmt.Errorf("locking %s: %w", p.Kind.Package(p.ID), err)
	}

	var base []HFFile
	var fromCommit string
	head, err := q.GetHFRef(ctx, db.GetHFRefParams{PackageID: pkg.ID, Ref: ref.Name})
	switch {
	case err == nil:
		if head.Kind != "branch" {
			return CommitHFResult{}, fmt.Errorf("%w: %s is a %s", ErrHFRefKind, ref.Name, head.Kind)
		}
		fromCommit = head.Version
		headVer, verr := q.GetVersion(ctx, db.GetVersionParams{PackageID: pkg.ID, Version: head.Version})
		if verr != nil {
			return CommitHFResult{}, fmt.Errorf("reading head of %s: %w", ref.Name, verr)
		}
		if base, err = r.hfFilesOf(ctx, q, headVer.ID); err != nil {
			return CommitHFResult{}, err
		}
	case errors.Is(err, pgx.ErrNoRows):
		// A first commit creates its branch. After that a missing branch is a
		// missing revision, not a place to start a second history.
		refs, lerr := q.ListHFRefs(ctx, pkg.ID)
		if lerr != nil {
			return CommitHFResult{}, fmt.Errorf("listing refs of %s: %w", p.ID, lerr)
		}
		if len(refs) > 0 {
			return CommitHFResult{}, ErrHFRevisionNotFound
		}
	default:
		return CommitHFResult{}, fmt.Errorf("reading ref %s: %w", ref.Name, err)
	}
	if p.ParentCommit != "" && p.ParentCommit != fromCommit {
		return CommitHFResult{}, ErrHFParentMismatch
	}

	tree := applyHFOps(base, puts, p.DeleteFiles, p.DeleteFolders)
	manifest, digest := hfManifest(tree)
	commit := model.HFCommitID(digest)

	existing, err := q.GetVersion(ctx, db.GetVersionParams{PackageID: pkg.ID, Version: commit})
	created := false
	var ver db.Version
	switch {
	case err == nil:
		if existing.ManifestDigest.Valid && existing.ManifestDigest.String != digest.String() {
			return CommitHFResult{}, fmt.Errorf("%w: %s", ErrHFCommitCollision, commit)
		}
		ver = existing
	case errors.Is(err, pgx.ErrNoRows):
		created = true
		ver, err = q.InsertVersionExclusive(ctx, db.InsertVersionExclusiveParams{PackageID: pkg.ID, Version: commit})
		if err != nil {
			return CommitHFResult{}, fmt.Errorf("creating commit %s: %w", commit, err)
		}
	default:
		return CommitHFResult{}, fmt.Errorf("looking up commit %s: %w", commit, err)
	}

	info, err := r.cas.PutBytes(ctx, manifest)
	if err != nil {
		return CommitHFResult{}, fmt.Errorf("storing the manifest of %s: %w", commit, err)
	}
	if _, err := q.UpsertBlob(ctx, db.UpsertBlobParams{Digest: info.Digest.String(), Size: info.Size, StorageBackend: r.backend}); err != nil {
		return CommitHFResult{}, fmt.Errorf("recording manifest %s: %w", info.Digest, err)
	}
	if created || !existing.ManifestDigest.Valid {
		if err := q.SetVersionManifest(ctx, db.SetVersionManifestParams{ID: ver.ID, ManifestDigest: textCursor(digest.String())}); err != nil {
			return CommitHFResult{}, fmt.Errorf("recording the manifest of %s: %w", commit, err)
		}
	}
	if created {
		for _, f := range tree {
			meta, err := json.Marshal(hfFileMeta{OID: f.OID, LFS: f.LFS})
			if err != nil {
				return CommitHFResult{}, fmt.Errorf("encoding metadata of %s: %w", f.Path, err)
			}
			if _, err := q.UpsertFile(ctx, db.UpsertFileParams{
				VersionID: ver.ID, BlobDigest: f.Digest.String(), Filename: f.Path, MediaType: hfMediaType, Metadata: meta,
			}); err != nil {
				return CommitHFResult{}, fmt.Errorf("placing %s: %w", f.Path, err)
			}
		}
	}
	prov := p.Provenance
	if prov.SourceType == "" {
		prov.SourceType = model.ProvenanceHFCommit
	}
	if err := r.recordSubject(ctx, q, repo, digest, info.Size, model.SubjectKindHFCommit, prov, false); err != nil {
		return CommitHFResult{}, err
	}
	if err := moveHFRef(ctx, q, repo.Name, pkg, ref.Name, "branch", fromCommit, ver, p.Actor, p.Message); err != nil {
		return CommitHFResult{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return CommitHFResult{}, fmt.Errorf("committing: %w", err)
	}
	return CommitHFResult{Commit: commit, Digest: digest, Created: created}, nil
}

// CreateHFRef points a new tag or branch at an existing commit and records the
// move. A name that is already a ref of the other kind is ErrHFRefKind. Moving a
// ref of the same kind is allowed, as for a branch.
func (r *Registry) CreateHFRef(ctx context.Context, repoName string, kind model.HFKind, id, name, refKind, commit, actor, message string) error {
	ref, err := model.ParseHFRef(name)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrInvalidInput, err)
	}
	if refKind != "branch" && refKind != "tag" || (ref.Kind != "" && ref.Kind != refKind) {
		return fmt.Errorf("%w: ref kind %q for %s", ErrInvalidInput, refKind, name)
	}
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("beginning ref transaction: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	q := r.q.WithTx(tx)
	repo, pkg, err := r.hfPackage(ctx, q, repoName, kind, id)
	if err != nil {
		return err
	}
	if repo.Type != string(model.RepoTypeHosted) {
		return fmt.Errorf("%w: %s is %s", ErrReadOnly, repoName, repo.Type)
	}
	if _, err := q.LockPackage(ctx, pkg.ID); err != nil {
		return fmt.Errorf("locking %s: %w", id, err)
	}
	ver, err := q.GetVersion(ctx, db.GetVersionParams{PackageID: pkg.ID, Version: commit})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrHFRevisionNotFound
		}
		return fmt.Errorf("looking up commit %s: %w", commit, err)
	}
	var from string
	switch cur, err := q.GetHFRef(ctx, db.GetHFRefParams{PackageID: pkg.ID, Ref: ref.Name}); {
	case err == nil:
		if cur.Kind != refKind {
			return fmt.Errorf("%w: %s is a %s", ErrHFRefKind, ref.Name, cur.Kind)
		}
		from = cur.Version
	case !errors.Is(err, pgx.ErrNoRows):
		return fmt.Errorf("reading ref %s: %w", ref.Name, err)
	}
	if err := moveHFRef(ctx, q, repo.Name, pkg, ref.Name, refKind, from, ver, actor, message); err != nil {
		return err
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("committing ref: %w", err)
	}
	return nil
}

// moveHFRef points ref at ver and appends the event, also when the ref already
// pointed there: the actor and message of a commit are history even when the
// tree did not change.
func moveHFRef(ctx context.Context, q *db.Queries, repoName string, pkg db.Package, ref, kind, from string, ver db.Version, actor, message string) error {
	if err := q.UpsertHFRef(ctx, db.UpsertHFRefParams{PackageID: pkg.ID, Ref: ref, Kind: kind, VersionID: ver.ID}); err != nil {
		return fmt.Errorf("moving ref %s: %w", ref, err)
	}
	if err := q.InsertHFRefEvent(ctx, db.InsertHFRefEventParams{
		Repository: repoName, Package: pkg.DisplayName, Ref: ref, Kind: kind,
		FromCommit: textCursor(from), ToCommit: textCursor(ver.Version), Actor: actor, Message: textCursor(message),
	}); err != nil {
		return fmt.Errorf("recording the move of %s: %w", ref, err)
	}
	return nil
}

// storeHFPuts stores each put's bytes through the CAS and returns the files as
// the tree will hold them. It runs before the transaction, as Publish does.
func (r *Registry) storeHFPuts(ctx context.Context, puts []HFPut) ([]HFFile, error) {
	seen := map[string]bool{}
	out := make([]HFFile, 0, len(puts))
	for _, put := range puts {
		if err := model.ValidHFFilePath(put.Path); err != nil {
			return nil, fmt.Errorf("%w: %w", ErrInvalidInput, err)
		}
		if seen[put.Path] {
			return nil, fmt.Errorf("%w: %s appears twice in one commit", ErrInvalidInput, put.Path)
		}
		seen[put.Path] = true
		if put.Size < 0 {
			return nil, fmt.Errorf("%w: %s needs its size", ErrInvalidInput, put.Path)
		}
		file := HFFile{Path: put.Path, Size: put.Size, LFS: put.LFS}
		switch {
		case put.Existing.Valid():
			if !put.LFS {
				return nil, fmt.Errorf("%w: %s: only an LFS file can name a stored blob", ErrInvalidInput, put.Path)
			}
			// The write intent: refresh the row so the collector cannot take the
			// blob between the caller's check and this commit (ADR 19).
			n, err := r.q.TouchBlob(ctx, put.Existing.String())
			if err != nil {
				return nil, fmt.Errorf("touching blob %s: %w", put.Existing, err)
			}
			if n == 0 {
				return nil, fmt.Errorf("%w: %s", ErrBlobUnknown, put.Existing)
			}
			file.Digest = put.Existing
		case put.Body == nil:
			return nil, fmt.Errorf("%w: %s has no bytes", ErrInvalidInput, put.Path)
		default:
			var gitHash hash.Hash
			body := put.Body
			if !put.LFS {
				gitHash = model.NewGitBlobHash(put.Size)
				body = io.TeeReader(body, gitHash)
			}
			info, err := r.cas.Put(ctx, body, model.Digest{}, put.Size)
			if err != nil {
				if errors.Is(err, cas.ErrSizeMismatch) {
					return nil, fmt.Errorf("%w: %s is not %d bytes", ErrInvalidInput, put.Path, put.Size)
				}
				return nil, fmt.Errorf("storing %s: %w", put.Path, err)
			}
			file.Digest = info.Digest
			file.Size = info.Size
			if gitHash != nil {
				file.OID = model.GitOID(gitHash)
			}
		}
		if put.LFS {
			file.OID = model.GitBlobOID(model.HFLFSPointer(file.Digest.Hex(), file.Size))
		}
		out = append(out, file)
	}
	return out, nil
}

// applyHFOps returns base with the deletions and puts applied, sorted by path.
// Deletions come first, so a commit may replace a folder's contents.
func applyHFOps(base, puts []HFFile, deleteFiles, deleteFolders []string) []HFFile {
	tree := make(map[string]HFFile, len(base)+len(puts))
	for _, f := range base {
		tree[f.Path] = f
	}
	for _, p := range deleteFiles {
		delete(tree, p)
	}
	if len(deleteFolders) > 0 {
		// One pass over the tree, asking of each path whether any directory above it
		// is deleted, so the cost is paths times depth and not paths times folders.
		dirs := make(map[string]bool, len(deleteFolders))
		for _, dir := range deleteFolders {
			dirs[strings.TrimSuffix(dir, "/")] = true
		}
		for path := range tree {
			for i := 0; i < len(path); i++ {
				if path[i] == '/' && dirs[path[:i]] {
					delete(tree, path)
					break
				}
			}
		}
	}
	for _, f := range puts {
		tree[f.Path] = f
	}
	out := slices.Collect(maps.Values(tree))
	slices.SortFunc(out, func(a, b HFFile) int { return strings.Compare(a.Path, b.Path) })
	return out
}

// hfOrgClaimed reports whether a hosted repository holds a package in the
// organisation a normalized name belongs to, across models and datasets and
// including a root-level model or dataset spelled like the organisation
// (ADR 37 decision 6). The name is already lowercase. A name that is not
// "models/..." or "datasets/..." claims nothing.
func (r *Registry) hfOrgClaimed(ctx context.Context, repoID uuid.UUID, normalizedName string) (bool, error) {
	_, id, ok := model.ParseHFPackage(normalizedName)
	if !ok {
		return false, nil
	}
	org := model.HFOrg(id)
	return r.q.HFOrgClaimedInRepo(ctx, db.HFOrgClaimedInRepoParams{
		RepoID:   repoID,
		Names:    []string{"models/" + org, "datasets/" + org},
		Prefixes: []string{"models/" + org + "/", "datasets/" + org + "/"},
	})
}

// StatHFFile reads one file's metadata of a commit without opening its bytes. It
// answers only for a row of this repository.
func (r *Registry) StatHFFile(ctx context.Context, repoName string, kind model.HFKind, id, commit, path string) (HFFile, error) {
	if _, err := r.requireHFRepo(ctx, r.q, repoName); err != nil {
		return HFFile{}, err
	}
	row, err := r.q.GetHFFile(ctx, db.GetHFFileParams{
		Name: repoName, NormalizedName: NormalizeName(model.ProtocolHuggingFace, kind.Package(id)),
		Version: commit, Filename: path,
	})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return HFFile{}, ErrNotFound
		}
		return HFFile{}, fmt.Errorf("resolving %s in %s: %w", path, commit, err)
	}
	digest, err := model.ParseDigest(row.BlobDigest)
	if err != nil {
		return HFFile{}, fmt.Errorf("stored digest %q: %w", row.BlobDigest, err)
	}
	var meta hfFileMeta
	if len(row.Metadata) > 0 {
		if err := json.Unmarshal(row.Metadata, &meta); err != nil {
			return HFFile{}, fmt.Errorf("metadata of %s: %w", path, err)
		}
	}
	return HFFile{Path: path, Size: row.BlobSize, Digest: digest, OID: meta.OID, LFS: meta.LFS}, nil
}

// HFProxyPackageRefused says whether a proxied package must not be shown or
// served, by the same rule the adapter applies (HFRevision.Refused) to the
// revision document the proxy last cached for it. It reads the cache and never
// contacts an upstream. A package with no cached document is refused: nothing
// says it is not gated, and the next read through the adapter fetches the
// document and settles it.
func (r *Registry) HFProxyPackageRefused(ctx context.Context, repoName string, kind model.HFKind, id string) (bool, error) {
	repo, err := r.requireHFRepo(ctx, r.q, repoName)
	if err != nil {
		return false, err
	}
	if repo.Type != string(model.RepoTypeProxy) {
		return false, nil
	}
	remote, err := r.GetRemote(ctx, repoName)
	if err != nil {
		return false, err
	}
	digest, err := r.q.LatestHFRevisionDoc(ctx, db.LatestHFRevisionDocParams{RepoID: repo.ID, Prefix: CacheKeyHFRevision(kind, id, "")})
	if errors.Is(err, pgx.ErrNoRows) {
		return true, nil
	}
	if err != nil {
		return false, fmt.Errorf("looking up the cached document of %s: %w", kind.Package(id), err)
	}
	d, err := model.ParseDigest(digest.String)
	if err != nil {
		return true, nil //nolint:nilerr // an unreadable digest fails closed: nothing says the package is not gated
	}
	body, err := r.ReadBlobBytes(ctx, d)
	if err != nil {
		return false, err
	}
	var doc struct {
		Private  bool `json:"private"`
		Gated    bool `json:"gated"`
		Disabled bool `json:"disabled"`
	}
	if err := json.Unmarshal(body, &doc); err != nil {
		return true, nil //nolint:nilerr // an unreadable document fails closed, as above
	}
	return model.HFRevision{Private: doc.Private, Gated: doc.Gated, Disabled: doc.Disabled}.Refused(remote.AllowGated), nil
}
