// Package remote fetches from proxy upstreams and caches into the registry.
//
// Upstream bytes stream to the client while they are staged, and are committed
// only after the digest matches. A 404 is recorded as a negative cache entry; a
// 5xx, timeout, or truncated body leaves the cache unchanged and never replaces
// a previous hit.
package remote

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"golang.org/x/sync/semaphore"

	"github.com/spj/sindri/internal/model"
	"github.com/spj/sindri/internal/registry"
	"github.com/spj/sindri/internal/storage"
)

var (
	// ErrUpstreamNotFound means the upstream returned 404.
	ErrUpstreamNotFound = errors.New("upstream not found")

	// ErrUpstreamUnavailable means the upstream failed in a way that must not
	// poison the cache (5xx, timeout, network error, bytes that fail
	// verification).
	ErrUpstreamUnavailable = errors.New("upstream unavailable")

	// ErrBusy means a read gave up waiting for packument memory or for a place
	// in the read lane (SIN-74). The server is overloaded, not the upstream,
	// and the reader is told to retry.
	ErrBusy = errors.New("registry is busy")

	// ErrUpstreamDenied means the upstream refused Sindri's credential, or
	// the lack of one, and gave no sign that the name might simply not exist.
	// It also wraps ErrUpstreamUnavailable: the member cannot be read, which
	// fails a virtual walk (a later member must not answer for a name this one
	// exists to serve), answers 502, serves a stale copy, and is never
	// negatively cached, so a fixed credential takes effect at once.
	ErrUpstreamDenied = errors.New("upstream denied access")

	// ErrUpstreamHidden means an OCI registry refused in the way Docker Hub,
	// quay.io and ghcr.io refuse names that do not exist: 401 or 403 to a
	// caller that already holds a bearer token, or at the token endpoint of an
	// anonymous proxy. It reads as not found, and is never negatively cached.
	ErrUpstreamHidden = errors.New("upstream hides the name")

	// ErrNegativeCached means a fresh negative cache entry says the name is
	// missing upstream; no upstream call was made.
	ErrNegativeCached = errors.New("negatively cached")
)

// maxMetadataBytes bounds upstream documents read into memory: PyPI project
// pages and OCI manifests. Package files and blobs stream instead. npm
// packuments have their own, larger bound.
const maxMetadataBytes = 32 << 20

// maxNPMPackumentBytes bounds an npm packument, which lists every version ever
// published and so runs to tens of megabytes for popular packages (renovate is
// 36.6 MB), past what a PyPI page or an OCI manifest ever reaches.
const maxNPMPackumentBytes = 128 << 20

// errRedirectRefused is why a pinned request stopped at a redirect.
var errRedirectRefused = errors.New("refusing a redirect to another origin")

// maxRedirects is net/http's own default, which setting CheckRedirect replaces.
const maxRedirects = 10

// Credentials looks up a secret by credentials_ref. The secret is never stored
// in remotes and never logged.
type Credentials interface {
	Lookup(ctx context.Context, ref string) (Credential, error)
}

// Credential is one upstream secret: a username and password (HTTP Basic) or a
// token (HTTP Bearer), never both (ADR 27). Its zero value is "no credential".
// It has no String method on purpose; keep it out of log lines and errors.
type Credential struct {
	Username string
	Password string
	Token    string
}

// Kind says which scheme the credential uses, or "" for the zero value.
func (c Credential) Kind() model.CredentialKind {
	switch {
	case c.Token != "":
		return model.CredentialToken
	case c.Username != "" || c.Password != "":
		return model.CredentialBasic
	default:
		return ""
	}
}

// apply sets the Authorization header for the credential's scheme.
func (c Credential) apply(req *http.Request) {
	switch c.Kind() {
	case model.CredentialToken:
		req.Header.Set("Authorization", "Bearer "+c.Token)
	case model.CredentialBasic:
		req.SetBasicAuth(c.Username, c.Password)
	}
}

// StaticCredentials is an in-memory credentials map for tests and early wiring.
type StaticCredentials map[string]Credential

