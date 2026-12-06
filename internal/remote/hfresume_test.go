package remote

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/spj/sindri/internal/model"
	"github.com/spj/sindri/internal/registry"
)

const testHFCommit = "0123456789abcdef0123456789abcdef01234567"

// resumeUpstream serves one LFS file as the Hub does after its redirect: X-Repo-Commit,
// X-Linked-ETag, ranges. Each answer's behaviour is chosen by its index.
type resumeUpstream struct {
	t    *testing.T
	body []byte
	srv  *httptest.Server

	mu      sync.Mutex
	ranges  []string
	answers int
	// slowAfter, when positive, makes the answers in slowOn send that many bytes
	// fast and then trickle.
	slowAfter int
	slowOn    map[int]bool
	// cutOn answers send half of what they owe and drop the connection.
	cutOn map[int]bool
	// ignoreRange answers 200 with the whole file whatever Range says.
	ignoreRange bool
	// contentRange, when set, replaces the Content-Range of a 206.
	contentRange string
	// linked, when set, replaces X-Linked-ETag.
	linked string
}

func newResumeUpstream(t *testing.T, size int) *resumeUpstream {
	t.Helper()
	body := make([]byte, size)
	for i := range body {
		body[i] = byte(i*7 + i/251)
	}
	u := &resumeUpstream{t: t, body: body, slowOn: map[int]bool{}, cutOn: map[int]bool{}}
	u.srv = httptest.NewServer(http.HandlerFunc(u.serve))
	t.Cleanup(u.srv.Close)
	return u
}

func (u *resumeUpstream) entry() model.HFEntry {
	sum := sha256.Sum256(u.body)
	d, err := model.ParseDigest("sha256:" + hex.EncodeToString(sum[:]))
	if err != nil {
		u.t.Fatal(err)
	}
	return model.HFEntry{Path: "model.safetensors", Size: int64(len(u.body)), OID: strings.Repeat("a", 40), LFS: &model.HFLFS{OID: d, Size: int64(len(u.body))}}
}

func (u *resumeUpstream) serve(w http.ResponseWriter, r *http.Request) {
	sum := sha256.Sum256(u.body)
	if r.URL.Path == "/file" {
		// The Hub's answer: the headers on the redirect, the bytes on the CDN.
		u.mu.Lock()
		linked := u.linked
		u.mu.Unlock()
		if linked == "" {
			linked = hex.EncodeToString(sum[:])
		}
		w.Header().Set("X-Repo-Commit", testHFCommit)
		w.Header().Set("X-Linked-ETag", `"`+linked+`"`)
		http.Redirect(w, r, "/cdn/blob?X-Amz-Signature=secret", http.StatusFound)
		return
	}
	u.mu.Lock()
	i := u.answers
	u.answers++
	rg := r.Header.Get("Range")
	if rg != "" {
		u.ranges = append(u.ranges, rg)
	}
	slow, cut, ignore, cr := u.slowOn[i], u.cutOn[i], u.ignoreRange, u.contentRange
	u.mu.Unlock()

	var start int
	if rg != "" && !ignore {
		if _, err := fmt.Sscanf(rg, "bytes=%d-", &start); err != nil {
			http.Error(w, "bad range", http.StatusRequestedRangeNotSatisfiable)
			return
		}
		if cr == "" {
			cr = fmt.Sprintf("bytes %d-%d/%d", start, len(u.body)-1, len(u.body))
		}
		w.Header().Set("Content-Range", cr)
		w.Header().Set("Content-Length", fmt.Sprint(len(u.body)-start))
		w.WriteHeader(http.StatusPartialContent)
	} else {
		w.Header().Set("Content-Length", fmt.Sprint(len(u.body)))
		w.WriteHeader(http.StatusOK)
	}
	rest := u.body[start:]
	fl := w.(http.Flusher)
	switch {
	case cut:
		_, _ = w.Write(rest[:len(rest)/2])
		fl.Flush()
		panic(http.ErrAbortHandler)
	case slow && u.slowAfter > 0:
		n := min(u.slowAfter, len(rest))
		_, _ = w.Write(rest[:n])
		fl.Flush()
		// About 12 KiB/s, under the fixture's floor.
		for off := n; off < len(rest); off += 256 {
			if _, err := w.Write(rest[off:min(off+256, len(rest))]); err != nil {
				return
			}
			fl.Flush()
			select {
			case <-r.Context().Done():
				return
			case <-time.After(20 * time.Millisecond):
			}
		}
	default:
		_, _ = w.Write(rest)
	}
}

