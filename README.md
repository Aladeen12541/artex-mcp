# artex-mcp

artex-mcp connects coding agents (Codex, Claude Code, Hermes) to ARTEX, the
autonomous pentest platform. It does two jobs:

- **Control.** Agents get MCP tools to create, watch, steer and review ARTEX
  tasks.
- **Brain.** Agents can act as ARTEX's language model. ARTEX sends a role's
  model request (goals, planner, worker, main agent) to artex-mcp, an agent
  answers it, and ARTEX runs the tool calls in that answer as it would for
  any model: same scope rules, sandbox, egress policy and human approvals.

Turns that no agent serves go to one configured upstream provider
(OpenAI-compatible, for example DeepSeek), so a task never depends on an
agent being online.

ARTEX itself is not modified. artex-mcp uses ARTEX's REST API as its own ARTEX
user, an optional read-only database role, and LLM profiles that point at it.

## How it works

```
             Codex / Claude Code / Hermes
                         |
                         |  MCP over HTTP, "Authorization: Bearer amcp_..."
                         v
             host 127.0.0.1:8795/mcp
 +----------------------------- artex-mcp -----------------------------+
 |                                                                      |
 |  MCP port :8795 -----> broker <------- model port :8790 <------------+--- ARTEX panel: model
 |  tools, prompts,       pending turns,   OpenAI-compatible,           |    calls of tasks whose
 |  /status               leases, routes   compose network only         |    profile is "... (MCP)"
 |                          |                                           |
 |                          +--- turns no agent serves -----------------+---> upstream provider
 |                                                                      |
 |  turn log /data/turnlog.db (metadata only)                           |
 +-----------+-------------------------------------+--------------------+
             | REST, as ARTEX user artex-mcp        | SQL, as role artex_brain_ro
             v                                      v (read-only views)
        ARTEX panel :8787                      ARTEX Postgres
```

### One turn, step by step

1. A task in ARTEX uses the profile "Claude Code (MCP)", whose model is
   `agent:claude-code` and whose base URL is `http://artex-mcp:8790/v1`.
2. ARTEX's planner needs a completion. It calls the model port with the header
   `X-Artex-Session: exp12-planner` (task 12, planner role).
3. artex-mcp holds the response open, gives the agent labelled `claude-code`
   access to task 12, and queues the turn.
4. The agent finds the turn with `brain_next`, takes it with `brain_claim`
   (which returns ARTEX's system prompt, the tool list and the new messages),
   and answers with `brain_reply`: text, tool calls, or both. artex-mcp checks
   every tool call against the tools ARTEX offered in that request and refuses
   bad ones; the turn stays open until the agent sends a valid answer.
5. artex-mcp streams the answer to ARTEX in OpenAI format. ARTEX runs the tool
   calls (guard, sandbox, scope, approvals unchanged) and sends the next
   request with the results. The agent sees them as the result of
   `brain_reply` or `brain_wait`.
6. If no agent serves the turn, `routing.on_absent` decides: `fail` (the
   default) answers 503 so ARTEX fails over to the next profile in the
   task's chain, `upstream` hands the turn to the upstream provider, `wait`
   keeps holding it.

### Profiles and routes

`artex-mcp setup` creates these ARTEX LLM profiles:

| Profile | Model | Effect |
|---|---|---|
| "Claude Code (MCP)", "Codex (MCP)", "Hermes (MCP)": one per agent label | `agent:<label>` | goals, planner, worker and main-agent turns go to that agent; compactor and btw turns go upstream (`routing.agent_roles`) |
| "DeepSeek (via MCP)" ("Upstream (via MCP)" for other providers) | `upstream` | every turn goes to the upstream provider through artex-mcp, so it is logged and can be rerouted |

A task's routes can be changed per role with `brain_route` by an agent with
operator access on the task: for example `worker: upstream` on a task that
uses an agent profile ("hybrid": the agent plans, the upstream does the worker
runs), or `planner: agent:claude-code` on a task that uses "DeepSeek (via
MCP)". A task whose profile does not point at artex-mcp never reaches it.

## Quick start in the lab