// Lookup implements Credentials.
func (s StaticCredentials) Lookup(_ context.Context, ref string) (Credential, error) {
	if ref == "" {
		return Credential{}, nil
	}
	cred, ok := s[ref]
	if !ok {
		return Credential{}, fmt.Errorf("unknown credentials_ref %q", ref)
	}
	return cred, nil
}

// Client talks to proxy upstreams.
type Client struct {
	reg *registry.Registry
	// http follows redirects but drops credentials leaving the first request's
	// origin; pinned refuses to leave that origin at all.
	http    *http.Client
	pinned  *http.Client
	creds   Credentials
	timeout time.Duration
	log     *slog.Logger
	// maxPackument bounds an npm packument read into memory.
	maxPackument int64
	// packumentMemory bounds the memory of all packuments in flight at once.
	packumentMemory *memoryBudget
	// readLane admits large packument bodies to be read, a place each.
	readLane *semaphore.Weighted
	// now is the clock the cache TTL and the refresh backoff read.
	now func() time.Time

	// backoffUntil holds, per repository, when a refresh may next be tried after
	// the upstream failed to answer one. In memory and per process, on purpose:
	// losing it costs one wait, and nothing has to agree across replicas.
	backoffMu    sync.Mutex
	backoffUntil map[string]time.Time

	// failedAt holds, per repository, when its last upstream failure was handed
	// to the recorder (SIN-120): the in-process half of the once-a-minute limit.
	failMu   sync.Mutex
	failedAt map[string]time.Time
	// failClosed is set by Shutdown. It is read and the WaitGroup is added to
	// under failMu, so no Add can race the Wait that follows the flag.
	failClosed bool
	failures   sync.WaitGroup

	// tokenCache holds bearer tokens obtained from WWW-Authenticate
	// challenges, keyed by registry host and image, since a token's scope is
	// one repository.
	tokenMu    sync.Mutex
	tokenCache map[string]cachedToken

	// hfFills holds the Hugging Face cache fills in flight, one per commit and
	// path, so concurrent misses for one file make one upstream fetch.
	hfMu    sync.Mutex
	hfFills map[string]*hfFill
	// hfRedirects decides which hosts a Hugging Face download may be sent on to.
	hfRedirects HFRedirectPolicy
	// hfFollowerWait is how long a reader waits for another request's fill of
	// the same file before it fetches the file itself.
	hfFollowerWait time.Duration
	// The reconnect rule of a Hugging Face fill (SIN-142); see the Options.
	hfStallFloor       int64
	hfStallWindow      time.Duration
	hfMaxReconnects    int
	hfReconnectBackoff time.Duration
	// hfRevisions and hfTrees hold decoded documents by the digest of their
	// stored blob, so a file request does not decode a whole tree. Bounded in bytes.
	hfRevisions *sizedLRU[model.HFRevision]
	hfTrees     *sizedLRU[[]model.HFEntry]
}

type cachedToken struct {
	token     string
	expiresAt time.Time
}

