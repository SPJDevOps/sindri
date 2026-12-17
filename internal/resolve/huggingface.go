package resolve

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"

	"github.com/spj/sindri/internal/model"
	"github.com/spj/sindri/internal/registry"
	"github.com/spj/sindri/internal/remote"
)

var (
	// ErrRevisionNotFound means the repository exists in the member that answers
	// for it, and the revision does not.
	ErrRevisionNotFound = registry.ErrHFRevisionNotFound

	// ErrEntryNotFound means the revision exists and has no such path.
	ErrEntryNotFound = errors.New("path not found in the revision")

	// ErrHistoryNotServed means only a proxy could answer for the repository id. A
	// proxy has no history of its own and does not ask its upstream for one.
	ErrHistoryNotServed = errors.New("commit history is served for hosted repositories only")
)

// HFRevision is a repository document resolved in the member that has the
// repository. Through a virtual repository the first member with the repository
// id supplies the whole revision, with no merging (ADR 37).
type HFRevision struct {
	// Member is the hosted or proxy repository that answered.
	Member model.Repository
	Doc    model.HFRevision
	// Ref is the branch or tag the revision named, empty for a commit id.
	Ref string
}

// HFFileInfo is a file located in a revision, before any of its bytes are read.
type HFFileInfo struct {
	Member model.Repository
	Kind   model.HFKind
	ID     string
	Commit string
	Entry  model.HFEntry
}

// HFRevision resolves a repository document at a revision, with its file list.
func (r *Resolver) HFRevision(ctx context.Context, repoName string, kind model.HFKind, id, rev string) (HFRevision, error) {
	return r.hfRevision(ctx, repoName, kind, id, rev, true)
}

// hfRevision finds the member that has the repository id and the commit the
// revision names. With siblings it also lists the commit's files, which only the
// revision document needs: a file request resolves the revision to a commit and
// reads one row, however many files the commit has.
func (r *Resolver) hfRevision(ctx context.Context, repoName string, kind model.HFKind, id, rev string, siblings bool) (HFRevision, error) {
	repo, err := r.reg.RequireHFRepository(ctx, repoName)
	if err != nil {
		return HFRevision{}, err
	}
	if repo.Type != model.RepoTypeVirtual {
		out, err := r.hfMemberRevision(ctx, repo, kind, id, rev, siblings)
		return out, hfProxyError(err)
	}
	var out HFRevision
	err = r.walkMembers(ctx, repoName, registry.NormalizeName(model.ProtocolHuggingFace, kind.Package(id)), map[string]struct{}{},
		func(ctx context.Context, m model.Repository) (bool, error) {
			res, err := r.hfMemberRevision(ctx, m, kind, id, rev, siblings)
			if err != nil {
				if absent(err) {
					return false, nil
				}
				return false, err
			}
			out = res
			return true, nil
		})
	if err != nil {
		return HFRevision{}, err
	}
	return out, nil
}

// hfMemberRevision reads a revision from one hosted or proxy repository.
func (r *Resolver) hfMemberRevision(ctx context.Context, m model.Repository, kind model.HFKind, id, rev string, siblings bool) (HFRevision, error) {
	switch m.Type {
	case model.RepoTypeHosted:
		ref, err := r.reg.ResolveHFRevision(ctx, m.Name, kind, id, rev)
		if err != nil {
			return HFRevision{}, err
		}
		doc := model.HFRevision{ID: id, SHA: ref.Commit}
		if siblings {
			files, err := r.reg.HFRevisionFiles(ctx, m.Name, kind, id, ref.Commit)
			if err != nil {
				return HFRevision{}, err
			}
			doc.Siblings = make([]string, len(files))
			for i, f := range files {
				doc.Siblings[i] = f.Path
			}
		}
		return HFRevision{Member: m, Doc: doc, Ref: ref.Ref}, nil
	case model.RepoTypeProxy:
		doc, err := r.remote.FetchHFRevision(ctx, m.Name, kind, id, rev)
		if err != nil {
			return HFRevision{}, hfProxyError(err)
		}
		ref := ""
		if !model.IsCommitID(rev) {
			ref = rev
		}
		return HFRevision{Member: m, Doc: doc, Ref: ref}, nil
	default:
		return HFRevision{}, fmt.Errorf("unknown repository type %s", m.Type)
	}
}

// hfProxyError turns every way a proxy can lack the repository into ErrNotFound,
// and an upstream's missing revision into ErrRevisionNotFound. An upstream
// failure stays one.
func hfProxyError(err error) error {
	switch {
	case err == nil:
		return nil
	case errors.Is(err, remote.ErrHFRevisionNotFound):
		return ErrRevisionNotFound
	case absent(err):
		return ErrNotFound
	}
	return err
}

