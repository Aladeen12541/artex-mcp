# Part C brief: MCP surface, CLI, setup, deployment

Read first: `docs/BUILD-SPEC.md` (rules §0 are binding), `internal/core/core.go`, `~/artexv2/implementation-plan.md` §4, §5, §6.9–§6.13, §7 (tool contracts), §8 Phases 2–4, §9.1, §9.3–§9.4, and the APIs of parts A and B (their package docs and the "Part A/B API" sections appended below). Background for prompt and review content: `~/artexv2/doctrine.md` §18 (serving rules), §19 (tools, §19.2 review checklist, §19.3 prompts), §20 (client snippets).

## Scope (directories you own)

`internal/mcpserver`, `internal/events`, `internal/review`, `internal/status`, `cmd/artex-mcp`, `test/fakeagent`, `docs/clients/{codex,claude-code,hermes}.md`, `README.md`, `Dockerfile`, `Makefile`, `deploy/docker-compose.mcp.yml`, `.gitignore` (append only).

## Decisions

1. **HTTP layer (MCP port).** `POST /mcp` via `mcp.NewStreamableHTTPHandler` (stateless, 4 MiB body limit, `PropagateRequestCancellation`). Middleware order: Origin allowlist (403) → bearer pre-check (missing/malformed → **400**) → `auth.RequireBearerToken` with a verifier that maps the token through `core.Access.Authenticate` and returns `fmt.Errorf("%w: unknown token", auth.ErrOAuth)` (→ 400) for unknown tokens, `AllowMissingExpiration: true`, `TokenInfo.UserID` = principal ID. Handlers resolve the principal again from `UserID` on every call (revocation is immediate). `GET /status` (HTML) and `GET /status.json` on the same port, token-protected the same way, filtered to the caller's tasks.
2. **Tools.** Exactly the contracts in plan §7 (names, inputs, outputs). `wait_s` capped at 40; lists take `limit` (default 20) and `cursor`; `format` concise|detailed; every result is one `TextContent`, plain text, compact; errors are tool-level (IsError) one-liners naming the next step. Register `artex_sql` only if `review.sql_enabled`, `artex_transcript` only if `artex.transcripts_dir` is set. Honest annotations (readOnlyHint on review tools, destructiveHint on cancel/delete-like actions).
3. **Authorization on every call** (plan §6.12 matrix): resolve the task server-side, check the grant before any side effect, re-check after waits, record allow/deny with `core.Recorder.RecordAction` (operation = tool name, enumerated outcome codes only). Lists/status show only tasks the principal holds a grant on.
4. **artex_task_create** needs `Principal.CreateTasks`. Calls `broker.NoteCreating(p)` before `POST /api/tasks` and `broker.DoneCreating(p, task)` after; then `GrantAuto(p, task, [session, review, operator], "creator")`. `turbo` is always sent, `false` unless the caller asked for true **and** `operate.allow_turbo`. `llm_profile_ids` may include only the caller's own agent profile or non-agent profiles: setup writes the profile→label map to a state file (`<data dir>/profiles.json`); refuse ids that map to another label.
5. **Brain tools** map 1:1 onto the broker API (part A). For `brain_reply`/`brain_wait` results of kind `running`, enrich with `waiting_on: approval #<id>` when `GET /api/intercept/task/{id}` has a pending item whose `tool_name` and `tool_input` match one of `broker.InFlight(session)`.
6. **Operate gates** (plan §6.10): turbo, finding status change, goal waive/delete are refused unless the matching `operate.allow_*` is true AND the caller holds `operator` on the task. Approval decisions are not exposed at all.
7. **artex_events** (plan §6.11): opaque cursor = base64(JSON{principal, task, policy_version, last_activity_seq, intent_state_digest}) + HMAC-SHA256 with a per-process random key; reject foreign/stale cursors with a `resync` result; activity replay from the API (`GET /api/exploration/activity?task=&since=`) or the read-only DB when configured; intent states sampled from nodes; report observation time, source and semantics; never present a failed poll as an empty interval.
8. **artex_review** (`internal/review`): the doctrine §19.2 checklist computed from ARTEX data, e.g. facts not backed by a recorded `tool_result` for their intent, goals marked met without a proving fact/finding, findings without server-verified bound traffic, intents ended blocked/exhausted with reasons, error-heavy sessions, approvals pending, token usage per role. Each check: pass/warn/fail with ids so the agent can drill down.
9. **Prompts** (`drive`, `serve_session`, `review`, `new_task`): playbooks from doctrine §19.3 adapted to the final tool names (`artex_chat` + `artex_control(wake_planner)`, no `artex_hint`). Arguments as plan §7 / doctrine say. Instructions text ≤ 4,096 characters (unit test).
10. **CLI** `cmd/artex-mcp`: `serve` (wire config → auth → turnlog → artexapi → artexdb if `ro_dsn_env` set else the API resolver → broker → model port on `listen.model` + MCP port on `listen.mcp`; graceful shutdown; logout from ARTEX), `token add|list|revoke|grant|ungrant [--create-tasks]`, `check` (config, ARTEX login, DB, upstream reachability; prints redacted results), `setup preview|apply|rollback|verify` (plan §6.13: service user via SQL insert with an admin DSN from env, read-only role + views, one ARTEX profile per agent label "<Label> (MCP)" with model `agent:<label>` and base URL `http://artex-mcp:8790/v1`, `session_header_key=X-Artex-Session`, plus "DeepSeek (via MCP)" with model `upstream`; JSON manifest journaled before each step, idempotent, rollback in reverse order, never touches resources it did not create).
11. **Deployment.** `Dockerfile`: multi-stage, static binary, distroless or scratch, non-root UID, no shell needed. `deploy/docker-compose.mcp.yml`: adds `artex-mcp` to an ARTEX stack's network; model port not published; MCP published `127.0.0.1:8795:8795`; config/tokens mounted read-only except the data volume; read-only rootfs, `cap_drop: [ALL]`, `no-new-privileges`; transcripts not mounted. MCP listens on `:8795` inside the container.
12. **test/fakeagent**: a scripted MCP brain built on the go-sdk client (streamable HTTP + bearer header) used by the end-to-end tests: connect, `brain_next`, `brain_claim`, reply with scripted tool calls per ARTEX role (read ARTEX's tool names/arguments for goals/planner/worker in `~/artexv2/agent/*.go`), release/takeover helpers.
13. **Docs**: `docs/clients/*.md` with exact setup per client (BUILD-SPEC §4), including the token, timeouts, how prompts surface, and a first-session walkthrough; `README.md` overview, architecture, config reference, security model, setup, troubleshooting.

## Tests

Unit: middleware (400 missing/bad token, 403 foreign Origin, allowed token passes), per-tool authorization (deny before side effects, cross-task denied, revoked token denied mid-wait), gates, artex_task_create profile rule and creator grants, events cursor tamper/resync, review checks on fixtures, instructions length, prompt registration, rendering caps. In-process MCP round trip with the go-sdk client over `httptest` against a fake broker/fake ARTEX. `go test -race ./...` clean for the whole module at the end, `go vet ./...` clean, `go build ./cmd/artex-mcp` works.

## Part B API (built; read the package docs for exact signatures)

- `config`: `Load(path)`, `Parse(data, lookupEnv)`, `Default()`, `(*Config).RequireServeSecrets()`, `SlogLevel()`, `Routing.AgentRole(role)`, `MCP.AllowsOrigin(o)`. Secrets are `config.Secret` (`Value()`/`IsSet()`), redacted everywhere.
- `auth`: `Open(ctx, path, store GrantStore, Options) (*Policy, error)` → `core.Access`; `Run(ctx)` (reload loop), `Reload`, `Valid`, `Err`, `Principals`. CLI: `NewAdmin(path, store)` → `AddToken(label) (token, err)`, `List(ctx)`, `Revoke(ctx, label)`, `Grant(label, task, grants...)`, `Ungrant(ctx, label, task, grants...)`, `SetCreateTasks(label, bool)`. Tokens start `amcp_`.
- `turnlog`: `Open(ctx, path, Options) (*Store, error)` (server, single instance, locked) / `OpenAdmin(ctx, path)` (CLI). `*Store` is `core.Recorder`, `core.RouteStore`, `auth.GrantStore`; plus `Run`, `Cleanup`, `Close`, `RecentTurns`, `RecentActions`, `TaskStats`, `Summary`. Data dir must be 0700, owned by the runtime user.
- `artexapi`: `New(Options) (*Client, error)` (also `core.TaskResolver`), `Close(ctx)` (logout), `Do(...)` (allowlist-gated; prefer typed helpers), ~40 typed helpers (`CreateTask` always sends turbo, `ControlTask`, `WaiveGoal`, `ControlIntent`, `Chat`, `ActivityHistory`, `Activity`, `Nodes`, `Finding`, `PatchFinding`, `Traffic`, `TrafficExchange`, `InterceptItems`, …). Errors `*Error{Status, Reason, RetryAfter}`, `StatusOf(err)`, `ErrFindingNotInTask`, `ErrExchangeNotInTask`. Setup: `NewSetup` → `Profiles`, `CreateProfile(ProfileSpec)`, `DeleteProfile(id)`.
- `artexdb`: `Open(ctx, dsn Secret, Options) (*DB, error)` (also `core.TaskResolver`), `Task`, `Progress`, `Intents(task, states, limit)`, `Facts`, `Goals`, `FindingNodes`, `ActivitySince(task, afterID, limit)`, `Node`, `Edges`, `ErrNotFound`. Setup: `CreateServiceUser(ctx, adminDSN, user, pw)` (`ErrUserExists`), `DeleteServiceUser`, `ApplyReadOnlyRole(ctx, adminDSN, oid, roPw) (oid, error)` (oid 0 creates the role; `ErrRoleChanged` when the role is not that one) and `DropReadOnlyRole(ctx, adminDSN, oid) (dropped, error)` act only on the role with that OID, checked in the transaction that changes it.
- `deploy/sql` (package `sqlfiles`): `BrainRO`, `BrainRODrop`, `ReadOnlyRole`.

Part B notes that part C must honour:
- Mount the tokens file's **directory** (atomic rewrites replace the file).
- `TrafficBlob(hash)` is not task-scoped: only pass hashes taken from an exchange already verified to belong to the task.
- `artex_sql` must stay disabled (the views span all tasks; per-task filtering lives in artexdb queries).
- When a grant or task goes away, delete its route overrides (`RouteStore.DeleteTaskRoutes` / `DeleteRoute`).
- An `Ungrant` of an addressed agent is re-granted by the next turn addressed to it ("the profile you pick is the permission"): document that removing access means switching the task's profile or revoking the token.
- `ARTEX_LLM_PRIVATE_ENDPOINTS=artex-mcp:8790` must be set on the ARTEX panel so its UI "list models" call can reach the model port (only that call and the search proxy are guarded; actual LLM calls are not).

## Part A API (built; read `internal/broker/doc.go` and package docs for exact signatures)

- broker: `New(access, resolver, store, rec, Options) *Broker`; `Close()`; `Load(ctx)` (routes from the RouteStore); `Register(RegisterReq) *Pending` (model port only); `Next(ctx, p, Filter, wait) ([]SessionSummary, error)`; `Claim(ctx, p, session) (leaseID, expiry, view, error)`; `Read(p, session, part, index, offset, limitChars) (string, error)`; `ToolSchema(p, session, names) (string, error)`; `Reply(ctx, p, session, lease, Reply, wait) (WaitResult, error)`; `Wait(...)`; `Release(ctx, p, session, lease, "queue"|"upstream") error`; `Status(p) Snapshot`; `SetRoute(ctx, p, task, map[Role]string, onAbsent) (map[Role]string, error)`; `RouteFor(task, role)`; `NoteCreating/DoneCreating`; `InFlight(session) []ToolCall`.
- modelport: `New(broker, resolver, access, rec, Options) *Server`; `Routes() http.Handler`. `Options.AgentLabels func() []string` feeds `GET /v1/models` (wire it from `auth.Policy.Principals`).
- upstream: `New(Options) *Client`; `Passthrough(...)`, `StreamInto(...)`.
- Test helpers: `test/fakes` (fake access/resolver/store/recorder), `test/fakeupstream`.

## Split of the remaining work

- **C1 (MCP surface):** `internal/mcpserver`, `internal/events`, `internal/review`, `internal/status`, `test/fakeagent`, `cmd/artex-mcp` (all subcommands; `setup` calls package `internal/setup` through the API below).
- **C2 (setup, fixes, deployment, docs):** `internal/setup`, the fixes listed below in parts A/B, `Dockerfile`, `Makefile`, `deploy/docker-compose.mcp.yml`, `deploy/docker-compose.dev.yml` (add the artex-mcp service for the lab), `docs/clients/*.md`, `README.md`, `config.example.yaml`.

`internal/setup` API (C2 implements exactly this; C1 calls it):

```go
package setup
type Options struct {
    Config       *config.Config // loaded artex-mcp config (ARTEX URL, service user env names, …)
    AdminDSN     config.Secret  // Postgres admin DSN, read by the CLI from the env var named by --admin-dsn-env
    StateDir     string         // holds manifest.json (journal) and profiles.json
    Labels       []string       // agent labels to create ARTEX profiles for; empty = every principal in the tokens file
    ModelBaseURL string         // base URL ARTEX uses for the model port; default "http://artex-mcp:8790/v1"
    AdminUser    string         // ARTEX admin username used only to create/delete profiles
    AdminPass    config.Secret  // its password (from env); never stored
    Out          io.Writer      // human-readable progress, no secrets
}
func Preview(ctx context.Context, o Options) error
func Apply(ctx context.Context, o Options) error
func Rollback(ctx context.Context, o Options) (RollbackResult, error) // RollbackResult.Kept: what was left in place, and why
func Verify(ctx context.Context, o Options) error
```

Agent profiles are recognised at runtime by their **model string** (`agent` or `agent:<label>`), read from ARTEX (`GET /api/llm/profiles`, which C2 adds to the runtime allowlist after checking the response carries no secrets; strip any key-like fields in the client) and cached 60 s: `artex_task_create` may assign the caller's own `agent:<label>` profile and non-agent profiles, never a profile whose model names another label or plain `agent`. C2 exposes this as `artexapi` helper `ProfileModels(ctx) (map[int64]string, error)`.

Fixes for C2 in parts A/B:
1. `modelport.decide`: an agent model (`agent`, `agent:<label>`) on a `conv-…` session or with no/unknown session header must return 503 `agent_unavailable` (plan §6.2: deny an unresolvable task); today it silently passes through to the upstream. compactor/btw keep following `routing.agent_roles` (default upstream). `agent:<unknown label>` → 503. Add tests.
2. `upstream.rewriteModel`: replace only the `model` value and keep every other byte of the body unchanged (today it round-trips through a map and reorders keys). Test with a body containing large integers, unicode and unknown fields.
3. Remove the unused `broker.rec` field (or use it); no dead code.
