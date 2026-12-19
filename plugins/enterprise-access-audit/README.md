# Enterprise Access Audit Plugin

- Chinese configuration and operations guide: [README_CN.md](README_CN.md)

`enterprise-access-audit` is an isolated CPA dynamic-library plugin. It owns per-enterprise-Key model policy, text-only request audit persistence, retention cleanup, fixed-path Management API handlers, and its own browser-navigable management resource. The CPA Management Center discovers the resource through plugin metadata and renders it in the generic plugin host; no plugin-specific React page or core-page integration is required. It does not modify CPA core routes, provider routing, translators, `sdk/pluginapi`, or the public plugin ABI.

## Build and package

The module is independently reproducible from `plugins/enterprise-access-audit/go`:

```bash
go test ./...
go test -race ./...
go build ./...
```

On Windows, the checked-in PowerShell entry point runs those checks and packages the native dynamic library in the host's platform directory:

```powershell
powershell.exe -NoProfile -ExecutionPolicy Bypass -File .\plugins\enterprise-access-audit\build.ps1
```

The script writes `plugins/<GOOS>/<GOARCH>/enterprise-access-audit.<ext>` by default. Use `-OutputDirectory <path>` to select another staging directory. The output uses CPA's existing C-shared dynamic-library format (`-buildmode=c-shared`), not Go's standard-library-only `-buildmode=plugin` format.

The module is pinned independently in `go/go.mod` and does not add a dependency to the CPA root module. The package command requires a native C toolchain because cgo is required by the C ABI entry point. Build for the same operating-system and architecture that will load the artifact:

| Host platform | Extension | Example output directory |
|---|---|---|
| Windows | `.dll` | `plugins/windows/amd64/` |
| Linux or FreeBSD | `.so` | `plugins/linux/amd64/` |
| macOS | `.dylib` | `plugins/darwin/arm64/` |

Cross-compilation is not assumed. It requires a compatible target C compiler and linker configured for the selected `GOOS`/`GOARCH`; otherwise build on the target platform. The unit-test, race-test, and ordinary package-build commands are portable Go commands, while the dynamic artifact must match the host platform.

Tagged CLIProxyAPI releases build the plugin together with the matching plugin-capable CPA archive for Windows amd64/arm64, macOS amd64/arm64, and Linux glibc amd64/arm64. The archive places the library at `plugins/<GOOS>/<GOARCH>/enterprise-access-audit.<ext>` and includes this README. Linux glibc builds use the same GLIBC 2.17 baseline as the default CPA binary. The portable `*_no-plugin` archives and FreeBSD archives intentionally omit this plugin.

## Installation and loading

1. Build the artifact and copy it to the configured CPA plugin directory. The default host directory is `plugins`; the host searches these locations in order:

   ```text
   plugins/<GOOS>/<GOARCH>/enterprise-access-audit.<ext>
   plugins/enterprise-access-audit.<ext>
   ```

2. Keep the filename basename equal to the plugin ID, `enterprise-access-audit`. Do not rename it to include a raw Key, environment secret, or request identifier.
3. Enable dynamic plugins and the plugin instance in the CPA configuration. The host supplies the authenticated Management API context and lifecycle/request metadata:

   ```yaml
   plugins:
     enabled: true
     dir: plugins
     configs:
       enterprise-access-audit:
         enabled: true
         priority: 100
         data_dir: .cli-proxy-api/plugins/enterprise-access-audit
         database_path: .cli-proxy-api/plugins/enterprise-access-audit/enterprise-access-audit.sqlite
         retention_days: 30
         default_audit_enabled: false
         max_text_bytes: 32768
         cleanup_interval_seconds: 3600
   ```

4. Restart or reconfigure CPA, then confirm the plugin is enabled through the host plugin Management API. A plugin load or storage failure is an operational error; it is not equivalent to an empty policy.

CPA accepts `.so` on Linux/FreeBSD, `.dylib` on macOS, and `.dll` on Windows. Standard dynamic-library plugins are trusted in-process code. Install only artifacts whose source and build toolchain are trusted as much as the CPA service binary.

## Configuration, policy SQLite, and JSONL audit data

The plugin configuration fields are:

