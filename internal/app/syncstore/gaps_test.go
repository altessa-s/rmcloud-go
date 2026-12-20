// Copyright 2026 ALTESSA SOLUTIONS INC.
// Use of this source code is governed by the MIT license that can be found in
// the LICENSE file.

package syncstore

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/altessa-s/go-atlas-core/time/clock"
	"github.com/altessa-s/go-atlas-core/types/redacted"

	"github.com/altessa-s/rmcloud-go/internal/adapter/fs"
	"github.com/altessa-s/rmcloud-go/internal/app/retry"
	"github.com/altessa-s/rmcloud-go/internal/domain"
	"github.com/altessa-s/rmcloud-go/internal/port"
	"github.com/altessa-s/rmcloud-go/internal/porttest"
)

// TestNewPanicsWithoutADependency pins that New panics with a message naming the tokens, transport, files or clock argument that is nil.
func TestNewPanicsWithoutADependency(t *testing.T) {
	t.Parallel()

	tokens := &fixedTokens{token: "user-1"}
	trip := &porttest.Transport{}
	files := fs.Files{}
	clk := porttest.NewClock()

	cases := []struct {
		name   string
		build  func()
		panics string
	}{
		{"tokens", func() { New(nil, trip, files, clk) }, "syncstore: Tokens is required"},
		{"transport", func() { New(tokens, nil, files, clk) }, "syncstore: Transport is required"},
		{"files", func() { New(tokens, trip, nil, clk) }, "syncstore: Files is required"},
		{"clock", func() { New(tokens, trip, files, clock.Clock(nil)) }, "syncstore: Clock is required"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			defer func() {
				if got := recover(); got != tc.panics {
					t.Fatalf("panic %v, want %q", got, tc.panics)
				}
			}()

			tc.build()
		})
	}
}

// TestDefaultHostsArePinnedProduction pins that a client without WithHosts talks to the production sync host and returns a
// cannot-find-host failure as is, with no host to demote.
func TestDefaultHostsArePinnedProduction(t *testing.T) {
	t.Parallel()

	trip := &porttest.Transport{}
	trip.Enqueue(porttest.Reply{Err: domain.Transport(domain.ReasonCannotFindHost)})
	client := New(&fixedTokens{token: "user-1"}, trip, fs.Files{}, porttest.NewClock(), WithPolicy(retry.Policy{MaxAttempts: 1}))

	// The pinned source cannot be demoted: the failure is only returned.
	_, err := client.Blob(t.Context(), "ab", "doc.pdf", false)
	wantEqual(t, err, domain.Transport(domain.ReasonCannotFindHost))

	calls := trip.Calls()
	if len(calls) != 1 || calls[0].URL.Host != domain.Production().SyncHost.Host {
		t.Fatalf("calls %+v", calls)
	}
}

// TestSecondTokenFailureAfterUnauthorizedIsReturned pins that when a 401 is followed by a failed token refresh the token error is
// returned instead of ErrUnauthorized, the refused token is invalidated and no second request goes out.
func TestSecondTokenFailureAfterUnauthorizedIsReturned(t *testing.T) {
	t.Parallel()

	tokens := &seqTokens{tokens: []string{"user-1"}}
	r := newRig(t, tokens)
	r.trip.Enqueue(porttest.Reply{Status: 401})

	_, err := r.client.Blob(t.Context(), "ab", "doc.pdf", false)
	if err == nil || errors.Is(err, domain.ErrUnauthorized) {
		t.Fatalf("%v", err)
	}

	if got := tokens.refusedTokens(); !slices.Equal(got, []string{"user-1"}) {
		t.Fatalf("refused %q", got)
	}

	if len(r.trip.Calls()) != 1 {
		t.Fatalf("calls %d", len(r.trip.Calls()))
	}
}

// TestTokenFailureStopsBeforeTheWire pins that PutRoot returns an error and sends nothing when no user token is available.
func TestTokenFailureStopsBeforeTheWire(t *testing.T) {
	t.Parallel()

	r := newRig(t, &seqTokens{})
	if _, err := r.client.PutRoot(t.Context(), "aa", 1, false); err == nil {
		t.Fatal("a write went out without a token")
	}

	if len(r.trip.Calls()) != 0 {
		t.Fatalf("calls %d", len(r.trip.Calls()))
	}
}

// TestRootIndexStopsAtTheFirstFailure pins that RootIndex returns the HTTP error of the root read, or of the index read after a good root,
// and does not go on to the next step.
func TestRootIndexStopsAtTheFirstFailure(t *testing.T) {
	t.Parallel()
	t.Run("root", func(t *testing.T) {
		t.Parallel()
		r := newRig(t, nil, WithPolicy(retry.Policy{MaxAttempts: 1}))
		r.trip.Enqueue(porttest.Reply{Status: 400})
		_, _, err := r.client.RootIndex(t.Context())
		wantEqual(t, err, domain.HTTP(400, "/sync/v4/root"))
		wantPaths(t, r.trip.Calls(), "/sync/v4/root")
	})
	t.Run("index", func(t *testing.T) {
		t.Parallel()
		r := newRig(t, nil, WithPolicy(retry.Policy{MaxAttempts: 1}))
		r.trip.Enqueue(
			porttest.Reply{Body: rootBody("abcd", 2, "")},
			porttest.Reply{Status: 404},
		)
		_, _, err := r.client.RootIndex(t.Context())
		wantEqual(t, err, domain.HTTP(404, "/sync/v3/files/abcd"))
	})
}

