package components

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"time"
)

type LogLevel string

const (
	LogLevelDebug   LogLevel = "LOG_LEVEL_DEBUG"
	LogLevelInfo    LogLevel = "LOG_LEVEL_INFO"
	LogLevelWarning LogLevel = "LOG_LEVEL_WARNING"
	LogLevelError   LogLevel = "LOG_LEVEL_ERROR"
	LogLevelUnknown LogLevel = "LOG_LEVEL_UNKNOWN"
)

type IngestLogsRequest struct {
	Version string  `json:"version"`
	Entries []Entry `json:"entries"`
}

type Entry struct {
	Level   string            `json:"level"`
	Message string            `json:"message"`
	Time    time.Time         `json:"time"`
	Fields  map[string]string `json:"fields"`
}

const (
	headerAPIKey = "X-API-Key" // #nosec G101
)

type APIClient interface {
	IngestLogs(ctx context.Context, entries []Entry) error
}

type Config struct {
	APIBaseURL string
	// APIKey is the long-lived API key sent in the X-API-Key header.
	//
	// It is optional: when Credential is set, that credential is used instead
	// and APIKey is ignored. It stays required for callers that configure only
	// an API key (the historical mode).
	APIKey    string
	ClusterID string
	Component string
	Version   string
	TLSCert   string
	// Credential authenticates the requests. When nil, the client falls back
	// to APIKey (static mode).
	Credential          Credential
	MaxRetries          int // Number of retries on failure (-1 = no retries)
	MaxRetryBackoffWait time.Duration
}

var _ APIClient = (*APIClientImpl)(nil)

type APIClientImpl struct {
	httpClient *http.Client
	cfg        Config
	// credential is the resolved credential; never nil after NewAPIClient.
	credential Credential
}

func NewAPIClient(cfg Config) (*APIClientImpl, error) {
	if err := validateConfig(cfg); err != nil {
		return nil, err
	}
	if cfg.MaxRetries == 0 {
		cfg.MaxRetries = 3
	}
	if cfg.MaxRetryBackoffWait == 0 {
		cfg.MaxRetryBackoffWait = 5 * time.Second
	}

	credential := cfg.Credential
	if credential == nil {
		credential = StaticCredential{APIKey: cfg.APIKey}
	}

	httpClient, err := createHTTPClient(cfg.TLSCert)
	if err != nil {
		return nil, err
	}
	return &APIClientImpl{
		cfg:        cfg,
		httpClient: httpClient,
		credential: credential,
	}, nil
}

func validateConfig(cfg Config) error {
	if cfg.APIBaseURL == "" {
		return errors.New("field APIBaseURL is required")
	}
	// A credential is required, but it can be supplied either as an API key
	// or as an explicit credential (e.g. OAuth).
	if cfg.APIKey == "" && cfg.Credential == nil {
		return errors.New("field APIKey or Credential is required")
	}
	if cfg.ClusterID == "" {
		return errors.New("field ClusterID is required")
	}
	if cfg.Component == "" {
		return errors.New("field Component is required")
	}
	if cfg.Version == "" {
		return errors.New("field Version is required")
	}
	return nil
}

func (a *APIClientImpl) IngestLogs(ctx context.Context, entries []Entry) error {
	payload := &IngestLogsRequest{
		Version: a.cfg.Version,
		Entries: entries,
	}

	jsonBytes, err := json.Marshal(payload)
	if err != nil {
		return fmt.Errorf("marshaling ingest logs request: %w", err)
	}

	maxRetries := a.cfg.MaxRetries
	backoff := 100 * time.Millisecond
	var lastErr error
	if maxRetries < 0 {
		maxRetries = 0
	}
	for attempt := 0; attempt <= maxRetries; attempt++ {
		if attempt > 0 {
			waitTime := backoff * time.Duration(1<<attempt-1)
			if waitTime > a.cfg.MaxRetryBackoffWait {
				waitTime = a.cfg.MaxRetryBackoffWait
			}
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(waitTime):
			}
		}

		err := a.doIngestRequest(ctx, jsonBytes)
		if err == nil {
			return nil
		}
		lastErr = err

		// A 401 means the credential was rejected. In OAuth mode the cached
		// token may simply be stale (the credential was rotated while the
		// token was still inside its lifetime), so drop it and retry with a
		// fresh one.
		//
		// This path retries on the attempt budget alone, not on the 5xx rule
		// below: a 401 is exactly the case where a fresh token can help.
		// A static credential is never retried this way — Invalidate reports
		// false, because the same key would be rejected again.
		if a.invalidateOnUnauthorized(err) && a.credential.Invalidate() {
			if attempt >= maxRetries {
				return err
			}
			continue
		}

		if !a.shouldRetry(err, attempt, maxRetries) {
			return err
		}
	}
	return fmt.Errorf("ingest logs failed after %d retries: %w", maxRetries, lastErr)
}

