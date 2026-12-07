package huggingface

import (
	"context"
	"encoding/base64"
	"errors"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/spj/sindri/internal/registry"
)

// testKeyring is a keyring that never reads the database: its keys are set, and
// stay fresh because its clock does not move unless a test moves it.
func testKeyring(now *time.Time, keys ...registry.HFSigningKey) *keyring {
	k := &keyring{now: func() time.Time { return *now }}
	k.read = func(context.Context) ([]registry.HFSigningKey, error) { return keys, nil }
	k.keys, k.loaded = keys, *now
	return k
}

func TestSignedURL_VerifiesOnlyWhatWasMinted(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	key := registry.HFSigningKey{ID: "k1", Secret: []byte("0123456789abcdef0123456789abcdef")}
	k := testKeyring(&now, key)
	const oid = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	minted := signedFields{method: "PUT", action: actionPart, repo: "hosted", oid: oid, actor: "token:alice", size: 5 << 30, part: 3}
	query, err := k.mint(t.Context(), minted)
	if err != nil {
		t.Fatalf("mint: %v", err)
	}
	q := func(mutate func(url.Values)) url.Values {
		v, err := url.ParseQuery(query)
		if err != nil {
			t.Fatalf("ParseQuery: %v", err)
		}
		mutate(v)
		return v
	}
	same := func(url.Values) {}
	tests := []struct {
		name                      string
		method, action, repo, oid string
		part                      int
		mutate                    func(url.Values)
		advance                   time.Duration
		ok                        bool
	}{
		{"AsMinted", "PUT", actionPart, "hosted", oid, 3, same, 0, true},
		{"MissingSignature", "PUT", actionPart, "hosted", oid, 3, func(v url.Values) { v.Del("g") }, 0, false},
		{"MissingActor", "PUT", actionPart, "hosted", oid, 3, func(v url.Values) { v.Del("a") }, 0, false},
		{"TamperedSignature", "PUT", actionPart, "hosted", oid, 3, func(v url.Values) { v.Set("g", tamper(v.Get("g"))) }, 0, false},
		{"WrongActor", "PUT", actionPart, "hosted", oid, 3, func(v url.Values) { v.Set("a", "token:mallory") }, 0, false},
		{"WrongSize", "PUT", actionPart, "hosted", oid, 3, func(v url.Values) { v.Set("s", "1") }, 0, false},
		{"LongerExpiry", "PUT", actionPart, "hosted", oid, 3, func(v url.Values) { v.Set("e", "9999999999") }, 0, false},
		{"UnknownKey", "PUT", actionPart, "hosted", oid, 3, func(v url.Values) { v.Set("k", "k2") }, 0, false},
		{"WrongRepository", "PUT", actionPart, "other", oid, 3, same, 0, false},
		{"WrongOID", "PUT", actionPart, "hosted", "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb", 3, same, 0, false},
		{"WrongPart", "PUT", actionPart, "hosted", oid, 4, same, 0, false},
		{"WrongAction", "PUT", actionSingle, "hosted", oid, 3, same, 0, false},
		{"WrongMethod", "POST", actionPart, "hosted", oid, 3, same, 0, false},
		{"JustBeforeExpiry", "PUT", actionPart, "hosted", oid, 3, same, urlLifetime(5<<30) - time.Second, true},
		{"AfterExpiry", "PUT", actionPart, "hosted", oid, 3, same, urlLifetime(5<<30) + time.Second, false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			at := now
			kk := testKeyring(&at, key)
			at = now.Add(tc.advance)
			kk.loaded = at
			_, err := kk.verify(t.Context(), tc.method, tc.action, tc.repo, tc.oid, tc.part, q(tc.mutate))
			if (err == nil) != tc.ok {
				t.Fatalf("verify = %v, want ok=%v", err, tc.ok)
			}
		})
	}
}

func TestSignedFields_LengthPrefixingKeepsFieldsApart(t *testing.T) {
	a := signedFields{method: "PUT", action: "single", repo: "ab", oid: "c", actor: "d"}
	b := signedFields{method: "PUT", action: "single", repo: "a", oid: "bc", actor: "d"}
	if string(a.message()) == string(b.message()) {
		t.Fatal("two different field splits give one message")
	}
}

