// Copyright 2026 ALTESSA SOLUTIONS INC.
// Use of this source code is governed by the MIT license that can be found in
// the LICENSE file.

package auth

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"strings"
	"testing"

	"github.com/altessa-s/go-atlas-core/time/clock"
	"github.com/altessa-s/go-atlas-core/types/redacted"

	"github.com/altessa-s/rmcloud-go/internal/domain"
	"github.com/altessa-s/rmcloud-go/internal/port"
	"github.com/altessa-s/rmcloud-go/internal/porttest"
)

// errStore is the sentinel error brokenStore returns, so tests can match it with errors.Is.
var errStore = errors.New("store unavailable")

// brokenStore fails the calls named in fail and passes the rest through.
type brokenStore struct {
	port.SecretStore
	failSecret map[domain.SecretName]bool
	failForget map[domain.SecretName]bool
}

// Secret returns errStore for the secrets marked in failSecret and reads the wrapped store for the rest.
func (b brokenStore) Secret(ctx context.Context, which domain.SecretName) (string, bool, error) {
	if b.failSecret[which] {
		return "", false, errStore
	}

	return b.SecretStore.Secret(ctx, which)
}

// Forget returns errStore for the secrets marked in failForget and removes the rest from the wrapped store.
func (b brokenStore) Forget(ctx context.Context, which domain.SecretName) error {
	if b.failForget[which] {
		return errStore
	}

	return b.SecretStore.Forget(ctx, which)
}

// testDeps is the three dependencies New takes, so a test can drop one.
type testDeps struct {
	Secrets port.SecretStore
	Trip    port.RoundTripper
	Clock   clock.Clock
}

// build calls New with the dependencies as they are, so a test that nils one of them can expect the panic.
func (d testDeps) build() *Provider { return New(d.Secrets, d.Trip, d.Clock) }

// TestEveryDependencyIsRequired pins that New panics, naming the missing argument, when the secret store, the round tripper or the
// clock is nil.
func TestEveryDependencyIsRequired(t *testing.T) {
	t.Parallel()

	full := func() testDeps {
		return testDeps{Secrets: porttest.NewSecrets(nil), Trip: &porttest.Transport{}, Clock: porttest.NewClock()}
	}
	for name, drop := range map[string]func(*testDeps){
		"Secrets": func(d *testDeps) { d.Secrets = nil },
		"Trip":    func(d *testDeps) { d.Trip = nil },
		"Clock":   func(d *testDeps) { d.Clock = nil },
	} {
		deps := full()
		drop(&deps)
		func() {
			defer func() {
				if r := recover(); r == nil || !strings.Contains(fmt.Sprint(r), name) {
					t.Errorf("%s: panic = %v", name, r)
				}
			}()

			deps.build()
		}()
	}

	full().build()
}

// TestEndpointsAndLoggerOptions pins that WithEndpoints sends the registration request to the configured auth host and that
// WithLogger receives the "device registered" log line.
func TestEndpointsAndLoggerOptions(t *testing.T) {
	t.Parallel()

	auth, err := url.Parse("https://auth.example")
	must(t, err)

	var buf bytes.Buffer

	h := newHarness(t, nil,
		WithEndpoints(domain.Endpoints{AuthHost: *auth, SyncHost: *auth}),
		WithLogger(slog.New(slog.NewTextHandler(&buf, nil))),
	)
	h.trip.Enqueue(porttest.Reply{Body: []byte("device-token-value")})
	must(t, h.p.RegisterDevice(t.Context(), "abcdefgh"))

	if call := oneCall(t, h.trip); call.URL.Host != "auth.example" {
		t.Fatalf("host = %s", call.URL.Host)
	}

	if !strings.Contains(buf.String(), "device registered") {
		t.Fatalf("log = %s", buf.String())
	}
}

// TestStoreFailuresAreReturned pins how a failing secret store surfaces: IsRegistered, RevokeDevice and ForgetDevice return the
// store error, a failed user token read falls through to a new exchange, and a failed device token read fails the exchange.
func TestStoreFailuresAreReturned(t *testing.T) {
	t.Parallel()

	initial := map[domain.SecretName]string{
		domain.SecretDeviceToken: "device",
		domain.SecretDeviceID:    "id",
	}

	t.Run("is registered", func(t *testing.T) {
		t.Parallel()

		store := brokenStore{SecretStore: porttest.NewSecrets(initial), failSecret: map[domain.SecretName]bool{domain.SecretDeviceToken: true}}

		p := open(store, &porttest.Transport{}, nowClock())
		if _, err := p.IsRegistered(t.Context()); !errors.Is(err, errStore) {
			t.Fatalf("err = %v", err)
		}

		if err := p.RevokeDevice(t.Context()); !errors.Is(err, errStore) {
			t.Fatalf("revoke err = %v", err)
		}
	})

	for _, name := range []domain.SecretName{domain.SecretDeviceToken, domain.SecretDeviceID} {
		t.Run("forget "+string(name), func(t *testing.T) {
			t.Parallel()

			store := brokenStore{SecretStore: porttest.NewSecrets(initial), failForget: map[domain.SecretName]bool{name: true}}

			p := open(store, &porttest.Transport{}, nowClock())
			if err := p.ForgetDevice(t.Context()); !errors.Is(err, errStore) {
				t.Fatalf("err = %v", err)
			}
		})
	}

	t.Run("user token read falls through to a buy", func(t *testing.T) {
		t.Parallel()
		body := freshToken(t, "bought")
		trip := &porttest.Transport{}
		trip.Enqueue(porttest.Reply{Body: []byte(body)})

		store := brokenStore{SecretStore: porttest.NewSecrets(initial), failSecret: map[domain.SecretName]bool{domain.SecretUserToken: true}}
		p := open(store, trip, nowClock())

		got, err := p.UserToken(t.Context())
		if err != nil || got.Expose() != body {
			t.Fatalf("token = %q err = %v", got, err)
		}
	})
	t.Run("device token read fails the buy", func(t *testing.T) {
		t.Parallel()

		store := brokenStore{SecretStore: porttest.NewSecrets(nil), failSecret: map[domain.SecretName]bool{domain.SecretDeviceToken: true}}

		p := open(store, &porttest.Transport{}, nowClock())
		if _, err := p.UserToken(t.Context()); !errors.Is(err, errStore) {
			t.Fatalf("err = %v", err)
		}
	})
}

