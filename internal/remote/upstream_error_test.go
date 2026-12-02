package remote

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"testing"
	"time"

	"github.com/spj/sindri/internal/registry"
)

func TestFailureOf_ClassifiesHowARequestFailed(t *testing.T) {
	cases := []struct {
		name     string
		err      error
		wantKind registry.UpstreamErrorKind
		wantOK   bool
	}{
		{"NotFoundIsAnAnswer", classify(http.StatusNotFound), "", false},
		{"Timeout", down(fmt.Errorf("slow: %w", context.DeadlineExceeded)), registry.UpstreamErrorTimeout, true},
		{"CertificateUnknown", down(&net.OpError{Op: "dial", Err: x509.UnknownAuthorityError{}}), registry.UpstreamErrorTLS, true},
		{"TLSVerification", down(&tls.CertificateVerificationError{}), registry.UpstreamErrorTLS, true},
		{"ConnectionRefused", down(&net.OpError{Op: "dial", Err: errors.New("connection refused")}), registry.UpstreamErrorNetwork, true},
		{"CallerWentAway", down(context.Canceled), "", false},
		{"BodyCutShort", fmt.Errorf("%w: reading body: %w", ErrUpstreamUnavailable, truncatedError{io.ErrUnexpectedEOF}), registry.UpstreamErrorTruncated, true},
		{"BodyOversize", fmt.Errorf("%w: %w", ErrUpstreamUnavailable, errMetadataTooLarge), "", false},
		{"RedirectRefused", scrubUserinfo(&url.Error{Op: "Get", URL: "http://a/b", Err: errRedirectRefused}), "", false},
		{"RedirectRefusedAfterDown", fmt.Errorf("%w: %w", ErrUpstreamUnavailable, down(&url.Error{Op: "Get", URL: "http://a/b", Err: errRedirectRefused})), "", false},
		{"RedirectLimit", fmt.Errorf("%w: %w", ErrUpstreamUnavailable, down(&url.Error{Op: "Get", URL: "http://a/b", Err: errRedirectLimit})), "", false},
		{"RequestNeverBuilt", fmt.Errorf("%w: building request: %w", ErrUpstreamUnavailable, unrecordedError{&url.Error{Op: "parse", URL: "::", Err: errors.New("bad")}}), "", false},
		{"Unrelated", errors.New("database is down"), "", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			kind, ok := failureOf(tc.err)
			if ok != tc.wantOK || kind != tc.wantKind {
				t.Fatalf("failureOf = (%q, %v), want (%q, %v)", kind, ok, tc.wantKind, tc.wantOK)
			}
		})
	}
}

func TestRecordedHost_KeepsOnlyTheHost(t *testing.T) {
	cases := []struct{ name, in, want string }{
		{"Plain", "https://registry-1.docker.io", "registry-1.docker.io"},
		{"WithPort", "http://127.0.0.1:5000/v2/", "127.0.0.1:5000"},
		{"UserinfoRemoved", "https://tok3n:pw@pypi.example/simple", "pypi.example"},
		{"QueryDropped", "https://a.example/x?token=zzz", "a.example"},
		{"Garbage", "://%%", "unknown"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := recordedHost(tc.in); got != tc.want {
				t.Fatalf("recordedHost(%q) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}
}

func TestRecordableStatus_OnlyUpstreamHealthIsRecorded(t *testing.T) {
	cases := []struct {
		name       string
		code       int
		credential bool
		want       bool
	}{
		{"Success", 200, false, false},
		{"NotFound", 404, true, false},
		{"BadRequest", 400, true, false},
		{"MethodNotAllowed", 405, true, false},
		{"URITooLong", 414, true, false},
		{"TooManyRequests", 429, false, true},
		{"InternalError", 500, false, true},
		{"BadGateway", 502, false, true},
		{"Unavailable", 503, false, true},
		{"AnonymousUnauthorized", 401, false, false},
		{"AnonymousForbidden", 403, false, false},
		{"CredentialedUnauthorized", 401, true, true},
		{"CredentialedForbidden", 403, true, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := recordableStatus(tc.code, tc.credential); got != tc.want {
				t.Fatalf("recordableStatus(%d, %v) = %v, want %v", tc.code, tc.credential, got, tc.want)
			}
		})
	}
}

func TestAdmitFailure_ThrottlesPerRepositoryInProcess(t *testing.T) {
	now := time.Now()
	c := &Client{failedAt: make(map[string]time.Time), now: func() time.Time { return now }}
	steps := []struct {
		name    string
		advance time.Duration
		repo    string
		want    bool
	}{
		{"FirstFailureIsAdmitted", 0, "a", true},
		{"SecondWithinTheWindowIsDropped", 59 * time.Second, "a", false},
		{"AnotherRepositoryIsIndependent", 0, "b", true},
		{"PastTheWindowIsAdmittedAgain", 2 * time.Second, "a", true},
	}
	for _, st := range steps {
		now = now.Add(st.advance)
		if got := c.admitFailure(st.repo); got != st.want {
			t.Fatalf("%s: admitFailure(%q) = %v, want %v", st.name, st.repo, got, st.want)
		}
	}
}

func TestAdmitFailure_NothingIsAdmittedAfterShutdown(t *testing.T) {
	c := &Client{failedAt: make(map[string]time.Time), now: time.Now}
	c.Shutdown()
	if c.admitFailure("a") {
		t.Fatal("a failure was admitted after Shutdown")
	}
}
