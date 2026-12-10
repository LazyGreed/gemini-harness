package continuation_test

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/LazyGreed/gemini-harness/internal/continuation"
)

func TestStoreCreateGetConsumeAndAuthorization(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "bundles")
	baseTime := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	store, err := continuation.NewStore(dir, continuation.WithClock(func() time.Time { return baseTime }))
	if err != nil {
		t.Fatalf("NewStore failed: %v", err)
	}

	created, err := store.Create(continuation.ContinuationBundle{
		SourceAccount: "alice@example.com",
		TargetAccount: "bob@example.com",
		ProjectID:     "gemini-harness",
		Branch:        "feat/neon",
		CommitSHA:     "abc1234",
		Summary:       "Implemented native runtime and multi-machine routing.",
		OpenTasks:     []string{"wire CLI flags", "run integration suite"},
		ArtifactIDs:   []string{"art-plan", "art-audit"},
		ReceiptIDs:    []string{"rcpt-1", "rcpt-2"},
		NextActions:   []string{"verify tests on build-box"},
	})
	if err != nil {
		t.Fatalf("Create failed: %v", err)
	}
	if created.ID == "" || created.Digest == "" {
		t.Fatalf("expected generated ID and SHA-256 Digest, got %+v", created)
	}
	if created.Status != continuation.StatusActive {
		t.Fatalf("expected StatusActive, got %q", created.Status)
	}
	if err := store.VerifyDigest(created); err != nil {
		t.Fatalf("VerifyDigest failed: %v", err)
	}

	// Reopen store to confirm atomic persistence.
	reopened, err := continuation.NewStore(dir, continuation.WithClock(func() time.Time { return baseTime }))
	if err != nil {
		t.Fatalf("reopen NewStore failed: %v", err)
	}
	fetched, err := reopened.Get(created.ID)
	if err != nil {
		t.Fatalf("Get failed: %v", err)
	}
	if fetched.Digest != created.Digest || fetched.ProjectID != "gemini-harness" {
		t.Fatalf("unexpected fetched bundle: %+v", fetched)
	}

	// Unauthorized accounts (even source account) cannot consume the bundle.
	for _, unauthorized := range []continuation.AccountID{"mallory@example.com", "alice@example.com"} {
		if _, err := reopened.Consume(created.ID, unauthorized); !errors.Is(err, continuation.ErrUnauthorizedAccount) {
			t.Fatalf("Consume(%q): expected ErrUnauthorizedAccount, got %v", unauthorized, err)
		}
	}

	// Authorized target account consumes the bundle once.
	consumed, err := reopened.Claim(created.ID, "bob@example.com")
	if err != nil {
		t.Fatalf("Claim by authorized target failed: %v", err)
	}
	if consumed.Status != continuation.StatusConsumed || consumed.ConsumedBy != "bob@example.com" || consumed.ConsumedAt == nil {
		t.Fatalf("unexpected consumed bundle: %+v", consumed)
	}

	// Second consume is rejected.
	if _, err := reopened.Consume(created.ID, "bob@example.com"); !errors.Is(err, continuation.ErrAlreadyConsumed) {
		t.Fatalf("expected ErrAlreadyConsumed, got %v", err)
	}
}

