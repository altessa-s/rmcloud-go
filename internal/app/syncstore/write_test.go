// Copyright 2026 ALTESSA SOLUTIONS INC.
// Use of this source code is governed by the MIT license that can be found in
// the LICENSE file.

package syncstore

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/altessa-s/go-atlas-core/types/redacted"

	"github.com/altessa-s/rmcloud-go/internal/adapter/fs"
	"github.com/altessa-s/rmcloud-go/internal/app/retry"
	"github.com/altessa-s/rmcloud-go/internal/domain"
	"github.com/altessa-s/rmcloud-go/internal/port"
	"github.com/altessa-s/rmcloud-go/internal/porttest"
)

// uploadOnce uploads data with the queued replies, through Upload or, when file is set, through UploadFile from a temporary file,
// and returns the hash, the rig and the error.
func uploadOnce(t *testing.T, file bool, data []byte, name, contentType string, replies ...porttest.Reply) (string, *rig, error) {
	t.Helper()
	r := newRig(t, nil)
	r.trip.Enqueue(replies...)

	if file {
		path := writeTempFile(t, name, data)
		hash, err := r.client.UploadFile(t.Context(), path, name, nil)

		return hash, r, err
	}

	hash, err := r.client.Upload(t.Context(), data, name, contentType)

	return hash, r, err
}

// TestRootWriteRepeatsAfterRateLimit pins that PutRoot repeats a write answered with 429 and Retry-After 0 after the policy base delay,
// and returns the generation of the second answer.
func TestRootWriteRepeatsAfterRateLimit(t *testing.T) {
	t.Parallel()
	r := newRig(t, nil)
	r.trip.Enqueue(
		porttest.Reply{Body: rootBody("aa", 41, "")},
		porttest.Reply{Status: 429, Header: port.Header{"Retry-After": {"0"}}},
		porttest.Reply{Body: rootBody("aa", 42, "")},
	)
	_, err := r.client.Root(t.Context())
	must(t, err)
	gen, err := r.client.PutRoot(t.Context(), "aa", 41, true)
	must(t, err)

	if gen != 42 {
		t.Fatal(gen)
	}

	wrote := puts(r.trip.Calls())
	if len(wrote) != 2 {
		t.Fatal(len(wrote))
	}

	wantPaths(t, wrote, "/sync/v3/root", "/sync/v3/root")
	wantDelays(t, r.sleeper.Delays(), []time.Duration{fastPolicy.BaseDelay})

	if r.hosts.reads != 2 {
		t.Fatal(r.hosts.reads)
	}
}

// TestRootWriteHonorsAPositiveRetryAfter pins that a 429 with Retry-After 1 makes PutRoot wait one second before repeating the write.
func TestRootWriteHonorsAPositiveRetryAfter(t *testing.T) {
	t.Parallel()
	r := newRig(t, nil)
	r.trip.Enqueue(
		porttest.Reply{Status: 429, Header: port.Header{"Retry-After": {"1"}}},
		porttest.Reply{Body: rootBody("aa", 2, "")},
	)
	gen, err := r.client.PutRoot(t.Context(), "aa", 1, true)
	must(t, err)

	if gen != 2 {
		t.Fatal(gen)
	}

	if len(puts(r.trip.Calls())) != 2 {
		t.Fatal(len(puts(r.trip.Calls())))
	}

	wantDelays(t, r.sleeper.Delays(), []time.Duration{time.Second})

	if r.hosts.reads != 1 {
		t.Fatal(r.hosts.reads)
	}
}