`artex-lab` runs a full ARTEX stack on its own Docker daemon
(`lab/README.md`). artex-mcp runs next to it with a fake upstream that answers
"ok", so nothing leaves the lab.

```bash
lab/artex-lab.sh create && lab/artex-lab.sh sync && lab/artex-lab.sh up && lab/artex-lab.sh init
lab/artex-lab.sh mcp token add --config /config/config.yaml --label claude-code --create-tasks
lab/artex-lab.sh mcp-setup apply                          # stops at the profiles: expected
lab/artex-lab.sh exec docker compose --profile mcp up -d  # start artex-mcp and the fake upstream
lab/artex-lab.sh mcp-setup apply                          # creates the profiles
lab/artex-lab.sh mcp-setup verify
```

Then connect a client to `http://127.0.0.1:8795/mcp` with the token
(`docs/clients/`) and pick "Claude Code (MCP)" for a task in the ARTEX UI at
<http://127.0.0.1:8797>. `lab/README.md` ("artex-mcp in the lab") has the
details.

## Deploy next to ARTEX

`deploy/docker-compose.mcp.yml` adds artex-mcp to an existing ARTEX compose
stack. Run docker compose as root for it: compose reads the env files itself,
and they are readable only by their owners.

```bash
# 1. The image (in this repository)
make image                                     # builds artex-mcp:local

# 2. Directories for config, tokens and setup state; owner = the container user
sudo -s
export ARTEX_MCP_HOME=/srv/artex-mcp
install -d -m 0700 -o 65532 -g 65532 "$ARTEX_MCP_HOME/config" "$ARTEX_MCP_HOME/state"
install -m 0600 -o 65532 -g 65532 /path/to/artex-mcp/config.example.yaml "$ARTEX_MCP_HOME/config/config.yaml"
"${EDITOR:-vi}" "$ARTEX_MCP_HOME/config/config.yaml"   # upstream.base_url, model, api_key_env
install -m 0600 /dev/null "$ARTEX_MCP_HOME/upstream.env"
"${EDITOR:-vi}" "$ARTEX_MCP_HOME/upstream.env"         # UPSTREAM_API_KEY=<the provider's key>

# 3. Use both compose files from ARTEX's checkout. This recreates the panel
#    if its environment changed (ARTEX_LLM_PRIVATE_ENDPOINTS=artex-mcp:8790).
cd /path/to/artex
export COMPOSE_FILE=docker-compose.yml:/path/to/artex-mcp/deploy/docker-compose.mcp.yml
docker compose up -d artex

# 4. One token per agent; each is printed once
docker compose run --rm artex-mcp-admin token add --config /config/config.yaml --label claude-code --create-tasks
docker compose run --rm artex-mcp-admin token add --config /config/config.yaml --label codex
docker compose run --rm artex-mcp-admin token add --config /config/config.yaml --label hermes

# 5. Setup, first pass: env file, service user, read-only role. It stops at
#    the profiles because artex-mcp is not running yet.
ARTEX_ADMIN_USER=admin                        # your ARTEX admin's username
printf 'ARTEX admin password: '; read -rs ARTEX_ADMIN_PASSWORD; echo; export ARTEX_ADMIN_PASSWORD
mcp_setup() {
  docker compose run --rm artex-mcp-admin setup "$1" --config /config/config.yaml --state-dir /state \
    --admin-dsn-env ARTEX_MCP_ADMIN_DSN --admin-user "$ARTEX_ADMIN_USER" --admin-pass-env ARTEX_ADMIN_PASSWORD
}
mcp_setup preview
mcp_setup apply

# 6. Start artex-mcp, then finish and check setup
docker compose up -d artex-mcp
mcp_setup apply
mcp_setup verify
docker compose exec -T artex-mcp /artex-mcp check --config /config/config.yaml
```