// TestDeviceIDSourceFailure pins that RegisterDevice returns the error of a failing device id source and sends no request.
func TestDeviceIDSourceFailure(t *testing.T) {
	t.Parallel()

	broken := errors.New("no entropy")

	h := newHarness(t, nil, WithID(func() (string, error) { return "", broken }))
	if err := h.p.RegisterDevice(t.Context(), "abcdefgh"); !errors.Is(err, broken) {
		t.Fatalf("err = %v", err)
	}

	if len(h.trip.Calls()) != 0 {
		t.Fatal("a request went out without a device id")
	}
}

// TestPlanWithoutRegistration pins that Plan returns ErrNotRegistered and no plan when the device was never registered.
func TestPlanWithoutRegistration(t *testing.T) {
	t.Parallel()
	h := newHarness(t, nil)

	plan, err := h.p.Plan(t.Context())
	if plan != nil || !errors.Is(err, domain.ErrNotRegistered) {
		t.Fatalf("plan = %v err = %v", plan, err)
	}
}

// TestFailedUserTokenRemovalCannotRestoreOldAccount pins that when removing the stored user token fails, the old account is never
// served again: after ForgetDevice (with or without a device id failure) UserToken reports ErrNotRegistered, and after a new
// registration it returns the replacement token.
func TestFailedUserTokenRemovalCannotRestoreOldAccount(t *testing.T) {
	t.Parallel()

	for _, action := range []string{"forget", "forget with ID failure", "register"} {
		t.Run(action, func(t *testing.T) {
			t.Parallel()
			old := freshToken(t, "previous")
			store := brokenStore{
				SecretStore: porttest.NewSecrets(map[domain.SecretName]string{
					domain.SecretDeviceToken: "previous-device",
					domain.SecretUserToken:   old,
				}),
				failForget: map[domain.SecretName]bool{domain.SecretUserToken: true},
			}
			trip := &porttest.Transport{}
			p := open(store, trip, nowClock())

			got, err := p.UserToken(t.Context())
			if err != nil || got.Expose() != old {
				t.Fatalf("loading old user token: %v", err)
			}

			if action == "register" {
				replacement := freshToken(t, "replacement")
				trip.Enqueue(porttest.Reply{Body: []byte("new-device")}, porttest.Reply{Body: []byte(replacement)})
				must(t, p.RegisterDevice(t.Context(), "abcdefgh"))

				got, err = p.UserToken(t.Context())
				if err != nil || got.Expose() != replacement {
					t.Fatalf("registration did not replace the old user token: %v", err)
				}

				return
			}

			if action == "forget with ID failure" {
				store.failForget[domain.SecretDeviceID] = true

				if err := p.ForgetDevice(t.Context()); !errors.Is(err, errStore) {
					t.Fatalf("forget returned %v", err)
				}
			} else {
				must(t, p.ForgetDevice(t.Context()))
			}

			got, err = p.UserToken(t.Context())
			if got != "" || !errors.Is(err, domain.ErrNotRegistered) {
				t.Fatalf("user token survived device removal: %v", err)
			}
		})
	}
}

// TestStoreSnapshotCannotOutliveUserTokenReplacement pins that a user token read from the store before a replacement is not kept
// once the token was replaced and rejected in the meantime, so the final call buys a new token and does not return the stale one.
func TestStoreSnapshotCannotOutliveUserTokenReplacement(t *testing.T) {
	t.Parallel()
	prior := freshToken(t, "prior")
	next := freshToken(t, "next")
	final := freshToken(t, "final")
	store := porttest.NewSecrets(map[domain.SecretName]string{
		domain.SecretDeviceToken: "device",
		domain.SecretUserToken:   prior,
	})
	trip := &porttest.Transport{}
	trip.Enqueue(porttest.Reply{Body: []byte(next)}, porttest.Reply{Body: []byte(final)})

	var p *Provider

	read := false
	p = open(snapshotStore{store, func() {
		if read {
			return
		}

		read = true

		// Replace and reject the token while the outer read still holds prior.
		p.InvalidateUserToken(redacted.RedactedString(prior))
		mustUserToken(t, p, next)
		p.InvalidateUserToken(redacted.RedactedString(next))
	}}, trip, nowClock())

	mustUserToken(t, p, final)

	if !read {
		t.Fatal("user-token store read did not run the replacement hook")
	}
}
