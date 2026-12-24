// Copyright 2026 ALTESSA SOLUTIONS INC.
// Use of this source code is governed by the MIT license that can be found in
// the LICENSE file.

package httpapi

import (
	"bytes"
	"errors"
	"io"
	"strings"
	"testing"
)

// TestCopyLimited pins that copyLimited stops one byte past the ceiling with errTooBig and writes only up to the ceiling, reports the
// written count to the callback, and passes write errors, short writes and io.ErrNoProgress through; an empty source copies nothing.
func TestCopyLimited(t *testing.T) {
	t.Parallel()

	t.Run("one read past a short ceiling", func(t *testing.T) {
		var (
			last int64
			buf  bytes.Buffer
		)

		n, err := copyLimited(&buf, strings.NewReader("abcdefghij"), 2, func(written int64) { last = written })
		if !errors.Is(err, errTooBig) || n != 3 || buf.String() != "ab" || last != 2 {
			t.Fatalf("n=%d err=%v body=%q last=%d", n, err, buf.String(), last)
		}
	})

	t.Run("limit four counts five and writes four", func(t *testing.T) {
		var (
			last int64
			buf  bytes.Buffer
		)

		n, err := copyLimited(&buf, strings.NewReader("abcdefghij"), 4, func(written int64) { last = written })
		if !errors.Is(err, errTooBig) || n != 5 || buf.String() != "abcd" || last != 4 {
			t.Fatalf("n=%d err=%v body=%q last=%d", n, err, buf.String(), last)
		}
	})

	t.Run("second read past a full ceiling", func(t *testing.T) {
		var buf bytes.Buffer

		n, err := copyLimited(&buf, &chunkReader{chunks: [][]byte{[]byte("abcd"), []byte("abcdefghij")}}, 4, nil)
		if !errors.Is(err, errTooBig) || n != 5 || buf.String() != "abcd" {
			t.Fatalf("n=%d err=%v body=%q", n, err, buf.String())
		}
	})

	t.Run("memory ceiling plus one", func(t *testing.T) {
		const extra = 100

		n, err := copyLimited(io.Discard, &countReader{left: int(memoryLimit) + extra}, memoryLimit, nil)
		if !errors.Is(err, errTooBig) || n != memoryLimit+1 {
			t.Fatalf("n=%d err=%v", n, err)
		}
	})

	t.Run("write error", func(t *testing.T) {
		n, err := copyLimited(failWriter{}, strings.NewReader("abcdefghij"), 4, nil)
		if !errors.Is(err, io.ErrClosedPipe) || errors.Is(err, errTooBig) || n != 0 {
			t.Fatalf("n=%d err=%v", n, err)
		}
	})

	t.Run("short write", func(t *testing.T) {
		_, err := copyLimited(shortWriter{}, strings.NewReader("abcdefghij"), 4, nil)
		if !errors.Is(err, io.ErrShortWrite) {
			t.Fatal(err)
		}
	})

	t.Run("no progress", func(t *testing.T) {
		_, err := copyLimited(io.Discard, zeroReader{}, 4, nil)
		if !errors.Is(err, io.ErrNoProgress) {
			t.Fatal(err)
		}
	})

	t.Run("immediate eof", func(t *testing.T) {
		var buf bytes.Buffer

		n, err := copyLimited(&buf, strings.NewReader(""), 4, nil)
		if err != nil || n != 0 || buf.Len() != 0 {
			t.Fatalf("n=%d err=%v", n, err)
		}
	})
}

// chunkReader returns each element of chunks as one Read, so a test can control how the data is split across reads.
type chunkReader struct {
	chunks [][]byte
	i      int
}

// Read returns the next chunk, or io.EOF when all chunks are used.
func (r *chunkReader) Read(p []byte) (int, error) {
	if r.i >= len(r.chunks) {
		return 0, io.EOF
	}

	n := copy(p, r.chunks[r.i])
	r.i++

	return n, nil
}

// countReader yields left bytes of 'a' without allocating a source buffer, to feed a body larger than the memory limit.
type countReader struct{ left int }

// Read fills p with 'a' until left bytes have been served, then returns io.EOF.
func (r *countReader) Read(p []byte) (int, error) {
	if r.left == 0 {
		return 0, io.EOF
	}

	n := min(len(p), r.left)
	for i := range n {
		p[i] = 'a'
	}

	r.left -= n

	return n, nil
}

// failWriter rejects every write with io.ErrClosedPipe, to test how copyLimited reports a destination failure.
type failWriter struct{}

// Write returns io.ErrClosedPipe without consuming p.
func (failWriter) Write([]byte) (int, error) { return 0, io.ErrClosedPipe }

// shortWriter accepts one byte less than it is given without an error, which copyLimited must report as io.ErrShortWrite.
type shortWriter struct{}

// Write consumes len(p)-1 bytes and reports no error.
func (shortWriter) Write(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}

	return len(p) - 1, nil
}

// zeroReader never returns data or an error, to test that readers making no progress end with io.ErrNoProgress.
type zeroReader struct{}

// Read returns 0, nil on every call.
func (zeroReader) Read([]byte) (int, error) { return 0, nil }