`artex-mcp-admin` takes the Postgres owner's credentials from ARTEX's `.env`
(`POSTGRES_USER`, `POSTGRES_PASSWORD`, `POSTGRES_DB`) and builds
`ARTEX_MCP_ADMIN_DSN` from them; a password containing `'` or `\` does not fit
that DSN, so set the variable by hand in that case. If ARTEX's `.env` already
sets `ARTEX_LLM_PRIVATE_ENDPOINTS`, add `artex-mcp:8790` to its
comma-separated list.

What the overlay does: artex-mcp joins the stack's default network next to the
panel; the model port (8790) is not published; the MCP port is published on
`127.0.0.1:8795` only; `config/` is mounted read-only as a directory (token
commands replace `tokens.yaml`, and the server reloads it within 2 seconds);
the turn log lives in the named volume `artex-mcp-data`; the container runs as
UID 65532 with a read-only root filesystem, `cap_drop: [ALL]` and
`no-new-privileges`. ARTEX's transcripts are not mounted.

## Configuration

`config.example.yaml` lists every key with its default and a comment. Only
`upstream.base_url` and `upstream.model` are required; unknown keys are
errors. The settings people change most:

| Key | Default | What it does |
|---|---|---|
| `artex.url` | `http://artex:8787` | the ARTEX panel as artex-mcp reaches it |
| `artex.ro_dsn_env` | `ARTEX_MCP_RO_DSN` | env var with the read-only DSN; `""` runs without the database |
| `upstream.base_url`, `upstream.model`, `upstream.api_key_env` | none, none, `""` | the provider for turns no agent serves |
| `routing.on_absent` | `fail` | what an unserved agent turn does: `fail`, `upstream` or `wait` |
| `routing.attach_window`, `routing.attach_timeout` | `90s`, `120s` | how recently an agent must have polled, and how long a turn waits for a claim |
| `routing.agent_roles` | compactor and btw `upstream`, others `agent` | which roles an agent profile may send to agents |
| `brain.lease_ttl` | `5m` | how long a claimed session stays with its agent without a call |
| `operate.allow_*` | all `false` | turbo, finding status changes, goal waive/delete |
| `review.sql_enabled` | `false` | the `artex_sql` tool; leave it off (see Security model) |
| `turnlog.retention` | `30d` | how long turn and decision metadata is kept |

Secrets never go in the file. `artex.password_env`, `artex.ro_dsn_env`,
`model_port.api_key_env` and `upstream.api_key_env` name environment
variables. `setup apply` generates the first three into
`<state dir>/artex-mcp.env`; the upstream key is yours to provide.

## Tokens and access

Each agent gets its own token, tied to a label. Tokens start with `amcp_`, are
shown once, and only their SHA-256 digests are stored (`tokens.yaml`, mode
0600). Run these through `artex-mcp-admin` (or `lab/artex-lab.sh mcp ...`):

```bash
artex-mcp token add     --config /config/config.yaml --label codex [--create-tasks]
artex-mcp token list    --config /config/config.yaml
artex-mcp token revoke  --config /config/config.yaml --label codex
artex-mcp token grant   --config /config/config.yaml --label codex --task 12 review,operator
artex-mcp token ungrant --config /config/config.yaml --label codex --task 12 operator
```

An agent sees and touches only tasks it holds a grant on. Grants are
`session` (serve the task's turns addressed to it), `review` (read everything
ARTEX recorded for the task), `operator` (pause, resume, steer, add goals) and
`transcript`. Most grants are automatic:

- **The ARTEX profile you pick is the permission.** When a task uses "Codex
  (MCP)", the next turn ARTEX sends with model `agent:codex` gives `codex`
  session and review access to that task. Only ARTEX can reach the model
  port, so this access can only come from a choice made in ARTEX.
- **Creators own their tasks.** An agent allowed to create tasks
  (`--create-tasks`) gets session, review and operator access to each task it
  creates with `artex_task_create`. It may put only its own agent profile, or
  profiles that are not agent profiles, in the task's chain; `brain: "self"`
  (or `"self_then_upstream"`) picks its own profile without knowing the id.
- **Anything else** is an explicit `token grant` by an administrator.

To take access away, switch the task to another profile in ARTEX (no new turns
go to the agent) or revoke the agent's token (all its access ends within
seconds). `token ungrant` alone does not stop an agent whose profile the task
still uses: its next addressed turn grants session and review again.

## Security model