// TestRootWriteStopsAtOneAttempt pins that with a one-attempt policy a 429 is returned as a rate-limit error after one write and no delay.
func TestRootWriteStopsAtOneAttempt(t *testing.T) {
	t.Parallel()
	r := newRig(t, nil, WithPolicy(retry.Policy{MaxAttempts: 1}))
	r.trip.Enqueue(porttest.Reply{Status: 429, Header: port.Header{"Retry-After": {"0"}}})
	_, err := r.client.PutRoot(t.Context(), "aa", 1, true)
	wantEqual(t, err, domain.RateLimited(domain.ParseRetryAfter("0")))

	if len(puts(r.trip.Calls())) != 1 {
		t.Fatal(len(puts(r.trip.Calls())))
	}

	wantDelays(t, r.sleeper.Delays(), nil)
}

// TestRootWriteUsesTwoDelays pins that three 429 answers end in a rate-limit error after three writes separated by delays of 10ms and 30ms.
func TestRootWriteUsesTwoDelays(t *testing.T) {
	t.Parallel()
	r := newRig(t, nil)
	r.trip.Enqueue(
		porttest.Reply{Status: 429, Header: port.Header{"Retry-After": {"0"}}},
		porttest.Reply{Status: 429, Header: port.Header{"Retry-After": {"0"}}},
		porttest.Reply{Status: 429, Header: port.Header{"Retry-After": {"0"}}},
	)
	_, err := r.client.PutRoot(t.Context(), "aa", 1, true)
	wantEqual(t, err, domain.RateLimited(domain.ParseRetryAfter("0")))

	if len(puts(r.trip.Calls())) != 3 {
		t.Fatal(len(puts(r.trip.Calls())))
	}

	wantDelays(t, r.sleeper.Delays(), []time.Duration{
		10 * time.Millisecond,
		30 * time.Millisecond,
	})
}

// TestZeroPolicyStopsARateLimit pins that with a zero retry policy a 429 is returned as a rate-limit error after one write.
func TestZeroPolicyStopsARateLimit(t *testing.T) {
	t.Parallel()
	r := newRig(t, nil, WithPolicy(retry.Policy{}))
	r.trip.Enqueue(porttest.Reply{Status: 429, Header: port.Header{"Retry-After": {"0"}}})
	_, err := r.client.PutRoot(t.Context(), "aa", 1, true)
	wantEqual(t, err, domain.RateLimited(domain.ParseRetryAfter("0")))

	if len(puts(r.trip.Calls())) != 1 {
		t.Fatal(len(puts(r.trip.Calls())))
	}
}

// TestRootIsWrittenToV3WhateverTheReadFound pins that PutRoot writes to /sync/v3/root even after a read settled on V4,
// with the filename and JSON content type headers, the JSON body of broadcast, generation and hash, and no Google hash header.
func TestRootIsWrittenToV3WhateverTheReadFound(t *testing.T) {
	t.Parallel()
	r := newRig(t, nil)
	r.trip.Enqueue(
		porttest.Reply{Body: rootBody("old", 42, "")},
		porttest.Reply{Body: rootBody("newhash", 43, "")},
	)
	_, err := r.client.Root(t.Context())
	must(t, err)
	gen, err := r.client.PutRoot(t.Context(), "newhash", 43, true)
	must(t, err)

	if gen != 43 {
		t.Fatal(gen)
	}

	wrote := puts(r.trip.Calls())
	if len(wrote) != 1 || wrote[0].URL.Path != "/sync/v3/root" {
		t.Fatalf("%d %s", len(wrote), wrote[0].URL.Path)
	}

	wantFilename(t, wrote, domain.RootHashName)

	contentType, ok := headerOne(wrote[0].Header, "Content-Type")
	if !ok || contentType != domain.ContentTypeJSON {
		t.Fatalf("content type %q", contentType)
	}

	if string(wrote[0].Body) != `{"broadcast":true,"generation":43,"hash":"newhash"}` {
		t.Fatalf("%s", wrote[0].Body)
	}

	for key := range wrote[0].Header {
		if strings.EqualFold(key, domain.HeaderGoogHash) {
			t.Fatalf("goog hash %v", wrote[0].Header[key])
		}
	}
}