func TestURLLifetime_GrowsWithTheSizeAndStopsAtTheCeiling(t *testing.T) {
	small, big, huge := urlLifetime(1<<20), urlLifetime(5<<30), urlLifetime(50<<40)
	if small < baseURLLife || big <= small {
		t.Errorf("lifetimes %v and %v: want an hour or more, growing with size", small, big)
	}
	if huge != registry.HFMaxURLLifetime {
		t.Errorf("a 50 TiB object's lifetime = %v, want the ceiling %v", huge, registry.HFMaxURLLifetime)
	}
	if registry.HFKeyOverlap <= registry.HFMaxURLLifetime {
		t.Errorf("key overlap %v must exceed the longest URL lifetime %v", registry.HFKeyOverlap, registry.HFMaxURLLifetime)
	}
}

func TestSignedURL_ARevocationOnAnotherReplicaStopsItsURLsOnTheNextRequest(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	old := registry.HFSigningKey{ID: "k1", Secret: []byte("0123456789abcdef0123456789abcdef")}
	k := testKeyring(&now, old)
	const oid = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	f := signedFields{method: "PUT", action: actionSingle, repo: "hosted", oid: oid, actor: "token:alice", size: 10}
	query, err := k.mint(t.Context(), f)
	if err != nil {
		t.Fatalf("mint: %v", err)
	}
	v, err := url.ParseQuery(query)
	if err != nil {
		t.Fatalf("ParseQuery: %v", err)
	}
	if _, err := k.verify(t.Context(), f.method, f.action, f.repo, f.oid, f.part, v); err != nil {
		t.Fatalf("verify before revocation: %v", err)
	}
	now = now.Add(revocationRecheck) // the positive answer above is no longer reused

	// Another replica rotates with --revoke-previous: the database now holds only
	// a new key, while this keyring's cache is still fresh and holds the old one.
	fresh := registry.HFSigningKey{ID: "k2", Secret: []byte("fedcba9876543210fedcba9876543210")}
	k.read = func(context.Context) ([]registry.HFSigningKey, error) {
		return []registry.HFSigningKey{fresh}, nil
	}
	if _, err := k.verify(t.Context(), f.method, f.action, f.repo, f.oid, f.part, v); err == nil {
		t.Fatal("a URL signed with a revoked key verified from a stale cache")
	}
}

func TestSignedURL_AGarbageSignatureNeverReachesTheDatabase(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	key := registry.HFSigningKey{ID: "k1", Secret: []byte("0123456789abcdef0123456789abcdef")}
	k := testKeyring(&now, key)
	reads := 0
	k.read = func(context.Context) ([]registry.HFSigningKey, error) {
		reads++
		return []registry.HFSigningKey{key}, nil
	}
	v := url.Values{}
	v.Set("k", "k1")
	v.Set("e", "1800003600")
	v.Set("a", "token:alice")
	v.Set("s", "10")
	v.Set("g", "AAAA")
	for range 100 {
		if _, err := k.verify(t.Context(), "PUT", actionSingle, "hosted", "x", 0, v); err == nil {
			t.Fatal("garbage signature verified")
		}
	}
	if reads != 0 {
		t.Fatalf("garbage signatures caused %d key reads, want 0", reads)
	}
}

// tamper changes a signature's first character to a different one, so the URL
// always changes; replacing it with a fixed letter leaves it the same whenever
// the signature already starts with that letter.
func tamper(sig string) string {
	if sig == "" {
		return "A"
	}
	if sig[0] == 'A' {
		return "B" + sig[1:]
	}
	return "A" + sig[1:]
}

