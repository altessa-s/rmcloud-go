// Copyright 2026 ALTESSA SOLUTIONS INC.
// Use of this source code is governed by the MIT license that can be found in
// the LICENSE file.

package syncstore

import (
	"bytes"
	"log/slog"
	"strings"
	"testing"

	"github.com/altessa-s/rmcloud-go/internal/domain"
	"github.com/altessa-s/rmcloud-go/internal/porttest"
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

// TestRootPointerLogsSchema pins that a root answer with a schemaVersion logs "root pointer: schema 3" below INFO level.
func TestRootPointerLogsSchema(t *testing.T) {
	buf := captureLog(t)
	r := newRig(t, nil)
	r.trip.Enqueue(porttest.Reply{Body: rootBody("aa", 1, `"schemaVersion":3`)})
	_, err := r.client.Root(t.Context())
	must(t, err)

	text := buf.String()
	if !strings.Contains(text, "root pointer: schema 3") {
		t.Fatal(text)
	}

	if strings.Contains(text, "level=INFO") {
		t.Fatal(text)
	}
}

// TestHashAndGenerationOnlyIsSilentUntilTheNextSchema pins that a root with only hash and generation logs nothing, and that the next
// root carrying a schemaVersion logs the change from nothing to 3.
func TestHashAndGenerationOnlyIsSilentUntilTheNextSchema(t *testing.T) {
	buf := captureLog(t)
	r := newRig(t, nil)
	r.trip.Enqueue(
		porttest.Reply{Body: rootBody("aa", 1, "")},
		porttest.Reply{Body: rootBody("aa", 1, `"schemaVersion":3`)},
	)
	_, err := r.client.Root(t.Context())
	must(t, err)

	if strings.Contains(buf.String(), "root pointer") {
		t.Fatal(buf.String())
	}

	_, err = r.client.Root(t.Context())
	must(t, err)

	if !strings.Contains(buf.String(), "schema nothing → 3") {
		t.Fatal(buf.String())
	}
}

// TestIdenticalAdvisoryIsLoggedOnce pins that the same root advisory seen twice is logged only once.
func TestIdenticalAdvisoryIsLoggedOnce(t *testing.T) {
	buf := captureLog(t)
	r := newRig(t, nil)
	body := rootBody("aa", 1, `"schemaVersion":3`)
	r.trip.Enqueue(porttest.Reply{Body: body}, porttest.Reply{Body: body})
	_, err := r.client.Root(t.Context())
	must(t, err)
	_, err = r.client.Root(t.Context())
	must(t, err)

	if strings.Count(buf.String(), "root pointer: schema 3") != 1 {
		t.Fatal(buf.String())
	}
}

// TestMaxNetworkJobsIsNotOrdinary pins that a maxNetworkJobs advisory is logged at INFO as not followed, and not as a schema change.
func TestMaxNetworkJobsIsNotOrdinary(t *testing.T) {
	buf := captureLog(t)
	r := newRig(t, nil)
	r.trip.Enqueue(porttest.Reply{Body: rootBody("aa", 1, `"maxNetworkJobs":2`)})
	_, err := r.client.Root(t.Context())
	must(t, err)

	text := buf.String()
	if !strings.Contains(text, "maxNetworkJobs 2 (not followed: this client keeps its own ceiling)") {
		t.Fatal(text)
	}

	if !strings.Contains(text, "level=INFO") {
		t.Fatal(text)
	}

	if strings.Contains(text, "→") {
		t.Fatal(text)
	}
}

// TestMissingRootIsNotLoggedAsAnError pins that a 404 on the V4 root is logged at DEBUG as a failed request, never as an error,
// and that the following V3 root without advisory logs no root pointer.
func TestMissingRootIsNotLoggedAsAnError(t *testing.T) {
	buf := captureLog(t)
	r := newRig(t, nil)
	r.trip.Enqueue(
		porttest.Reply{Status: 404},
		porttest.Reply{Body: rootBody("bb", 2, "")},
	)
	_, err := r.client.Root(t.Context())
	must(t, err)

	text := buf.String()

	want := `level=DEBUG msg="request failed" path=/sync/v4/root err="rmcloud: http 404 /sync/v4/root"`
	if !strings.Contains(text, want) {
		t.Fatal(text)
	}

	if strings.Contains(text, "level=ERROR") {
		t.Fatal(text)
	}

	if strings.Contains(text, "root pointer") {
		t.Fatal(text)
	}
}

// TestMalformedRootIsNotARequestFailure pins that a malformed root is returned as a malformed-response error and logs neither a
// failed request nor a root pointer.
func TestMalformedRootIsNotARequestFailure(t *testing.T) {
	buf := captureLog(t)
	r := newRig(t, nil)
	r.trip.Enqueue(porttest.Reply{Body: []byte("{}")})
	_, err := r.client.Root(t.Context())
	wantEqual(t, err, domain.MalformedResponse("root response"))

	text := buf.String()
	if strings.Contains(text, "request failed") || strings.Contains(text, "root pointer") {
		t.Fatal(text)
	}
}

// TestNodeHashIndexIsLogged pins that an index fetched by its node hash logs that it is addressed by the node hash.
func TestNodeHashIndexIsLogged(t *testing.T) {
	buf := captureLog(t)
	text := "3\naaaa:80000000:doc-1:1:210\n"
	parsed, err := domain.Parse(text)
	must(t, err)
	node, err := domain.NodeHash(parsed.Entries)
	must(t, err)
	r := newRig(t, nil)
	r.trip.Enqueue(porttest.Reply{Body: []byte(text)})
	_, err = r.client.Index(t.Context(), node, "doc.docSchema")
	must(t, err)

	if !strings.Contains(buf.String(), "index is addressed by its node hash") {
		t.Fatal(buf.String())
	}
}

// TestCountMismatchIsLogged pins that an index whose count line disagrees with its records is still returned and logs declared=99 records=1.
func TestCountMismatchIsLogged(t *testing.T) {
	buf := captureLog(t)
	text := "4\n0:.:99:160\naaaa:80000000:doc-1:2:120\n"
	r := newRig(t, nil)
	r.trip.Enqueue(porttest.Reply{Body: []byte(text)})
	_, err := r.client.Index(t.Context(), domain.BlobHash([]byte(text)), "root.docSchema")
	must(t, err)

	if !strings.Contains(buf.String(), "index count line disagrees with its records") ||
		!strings.Contains(buf.String(), "declared=99 records=1") {
		t.Fatal(buf.String())
	}
}

// TestInjectedLoggerReceivesTheRecords pins that WithLogger sends the client's log records to the given logger.
func TestInjectedLoggerReceivesTheRecords(t *testing.T) {
	t.Parallel()

	var buf bytes.Buffer

	logger := slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug}))
	r := newRig(t, nil, WithLogger(logger))
	r.trip.Enqueue(porttest.Reply{Body: rootBody("aa", 1, `"schemaVersion":3`)})
	_, err := r.client.Root(t.Context())
	must(t, err)

	if !strings.Contains(buf.String(), "root pointer: schema 3") {
		t.Fatal(buf.String())
	}
}
