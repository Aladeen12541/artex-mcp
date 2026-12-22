# Troubleshooting

The messages below are the ones artex-mcp actually returns. `%d`-style placeholders are shown as `<n>`. Most messages already name the next step; follow it.

## Connecting

| Message | Cause | Fix |
|---|---|---|
| HTTP 400 `a Bearer token is required` | The `Authorization` header is missing or malformed, or the token is empty. | Send `Authorization: Bearer <token>`. If the token comes from an environment variable, check that it is set to a non-empty value where the client runs. |
| HTTP 400 `oauth error: unknown token` | artex-mcp does not know that token. Claude Code also sends `${ARTEX_MCP_TOKEN}` literally when that variable is unset. | Set the variable before starting the client, or ask the operator for a token. `artex-mcp token list` shows the labels. |
| HTTP 403 `forbidden origin` | The client sent an `Origin` header that is not in `mcp.allowed_origins`. | The operator adds the origin. |
| `authentication required: the token is unknown or was revoked; reconnect with a valid token` | The token was revoked after you connected. | Get a new token and reconnect. |
| `the ARTEX request failed; check brain_status for connectivity` | ARTEX did not answer, or its answer could not be read. | `brain_status` shows `health: ARTEX=… db=…`. Retry when ARTEX is back. |

## Access

| Message | Fix |
|---|---|
| `a valid task id is required` | Pass a positive `task`. |
| `access denied: you do not hold review access on task <n> (ask an operator to route an agent to it or run `token grant`)` | Ask for a grant, or route the task's turns to your label. |
| `access denied: you do not hold session access on task <n>` / `… on this task` | You may not serve this task. You get session access by creating the task, when ARTEX addresses a turn to your label, or through `token grant`. |
| `access denied: you do not hold operator access on task <n> …` | Only the task's creator or an explicit grant may operate it. `brain_route` needs this grant too. |
| `access denied: this session is addressed to agent "<label>"` | The turn is for another label. Leave it. |
| `access denied: you do not have the create-tasks permission (set it with `artex-mcp token grant --create-tasks`)` | Ask the operator for the permission. |
| `no tasks match (and you may only see tasks you hold a grant on)` | This is `artex_tasks` with nothing visible to you. It is not an error. |

## Creating tasks

| Message | Fix |
|---|---|
| `brain and llm_profile_ids are mutually exclusive: pass one of them, not both` | Drop one of them. |
| `unknown brain "<x>" (use self, self_then_upstream, upstream, default)` | Use one of the listed values. |
| `brain=<mode> needs your ARTEX agent profile (model agent:<label>) and ARTEX has none; create it with `artex-mcp setup apply --labels <label>`` | The operator runs that command. Then check `brain_status` for `your ARTEX profile: #<id> (agent:<label>)`. |
| `brain=<mode> needs the ARTEX upstream profile (model upstream) and ARTEX has none; …` | Same: `artex-mcp setup apply`. |
| `cannot resolve brain=<mode>: the ARTEX profile list is unavailable, so no task was created; try again shortly` | Retry later. Nothing was created. |
| `llm profile <n> is unknown to ARTEX` / `… is the generic agent profile; …` / `… belongs to agent "<x>", not you; …` | Assign only your own `agent:<label>` profile, or non-agent profiles. Better: use `brain`. |
| `cannot verify llm_profile_ids right now; …` / `cannot assign llm_profile_ids: profile lookup is unavailable; …` | Retry, or leave the field out. |
| `turbo is refused: the operator has not enabled operate.allow_turbo (…)` | Create the task without `turbo`. |
| `validating "arguments": …` | The input breaks the tool's schema: an unknown field, a wrong type, or a `brain` value outside the enum. Fix the input. |
| `a task needs a goal or a description` / `timeout_seconds must not be negative` / `task_mode must be goal or coverage` | A local check rejected the input before anything was sent to ARTEX. Fix the named field. |
| `ARTEX refused (<status>): <reason>` | ARTEX rejected the task. Fix what the reason names; no task was created. |

## Serving