// Options wires a Client.
type Options struct {
	Registry    *registry.Registry
	HTTPClient  *http.Client
	Credentials Credentials
	// Timeout bounds a metadata request end to end, and a streamed body
	// between bytes: a large layer may take as long as it needs while it
	// keeps moving.
	Timeout time.Duration
	Logger  *slog.Logger
	// MaxNPMPackumentBytes bounds an npm packument read into memory; zero means
	// 128 MiB. Tests lower it to stay cheap.
	MaxNPMPackumentBytes int64
	// NPMPackumentBudgetBytes bounds the memory spent, across all requests at once,
	// on reading, parsing and rewriting npm packuments, counted in document bytes
	// times a per-byte cost (see packumentMemoryFactor); zero means 512 MiB. A read
	// waits for its share and gives up with its context. Tests lower it.
	NPMPackumentBudgetBytes int64
	// HFRedirects replaces the production rule for where a Hugging Face download
	// may be redirected (the preset's host list, ADR 37). It exists so that a
	// test can stand a CDN on a loopback address; production wiring leaves it
	// nil, and the list is not an operator setting.
	HFRedirects HFRedirectPolicy
	// HFFollowerWait is how long a request waits for the fill of a file another
	// request leads, before it streams the file from upstream itself, verified and
	// uncached (ADR 37 decision 13). Zero means five seconds.
	HFFollowerWait time.Duration
	// HFStallFloor and HFStallWindow are when a Hugging Face fill counts its
	// upstream connection as stalled: under the floor, in bytes per second, for a
	// window of waiting on upstream. A stalled connection is dropped and the file
	// asked for again from the byte received (SIN-142). Zero means 1 MiB/s and 30
	// seconds. Fixed defaults, not an operator setting; tests lower them.
	HFStallFloor  int64
	HFStallWindow time.Duration
	// HFMaxReconnects bounds the reconnects of one fill; zero means 8. Once they
	// are spent a stalled connection is kept, and a broken one fails the fill.
	HFMaxReconnects int
	// HFReconnectBackoff is the first wait after a reconnect that failed to
	// open, doubled for each one after; zero means a second.
	HFReconnectBackoff time.Duration
	// HFIndexBytes bounds the decoded revision documents and file trees kept in
	// memory, each kind getting half. Zero means 128 MiB.
	HFIndexBytes int64
	// Now is the clock for cache freshness and the refresh backoff; nil means
	// time.Now. Tests inject one to cross a backoff window without waiting.
	Now func() time.Time
}

// New returns a Client.
func New(opts Options) *Client {
	if opts.Registry == nil {
		panic("remote.New: nil registry")
	}
	if opts.HTTPClient == nil {
		opts.HTTPClient = &http.Client{Timeout: 0} // per-request context bounds
	}
	if opts.Credentials == nil {
		opts.Credentials = StaticCredentials{}
	}
	if opts.Timeout <= 0 {
		opts.Timeout = 30 * time.Second
	}
	if opts.Logger == nil {
		opts.Logger = slog.Default()
	}
	if opts.MaxNPMPackumentBytes <= 0 {
		opts.MaxNPMPackumentBytes = maxNPMPackumentBytes
	}
	if opts.NPMPackumentBudgetBytes <= 0 {
		opts.NPMPackumentBudgetBytes = defaultNPMPackumentBudget
	}
	if opts.Now == nil {
		opts.Now = time.Now
	}
	if opts.HFRedirects == nil {
		opts.HFRedirects = DefaultHFRedirects
	}
	if opts.HFFollowerWait <= 0 {
		opts.HFFollowerWait = 5 * time.Second
	}
	if opts.HFStallFloor <= 0 {
		opts.HFStallFloor = defaultHFStallFloor
	}
	if opts.HFStallWindow <= 0 {
		opts.HFStallWindow = defaultHFStallWindow
	}
	if opts.HFMaxReconnects <= 0 {
		opts.HFMaxReconnects = defaultHFMaxReconnects
	}
	if opts.HFReconnectBackoff <= 0 {
		opts.HFReconnectBackoff = defaultHFReconnectBackoff
	}
	if opts.HFIndexBytes <= 0 {
		opts.HFIndexBytes = 128 << 20
	}
	followed, pinned := redirectClients(opts.HTTPClient)
	return &Client{
		reg:             opts.Registry,
		http:            followed,
		pinned:          pinned,
		creds:           opts.Credentials,
		timeout:         opts.Timeout,
		log:             opts.Logger,
		maxPackument:    opts.MaxNPMPackumentBytes,
		packumentMemory: newMemoryBudget(opts.NPMPackumentBudgetBytes),
		readLane:        semaphore.NewWeighted(max(1, opts.NPMPackumentBudgetBytes/opts.MaxNPMPackumentBytes)),
		now:             opts.Now,
		backoffUntil:    make(map[string]time.Time),
		failedAt:        make(map[string]time.Time),
		tokenCache:      make(map[string]cachedToken),
		hfFills:         make(map[string]*hfFill),
		hfRedirects:     opts.HFRedirects,
		hfFollowerWait:  opts.HFFollowerWait,

		hfStallFloor:       opts.HFStallFloor,
		hfStallWindow:      opts.HFStallWindow,
		hfMaxReconnects:    opts.HFMaxReconnects,
		hfReconnectBackoff: opts.HFReconnectBackoff,
		hfRevisions:        newSizedLRU[model.HFRevision](opts.HFIndexBytes / 2),
		hfTrees:            newSizedLRU[[]model.HFEntry](opts.HFIndexBytes / 2),
	}
}