func TestStoreRejectsRawConversationTranscripts(t *testing.T) {
	store, err := continuation.NewStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		name   string
		bundle continuation.ContinuationBundle
	}{
		{
			name: "multi-turn role transcript in summary",
			bundle: continuation.ContinuationBundle{
				SourceAccount: "a@example.com",
				TargetAccount: "b@example.com",
				ProjectID:     "proj",
				Summary:       "User: please fix the bug\nAssistant: sure, looking now",
			},
		},
		{
			name: "serialized JSON messages payload",
			bundle: continuation.ContinuationBundle{
				SourceAccount: "a@example.com",
				TargetAccount: "b@example.com",
				ProjectID:     "proj",
				Summary:       `{"messages":[{"role":"user","content":"hello"}]}`,
			},
		},
		{
			name: "transcript tag in next_actions",
			bundle: continuation.ContinuationBundle{
				SourceAccount: "a@example.com",
				TargetAccount: "b@example.com",
				ProjectID:     "proj",
				Summary:       "Clean summary",
				NextActions:   []string{"attach <conversation_transcript> from prior run"},
			},
		},
		{
			name: "transcript jsonl path in open_tasks",
			bundle: continuation.ContinuationBundle{
				SourceAccount: "a@example.com",
				TargetAccount: "b@example.com",
				ProjectID:     "proj",
				Summary:       "Clean summary",
				OpenTasks:     []string{"replay transcript_full.jsonl"},
			},
		},
		{
			name: "oversized summary dump",
			bundle: continuation.ContinuationBundle{
				SourceAccount: "a@example.com",
				TargetAccount: "b@example.com",
				ProjectID:     "proj",
				Summary:       strings.Repeat("x", 9000),
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := store.Create(tc.bundle); !errors.Is(err, continuation.ErrTranscriptRejected) {
				t.Fatalf("expected ErrTranscriptRejected, got %v", err)
			}
		})
	}
}

