// Copyright 2026 ALTESSA SOLUTIONS INC.
// Use of this source code is governed by the MIT license that can be found in
// the LICENSE file.

package httpapi

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"

	"github.com/altessa-s/rmcloud-go/internal/domain"
	"github.com/altessa-s/rmcloud-go/internal/port"
)

// do sends httpReq. The response body is the caller's to close: readMemory
// and Download both do.
func (t *Transport) do(
	ctx context.Context, client *http.Client, httpReq *http.Request, body []byte, skipBody bool,
) (*http.Response, *url.URL, string, error) {
	method := httpReq.Method
	snap := snapshotURL(httpReq.URL)
	t.wire.sent(method, snap, httpReq.Header, body, skipBody)
	suppressUserAgent(httpReq.Header)

	resp, err := client.Do(httpReq)
	if err != nil {
		if resp != nil && resp.Body != nil {
			_ = resp.Body.Close()
		}

		return nil, snap, method, t.failure(ctx, method, snap, err)
	}

	if resp != nil && resp.Body == nil {
		resp.Body = io.NopCloser(bytes.NewReader(nil))
	}

	return resp, snap, method, nil
}

// readMemory reads the body into memory. stall cancels the request, whose
// context is a child of ctx: a body that brings no byte for the idle read
// timeout is canceled through it and fails as a timeout. ctx is the
// caller's, and its end is returned as it is.
func (t *Transport) readMemory(
	ctx context.Context, resp *http.Response, snap *url.URL, method string, stall context.CancelCauseFunc,
) (port.Response, error) {
	if resp.Body == nil {
		resp.Body = io.NopCloser(bytes.NewReader(nil))
	}
	defer func() { _ = resp.Body.Close() }()

	watch := watchIdle(resp.Body, t.idleReadTimeout, stall)
	body, err := readLimited(watch, memoryLimit, resp.ContentLength)
	watch.stop()

	if errors.Is(err, errTooBig) {
		// The count is the ceiling plus one, as copyLimited reports it.
		n := memoryLimit + 1
		finalURL, finalMethod := finalHop(resp, snap, method)

		t.logger().Debug("oversized response", "bytes", n)
		t.wire.oversized(resp.StatusCode, finalMethod, finalURL, resp.Header, memoryLimit)

		return port.Response{}, domain.OversizedResponse(n, memoryLimit)
	}
	// Closing a canceled response can yield EOF even when the body was incomplete.
	if callerErr := ctx.Err(); callerErr != nil {
		return port.Response{}, t.failure(ctx, method, snap, callerErr)
	}

	if watch.expired.Load() {
		t.wire.failed(method, snap, errIdleRead.Error())
		return port.Response{}, domain.Transport(domain.ReasonTimedOut)
	}

	if err != nil {
		return port.Response{}, t.failure(ctx, method, snap, err)
	}

	finalURL, finalMethod := finalHop(resp, snap, method)
	t.wire.received(resp.StatusCode, finalMethod, finalURL, snap, resp.Header, body, false, int64(len(body)))

	return port.Response{
		Status: resp.StatusCode,
		Header: cloneHeader(resp.Header),
		Body:   body,
	}, nil
}

// failure classifies err for the caller and logs a scrubbed detail instead of
// err's text: both the HTTP client and a response body can put credentials in
// an error message.
func (t *Transport) failure(ctx context.Context, method string, snap *url.URL, err error) error {
	failure := classify(ctx, err)

	if t.wire.on() {
		detail := "HTTP transport error"
		if ue, ok := errors.AsType[*url.Error](err); ok && errors.Is(ue.Err, errRedirectLimit) {
			detail = fmt.Sprintf("%s %q: %s", ue.Op, safeURLText(ue.URL), errRedirectLimit)
		} else if callerErr := ctx.Err(); callerErr != nil {
			detail = callerErr.Error()
		}

		t.wire.failed(method, snap, detail)
	}

	return failure
}

// newRequest builds the net/http request for a port request.
func newRequest(ctx context.Context, req port.Request) (*http.Request, error) {
	method := req.Method
	if method == "" {
		method = http.MethodGet
	}

	httpReq, err := newHTTPRequest(ctx, method, req.URL)
	if err != nil {
		return nil, err
	}

	if req.Header != nil {
		httpReq.Header = http.Header(req.Header).Clone()
	}

	return httpReq, nil
}

// newHTTPRequest builds a request for u as it stands. The URL is assigned
// rather than parsed from its string, so the spelling the caller built,
// including an escaped path, is the spelling that goes on the wire.
func newHTTPRequest(ctx context.Context, method string, u url.URL) (*http.Request, error) {
	req, err := http.NewRequestWithContext(ctx, method, "/", nil)
	if err != nil {
		return nil, err
	}

	req.URL = &u
	req.Host = u.Host

	return req, nil
}

// setMemoryBody sets an in-memory body on req and makes it replayable for redirects and retries.
func setMemoryBody(req *http.Request, body []byte) {
	method := strings.ToUpper(req.Method)
	if len(body) == 0 && method != http.MethodPost && method != http.MethodPut && method != http.MethodPatch {
		return
	}

	req.Body = io.NopCloser(bytes.NewReader(body))
	req.ContentLength = int64(len(body))
	req.GetBody = func() (io.ReadCloser, error) {
		return io.NopCloser(bytes.NewReader(body)), nil
	}
}

// suppressUserAgent sets an empty User-Agent unless h already has one, so net/http adds no default.
func suppressUserAgent(h http.Header) {
	if h == nil {
		return
	}

	for key := range h {
		if strings.EqualFold(key, "User-Agent") {
			return
		}
	}

	h["User-Agent"] = []string{""}
}

// snapshotURL returns a copy of u, or nil for a nil URL.
func snapshotURL(u *url.URL) *url.URL {
	if u == nil {
		return nil
	}

	return new(*u)
}

// finalHop returns the URL and method of the last request the response answers, falling back to snap and method.
func finalHop(resp *http.Response, snap *url.URL, method string) (*url.URL, string) {
	if resp != nil && resp.Request != nil {
		m := resp.Request.Method
		if m == "" {
			m = method
		}

		if resp.Request.URL != nil {
			return snapshotURL(resp.Request.URL), m
		}

		return snap, m
	}

	return snap, method
}

// cloneHeader converts h to a port.Header with its own value slices.
func cloneHeader(h http.Header) port.Header {
	if len(h) == 0 {
		return nil
	}

	return port.Header(h.Clone())
}
