package remote

import (
	"context"
	"crypto/sha1" //nolint:gosec // G505: the Hub's git blob ids; a check of what upstream promised, never an identity
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/spj/sindri/internal/model"
	"github.com/spj/sindri/internal/registry"
	"github.com/spj/sindri/internal/storage"
)

const (
	// maxHFDocumentBytes bounds one upstream JSON document or one page of a
	// tree listing read into memory.
	maxHFDocumentBytes = 64 << 20
	// maxHFTreePages and maxHFTreeEntries bound a paginated tree, which the Hub
	// serves a page at a time with a Link header.
	maxHFTreePages   = 2000
	maxHFTreeEntries = 2_000_000
	hfMediaType      = "application/octet-stream"
	hfErrorCodeKey   = "X-Error-Code"
)

var (
	// ErrHFRevisionNotFound means upstream has the repository but not the
	// revision (X-Error-Code: RevisionNotFound). The member has the repository,
	// so a virtual walk does not move on.
	ErrHFRevisionNotFound = errors.New("upstream revision not found")

	// hfLinkNext picks the rel="next" target out of a Link header.
	hfLinkNext = regexp.MustCompile(`<([^>]*)>\s*;\s*rel="?next"?`)
)

// HFRedirectPolicy says whether a Hugging Face download request to upstream may
// be redirected to target. Credentials never follow a redirect off the
// upstream's origin whatever the policy says.
type HFRedirectPolicy func(upstream, target *url.URL) bool

// DefaultHFRedirects is the preset's rule (ADR 37 decision 5). Same origin as
// the upstream always passes. When the upstream is huggingface.co, so do
// huggingface.co and the suffixes .hf.co and .huggingface.co, over HTTPS, which
// is where the Hub's CDN serves LFS and Xet files from. A mirror gets same
// origin only. The list is part of the binary: a host change fails a fill with
// a refused redirect until a release adds it.
func DefaultHFRedirects(upstream, target *url.URL) bool {
	if sameOriginURL(upstream, target) {
		return true
	}
	if !isHubOrigin(upstream) {
		return false
	}
	return isHubHost(target)
}

func sameOriginURL(a, b *url.URL) bool {
	return strings.EqualFold(a.Scheme, b.Scheme) && strings.EqualFold(comparableHost(a), comparableHost(b))
}

func isHubOrigin(u *url.URL) bool {
	return strings.EqualFold(u.Scheme, "https") && strings.EqualFold(u.Hostname(), "huggingface.co") &&
		(u.Port() == "" || u.Port() == "443")
}

func isHubHost(u *url.URL) bool {
	if !strings.EqualFold(u.Scheme, "https") || (u.Port() != "" && u.Port() != "443") || u.User != nil {
		return false
	}
	host := strings.ToLower(u.Hostname())
	return host == "huggingface.co" || strings.HasSuffix(host, ".hf.co") || strings.HasSuffix(host, ".huggingface.co")
}

// hfStoredRevision is a revision document as the cache keeps it: Sindri's own
// rendering of the allowlisted fields.
type hfStoredRevision struct {
	ID       string   `json:"id"`
	SHA      string   `json:"sha"`
	Private  bool     `json:"private"`
	Gated    bool     `json:"gated"`
	Disabled bool     `json:"disabled"`
	Siblings []string `json:"siblings"`
}

type hfStoredEntry struct {
	Path string `json:"path"`
	Size int64  `json:"size"`
	OID  string `json:"oid"`
	LFS  *struct {
		OID         string `json:"oid"`
		Size        int64  `json:"size"`
		PointerSize int64  `json:"pointerSize"`
	} `json:"lfs,omitempty"`
}

func hfBase(upstream string) string { return strings.TrimRight(upstream, "/") }

func escapeHFID(id string) string {
	parts := strings.Split(id, "/")
	for i, p := range parts {
		parts[i] = url.PathEscape(p)
	}
	return strings.Join(parts, "/")
}

func hfRevisionURL(upstream string, kind model.HFKind, id, rev string) string {
	return hfBase(upstream) + "/api/" + string(kind) + "/" + escapeHFID(id) + "/revision/" + url.PathEscape(rev)
}

func hfTreeURL(upstream string, kind model.HFKind, id, commit string) string {
	return hfBase(upstream) + "/api/" + string(kind) + "/" + escapeHFID(id) + "/tree/" + url.PathEscape(commit) + "?recursive=true&expand=false"
}