func TestXetToken_VerifiesOnlyWhatWasMinted(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	key := registry.HFSigningKey{ID: "k1", Secret: []byte("0123456789abcdef0123456789abcdef")}
	k := testKeyring(&now, key)
	token, exp, err := k.mintXetToken(t.Context(), "hosted", "token:alice")
	if err != nil {
		t.Fatalf("mintXetToken: %v", err)
	}
	if want := now.Add(xetTokenLife); !exp.Equal(want) {
		t.Fatalf("expiry = %v, want %v", exp, want)
	}
	if len(token) > 64000 || !strings.HasPrefix(token, "sxet1.") {
		t.Fatalf("token %q has the wrong shape", token[:min(len(token), 12)])
	}
	parts := strings.Split(token, ".")
	if len(parts) != 5 {
		t.Fatalf("token has %d segments, want 5", len(parts))
	}
	with := func(i int, v string) string {
		p := slices.Clone(parts)
		p[i] = v
		return strings.Join(p, ".")
	}
	enc := func(s string) string { return base64.RawURLEncoding.EncodeToString([]byte(s)) }
	tests := []struct {
		name    string
		repo    string
		token   string
		advance time.Duration
		ok      bool
	}{
		{"AsMinted", "hosted", token, 0, true},
		{"JustBeforeExpiry", "hosted", token, xetTokenLife - time.Second, true},
		{"WrongRepository", "other", token, 0, false},
		{"AfterExpiry", "hosted", token, xetTokenLife + time.Second, false},
		{"EmptyToken", "hosted", "", 0, false},
		{"WrongPrefix", "hosted", with(0, "sxet2"), 0, false},
		{"TamperedKeyID", "hosted", with(1, enc("k2")), 0, false},
		{"TamperedExpiry", "hosted", with(2, "9999999999"), 0, false},
		{"TamperedActor", "hosted", with(3, enc("token:mallory")), 0, false},
		{"TamperedSignature", "hosted", with(4, tamper(parts[4])), 0, false},
		{"MissingSegment", "hosted", strings.Join(parts[:4], "."), 0, false},
		{"ExtraSegment", "hosted", token + ".x", 0, false},
		{"NonNumericExpiry", "hosted", with(2, "soon"), 0, false},
		{"EmptyKeyID", "hosted", with(1, ""), 0, false},
		{"KeyIDNotBase64", "hosted", with(1, "!!"), 0, false},
		{"EmptyActor", "hosted", with(3, ""), 0, false},
		{"BadBase64Actor", "hosted", with(3, "!!"), 0, false},
		{"OversizedToken", "hosted", token + strings.Repeat("a", 64000), 0, false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			at := now
			kk := testKeyring(&at, key)
			at = now.Add(tc.advance)
			kk.loaded = at
			g, err := kk.verifyXetToken(t.Context(), tc.repo, tc.token)
			if (err == nil) != tc.ok {
				t.Fatalf("verifyXetToken = %v, want ok=%v", err, tc.ok)
			}
			if tc.ok && g.actor != "token:alice" {
				t.Errorf("actor = %q", g.actor)
			}
			if !tc.ok && !errors.Is(err, errBadSignature) {
				t.Errorf("err = %v, want errBadSignature", err)
			}
		})
	}
}

func TestXetToken_AURLSignatureIsNotAXetToken(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	key := registry.HFSigningKey{ID: "k1", Secret: []byte("0123456789abcdef0123456789abcdef")}
	k := testKeyring(&now, key)
	// A URL signature over the same fields but another method and action must not
	// be replayable as a Xet token.
	f := signedFields{method: "PUT", action: actionSingle, repo: "hosted", actor: "token:alice", expires: now.Add(time.Hour).Unix()}
	enc := base64.RawURLEncoding.EncodeToString
	token := "sxet1." + enc([]byte("k1")) + "." + strconv.FormatInt(f.expires, 10) + "." + enc([]byte("token:alice")) + "." + sign(key.Secret, f)
	if _, err := k.verifyXetToken(t.Context(), "hosted", token); !errors.Is(err, errBadSignature) {
		t.Fatalf("verifyXetToken = %v, want errBadSignature", err)
	}
}