// redirectClients returns two copies of base with the redirect rules ADR 14 asks
// for. net/http alone is not enough: it keeps Authorization across a redirect to
// the same hostname on another port or scheme, and to any subdomain, and each of
// those is another origin.
func redirectClients(base *http.Client) (followed, pinned *http.Client) {
	limit := base.CheckRedirect
	if limit == nil {
		limit = func(_ *http.Request, via []*http.Request) error {
			if len(via) >= maxRedirects {
				return fmt.Errorf("%w: stopped after %d redirects", errRedirectLimit, maxRedirects)
			}
			return nil
		}
	}
	f := *base
	f.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if !sameOrigin(req.URL.String(), via[0].URL.String()) {
			req.Header.Del("Authorization")
		}
		return limit(req, via)
	}
	p := *base
	p.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if !sameOrigin(req.URL.String(), via[0].URL.String()) {
			return errRedirectRefused
		}
		return limit(req, via)
	}
	return &f, &p
}

// pinnedTo returns the pinned client for one upstream. A redirect on the same
// origin is still followed, since registries move tarballs on their own host,
// but credentials stop at any hop outside the upstream's base path: on a shared
// host that path is what separates this upstream from another tenant's. Each
// hop is checked, because net/http copies the headers afresh for every one.
func (c *Client) pinnedTo(upstream string) *http.Client {
	p := *c.pinned
	check := p.CheckRedirect
	p.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if err := check(req, via); err != nil {
			return err
		}
		if !underUpstreamPath(upstream, req.URL) {
			req.Header.Del("Authorization")
		}
		return nil
	}
	return &p
}

func (c *Client) withTimeout(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(ctx, c.timeout)
}

// upstreamRequest describes one call to a proxy upstream.
type upstreamRequest struct {
	method string
	url    string
	accept string
	remote registry.Remote
	// repo names the Sindri repository, for the log line a refusal earns.
	repo string
	// tokenKey scopes a cached bearer token; empty disables bearer handling.
	tokenKey string
	// pinOrigin refuses a redirect off the origin of url (scheme and host, port
	// included), and stops credentials at a redirect outside the upstream's base
	// path. Set only for npm: tarball downloads, whose URL came from an upstream
	// document and whose own checks a redirect would otherwise undo, and
	// packument requests, whose URL is built from the configured upstream but
	// whose credentials must not follow a redirect either.
	pinOrigin bool
	// client replaces the client the request would use. Hugging Face file
	// requests bring their own, whose redirect rule is the preset's allowlist
	// (ADR 37 decision 5).
	client *http.Client
	// header is set on the request after Accept. An entry here is a request
	// property, never a credential.
	header http.Header
}

// do sends an upstream request, applying credentials only where they belong
// and completing one bearer challenge when the upstream issues it. The caller
// closes the response body.
func (c *Client) do(ctx context.Context, ur upstreamRequest) (*http.Response, error) {
	resp, err := c.exchange(ctx, ur)
	c.observe(ctx, ur, resp, err)
	return resp, err
}

