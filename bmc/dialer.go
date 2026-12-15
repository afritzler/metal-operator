// SPDX-FileCopyrightText: 2024 SAP SE or an SAP affiliate company and IronCore contributors
// SPDX-License-Identifier: Apache-2.0

package bmc

import (
	"context"
	"fmt"
	"net/http"
	"sync"
	"sync/atomic"

	"github.com/stmcginnis/gofish"
)

// Dialer creates BMC connections.
type Dialer interface {
	Dial(ctx context.Context, o Options) (BMC, error)
}

// DirectDialer creates a fresh basic-auth BMC connection on every Dial call.
type DirectDialer struct{}

func (DirectDialer) Dial(ctx context.Context, o Options) (BMC, error) {
	return NewRedfishBMCClient(ctx, o)
}

// SessionDialer dials using a shared SessionCache, reusing tokens across calls.
// On 401/403 it invalidates the cached session and retries once.
type SessionDialer struct {
	cache *SessionCache
}

func NewSessionDialer(cache *SessionCache) *SessionDialer {
	return &SessionDialer{cache: cache}
}

type redfishClientHolder interface {
	Client() *gofish.APIClient
}

func (p *SessionDialer) Dial(ctx context.Context, o Options) (BMC, error) {
	o.SessionCache = p.cache

	bmcClient, err := NewRedfishBMCClient(ctx, o)
	if err != nil {
		if IsSessionExpiredError(err) {
			p.cache.Invalidate(SessionCacheKey{Endpoint: o.Endpoint, Username: o.Username})
			bmcClient, err = NewRedfishBMCClient(ctx, o)
		}
		if err != nil {
			return nil, err
		}
	}

	if holder, ok := bmcClient.(redfishClientHolder); ok {
		httpClient := holder.Client().HTTPClient
		base := httpClient.Transport
		if base == nil {
			base = http.DefaultTransport
		}
		httpClient.Transport = &retryRoundTripper{
			base:  base,
			cache: p.cache,
			key:   SessionCacheKey{Endpoint: o.Endpoint, Username: o.Username},
			opts:  o,
		}
	}

	return bmcClient, nil
}

// retryRoundTripper recovers from BMC-side session eviction (e.g. BMC restart)
// without surfacing a 401/403 to the caller. After a successful token refresh
// it also injects the new token into every subsequent request, since the gofish
// client still carries the stale token in its internal auth state.
type retryRoundTripper struct {
	base        http.RoundTripper
	cache       *SessionCache
	key         SessionCacheKey
	opts        Options
	retried     atomic.Bool
	refreshedMu sync.RWMutex
	refreshed   string // non-empty after a successful token refresh
}

func (r *retryRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	// If we already refreshed the session token, inject it into every request so
	// the gofish client's stale cached token is not used for subsequent calls.
	r.refreshedMu.RLock()
	newToken := r.refreshed
	r.refreshedMu.RUnlock()
	if newToken != "" {
		req = req.Clone(req.Context())
		req.Header.Set("X-Auth-Token", newToken)
	}

	resp, err := r.base.RoundTrip(req)
	if err != nil {
		return resp, err
	}
	if resp.StatusCode != http.StatusUnauthorized && resp.StatusCode != http.StatusForbidden {
		return resp, nil
	}
	if !r.retried.CompareAndSwap(false, true) {
		return resp, nil
	}
	_ = resp.Body.Close()

	r.cache.Invalidate(r.key)
	session, sessionErr := r.cache.GetOrCreate(req.Context(), r.opts)
	if sessionErr != nil {
		return nil, sessionErr
	}

	r.refreshedMu.Lock()
	r.refreshed = session.Token
	r.refreshedMu.Unlock()

	retryReq := req.Clone(req.Context())
	retryReq.Header.Set("X-Auth-Token", session.Token)
	if req.Body != nil && req.Body != http.NoBody {
		if req.GetBody == nil {
			return nil, fmt.Errorf("cannot retry request with non-rewindable body")
		}
		freshBody, bodyErr := req.GetBody()
		if bodyErr != nil {
			return nil, fmt.Errorf("getting fresh request body for retry: %w", bodyErr)
		}
		retryReq.Body = freshBody
	}
	return r.base.RoundTrip(retryReq)
}
