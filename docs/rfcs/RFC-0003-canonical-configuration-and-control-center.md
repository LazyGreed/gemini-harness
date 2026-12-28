# RFC-0003: Canonical Configuration & Embedded Control Center

- **Status**: Accepted
- **Applies to**: `internal/config`, `internal/dashboard`, `internal/harness/operator.go`

## Summary

Configuration MUST have a single source of truth in Go (`internal/config/schema.go`) driving both runtime validation and the embedded Control Center UI—users MUST never need to hand-edit `config.toml`.

## Non-Negotiable Invariants

1. **Schema-driven Settings UI (zero drift)**:
   - Every supported `config.toml` key (originally **26** active host-mode Settings keys, plus 6 legacy desktop keys hidden when desktop mode is disabled; currently **40** total canonical keys / **34** active after `RFC-0007`, `RFC-0008`, and subsequent additions) MUST be registered in `internal/config/schema.go` with type, default, description, constraints, env var, and `live_reloadable` flag.
   - The Control Center Settings page MUST render directly from `/api/settings` schema metadata—never hardcode parallel key lists in HTML/JS.
2. **Strict provenance & non-pollution**:
   - Settings responses MUST distinguish `default`, `persisted`, `env`, and `cli` effective values.
   - Saving settings MUST NEVER persist `env` or `cli` overrides into `config.toml`.
   - Saves MUST be atomic, revision-checked (`409 Conflict` on stale revision), validated (`422` on invalid values), and CSRF + same-origin protected (`403` on missing/bad token or cross-origin).
3. **Explicit live-reload vs restart-required**:
   - Verified live-reloadable settings (`allow_git`, `allow_network`, `allow_gpu`, nonempty loopback `cdp_url`, `enable_secret_masking`) apply immediately without restart.
   - Restart-required settings MUST be clearly flagged; the harness MUST NEVER silently restart itself.
4. **Lightweight embedded Control Center**:
   - Keep the 6-page Control Center (`Overview`, `Projects`, `Jobs`, `Extensions`, `Connections`, `Settings`) embedded inside the single Go binary using native HTML, CSS, minimal vanilla JS, and SSE.
   - Global Emergency Stop and admission recovery MUST stay accessible on every page.
   - Never fabricate telemetry or show green/connected indicators when a backend is offline.

## Forbidden Regressions

- Adding a `config.toml` key without adding it to `internal/config/schema.go` and schema tests.
- Introducing a separate frontend build toolchain (Node/Webpack/Vite), separate web server, or external database for the Control Center.
- Silently restarting the daemon on settings save.

## Verification Contracts

- `test/config/schema_settings_test.go`: canonical key count, provenance, validation, atomic save.
- `test/dashboard/control_center_v031_test.go`: 6-page endpoints, 26 keys (at `RFC-0003` acceptance; current schema is **40** total / **34** active in `test/config/schema_settings_test.go` and `test/dashboard/control_center_settings_test.go`), 422/409/403/200 enforcement, Emergency Stop & `resume_admission`.
- `internal/harness/settings_reload_and_estop_test.go`: live-reload of `enable_secret_masking` via `POST /api/settings/save` without restart, plus Emergency Stop & `resume_admission` regression.
