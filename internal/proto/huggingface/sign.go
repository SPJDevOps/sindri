package huggingface

// Signed upload URLs (ADR 37 decision 7). The huggingface_hub client sends no
// Authorization header on the byte PUTs and the completion POST, so the URL
// carries its own credential: an HMAC over everything the URL is allowed to do.
//
// The signature is bound to the action (single, part N, complete), the method,
// the Sindri repository, the oid, the size, the actor and the expiry. It travels
// in the query string, which the request logger does not record (it logs only
// r.URL.Path), and no error message repeats a URL. The key has an id and lives in
// Postgres, so replicas share it; verification accepts every key the table still
// holds, which is the overlap that lets a rotation leave uploads in flight alone.

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/spj/sindri/internal/registry"
)

const (
	// maxParts is S3's limit on the parts of one upload, which bounds the part
	// numbers a signed URL can name.
	maxParts = 10_000
	// baseURLLife is how long a URL lives before the object's size adds to it.
	baseURLLife = time.Hour
	// slowestLink is the throughput a URL's lifetime assumes, bytes per second.
	// The URL is checked when a request starts and not when its body ends, so
	// this only has to cover the gap between the URLs minted and each one used.
	slowestLink = 1 << 20

	// keyRefresh is how long a loaded key set is used before it is read again,
	// so a rotation on another replica is seen within it.
	keyRefresh = 30 * time.Second
	// unknownKeyReload bounds how often a request naming an unknown key id may
	// force a reload, so garbage key ids cannot turn into a query per request.
	unknownKeyReload = 5 * time.Second
	// revocationRecheck is how long a positive "this key is still stored" answer
	// is reused. A revocation therefore takes effect on every replica within this
	// window, instead of costing one database reload per CAS request. A negative
	// answer is never cached: it always forces the reload.
	revocationRecheck = time.Second

	signatureDomain = "sindri-hf-upload-v1"
)

// the actions a signature can be minted for.
const (
	actionSingle   = "single"
	actionPart     = "part"
	actionComplete = "complete"
	// actionXet is the Xet token: it authorizes the CAS routes of one repository
	// for one actor, and is not a URL.
	actionXet = "xet"
)

const (
	// xetTokenLife is how long a Xet token lives. It is fixed, not scaled by size:
	// a client that needs longer asks for a fresh token, which re-authorizes.
	xetTokenLife = 30 * time.Minute
	// xetTokenPrefix names the token format and its version.
	xetTokenPrefix = "sxet1"
	// maxXetTokenLen bounds what verifyXetToken will parse.
	maxXetTokenLen = 64000
	// xetMethod is the pseudo-method a Xet token's signature binds, so no URL
	// signature (whose methods are HTTP methods) can stand in for it.
	xetMethod = "XET"
)

// urlLifetime is how long a URL for an object of size bytes may live: an hour
// and the time to move the object at the slowest link, never past the registry's
// ceiling, which is also what a superseded key outlives.
func urlLifetime(size int64) time.Duration {
	life := baseURLLife + time.Duration(size/slowestLink)*time.Second
	return min(life, registry.HFMaxURLLifetime)
}

// grant is what a verified URL authorizes.
type grant struct {
	actor   string
	size    int64
	expires time.Time
}

// keyring signs with the newest key and verifies with all of them.
type keyring struct {
	// read returns the stored keys, newest first, creating the first.
	read func(context.Context) ([]registry.HFSigningKey, error)
	now  func() time.Time

	mu       sync.Mutex
	keys     []registry.HFSigningKey
	loaded   time.Time
	lastMiss time.Time
	// confirmed holds, per key id, when stillStored last saw it in the database.
	confirmed map[string]time.Time
}

func newKeyring(reg *registry.Registry, now func() time.Time) *keyring {
	return &keyring{read: reg.HFSigningKeys, now: now}
}

// load refreshes the key set when it is stale or force is set. The caller holds
// k.mu.
func (k *keyring) load(ctx context.Context, force bool) error {
	if !force && len(k.keys) > 0 && k.now().Sub(k.loaded) < keyRefresh {
		return nil
	}
	keys, err := k.read(ctx)
	if err != nil {
		return err
	}
	k.keys, k.loaded = keys, k.now()
	return nil
}

func (k *keyring) current(ctx context.Context) (registry.HFSigningKey, error) {
	k.mu.Lock()
	defer k.mu.Unlock()
	if err := k.load(ctx, false); err != nil {
		return registry.HFSigningKey{}, err
	}
	return k.keys[0], nil
}

