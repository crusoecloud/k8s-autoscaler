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
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/oauth2"
	"k8s.io/autoscaler/cluster-autoscaler/cloudprovider"
	"k8s.io/component-base/metrics/testutil"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func respond(status int) *http.Response {
	return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader("body")), Header: http.Header{}}
}

func fallbackCount(source, status string) float64 {
	v, err := testutil.GetCounterMetricValue(authFallbackTotal.WithLabelValues(source, status))
	if err != nil {
		panic(err)
	}
	return v
}

func TestFallbackTransport(t *testing.T) {
	tokenRejected := func(status int) error {
		return &oauth2.RetrieveError{Response: &http.Response{StatusCode: status}}
	}

	tests := []struct {
		name         string
		primary      func(*http.Request) (*http.Response, error)
		wantFallback bool
		wantStatus   int
		wantErr      bool
		metric       [2]string // source, status label of the expected increment
	}{
		{name: "primary succeeds", primary: func(*http.Request) (*http.Response, error) { return respond(200), nil }, wantStatus: 200},
		{name: "API 401 falls back", primary: func(*http.Request) (*http.Response, error) { return respond(401), nil }, wantFallback: true, wantStatus: 200, metric: [2]string{"api", "401"}},
		{name: "API 403 falls back", primary: func(*http.Request) (*http.Response, error) { return respond(403), nil }, wantFallback: true, wantStatus: 200, metric: [2]string{"api", "403"}},
		{name: "API 404 does not fall back", primary: func(*http.Request) (*http.Response, error) { return respond(404), nil }, wantStatus: 404},
		{name: "API 500 does not fall back", primary: func(*http.Request) (*http.Response, error) { return respond(500), nil }, wantStatus: 500},
		{name: "API 503 does not fall back", primary: func(*http.Request) (*http.Response, error) { return respond(503), nil }, wantStatus: 503},
		{name: "network error does not fall back", primary: func(*http.Request) (*http.Response, error) { return nil, errors.New("connection refused") }, wantErr: true},
		{name: "token 401 falls back", primary: func(*http.Request) (*http.Response, error) { return nil, tokenRejected(401) }, wantFallback: true, wantStatus: 200, metric: [2]string{"token", "401"}},
		{name: "token 403 (proxy or WAF) does not fall back", primary: func(*http.Request) (*http.Response, error) { return nil, tokenRejected(403) }, wantErr: true},
		{name: "token 400 invalid_grant does not fall back", primary: func(*http.Request) (*http.Response, error) { return nil, tokenRejected(400) }, wantErr: true},
		{name: "token 503 (Hydra down) does not fall back", primary: func(*http.Request) (*http.Response, error) { return nil, tokenRejected(503) }, wantErr: true},
		{name: "token endpoint timeout does not fall back", primary: func(*http.Request) (*http.Response, error) { return nil, context.DeadlineExceeded }, wantErr: true},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var fallbackCalls int
			tr := &fallbackTransport{
				primary: roundTripFunc(tc.primary),
				fallback: roundTripFunc(func(*http.Request) (*http.Response, error) {
					fallbackCalls++
					return respond(200), nil
				}),
			}
			var before float64
			if tc.wantFallback {
				before = fallbackCount(tc.metric[0], tc.metric[1])
			}

			req := httptest.NewRequest(http.MethodGet, "https://api.example.com/v1alpha5/projects/p/instances", nil)
			resp, err := tr.RoundTrip(req)

			if tc.wantErr {
				require.Error(t, err)
				assert.Nil(t, resp)
			} else {
				require.NoError(t, err)
				assert.Equal(t, tc.wantStatus, resp.StatusCode)
			}
			if tc.wantFallback {
				assert.Equal(t, 1, fallbackCalls)
				assert.Equal(t, before+1, fallbackCount(tc.metric[0], tc.metric[1]))
			} else {
				assert.Equal(t, 0, fallbackCalls)
			}
		})
	}
}

func TestFallbackTransport_TokenRejectionBackoff(t *testing.T) {
	now := time.Unix(1000, 0)
	var primaryCalls, fallbackCalls int
	tr := &fallbackTransport{
		primary: roundTripFunc(func(*http.Request) (*http.Response, error) {
			primaryCalls++
			return nil, &oauth2.RetrieveError{Response: &http.Response{StatusCode: 401}}
		}),
		fallback: roundTripFunc(func(*http.Request) (*http.Response, error) {
			fallbackCalls++
			return respond(200), nil
		}),
		now: func() time.Time { return now },
	}
	call := func() {
		resp, err := tr.RoundTrip(httptest.NewRequest(http.MethodGet, "https://api.example.com/x", nil))
		require.NoError(t, err)
		assert.Equal(t, 200, resp.StatusCode)
	}
	before := fallbackCount("token", "401")

	call()
	assert.Equal(t, 1, primaryCalls)

	// Inside the window the token endpoint is not contacted, but each fallback is still counted.
	now = now.Add(tokenRejectionBackoff - time.Second)
	call()
	call()
	assert.Equal(t, 1, primaryCalls)
	assert.Equal(t, 3, fallbackCalls)
	assert.Equal(t, before+3, fallbackCount("token", "401"))

	// After the window the service account is tried again.
	now = now.Add(2 * time.Second)
	call()
	assert.Equal(t, 2, primaryCalls)
}