// TestRootWriteNeedsNoPriorRead pins that PutRoot works without an earlier Root call: one PUT to /sync/v3/root and a single host lookup.
func TestRootWriteNeedsNoPriorRead(t *testing.T) {
	t.Parallel()
	r := newRig(t, nil)
	r.trip.Enqueue(porttest.Reply{Body: rootBody("newhash", 9, "")})
	gen, err := r.client.PutRoot(t.Context(), "newhash", 8, true)
	must(t, err)

	if gen != 9 {
		t.Fatal(gen)
	}

	wrote := puts(r.trip.Calls())
	if len(wrote) != 1 || wrote[0].URL.Path != "/sync/v3/root" {
		t.Fatal(wrote)
	}

	if r.hosts.reads != 1 {
		t.Fatal(r.hosts.reads)
	}
}

// TestRootWriteDoesNotRepeatAfterServerError pins that a 503 on the root write is returned as a rejected write after one attempt and no delay.
func TestRootWriteDoesNotRepeatAfterServerError(t *testing.T) {
	t.Parallel()
	r := newRig(t, nil)
	r.trip.Enqueue(porttest.Reply{Status: 503})
	_, err := r.client.PutRoot(t.Context(), "aa", 1, true)
	wantEqual(t, err, domain.WriteRejected(503, domain.RootHashName+writeDash+"(empty body)"))

	if len(puts(r.trip.Calls())) != 1 {
		t.Fatal(len(puts(r.trip.Calls())))
	}

	wantDelays(t, r.sleeper.Delays(), nil)
}

// TestRootWriteKeepsAServerDetail pins that the body of a failed root write is kept as the detail of the rejected-write error.
func TestRootWriteKeepsAServerDetail(t *testing.T) {
	t.Parallel()
	r := newRig(t, nil)
	r.trip.Enqueue(porttest.Reply{Status: 503, Body: []byte("temporarily unavailable")})
	_, err := r.client.PutRoot(t.Context(), "aa", 1, true)
	wantEqual(t, err, domain.WriteRejected(503, domain.RootHashName+writeDash+"temporarily unavailable"))

	if len(puts(r.trip.Calls())) != 1 {
		t.Fatal(len(puts(r.trip.Calls())))
	}

	wantDelays(t, r.sleeper.Delays(), nil)
}

// TestUploadRetriesServerErrors pins that Upload and UploadFile retry a 500, 503 or 599 once after the base delay, send the same body,
// Google hash and path both times, and use the caller content type for bytes and the blob type for files.
func TestUploadRetriesServerErrors(t *testing.T) {
	t.Parallel()

	for _, status := range []int{500, 503, 599} {
		for _, file := range []bool{false, true} {
			t.Run(fmt.Sprintf("%d/%t", status, file), func(t *testing.T) {
				t.Parallel()

				data := []byte("payload")
				hash, r, err := uploadOnce(t, file, data, "test.pdf", "image/png",
					porttest.Reply{Status: status},
					porttest.Reply{},
				)
				must(t, err)

				if hash != domain.BlobHash(data) {
					t.Fatal(hash)
				}

				wantType := "image/png"
				if file {
					wantType = domain.ContentTypeBlob
				}

				wrote := puts(r.trip.Calls())
				if len(wrote) != 2 {
					t.Fatal(len(wrote))
				}

				for _, call := range wrote {
					if !bytes.Equal(call.Body, data) {
						t.Fatalf("%q", call.Body)
					}

					goog, ok := headerOne(call.Header, domain.HeaderGoogHash)
					if !ok || goog != domain.GoogHash(data) {
						t.Fatalf("goog %q", goog)
					}

					if call.URL.Path != "/sync/v3/files/"+hash {
						t.Fatal(call.URL.Path)
					}

					contentType, ok := headerOne(call.Header, "Content-Type")
					if !ok || contentType != wantType {
						t.Fatalf("content type %q", contentType)
					}
				}

				wantDelays(t, r.sleeper.Delays(), []time.Duration{fastPolicy.BaseDelay})
			})
		}
	}
}

