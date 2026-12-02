package remote

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"time"

	"github.com/spj/sindri/internal/model"
	"github.com/spj/sindri/internal/registry"
)

// failureWindow is how often a repository's last upstream failure is written
// (SIN-120). The database enforces it for every replica; the in-process check
// only spares it the round trip during a burst.
const failureWindow = time.Minute

// failureWriteTimeout bounds the best-effort write. It is detached from the
// request, which may already be over.
const failureWriteTimeout = 5 * time.Second

// errUpstreamTimeout is the cause a request's context is cancelled with when
// the upstream took too long. It is a deadline for errors.Is, but the context
// itself reports Canceled, which failureOf must not mistake for a caller that
// went away: withCause recovers it.
var errUpstreamTimeout = fmt.Errorf("upstream did not answer in time: %w", context.DeadlineExceeded)

// withCause returns the timeout cause when err is only the cancellation that
// ctx's own timer caused, and err otherwise. A caller that hung up leaves a
// cause that is not errUpstreamTimeout, so it stays a cancellation.
func withCause(ctx context.Context, err error) error {
	if errors.Is(err, context.Canceled) && errors.Is(context.Cause(ctx), errUpstreamTimeout) {
		return context.Cause(ctx)
	}
	return err
}

// truncatedError marks a body that ended or broke before it was complete. It
// prints as its cause, so wrapping an error in it changes no message.
type truncatedError struct{ error }

func (e truncatedError) Unwrap() error { return e.error }

// unrecordedError marks an error that is Sindri's or the document's, not the
// upstream's health: a request that could not be built from a bad URL.
type unrecordedError struct{ error }

func (e unrecordedError) Unwrap() error { return e.error }

// errRedirectLimit is why a followed request stopped at too many redirects.
var errRedirectLimit = errors.New("too many redirects")

// recordableStatus says whether an upstream answer with this status is a
// failure of the upstream: a 5xx or a 429, and a 401 or 403 only when Sindri
// sent a credential (an anonymous refusal is the upstream hiding a name). The
// other 4xx answer a request a reader can shape with a malformed name, so they
// say nothing about the upstream's health.
func recordableStatus(code int, credentialed bool) bool {
	switch {
	case code >= http.StatusInternalServerError, code == http.StatusTooManyRequests:
		return true
	case code == http.StatusUnauthorized || code == http.StatusForbidden:
		return credentialed
	}
	return false
}

// invalidError marks a complete body that failed verification.
type invalidError struct{ error }

func (e invalidError) Unwrap() error { return e.error }

// failureOf says how err, an error from talking to an upstream, would be named
// on the repository page. ok is false for what is not an upstream failure: a
// caller that went away, a 404 (an answer), a document that is too large, a
// registry that is busy, a redirect Sindri refused or gave up on (a property of
// one file's link, which the log names, not of the upstream's health), a
// request that could not be built, or an error of Sindri's own.
func failureOf(err error) (kind registry.UpstreamErrorKind, ok bool) {
	if err == nil || errors.Is(err, context.Canceled) || errors.Is(err, errMetadataTooLarge) ||
		errors.Is(err, ErrBusy) || errors.Is(err, ErrUpstreamNotFound) ||
		errors.Is(err, errRedirectRefused) || errors.Is(err, errRedirectLimit) {
		return "", false
	}
	var (
		unknownAuthority x509.UnknownAuthorityError
		invalidCert      x509.CertificateInvalidError
		hostname         x509.HostnameError
		verification     *tls.CertificateVerificationError
		record           tls.RecordHeaderError
		netErr           net.Error
		invalid          invalidError
		unrecorded       unrecordedError
		truncated        truncatedError
	)
	switch {
	case errors.As(err, &unrecorded):
		return "", false
	case errors.As(err, &invalid):
		return registry.UpstreamErrorInvalid, true
	case errors.As(err, &unknownAuthority), errors.As(err, &invalidCert), errors.As(err, &hostname),
		errors.As(err, &verification), errors.As(err, &record), strings.Contains(err.Error(), "tls: "):
		return registry.UpstreamErrorTLS, true
	case errors.Is(err, context.DeadlineExceeded), errors.As(err, &netErr) && netErr.Timeout():
		return registry.UpstreamErrorTimeout, true
	case errors.As(err, &truncated):
		return registry.UpstreamErrorTruncated, true
	case errors.Is(err, errUpstreamDown), errors.As(err, &netErr):
		return registry.UpstreamErrorNetwork, true
	}
	return "", false
}