- **Two ports.** The model port is for ARTEX only: it is never published,
  and every request needs the model-port key that setup stores in the
  profiles. The MCP port is published on host loopback, needs a per-agent
  bearer token, answers 400 to a missing or unknown token (not 401 or 403,
  which some clients treat as an OAuth challenge or cache), and answers 403 to
  any browser `Origin` not listed in `mcp.allowed_origins`.
- **Per-task authorization on every call.** Each tool resolves the task on
  the server side and checks the caller's grant before doing anything,
  again after long waits, and records the allow or deny decision. Lists,
  counts and `/status` show only the caller's tasks. A label, lease id or
  cursor never carries authority by itself.
- **ARTEX does the work.** Every tool call an agent submits as the brain is
  executed by ARTEX: its guard, target gate, egress proxy, sandbox and
  approval rules apply exactly as they do for any model. Approvals stay
  human-only: no tool can approve or deny one. Turbo (auto-approve),
  finding status changes and goal waive/delete are refused unless enabled in
  `operate` and the caller has operator access.
- **A narrow ARTEX identity.** artex-mcp logs in as its own ARTEX user
  (`artex-mcp`), so its actions are attributed in ARTEX's audit trail, and it
  calls only an allowlist of ARTEX routes: no settings, users, file manager,
  traffic replay or free-form passthrough. ARTEX has no roles, so that user
  can do what any ARTEX user can; its password is kept only in the env file
  (0600) and the container's environment.
- **Read-only database role.** `artex_brain_ro` may `SELECT` from the
  `brain_ro` views and nothing else (no sealed columns, users, sessions or
  auth settings), with read-only transactions, a 5 s statement timeout and at
  most 4 connections. `artex_sql` stays off: the views span all tasks, so raw
  SQL could not be limited to the caller's tasks.
- **What the agent's client must do.** artex-mcp cannot see what an agent does
  with its own tools. A context that serves sessions must not run its own
  shell, web or file tools against targets: such traffic is outside ARTEX's
  scope rules and recording. Each client guide shows how to serve from a
  context without those tools.