// TestUploadDoesNotRetryRejectedWrites pins that a 400 or 422 on an upload is returned as a rejected write with the server detail,
// after one write and no delay.
func TestUploadDoesNotRetryRejectedWrites(t *testing.T) {
	t.Parallel()

	for _, status := range []int{400, 422} {
		for _, file := range []bool{false, true} {
			t.Run(fmt.Sprintf("%d/%t", status, file), func(t *testing.T) {
				t.Parallel()

				body := []byte("temporarily unavailable")
				_, r, err := uploadOnce(t, file, []byte("payload"), "test.pdf", "image/png",
					porttest.Reply{Status: status, Body: body},
				)
				wantEqual(t, err, domain.WriteRejected(status, "test.pdf"+writeDash+"temporarily unavailable"))

				if len(puts(r.trip.Calls())) != 1 {
					t.Fatal(len(puts(r.trip.Calls())))
				}

				wantDelays(t, r.sleeper.Delays(), nil)
			})
		}
	}
}

// TestUploadExhaustsServerErrors pins that three 503 answers end in a rejected-write error after three uploads separated by delays of 10ms and 30ms.
func TestUploadExhaustsServerErrors(t *testing.T) {
	t.Parallel()
	r := newRig(t, nil)
	r.trip.Enqueue(
		porttest.Reply{Status: 503},
		porttest.Reply{Status: 503},
		porttest.Reply{Status: 503},
	)
	_, err := r.client.Upload(t.Context(), []byte("payload"), "test.pdf", "")
	wantEqual(t, err, domain.WriteRejected(503, "test.pdf"+writeDash+"(empty body)"))

	if len(puts(r.trip.Calls())) != 3 {
		t.Fatal(len(puts(r.trip.Calls())))
	}

	wantDelays(t, r.sleeper.Delays(), []time.Duration{
		10 * time.Millisecond,
		30 * time.Millisecond,
	})
}

// TestRootConflictIsNotARejectedWrite pins that a 409 or 412 on the root write becomes a root-conflict error, with one write and one host lookup.
func TestRootConflictIsNotARejectedWrite(t *testing.T) {
	t.Parallel()

	for _, status := range []int{409, 412} {
		t.Run(strconv.Itoa(status), func(t *testing.T) {
			t.Parallel()
			r := newRig(t, nil)
			r.trip.Enqueue(porttest.Reply{Status: status})
			_, err := r.client.PutRoot(t.Context(), "aa", 1, true)
			wantEqual(t, err, domain.RootConflict(status))

			if len(puts(r.trip.Calls())) != 1 {
				t.Fatal(len(puts(r.trip.Calls())))
			}

			if r.hosts.reads != 1 {
				t.Fatal(r.hosts.reads)
			}
		})
	}
}

// TestPutRootRefreshesAfterUnauthorized pins that a 401 on the root write makes PutRoot invalidate the token and repeat the write
// once with the new token, without a delay and without reading the root back.
func TestPutRootRefreshesAfterUnauthorized(t *testing.T) {
	t.Parallel()

	tokens := &seqTokens{tokens: []string{"user-1", "user-2"}}
	r := newRig(t, tokens)
	r.trip.Enqueue(
		porttest.Reply{Status: 401},
		porttest.Reply{Body: rootBody("aa", 4, "")},
	)
	gen, err := r.client.PutRoot(t.Context(), "aa", 3, false)
	must(t, err)

	if gen != 4 {
		t.Fatal(gen)
	}

	wrote := puts(r.trip.Calls())
	if len(wrote) != 2 {
		t.Fatal(len(wrote))
	}

	wantBearer(t, wrote[0], "user-1")
	wantBearer(t, wrote[1], "user-2")

	if got := tokens.refusedTokens(); len(got) != 1 || got[0] != "user-1" {
		t.Fatalf("%v", got)
	}

	wantDelays(t, r.sleeper.Delays(), nil)

	for _, call := range r.trip.Calls() {
		if call.Method == http.MethodGet {
			t.Fatal("unexpected GET")
		}
	}
}

