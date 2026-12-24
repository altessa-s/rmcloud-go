// Copyright 2026 ALTESSA SOLUTIONS INC.
// Use of this source code is governed by the MIT license that can be found in
// the LICENSE file.

package httpapi

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/altessa-s/rmcloud-go/internal/domain"
	"github.com/altessa-s/rmcloud-go/internal/domaintest"
	"github.com/altessa-s/rmcloud-go/internal/port"
)

// TestDiscoverySendsNothingOfItsOwn pins that a discovery request carries no User-Agent and no Authorization header
// and still returns the 200 body.
func TestDiscoverySendsNothingOfItsOwn(t *testing.T) {
	t.Parallel()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if _, ok := r.Header["User-Agent"]; ok {
			t.Errorf("user agent %v", r.Header["User-Agent"])
		}

		if r.Header.Get("Authorization") != "" {
			t.Error("authorization sent")
		}

		_, _ = w.Write([]byte(`{"notifications":"eu.notes.remarkable.com"}`))
	}))
	t.Cleanup(srv.Close)
	resp, err := NewDiscovery(nil, WithoutSSRFProtection()).RoundTrip(t.Context(), port.Request{URL: mustURL(t, srv.URL)})
	must(t, err)

	if resp.Status != http.StatusOK || !strings.Contains(string(resp.Body), "eu.notes") {
		t.Fatalf("%d %q", resp.Status, resp.Body)
	}
}

// TestDiscoveryDoesNotFollowARedirect pins that a 302 from the discovery host is returned as is and the Location target is never fetched.
func TestDiscoveryDoesNotFollowARedirect(t *testing.T) {
	t.Parallel()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "https://elsewhere.example/", http.StatusFound)
	}))
	t.Cleanup(srv.Close)
	resp, err := NewDiscovery(srv.Client().Transport).RoundTrip(t.Context(), port.Request{URL: mustURL(t, srv.URL)})
	must(t, err)

	if resp.Status != http.StatusFound {
		t.Fatalf("status %d", resp.Status)
	}
}

// TestDiscoveryReadsOneBytePastTheLimit pins that an oversized discovery body is cut at DiscoveryLimit+1 bytes, so the caller can detect truncation.
func TestDiscoveryReadsOneBytePastTheLimit(t *testing.T) {
	t.Parallel()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(strings.Repeat(" ", domain.DiscoveryLimit+100)))
	}))
	t.Cleanup(srv.Close)
	resp, err := NewDiscovery(nil, WithoutSSRFProtection()).RoundTrip(t.Context(), port.Request{URL: mustURL(t, srv.URL)})
	must(t, err)

	if len(resp.Body) != domain.DiscoveryLimit+1 {
		t.Fatalf("body %d", len(resp.Body))
	}
}

// TestDiscoveryClassifiesAFailure pins that a refused connection to a closed server maps to the CannotConnectToHost transport error.
func TestDiscoveryClassifiesAFailure(t *testing.T) {
	t.Parallel()

	srv := httptest.NewServer(http.NotFoundHandler())
	u := mustURL(t, srv.URL)
	srv.Close()

	_, err := NewDiscovery(nil, WithoutSSRFProtection()).RoundTrip(t.Context(), port.Request{URL: u})
	if !domaintest.SameError(err, domain.Transport(domain.ReasonCannotConnectToHost)) {
		t.Fatalf("%v", err)
	}
}

// TestDiscoveryClosesIdleConnection pins that CloseIdleConnections drops the pooled connection, so the next request dials a new one.
func TestDiscoveryClosesIdleConnection(t *testing.T) {
	t.Parallel()

	peers := make(chan string, 2)
	srv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) { peers <- r.RemoteAddr }))
	t.Cleanup(srv.Close)

	d := NewDiscovery(nil, WithoutSSRFProtection())
	req := port.Request{URL: mustURL(t, srv.URL)}
	_, err := d.RoundTrip(t.Context(), req)
	must(t, err)
	d.CloseIdleConnections()
	_, err = d.RoundTrip(t.Context(), req)
	must(t, err)

	if <-peers == <-peers {
		t.Fatal("discovery reused the connection after idle pools were closed")
	}
}

// TestDiscoveryCanceledBodyEOF pins that cancelling the context while the body reaches EOF returns context.Canceled and an empty response.
func TestDiscoveryCanceledBodyEOF(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	d := NewDiscovery(roundTripFunc(func(r *http.Request) (*http.Response, error) {
		resp := httpResp(r, http.StatusOK, nil, "")
		resp.Body = cancelAtEOF{cancel}

		return resp, nil
	}))

	resp, err := d.RoundTrip(ctx, port.Request{URL: mustURL(t, "https://host.example/discovery")})
	if !errors.Is(err, context.Canceled) || !zeroResponse(resp) {
		t.Fatalf("got %+v, %v; want empty response and cancellation", resp, err)
	}
}