func hfResolveURL(upstream string, kind model.HFKind, id, commit, path string) string {
	prefix := ""
	if kind == model.HFDatasets {
		prefix = "/datasets"
	}
	segs := strings.Split(path, "/")
	for i, s := range segs {
		segs[i] = url.PathEscape(s)
	}
	return hfBase(upstream) + prefix + "/" + escapeHFID(id) + "/resolve/" + url.PathEscape(commit) + "/" + strings.Join(segs, "/")
}

// hfStatusError maps a non-success upstream answer to what resolution acts on
// (ADR 37 decisions 8 and 14). An unknown or private repository is a 401 with no
// error code, so a refusal of a repository is hidden, which reads as not found
// and is never negatively cached; a 401 that says the credential itself is bad is
// a denial, which fails the walk.
func hfStatusError(resp *http.Response) error {
	code := resp.Header.Get(hfErrorCodeKey)
	switch {
	case code == "GatedRepo":
		return ErrUpstreamHidden
	case code == "RevisionNotFound":
		return ErrHFRevisionNotFound
	case resp.StatusCode == http.StatusNotFound:
		return ErrUpstreamNotFound
	case resp.StatusCode == http.StatusUnauthorized &&
		strings.Contains(resp.Header.Get("X-Error-Message"), "Invalid credentials"):
		return deniedError("status 401")
	case resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden:
		return ErrUpstreamHidden
	}
	return classify(resp.StatusCode)
}

// refusedAsGated says whether a repository document makes the repository one
// the proxy must not serve.
//
// A repository the Hub has disabled is always refused: allowGated is the
// operator's answer to licence gates and private access, not to a repository the
// Hub itself has taken down.
func refusedAsGated(rev model.HFRevision, remote registry.Remote) bool {
	return rev.Refused(remote.AllowGated)
}

// canonicalHFRev checks a revision before anything goes upstream and returns the
// form a cache key and the upstream request use. A commit id passes as it is. A
// ref passes by git's rules, in the form that keeps its kind: refs/heads/X and
// refs/tags/X stay, a plain name stays plain. Anything else is refused: pull
// request refs (refs/pr/N), names with "..", control characters, a trailing dot
// or lock suffix, and names that are shaped like a commit but are not one.
func canonicalHFRev(rev string) (string, bool) {
	if model.IsCommitID(rev) {
		return rev, true
	}
	if strings.HasPrefix(rev, "refs/") && !strings.HasPrefix(rev, "refs/heads/") && !strings.HasPrefix(rev, "refs/tags/") {
		return "", false
	}
	ref, err := model.ParseHFRef(rev)
	if err != nil {
		return "", false
	}
	switch ref.Kind {
	case "branch":
		return "refs/heads/" + ref.Name, true
	case "tag":
		return "refs/tags/" + ref.Name, true
	}
	return ref.Name, true
}

// FetchHFRevision returns a repository document at a revision for a proxy
// repository. The revision is validated before anything goes upstream. A
// commit's file list never changes, but whether the repository is gated, private
// or disabled can, so a document is re-checked on the preset's TTL whether it was
// fetched by a ref or by a commit id: the tree under a commit is cached for good,
// the flags are not. The document is cached as Sindri's own rendering of the
// allowlisted fields, and a gated or private repository is refused on every
// read, whether fetched now or cached, unless the repository allows it.
func (c *Client) FetchHFRevision(ctx context.Context, repoName string, kind model.HFKind, id, rev string) (model.HFRevision, error) {
	rev, ok := canonicalHFRev(rev)
	if !ok {
		return model.HFRevision{}, ErrHFRevisionNotFound
	}
	remote, err := c.reg.GetRemote(ctx, repoName)
	if err != nil {
		return model.HFRevision{}, err
	}
	key := registry.CacheKeyHFRevision(kind, id, rev)
	entry, entryErr := c.reg.GetCacheEntry(ctx, repoName, key)
	ttl := remote.TTL
	var doc model.HFRevision
	switch EvaluateCache(entry, c.now().UTC(), ttl, remote.NegativeTTL, entryErr) {
	case CacheFreshHit:
		doc, err = c.loadHFRevision(ctx, entry)
	case CacheFreshNegative:
		return model.HFRevision{}, ErrNegativeCached
	case CacheStaleHit:
		if c.inBackoff(repoName) {
			doc, err = c.loadHFRevision(ctx, entry)
			break
		}
		doc, err = c.refreshHFRevision(ctx, repoName, kind, id, rev, remote)
		if err != nil && errors.Is(err, ErrUpstreamUnavailable) {
			doc, err = c.loadHFRevision(ctx, entry)
		}
	default:
		if c.inBackoff(repoName) {
			return model.HFRevision{}, errBackingOff(repoName)
		}
		doc, err = c.refreshHFRevision(ctx, repoName, kind, id, rev, remote)
	}
	if err != nil {
		return model.HFRevision{}, err
	}
	if refusedAsGated(doc, remote) {
		c.log.InfoContext(ctx, "huggingface proxy refused a gated or private repository",
			slog.String("repository", repoName), slog.String("id", truncate(id, 100)))
		return model.HFRevision{}, ErrUpstreamHidden
	}
	return doc, nil
}