| Field | Default | Behavior |
|---|---:|---|
| `data_dir` | `.cli-proxy-api/plugins/enterprise-access-audit` | Relative paths resolve below the CPA working directory; the directory is created during configuration. |
| `database_path` | `<data_dir>/enterprise-access-audit.sqlite` | Relative paths resolve against the CPA working directory; when omitted, the database is placed inside the resolved `data_dir`. Parent directories are created if needed. |
| `retention_days` | `30` | Audit records older than the retention window are removed at startup and periodically. Valid range is 1–3650. |
| `audit_enabled` | `false` | Global request-audit switch. Disabled by default; turning it off stops new audit records while model-deny policies continue to apply. |
| `default_audit_enabled` | `false` | Applies to a Key with no stored policy row; a stored per-Key switch still wins when the global switch is enabled. |
| `max_text_bytes` | `32768` | Maximum persisted user-text size. Valid range is 1–1048576 bytes; truncation is recorded as metadata. |
| `cleanup_interval_seconds` | `3600` | Periodic expiry cleanup interval. |
| `account_pool.enabled` | `false` | Master switch for account-pool scheduling and per-account concurrency admission. When disabled, stored pool policy and concurrency limits are not enforced; if `exclusive-scheduler-providers: [codex]` remains configured, the plugin delegates selection to CPA's built-in round-robin scheduler rather than selecting globally itself. BPS-enabled Codex accounts keep the same pool and concurrency state because endpoint switching occurs only after Codex account selection. |
| `account_pool.data_dir` | `<data_dir>/account-pool` | Directory for account-pool policy and concurrency limits (`account-pool-policy.json` / `account-pool-limits.json`). |
| `account_pool.reserve_seconds` | `10` | Scheduler reservation seconds that guard against pick bursts. |
| `account_pool.window_seconds` | `15` | Default rolling admission window width in seconds. |
| `account_pool.max_wait_seconds` | `30` | Maximum admission wait before a retryable `account_busy` (HTTP 503) rejection. |
| `account_pool.max_busy_rejections` | `3` | Consecutive `account_busy` rejections (range 1-100) before the pool layer defers a bound session to the configured api-key provider (single-account realism: a pool session is **never** rebound to a sibling OAuth account). Any successful admission resets the streak. If no api-key provider is configured the session keeps receiving retryable `account_busy` on its own account until it drains. |
| `account_pool.session_idle_ttl_seconds` | `7200` | Idle gap after which a session binding expires and fresh account selection is allowed. Every request from the session (including ones served by the deferred api-key layer) refreshes the clock. State-dependent turns and borrowed sessions retain their bindings. After an explicit caller-pool reassignment, an auth that remains in the new primary pool stays pinned. Otherwise the next pick invalidates the stale affinity and reselects only from the current primary pool; moving the auth out of its primary pool has the same effect. Failed re-picks keep this restriction on subsequent retries. In-flight requests remain on their originally selected auth. |
| `exclusive-scheduler-providers` | — | Host-level sibling key `exclusive-scheduler-providers: [codex]` locks Codex account selection to this plugin. Basis Points routing reuses the selected Codex Auth and does not claim a separate scheduler provider. |

The deterministic default database is `.cli-proxy-api/plugins/enterprise-access-audit/enterprise-access-audit.sqlite` below the CPA working directory. SQLite stores policies, settings (including per-auth Basis Points enablement), and migration bookkeeping; audit text is appended to one protected `key-<api-key-hash>-YYYYMMDD.jsonl` file per canonical Key hash and UTC calendar day under `data_dir`. New records use the date partition while existing legacy `key-<api-key-hash>.jsonl` files remain readable, so upgrades do not require an in-place migration. The date files are JSON Lines and can be rotated, compacted, and expired independently; retention cleanup removes old records and empty files. On first startup after this storage change, an existing SQLite `audit_records` table is backed up beside the database with a `.legacy-*.sqlite` suffix and removed from the active database; its old records are intentionally not imported into the new logs. Back up these files using the operator's normal protected storage process; do not copy API Keys into backup names, notes, or logs.

Policy rows use only the canonical eight-character lower-case API-key hash supplied in execution metadata. Raw API Keys are never accepted, derived, stored, logged, or returned. Model IDs are trimmed, reject whitespace/control characters, ASCII lower-cased, deduplicated, sorted, and matched exactly. An empty deny list allows every model; a new/absent policy is all-model-open with audit enabled by default.