// invalidateOnUnauthorized reports whether the error is a 401 that should
// invalidate the cached credential.
func (a *APIClientImpl) invalidateOnUnauthorized(err error) bool {
	var httpErr *httpError
	if !errors.As(err, &httpErr) {
		return false
	}
	return httpErr.statusCode == http.StatusUnauthorized
}

func (a *APIClientImpl) shouldRetry(err error, attempt, maxRetries int) bool {
	if attempt >= maxRetries {
		return false
	}
	var httpErr *httpError
	if errors.As(err, &httpErr) {
		return httpErr.statusCode >= 500
	}
	return true
}

type httpError struct {
	statusCode int
	message    string
}

func (e *httpError) Error() string {
	return e.message
}

func (a *APIClientImpl) doIngestRequest(ctx context.Context, jsonBytes []byte) error {
	var compressedBuf bytes.Buffer
	gzipWriter := gzip.NewWriter(&compressedBuf)
	if _, err := gzipWriter.Write(jsonBytes); err != nil {
		_ = gzipWriter.Close()
		return err
	}
	if err := gzipWriter.Close(); err != nil {
		return err
	}

	endpoint := fmt.Sprintf("%s/v1/clusters/%s/components/%s/logs", a.cfg.APIBaseURL, a.cfg.ClusterID, a.cfg.Component)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, &compressedBuf)
	if err != nil {
		return err
	}

	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Content-Encoding", "gzip")

	// Attach the credential. In OAuth mode this resolves the current access
	// token, fetching or refreshing it as needed.
	if err := a.credential.Apply(ctx, req.Header); err != nil {
		return fmt.Errorf("applying credential: %w", err)
	}

	resp, err := a.httpClient.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		respMsg, _ := io.ReadAll(resp.Body)
		return &httpError{
			statusCode: resp.StatusCode,
			message:    fmt.Sprintf("ingest logs failed: expected status %d, got %d: %v", http.StatusOK, resp.StatusCode, string(respMsg)),
		}
	}
	return nil
}

func createHTTPClient(tlsCert string) (*http.Client, error) {
	tlsConfig, err := createTLSConfig(tlsCert)
	if err != nil {
		return nil, err
	}
	return &http.Client{
		Timeout: 10 * time.Second,
		Transport: &http.Transport{
			Proxy: http.ProxyFromEnvironment,
			DialContext: (&net.Dialer{
				Timeout: 15 * time.Second,
			}).DialContext,
			ForceAttemptHTTP2:     true,
			MaxIdleConns:          100,
			IdleConnTimeout:       90 * time.Second,
			TLSHandshakeTimeout:   5 * time.Second,
			ExpectContinueTimeout: 1 * time.Second,
			TLSClientConfig:       tlsConfig,
		},
	}, nil
}

func createTLSConfig(tlsCert string) (*tls.Config, error) {
	if tlsCert == "" {
		return nil, nil
	}
	certPool := x509.NewCertPool()
	if !certPool.AppendCertsFromPEM([]byte(tlsCert)) {
		return nil, fmt.Errorf("failed to add root certificate to CA pool")
	}

	return &tls.Config{
		MinVersion: tls.VersionTLS12,
		RootCAs:    certPool,
	}, nil
}