func (c *Client) refreshHFRevision(ctx context.Context, repoName string, kind model.HFKind, id, rev string, remote registry.Remote) (model.HFRevision, error) {
	doc, err := c.fetchAndCacheHFRevision(ctx, repoName, kind, id, rev, remote)
	c.noteRefresh(repoName, err)
	return doc, err
}

func (c *Client) loadHFRevision(ctx context.Context, entry registry.CacheEntry) (model.HFRevision, error) {
	digest, err := model.ParseDigest(entry.BlobDigest)
	if err != nil {
		return model.HFRevision{}, fmt.Errorf("cached revision digest: %w", err)
	}
	// The digest names the content, so a decoded copy is as good as the blob.
	if doc, ok := c.hfRevisions.get(digest.String()); ok {
		return doc, nil
	}
	body, err := c.reg.ReadBlobBytes(ctx, digest)
	if err != nil {
		return model.HFRevision{}, err
	}
	var s hfStoredRevision
	if err := json.Unmarshal(body, &s); err != nil || !model.IsCommitID(s.SHA) {
		return model.HFRevision{}, fmt.Errorf("cached revision %s is unreadable", entry.Key)
	}
	doc := model.HFRevision(s)
	c.hfRevisions.put(digest.String(), doc, int64(len(body))*3)
	return doc, nil
}

func (c *Client) fetchAndCacheHFRevision(ctx context.Context, repoName string, kind model.HFKind, id, rev string, remote registry.Remote) (model.HFRevision, error) {
	ctx, cancel := c.withTimeout(ctx)
	defer cancel()
	resp, err := c.do(ctx, upstreamRequest{
		method: http.MethodGet, url: hfRevisionURL(remote.UpstreamURL, kind, id, rev),
		accept: "application/json", remote: remote, repo: repoName, pinOrigin: true,
	})
	if err != nil {
		return model.HFRevision{}, err
	}
	defer func() { _ = resp.Body.Close() }()
	key := registry.CacheKeyHFRevision(kind, id, rev)
	if resp.StatusCode != http.StatusOK {
		err := c.refusal(ctx, repoName, resp.StatusCode, hfStatusError(resp))
		// Only an answer that does not depend on a credential is remembered: a
		// repository the token cannot see may appear when the token changes.
		if errors.Is(err, ErrUpstreamNotFound) && remote.CredentialsRef == "" {
			if perr := c.reg.PutCacheEntry(ctx, repoName, key, registry.CacheMiss, ""); perr != nil {
				return model.HFRevision{}, perr
			}
		}
		return model.HFRevision{}, err
	}
	body, err := readMetadata(resp.Body, maxHFDocumentBytes)
	if err != nil {
		return model.HFRevision{}, err
	}
	doc, err := parseHFRevision(body)
	if err != nil {
		c.log.WarnContext(ctx, "huggingface revision document refused", slog.String("repository", repoName), slog.Any("error", err))
		return model.HFRevision{}, fmt.Errorf("%w: %w", ErrUpstreamUnavailable, err)
	}
	if h := resp.Header.Get("X-Repo-Commit"); h != "" && (!model.IsCommitID(h) || h != doc.SHA) {
		return model.HFRevision{}, fmt.Errorf("%w: %w", ErrUpstreamUnavailable, invalidError{errors.New("X-Repo-Commit is not the document's sha")})
	}
	if model.IsCommitID(rev) && doc.SHA != rev {
		return model.HFRevision{}, fmt.Errorf("%w: %w", ErrUpstreamUnavailable, invalidError{errors.New("upstream answered a commit with another sha")})
	}
	stored, err := json.Marshal(hfStoredRevision(doc))
	if err != nil {
		return model.HFRevision{}, fmt.Errorf("encoding revision: %w", err)
	}
	digest, err := c.reg.StoreMetadataBlob(ctx, stored)
	if err != nil {
		return model.HFRevision{}, err
	}
	if err := c.reg.PutCacheEntry(ctx, repoName, key, registry.CacheHit, digest.String()); err != nil {
		return model.HFRevision{}, err
	}
	c.hfRevisions.put(digest.String(), doc, int64(len(stored))*3)
	return doc, nil
}

