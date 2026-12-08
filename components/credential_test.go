package components

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// tokenServer is a minimal OAuth2 client-credentials authorization server.
type tokenServer struct {
	*httptest.Server
	calls    atomic.Int32
	lastForm map[string]string
	lastAuth struct {
		user string
		pass string
		ok   bool
	}
}

func newTokenServer(t *testing.T, lifetime time.Duration) *tokenServer {
	t.Helper()
	ts := &tokenServer{}
	ts.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		form := map[string]string{}
		for key := range r.PostForm {
			form[key] = r.PostForm.Get(key)
		}
		ts.lastForm = form
		ts.lastAuth.user, ts.lastAuth.pass, ts.lastAuth.ok = r.BasicAuth()
		n := ts.calls.Add(1)

		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"access_token": "tok-" + string(rune('0'+n)),
			"token_type":   "bearer",
			"expires_in":   int(lifetime.Seconds()),
		})
	}))
	t.Cleanup(ts.Close)
	return ts
}

func TestOAuthCredential(t *testing.T) {
	t.Parallel()

	t.Run("when applied then the bearer token is set", func(t *testing.T) {
		t.Parallel()
		r := require.New(t)

		// given
		ts := newTokenServer(t, time.Hour)
		cred := &OAuthCredential{
			TokenURL:     ts.URL,
			ClientID:     "client-id",
			ClientSecret: "client-secret",
			Audience:     "https://api.cast.ai",
			Scopes:       []string{"cast_agent"},
		}
		header := http.Header{}

		// when
		err := cred.Apply(context.Background(), header)

		// then
		r.NoError(err)
		r.Equal("Bearer tok-1", header.Get("Authorization"))
		r.Equal("client_credentials", ts.lastForm["grant_type"])
		r.Equal("https://api.cast.ai", ts.lastForm["audience"])
		r.Equal("cast_agent", ts.lastForm["scope"])
		r.True(ts.lastAuth.ok)
		r.Equal("client-id", ts.lastAuth.user)
		r.Equal("client-secret", ts.lastAuth.pass)
	})

	t.Run("when applied twice then the token is cached", func(t *testing.T) {
		t.Parallel()
		r := require.New(t)

		// given
		ts := newTokenServer(t, time.Hour)
		cred := &OAuthCredential{TokenURL: ts.URL, ClientID: "id", ClientSecret: "secret"}

		// when
		first := http.Header{}
		r.NoError(cred.Apply(context.Background(), first))
		second := http.Header{}
		r.NoError(cred.Apply(context.Background(), second))

		// then
		r.Equal("Bearer tok-1", first.Get("Authorization"))
		r.Equal("Bearer tok-1", second.Get("Authorization"))
		r.Equal(int32(1), ts.calls.Load())
	})

	t.Run("when invalidated then a fresh token is fetched", func(t *testing.T) {
		t.Parallel()
		r := require.New(t)

		// given
		ts := newTokenServer(t, time.Hour)
		cred := &OAuthCredential{TokenURL: ts.URL, ClientID: "id", ClientSecret: "secret"}
		first := http.Header{}
		r.NoError(cred.Apply(context.Background(), first))

		// when
		cred.Invalidate()
		second := http.Header{}
		r.NoError(cred.Apply(context.Background(), second))

		// then
		r.Equal("Bearer tok-1", first.Get("Authorization"))
		r.Equal("Bearer tok-2", second.Get("Authorization"))
		r.Equal(int32(2), ts.calls.Load())
	})

	t.Run("when the token is close to expiry then it is refreshed", func(t *testing.T) {
		t.Parallel()
		r := require.New(t)

		// given — a token that expires inside the refresh margin.
		ts := newTokenServer(t, 5*time.Second)
		cred := &OAuthCredential{TokenURL: ts.URL, ClientID: "id", ClientSecret: "secret"}
		now := time.Now()
		cred.now = func() time.Time { return now }

		// when
		first := http.Header{}
		r.NoError(cred.Apply(context.Background(), first))
		now = now.Add(30 * time.Second)
		second := http.Header{}
		r.NoError(cred.Apply(context.Background(), second))

		// then
		r.Equal("Bearer tok-1", first.Get("Authorization"))
		r.Equal("Bearer tok-2", second.Get("Authorization"))
		r.Equal(int32(2), ts.calls.Load())
	})

	t.Run("when the token endpoint fails then the error surfaces", func(t *testing.T) {
		t.Parallel()
		r := require.New(t)

		// given
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"error":"invalid_client"}`))
		}))
		defer srv.Close()
		cred := &OAuthCredential{TokenURL: srv.URL, ClientID: "id", ClientSecret: "wrong"}

		// when
		err := cred.Apply(context.Background(), http.Header{})

		// then
		r.Error(err)
		r.Contains(err.Error(), "401")
	})
}

func TestClient_OAuthMode(t *testing.T) {
	t.Parallel()

	t.Run("when oauth mode is used then the bearer token is sent", func(t *testing.T) {
		t.Parallel()
		r := require.New(t)

		// given
		ts := newTokenServer(t, time.Hour)
		var gotAuth, gotAPIKey string
		api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			gotAuth = req.Header.Get("Authorization")
			gotAPIKey = req.Header.Get("X-API-Key")
			w.WriteHeader(http.StatusOK)
		}))
		defer api.Close()

		client, err := NewAPIClient(Config{
			APIBaseURL: api.URL,
			Credential: &OAuthCredential{
				TokenURL:     ts.URL,
				ClientID:     "client-id",
				ClientSecret: "client-secret",
			},
			ClusterID: "cluster-123",
			Component: "castai-agent",
			Version:   "v1",
		})
		r.NoError(err)

		// when
		err = client.IngestLogs(context.Background(), []Entry{{Level: "info", Message: "m", Time: time.Now()}})

		// then
		r.NoError(err)
		r.Equal("Bearer tok-1", gotAuth)
		r.Empty(gotAPIKey, "the static API key must not be sent in OAuth mode")
	})

	t.Run("when the server rejects the token then a fresh token is fetched and the request retried", func(t *testing.T) {
		t.Parallel()
		r := require.New(t)

		// given — the API rejects the first token, then accepts the second.
		ts := newTokenServer(t, time.Hour)
		var attempts atomic.Int32
		api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			attempts.Add(1)
			if req.Header.Get("Authorization") == "Bearer tok-1" {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			w.WriteHeader(http.StatusOK)
		}))
		defer api.Close()

		client, err := NewAPIClient(Config{
			APIBaseURL: api.URL,
			Credential: &OAuthCredential{
				TokenURL:     ts.URL,
				ClientID:     "client-id",
				ClientSecret: "client-secret",
			},
			ClusterID:  "cluster-123",
			Component:  "castai-agent",
			Version:    "v1",
			MaxRetries: 3,
		})
		r.NoError(err)

		// when
		err = client.IngestLogs(context.Background(), []Entry{{Level: "info", Message: "m", Time: time.Now()}})

		// then — the retry fetched a new token and succeeded.
		r.NoError(err)
		r.Equal(int32(2), attempts.Load())
		r.Equal(int32(2), ts.calls.Load())
	})

	t.Run("when the first request is rejected then a fresh token is fetched and the request retried", func(t *testing.T) {
		t.Parallel()
		r := require.New(t)

		// given — the API rejects the very first token.
		ts := newTokenServer(t, time.Hour)
		var attempts atomic.Int32
		api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			attempts.Add(1)
			if req.Header.Get("Authorization") == "Bearer tok-1" {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			w.WriteHeader(http.StatusOK)
		}))
		defer api.Close()

		client, err := NewAPIClient(Config{
			APIBaseURL: api.URL,
			Credential: &OAuthCredential{
				TokenURL:     ts.URL,
				ClientID:     "client-id",
				ClientSecret: "client-secret",
			},
			ClusterID:  "cluster-123",
			Component:  "castai-agent",
			Version:    "v1",
			MaxRetries: 3,
		})
		r.NoError(err)

		// when
		err = client.IngestLogs(context.Background(), []Entry{{Level: "info", Message: "m", Time: time.Now()}})

		// then
		r.NoError(err)
		r.Equal(int32(2), attempts.Load())
		r.Equal(int32(2), ts.calls.Load())
	})

	t.Run("when the static key is rejected then the request is not retried", func(t *testing.T) {
		t.Parallel()
		r := require.New(t)

		// given — a static key the server rejects.
		var attempts atomic.Int32
		api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			attempts.Add(1)
			w.WriteHeader(http.StatusUnauthorized)
		}))
		defer api.Close()

		client, err := NewAPIClient(Config{
			APIBaseURL: api.URL,
			APIKey:     "static-key",
			ClusterID:  "cluster-123",
			Component:  "castai-agent",
			Version:    "v1",
			MaxRetries: 3,
		})
		r.NoError(err)

		// when
		err = client.IngestLogs(context.Background(), []Entry{{Level: "info", Message: "m", Time: time.Now()}})

		// then — retrying with the same key would fail identically.
		r.Error(err)
		r.Equal(int32(1), attempts.Load())
	})

	t.Run("when no credential is configured then the client fails to build", func(t *testing.T) {
		t.Parallel()
		r := require.New(t)

		// given
		cfg := Config{APIBaseURL: "http://test", ClusterID: "cluster", Component: "comp", Version: "v1"}

		// when
		_, err := NewAPIClient(cfg)

		// then
		r.Error(err)
		r.Contains(err.Error(), "APIKey or Credential is required")
	})

	t.Run("when the api key is configured then the static mode is used", func(t *testing.T) {
		t.Parallel()
		r := require.New(t)

		// given
		var gotAPIKey string
		api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			gotAPIKey = req.Header.Get("X-API-Key")
			w.WriteHeader(http.StatusOK)
		}))
		defer api.Close()

		client, err := NewAPIClient(Config{
			APIBaseURL: api.URL,
			APIKey:     "static-key",
			ClusterID:  "cluster-123",
			Component:  "castai-agent",
			Version:    "v1",
		})
		r.NoError(err)

		// when
		err = client.IngestLogs(context.Background(), []Entry{{Level: "info", Message: "m", Time: time.Now()}})

		// then
		r.NoError(err)
		r.Equal("static-key", gotAPIKey)
	})
}