// secret returns the secret of key id, reloading once when it is not known
// (another replica may have rotated), and at most every unknownKeyReload.
func (k *keyring) secret(ctx context.Context, id string) ([]byte, bool, error) {
	k.mu.Lock()
	defer k.mu.Unlock()
	if err := k.load(ctx, false); err != nil {
		return nil, false, err
	}
	for _, key := range k.keys {
		if key.ID == id {
			return key.Secret, true, nil
		}
	}
	if k.now().Sub(k.lastMiss) < unknownKeyReload {
		return nil, false, nil
	}
	k.lastMiss = k.now()
	if err := k.load(ctx, true); err != nil {
		return nil, false, err
	}
	for _, key := range k.keys {
		if key.ID == id {
			return key.Secret, true, nil
		}
	}
	return nil, false, nil
}

// signedFields is everything a signature covers. Each field is written with its
// length, so no choice of values can read as another.
type signedFields struct {
	method, action, repo, oid, actor string
	size                             int64
	part                             int
	expires                          int64
}

func (f signedFields) message() []byte {
	var b []byte
	add := func(s string) {
		b = strconv.AppendInt(b, int64(len(s)), 10)
		b = append(b, ':')
		b = append(b, s...)
	}
	add(signatureDomain)
	add(f.method)
	add(f.action)
	add(f.repo)
	add(f.oid)
	add(f.actor)
	add(strconv.FormatInt(f.size, 10))
	add(strconv.Itoa(f.part))
	add(strconv.FormatInt(f.expires, 10))
	return b
}

func sign(secret []byte, f signedFields) string {
	mac := hmac.New(sha256.New, secret)
	_, _ = mac.Write(f.message())
	return base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
}

// mint returns the query string that authorizes one request. The URL's path and
// host are the caller's; this is the credential.
func (k *keyring) mint(ctx context.Context, f signedFields) (string, error) {
	key, err := k.current(ctx)
	if err != nil {
		return "", err
	}
	f.expires = k.now().Add(urlLifetime(f.size)).Unix()
	q := url.Values{}
	q.Set("k", key.ID)
	q.Set("e", strconv.FormatInt(f.expires, 10))
	q.Set("a", f.actor)
	q.Set("s", strconv.FormatInt(f.size, 10))
	q.Set("g", sign(key.Secret, f))
	return q.Encode(), nil
}

// errBadSignature is every way a URL can fail, with no detail: a caller learns
// nothing about which part was wrong.
var errBadSignature = errors.New("invalid or expired upload URL")

// verify checks a request's signature against what the route says it is for
// (method, action, repository, oid, part), and returns the actor and size it
// carries. Expiry is checked now, at the start of the request, so a body that
// takes longer than the URL's remaining life still completes.
func (k *keyring) verify(ctx context.Context, method, action, repo, oid string, part int, q url.Values) (grant, error) {
	var f signedFields
	f.method, f.action, f.repo, f.oid, f.part = method, action, repo, oid, part
	kid, sig := q.Get("k"), q.Get("g")
	f.actor = q.Get("a")
	var err error
	if f.expires, err = strconv.ParseInt(q.Get("e"), 10, 64); err != nil || kid == "" || sig == "" || f.actor == "" {
		return grant{}, errBadSignature
	}
	if f.size, err = strconv.ParseInt(q.Get("s"), 10, 64); err != nil || f.size < 0 {
		return grant{}, errBadSignature
	}
	secret, ok, err := k.secret(ctx, kid)
	if err != nil {
		return grant{}, err
	}
	if !ok {
		return grant{}, errBadSignature
	}
	got, err := base64.RawURLEncoding.DecodeString(sig)
	if err != nil {
		return grant{}, errBadSignature
	}
	want, _ := base64.RawURLEncoding.DecodeString(sign(secret, f))
	if !hmac.Equal(got, want) {
		return grant{}, errBadSignature
	}
	if k.now().Unix() > f.expires {
		return grant{}, errBadSignature
	}
	// The cached key set may predate a revocation on any replica, so a
	// signature that verified is accepted only once the key is read again from
	// the database. Only a valid signature reaches this query, so garbage URLs
	// cannot turn into one per request.
	stored, err := k.stillStored(ctx, kid)
	if err != nil {
		return grant{}, err
	}
	if !stored {
		return grant{}, errBadSignature
	}
	return grant{actor: f.actor, size: f.size, expires: time.Unix(f.expires, 0)}, nil
}