// FetchHFTree returns every file of one commit of a proxied repository. The tree
// of a commit is immutable, so it is cached once and never refreshed. The
// revision document is read first, which is where a gated or private repository
// is refused.
func (c *Client) FetchHFTree(ctx context.Context, repoName string, kind model.HFKind, id, commit string) ([]model.HFEntry, error) {
	if !model.IsCommitID(commit) {
		return nil, fmt.Errorf("%w: a tree is fetched by commit id", ErrUpstreamNotFound)
	}
	remote, err := c.reg.GetRemote(ctx, repoName)
	if err != nil {
		return nil, err
	}
	if _, err := c.FetchHFRevision(ctx, repoName, kind, id, commit); err != nil {
		return nil, err
	}
	key := registry.CacheKeyHFTree(kind, id, commit)
	if entry, err := c.reg.GetCacheEntry(ctx, repoName, key); err == nil && entry.Status == registry.CacheHit && entry.BlobDigest != "" {
		if files, lerr := c.loadHFTree(ctx, entry); lerr == nil {
			return files, nil
		}
	}
	files, err := c.fetchHFTree(ctx, repoName, kind, id, commit, remote)
	if err != nil {
		return nil, err
	}
	stored := make([]hfStoredEntry, len(files))
	for i, f := range files {
		stored[i] = hfStoredEntry{Path: f.Path, Size: f.Size, OID: f.OID}
		if f.LFS != nil {
			stored[i].LFS = &struct {
				OID         string `json:"oid"`
				Size        int64  `json:"size"`
				PointerSize int64  `json:"pointerSize"`
			}{f.LFS.OID.Hex(), f.LFS.Size, f.LFS.PointerSize}
		}
	}
	raw, err := json.Marshal(stored)
	if err != nil {
		return nil, fmt.Errorf("encoding tree: %w", err)
	}
	digest, err := c.reg.StoreMetadataBlob(ctx, raw)
	if err != nil {
		return nil, err
	}
	if err := c.reg.PutCacheEntry(ctx, repoName, key, registry.CacheHit, digest.String()); err != nil {
		return nil, err
	}
	c.hfTrees.put(digest.String(), files, int64(len(raw))*4)
	return files, nil
}

func (c *Client) loadHFTree(ctx context.Context, entry registry.CacheEntry) ([]model.HFEntry, error) {
	digest, err := model.ParseDigest(entry.BlobDigest)
	if err != nil {
		return nil, fmt.Errorf("cached tree digest: %w", err)
	}
	if files, ok := c.hfTrees.get(digest.String()); ok {
		return files, nil
	}
	body, err := c.reg.ReadBlobBytes(ctx, digest)
	if err != nil {
		return nil, err
	}
	var stored []hfStoredEntry
	if err := json.Unmarshal(body, &stored); err != nil {
		return nil, fmt.Errorf("cached tree %s is unreadable", entry.Key)
	}
	out := make([]model.HFEntry, len(stored))
	for i, s := range stored {
		out[i] = model.HFEntry{Type: "file", Path: s.Path, Size: s.Size, OID: s.OID}
		if s.LFS != nil {
			oid, err := model.ParseDigest("sha256:" + s.LFS.OID)
			if err != nil {
				return nil, fmt.Errorf("cached tree %s is unreadable", entry.Key)
			}
			out[i].LFS = &model.HFLFS{OID: oid, Size: s.LFS.Size, PointerSize: s.LFS.PointerSize}
		}
	}
	c.hfTrees.put(digest.String(), out, int64(len(body))*4)
	return out, nil
}