## Account pools and Codex concurrency (optional)

The same binary also provides the optional Basis Points endpoint. The client keeps the logical model name unchanged. The embedded enterprise audit page stores a per-auth enable flag in the plugin SQLite database, keyed by CPA's stable auth index; it does not edit, retype, or otherwise rewrite the credential file. CPA first selects the original `codex` Auth, preserving its ID, account-pool membership, session affinity, concurrency admission, and audit identity. Only after auth selection does the plugin switch execution to the Basis Points executor when that account is enabled and the requested model is supported (`gpt-5.6-sol` or `gpt-6-astra`). Disabled accounts and unsupported models continue through the normal Codex/OpenAI executor. The supported logical models remain visible in the Basis Points model catalog and are added to each OAuth Codex auth's model eligibility without replacing its native model list. A model-router rule sends those names through CPA's native `codex` provider before auth selection, preserving account-pool and concurrency behavior. After CPA selects the account, the database flag chooses the Basis Points executor; the model catalog entry does not create a virtual auth or separate scheduler.

The account-endpoint controls are integrated into the enterprise audit page. Saving a change updates only the SQLite flag; the source credential remains byte-for-byte unchanged, and no CPA file-watcher reload is required. The default BPS model list includes `gpt-6-astra` and `gpt-5.6-sol` (mapped to its same-name upstream model). Existing `plugins/oai-basispoints-data/settings.json` files take precedence over defaults; on upgrades, add `gpt-5.6-sol` to `models` and its same-name `model_mappings` entry if an older persisted list contains only `gpt-6-astra`. The account-endpoint page does not edit the model list.

Account pools are an inhouse extension of the same plugin binary, implemented as an isolated `go/internal/accountpool` package so upstream merges stay conflict-free. When `account_pool.enabled: true` plus the host-level `exclusive-scheduler-providers: [codex]` are set:

- `scheduler.pick` resolves the caller's primary pool by its API-key hash (`quota_key_hash`). Ordinary new sessions select only primary-pool members. Explicitly exempt callers may borrow sustained spare capacity from other existing enabled department pools when their primary pool cannot admit immediately; primary capacity always takes precedence. Borrowed sessions retain their binding through saturation and exemption revocation. After a caller changes pools, the next pick validates the old auth against the new primary membership. If it no longer belongs there, or the auth is moved out of its primary pool, the stale affinity is replaced only by a current-primary selection; retries of that transition cannot borrow across pools. In-flight requests stay on their original auth. Idle expiry (`session_idle_ttl_seconds`, default 2h) permits fresh allocation. Portable turns also follow the account pool affinity policy.
- Unbound callers keep the host's existing global scheduling (`delegate_builtin`).
- Bound callers are gated at `request.intercept_after` with bounded admission; only accounts with an explicit `/concurrency-limits` entry (non-zero) are gated, unconfigured or zero-limit accounts are never throttled.
- `request.complete` releases the slot; lifecycle capability is shared with audit so both features coexist on the same hooks.

A configured pool member can still be absent from this request's CPA-eligible candidates (for example, during a model cooldown). `bound account is not an eligible candidate` means an existing valid affinity was filtered; `assigned account pool has no eligible candidates` means no current-primary selection is available for a new or explicitly reassigned session. Neither message alone proves that credentials expired or quota was exhausted.

Configuration lives under the same `enterprise-access-audit` plugin entry:

```yaml
plugins:
  enabled: true
  dir: "plugins"
  configs:
    enterprise-access-audit:
      enabled: true
      priority: 100
      data_dir: ".cli-proxy-api/plugins/enterprise-access-audit"
      account_pool:
        enabled: true
        data_dir: ".cli-proxy-api/plugins/enterprise-access-audit/account-pool"
        reserve_seconds: 10
        window_seconds: 15
        max_wait_seconds: 30
      # host-level key that locks Codex scheduling to this plugin:
      exclusive-scheduler-providers: [codex]
```

> Enabling account pools makes this plugin the exclusive Codex scheduler owner, bypassing other plugins' Codex scheduling/concurrency (for example `cpa-account-config-manager`); disable that plugin when both are deployed. Pool members and concurrency limits are keyed by the CPA auth file `id` (Auth ID), which matches scheduler candidates.