// exchange is do without the failure bookkeeping.
func (c *Client) exchange(ctx context.Context, ur upstreamRequest) (*http.Response, error) {
	send := func(bearer string) (*http.Response, error) {
		req, err := http.NewRequestWithContext(ctx, ur.method, ur.url, nil)
		if err != nil {
			return nil, fmt.Errorf("%w: building request: %w", ErrUpstreamUnavailable, unrecordedError{err})
		}
		if ur.accept != "" {
			req.Header.Set("Accept", ur.accept)
		}
		for k, v := range ur.header {
			req.Header[k] = v
		}
		if bearer != "" {
			req.Header.Set("Authorization", "Bearer "+bearer)
		} else if err := c.applyCredentials(ctx, req, ur.remote, ur.tokenKey != ""); err != nil {
			return nil, err
		}
		client := c.http
		if ur.pinOrigin {
			client = c.pinnedTo(ur.remote.UpstreamURL)
		}
		if ur.client != nil {
			client = ur.client
		}
		resp, err := client.Do(req)
		if err != nil {
			return nil, fmt.Errorf("%w: %w", ErrUpstreamUnavailable, down(err))
		}
		return resp, nil
	}

	resp, err := send(c.cachedBearer(ur.tokenKey))
	if err != nil || resp.StatusCode != http.StatusUnauthorized || ur.tokenKey == "" {
		return resp, err
	}
	challenge := resp.Header.Get("WWW-Authenticate")
	_ = resp.Body.Close()
	if !strings.HasPrefix(strings.ToLower(challenge), "bearer ") {
		c.logDenied(ctx, ur.repo, http.StatusUnauthorized)
		return nil, deniedError("status 401")
	}
	token, err := c.fetchBearerToken(ctx, challenge, ur)
	if err != nil {
		return nil, err
	}
	return send(token)
}

// logDenied records a refusal of Sindri's credential: the repository and the
// status, never the URL, headers or body. A hidden name is an ordinary miss and
// is not logged.
func (c *Client) logDenied(ctx context.Context, repo string, status int) {
	c.log.WarnContext(ctx, "upstream refused the request", "repository", repo, "status", status)
}

// refusal logs err when it is a denial and returns it unchanged.
func (c *Client) refusal(ctx context.Context, repo string, status int, err error) error {
	if errors.Is(err, ErrUpstreamDenied) {
		c.logDenied(ctx, repo, status)
	}
	return err
}

// deniedError is a refusal. It wraps ErrUpstreamUnavailable as well, so every
// path that reports or recovers from an unreadable upstream treats it as one.
func deniedError(detail string) error {
	return fmt.Errorf("%w: %w: %s", ErrUpstreamDenied, ErrUpstreamUnavailable, detail)
}

// classify maps a non-200 upstream status to the error resolution acts on.
func classify(status int) error {
	switch status {
	case http.StatusNotFound:
		return ErrUpstreamNotFound
	case http.StatusUnauthorized, http.StatusForbidden:
		return deniedError(fmt.Sprintf("status %d", status))
	default:
		return fmt.Errorf("%w: status %d", ErrUpstreamUnavailable, status)
	}
}

// applyCredentials attaches the remote's credentials (Basic, or Bearer for a
// token), but only to the host the operator configured. Upstream documents name other hosts (a PyPI index
// may link files anywhere), and a credential must not follow those links.
//
// oci is true for an OCI registry request (the ones that carry a tokenKey). An
// OCI upstream authenticates with username/password through its token realm,
// so a token-kind credential is refused there rather than sent (ADR 27). The
// error names the credential reference, never the secret.
func (c *Client) applyCredentials(ctx context.Context, req *http.Request, remote registry.Remote, oci bool) error {
	if remote.CredentialsRef == "" || !sameOrigin(req.URL.String(), remote.UpstreamURL) {
		return nil
	}
	cred, err := c.creds.Lookup(ctx, remote.CredentialsRef)
	if err != nil {
		return fmt.Errorf("resolving credentials: %w", err)
	}
	if oci && cred.Kind() == model.CredentialToken {
		return fmt.Errorf("%w: credentials %q is a token, but an OCI upstream needs username/password",
			ErrUpstreamUnavailable, remote.CredentialsRef)
	}
	cred.apply(req)
	return nil
}