func TestFallbackTransport_APIRejectionIsNotBackedOff(t *testing.T) {
	var primaryCalls int
	tr := &fallbackTransport{
		primary: roundTripFunc(func(*http.Request) (*http.Response, error) {
			primaryCalls++
			return respond(403), nil
		}),
		fallback: roundTripFunc(func(*http.Request) (*http.Response, error) { return respond(200), nil }),
	}
	for range 3 {
		_, err := tr.RoundTrip(httptest.NewRequest(http.MethodGet, "https://api.example.com/x", nil))
		require.NoError(t, err)
	}
	assert.Equal(t, 3, primaryCalls, "a 403 may be specific to one endpoint, so the next call still tries the service account")
}

func TestAuthFallbackMetric_ExportedAtZero(t *testing.T) {
	for _, source := range []string{"api", "token"} {
		for _, status := range []string{"401", "403"} {
			_, err := testutil.GetCounterMetricValue(authFallbackTotal.WithLabelValues(source, status))
			require.NoError(t, err)
		}
	}
}

func TestFallbackTransport_ReplaysBody(t *testing.T) {
	var primaryBody, fallbackBody string
	tr := &fallbackTransport{
		primary: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			b, _ := io.ReadAll(r.Body)
			primaryBody = string(b)
			return respond(401), nil
		}),
		fallback: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			b, _ := io.ReadAll(r.Body)
			fallbackBody = string(b)
			return respond(200), nil
		}),
	}

	req := httptest.NewRequest(http.MethodPatch, "https://api.example.com/x", strings.NewReader(`{"desired":3}`))
	req.GetBody = func() (io.ReadCloser, error) { return io.NopCloser(strings.NewReader(`{"desired":3}`)), nil }
	resp, err := tr.RoundTrip(req)

	require.NoError(t, err)
	assert.Equal(t, 200, resp.StatusCode)
	assert.Equal(t, `{"desired":3}`, primaryBody)
	assert.Equal(t, `{"desired":3}`, fallbackBody)
}

func TestFallbackTransport_BodyNotReplayable(t *testing.T) {
	var fallbackCalls int
	tr := &fallbackTransport{
		primary: roundTripFunc(func(*http.Request) (*http.Response, error) { return respond(401), nil }),
		fallback: roundTripFunc(func(*http.Request) (*http.Response, error) {
			fallbackCalls++
			return respond(200), nil
		}),
	}

	req := httptest.NewRequest(http.MethodPost, "https://api.example.com/x", io.NopCloser(strings.NewReader("data")))
	req.GetBody = nil
	resp, err := tr.RoundTrip(req)

	require.NoError(t, err)
	assert.Equal(t, 401, resp.StatusCode, "the primary response is returned unchanged")
	assert.Equal(t, 0, fallbackCalls)
}

func TestFallbackTransport_BothRejected(t *testing.T) {
	tr := &fallbackTransport{
		primary:  roundTripFunc(func(*http.Request) (*http.Response, error) { return respond(401), nil }),
		fallback: roundTripFunc(func(*http.Request) (*http.Response, error) { return respond(403), nil }),
	}

	resp, err := tr.RoundTrip(httptest.NewRequest(http.MethodGet, "https://api.example.com/x", nil))

	require.NoError(t, err)
	assert.Equal(t, 403, resp.StatusCode, "the fallback response is final, with no further retry")
}

func TestNewAPIClientWithAuth_NoCredentials(t *testing.T) {
	_, err := newAPIClientWithAuth(context.Background(), "https://api", "", "", "ua", serviceAccountConfig{})
	require.Error(t, err)

	// A half-configured service account is not a credential.
	_, err = newAPIClientWithAuth(context.Background(), "https://api", "", "", "ua", serviceAccountConfig{ClientID: "id"})
	require.Error(t, err)
}

func TestNewAPIClientWithAuth_InsecureTokenURL(t *testing.T) {
	_, err := newAPIClientWithAuth(context.Background(), "https://api", "ak", "sk", "ua",
		serviceAccountConfig{ClientID: "id", ClientSecret: "secret", TokenURL: "http://hydra.example.com/oauth2/token", Audience: "aud"})
	require.Error(t, err)
}