// TestPutRootReturnsARawTransportError pins that a transport error whose read-back shows another root hash is returned as is,
// after one write and without demoting the sync host.
func TestPutRootReturnsARawTransportError(t *testing.T) {
	t.Parallel()

	boom := errors.New("connection reset")
	r := newRig(t, nil)
	r.trip.Enqueue(porttest.Reply{Err: boom})
	// The root read back holds another hash: the write did not land.
	r.trip.Enqueue(porttest.Reply{Body: rootBody("bb", 1, "")})

	_, err := r.client.PutRoot(t.Context(), "aa", 1, true)
	if _, ok := domain.KindOf(err); ok {
		t.Fatal(err)
	}

	if !errors.Is(err, boom) {
		t.Fatal(err)
	}

	if len(puts(r.trip.Calls())) != 1 || r.hosts.failed != 0 {
		t.Fatalf("puts %d failed %d", len(puts(r.trip.Calls())), r.hosts.failed)
	}
}

// TestPutRootWithALostAnswerReadsTheRootBack pins that when the answer to the write is lost (transport errors, an unreadable body, 502 or 504)
// PutRoot reads the root back, returns the newer generation it finds and does not repeat the write.
func TestPutRootWithALostAnswerReadsTheRootBack(t *testing.T) {
	t.Parallel()

	cases := map[string]porttest.Reply{
		"dropped":   {Err: errors.New("connection reset")},
		"timed out": {Err: domain.Transport(domain.ReasonTimedOut)},
		"lost":      {Err: domain.Transport(domain.ReasonNetworkConnectionLost)},
		"tls":       {Err: domain.Transport(domain.ReasonSecureConnectionFailed)},
		"offline":   {Err: domain.Transport(domain.ReasonNotConnectedToInternet)},
		"not root":  {Body: []byte("<html>")},
		"502":       {Status: http.StatusBadGateway},
		"504":       {Status: http.StatusGatewayTimeout},
	}
	for name, lost := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newRig(t, nil)
			r.trip.Enqueue(lost, porttest.Reply{Body: rootBody("aa", 7, "")})
			gen, err := r.client.PutRoot(t.Context(), "aa", 6, true)
			must(t, err)

			if gen != 7 {
				t.Fatal(gen)
			}

			if len(puts(r.trip.Calls())) != 1 {
				t.Fatal("the write was repeated")
			}
		})
	}
}

// TestPutRootDoesNotReadBackWhatTheServiceAnswered pins that a 409, 400 or 500 answer is returned as an error without reading the root back.
func TestPutRootDoesNotReadBackWhatTheServiceAnswered(t *testing.T) {
	t.Parallel()

	for _, status := range []int{409, 400, 500} {
		r := newRig(t, nil)
		r.trip.Enqueue(porttest.Reply{Status: status}, porttest.Reply{Body: rootBody("aa", 7, "")})

		if _, err := r.client.PutRoot(t.Context(), "aa", 6, true); err == nil {
			t.Fatalf("%d: no error", status)
		}

		for _, call := range r.trip.Calls() {
			if call.Method == http.MethodGet {
				t.Fatalf("%d: read the root back", status)
			}
		}
	}
}

// failOnceTokens is a token source that fails the first request and serves a token from then on.
// every later one.
type failOnceTokens struct{ asked int }

// UserToken fails on the first call and returns "user-1" on every later call.
func (f *failOnceTokens) UserToken(context.Context) (redacted.RedactedString, error) {
	f.asked++
	if f.asked == 1 {
		return "", errors.New("rmcloud: no token yet")
	}

	return "user-1", nil
}

// InvalidateUserToken ignores the refusal.
func (*failOnceTokens) InvalidateUserToken(redacted.RedactedString) {}