// memoryDownload answers Download with the body in memory and no file, as a transport that refuses before writing would.
// a transport that refuses before writing would.
type memoryDownload struct {
	*porttest.Transport
}

// Download answers like RoundTrip, so the response has no file.
func (m memoryDownload) Download(ctx context.Context, req port.Request) (port.Response, error) {
	return m.RoundTrip(ctx, req)
}

// TestRefusedDownloadDetailIsBounded pins that the detail of a refused download is cut to domain.DetailLimit bytes.
func TestRefusedDownloadDetailIsBounded(t *testing.T) {
	t.Parallel()

	body := bytes.Repeat([]byte("x"), domain.DetailLimit+64)
	trip := &porttest.Transport{}
	trip.Enqueue(porttest.Reply{Status: 402, Body: body})
	client := New(&fixedTokens{token: "user-1"}, memoryDownload{trip}, fs.Files{}, porttest.NewClock(), WithPolicy(fastPolicy))

	_, err := client.BlobFile(t.Context(), "ab", "doc.pdf", 0, nil)
	wantEqual(t, err, domain.NotOnThisPlan(domain.DetailOf(body[:domain.DetailLimit])))
}

// TestUploadFileThatCannotBeReadSendsNothing pins that UploadFile of a missing file returns the not-exist error and sends no request.
func TestUploadFileThatCannotBeReadSendsNothing(t *testing.T) {
	t.Parallel()
	r := newRig(t, nil)

	_, err := r.client.UploadFile(t.Context(), filepath.Join(t.TempDir(), "missing"), "doc.pdf", nil)
	if !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("%v", err)
	}

	if len(r.trip.Calls()) != 0 {
		t.Fatalf("calls %d", len(r.trip.Calls()))
	}
}

// TestUploadReturnsARawTransportError pins that Upload returns a transport error as is.
func TestUploadReturnsARawTransportError(t *testing.T) {
	t.Parallel()
	r := newRig(t, nil, WithPolicy(retry.Policy{MaxAttempts: 1}))
	target := domain.Transport(domain.ReasonNotConnectedToInternet)
	r.trip.Enqueue(porttest.Reply{Err: target})
	_, err := r.client.Upload(t.Context(), []byte("doc"), "doc.pdf", "")
	wantEqual(t, err, target)
}

// failingTokens refuses every token request with err.
type failingTokens struct{ err error }

// UserToken returns the configured error.
func (f failingTokens) UserToken(context.Context) (redacted.RedactedString, error) { return "", f.err }

// InvalidateUserToken ignores the refusal.
func (failingTokens) InvalidateUserToken(redacted.RedactedString) {}

// TestMissingFilesTokenFailureIsReturned pins that MissingFiles returns the token error and sends no request when no token is available.
func TestMissingFilesTokenFailureIsReturned(t *testing.T) {
	t.Parallel()

	refused := errors.New("rmcloud: no token")

	r := newRig(t, failingTokens{err: refused})
	if _, err := r.client.MissingFiles(t.Context(), []string{"ab"}); !errors.Is(err, refused) {
		t.Fatalf("%v", err)
	}

	if len(r.trip.Calls()) != 0 {
		t.Fatalf("calls %d", len(r.trip.Calls()))
	}
}

// undeletableDownload is a files port whose Remove always fails, so a test can see what the client reports when it cannot clean up a download.
type undeletableDownload struct {
	port.Files
	t *testing.T
}

// Remove fails with a permission error and deletes the file at test cleanup instead.
func (d undeletableDownload) Remove(path string) error {
	d.t.Cleanup(func() { must(d.t, os.Remove(path)) })
	return &os.PathError{Op: "remove", Path: path, Err: os.ErrPermission}
}

// TestDownloadReportsCleanupFailure pins that when the cleanup of a bad download fails BlobFile returns no path and an error carrying both the
// permission failure and the original failure, and does not retry.
func TestDownloadReportsCleanupFailure(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name   string
		status int
		want   domain.Kind
	}{
		{"bad digest", 200, domain.KindHashMismatch},
		{"refreshable status", 401, domain.KindUnauthorized},
		{"retryable status", 503, domain.KindHTTP},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			r := newRig(t, nil)
			r.client.files = undeletableDownload{r.client.files, t}
			r.trip.Enqueue(porttest.Reply{Status: tc.status, Body: []byte("fixture")})

			path, err := r.client.BlobFile(t.Context(), "ab", "doc", 0, nil)
			if path != "" || !errors.Is(err, os.ErrPermission) || !domain.IsKind(err, tc.want) {
				t.Fatalf("got path %q, error %v", path, err)
			}

			if len(r.trip.Calls()) != 1 || len(r.sleeper.Delays()) != 0 {
				t.Fatal("a local cleanup failure retried the download")
			}
		})
	}
}