// fakeCrusoe is a fake Crusoe API and a fake Hydra token endpoint. Its ctx
// trusts the token server's certificate, as the SDK reuses the context to fetch
// and refresh tokens.
type fakeCrusoe struct {
	api         *httptest.Server
	token       *httptest.Server
	ctx         context.Context
	apiAuth     chan string
	tokenStatus atomic.Int32
	tokenCalls  atomic.Int32
	apiStatusSA atomic.Int32 // status the API returns for the SA bearer token
}

func newFakeCrusoe(t *testing.T) *fakeCrusoe {
	f := &fakeCrusoe{apiAuth: make(chan string, 10)}
	f.tokenStatus.Store(200)
	f.apiStatusSA.Store(200)

	f.token = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.tokenCalls.Add(1)
		if s := int(f.tokenStatus.Load()); s != 200 {
			w.WriteHeader(s)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"access_token":"sa-jwt","token_type":"Bearer","expires_in":3600}`))
	}))
	f.api = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		authz := r.Header.Get("Authorization")
		f.apiAuth <- authz
		if authz == "Bearer sa-jwt" {
			w.WriteHeader(int(f.apiStatusSA.Load()))
			_, _ = w.Write([]byte(`{"items":[]}`))
			return
		}
		// An HMAC signed request, as built by AuthenticatingTransport.
		if strings.HasPrefix(authz, "Bearer 1.0:") {
			_, _ = w.Write([]byte(`{"items":[]}`))
			return
		}
		w.WriteHeader(http.StatusUnauthorized)
	}))
	f.ctx = context.WithValue(context.Background(), oauth2.HTTPClient, f.token.Client())
	t.Cleanup(func() { f.api.Close(); f.token.Close() })
	return f
}

func (f *fakeCrusoe) usedAuth(t *testing.T) []string {
	t.Helper()
	var got []string
	for {
		select {
		case a := <-f.apiAuth:
			got = append(got, a)
		default:
			return got
		}
	}
}

func TestNewAPIClientWithAuth_EndToEnd(t *testing.T) {
	const hmacSecret = "c2VjcmV0" // base64url, as signMessageV1_0 decodes it
	sa := func(f *fakeCrusoe) serviceAccountConfig {
		return serviceAccountConfig{ClientID: "id", ClientSecret: "secret", TokenURL: f.token.URL, Audience: "aud"}
	}

	t.Run("service account accepted", func(t *testing.T) {
		f := newFakeCrusoe(t)
		client, err := newAPIClientWithAuth(f.ctx, f.api.URL, "ak", hmacSecret, "ua", sa(f))
		require.NoError(t, err)

		_, _, err = client.VMsApi.GetVMTypes(context.Background(), "p")
		require.NoError(t, err)
		assert.Equal(t, []string{"Bearer sa-jwt"}, f.usedAuth(t))
	})

	t.Run("API rejects service account, falls back to HMAC", func(t *testing.T) {
		f := newFakeCrusoe(t)
		f.apiStatusSA.Store(403)
		before := fallbackCount("api", "403")
		client, err := newAPIClientWithAuth(f.ctx, f.api.URL, "ak", hmacSecret, "ua", sa(f))
		require.NoError(t, err)

		_, _, err = client.VMsApi.GetVMTypes(context.Background(), "p")
		require.NoError(t, err)
		used := f.usedAuth(t)
		require.Len(t, used, 2)
		assert.Equal(t, "Bearer sa-jwt", used[0])
		assert.True(t, strings.HasPrefix(used[1], "Bearer 1.0:ak:"), "second attempt is HMAC signed, got %q", used[1])
		assert.Equal(t, before+1, fallbackCount("api", "403"))
	})

	t.Run("token endpoint rejects client, falls back to HMAC", func(t *testing.T) {
		f := newFakeCrusoe(t)
		f.tokenStatus.Store(401)
		before := fallbackCount("token", "401")
		client, err := newAPIClientWithAuth(f.ctx, f.api.URL, "ak", hmacSecret, "ua", sa(f))
		require.NoError(t, err)

		_, _, err = client.VMsApi.GetVMTypes(context.Background(), "p")
		require.NoError(t, err)
		used := f.usedAuth(t)
		require.Len(t, used, 1)
		assert.True(t, strings.HasPrefix(used[0], "Bearer 1.0:ak:"))
		assert.Equal(t, before+1, fallbackCount("token", "401"))
	})

	t.Run("Hydra down does not fall back", func(t *testing.T) {
		f := newFakeCrusoe(t)
		f.tokenStatus.Store(503)
		client, err := newAPIClientWithAuth(f.ctx, f.api.URL, "ak", hmacSecret, "ua", sa(f))
		require.NoError(t, err)

		_, _, err = client.VMsApi.GetVMTypes(context.Background(), "p")
		require.Error(t, err)
		assert.Empty(t, f.usedAuth(t), "no request reached the API, in particular none signed with HMAC")
	})

	t.Run("service account only, no fallback", func(t *testing.T) {
		f := newFakeCrusoe(t)
		f.apiStatusSA.Store(401)
		client, err := newAPIClientWithAuth(f.ctx, f.api.URL, "", "", "ua", sa(f))
		require.NoError(t, err)

		_, _, err = client.VMsApi.GetVMTypes(context.Background(), "p")
		require.Error(t, err)
		assert.Equal(t, []string{"Bearer sa-jwt"}, f.usedAuth(t))
	})

	t.Run("HMAC only", func(t *testing.T) {
		f := newFakeCrusoe(t)
		client, err := newAPIClientWithAuth(f.ctx, f.api.URL, "ak", hmacSecret, "ua", serviceAccountConfig{})
		require.NoError(t, err)

		_, _, err = client.VMsApi.GetVMTypes(context.Background(), "p")
		require.NoError(t, err)
		used := f.usedAuth(t)
		require.Len(t, used, 1)
		assert.True(t, strings.HasPrefix(used[0], "Bearer 1.0:ak:"))
		assert.Equal(t, int32(0), f.tokenCalls.Load(), "the token endpoint is never contacted")
	})
}

// TestManager_EndToEnd_EnvConfig drives the manager the way the deployed
// autoscaler does: credentials come from the CRUSOE_* variables of
// crusoe-system/crusoe-secrets, and Refresh calls the API through the real
// client-go token flow.
func TestManager_EndToEnd_EnvConfig(t *testing.T) {
	setup := func(t *testing.T, f *fakeCrusoe, withHMAC bool) *crusoeManager {
		t.Setenv("CRUSOE_PROJECT_ID", "p")
		t.Setenv("CRUSOE_CLUSTER_ID", "c")
		t.Setenv("CRUSOE_API_ENDPOINT", f.api.URL)
		t.Setenv("CRUSOE_CLIENT_ID", "id")
		t.Setenv("CRUSOE_CLIENT_SECRET", "secret")
		t.Setenv("CRUSOE_TOKEN_URL", f.token.URL)
		t.Setenv("CRUSOE_AUDIENCE", "aud")
		if withHMAC {
			t.Setenv("CRUSOE_ACCESS_KEY", "ak-0123456789")
			t.Setenv("CRUSOE_SECRET_KEY", "c2VjcmV0")
		} else {
			t.Setenv("CRUSOE_ACCESS_KEY", "")
			t.Setenv("CRUSOE_SECRET_KEY", "")
		}
		mgr, err := newManagerWithContext(f.ctx, nil, cloudprovider.NodeGroupDiscoveryOptions{}, "ua")
		require.NoError(t, err)
		f.usedAuth(t) // drop the startup calls
		return mgr
	}

	t.Run("service account", func(t *testing.T) {
		f := newFakeCrusoe(t)
		require.NoError(t, setup(t, f, true).Refresh())
		assert.Equal(t, []string{"Bearer sa-jwt"}, f.usedAuth(t))
	})

	t.Run("service account only starts without HMAC keys", func(t *testing.T) {
		f := newFakeCrusoe(t)
		require.NoError(t, setup(t, f, false).Refresh())
		assert.Equal(t, []string{"Bearer sa-jwt"}, f.usedAuth(t))
	})

	t.Run("service account rejected mid-run, falls back and recovers", func(t *testing.T) {
		f := newFakeCrusoe(t)
		mgr := setup(t, f, true)
		before := fallbackCount("api", "403")

		f.apiStatusSA.Store(403)
		require.NoError(t, mgr.Refresh())
		used := f.usedAuth(t)
		require.Len(t, used, 2)
		assert.Equal(t, "Bearer sa-jwt", used[0])
		assert.True(t, strings.HasPrefix(used[1], "Bearer 1.0:ak-0123456789:"))
		assert.Equal(t, before+1, fallbackCount("api", "403"))

		f.apiStatusSA.Store(200)
		require.NoError(t, mgr.Refresh())
		assert.Equal(t, []string{"Bearer sa-jwt"}, f.usedAuth(t), "no fallback once the service account works again")
	})

	t.Run("Hydra outage fails the refresh and never uses HMAC", func(t *testing.T) {
		f := newFakeCrusoe(t)
		// Down before the first token fetch: the SDK caches a valid token for
		// its 1 hour life, so an outage after that is invisible to requests.
		f.tokenStatus.Store(503)
		mgr := setup(t, f, true)

		require.Error(t, mgr.Refresh())
		assert.Empty(t, f.usedAuth(t))
	})
}