func TestStoreRevokeExpireTamperAndList(t *testing.T) {
	dir := t.TempDir()
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	store, err := continuation.NewStore(dir, continuation.WithClock(func() time.Time { return now }))
	if err != nil {
		t.Fatal(err)
	}

	b1, err := store.Create(continuation.ContinuationBundle{
		ID:            "handoff-one",
		SourceAccount: "acct-a",
		TargetAccount: "acct-b",
		ExpiresAt:     now.Add(1 * time.Hour),
		ProjectID:     "alpha",
		Summary:       "First handoff",
	})
	if err != nil {
		t.Fatal(err)
	}
	b2, err := store.Create(continuation.ContinuationBundle{
		ID:            "handoff-two",
		SourceAccount: "acct-a",
		TargetAccount: "acct-c",
		ExpiresAt:     now.Add(2 * time.Hour),
		ProjectID:     "beta",
		Summary:       "Second handoff",
	})
	if err != nil {
		t.Fatal(err)
	}

	// Unauthorized actor cannot revoke.
	if _, err := store.Revoke(b1.ID, "acct-intruder"); !errors.Is(err, continuation.ErrUnauthorizedAccount) {
		t.Fatalf("expected ErrUnauthorizedAccount on revoke, got %v", err)
	}
	revoked, err := store.Revoke(b1.ID, "acct-a")
	if err != nil {
		t.Fatalf("Revoke by source failed: %v", err)
	}
	if revoked.Status != continuation.StatusRevoked || revoked.RevokedAt == nil {
		t.Fatalf("unexpected revoked bundle: %+v", revoked)
	}
	if _, err := store.Consume(b1.ID, "acct-b"); !errors.Is(err, continuation.ErrRevoked) {
		t.Fatalf("expected ErrRevoked on consume, got %v", err)
	}

	// Advance clock past b2 expiration.
	now = now.Add(3 * time.Hour)
	fetchedExpired, err := store.Get(b2.ID)
	if err != nil {
		t.Fatalf("Get expired failed: %v", err)
	}
	if fetchedExpired.Status != continuation.StatusExpired {
		t.Fatalf("expected StatusExpired, got %q", fetchedExpired.Status)
	}
	if _, err := store.Consume(b2.ID, "acct-c"); !errors.Is(err, continuation.ErrExpired) {
		t.Fatalf("expected ErrExpired on consume, got %v", err)
	}

	// List filters work accurately.
	byProject, err := store.List(continuation.ListFilter{ProjectID: "beta", Status: continuation.StatusExpired})
	if err != nil {
		t.Fatalf("List failed: %v", err)
	}
	if len(byProject) != 1 || byProject[0].ID != b2.ID {
		t.Fatalf("unexpected filtered list: %+v", byProject)
	}

	// Tampering with persisted JSON triggers ErrDigestMismatch.
	bundlePath := filepath.Join(dir, string(b2.ID)+".json")
	raw, err := os.ReadFile(bundlePath)
	if err != nil {
		t.Fatal(err)
	}
	tampered := strings.Replace(string(raw), "Second handoff", "Tampered handoff", 1)
	if err := os.WriteFile(bundlePath, []byte(tampered), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Get(b2.ID); !errors.Is(err, continuation.ErrDigestMismatch) {
		t.Fatalf("expected ErrDigestMismatch after tamper, got %v", err)
	}
}


func TestStoreHMACKeyAutoGenerationAndTamperDetection(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "hmac-bundles")
	store, err := continuation.NewStore(dir)
	if err != nil {
		t.Fatalf("NewStore failed: %v", err)
	}

	// Verify auto-generated .hmac.key exists with 0600 permissions.
	keyPath := filepath.Join(dir, ".hmac.key")
	info, err := os.Stat(keyPath)
	if err != nil {
		t.Fatalf("expected auto-generated .hmac.key: %v", err)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Fatalf("expected .hmac.key mode 0600, got %o", perm)
	}

	created, err := store.Create(continuation.ContinuationBundle{
		ID:            "hmac-check-1",
		SourceAccount: "acct-a",
		TargetAccount: "acct-b",
		ProjectID:     "proj-hmac",
		Summary:       "Signed with store HMAC key",
	})
	if err != nil {
		t.Fatalf("Create failed: %v", err)
	}
	if !strings.HasPrefix(created.Digest, "hmac-sha256:") {
		t.Fatalf("expected hmac-sha256 digest prefix, got %q", created.Digest)
	}

	// Opening the same store with a different HMAC key must reject the bundle.
	wrongKeyStore, err := continuation.NewStore(dir, continuation.WithHMACKey([]byte("different-secret-key-0123456789ab")))
	if err != nil {
		t.Fatalf("NewStore(wrong key) failed: %v", err)
	}
	if _, err := wrongKeyStore.Get(created.ID); !errors.Is(err, continuation.ErrDigestMismatch) {
		t.Fatalf("expected ErrDigestMismatch with wrong HMAC key, got %v", err)
	}

	// Forging a tampered bundle by recomputing unkeyed SHA-256 must fail HMAC verification.
	forged := created
	forged.Summary = "Forged summary"
	unkeyedDigest, err := continuation.ComputeDigest(forged)
	if err != nil {
		t.Fatalf("ComputeDigest failed: %v", err)
	}
	bundlePath := filepath.Join(dir, string(created.ID)+".json")
	raw, err := os.ReadFile(bundlePath)
	if err != nil {
		t.Fatal(err)
	}
	tampered := strings.Replace(string(raw), created.Summary, forged.Summary, 1)
	tampered = strings.Replace(tampered, created.Digest, unkeyedDigest, 1)
	if err := os.WriteFile(bundlePath, []byte(tampered), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Get(created.ID); !errors.Is(err, continuation.ErrDigestMismatch) {
		t.Fatalf("expected ErrDigestMismatch for unkeyed SHA-256 downgrade forgery, got %v", err)
	}

	// Explicit WithHMACKey works across store reopen.
	customDir := filepath.Join(t.TempDir(), "custom-hmac")
	customKey := []byte("explicit-32-byte-secret-key-1234")
	s1, err := continuation.NewStore(customDir, continuation.WithHMACKey(customKey))
	if err != nil {
		t.Fatal(err)
	}
	b, err := s1.Create(continuation.ContinuationBundle{
		SourceAccount: "acct-a",
		TargetAccount: "acct-b",
		ProjectID:     "proj-custom",
		Summary:       "Explicit key handoff",
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := continuation.VerifyHMACDigest(b, customKey); err != nil {
		t.Fatalf("VerifyHMACDigest failed: %v", err)
	}
	s2, err := continuation.NewStore(customDir, continuation.WithHMACKey(customKey))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s2.Get(b.ID); err != nil {
		t.Fatalf("reopened Get with same explicit HMAC key failed: %v", err)
	}
}