- **Data.** Target data that ARTEX's tools return reaches the serving agent,
  as it reaches DeepSeek today, including test credentials in a task. The
  turn log stores metadata only (ids, codes, timings, token counts), mode
  0600 in an owner-only directory, for 30 days by default. A tool call
  refused before any tool runs (an unknown tool, or arguments that fail the
  tool's schema) is recorded too, as a deny with the category
  (`unknown_tool`, `invalid_arguments`) and the JSON pointer of the argument
  at fault, never the arguments or the error text. Logs use
  allowlisted fields and never contain message bodies, tool arguments,
  tokens or credentials. Setup never prints the secrets it generates; the
  ARTEX admin password and the Postgres admin DSN come from the environment
  and are never stored.
- **Container.** Static binary on distroless, UID 65532, read-only root
  filesystem, no capabilities, `no-new-privileges`, no shell. ARTEX's
  transcripts are not mounted, so `artex_transcript` is off.

## Setup and rollback

`artex-mcp setup preview|apply|rollback|verify` provisions what artex-mcp
needs in ARTEX and records it in a state directory (`--state-dir`, mode
0700):

| Step | What it creates |
|---|---|
| env file | `artex-mcp.env` (0600): `ARTEX_MCP_PASSWORD`, `MODEL_PORT_KEY`, `ARTEX_MCP_RO_DSN` (names from the config), generated once and kept |
| service user | the ARTEX user `artex-mcp` (inserted with the admin DSN, as ARTEX's own `CreateUser` does) |
| read-only role | role `artex_brain_ro` and the `brain_ro` views (skipped when `artex.ro_dsn_env` is `""`) |
| profiles | one "<Label> (MCP)" per agent label (`--labels a,b`, default: every token) and "DeepSeek (via MCP)"; all excluded from ARTEX's failover pool, with header `X-Artex-Session` and the model-port key |
| profiles file | `profiles.json`: profile id, name, model and label |

- **Preview** shows what apply would do and changes nothing.
- **Apply** writes `manifest.json` (0600, fsynced) before each step, so an
  interrupted run knows what it started. It records what identifies each
  resource: the ARTEX user's id, the read-only role's OID, and a SHA-256 of
  each file it writes.
  Running it again is safe: finished steps are kept, new labels get
  profiles. It refuses to touch anything it did not create, and checks
  before it changes anything: an existing user, role or profile name, an
  `artex-mcp.env` or `profiles.json` not in its manifest (or changed since
  setup wrote it), or a user or role replaced under the same name (another
  id or OID), is reported as a CONFLICT and nothing changes. A new file is
  created without ever replacing one that appears meanwhile.
- **ARTEX checks a profile's URL when it is saved.** The host must resolve,
  and a private address must be listed in `ARTEX_LLM_PRIVATE_ENDPOINTS`.
  That is why the first apply stops at the profiles: start artex-mcp with
  the env file, then apply again. ARTEX checks the same list on every model
  call, so the variable must stay set.
- **Verify** logs in as the service user, checks that the read-only role can
  read the views and cannot write, and that each profile still has the right
  model, base URL, header and key. It lists the profile ids; agents normally
  choose with `artex_task_create`'s `brain` option and need ids only for an
  explicit `llm_profile_ids` chain.
- **Rollback** does not stop artex-mcp: stop it first
  (`docker compose stop artex-mcp`). It undoes the steps in reverse order,
  removing only what the manifest says setup created and only while it is
  still what setup made, and needs the admin DSN and ARTEX admin credentials
  like apply:
  - the ARTEX user is deleted only if both its id and its name still match;
  - the read-only role is dropped only if its OID still matches, checked in
    the transaction that drops it;
  - a file is deleted only if its SHA-256 still matches;
  - a profile is deleted only if its name and every setting setup gave it
    that ARTEX shows (format, model, base URL, streaming, failover pool,
    session header, session recovery, prompt cache key, key hint) still
    match.

  Anything else is left in place and listed with the reason (`left …` lines
  and a "Left in place" block); rollback still succeeds. Setup then no longer
  manages those resources: `manifest.json` keeps them under `released`, so a
  second rollback leaves them alone, and you delete them yourself if they
  should go (a role with `deploy/sql/brain_ro_drop.sql`). A manifest written
  by an older artex-mcp records no user id, role OID or checksums, so
  rollback keeps the user, the role and both files; run `setup apply` once
  first and it records them (it proves the user by its password, the role
  by logging in with the env file's read-only DSN, and the files by their
  content). If one of the profiles is ARTEX's active
  (default) profile, activate another one first: ARTEX refuses to delete the
  active profile. Tasks that use a deleted profile lose it from their chain.

## Clients

- [Claude Code](docs/clients/claude-code.md)
- [Codex](docs/clients/codex.md)
- [Hermes](docs/clients/hermes.md)

Every client uses the same 23 tools (25 with `artex_sql` and
`artex_transcript` enabled) and 4 prompts (`drive`, `serve_session`,
`review`, `new_task`). Long polls (`wait_s`) are capped at 40 seconds, so
every call returns within the clients' default timeouts.

All three clients passed the end-to-end check (plan §9.4) on 2026-12-21:
Claude Code 2.1.354, Codex 0.179.0 and Hermes v1.0.8. Each guide ends with
its result and that client's gaps. Codex needs
`default_tools_approval_mode = "approve"` for the artex server. Hermes needs
the token in the profile's `.env`.

## Agent skill

The binary embeds an agent skill, `skills/artex`, for Claude Code, Codex and
Hermes. It teaches an agent to drive ARTEX through these tools and to serve as
its brain. [docs/skill.md](docs/skill.md) covers what it contains, where each
client reads it and how reinstalls treat your edits.

```sh
artex-mcp skill install --client all                    # per user, for all three clients
artex-mcp skill install --client codex --scope project  # into the current repository
artex-mcp skill uninstall --client all
artex-mcp skill export --format claude-plugin --out ./artex-plugin  # then: claude --plugin-dir ./artex-plugin
```

## Troubleshooting

- **`setup apply` says ARTEX refused profile ...** with "failed to resolve
  endpoint host": artex-mcp is not running (Docker DNS resolves running
  containers only). With "not allowed": `ARTEX_LLM_PRIVATE_ENDPOINTS` on the
  ARTEX panel does not list `artex-mcp:8790`; set it and recreate the panel
  (`docker compose up -d artex`).
- **artex-mcp exits with "environment variables not set"**: the env file is
  missing or the variable names in config.yaml changed. Run `setup apply`,
  then `docker compose up -d artex-mcp`.
- **The client says it cannot authenticate, or gets HTTP 400**: the token is
  missing, mistyped or revoked. `token list` shows the labels; make a new one
  with `token revoke` and `token add`. Each client shows this differently:
  - **Claude Code** marks `artex` as failed with `oauth error: unknown token`.
    Re-authenticating with `/mcp` does not help.
  - **Codex** starts without the artex tools and logs `MCP server
    unavailable ... HTTP response error`.
  - **Hermes** fails each call with `Server returned an error response`.
- **HTTP 403 "forbidden origin"**: a browser-based client sent an `Origin`
  header. Add that origin to `mcp.allowed_origins`.
- **ARTEX reports 503 `agent_unavailable`**: no agent with access polled
  `brain_next` within `routing.attach_window`, or none claimed the turn within
  `routing.attach_timeout`. A turn whose lease expired, or that was released
  to the queue, waits `routing.attach_timeout` again; with `on_absent: fail`
  ARTEX then sees the open stream end with an error instead of a 503. Start
  serving, set `on_absent: upstream` for the task with `brain_route`, or put
  a direct provider profile second in the task's chain so ARTEX fails over.
- **artex-mcp was killed or crashed, and ARTEX took about 6 minutes to move
  the task to its next profile**: that delay is ARTEX's, not artex-mcp's.
  ARTEX moves a task to the next profile in its chain only after 3
  consecutive failed calls on one profile (`llmFailStreakThreshold` in
  ARTEX's `server/task_llm.go`). Its planner waits 30 s, then 5 minutes,
  between failed rounds (`PlanningRetryDelay`, `db/planner_progress.go`), and
  each failed call spends about 12 s on ARTEX's own connect and stream
  retries. In the lab test (E5) a task whose planner turn was cut off went on
  with a direct profile 6m7s after the kill. artex-mcp has no setting for
  these delays. Only a profile that does not go through artex-mcp helps: the
  `upstream` profile setup creates is served by artex-mcp too. Start
  artex-mcp again (`docker compose up -d artex-mcp`); a restart forgets every
  session and lease, so agents reconnect and go back to `brain_next`.
- **A tool says the task is not found or not permitted**: the agent has no
  grant on it. Pick the agent's profile for the task in ARTEX, or grant it
  with `token grant`.
- **`brain_reply` refuses a tool call**: the error names the tools ARTEX
  offered in this turn, or the schema problem. Fix the call and reply again;
  the turn stays open. `force: true` skips schema validation (not the tool
  name check).
- **Is anything happening?** `brain_status` from a client;
  `curl -sS -H @<(printf 'Authorization: Bearer %s\n' "$ARTEX_MCP_TOKEN") http://127.0.0.1:8795/status.json`
  (the token's tasks only; the header is read from a pipe, so the token stays
  out of the process list); `docker compose logs artex-mcp`. The health's
  `db_ok` is a live check of the read-only database: a ping that waits at
  most 1 s, made at `db_checked_at` and reused for at most 15 s.

## Development

```bash
make            # gofmt check, go vet, go test -race, build bin/artex-mcp
make test       # go test -race ./...
make image      # docker build -t artex-mcp:local .
ARTEX_MCP_TEST_PG_DSN='host=... user=... dbname=... password=...' make test-integration
```

The integration tests need a scratch PostgreSQL loaded with ARTEX's schema;
they create and drop the read-only role and a test user. Unit tests use no
network and no Docker. The plan and doctrine behind this repository are in
`~/artexv2` (`implementation-plan.md`, `doctrine.md`); `docs/BUILD-SPEC.md`
records the verified ARTEX, Norma, SDK and client facts it relies on.
