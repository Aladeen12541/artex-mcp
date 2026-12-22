# artex-mcp build spec (for implementers)

Authoritative design: `~/artexv2/implementation-plan.md` (the plan wins over `~/artexv2/doctrine.md`; read doctrine Part II §13–§22 only for background such as serving rules and the review checklist). This file adds the **facts verified against source** and the **package contracts**. Shared types live in `internal/core/core.go`; do not change them without saying so in your report.

## 0. Rules for every implementer

- Module path `artex-mcp`, Go `1.26` (toolchain 1.27.5). All dependencies are already in `go.mod`: go-sdk v1.9.1, santhosh-tekuri/jsonschema/v6, modernc.org/sqlite, jackc/pgx/v5, yaml.v3, goleak, x/crypto, Norma (`github.com/Autumn-27/norma` replaced by `github.com/BaaRai/Norma v0.4.14`). Do **not** run `go mod tidy` and do not add dependencies; other implementers edit the tree concurrently. If you truly need one, stop and report.
- Stay inside the directories you own. Never edit ARTEX (`~/artexv2`), never touch Docker or running containers, no network in tests (use `httptest`, in-memory fakes, temp dirs).
- Quality bar: `gofmt`, `go vet ./...`, `go test -race ./...` clean for your packages. Table-driven tests, no sleeps longer than needed (inject clocks/timeouts). Small, documented exported APIs. No dead code, no TODO stubs passed off as done.
- Secrets hygiene: never log request bodies, tool arguments, credentials, tokens or provider error bodies. `log/slog` with allowlisted fields only.
- Do not `git commit`.
- Final report: what you built (files), public API, test results (counts), deviations from this spec and why, anything left open. Keep it under 60 lines.

## 1. Norma OpenAI wire (verified in `~/go/pkg/mod/github.com/!baa!rai/!norma@v0.4.14/llm/openai.go`)