Management routes (fixed paths, under `/v0/management/enterprise-access-audit/`):

| Method | Path | Description |
|---|---|---|
| GET | `account-pool` | Policy snapshot and applied status. |
| GET/PUT | `account-pool/policy` | Read / atomically replace the versioned policy snapshot (hash canonicalized by the plugin). |
| GET/PUT | `account-pool/concurrency-limits` | Read / replace per-account concurrency limits. |
| GET | `account-pool/state?authId=...` | Per-auth diagnostics (`active`, `waiting`, `reserved`, `windowHit`, `averageActive`, `borrowReady`, `borrowable`). |

The account-pool management UI is a tab inside the plugin's own resource page. State files: `account-pool-policy.json` (versioned full snapshot, SHA-256 validated) and `account-pool-limits.json` (per-account limits).

### Targeted cross-pool exemption

Exemption remains an advanced policy setting, not a visible account-pool checkbox. After upgrading both the plugin DLL and embedded Manager, open the bookmarkable hidden workspace at `<manager-base>/management.html#/plugin-pages/enterprise-access-audit/0/account-pool-exemptions`. Sign in normally, search existing bound users/Keys, and toggle exemption; changes are automatically published and acknowledged. No sidebar or ordinary plugin-tab entry is added. Each Key is configured separately, and missing user metadata falls back to its hash. The selector does not grant privileges or bypass management authentication.

For automation, the existing API remains available: Set `crossPoolExempt: true` on the designated binding through the authenticated full-snapshot policy API; retain the complete pools/members/bindings, increment `version`, and omit the stale `hash` so the plugin computes the authoritative digest. It defaults off and retains the primary-pool binding. Omitted/false fields preserve legacy policy hashes. Ordinary page edits preserve existing flags; changes become effective only after the plugin acknowledges publication. This is UI decluttering, not access-control secrecy: authorized policy readers can still inspect the field.

Borrowing requires a stable session identity and an explicitly configured concurrency limit greater than one. Targets must be enabled members of existing enabled pools, deduplicated by AuthID. No new elastic pool or arbitrary global OAuth fallback is created. Conservative initial gates are:

- At least 60 complete seconds of process-local observations, with mean execution concurrency over those seconds at most 40% of the configured concurrency limit.
- No current waiters and no queuing/full execution concurrency in the preceding 15 seconds.
- Execution count plus effective outstanding pick reservations plus this pick at most `limit - 1`. With limit 5, borrowing leaves one slot free at allocation. Request-window capacity is also checked.

Selection and reservation are atomic. If no target qualifies, requests retain primary-pool queuing/rejection behavior. **The spare slot is not permanently protected**: an already-bound borrowed session uses ordinary admission and may later occupy the fifth slot. Borrowing qualification is not rechecked for an unchanged existing binding. Exemption revocation alone does not move existing borrowed sessions. After caller-pool reassignment, an auth that remains a member of the new primary pool stays pinned. Otherwise reassignment (including a borrowed auth leaving all of its original enabled lending pools) reselects only within the current primary pool, including subsequent retries if no candidate is available; in-flight requests remain unchanged. The session namespace itself stays stable across policy publication.

Execution telemetry remains active while account-pool scheduling is disabled, but saved admission limits are bypassed. This prevents re-enabling from mistaking still-running off-period requests for idle capacity; completion releases these observations normally. The UI labels borrowing as disabled until account-pool scheduling is enabled.

`reserved` counts short-lived picks before admission, not idle sessions or a protected department slot. Admission consumes only its own host execution-ID reservation once (including queued admission and fresh same-account repicks); expired/unselected requests cannot consume a newer request's pick, and losing provider-layer picks release their own unused reservation. The plugin propagates this host-owned ID through a private before-auth header and strips it after auth from both the returned header map and the effective request via `ClearHeaders`, using existing interceptor APIs; the host's clear-then-update order cannot reintroduce it. Missing correlation excludes borrowing. Running API-provider fallback holds the original OAuth session's lifetime reference as well. Unconsumed picks expire after `reserve_seconds` (default 10). The telemetry ring is bounded, requires fresh warmup after restart, and is a capacity heuristic, not a guarantee against future bursts or upstream risk controls. Account-status rows display observation readiness and the 60-second mean. Session bindings remain process-local, as before; this change does not add restart persistence.