func (u *resumeUpstream) seenRanges() []string {
	u.mu.Lock()
	defer u.mu.Unlock()
	return append([]string(nil), u.ranges...)
}

// logBuffer is a slog destination tests read back.
type logBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (l *logBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.Write(p)
}

func (l *logBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.String()
}

type resumeFixture struct {
	up     *resumeUpstream
	client *Client
	logs   *logBuffer
	remote registry.Remote
}

func newResumeFixture(t *testing.T, up *resumeUpstream, maxReconnects int) *resumeFixture {
	t.Helper()
	logs := &logBuffer{}
	c := New(Options{
		Registry:           &registry.Registry{},
		HTTPClient:         ownTransport(up.srv),
		Logger:             slog.New(slog.NewTextHandler(logs, nil)),
		Timeout:            5 * time.Second,
		HFStallFloor:       64 << 10,
		HFStallWindow:      150 * time.Millisecond,
		HFMaxReconnects:    maxReconnects,
		HFReconnectBackoff: time.Millisecond,
	})
	return &resumeFixture{up: up, client: c, logs: logs, remote: registry.Remote{UpstreamURL: up.srv.URL}}
}

// open starts a fill of the upstream's file the way startHFFill does, without
// the cache, which needs a database.
func (f *resumeFixture) open(t *testing.T) (*hfResumingBody, error) {
	t.Helper()
	entry := f.up.entry()
	return f.client.openHFFill(t.Context(), "hf-proxy", f.remote, f.up.srv.URL+"/file", testHFCommit, entry)
}

func readAllSlowly(r io.Reader, pause time.Duration) ([]byte, error) {
	var out []byte
	buf := make([]byte, 32<<10)
	for {
		n, err := r.Read(buf)
		out = append(out, buf[:n]...)
		if errors.Is(err, io.EOF) {
			return out, nil
		}
		if err != nil {
			return out, err
		}
		if pause > 0 {
			time.Sleep(pause)
		}
	}
}

func TestHFResume_DeliversTheFileIdenticallyWhateverTheUpstreamDoes(t *testing.T) {
	const size = 256 << 10
	cases := []struct {
		name  string
		setup func(u *resumeUpstream)
		// wantRanges are the Range headers the upstream must have seen, in order.
		wantRanges func(u *resumeUpstream) []string
		wantReason string
	}{
		{
			name: "a stalled upstream reconnects with a range from the byte received",
			setup: func(u *resumeUpstream) {
				u.slowAfter = 64 << 10
				u.slowOn[0] = true
			},
			wantRanges: func(*resumeUpstream) []string { return []string{"stalled"} },
			wantReason: "reason=stall",
		},
		{
			name: "an upstream that ignores the range restarts from zero without a break",
			setup: func(u *resumeUpstream) {
				u.slowAfter = 64 << 10
				u.slowOn[0] = true
				u.ignoreRange = true
			},
			wantRanges: func(*resumeUpstream) []string { return []string{"stalled"} },
			wantReason: "reason=stall",
		},
		{
			name:       "a cut connection resumes at the byte received",
			setup:      func(u *resumeUpstream) { u.cutOn[0] = true },
			wantRanges: func(*resumeUpstream) []string { return []string{fmt.Sprintf("bytes=%d-", size/2)} },
			wantReason: "reason=error",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			up := newResumeUpstream(t, size)
			tc.setup(up)
			f := newResumeFixture(t, up, 4)
			body, err := f.open(t)
			if err != nil {
				t.Fatalf("open: %v", err)
			}
			defer func() { _ = body.Close() }()
			got, err := readAllSlowly(body, 0)
			if err != nil {
				t.Fatalf("read: %v", err)
			}
			if !bytes.Equal(got, up.body) {
				t.Fatalf("got %d bytes that differ from the file's %d", len(got), len(up.body))
			}
			ranges := up.seenRanges()
			want := tc.wantRanges(up)
			if len(ranges) != len(want) {
				t.Fatalf("ranges = %q, want %d of them", ranges, len(want))
			}
			for i, w := range want {
				if w == "stalled" {
					// The offset of a stall depends on timing; it is past the fast part.
					var off int
					if _, err := fmt.Sscanf(ranges[i], "bytes=%d-", &off); err != nil || off < 64<<10 || off >= size {
						t.Errorf("range %d = %q, want bytes=N- with N past the fast part", i, ranges[i])
					}
					continue
				}
				if ranges[i] != w {
					t.Errorf("range %d = %q, want %q", i, ranges[i], w)
				}
			}
			logs := f.logs.String()
			if !strings.Contains(logs, "huggingface fill reconnecting") || !strings.Contains(logs, tc.wantReason) || !strings.Contains(logs, "offset=") {
				t.Errorf("log lacks the reconnect line with %s and an offset:\n%s", tc.wantReason, logs)
			}
			if strings.Contains(logs, up.srv.URL) || strings.Contains(logs, "secret") {
				t.Errorf("log carries a URL:\n%s", logs)
			}
		})
	}
}