// stillStored reports whether key id is still in the database's key set, so a
// revocation takes effect on every replica. A positive answer is reused for
// revocationRecheck: the trade-off is that a revoked key keeps verifying for up
// to that long (1 s), in exchange for a CAS upload of many requests not reading
// the key table on every one. Only positive answers are cached; a key that is
// not found always forces the reload.
func (k *keyring) stillStored(ctx context.Context, id string) (bool, error) {
	k.mu.Lock()
	defer k.mu.Unlock()
	now := k.now()
	if at, ok := k.confirmed[id]; ok && now.Sub(at) >= 0 && now.Sub(at) < revocationRecheck {
		return true, nil
	}
	if err := k.load(ctx, true); err != nil {
		return false, err
	}
	for _, key := range k.keys {
		if key.ID == id {
			if k.confirmed == nil {
				k.confirmed = make(map[string]time.Time)
			}
			k.confirmed[id] = now
			return true, nil
		}
	}
	delete(k.confirmed, id)
	return false, nil
}

// uploadURL is the absolute URL of a signed route. path is relative to the
// repository's endpoint and starts with a slash.
func uploadURL(endpoint, path, query string) string {
	return strings.TrimRight(endpoint, "/") + path + "?" + query
}

// mintXetToken returns a Xet token for actor on the Sindri repository repo, and
// when it expires. The token is "sxet1.<kid>.<expires>.<actor>.<sig>", the key id
// and actor in unpadded base64url, bound to the "XET" method and the xet action.
func (k *keyring) mintXetToken(ctx context.Context, repo, actor string) (string, time.Time, error) {
	if actor == "" {
		return "", time.Time{}, errors.New("minting a Xet token needs an actor")
	}
	key, err := k.current(ctx)
	if err != nil {
		return "", time.Time{}, err
	}
	expires := k.now().Add(xetTokenLife)
	f := signedFields{method: xetMethod, action: actionXet, repo: repo, actor: actor, expires: expires.Unix()}
	enc := base64.RawURLEncoding.EncodeToString
	token := strings.Join([]string{
		xetTokenPrefix, enc([]byte(key.ID)), strconv.FormatInt(f.expires, 10), enc([]byte(actor)), sign(key.Secret, f),
	}, ".")
	return token, time.Unix(f.expires, 0), nil
}

// verifyXetToken checks a Xet token for repo and returns the actor it carries.
// Every fault is errBadSignature, as for a URL: a wrong repository, an expired
// or malformed token, a bad signature or a revoked key. It does not read the
// request, so any route can call it with the bearer value.
func (k *keyring) verifyXetToken(ctx context.Context, repo, token string) (grant, error) {
	if len(token) == 0 || len(token) > maxXetTokenLen {
		return grant{}, errBadSignature
	}
	segs := strings.Split(token, ".")
	if len(segs) != 5 || segs[0] != xetTokenPrefix {
		return grant{}, errBadSignature
	}
	kid, err := base64.RawURLEncoding.DecodeString(segs[1])
	if err != nil || len(kid) == 0 {
		return grant{}, errBadSignature
	}
	actor, err := base64.RawURLEncoding.DecodeString(segs[3])
	if err != nil || len(actor) == 0 {
		return grant{}, errBadSignature
	}
	f := signedFields{method: xetMethod, action: actionXet, repo: repo, actor: string(actor)}
	if f.expires, err = strconv.ParseInt(segs[2], 10, 64); err != nil {
		return grant{}, errBadSignature
	}
	got, err := base64.RawURLEncoding.DecodeString(segs[4])
	if err != nil {
		return grant{}, errBadSignature
	}
	secret, ok, err := k.secret(ctx, string(kid))
	if err != nil {
		return grant{}, err
	}
	if !ok {
		return grant{}, errBadSignature
	}
	want, _ := base64.RawURLEncoding.DecodeString(sign(secret, f))
	if !hmac.Equal(got, want) || k.now().Unix() > f.expires {
		return grant{}, errBadSignature
	}
	stored, err := k.stillStored(ctx, string(kid))
	if err != nil {
		return grant{}, err
	}
	if !stored {
		return grant{}, errBadSignature
	}
	return grant{actor: f.actor, expires: time.Unix(f.expires, 0)}, nil
}