// fetchHFTree reads a commit's whole tree, following the Link header's next
// page. A next link must stay on the upstream's origin and under /api/.
func (c *Client) fetchHFTree(ctx context.Context, repoName string, kind model.HFKind, id, commit string, remote registry.Remote) ([]model.HFEntry, error) {
	upstream, err := url.Parse(remote.UpstreamURL)
	if err != nil {
		return nil, errors.New("parsing upstream URL: not a valid URL")
	}
	next := hfTreeURL(remote.UpstreamURL, kind, id, commit)
	var files []model.HFEntry
	seen := map[string]struct{}{}
	for page := 0; next != ""; page++ {
		if page >= maxHFTreePages {
			return nil, fmt.Errorf("%w: a tree of more than %d pages", ErrUpstreamUnavailable, maxHFTreePages)
		}
		entries, link, err := c.fetchHFTreePage(ctx, repoName, remote, next)
		if err != nil {
			return nil, err
		}
		for _, e := range entries {
			if _, dup := seen[e.Path]; dup {
				return nil, fmt.Errorf("%w: %w", ErrUpstreamUnavailable, invalidError{fmt.Errorf("%w: %s is listed twice", errHFDocument, truncate(e.Path, 60))})
			}
			seen[e.Path] = struct{}{}
		}
		files = append(files, entries...)
		if len(files) > maxHFTreeEntries {
			return nil, fmt.Errorf("%w: a tree of more than %d files", ErrUpstreamUnavailable, maxHFTreeEntries)
		}
		next = ""
		if link != "" {
			ref, perr := url.Parse(link)
			if perr != nil {
				return nil, fmt.Errorf("%w: an unusable Link header", ErrUpstreamUnavailable)
			}
			target := upstream.ResolveReference(ref)
			if !sameOriginURL(upstream, target) || !strings.HasPrefix(target.EscapedPath(), "/api/") {
				return nil, fmt.Errorf("%w: a tree page link that leaves the upstream", ErrUpstreamUnavailable)
			}
			next = target.String()
		}
	}
	slices.SortFunc(files, func(a, b model.HFEntry) int { return strings.Compare(a.Path, b.Path) })
	return files, nil
}

func (c *Client) fetchHFTreePage(ctx context.Context, repoName string, remote registry.Remote, pageURL string) ([]model.HFEntry, string, error) {
	ctx, cancel := c.withTimeout(ctx)
	defer cancel()
	resp, err := c.do(ctx, upstreamRequest{
		method: http.MethodGet, url: pageURL, accept: "application/json",
		remote: remote, repo: repoName, pinOrigin: true,
	})
	if err != nil {
		return nil, "", err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return nil, "", c.refusal(ctx, repoName, resp.StatusCode, hfStatusError(resp))
	}
	body, err := readMetadata(resp.Body, maxHFDocumentBytes)
	if err != nil {
		return nil, "", err
	}
	entries, err := parseHFTreePage(body)
	if err != nil {
		c.log.WarnContext(ctx, "huggingface tree document refused", slog.String("repository", repoName), slog.Any("error", err))
		return nil, "", fmt.Errorf("%w: %w", ErrUpstreamUnavailable, err)
	}
	link := ""
	for _, h := range resp.Header.Values("Link") {
		if m := hfLinkNext.FindStringSubmatch(h); m != nil {
			link = m[1]
		}
	}
	return entries, link, nil
}

// hfFill is one cache fill in flight. Waiters block on done.
type hfFill struct {
	done chan struct{}
	once sync.Once
}

func (f *hfFill) end(c *Client, key string) {
	f.once.Do(func() {
		c.hfMu.Lock()
		delete(c.hfFills, key)
		c.hfMu.Unlock()
		close(f.done)
	})
}

// beginHFFill returns the fill for key and whether the caller leads it.
func (c *Client) beginHFFill(key string) (*hfFill, bool) {
	c.hfMu.Lock()
	defer c.hfMu.Unlock()
	if f, ok := c.hfFills[key]; ok {
		return f, false
	}
	f := &hfFill{done: make(chan struct{})}
	c.hfFills[key] = f
	return f, true
}