// The root read back must show the write: the hash at a generation past the
// one sent. The same hash at the sent generation or an older one is what
// was there before, and the error stands.
func TestPutRootReadBackNeedsANewerGeneration(t *testing.T) {
	t.Parallel()

	for _, seen := range []int64{5, 6} {
		boom := errors.New("connection reset")
		r := newRig(t, nil)
		r.trip.Enqueue(porttest.Reply{Err: boom}, porttest.Reply{Body: rootBody("aa", seen, "")})

		if _, err := r.client.PutRoot(t.Context(), "aa", 6, true); !errors.Is(err, boom) {
			t.Fatalf("generation %d: %v", seen, err)
		}
	}
}

// A write that never left is not read back: a host that is not there, or a
// token that could not be had.
func TestPutRootDoesNotReadBackWhatNeverLeft(t *testing.T) {
	t.Parallel()

	cannot := domain.Transport(domain.ReasonCannotFindHost)
	r := newRig(t, nil)
	r.trip.Enqueue(porttest.Reply{Err: cannot}, porttest.Reply{Body: rootBody("aa", 7, "")})

	if _, err := r.client.PutRoot(t.Context(), "aa", 6, true); !errors.Is(err, cannot) {
		t.Fatal(err)
	}

	for _, call := range r.trip.Calls() {
		if call.Method == http.MethodGet {
			t.Fatal("read the root back after a host not found")
		}
	}

	r = newRig(t, &failOnceTokens{})
	r.trip.Enqueue(porttest.Reply{Body: rootBody("aa", 7, "")})

	if _, err := r.client.PutRoot(t.Context(), "aa", 6, true); err == nil {
		t.Fatal("a write with no token succeeded")
	}

	if len(puts(r.trip.Calls())) != 0 || len(r.trip.Calls()) != 0 {
		t.Fatalf("%d calls without a token", len(r.trip.Calls()))
	}
}

// cancelOnPut is a transport whose root write is cancelled in flight: the caller gives up while the PUT is out and the connection drops.
// It counts the reads that follow.
// caller gives up while the PUT is out, and the connection drops. It counts
// the reads that follow.
type cancelOnPut struct {
	*porttest.Transport
	cancel context.CancelFunc
	reads  int
}

// RoundTrip cancels the caller and fails any PUT with a connection error, and counts and forwards every other request.
func (c *cancelOnPut) RoundTrip(ctx context.Context, req port.Request) (port.Response, error) {
	if req.Method == http.MethodPut {
		c.cancel()
		return port.Response{}, errors.New("connection reset")
	}

	c.reads++

	return c.Transport.RoundTrip(ctx, req)
}

// TestPutRootDoesNotReadBackAfterCancel pins that when the caller cancels during the root write PutRoot returns an error and does
// not read the root back.
func TestPutRootDoesNotReadBackAfterCancel(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	trip := &cancelOnPut{Transport: &porttest.Transport{}, cancel: cancel}
	trip.Enqueue(porttest.Reply{Body: rootBody("aa", 7, "")})

	client := New(&fixedTokens{token: "user-1"}, trip, fs.Files{}, porttest.NewClock(),
		WithPolicy(fastPolicy), WithHosts(&countHosts{endpoints: domain.Production()}))
	if _, err := client.PutRoot(ctx, "aa", 6, true); err == nil {
		t.Fatal("no error")
	}

	if trip.reads != 0 {
		t.Fatalf("read the root back %d times after the caller gave up", trip.reads)
	}
}

// TestPutRootDoesNotDemoteOnHostNotThere pins that a cannot-find-host error on the root write is returned as is without reporting
// the sync host as failed.
func TestPutRootDoesNotDemoteOnHostNotThere(t *testing.T) {
	t.Parallel()

	target := domain.Transport(domain.ReasonCannotFindHost)
	r := newRig(t, nil)
	r.trip.Enqueue(porttest.Reply{Err: target})
	_, err := r.client.PutRoot(t.Context(), "aa", 1, true)
	wantEqual(t, err, target)

	if r.hosts.failed != 0 {
		t.Fatal(r.hosts.failed)
	}
}

