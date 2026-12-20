// Copyright 2026 ALTESSA SOLUTIONS INC.
// Use of this source code is governed by the MIT license that can be found in
// the LICENSE file.

package rmcloud_test

import (
	"bytes"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/altessa-s/rmcloud-go"
)

// countingTripper counts the requests that pass through it.
type countingTripper struct {
	calls atomic.Int32
	next  http.RoundTripper
}

// RoundTrip counts the call and forwards req to next.
func (c *countingTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	c.calls.Add(1)
	return c.next.RoundTrip(req)
}

// TestRoundTripperCarriesTheCalls pins that WithRoundTripper routes a device registration through the given transport once,
// and that a later WithRoundTripper(nil) does not remove it.
func TestRoundTripperCarriesTheCalls(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("device-token"))
	}))
	t.Cleanup(srv.Close)

	rt := &countingTripper{next: http.DefaultTransport}

	c, err := rmcloud.New(newMemStore(), rmcloud.WithEndpoints(loopback(t, srv.URL)),
		rmcloud.WithRoundTripper(rt),
		rmcloud.WithRoundTripper(nil),
	)
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = c.Close() })

	if err := c.RegisterDevice(t.Context(), "abcdefgh"); err != nil {
		t.Fatal(err)
	}

	if rt.calls.Load() != 1 {
		t.Fatalf("calls through the round tripper = %d", rt.calls.Load())
	}
}

// TestLoggerReceivesTheRecords pins that a logger given with WithLogger receives the "device registered" record of RegisterDevice.
func TestLoggerReceivesTheRecords(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("device-token"))
	}))
	t.Cleanup(srv.Close)

	var buf bytes.Buffer

	c, err := rmcloud.New(newMemStore(), rmcloud.WithEndpoints(loopback(t, srv.URL)),
		rmcloud.WithLogger(slog.New(slog.NewTextHandler(&buf, nil))),
	)
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = c.Close() })

	if err := c.RegisterDevice(t.Context(), "abcdefgh"); err != nil {
		t.Fatal(err)
	}

	if !strings.Contains(buf.String(), "device registered") {
		t.Fatalf("log = %s", buf.String())
	}
}

// TestCloseIsSafeTwiceAndWithoutStart pins that Close returns nil on a client that never started notifications and on a second call.
func TestCloseIsSafeTwiceAndWithoutStart(t *testing.T) {
	c, err := rmcloud.New(newMemStore())
	if err != nil {
		t.Fatal(err)
	}

	if err := c.Close(); err != nil {
		t.Fatal(err)
	}

	if err := c.Close(); err != nil {
		t.Fatal(err)
	}
}

// TestFileHash pins that FileHash returns the BlobHash of the file contents, and fails for a missing file.
func TestFileHash(t *testing.T) {
	path := filepath.Join(t.TempDir(), "blob")
	if err := os.WriteFile(path, []byte("abc"), 0o600); err != nil {
		t.Fatal(err)
	}

	got, err := rmcloud.FileHash(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}

	if got != rmcloud.BlobHash([]byte("abc")) {
		t.Fatalf("hash = %s", got)
	}

	if _, err := rmcloud.FileHash(t.Context(), filepath.Join(t.TempDir(), "missing")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("missing file: %v", err)
	}
}

// TestFromEnvironmentReportsARefusal pins that an unsafe RMCLOUD_AUTH_HOST makes FromEnvironment return an error naming the variable
// and keep the production host, while a valid RMCLOUD_SYNC_HOST is still applied.
func TestFromEnvironmentReportsARefusal(t *testing.T) {
	e, err := rmcloud.FromEnvironment(map[string]string{
		"RMCLOUD_AUTH_HOST": "http://example.com",
		"RMCLOUD_SYNC_HOST": "https://sync.example",
	})
	if err == nil || !strings.Contains(err.Error(), "RMCLOUD_AUTH_HOST") {
		t.Fatalf("err = %v", err)
	}

	if e.AuthHost.Host != rmcloud.Production().AuthHost.Host || e.SyncHost.Host != "sync.example" {
		t.Fatalf("endpoints = %s %s", e.AuthHost.Host, e.SyncHost.Host)
	}
}

// TestNotificationKindNames pins the String names of the four notification kinds and "unknown" for the zero value.
func TestNotificationKindNames(t *testing.T) {
	for kind, want := range map[rmcloud.NotificationKind]string{
		rmcloud.NotificationConnected:  "connected",
		rmcloud.NotificationEvent:      "event",
		rmcloud.NotificationUnreadable: "unreadable",
		rmcloud.NotificationDropped:    "dropped",
		0:                              "unknown",
	} {
		if kind.String() != want {
			t.Errorf("%d = %s, want %s", kind, kind, want)
		}
	}
}
