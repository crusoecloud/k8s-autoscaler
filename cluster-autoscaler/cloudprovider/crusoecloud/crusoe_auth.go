/*
Copyright 2024 The Kubernetes Authors.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package crusoecloud

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"sync/atomic"
	"time"

	"github.com/crusoecloud/client-go/auth"
	crusoeapi "github.com/crusoecloud/client-go/swagger/v1alpha5"
	"golang.org/x/oauth2"

	k8smetrics "k8s.io/component-base/metrics"
	"k8s.io/component-base/metrics/legacyregistry"
	"k8s.io/klog/v2"
)

const (
	// Where a service account rejection came from: the Crusoe API itself, or
	// the token endpoint while exchanging the client credentials.
	rejectionSourceAPI   = "api"
	rejectionSourceToken = "token"
)

// authFallbackTotal counts requests that were retried with the HMAC keys
// because the service account was rejected. Once it stays at zero across the
// fleet, the HMAC keys can be removed.
var authFallbackTotal = k8smetrics.NewCounterVec(
	&k8smetrics.CounterOpts{
		Namespace:      "cluster_autoscaler",
		Subsystem:      "crusoe",
		Name:           "auth_fallback_total",
		Help:           "Number of Crusoe API requests retried with HMAC keys after the service account was rejected.",
		StabilityLevel: k8smetrics.ALPHA,
	}, []string{"source", "status"},
)

func init() {
	legacyregistry.MustRegister(authFallbackTotal)
	// Export every series at zero, so "no fallbacks" is distinguishable from a
	// missing scrape.
	for _, source := range []string{rejectionSourceAPI, rejectionSourceToken} {
		for _, status := range []int{http.StatusUnauthorized, http.StatusForbidden} {
			authFallbackTotal.WithLabelValues(source, strconv.Itoa(status))
		}
	}
}

// tokenRejectionBackoff is how long the service account is skipped after the
// token endpoint rejects it. The SDK does not cache token failures, so without
// this every API call would send a failing request to the token endpoint.
const tokenRejectionBackoff = time.Minute

// serviceAccountConfig holds the OAuth2 client credentials of a Crusoe service
// account.
type serviceAccountConfig struct {
	ClientID     string
	ClientSecret string
	// TokenURL and Audience may be empty. client-go then defaults each to
	// production, so set both or neither.
	TokenURL string
	Audience string
}

func (c serviceAccountConfig) configured() bool {
	return c.ClientID != "" && c.ClientSecret != ""
}

func (c serviceAccountConfig) partial() bool {
	return (c.ClientID != "") != (c.ClientSecret != "")
}

// newServiceAccountHTTPClient returns an HTTP client that authenticates as the
// service account. ctx must outlive every request: the client reuses it to
// refresh the 1 hour JWT, so a request-scoped context would break refresh.
func newServiceAccountHTTPClient(ctx context.Context, sa serviceAccountConfig) (*http.Client, error) {
	cfg, err := auth.NewClientSecretConfig(ctx, sa.ClientID, sa.ClientSecret, sa.TokenURL, sa.Audience)
	if err != nil {
		return nil, fmt.Errorf("building service account client: %w", err)
	}
	return cfg.HTTPClient, nil
}

// newHMACHTTPClient returns an HTTP client that signs each request with the
// HMAC access key pair.
func newHMACHTTPClient(accessKey, secretKey string) *http.Client {
	return &http.Client{Transport: NewAuthenticatingTransport(http.DefaultTransport, accessKey, secretKey)}
}

// newAPIClientWithAuth builds the Crusoe API client for the credentials that
// are configured:
//   - service account and HMAC keys: service account first, HMAC on rejection
//   - service account only: no fallback
//   - HMAC keys only: the legacy behaviour
//
// ctx must be long-lived, see newServiceAccountHTTPClient.
func newAPIClientWithAuth(ctx context.Context, host, accessKey, secretKey, userAgent string, sa serviceAccountConfig) (*crusoeapi.APIClient, error) {
	hasHMAC := accessKey != "" && secretKey != ""

	if sa.partial() {
		klog.Warning("Ignoring service account credentials: CRUSOE_CLIENT_ID and CRUSOE_CLIENT_SECRET must both be set")
	}

	if sa.configured() && (sa.TokenURL == "") != (sa.Audience == "") {
		klog.Warning("Only one of CRUSOE_TOKEN_URL and CRUSOE_AUDIENCE is set: the other defaults to production, which is rarely intended")
	}

	if !sa.configured() {
		if !hasHMAC {
			return nil, errors.New("no Crusoe credentials configured: set CRUSOE_CLIENT_ID and CRUSOE_CLIENT_SECRET, or CRUSOE_ACCESS_KEY and CRUSOE_SECRET_KEY")
		}
		klog.Info("Authenticating to the Crusoe API with HMAC keys")
		return newAPIClientFromHTTPClient(host, userAgent, newHMACHTTPClient(accessKey, secretKey)), nil
	}

	saClient, err := newServiceAccountHTTPClient(ctx, sa)
	if err != nil {
		return nil, err
	}
	if !hasHMAC {
		klog.Info("Authenticating to the Crusoe API with a service account")
		return newAPIClientFromHTTPClient(host, userAgent, saClient), nil
	}

	klog.Info("Authenticating to the Crusoe API with a service account, falling back to HMAC keys if it is rejected")
	httpClient := &http.Client{Transport: &fallbackTransport{
		primary:  saClient.Transport,
		fallback: newHMACHTTPClient(accessKey, secretKey).Transport,
	}}
	return newAPIClientFromHTTPClient(host, userAgent, httpClient), nil
}

func newAPIClientFromHTTPClient(host, userAgent string, httpClient *http.Client) *crusoeapi.APIClient {
	cfg := crusoeapi.NewConfiguration()
	cfg.UserAgent = userAgent
	cfg.BasePath = host
	cfg.HTTPClient = httpClient
	return crusoeapi.NewAPIClient(cfg)
}

// fallbackTransport sends each request with the primary transport, and
// retries it once with the fallback transport only if the primary credentials
// were rejected: a 401 or 403 from the API, or a 401 from the token endpoint.
// Network errors, timeouts and 5xx responses, including from the token
// endpoint, are returned as they are: an outage must not quietly move the
// fleet back to the HMAC keys.
//
// A 403 from the API can also mean the service account lacks one permission.
// The HMAC keys then succeed where the service account should have, so watch
// the status label of the fallback metric.
type fallbackTransport struct {
	primary  http.RoundTripper
	fallback http.RoundTripper

	// skipPrimaryUntil is a Unix nano deadline. While it is in the future, the
	// primary is not tried because the token endpoint rejected it recently.
	skipPrimaryUntil atomic.Int64
	// now is time.Now, replaced in tests.
	now func() time.Time
}

func (t *fallbackTransport) clock() time.Time {
	if t.now != nil {
		return t.now()
	}
	return time.Now()
}

func (t *fallbackTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if until := t.skipPrimaryUntil.Load(); until != 0 && t.clock().UnixNano() < until {
		authFallbackTotal.WithLabelValues(rejectionSourceToken, strconv.Itoa(http.StatusUnauthorized)).Inc()
		return t.fallback.RoundTrip(req)
	}

	// The primary consumes the body, so take a replay copy first.
	retry, replayable := replayRequest(req)

	resp, err := t.primary.RoundTrip(req)
	source, status, rejected := authRejection(resp, err)
	if !rejected {
		return resp, err
	}

	if !replayable {
		klog.Warningf("Crusoe service account rejected (%s, status %d) for %s %s, but the request body cannot be replayed: not falling back",
			source, status, req.Method, req.URL.Path)
		return resp, err
	}

	klog.Warningf("Crusoe service account rejected (%s, status %d) for %s %s: falling back to HMAC keys",
		source, status, req.Method, req.URL.Path)
	authFallbackTotal.WithLabelValues(source, strconv.Itoa(status)).Inc()
	if source == rejectionSourceToken {
		t.skipPrimaryUntil.Store(t.clock().Add(tokenRejectionBackoff).UnixNano())
		klog.Warningf("Skipping the Crusoe service account for %s", tokenRejectionBackoff)
	}

	if resp != nil {
		// Drain so the connection can be reused.
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxDrainBytes))
		resp.Body.Close()
	}
	return t.fallback.RoundTrip(retry)
}

// maxDrainBytes bounds how much of a rejected response is read before closing.
const maxDrainBytes = 4 << 10

// replayRequest returns a copy of req with a fresh body, to send if the first
// attempt is rejected. It reports false when the body cannot be replayed.
func replayRequest(req *http.Request) (*http.Request, bool) {
	retry := req.Clone(req.Context())
	if req.Body == nil || req.Body == http.NoBody {
		return retry, true
	}
	if req.GetBody == nil {
		return nil, false
	}
	body, err := req.GetBody()
	if err != nil {
		return nil, false
	}
	retry.Body = body
	return retry, true
}

// authRejection reports whether the primary credentials were rejected, as
// opposed to the request failing for any other reason.
func authRejection(resp *http.Response, err error) (source string, status int, rejected bool) {
	if err != nil {
		var retrieveErr *oauth2.RetrieveError
		// Only a 401 (Hydra's invalid_client): a 403 here is more likely a proxy
		// or WAF in front of the token endpoint than a bad credential.
		if errors.As(err, &retrieveErr) && retrieveErr.Response != nil && retrieveErr.Response.StatusCode == http.StatusUnauthorized {
			return rejectionSourceToken, retrieveErr.Response.StatusCode, true
		}
		return "", 0, false
	}
	if resp != nil && isAuthStatus(resp.StatusCode) {
		return rejectionSourceAPI, resp.StatusCode, true
	}
	return "", 0, false
}

func isAuthStatus(status int) bool {
	return status == http.StatusUnauthorized || status == http.StatusForbidden
}