Request body (`oaReq`): `prompt_cache_key`, `model` (= the ARTEX profile's model string, e.g. `agent:claude-code`), `messages`, `tools[{type:"function",function:{name,description,parameters(object)}}]`, exactly one of `max_tokens`/`max_completion_tokens`, `temperature` (pointer), `stop[]`, `thinking{type}`, `reasoning_effort`, `stream` (always present), `stream_options{include_usage:true}` when streaming. ARTEX may merge extra body fields: decode leniently, keep the raw bytes for passthrough.

Messages (`oaMessage`): `{role, content(string, omitempty), reasoning_content, tool_calls[{id,type:"function",index?,function:{name,arguments(string)},extra_content?}], tool_call_id}`.
- System prompt is one leading `system` message. Assistant `content` is the concatenated text; `reasoning_content` the thinking; tool-call `arguments` are the raw input bytes (`"{}"` when empty). An assistant message with neither content nor tool calls gets content `"…"`.
- Tool results become separate `role:"tool"` messages placed **before** that turn's `user` text message (ARTEX hooks inject steer/warn/wrap-up text there).
- `sanitizeOpenAIMessages` drops unanswered tool calls and orphan tool messages; with thinking on, an assistant message with tool calls and empty reasoning gets `"(reasoning elided by context compaction)"`.

Streaming parse (`parseOpenAIFrame`, `sse.go`): SSE `data:` lines; comment lines (`:` …) ignored; `[DONE]` ends. Frame: `choices[0].delta{content, reasoning_content|reasoning|reasoning_text, refusal, tool_calls[{index,id,function{name,arguments}}]}`, `finish_reason`; usage frame `{"choices":[],"usage":{"prompt_tokens","completion_tokens","prompt_tokens_details":{"cached_tokens"}}}`.
- A tool call "starts" when its `index` is first seen with an id or name; argument text is appended to the **most recently started** tool (`accumulate.go:69-72`). So emit each tool call **whole, in one chunk, sequentially, with distinct `index` 0..n-1**.
- `mapOpenAIFinish`: `tool_calls`→`tool_use`, `stop`→`end_turn`, `length`→`max_tokens`.
- A frame that does not parse (e.g. `{"error":…}`) is silently ignored. A stream that yields no events with stop `""`/`end_turn` is **retried** (2 empty retries). Therefore: never send an empty completion; after headers are committed the only way to fail is to abort the connection (`panic(http.ErrAbortHandler)`), which Norma surfaces as a stream error.

Transport (`retry.go doStream`): non-200 → retried on 408/429/500/502/503/504 up to 3 times (backoff 0.5s, 1s, 2s…), else error `openai: status N: <body>`. Non-streaming `Complete` parses `{choices[0].message{content, reasoning_content, tool_calls}, finish_reason, usage, error{message}}`; leading whitespace before the JSON is fine.

Norma API for tests: `llm.NewProvider(llm.Config{Format: llm.FormatOpenAI, BaseURL, APIKey, Model, HTTPClient, MaxRetries, EmptyResponseRetries, EmptyResponseInterval, RetryInterval})`; `Provider.Stream(ctx, llm.CompletionRequest) iter.Seq2[llm.StreamEvent, error]`, `Provider.Complete(ctx, req) (llm.Message, string, llm.Usage, error)`. Types: `llm/types.go`, `llm/provider.go`, accumulation `llm/accumulate.go`. Read them directly.

## 2. ARTEX facts (verified in `~/artexv2` @ 6519b6ed)

Session ids (value of `X-Artex-Session`, sent when the profile has `session_header_key` and affinity options are off, `agent/provider.go:419-424, 622-630`):
`exp<E>-goals`, `exp<E>-planner`, `exp<E>-worker-i<I>`, `exp<E>-main`, `exp<E>-main-s<N>`, `exp<E>-compactor`, `exp<E>-btw-<id>` (id is a string), `conv-<id>` (chat conversations, not task-bound), `conntest-<rand>` (UI "test connection"). `E` is `explorations.id`; `tasks.exploration_id` is UNIQUE, so `SELECT id FROM tasks WHERE exploration_id=$1 AND deleted_at IS NULL` maps it.

ARTEX LLM client timeouts: 5 min to response headers (`ARTEX_LLM_RESPONSE_HEADER_TIMEOUT`), 3 min stream idle (`ARTEX_LLM_STREAM_IDLE_TIMEOUT`), idle resets on every read.

Auth: `POST /api/auth/login {username,password}` → `{token}`; send `Authorization: Bearer <jwt>` (no cookies). 401 → log in again once and retry; 429 has `Retry-After`; `GET /api/me` → `{expires_at,…}`; `POST /api/auth/logout` on shutdown. Any password change revokes all sessions. No users API: a service user is inserted with `INSERT INTO users (username, display_name, email, password_hash, source) VALUES ($1,$2,$3,NULLIF($4,''),$5)` (bcrypt `DefaultCost`, source `local`).

**The `task` query parameter is a task id. Empty or `active` means the global active task: always pass it explicitly.**

Routes the server may call (the compiled allowlist, plan §6.9):

| Route | Request | Response |
|---|---|---|
| `GET /api/tasks` | q:company | `{tasks:[TaskDTO],active}` |
| `POST /api/tasks` | `{name, description, goal, llm_profile_ids, company_ids, timeout_seconds, task_mode, target_gate, turbo, …}` — **turbo defaults ON when omitted: always send `turbo` explicitly** | 201 TaskDTO; 503 if the sandbox runner is down |
| `GET /api/tasks/{id}` | | TaskDTO + `planning{state,reason,failures,next_check_at}` |
| `GET /api/tasks/{id}/outcome`, `/goals`, `/coverage`, `/llm/resolution` | | outcome; `{goals:[{id,text,vulnclass,state,origin,ts,waived_*}]}`; coverage; per-role resolved LLM |
| `POST /api/tasks/{id}/control` | `{action: pause\|resume\|resume_planning}` | `{id,paused,queued,status}`; 409 |
| `POST /api/tasks/{id}/extend` | `{seconds 1..3600}` | `{id,added_seconds,timeout_seconds,deadline_at,remaining_seconds}` |
| `POST /api/tasks/{id}/goals` | `{text,vulnclass}` | GoalDTO |
| `PATCH /api/tasks/{id}/goals/{gid}` | `{text,vulnclass}` or `{state:"abandoned",reason}` (= waive) | GoalDTO |
| `DELETE /api/tasks/{id}/goals/{gid}` | | `{ok}` |
| `POST /api/tasks/{id}/intents/{iid}/control` | `{action: pause\|resume\|cancel, reason (required for cancel), mode: soft\|hard}` | `{id,state,deleted?}` |
| `POST /api/tasks/{id}/intents/{iid}/messages` | `{message ≤4000 runes, request_id}` (paused intent of a running task only) | `{id,state,accepted,request_id}` |
| `POST /api/tasks/{id}/intents/{iid}/rerun`, `POST /api/tasks/{id}/intents/rerun-blocked` | | `{id,reopened,queued}` |
| `POST /api/chat?task=<id>` | `{message}` | 202 `{status:accepted,mode:llm}` or 200 `{reply,mode:rule}`; 409 when the main agent is busy |
| `POST /api/tasks/{id}/chat/stop`; `GET /api/tasks/{id}/chat/status` | | `{status}`; `{running}` |
| `GET /api/exploration/activity/history` | q: `task`, `session` (`main`\|`main:N`\|`plan`\|`intent:<id>`), `before`, `limit≤500` | `{items:[ActivityDTO], snapshot_cursor, earliest_cursor, has_more}` |
| `GET /api/exploration/activity` | q: task, since, limit, intent | `{items, cursor}` (detail omitted) |
| `GET /api/exploration/activity/{seq}` | q: task | `{detail}` (full tool input/output) |
| `GET /api/exploration/nodes` | q: task, kind (csv goal,intent,fact,finding,hint,digest), state (csv), q, order, page, size | `{items:[TaskNodeDTO],total,page,size,edges,refs,assets}` |
| `GET /api/exploration/graph` | q: task | `{nodes,edges:[{src,dst,rel}]}` |
| `GET /api/exploration/findings?task=` | | per-task `[FindingDTO]` |
| `GET /api/exploration/findings/{id}[/traffic\|/retests]` | | FindingDTO (report, traffic_bindings, poe_level, verification_*) |
| `POST /api/exploration/findings/{id}/deepen` | `{description}` | `{task_id,intent_id,state,queued}` |
| `POST /api/exploration/findings/{id}/retests` | `{notes}` | `{retest,created}` |
| `PATCH /api/exploration/findings/{id}` | `{status,report_state,severity,name,vulnclass}` (gated) | FindingDTO |
| `GET /api/report?task=` | | text/markdown |
| `GET /api/traffic` | q: task_id, host, method, path, status, q, page, size | `{exchanges:[…],total,page,size,…}` |
| `GET /api/traffic/exchange?id=`; `GET /api/traffic/blob?hash=` | | `{id,ts,req,resp,…}`; bytes |
| `GET /api/intercept/task/{taskID}[/pending-summary]` | | `{items:[{id,rule_id,task_id,agent_name,tool_name,tool_input,status,reason,decided_at,created_at}],total}` |
| `GET /api/stats` | | stats |
| `POST /api/llm/profiles` (setup only) | read `~/artexv2/server/server_mgmt.go` ~2150-2260 for fields | profile |

DTO field names: TaskDTO `id exploration_id name description goal status created_at completed_at last_activity_unix paused queued tokens goals_total goals_met in_flight findings llm_profile_ids active_llm_profile_id llm_failover_state turbo target_gate task_mode planning`. ActivityDTO `seq intent_id worker ts kind tool tool_use_id is_error summary detail metadata main_seg input_tokens output_tokens`. TaskNodeDTO `id type payload priority state origin ts source_task_id inherited delete_reason`.

Schema (`~/artexv2/db/schema.sql`): `explorations(id, goal, status, round_no, …)`; `exploration_nodes(id, exploration_id, kind, payload jsonb, priority, state, origin, owner, blocked_reason, delete_reason, created_at, updated_at, completed_at, content_version, cold_since_round, last_heartbeat_at, unclaim_token)` with kinds/states at lines 174-198; `activity(id, exploration_id, node_id, worker, kind, tool, tool_use_id, is_error, summary, detail, metadata, input_tokens, output_tokens, cache_read_tokens, cache_write_tokens, created_at, main_seg)`; `tasks` at line 541 (+ALTERs); `findings` at 1253; `intercept_pending` at 1165. Sealed (ciphertext) columns, never in a view (`db/secrets.go:80-91`): `llm_profiles.api_key/proxy/custom_headers`, `mcp_servers.env`, `task_credentials.password`, `notification_channels.config`, `chat_bridges.config`, `tools.exec`, `traffic_evidence_snapshots.req_head/resp_head`. Never expose `exploration_nodes.unclaim_token`, `activity.detail` (use the API), `llm_records`, `intercept_pending.audit`, `users`, `user_sessions`, `user_identities`, `chat_bridge_approvals`.

## 3. MCP Go SDK v1.9.1 (verified in `~/go/pkg/mod/github.com/modelcontextprotocol/go-sdk@v1.9.1`)

- `mcp.NewServer(&mcp.Implementation{Name:"artex-mcp", Version}, &mcp.ServerOptions{Instructions, Logger})`.
- `mcp.AddTool[In, Out any](s, &mcp.Tool{Name, Description, Annotations}, func(ctx, *mcp.CallToolRequest, In) (*mcp.CallToolResult, Out, error))`. Use `Out = any`, return a result with one `&mcp.TextContent{Text}`. Input schema is inferred from `In` by `github.com/google/jsonschema-go` v0.4.3: the `jsonschema:"…"` tag is the description; fields without `omitempty`/`omitzero` are required. Check in the SDK how handler errors and `IsError` results reach the client and use tool-level errors (IsError) for user mistakes.
- `s.AddPrompt(&mcp.Prompt{Name, Description, Arguments}, func(ctx, *mcp.GetPromptRequest) (*mcp.GetPromptResult, error))`.
- `mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server, &mcp.StreamableHTTPOptions{Stateless: true, MaxRequestBodyBytes: 4 << 20, PropagateRequestCancellation: true})`. Stateless: GET/DELETE → 405, no server→client requests. Localhost DNS-rebinding protection is on by default.
- Handlers see `req.Extra.TokenInfo` (`*auth.TokenInfo{Scopes, Expiration, UserID, Extra}`) and `req.Extra.Header`. `auth.RequireBearerToken(verifier, &auth.RequireBearerTokenOptions{AllowMissingExpiration: true})` puts TokenInfo in context: a missing bearer gives 401 and a verifier error wrapping `auth.ErrOAuth` gives **400**. Our middleware must answer **400** for missing or bad tokens (Claude Code treats 401 as OAuth and caches 403), so pre-check the header ourselves and wrap unknown tokens in `auth.ErrOAuth`. `UserID` = principal ID.
- Any `Origin` header outside the configured allowlist → 403 (our own middleware; the SDK's CrossOriginProtection option is deprecated).

## 4. Clients (for docs and timeouts)

- Claude Code: `claude mcp add --transport http artex http://127.0.0.1:8795/mcp --header "Authorization: Bearer ${ARTEX_MCP_TOKEN}"`. ~60 s to start responding, 5 min idle; instructions ≤ 4,096 chars; prompts appear as `/mcp__artex__<prompt>`; tool names `mcp__artex__<tool>`.
- Hermes v1.0.6 (`~/.hermes/hermes-agent`): `mcp_servers: {artex: {url: http://127.0.0.1:8795/mcp, headers: {Authorization: "Bearer …"}, timeout: 120}}`; default tool timeout 300 s; tool names `mcp__<server>__<tool>` ≤ 64 chars; prompts via its `list_prompts`/`get_prompt` utility tools; `delegate_task` children inherit MCP toolsets.
- Codex 0.179.0: `codex mcp add artex --url http://127.0.0.1:8795/mcp --bearer-token-env-var ARTEX_MCP_TOKEN`; per-server `tool_timeout_sec`, `startup_timeout_sec` in `~/.codex/config.toml`.
- Long polls: `wait_s` ≤ 40 everywhere.

## 5. Package map and owners

| Package | Owner | Purpose |
|---|---|---|
| `internal/core` | done | shared types/interfaces (`core.go`) |
| `internal/session`, `internal/oai`, `internal/delta`, `internal/validate`, `internal/broker`, `internal/upstream`, `internal/modelport`, `test/norma`, `test/fakeupstream` | **A** | model port, routing, broker, views |
| `internal/config`, `internal/auth`, `internal/turnlog`, `internal/artexapi`, `internal/artexdb`, `deploy/sql/brain_ro.sql` | **B** | config, identity/grants, audit store, ARTEX REST + read-only DB |
| `internal/mcpserver`, `internal/events`, `internal/review`, `internal/status`, `cmd/artex-mcp`, `test/fakeagent`, `docs/clients/*`, `deploy/*` (except sql), `Dockerfile`, `Makefile`, `README.md` | **C** | MCP surface, CLI, deployment |
| `lab/*`, `test/e2e` | **D** | Docker-in-Docker lab and end-to-end tests |

## 6. Behaviour decisions not spelled out in the plan

1. **Route resolution** for each model-port request: (a) parse `X-Artex-Session`; (b) per-task, per-role override from brain_route; (c) the request's `model`: `agent`/`agent:<label>` → agent route for roles in `routing.agent_roles` that say `agent` (compactor and btw default to `upstream`), `upstream` or anything else → upstream (rewrite `model` to `upstream.model`); (d) fallback upstream.
2. **Task binding.** Agent routes require a task: session `exp<E>-…` resolved through `core.TaskResolver`. Unknown task, `conv-…` or a missing header on an agent route → 503 before routing. Upstream routes may pass through without a task (TurnRecord.TaskID 0). `conntest-…` on an agent route is answered locally with a short synthetic completion (outcome `local`); on an upstream route it passes through.
3. **Addressed access.** A turn whose effective route is `agent:<label>` calls `Access.GrantAuto(principal(label), task, [session, review], "addressed")` before the attach check. Unknown label → 503.
4. **Eligibility** for a turn: principal holds `session` on the task, and matches the label when the route names one.
5. **Attach check at registration.** If no eligible principal polled `brain_next` (for this task or unfiltered) within `attach_window`, and no task creation is in flight (`broker.NoteCreating(principal)`/`DoneCreating(principal, taskID)` around `artex_task_create`), apply `on_absent` immediately. Otherwise wait up to `attach_timeout` for a claim, re-evaluating eligibility whenever access or attachment changes.
6. **on_absent=fail** → HTTP 503 with `{"error":{"message":"artex-mcp: no agent for task 12 role planner","type":"agent_unavailable"}}` (Norma retries 503 three times; ARTEX moves to the next profile in the task's chain after 3 failed calls in a row on this one).
7. **Leases** are on sessions, not turns. While a session is leased, its new turns are claimed by the holder immediately (headers commit at once). Lease TTL 5 min, refreshed by every brain call of the holder; expiry returns the session to the queue with the pending turn intact.
8. **Passthrough:** replace `Authorization` with the upstream key, strip `X-Artex-Session`, rewrite `model`, copy status, headers and body back unchanged with flushing; parse usage from the stream (or JSON) for the TurnRecord only.
9. **Tool list:** register `artex_sql` only when `review.sql_enabled` is true (default false) and `artex_transcript` only when `artex.transcripts_dir` is set. Everything else is always registered; authorization is per call.
10. **Errors to MCP clients** are one line naming the next step; never include upstream or ARTEX error bodies verbatim beyond a short status summary.