| Message | Cause and fix |
|---|---|
| `no claimable sessions for you right now; call brain_next again to keep polling` | Nothing is pending for you. Keep polling; each call keeps you present for 90 s, and a live lease keeps you present too. |
| `unknown session; call brain_next to find claimable sessions` | The session id is wrong, artex-mcp restarted, or the session was dropped after 50 minutes with no live turn and no lease (10 × the lease TTL). |
| `no open turn for this session; call brain_next` | Nobody is waiting on this session. Another context claimed the turn, ARTEX is still running tools after your lease expired, or the session was released to the upstream. Poll `brain_next`. |
| `session is leased by another agent; try brain_next for others` | Another token holds the lease. |
| `lease expired or not yours: call brain_claim again` | You made no call on the session for more than 5 minutes (the lease TTL), you released it, or the lease id is wrong. Call `brain_claim` when the session is listed again. |
| `turn changed: the pending turn is now turn <n> and you last saw turn <m>; call brain_wait or brain_read to see it, then reply (nothing was sent to ARTEX)` | ARTEX replaced the turn after you last saw it, so your reply was not delivered. Call `brain_wait(session, lease)`; it returns the new turn at once. Answer that turn. |
| `empty reply refused: provide text and/or tool_calls` | Send text, tool calls, or both. |
| `tool_calls[<i>] "<name>" was not offered this turn; offered: <list>` | Use a name from the list. The turn stays open. |
| `tool_calls[<i>].arguments must be a JSON object, or a string holding one` | Send `arguments` as a JSON object (preferred), or as a string that holds one. The turn stays open. |
| `brain_reply: <field> must be <shape>` / `brain_reply: "<field>" is not a brain_reply argument` / `brain_reply: session and lease are required` | Fix the named `brain_reply` field; the value you sent is not repeated. |
| `brain_reply: tool_calls[<i>].name must be a string` / `brain_reply: tool_calls[<i>] must be an object` / `brain_reply: "<field>" is not a field of tool_calls[<i>]` | Send each tool call as an object with `name` (a string) and `arguments`, and nothing else. |
| `tool_calls[<i>] "<name>": arguments are not valid JSON: …` / `… arguments must be a JSON object` | Send `arguments` as a JSON object. |
| `tool_calls[<i>] "<name>": arguments do not match schema: …` | Read `brain_tool_schema(session, ["<name>"])` and fix the arguments. Use `force: true` only when the schema itself is wrong. |
| `tool_calls[<i>] "<name>": cannot compile tool schema: …` | ARTEX sent a broken schema. `force: true` skips the schema check. |
| `brain_read: message index <i> out of range 0..<n>` / `part must be system, tools, history or message` | Fix the `brain_read` arguments. |
| `name at least one tool` | `brain_tool_schema` needs `names`. |
| `brain_release: unknown target "<x>" (use queue\|upstream)` | Use `queue` or `upstream`. |
| `unknown role "<x>"` | Roles are `goals`, `planner`, `worker`, `mainagent`, `compactor`, `btw`. |
| `brain_route: invalid route "<x>" for role "<r>" (use upstream\|agent\|agent:<label>\|default)` / `brain_route: invalid on_absent "<x>" (use upstream\|wait\|fail)` | Fix the value. |
| `running: …` that never changes | The `waiting_on:` line says why. `approval #<id>` needs a human in ARTEX. A long tool keeps running; keep calling `brain_wait`, which renews your lease each time (see "Leases" in [serving.md](serving.md)). A `note:` line says when the next turn may not come to you. |
| `YOUR TURN: ARTEX still waits for your brain_reply to this turn, which you have seen before.` | You called `brain_wait` before answering. Answer the turn shown with `brain_reply`. |
| `ended: task <n> is paused in ARTEX, so no further turn will come…` (or `done`, `failed`, `timeout`; or `intent <n> is …`) | Release the session and go back to `brain_next`. If the work resumes, its next turn is listed there. |
| `cancelled: <reason>. Your lease on this session is over; go back to brain_next.` | Nothing to release: go back to `brain_next`. The next rows give the reasons. |
| … `ARTEX disconnected and did not retry` | ARTEX dropped the request, for example because the task was paused. |
| … `ARTEX disconnected before it received your reply and did not retry` | Your reply had no effect. If ARTEX asks again, the turn is listed in `brain_next`. |
| … `this session's turns now go to the upstream provider, not to an agent` | The role's route or the task's model changed. |
| … `on_absent=fail: …` | No agent claimed the turn in time. Poll `brain_next` at least every 90 s while you hold no lease, or set `on_absent` with `brain_route`. |
| A worker's session stops after about 20 minutes | ARTEX's own run limit (`run_seconds`, 1200 by default) counts your thinking time. A human can raise it in ARTEX's agent settings. |
| ARTEX logs `artex-mcp: no agent for task <n> role <r>` (HTTP 503) | Same cause, seen from ARTEX's side. With `brain: "self_then_upstream"`, ARTEX then uses its upstream profile. |
| ARTEX logs `artex-mcp: unknown agent label <x>` (HTTP 503) | A route or profile names a label that no token has. |