Focused Windows verification: `scripts/windows/verify-account-pool-exemption.ps1 -Phase Full -Race`; compiled artifacts are staged in `build/` and logs in `logs/`. Do not replace a running deployment during verification.

## Phase-1 request behavior


The plugin uses both the host `request_path` metadata and source format. It checks the requested and resolved model, so an alias or model-pool rewrite cannot bypass a deny rule. A denied standard-text execution is terminated before upstream execution with HTTP `403` and stable error type/code `model_not_allowed`. The model catalog remains fully visible; this plugin performs request-time denial only.

Included paths:

| Protocol | Accepted path |
|---|---|
| OpenAI Chat Completions | `/v1/chat/completions` |
| OpenAI legacy Completions | `/v1/completions` |
| OpenAI Responses | `/v1/responses` and `/backend-api/codex/responses` |
| Claude Messages | `/v1/messages` |
| Gemini text | `/v1beta/models/{model}:generateContent` and `:streamGenerateContent` |

Audit records contain the valid Key hash, timestamp, model, source format, request ID, outcome, known status code, and only bounded allowlisted user text. User identity is joined by the Management Center from the separate hash-only metadata projection; it is not copied into the plugin log file. For multi-turn requests, only the latest explicit `role: user` message is retained. Earlier user history, assistant messages, system/developer messages, tools, and media are excluded. Successful, failed, and policy-rejected requests are represented. When the upstream error payload explicitly contains `error.code` or `response.error.code` equal to `cyber_policy`, the failed record is additionally marked with `security_signal: cyber_policy` and may include a bounded, control-character-free `security_message`; generic HTTP 4xx/5xx responses are never inferred as cyber-policy events. Numeric-token legacy prompts are metadata-only with `text_available: false` and `text_unavailable_reason: numeric_prompt`.

The following are explicitly excluded and neither enforce policy nor persist user text: Realtime paths outside the matrix, `/v1/messages/count_tokens`, Gemini `:countTokens`, Responses compact paths, model-list paths, image/video/audio payloads, and every other non-matrix path. System/developer/assistant history, tool parameters, token IDs, media payloads, and raw request JSON are never persisted or returned. A missing or malformed Key hash is outside enterprise-Key scope and is allowed without text persistence.

An execution session ID alone does not exclude a supported request. For continuations without a new turn, the audit can show the most recent eligible user text in this request, marked `text_from_history`. A request without recoverable text retains its reason. This does not backfill older records.

Account status initially shows enabled credentials. New sessions prefer green accounts with capacity. For self-contained protected Codex turns, a full account gets a three-second grace period before another available green account in the same pool can take over. Disabled, frozen or exhausted accounts need no grace. The substitute becomes the preferred account. Existing queue and retry budgets still apply. Pinned, WebSocket and state-dependent requests, including previous-response references, encrypted reasoning and unmatched tool outputs, do not opt into migration.

With Codex account protection and plugin scheduling enabled, the host honors a positive saved OAuth concurrency limit. Protected accounts without a limit default to one slot. A local rate-limit freeze blocks new starts and is followed by a configurable period of serial execution (default 10 minutes). These timers live in the running host. Upgrade the host and plugin together.

In Account Pools, configure session affinity globally or override it per pool. Omit the pool's `affinity` object to inherit. The default is `{"mode":"smart","busySeconds":3,"switchDisabled":true,"switchQuota":true,"switchFrozen":true,"recoveryMinutes":10}`. Smart mode waits 0–300 seconds on a full account within the queue budget. The three switches independently allow migration to an available healthy account. Mode `off` balances each portable turn and `strict` retains its account. Stateful and borrowed sessions keep their binding. Active pools sharing an account enforce the longest recovery period (1–1440 minutes). Saving affects subsequent picks.

Audit is observational and manual only. The plugin does not proactively classify content, scan keywords, automatically block suspicious text, suspend accounts, hide model catalog entries, or change provider availability. Operators can filter `security_signal=cyber_policy` to review requests that the upstream explicitly rejected for that policy, inspect the sanitized upstream policy message, and then use the explicit per-Key model deny policy when a restriction is needed.