// fillBody ends the fill once the leader's stream finishes, fails, or is closed.
type fillBody struct {
	io.ReadCloser
	end func()
}

func (b *fillBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	if err != nil {
		b.end()
	}
	return n, err
}

func (b *fillBody) Close() error {
	defer b.end()
	return b.ReadCloser.Close()
}

// OpenPlacedHFFile opens a cached file through the placement check, or reports
// that there is none. ok is false for a file not cached; err is a failure to read
// one that is.
func (c *Client) OpenPlacedHFFile(ctx context.Context, repoName string, kind model.HFKind, id, commit, path string, off, length int64) (rc io.ReadCloser, ok bool, err error) {
	_, rc, err = c.reg.OpenHFFile(ctx, repoName, kind, id, commit, path, off, length)
	switch {
	case err == nil:
		return rc, true, nil
	case errors.Is(err, registry.ErrNotFound), errors.Is(err, registry.ErrNotPlaced):
		return nil, false, nil
	}
	return nil, false, err
}

// FetchHFFile returns a whole file of a proxied commit, and whether it came from
// the cache, which is when its length is known to be true. A cached copy is read
// through the placement check; otherwise the file streams from upstream while
// it is staged, and is placed only once it matches what the tree promised: for
// an LFS file its sha256, for a plain file its git blob id, and in both its size.
// A mismatch fails the last read, and nothing is cached. Concurrent misses for
// one file wait for the first fill and then read its copy; a waiter whose leader
// failed leads the next attempt.
//
// The stream's reader is not framed by a length, as an npm tarball's is not (ADR
// 24): the abort on a mismatch is the only thing that ends a bad body.
func (c *Client) FetchHFFile(ctx context.Context, repoName string, kind model.HFKind, id, commit string, entry model.HFEntry) (rc io.ReadCloser, cached bool, err error) {
	key := repoName + "\x00" + registry.CacheKeyHFTree(kind, id, commit) + "\x00" + entry.Path
	for {
		if rc, ok, err := c.OpenPlacedHFFile(ctx, repoName, kind, id, commit, entry.Path, 0, -1); err != nil || ok {
			return rc, ok, err
		}
		fill, leader := c.beginHFFill(key)
		if !leader {
			// A follower waits only a few seconds. A slow download must not hold
			// every other reader of the file for its whole length, so after that
			// the follower streams the file itself: verified, aborted on a
			// mismatch, and not cached (ADR 37 decision 13).
			timer := time.NewTimer(c.hfFollowerWait)
			select {
			case <-fill.done:
				timer.Stop()
				continue
			case <-timer.C:
				body, err := c.startHFFill(ctx, repoName, kind, id, commit, entry, false)
				return body, false, err
			case <-ctx.Done():
				timer.Stop()
				return nil, false, fmt.Errorf("waiting for a cache fill: %w", ctx.Err())
			}
		}
		body, err := c.startHFFill(ctx, repoName, kind, id, commit, entry, true)
		if err != nil {
			fill.end(c, key)
			return nil, false, err
		}
		return &fillBody{ReadCloser: body, end: func() { fill.end(c, key) }}, false, nil
	}
}

