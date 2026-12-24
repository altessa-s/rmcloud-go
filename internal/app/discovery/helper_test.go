// Copyright 2026 ALTESSA SOLUTIONS INC.
// Use of this source code is governed by the MIT license that can be found in
// the LICENSE file.

package discovery

import (
	"bytes"
	"context"
	"encoding/base64"
	"log/slog"
	"net/url"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/altessa-s/go-atlas-core/types/redacted"

	"github.com/altessa-s/rmcloud-go/internal/port"
)

// captureLog installs a debug handler for the rest of the test.
// These tests do not call t.Parallel: the default logger is process-wide.
func captureLog(t *testing.T) *bytes.Buffer {
	t.Helper()

	var buf bytes.Buffer

	prev := slog.Default()

	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(prev) })

	return &buf
}

// mustURL parses raw into a url.URL and stops the test at once when raw is not a valid URL.
func mustURL(t *testing.T, raw string) url.URL {
	t.Helper()

	u, err := url.Parse(raw)
	if err != nil {
		t.Fatal(err)
	}

	return *u
}

// testJWT builds a token from a fixed header, the given JSON payload and a fixed signature.
// The resolver only reads claims and never checks the signature.
func testJWT(payload string) string {
	return "h." + base64.RawURLEncoding.EncodeToString([]byte(payload)) + ".s"
}

// testClock is a mutex-guarded clock that stands still until a test calls advance, so cache lifetimes can be crossed on demand.
type testClock struct {
	mu sync.Mutex
	at time.Time
}

// newClock returns a testClock that reads at until it is advanced.
func newClock(at time.Time) *testClock { return &testClock{at: at} }

// now returns the current time of the testClock.
func (c *testClock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()

	return c.at
}

// advance moves the testClock forward by d.
func (c *testClock) advance(d time.Duration) {
	c.mu.Lock()
	c.at = c.at.Add(d)
	c.mu.Unlock()
}

// staticTokens is a token source that returns one fixed token and counts how many times it was asked.
type staticTokens struct {
	token string
	calls atomic.Int32
}

// UserToken returns the fixed token and increments the call counter.
func (s *staticTokens) UserToken(context.Context) (redacted.RedactedString, error) {
	s.calls.Add(1)
	return redacted.RedactedString(s.token), nil
}

// boomTokens is a token source for tests where the resolver must never ask for a token; any call panics.
type boomTokens struct{}

// UserToken panics, which fails the test that was meant not to reach the token source.
func (boomTokens) UserToken(context.Context) (redacted.RedactedString, error) {
	panic("token source called")
}

// boomTrip is a discovery round tripper for tests where the resolver must never fetch the document;
// any call panics.
type boomTrip struct{}

// RoundTrip panics, which fails the test that was meant not to reach the network.
func (boomTrip) RoundTrip(context.Context, port.Request) (port.Response, error) {
	panic("discovery called")
}

// waitSignal blocks until ch yields a value or closes and fails the test with what after two seconds,
// so a lost signal cannot hang the suite.
func waitSignal(t *testing.T, ch <-chan struct{}, what string) {
	t.Helper()

	select {
	case <-ch:
	case <-time.After(2 * time.Second):
		t.Fatal(what)
	}
}

// portTripFunc lets a test write a round tripper as a plain function.
type portTripFunc func(context.Context, port.Request) (port.Response, error)

// RoundTrip calls the function.
func (f portTripFunc) RoundTrip(ctx context.Context, req port.Request) (port.Response, error) {
	return f(ctx, req)
}

// nowFunc is a clock read from a function. The resolver never sleeps.
type nowFunc func() time.Time

// Now returns the time the function reports.
func (f nowFunc) Now() time.Time { return f() }

// Sleep returns the context error at once without waiting, since the resolver never sleeps.
func (nowFunc) Sleep(ctx context.Context, _ time.Duration) error { return ctx.Err() }