func TestXetToken_ARevokedKeyFails(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	key := registry.HFSigningKey{ID: "k1", Secret: []byte("0123456789abcdef0123456789abcdef")}
	k := testKeyring(&now, key)
	token, _, err := k.mintXetToken(t.Context(), "hosted", "token:alice")
	if err != nil {
		t.Fatalf("mintXetToken: %v", err)
	}
	// The cache still holds the key; the database no longer does.
	k.read = func(context.Context) ([]registry.HFSigningKey, error) {
		return []registry.HFSigningKey{{ID: "k2", Secret: []byte("fedcba9876543210fedcba9876543210")}}, nil
	}
	if _, err := k.verifyXetToken(t.Context(), "hosted", token); !errors.Is(err, errBadSignature) {
		t.Fatalf("verifyXetToken = %v, want errBadSignature", err)
	}
}

func TestXetToken_ASignatureIsNotAnUploadURL(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	key := registry.HFSigningKey{ID: "k1", Secret: []byte("0123456789abcdef0123456789abcdef")}
	k := testKeyring(&now, key)
	token, exp, err := k.mintXetToken(t.Context(), "hosted", "token:alice")
	if err != nil {
		t.Fatalf("mintXetToken: %v", err)
	}
	segs := strings.Split(token, ".")
	const oid = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	for _, tc := range []struct {
		name, method, action string
		part                 int
	}{
		{"Single", "PUT", actionSingle, 0},
		{"Part", "PUT", actionPart, 1},
		{"Complete", "POST", actionComplete, 0},
		{"XetMethodAndAction", xetMethod, actionXet, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			q := url.Values{"k": {"k1"}, "e": {strconv.FormatInt(exp.Unix(), 10)}, "a": {"token:alice"}, "s": {"0"}, "g": {segs[4]}}
			if _, err := k.verify(t.Context(), tc.method, tc.action, "hosted", oid, tc.part, q); !errors.Is(err, errBadSignature) {
				t.Fatalf("verify = %v, want errBadSignature", err)
			}
		})
	}
}

func TestXetToken_NoActorMintsNothing(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	k := testKeyring(&now, registry.HFSigningKey{ID: "k1", Secret: []byte("0123456789abcdef0123456789abcdef")})
	if token, _, err := k.mintXetToken(t.Context(), "hosted", ""); err == nil || token != "" {
		t.Fatalf("mintXetToken with no actor = %q, %v; want an error", token, err)
	}
}

func TestKeyring_ARevokedKeyIsAcceptedWithinTheRecheckWindowAndRefusedAfter(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	key := registry.HFSigningKey{ID: "k1", Secret: []byte("0123456789abcdef0123456789abcdef")}
	k := testKeyring(&now, key)
	token, _, err := k.mintXetToken(t.Context(), "hosted", "token:alice")
	if err != nil {
		t.Fatalf("mintXetToken: %v", err)
	}
	reads := 0
	k.read = func(context.Context) ([]registry.HFSigningKey, error) {
		reads++
		return []registry.HFSigningKey{key}, nil
	}
	if _, err := k.verifyXetToken(t.Context(), "hosted", token); err != nil {
		t.Fatalf("verify before revocation: %v", err)
	}
	// The key is revoked in the store.
	k.read = func(context.Context) ([]registry.HFSigningKey, error) {
		reads++
		return []registry.HFSigningKey{{ID: "k2", Secret: []byte("fedcba9876543210fedcba9876543210")}}, nil
	}
	reads = 0
	now = now.Add(revocationRecheck - time.Millisecond)
	if _, err := k.verifyXetToken(t.Context(), "hosted", token); err != nil {
		t.Fatalf("verify inside the window: %v, want accepted from the cached answer", err)
	}
	if reads != 0 {
		t.Fatalf("verify inside the window read the store %d times, want 0", reads)
	}
	now = now.Add(time.Millisecond)
	if _, err := k.verifyXetToken(t.Context(), "hosted", token); !errors.Is(err, errBadSignature) {
		t.Fatalf("verify after the window = %v, want errBadSignature", err)
	}
	// A negative answer is not cached: the next request reloads again.
	reads = 0
	if _, err := k.verifyXetToken(t.Context(), "hosted", token); !errors.Is(err, errBadSignature) {
		t.Fatalf("second verify = %v, want errBadSignature", err)
	}
}
