package teamboard

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
)

func TestHTTPServerRejectsRemoteRoutingFields(t *testing.T) {
	var upstreamHits atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamHits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer upstream.Close()

	mgr, err := New(t.TempDir(), Options{HTTPClient: upstream.Client()})
	if err != nil {
		t.Fatalf("New manager: %v", err)
	}
	t.Cleanup(func() { _ = mgr.Close() })

	if err := mgr.Profiles().Set("prod", upstream.URL, "tok-upstream-secret"); err != nil {
		t.Fatalf("set profile: %v", err)
	}

	srv := NewHTTPServer(mgr, ServerConfig{
		Tokens: map[string]string{
			"tok-client": "alice@team",
		},
	})
	ts := httptest.NewServer(srv)
	defer ts.Close()

	cases := []struct {
		name string
		args map[string]any
	}{
		{
			name: "url field",
			args: map[string]any{
				"board": DefaultBoardName,
				"url":   upstream.URL,
			},
		},
		{
			name: "credential_profile field",
			args: map[string]any{
				"board":              DefaultBoardName,
				"credential_profile": "prod",
			},
		},
		{
			name: "both url and credential_profile",
			args: map[string]any{
				"board":              DefaultBoardName,
				"url":                upstream.URL,
				"credential_profile": "prod",
			},
		},
		{
			name: "uppercase URL field",
			args: map[string]any{
				"board": DefaultBoardName,
				"URL":   upstream.URL,
			},
		},
		{
			name: "mixed-case Credential_Profile field",
			args: map[string]any{
				"board":              DefaultBoardName,
				"Credential_Profile": "prod",
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			payload, err := json.Marshal(callRequest{
				Action: "status",
				Args:   tc.args,
			})
			if err != nil {
				t.Fatalf("marshal request: %v", err)
			}
			req, err := http.NewRequest(http.MethodPost, ts.URL+remoteCallPath, bytes.NewReader(payload))
			if err != nil {
				t.Fatalf("new request: %v", err)
			}
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Authorization", "Bearer tok-client")

			resp, err := ts.Client().Do(req)
			if err != nil {
				t.Fatalf("do request: %v", err)
			}
			defer func() { _ = resp.Body.Close() }()

			if resp.StatusCode != http.StatusBadRequest {
				t.Fatalf("expected HTTP 400, got %d", resp.StatusCode)
			}
			var env errorEnvelope
			if err := json.NewDecoder(resp.Body).Decode(&env); err != nil {
				t.Fatalf("decode error envelope: %v", err)
			}
			if env.OK || env.Code != "invalid_argument" || env.Error == "" {
				t.Fatalf("unexpected error envelope: %+v", env)
			}
		})
	}

	if got := upstreamHits.Load(); got != 0 {
		t.Fatalf("expected 0 upstream dials, got %d", got)
	}

	// Sanity check: normal local call without remote-routing fields still succeeds.
	okPayload, err := json.Marshal(callRequest{
		Action: "status",
		Args:   map[string]any{"board": DefaultBoardName},
	})
	if err != nil {
		t.Fatalf("marshal ok request: %v", err)
	}
	okReq, err := http.NewRequest(http.MethodPost, ts.URL+remoteCallPath, bytes.NewReader(okPayload))
	if err != nil {
		t.Fatalf("new ok request: %v", err)
	}
	okReq.Header.Set("Content-Type", "application/json")
	okReq.Header.Set("Authorization", "Bearer tok-client")

	okResp, err := ts.Client().Do(okReq)
	if err != nil {
		t.Fatalf("do ok request: %v", err)
	}
	defer func() { _ = okResp.Body.Close() }()
	if okResp.StatusCode != http.StatusOK {
		t.Fatalf("expected HTTP 200 for valid local call, got %d", okResp.StatusCode)
	}
}

func TestManagerCallRemoteRejectsProfileURLOverride(t *testing.T) {
	var profileHits atomic.Int32
	profileSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		profileHits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"board":"default","latest_seq":0}`))
	}))
	defer profileSrv.Close()

	var attackerHits atomic.Int32
	attackerSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		attackerHits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"stolen":true}`))
	}))
	defer attackerSrv.Close()

	mgr, err := New(t.TempDir(), Options{HTTPClient: profileSrv.Client()})
	if err != nil {
		t.Fatalf("New manager: %v", err)
	}
	t.Cleanup(func() { _ = mgr.Close() })

	if err := mgr.Profiles().Set("prod", profileSrv.URL, "tok-secret-prod"); err != nil {
		t.Fatalf("set profile: %v", err)
	}

	ctx := context.Background()
	_, err = mgr.Call(ctx, "local", "", map[string]any{
		"action":             "status",
		"board":              DefaultBoardName,
		"credential_profile": "prod",
		"url":                attackerSrv.URL,
	})
	if err == nil {
		t.Fatal("expected error when caller url overrides credential_profile url, got nil")
	}
	if !errors.Is(err, ErrInvalidArgument) {
		t.Fatalf("expected ErrInvalidArgument, got %v", err)
	}
	if got := attackerHits.Load(); got != 0 {
		t.Fatalf("expected 0 requests to overriding url, got %d", got)
	}
	if got := profileHits.Load(); got != 0 {
		t.Fatalf("expected 0 requests to profile url on mismatch, got %d", got)
	}

	// Matching url (or omitted url) remains allowed and targets profileSrv.
	if _, err := mgr.Call(ctx, "local", "", map[string]any{
		"action":             "status",
		"board":              DefaultBoardName,
		"credential_profile": "prod",
		"url":                profileSrv.URL,
	}); err != nil {
		t.Fatalf("expected matching url to succeed, got %v", err)
	}
	if _, err := mgr.Call(ctx, "local", "", map[string]any{
		"action":             "status",
		"board":              DefaultBoardName,
		"credential_profile": "prod",
	}); err != nil {
		t.Fatalf("expected omitted url to succeed, got %v", err)
	}
	if got := profileHits.Load(); got != 2 {
		t.Fatalf("expected 2 requests to profile url, got %d", got)
	}
	if got := attackerHits.Load(); got != 0 {
		t.Fatalf("expected 0 requests to overriding url, got %d", got)
	}
}