// hfMemberFiles lists every file of one commit in one member.
func (r *Resolver) hfMemberFiles(ctx context.Context, m model.Repository, kind model.HFKind, id, commit string) ([]model.HFEntry, error) {
	switch m.Type {
	case model.RepoTypeHosted:
		files, err := r.reg.HFCommitFiles(ctx, m.Name, kind, id, commit)
		if err != nil {
			return nil, err
		}
		out := make([]model.HFEntry, len(files))
		for i, f := range files {
			out[i] = f.Entry()
		}
		return out, nil
	case model.RepoTypeProxy:
		files, err := r.remote.FetchHFTree(ctx, m.Name, kind, id, commit)
		if err != nil {
			return nil, hfProxyError(err)
		}
		return files, nil
	default:
		return nil, fmt.Errorf("unknown repository type %s", m.Type)
	}
}

// HFFiles lists every file of the commit a revision names, from the member that
// answered for the repository. It is what a tree, a paths-info and a file
// listing are cut from.
func (r *Resolver) HFFiles(ctx context.Context, rev HFRevision, kind model.HFKind, id string) ([]model.HFEntry, error) {
	return r.hfMemberFiles(ctx, rev.Member, kind, id, rev.Doc.SHA)
}

// HFRefs lists the branches and tags of a repository id. A hosted repository has
// its own; a proxy has the one it can see, main, as the revision document names
// it. That is wrong for an upstream whose default branch is called something
// else: a proxy lists main only, and the docs say so.
//
// The member that answers is the first with the repository id, found by asking
// for the revision main, or, when the hosted member has no branch of that name,
// by asking for the repository alone, so a repository whose branches are all
// called something else still lists them.
func (r *Resolver) HFRefs(ctx context.Context, repoName string, kind model.HFKind, id string) ([]registry.HFRepoRef, error) {
	rev, err := r.hfRevision(ctx, repoName, kind, id, "main", false)
	if errors.Is(err, ErrRevisionNotFound) {
		rev, err = r.hfHostedMember(ctx, repoName, kind, id)
	}
	if err != nil {
		return nil, err
	}
	if rev.Member.Type == model.RepoTypeHosted {
		return r.reg.HFRefs(ctx, rev.Member.Name, kind, id)
	}
	return []registry.HFRepoRef{{Name: "main", Kind: "branch", Commit: rev.Doc.SHA}}, nil
}

// HFHistory lists the commits that led to a revision, from the hosted repository
// that has the id. It asks no upstream, so through a virtual repository an id that
// no hosted member has is ErrHistoryNotServed when a proxy might have it.
func (r *Resolver) HFHistory(ctx context.Context, p registry.HFHistoryParams) (registry.HFHistoryPage, error) {
	repo, err := r.reg.RequireHFRepository(ctx, p.Repo)
	if err != nil {
		return registry.HFHistoryPage{}, err
	}
	switch repo.Type {
	case model.RepoTypeHosted:
		return r.reg.HFHistory(ctx, p)
	case model.RepoTypeProxy:
		return registry.HFHistoryPage{}, ErrHistoryNotServed
	case model.RepoTypeVirtual:
	}
	var page registry.HFHistoryPage
	proxied := false
	err = r.walkMembers(ctx, p.Repo, registry.NormalizeName(model.ProtocolHuggingFace, p.Kind.Package(p.ID)), map[string]struct{}{},
		func(ctx context.Context, m model.Repository) (bool, error) {
			if m.Type != model.RepoTypeHosted {
				proxied = true
				return false, nil
			}
			mp := p
			mp.Repo = m.Name
			got, err := r.reg.HFHistory(ctx, mp)
			if err != nil {
				if absent(err) {
					return false, nil
				}
				return false, err
			}
			page = got
			return true, nil
		})
	if errors.Is(err, ErrNotFound) && proxied {
		return registry.HFHistoryPage{}, ErrHistoryNotServed
	}
	if err != nil {
		return registry.HFHistoryPage{}, err
	}
	return page, nil
}

