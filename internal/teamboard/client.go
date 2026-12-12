package teamboard

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/LazyGreed/gemini-harness/internal/netguard"
)

const (
	remoteCallPath         = "/v1/teamboard/call"
	remoteHealthPath       = "/healthz"
	defaultRemoteDialTime  = 10 * time.Second
	defaultRemoteHTTPTime  = 30 * time.Second
	maxRemoteResponseBytes = 4 << 20 // 4 MiB
)

var remoteBoardNetPolicy = netguard.Policy{
	AllowLoopback: true,
	AllowPrivate:  true,
	BlockedLoopbackPorts: map[uint16]bool{
		8765: true,
		8766: true,
	},
}

// ValidateBoardURL validates that rawURL is an HTTPS URL or a loopback HTTP URL
// (for local testing) and complies with netguard SSRF rules.
func ValidateBoardURL(ctx context.Context, rawURL string) (*url.URL, error) {
	trimmed := strings.TrimSpace(rawURL)
	if trimmed == "" {
		return nil, fmt.Errorf("%w: empty board URL", ErrInvalidArgument)
	}
	u, err := url.Parse(trimmed)
	if err != nil {
		return nil, fmt.Errorf("%w: parse board URL: %w", ErrInvalidArgument, err)
	}
	if u.User != nil {
		return nil, fmt.Errorf("%w: userinfo is not allowed in board URL", ErrInvalidArgument)
	}
	if u.Host == "" {
		return nil, fmt.Errorf("%w: board URL host is required", ErrInvalidArgument)
	}
	scheme := strings.ToLower(u.Scheme)
	switch scheme {
	case "https":
		if err := remoteBoardNetPolicy.ValidateURL(ctx, u); err != nil {
			return nil, fmt.Errorf("%w: %w", ErrInvalidArgument, err)
		}
		return u, nil
	case "http":
		if err := netguard.ValidateLoopbackURL(trimmed); err != nil {
			return nil, fmt.Errorf("%w: plain http is only allowed for loopback hosts: %w", ErrInvalidArgument, err)
		}
		if err := remoteBoardNetPolicy.ValidateURL(ctx, u); err != nil {
			return nil, fmt.Errorf("%w: %w", ErrInvalidArgument, err)
		}
		return u, nil
	default:
		return nil, fmt.Errorf("%w: unsupported board URL scheme %q (expected https or loopback http)", ErrInvalidArgument, u.Scheme)
	}
}

// RemoteClient invokes a standalone Team Board HTTP server with bearer token auth
// and end-to-end idempotency key forwarding.
type RemoteClient struct {
	baseURL    string
	token      string
	httpClient *http.Client
}

// NewRemoteClient constructs a validated RemoteClient targeting baseURL with a bearer token.
func NewRemoteClient(baseURL, token string, httpClient *http.Client) (*RemoteClient, error) {
	cleanURL := strings.TrimRight(strings.TrimSpace(baseURL), "/")
	if _, err := ValidateBoardURL(context.Background(), cleanURL); err != nil {
		return nil, err
	}
	cleanToken := strings.TrimSpace(token)
	if cleanToken == "" {
		return nil, fmt.Errorf("%w: bearer token is required", ErrUnauthorized)
	}
	var client *http.Client
	if httpClient == nil {
		client = remoteBoardNetPolicy.NewHTTPClient(defaultRemoteHTTPTime, defaultRemoteDialTime)
	} else {
		cloned := *httpClient
		client = &cloned
	}
	client.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		return http.ErrUseLastResponse
	}
	return &RemoteClient{
		baseURL:    cleanURL,
		token:      cleanToken,
		httpClient: client,
	}, nil
}

type callRequest struct {
	Action         string         `json:"action"`
	Args           map[string]any `json:"args,omitempty"`
	IdempotencyKey string         `json:"idempotency_key,omitempty"`
}

type errorEnvelope struct {
	OK    bool   `json:"ok"`
	Error string `json:"error"`
	Code  string `json:"code,omitempty"`
}

// Call executes a remote Team Board action, forwarding idempotencyKey and respecting ctx cancellation.
func (c *RemoteClient) Call(ctx context.Context, action string, idempotencyKey string, args map[string]any) (any, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	endpoint := c.baseURL + remoteCallPath
	if _, err := ValidateBoardURL(ctx, endpoint); err != nil {
		return nil, err
	}
	reqBody := callRequest{
		Action:         action,
		Args:           args,
		IdempotencyKey: idempotencyKey,
	}
	payload, err := json.Marshal(reqBody)
	if err != nil {
		return nil, fmt.Errorf("marshal remote teamboard request: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(payload))
	if err != nil {
		return nil, fmt.Errorf("build remote teamboard request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+c.token)

	resp, err := c.httpClient.Do(req)
	if err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return nil, err
		}
		return nil, fmt.Errorf("remote teamboard request failed: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	bodyBytes, err := io.ReadAll(io.LimitReader(resp.Body, maxRemoteResponseBytes))
	if err != nil {
		return nil, fmt.Errorf("read remote teamboard response: %w", err)
	}

	if resp.StatusCode >= 300 && resp.StatusCode < 400 {
		return nil, fmt.Errorf("remote teamboard HTTP %d: redirects are not allowed", resp.StatusCode)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, decodeRemoteError(resp.StatusCode, bodyBytes)
	}

	var result any
	if err := json.Unmarshal(bodyBytes, &result); err != nil {
		return nil, fmt.Errorf("decode remote teamboard response: %w", err)
	}
	return result, nil
}

// Health checks the remote server's /healthz endpoint.
func (c *RemoteClient) Health(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	endpoint := c.baseURL + remoteHealthPath
	if _, err := ValidateBoardURL(ctx, endpoint); err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return fmt.Errorf("build remote health request: %w", err)
	}
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("remote health request failed: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	if resp.StatusCode >= 300 && resp.StatusCode < 400 {
		return fmt.Errorf("remote teamboard health status %d: redirects are not allowed", resp.StatusCode)
	}
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("remote teamboard health status %d", resp.StatusCode)
	}
	return nil
}

func decodeRemoteError(status int, body []byte) error {
	var env errorEnvelope
	msg := strings.TrimSpace(string(body))
	if err := json.Unmarshal(body, &env); err == nil && env.Error != "" {
		msg = env.Error
	}
	if msg == "" {
		msg = http.StatusText(status)
	}
	switch status {
	case http.StatusUnauthorized:
		return fmt.Errorf("%w: %s", ErrUnauthorized, msg)
	case http.StatusForbidden:
		if env.Code == "revoked" || strings.Contains(strings.ToLower(msg), "revoked") {
			return fmt.Errorf("%w: %s", ErrRevoked, msg)
		}
		return fmt.Errorf("%w: %s", ErrForbidden, msg)
	case http.StatusNotFound:
		return fmt.Errorf("%w: %s", ErrNotFound, msg)
	case http.StatusBadRequest:
		return fmt.Errorf("%w: %s", ErrInvalidArgument, msg)
	default:
		return fmt.Errorf("remote teamboard HTTP %d: %s", status, msg)
	}
}