func TestHFResume_ASlowConsumerIsNotAStall(t *testing.T) {
	up := newResumeUpstream(t, 256<<10)
	f := newResumeFixture(t, up, 4)
	body, err := f.open(t)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer func() { _ = body.Close() }()
	// About 40 KiB/s on the consumer's side, below the floor; upstream is fast.
	got, err := readAllSlowly(body, 400*time.Millisecond)
	if err != nil || !bytes.Equal(got, up.body) {
		t.Fatalf("read = %v, %d bytes", err, len(got))
	}
	if r := up.seenRanges(); len(r) != 0 {
		t.Errorf("a slow consumer caused reconnects: %q", r)
	}
}

func TestHFResume_StallsBeyondTheCapKeepTheSlowConnection(t *testing.T) {
	up := newResumeUpstream(t, 40<<10)
	up.slowAfter = 16 << 10
	for i := range 3 {
		up.slowOn[i] = true
	}
	f := newResumeFixture(t, up, 1)
	body, err := f.open(t)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer func() { _ = body.Close() }()
	got, err := readAllSlowly(body, 0)
	if err != nil || !bytes.Equal(got, up.body) {
		t.Fatalf("read = %v, %d bytes", err, len(got))
	}
	if r := up.seenRanges(); len(r) != 1 {
		t.Errorf("ranges = %q, want the one reconnect the cap allows", r)
	}
}

func TestHFResume_ErrorsBeyondTheCapFailTruncated(t *testing.T) {
	up := newResumeUpstream(t, 64<<10)
	for i := range 10 {
		up.cutOn[i] = true
	}
	f := newResumeFixture(t, up, 2)
	body, err := f.open(t)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer func() { _ = body.Close() }()
	_, err = readAllSlowly(body, 0)
	var trunc truncatedError
	if !errors.Is(err, ErrUpstreamUnavailable) || !errors.As(err, &trunc) {
		t.Fatalf("read error = %v, want a truncated upstream failure", err)
	}
	if r := up.seenRanges(); len(r) != 2 {
		t.Errorf("ranges = %q, want the two reconnects the cap allows", r)
	}
}

func TestHFResume_AResumeAnswerThatIsNotTheSameFileIsRefused(t *testing.T) {
	cases := []struct {
		name  string
		setup func(u *resumeUpstream)
	}{
		{"a Content-Range from another offset", func(u *resumeUpstream) { u.contentRange = "bytes 0-10/11" }},
		{"an X-Linked-ETag of other bytes", func(u *resumeUpstream) { u.linked = strings.Repeat("b", 64) }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			up := newResumeUpstream(t, 64<<10)
			up.cutOn[0] = true
			f := newResumeFixture(t, up, 4)
			body, err := f.open(t)
			if err != nil {
				t.Fatalf("open: %v", err)
			}
			defer func() { _ = body.Close() }()
			up.mu.Lock()
			tc.setup(up)
			up.mu.Unlock()
			if _, err := readAllSlowly(body, 0); !errors.Is(err, ErrUpstreamUnavailable) {
				t.Fatalf("read error = %v, want the resume refused", err)
			}
			if r := up.seenRanges(); len(r) != 1 {
				t.Errorf("ranges = %q, want one refused resume and no retry", r)
			}
		})
	}
}