// hfHostedMember finds the hosted member that has a repository id, whatever its
// branches are called. A name a hosted member claims is answered by it or not at
// all, through the same walk every other read takes.
func (r *Resolver) hfHostedMember(ctx context.Context, repoName string, kind model.HFKind, id string) (HFRevision, error) {
	repo, err := r.reg.RequireHFRepository(ctx, repoName)
	if err != nil {
		return HFRevision{}, err
	}
	has := func(ctx context.Context, m model.Repository) (bool, error) {
		if m.Type != model.RepoTypeHosted {
			return false, nil
		}
		return r.reg.HFRepoExists(ctx, m.Name, kind, id)
	}
	if repo.Type != model.RepoTypeVirtual {
		ok, err := has(ctx, repo)
		if err != nil {
			return HFRevision{}, err
		}
		if !ok {
			return HFRevision{}, ErrRevisionNotFound
		}
		return HFRevision{Member: repo}, nil
	}
	var out HFRevision
	err = r.walkMembers(ctx, repoName, registry.NormalizeName(model.ProtocolHuggingFace, kind.Package(id)), map[string]struct{}{},
		func(ctx context.Context, m model.Repository) (bool, error) {
			ok, err := has(ctx, m)
			if err != nil || !ok {
				return false, err
			}
			out = HFRevision{Member: m}
			return true, nil
		})
	if err != nil {
		return HFRevision{}, err
	}
	return out, nil
}

// HFStat locates one file of a revision without reading its bytes. A path the
// revision lacks is ErrEntryNotFound, returned with the revision's commit so
// the adapter can say which commit it looked in.
func (r *Resolver) HFStat(ctx context.Context, repoName string, kind model.HFKind, id, rev, path string) (HFFileInfo, error) {
	res, err := r.hfRevision(ctx, repoName, kind, id, rev, false)
	if err != nil {
		return HFFileInfo{}, err
	}
	info := HFFileInfo{Member: res.Member, Kind: kind, ID: id, Commit: res.Doc.SHA}
	if model.ValidHFFilePath(path) != nil {
		return info, ErrEntryNotFound
	}
	switch res.Member.Type {
	case model.RepoTypeHosted:
		f, err := r.reg.StatHFFile(ctx, res.Member.Name, kind, id, res.Doc.SHA, path)
		if err != nil {
			if errors.Is(err, registry.ErrNotFound) {
				return info, ErrEntryNotFound
			}
			return info, err
		}
		info.Entry = f.Entry()
	case model.RepoTypeProxy:
		files, err := r.hfMemberFiles(ctx, res.Member, kind, id, res.Doc.SHA)
		if err != nil {
			return info, err
		}
		i, ok := slices.BinarySearchFunc(files, path, func(e model.HFEntry, p string) int { return strings.Compare(e.Path, p) })
		if !ok {
			return info, ErrEntryNotFound
		}
		info.Entry = files[i]
	default:
		return info, fmt.Errorf("unknown repository type %s", res.Member.Type)
	}
	return info, nil
}

// HFOpen opens a located file, all of it when whole is set, otherwise length bytes
// from off. cached is true when the bytes were read from a placed copy through the
// placement check (I2), which is when their length is true. Only a proxy's
// uncached whole file streams from upstream, and its last read fails when the
// bytes do not verify; only a proxy's uncached range passes through unverified.
func (r *Resolver) HFOpen(ctx context.Context, info HFFileInfo, whole bool, off, length int64) (rc io.ReadCloser, cached bool, err error) {
	if whole {
		off, length = 0, -1
	}
	switch info.Member.Type {
	case model.RepoTypeHosted:
		_, rc, err := r.reg.OpenHFFile(ctx, info.Member.Name, info.Kind, info.ID, info.Commit, info.Entry.Path, off, length)
		if err != nil {
			if errors.Is(err, registry.ErrNotFound) || errors.Is(err, registry.ErrNotPlaced) {
				return nil, false, ErrEntryNotFound
			}
			return nil, false, err
		}
		return rc, true, nil
	case model.RepoTypeProxy:
		if whole {
			rc, cached, err := r.remote.FetchHFFile(ctx, info.Member.Name, info.Kind, info.ID, info.Commit, info.Entry)
			return rc, cached, hfFileError(err)
		}
		if rc, ok, err := r.remote.OpenPlacedHFFile(ctx, info.Member.Name, info.Kind, info.ID, info.Commit, info.Entry.Path, off, length); err != nil || ok {
			return rc, ok, err
		}
		rc, err := r.remote.FetchHFFileRange(ctx, info.Member.Name, info.Kind, info.ID, info.Commit, info.Entry, off, length)
		return rc, false, hfFileError(err)
	default:
		return nil, false, fmt.Errorf("unknown repository type %s", info.Member.Type)
	}
}

// hfFileError maps upstream's absence of a file to ErrEntryNotFound. A file the
// tree lists and upstream no longer serves is a missing entry to the reader.
func hfFileError(err error) error {
	switch {
	case err == nil:
		return nil
	case errors.Is(err, remote.ErrHFRevisionNotFound):
		return ErrRevisionNotFound
	case errors.Is(err, remote.ErrUpstreamHidden):
		// The file's answer said the repository is not for this proxy to serve.
		return ErrNotFound
	case absent(err):
		return ErrEntryNotFound
	}
	return err
}