// sameOrigin reports whether a and b share scheme and host.
func sameOrigin(a, b string) bool {
	ua, err := url.Parse(a)
	if err != nil {
		return false
	}
	ub, err := url.Parse(b)
	if err != nil {
		return false
	}
	return strings.EqualFold(ua.Scheme, ub.Scheme) && strings.EqualFold(ua.Host, ub.Host)
}

// openStream starts an upstream download whose body will stream to a client.
// The timeout covers the wait for response headers and then each gap between
// body reads, so a slow but steady large download is not cut off.
func (c *Client) openStream(ctx context.Context, ur upstreamRequest) (*http.Response, context.Context, context.CancelFunc, *time.Timer, error) {
	streamCtx, cancelCause := context.WithCancelCause(ctx)
	cancel := func() { cancelCause(context.Canceled) }
	idle := time.AfterFunc(c.timeout, func() { cancelCause(errUpstreamTimeout) })
	resp, err := c.do(streamCtx, ur)
	if err != nil {
		idle.Stop()
		cancel()
		return nil, nil, nil, nil, err
	}
	idle.Reset(c.timeout)
	return resp, streamCtx, cancel, idle, nil
}

// newCachingBody wraps an upstream response opened by openStream.
func (c *Client) newCachingBody(ctx context.Context, repoName string, remote registry.Remote, resp *http.Response, cancel context.CancelFunc, idle *time.Timer,
	expected model.Digest, place func(context.Context, storage.BlobInfo) error,
) *cachingBody {
	return c.newVerifyingBody(ctx, repoName, remote, resp, cancel, idle, expected, place, true)
}

// newVerifyingBody is newCachingBody with the cache optional. Without it nothing
// is staged, so no upload is opened to be aborted, and every check of the stream
// still runs.
func (c *Client) newVerifyingBody(ctx context.Context, repoName string, remote registry.Remote, resp *http.Response, cancel context.CancelFunc, idle *time.Timer,
	expected model.Digest, place func(context.Context, storage.BlobInfo) error, withCache bool,
) *cachingBody {
	var cache *registry.CacheWriter
	if withCache {
		var err error
		cache, err = c.reg.NewCacheWriter(ctx)
		if err != nil {
			c.log.WarnContext(ctx, "proxy cache unavailable; serving uncached", slog.Any("error", err))
			cache = nil
		}
	}
	return &cachingBody{
		ctx:         ctx,
		log:         c.log,
		body:        resp.Body,
		cancel:      cancel,
		idle:        idle,
		idleTimeout: c.timeout,
		digester:    model.NewDigester(model.AlgorithmSHA256),
		expected:    expected,
		size:        resp.ContentLength,
		cache:       cache,
		place:       place,
		fail: func(err error) {
			if kind, ok := failureOf(withCause(ctx, err)); ok {
				c.noteFailure(ctx, repoName, remote, kind, 0)
			}
		},
	}
}

// CacheDecision classifies a cache entry against the remote's TTLs.
type CacheDecision int

const (
	// CacheMiss means no usable local entry; fetch upstream.
	CacheMiss CacheDecision = iota
	// CacheFreshHit means serve local without contacting upstream.
	CacheFreshHit
	// CacheFreshNegative means return not-found without contacting upstream.
	CacheFreshNegative
	// CacheStaleHit means try upstream, but fall back to the local hit on failure.
	CacheStaleHit
)

// EvaluateCache applies TTL rules to a cache entry.
func EvaluateCache(entry registry.CacheEntry, now time.Time, ttl, negativeTTL time.Duration, err error) CacheDecision {
	if err != nil || entry.Key == "" {
		return CacheMiss
	}
	age := now.Sub(entry.FetchedAt)
	switch entry.Status {
	case registry.CacheHit:
		if ttl == 0 || age <= ttl {
			return CacheFreshHit
		}
		return CacheStaleHit
	case registry.CacheMiss:
		if negativeTTL > 0 && age <= negativeTTL {
			return CacheFreshNegative
		}
		return CacheMiss
	default:
		return CacheMiss
	}
}
