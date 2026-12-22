# Part D brief: end-to-end proof in artex-lab

Read first: `docs/BUILD-SPEC.md` §0 (binding), `lab/README.md`, `docs/PART-C-BRIEF.md`, `README.md`, `~/artexv2/implementation-plan.md` §3–§3.1 (isolation rules, binding), §8 Phases 0–4 "Done when", §9.2–§9.3 (E1–E9).

## Safety (binding, same as the lab build)

- On the host Docker daemon touch only the `artex-lab` container and `artex-lab-*` volumes, through `lab/artex-lab.sh` or `docker exec artex-lab …`. Never run compose or builds on the host daemon, never prune anything outside the lab, never mount the host Docker socket.
- The model port (8790) is never published outside the lab's inner network; MCP stays on host loopback `127.0.0.1:8795`.
- Offline only: the upstream is `test/fakeupstream` running inside the lab. No real provider keys, no real targets: the only target is a small HTTP service you run inside the lab (`lab/target`).
- Secrets live only in `lab/.env` and the setup state directory (0600), never in reports, logs, test output or fixtures. Do not commit.

## Deliverables

1. **Header check, two parts (Phase 0).** (a) In-process: a separate Go module `test/headercheck` (own `go.mod`, `replace github.com/Autumn-27/artex => /home/kali/artexv2` plus ARTEX's Norma replace; `go mod tidy` is allowed in that module only) that builds an ARTEX provider through `agent.Config.NewProvider()` for a profile with `session_header_key=X-Artex-Session` and asserts the header and the session id formats arrive at an `httptest` server for goals/planner/worker/main/compactor sessions. (b) Live: in the lab, the turn log/status shows ARTEX's real session ids arriving at the model port.
2. **Lab wiring.** Build the artex-mcp image and the fake upstream inside the lab (`deploy/docker-compose.dev.yml`), run `artex-mcp setup apply` against the lab ARTEX, then `setup verify`. Add `lab/target` (tiny HTTP service with a page whose body contains a unique marker) and whatever ARTEX scope/egress settings are needed for the worker to reach it through the egress proxy (read ARTEX's scope/intercept/egress code; do not weaken the sandbox globally).
3. **E2E suite** `test/e2e` (build tag `e2e`, run from the host against `127.0.0.1:8795` and the ARTEX API on `127.0.0.1:8797` with the lab admin from `lab/.env`), driven by `test/fakeagent`: E1–E9 exactly as the plan's §9.3 table. For E6 the test acts as the human and approves through the ARTEX API (the MCP itself never approves). For E8 the test creates the task through the ARTEX API as the UI would and switches the profile with `PUT /api/tasks/{id}/llm`.
4. **Setup rollback test:** apply → verify → rollback → resources gone → apply again (idempotent).
5. **Hygiene checks:** a task credential containing a unique canary password; after E1 the canary must not appear in artex-mcp logs, the turn log database files, the setup manifest or any MCP error text (it may appear in brain views, which is intended). `docker inspect` (inside the lab) confirms the artex-mcp container runs non-root with a read-only root filesystem, all capabilities dropped and `no-new-privileges`.
6. `make e2e` and `make compat` targets (compat: rebuild against ARTEX `main` and Norma, run N1–N12 and E1).

Fix bugs you find in any package, with a regression test for each, and list them in the report. Keep `gofmt`, `go vet ./...`, `go test -race ./...` clean.

Final report (under 70 lines): what passed (E1–E9, header check, rollback, hygiene, hardening) with evidence, timings, bugs found and fixed, anything not verified and why, how to rerun.

## Notes from part C2 (read before starting)

- `lab/artex-lab.sh sync` now copies this repo to `/lab/artex-mcp` and prepares `/lab/mcp/{config,state}` (owned by UID 65532); new subcommands `mcp` and `mcp-setup`. Follow "artex-mcp in the lab" in `lab/README.md`. Nothing has been built or run under Docker yet: you are the first to run it, so expect to fix the overlay, Dockerfile or script.
- The lab upstream is `test/labupstream` (a binary; `test/fakeupstream` is a test library). It answers every completion with "ok". E2 (workers on the upstream) needs scripted replies that make ARTEX's worker run a `Bash curl` against `lab/target` and `record_fact`: extend `labupstream` with a scripted mode keyed on the session role/request, keeping the "ok" default.
- `setup apply` takes two passes: ARTEX resolves a profile's host when the profile is saved, so the first pass stops at the profiles until artex-mcp is running; start artex-mcp, then apply again.
- `ARTEX_LLM_PRIVATE_ENDPOINTS=artex-mcp:8790` must stay set on the panel: ARTEX checks it on every model call.
- `artex-mcp check` needs the server's secrets: run it inside the artex-mcp container.
- `artex_task_create` gains `brain: self|self_then_upstream|upstream|default` (being added now); E9 uses `brain: "self"`, plus an explicit `llm_profile_ids` naming another agent's profile for the refusal.
- An agent skill ships in `skills/artex` with `artex-mcp skill install`; include a check that `artex-mcp skill export` works in the built image (no client installs).