// startHFFill opens the upstream stream of a file. With cache the verified bytes
// are placed when the stream ends; without it they are only verified.
func (c *Client) startHFFill(ctx context.Context, repoName string, kind model.HFKind, id, commit string, entry model.HFEntry, cache bool) (io.ReadCloser, error) {
	remote, err := c.reg.GetRemote(ctx, repoName)
	if err != nil {
		return nil, err
	}
	var want model.Digest
	var check *integrityCheck
	if entry.LFS != nil {
		want = entry.LFS.OID
	} else {
		oid, derr := hex.DecodeString(entry.OID)
		if derr != nil || len(oid) != sha1.Size {
			return nil, fmt.Errorf("%w: %s has no usable git oid", ErrUpstreamUnavailable, truncate(entry.Path, 60))
		}
		check = &integrityCheck{algorithm: "git-blob-sha1", hash: model.NewGitBlobHash(entry.Size), want: oid}
	}
	meta, err := json.Marshal(struct {
		OID string `json:"oid"`
		LFS bool   `json:"lfs"`
	}{entry.OID, entry.LFS != nil})
	if err != nil {
		return nil, fmt.Errorf("encoding cached file metadata: %w", err)
	}

	var hops hfHops
	resp, streamCtx, cancel, idle, err := c.openStream(ctx, upstreamRequest{
		method: http.MethodGet,
		url:    hfResolveURL(remote.UpstreamURL, kind, id, commit, entry.Path),
		remote: remote, repo: repoName,
		client: c.hfClient(remote, &hops),
		header: http.Header{"Accept-Encoding": {"identity"}},
	})
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		herr := hfStatusError(resp)
		_ = resp.Body.Close()
		idle.Stop()
		cancel()
		return nil, c.refusal(ctx, repoName, resp.StatusCode, herr)
	}
	if err := checkHFResponse(resp, commit, entry, hops); err != nil {
		_ = resp.Body.Close()
		idle.Stop()
		cancel()
		c.log.WarnContext(ctx, "huggingface file response refused", slog.String("repository", repoName), slog.Any("error", err))
		return nil, err
	}
	body := c.newVerifyingBody(streamCtx, repoName, remote, resp, cancel, idle, want, func(ctx context.Context, info storage.BlobInfo) error {
		_, err := c.reg.PlaceCachedFile(ctx, registry.PlaceCachedFileParams{
			Repo: repoName, Package: kind.Package(id), Version: commit, Filename: entry.Path,
			MediaType: hfMediaType, Metadata: meta, Blob: info,
		})
		return err
	}, cache)
	// The tree's size is what the bytes are held to, whatever Content-Length said.
	body.size = entry.Size
	body.integrity = check
	return body, nil
}

// checkHFResponse holds the headers of a file answer to what the tree said.
func checkHFResponse(resp *http.Response, commit string, entry model.HFEntry, hops hfHops) error {
	if err := hops.checkCommit(commit); err != nil {
		return err
	}
	if h := resp.Header.Get("X-Repo-Commit"); h != "" && h != commit {
		return fmt.Errorf("%w: X-Repo-Commit is not the requested commit", ErrUpstreamUnavailable)
	}
	linked := hops.linked
	if resp.ContentLength >= 0 && resp.ContentLength != entry.Size {
		return fmt.Errorf("%w: upstream promised %d bytes, the tree says %d", ErrUpstreamUnavailable, resp.ContentLength, entry.Size)
	}
	if linked == "" {
		return nil
	}
	want := entry.OID
	if entry.LFS != nil {
		want = entry.LFS.OID.Hex()
	}
	if linked != want {
		return fmt.Errorf("%w: %w", ErrUpstreamUnavailable, invalidError{errors.New("X-Linked-ETag does not match the tree")})
	}
	return nil
}

// hfHops is what the redirect responses of one file request said. The Hub puts
// X-Repo-Commit and X-Linked-ETag on the redirect, not on the bytes' response.
type hfHops struct {
	linked string
	// commits are the X-Repo-Commit values seen, each as sent.
	commits []string
}

// checkCommit refuses an X-Repo-Commit that is not 40 lowercase hex, or is not
// the commit asked for (ADR 37 decision 5).
func (h hfHops) checkCommit(commit string) error {
	for _, c := range h.commits {
		if !model.IsCommitID(c) || c != commit {
			return fmt.Errorf("%w: X-Repo-Commit is not the requested commit", ErrUpstreamUnavailable)
		}
	}
	return nil
}

// hfClient is the client one file request uses. Its redirect rule is the
// policy's; credentials are stripped at the first hop off the upstream's origin,
// and the X-Linked-ETag and X-Repo-Commit of a redirect response, which is where
// the Hub puts them, are read into hops.
func (c *Client) hfClient(remote registry.Remote, hops *hfHops) *http.Client {
	upstream, _ := url.Parse(remote.UpstreamURL)
	cl := *c.http
	cl.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if len(via) >= maxRedirects {
			return fmt.Errorf("%w: stopped after %d redirects", errRedirectLimit, maxRedirects)
		}
		if upstream == nil || !c.hfRedirects(upstream, req.URL) {
			return errRedirectRefused
		}
		if !sameOriginURL(upstream, req.URL) {
			req.Header.Del("Authorization")
		}
		if req.Response != nil {
			if v := strings.Trim(strings.TrimPrefix(req.Response.Header.Get("X-Linked-ETag"), "W/"), `"`); v != "" && hops.linked == "" {
				hops.linked = v
			}
			if v := req.Response.Header.Get("X-Repo-Commit"); v != "" {
				hops.commits = append(hops.commits, v)
			}
		}
		return nil
	}
	return &cl
}

