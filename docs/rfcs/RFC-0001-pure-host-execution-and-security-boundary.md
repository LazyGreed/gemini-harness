# RFC-0001: Pure Host Execution & Security Boundary

- **Status**: Accepted
- **Applies to**: `internal/hostpath`, `internal/safefs`, `internal/masking`, `internal/harness`, `internal/cli`, `internal/netguard`

## Summary

`gemini-harness` operates in **pure host execution mode** by default. It trusts the local developer workstation for filesystem and process execution while strictly enforcing credential isolation, loopback network boundaries, and automatic in-memory secret redaction.

## Non-Negotiable Invariants

1. **Pure host execution (no workspace confinement)**:
   - File, search, git, and shell tools MUST NOT enforce artificial `..` workspace-root path confinement or OS sandboxing. Developers routinely operate across multiple repos, dotfiles, and host paths.
2. **Private credential protection**:
   - `.harness/private/` files (OAuth tokens, bridge tokens, signing keys) MUST remain mode `0600`/`0700` and blocked from casual workspace reads/exports.
3. **Read-only CLI commands MUST stay side-effect free**:
   - Diagnostic/inspection CLI subcommands (e.g., `gemini-harness auth show`) MUST NEVER create `.harness/` directories, default `config.toml`, or workspace state when invoked outside a workspace.
4. **Default rule-based reversible secret masking (`enable_secret_masking = true`)**:
   - Inspired by Magpie (`internal/masking/secrets.go`), outbound tool results MUST automatically mask high-confidence secrets (vendor API keys, PEM private keys, JWTs, Bearer tokens, DB URL passwords, key-value secrets, and Luhn-validated cards) into deterministic per-process `{{KIND_xxxxxxxx}}` placeholders.
   - Inbound tool arguments MUST transparently unmask `{{KIND_xxxxxxxx}}` placeholders before routing/execution so workflows remain lossless.
   - Placeholder-to-secret mappings MUST live strictly in memory (never written to disk, logs, or audit trails) with a per-process random HMAC salt.
   - Common dummy placeholders (e.g., `your_api_key_here`, `changeme`, `example`) MUST NOT be false-positively masked.
   - `enable_secret_masking` MUST be live-reloadable via Settings (`GEMINI_HARNESS_ENABLE_SECRET_MASKING`).
5. **Loopback & origin discipline**:
   - Control Center, CDP/BiDi endpoints, and the WebExtension bridge MUST bind to and validate loopback addresses (`127.0.0.1` / `localhost` / `::1`) only, rejecting proxy/forwarding headers.

## Forbidden Regressions

- Reintroducing sandbox execution modes or `..` path-confinement rejections.
- Persisting unmasked secrets or the `SecretVault` map to disk.
- Auto-initializing `.harness/` on read-only CLI commands.

## Verification Contracts

- `test/masking/secrets_test.go`: round-trip masking/unmasking, dummy-placeholder skip, structured payload masking.
- `test/cli`: `auth show` creates zero files in a clean temp directory.
- `test/netguard`: non-loopback HTTP/WS URLs rejected.