## When artex-mcp stops

If artex-mcp is killed or crashes while you hold a turn, your calls fail to connect. A restart forgets every session and lease, so reconnect and go back to `brain_next`; the old session ids answer `unknown session`.

ARTEX does not switch the task to its next profile at once. It switches only after 3 consecutive failed calls on the same profile, and its planner waits 30 s, then 5 minutes, between failed rounds. Each failed call also spends about 12 s on ARTEX's own retries. So a task whose planner turn was cut off goes on with the next profile about 6 minutes after the kill (6m7s in the lab test). These delays are set inside ARTEX (its planning retry delays and its failover threshold of 3 calls), not by artex-mcp, and artex-mcp has no setting for them.

Only a profile that does not go through artex-mcp helps here, such as a direct provider profile second in the task's chain. The `upstream` profile that setup creates is served by artex-mcp too, so it fails the same way.

## Operating and observing

| Message | Fix |
|---|---|
| `action "<a>" needs an intent id` / `action "<a>" needs a goal id` | Pass `intent` or `goal`. |
| `extend needs seconds (1..3600)` / `seconds must be 1..3600` | Pass `seconds` in range. |
| `ARTEX refused (409): task has no timeout configured (timeout_seconds=0); cannot extend an unbounded task` | The task has no timeout, so there is nothing to extend. |
| `ARTEX refused (<status>): <reason>` | ARTEX rejected the call with a 4xx status, for the reason it gave. The reason is shown on one line of at most 200 characters. Without one, a 409 reads "the task or resource is busy; try again" and other statuses read their HTTP name, such as "not found". A trailing `(retry after <d>)` says when to try again. |
| `ARTEX <route> returned <status>` | ARTEX failed on its side (5xx). Its answer body is never shown. Retry later, and check `brain_status`. |
| `message is required` / `message is longer than 4000 characters` | `message_intent` needs a message of 1 to 4,000 characters. |
| `cancelling an intent needs a reason` / `mode must be soft or hard` / `a waiver needs a reason` | Add the missing argument. |
| `provide message, or stop=true` | `artex_chat` needs one of the two. |
| `set_status is refused: …` / `<waive\|delete> is refused: …` | Operator gates. Leave them to the human. |
| `set_status needs status` | Pass `status`. |
| `provide task (to list) or finding (to fetch one)` / `report=true needs a task` | Fix the `artex_findings` arguments. |
| `finding #<f> is not part of task <n> (or you cannot see it)` / `finding #<f> is not part of any task you may see; pass task=<id> if you know it` / `specify task: you hold a wildcard grant, so the finding's task must be named` | Pass the right `task`. |
| `ARTEX's traffic capture is off now: new requests are not recorded` | The exchanges listed below it were recorded earlier. To record new ones, the human turns capture on in ARTEX. |
| `that exchange was not captured for this task` | The exchange id belongs to another task, or does not exist. |
| `artex_node needs the read-only database; it is not configured. Use artex_graph (API) for node summaries` | Use `artex_graph`. |
| `<what> not found for this task` / `the read-only database read failed (<what>)` | Check the id. Otherwise the DB is unavailable; use the API-backed tools. |
| `artex_sql is disabled: …` / `unavailable: no approved read-only transcript source is configured. …` | Both are off by design. Use `artex_graph`, `artex_node` and `artex_activity`. |
| `that ARTEX call is not permitted by artex-mcp` | artex-mcp does not allow that ARTEX route. |
| `artex_events` status `resync` or `stale` | See "Watching" in [operate.md](operate.md). |
| A result ending in `… (output capped at <n> characters; narrow the query)` | Narrow the query (`kind`, `state`, `host`, `path`, `sections`, `names`). Paged lists do not end this way: they hold rows back and their cursor or `before=` continues after the last row shown. |
| `more: <n> node(s) not shown …` / `more: <n> exchange(s) not shown …` / `more: <n> session(s) not shown …` | The list is longer than one result or one ARTEX page. Narrow it as the line says. |
| `<section>: unavailable (<reason>)` in `artex_task`, or `detail: unavailable (…)` in `artex_activity` | ARTEX did not answer that part; it is missing, not empty. Call again, or check ARTEX. |