## Authenticated Management API

The host registers plugin routes below `/v0/management` and supplies Management API authentication. The Management Center must call these routes through its authenticated management client, not through a public provider API Key. All plugin routes are fixed literal paths; identifiers are query/body values because the plugin host does not support dynamic route segments.

```text
GET /v0/management/enterprise-access-audit/policies?key_hash=abcdef12&key_hash=abcdef13
PUT /v0/management/enterprise-access-audit/policies/batch
PUT /v0/management/enterprise-access-audit/policy
GET /v0/management/enterprise-access-audit/audit
GET /v0/management/enterprise-access-audit/audit/detail?id=42
GET /v0/management/enterprise-access-audit/settings
PUT /v0/management/enterprise-access-audit/settings
```

Example request bodies use hashes/placeholders only:

```json
{"key_hashes":["abcdef12"],"denied_models":["gpt-4"],"audit_enabled":null}
{"key_hash":"abcdef12","audit_enabled":false}
{"retention_days":30,"default_audit_enabled":true,"max_text_bytes":32768}
```

`audit_enabled: null` or omitted fields preserve the existing value according to the endpoint contract. The batch policy endpoint replaces the deny list for all supplied hashes; the resource therefore sends a batch request only when the operator explicitly changes the model list. Audit-only batch changes use individual single-policy patches so existing per-user deny lists are preserved. Audit responses are bounded text-only records ordered by `created_at DESC, id DESC`, with deterministic pagination and filters for time, hash, model, source format, outcome, and the explicit `security_signal=cyber_policy` marker. A `security_message` field, when present, contains only the bounded sanitized upstream message, never the raw upstream response body. Invalid input, missing details, and unavailable storage use stable 400, 404, and 503 responses.

The plugin exposes one generic-host resource menu:

```text
GET /v0/resource/plugins/enterprise-access-audit/ui
```

The resource is a self-contained HTML workspace for audit records, policy rows, plugin settings, and account-pool scheduling activation. The account-pool page shows separate policy and live scheduler-takeover status, and its activation toggle maintains both the account-pool switch and the Codex exclusive claim without manual YAML edits. It uses the Management Center's same-origin `postMessage` bridge for authenticated management calls, so the iframe never receives the Management API bearer key. The resource only displays masked Key hashes and must not call any endpoint that returns raw API Keys. For the user-facing workflow, audit filtering accepts a username, email, or department keyword through a pending filter draft; typing does not reload records until the operator clicks Apply filters. The user field provides candidate suggestions formatted as username, department, email, and Key hash suffix. Selecting a candidate applies the exact 8-character Key hash, which distinguishes duplicate usernames; free-text matching can still query all matching Keys. Clicking outside the input field or pressing Escape dismisses the candidate suggestions. Policy rows are grouped by user, including all hashes owned by that user, and multiple users can be selected for one batch policy update. The access-policy toolbar also provides a searchable multi-select department filter with select-all-visible and clear actions, using configured department names and falling back to IDs only when a name is unavailable. The model picker is populated from the current CPA model catalog and loaded auth-file model lists, while a manual model ID remains available for dynamic models. If the plugin is disabled or the resource is unavailable, the generic host removes the menu without affecting Enterprise Keys, Quota, or other core pages.

## Operations and privacy checklist

- Keep the CPA management bearer authentication and Management Center session protected; the plugin adds no second authentication system.
- Treat the SQLite policy database and per-Key JSONL audit files as sensitive operational data. Restrict filesystem permissions, back them up through approved storage, and verify retention cleanup after changing `retention_days`.
- Audit is enabled by default for observed enterprise Keys, but a per-Key disable switch prevents new text records. Existing records remain subject to retention cleanup.
- An empty deny list means all models are allowed. A failed plugin load or unavailable database must be investigated rather than interpreted as that default.
- Audit text is bounded and may be truncated; the response exposes truncation metadata. Do not put raw request bodies, authorization headers, or API Keys into issue reports or test output.
- The plugin is phase-1 scope only. Do not treat excluded endpoint absence as a privacy defect or extend it with automatic risk decisions/new endpoints without a separately approved phase.
- Before upgrades, run the module tests and Management Center checks, review `git diff --check`, and verify the frozen CPA route/ABI/translator paths remain unchanged.
