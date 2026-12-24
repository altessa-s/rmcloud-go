// Copyright 2026 ALTESSA SOLUTIONS INC.
// Use of this source code is governed by the MIT license that can be found in
// the LICENSE file.

package httpapi

import (
	"bytes"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"testing"
)

// must aborts the test through t.Fatal on a non-nil err, which keeps setup steps in tests to one line.
func must(t *testing.T, err error) {
	t.Helper()

	if err != nil {
		t.Fatal(err)
	}
}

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

// testTransport turns the wire log off unless opts turn it on.
// A later WithLevel in opts replaces the off default.
func testTransport(buf *bytes.Buffer, opts ...Option) *Transport {
	all := []Option{WithLevel(LevelOff), WithoutSSRFProtection()}
	if buf != nil {
		all = append(all, WithWireWriter(buf))
	}

	all = append(all, opts...)

	return New(all...)
}

// mustURL parses raw into a url.URL value and aborts the test when raw is malformed, so server URLs from httptest can be passed to requests.
func mustURL(t *testing.T, raw string) url.URL {
	t.Helper()

	u, err := url.Parse(raw)
	if err != nil {
		t.Fatal(err)
	}

	return *u
}

// roundTripFunc lets a test supply a plain function as the http.RoundTripper under an adapter.
type roundTripFunc func(*http.Request) (*http.Response, error)

// RoundTrip calls f, so a roundTripFunc satisfies http.RoundTripper.
func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// httpResp builds a canned HTTP/1.1 response with a readable body and the originating request attached, for fake transports.
func httpResp(req *http.Request, status int, header http.Header, body string) *http.Response {
	if header == nil {
		header = make(http.Header)
	}

	return &http.Response{
		StatusCode:    status,
		Header:        header,
		Body:          io.NopCloser(bytes.NewReader([]byte(body))),
		ContentLength: int64(len(body)),
		Proto:         "HTTP/1.1",
		ProtoMajor:    1,
		ProtoMinor:    1,
		Request:       req,
	}
}