// recordedHost is the host (with its port, if any) of a configured upstream
// URL, through model.URLHost, which drops user info, path and query: a stored
// URL may carry credentials or a token (SIN-116, security rule 4). A URL with
// no host becomes "unknown".
func recordedHost(upstreamURL string) string {
	_, host, found := strings.Cut(model.URLHost(upstreamURL), "://")
	if !found {
		return "unknown"
	}
	return host
}

// observe notes the outcome of one upstream request: a transport failure, or a
// status that is neither success nor a plain not-found.
func (c *Client) observe(ctx context.Context, ur upstreamRequest, resp *http.Response, err error) {
	if err != nil {
		if kind, ok := failureOf(withCause(ctx, err)); ok {
			c.noteFailure(ctx, ur.repo, ur.remote, kind, 0)
		}
		return
	}
	if code := resp.StatusCode; recordableStatus(code, ur.remote.CredentialsRef != "") {
		c.noteFailure(ctx, ur.repo, ur.remote, registry.UpstreamErrorStatus, code)
	}
}

// admitFailure says whether a failure of repo may be written now: not after
// Shutdown began, and not within the window of the previous one. When it says
// yes the write is counted for Shutdown, under the same lock that checks the
// flag.
func (c *Client) admitFailure(repo string) bool {
	now := c.now()
	c.failMu.Lock()
	defer c.failMu.Unlock()
	if c.failClosed {
		return false
	}
	if last, seen := c.failedAt[repo]; seen && now.Sub(last) < failureWindow {
		return false
	}
	c.failedAt[repo] = now
	c.failures.Add(1)
	return true
}

// noteFailure stores the latest upstream failure of repo for its page, at most
// once a window and never on the request's path: the write runs in the
// background with a context detached from the request, and a failure of it is
// logged and dropped. The record holds the kind, the status and the host of the
// configured upstream, nothing from the request or the response.
func (c *Client) noteFailure(ctx context.Context, repo string, remote registry.Remote, kind registry.UpstreamErrorKind, status int) {
	now := c.now()
	if !c.admitFailure(repo) {
		return
	}

	e := registry.UpstreamError{OccurredAt: now, Kind: kind, Status: status, Host: recordedHost(remote.UpstreamURL)}
	// Values stay (the request id the logger reads); cancellation does not.
	wctx := context.WithoutCancel(ctx)
	go func() {
		defer c.failures.Done()
		wctx, cancel := context.WithTimeout(wctx, failureWriteTimeout)
		defer cancel()
		if _, err := c.reg.RecordUpstreamError(wctx, repo, e); err != nil {
			c.log.WarnContext(wctx, "recording the upstream error failed", slog.String("repository", repo), slog.Any("error", err))
		}
	}()
}

// Drain waits for the upstream failure records still being written. Tests call
// it before reading them back; it leaves the client recording.
func (c *Client) Drain() { c.failures.Wait() }

// Shutdown stops recording upstream failures and waits for the writes in
// flight, so none is lost to the database pool closing. Call it after the
// server has stopped serving requests and before the pool closes. A failure
// that happens afterwards is skipped.
func (c *Client) Shutdown() {
	c.failMu.Lock()
	c.failClosed = true
	c.failMu.Unlock()
	c.failures.Wait()
}