// FetchHFFileRange passes a range of a file through from upstream. A part of a
// file cannot be checked against a whole-file hash, so it is neither verified nor
// cached; only a full fill is (ADR 37 decision 5). off and length are inside the
// file, which the caller checked against the tree's size.
func (c *Client) FetchHFFileRange(ctx context.Context, repoName string, kind model.HFKind, id, commit string, entry model.HFEntry, off, length int64) (io.ReadCloser, error) {
	remote, err := c.reg.GetRemote(ctx, repoName)
	if err != nil {
		return nil, err
	}
	var hops hfHops
	resp, _, cancel, idle, err := c.openStream(ctx, upstreamRequest{
		method: http.MethodGet,
		url:    hfResolveURL(remote.UpstreamURL, kind, id, commit, entry.Path),
		remote: remote, repo: repoName,
		client: c.hfClient(remote, &hops),
		header: http.Header{
			"Accept-Encoding": {"identity"},
			"Range":           {fmt.Sprintf("bytes=%d-%d", off, off+length-1)},
		},
	})
	if err != nil {
		return nil, err
	}
	fail := func(err error) (io.ReadCloser, error) {
		_ = resp.Body.Close()
		idle.Stop()
		cancel()
		return nil, err
	}
	var skip int64
	switch resp.StatusCode {
	case http.StatusPartialContent:
		if resp.ContentLength >= 0 && resp.ContentLength != length {
			return fail(fmt.Errorf("%w: upstream answered a range with %d bytes, wanted %d", ErrUpstreamUnavailable, resp.ContentLength, length))
		}
	case http.StatusOK:
		// Upstream ignored the range: read past the start and stop at the end.
		skip = off
	default:
		return fail(c.refusal(ctx, repoName, resp.StatusCode, hfStatusError(resp)))
	}
	if err := hops.checkCommit(commit); err != nil {
		return fail(err)
	}
	if h := resp.Header.Get("X-Repo-Commit"); h != "" && h != commit {
		return fail(fmt.Errorf("%w: X-Repo-Commit is not the requested commit", ErrUpstreamUnavailable))
	}
	return &rangeBody{
		r: resp.Body, skip: skip, left: length, body: resp.Body, cancel: cancel, idle: idle, timeout: c.timeout,
	}, nil
}

// rangeBody is the bytes of one range, read from a stream whose idle timer it
// keeps alive and whose shortfall it reports: a stream that ends before the range
// does is a truncated body, not a short file.
type rangeBody struct {
	r       io.Reader
	skip    int64
	left    int64
	body    io.Closer
	cancel  context.CancelFunc
	idle    *time.Timer
	timeout time.Duration
}

func (b *rangeBody) Read(p []byte) (int, error) {
	if b.skip > 0 {
		n, err := io.CopyN(io.Discard, b.r, b.skip)
		b.skip -= n
		b.idle.Reset(b.timeout)
		if err != nil {
			return 0, fmt.Errorf("%w: skipping to the range: %w", ErrUpstreamUnavailable, truncatedError{err})
		}
	}
	if b.left <= 0 {
		return 0, io.EOF
	}
	if int64(len(p)) > b.left {
		p = p[:b.left]
	}
	n, err := b.r.Read(p)
	b.left -= int64(n)
	b.idle.Reset(b.timeout)
	switch {
	case err == nil || (errors.Is(err, io.EOF) && n > 0 && b.left > 0):
		return n, nil
	case errors.Is(err, io.EOF) && b.left == 0:
		return n, io.EOF
	case errors.Is(err, io.EOF):
		return n, fmt.Errorf("%w: %w", ErrUpstreamUnavailable, truncatedError{errors.New("upstream ended before the range did")})
	}
	return n, fmt.Errorf("%w: reading upstream body: %w", ErrUpstreamUnavailable, truncatedError{err})
}

func (b *rangeBody) Close() error {
	b.idle.Stop()
	b.cancel()
	if err := b.body.Close(); err != nil {
		return fmt.Errorf("closing upstream body: %w", err)
	}
	return nil
}