// TestEmptyUserAgentOmitsTheHeader pins that WithUserAgent("") leaves the User-Agent header off the root write.
func TestEmptyUserAgentOmitsTheHeader(t *testing.T) {
	t.Parallel()
	r := newRig(t, nil, WithUserAgent(""))
	r.trip.Enqueue(porttest.Reply{Body: rootBody("aa", 2, "")})
	_, err := r.client.PutRoot(t.Context(), "aa", 1, true)
	must(t, err)

	if _, ok := r.trip.Calls()[0].Header[domain.HeaderUserAgent]; ok {
		t.Fatal(r.trip.Calls()[0].Header[domain.HeaderUserAgent])
	}
}

// TestUploadNotOnThisPlan pins that a 402 on an upload becomes a not-on-this-plan error carrying the server detail, after one write and no delay.
func TestUploadNotOnThisPlan(t *testing.T) {
	t.Parallel()

	body := []byte("need connect")
	r := newRig(t, nil)
	r.trip.Enqueue(porttest.Reply{Status: 402, Body: body})
	_, err := r.client.Upload(t.Context(), []byte("payload"), "test.pdf", "")
	wantEqual(t, err, domain.NotOnThisPlan(domain.DetailOf(body)))

	if len(puts(r.trip.Calls())) != 1 {
		t.Fatal(len(puts(r.trip.Calls())))
	}

	wantDelays(t, r.sleeper.Delays(), nil)
}

// TestFileUploadUsesTheIndexContentType pins that UploadFile of a file named like the root index sends the index content type,
// whatever the caller passed.
func TestFileUploadUsesTheIndexContentType(t *testing.T) {
	t.Parallel()

	data := []byte("payload")
	hash, r, err := uploadOnce(t, true, data, domain.RootIndexName, "image/png", porttest.Reply{})
	must(t, err)

	if hash != domain.BlobHash(data) {
		t.Fatal(hash)
	}

	contentType, ok := headerOne(puts(r.trip.Calls())[0].Header, "Content-Type")
	if !ok || contentType != domain.ContentTypeIndex {
		t.Fatalf("content type %q", contentType)
	}
}

// TestEmptyContentTypeFollowsTheName pins that Upload with an empty content type derives it from the file name and sends the Google
// hash header of the data.
func TestEmptyContentTypeFollowsTheName(t *testing.T) {
	t.Parallel()

	data := []byte("payload")
	r := newRig(t, nil)
	r.trip.Enqueue(porttest.Reply{})
	_, err := r.client.Upload(t.Context(), data, "test.pdf", "")
	must(t, err)

	call := puts(r.trip.Calls())[0]

	contentType, ok := headerOne(call.Header, "Content-Type")
	if !ok || contentType != domain.ContentType("test.pdf") {
		t.Fatalf("content type %q", contentType)
	}

	goog, ok := headerOne(call.Header, domain.HeaderGoogHash)
	if !ok || goog != domain.GoogHash(data) {
		t.Fatalf("goog %q", goog)
	}
}

// A store may take an object and answer 202 Accepted with no body: any 2xx
// is a success, and the write is not repeated.
func TestUploadAcceptsAnAcceptedAnswer(t *testing.T) {
	t.Parallel()

	for _, file := range []bool{false, true} {
		data := []byte("payload")
		hash, r, err := uploadOnce(t, file, data, "test.pdf", "", porttest.Reply{Status: http.StatusAccepted})
		must(t, err)

		if hash != domain.BlobHash(data) {
			t.Fatal(hash)
		}

		if len(puts(r.trip.Calls())) != 1 {
			t.Fatalf("file %t: %d writes", file, len(puts(r.trip.Calls())))
		}
	}
}
