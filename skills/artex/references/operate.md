# Operating ARTEX tasks

## Creating a task: `artex_task_create`

Creating a task needs the create-tasks permission on your token. Without it the call fails with:

```
access denied: you do not have the create-tasks permission (set it with `artex-mcp token grant --create-tasks`)
```

| Field | Notes |
|---|---|
| `name` | Required. A short name. |
| `goal` | Required. Name the exact targets here or in `description`. |
| `description` | Longer scope and rules. |
| `brain` | Picks the task's LLM chain; see the next table. Cannot be combined with `llm_profile_ids`. |
| `llm_profile_ids` | An explicit profile chain. It may hold only your own agent profile and non-agent profiles. |
| `timeout_seconds` | 0 or left out means no timeout. ARTEX refuses `extend` on such a task, so set one. |
| `task_mode` | `goal` (ARTEX's default) or `coverage`. |
| `target_gate` | `true` makes ARTEX hold new asset targets for human approval. ARTEX's default is on only for scoped tasks (`company_ids`), off otherwise. |
| `company_ids` | Links ARTEX company scope. |
| `turbo` | Makes ARTEX approve its own approval requests. Refused unless the operator set `operate.allow_turbo`; do not ask for it. ARTEX turns turbo on when the field is missing, so artex-mcp always sends it, as `false` unless allowed. |

How each `brain` value sets the chain:

| `brain` | Chain | Where the turns go |
|---|---|---|
| `self` | Your profile (model `agent:<label>`) | Goals, planner, worker and mainagent turns come to you. |
| `self_then_upstream` | Your profile, then the upstream profile (model `upstream`) | Turns come to you. With the default `on_absent: fail`, a turn that finds you absent gets HTTP 503; ARTEX retries it, and after 3 failed calls in a row on your profile it moves to the upstream profile. |
| `upstream` | Only the upstream profile | Turns go to the upstream model, until you route roles to yourself with `brain_route`. |
| `default`, or left out | ARTEX's default chain | Turns reach you only if that chain uses an artex-mcp profile. |

The server resolves `brain` before it creates anything. If a profile is missing, it creates no task and tells you to run `artex-mcp setup apply --labels <label>`. `brain_status` shows your profile: `your ARTEX profile: #<id> (agent:<label>)`.

On success the result reads:

```
created task #<id> "<name>" (turbo false, LLM chain #a → #b). You now hold session, review and operator access. <next step>
```

If the result says instead that artex-mcp could not store your access, the task exists and runs, but you cannot serve, read or operate it. Do not create it again: give the human the `artex-mcp token grant` command the result names.

ARTEX starts the goals role as soon as the task exists. If the task's turns come to you:

1. Call `brain_next` shortly before you create the task.
2. Call `brain_next(wait_s=40)` again right after.

That way the first turn waits for you (see "Being present" in [serving.md](serving.md)).

### Wording the goal

ARTEX's goals role registers as scope only the targets that the goal or description names explicitly:

- a URL or host gives that full hostname;
- a bare root domain, or the words "all subdomains", gives the whole domain;
- an IP or CIDR gives exactly that.

It turns the rules you state ("no brute forcing", "read-only", "do not touch admin.example.test") into allow and deny constraints. A good goal is the result you want, not the steps to get there:

```json
{"name": "orders-idor", "goal": "Determine whether a logged-in user can read another user's orders on https://app.example.test/api/orders", "description": "No brute forcing. Read-only: do not modify or delete data.", "timeout_seconds": 7200, "brain": "self_then_upstream"}
```

## Steering

These tools need the operator grant. You hold it on tasks you created.

### `artex_chat(task, message)` or `artex_chat(task, stop=true)`

This talks to the task's main agent. The main agent can:

- read the graph;
- add intents and hints;
- steer running workers.

Possible results:

- `message accepted by the main agent (mode <mode>)`;
- `main agent (rule mode): <reply>`.

If the mainagent role is routed to you, your message comes back to you as a mainagent turn.

### `artex_control(task, action, …)`

| `action` | Arguments | Result |
|---|---|---|
| `pause`, `resume` | none | `task N: status S (paused=… queued=…)` |
| `wake_planner` | none | `task N planner woken (status S)`. Use it after you change goals or answer an intent while `artex_task` shows `planner: stalled` or `planner: waiting`. |
| `extend` | `seconds` 1..3600 | `extended task N by Xs (remaining Ys)`. Refused for a task with no timeout. |
| `pause_intent`, `resume_intent` | `intent` | `intent I → <state> (deleted=…)` |
| `cancel_intent` | `intent`, `reason`, `mode` `soft` or `hard` | `intent I → <state> (deleted=…)` |
| `rerun_intent` | `intent` | Reopens a blocked, exhausted or stopped intent. |
| `rerun_blocked` | none | `reopened N blocked intent(s)` |
| `message_intent` | `intent`, `message` (up to 4,000 characters) | Delivers a message to an intent; this is how a worker's `ask_operator` question is answered. Result: `message delivered to intent I (accepted=…)`. |

Answer an `ask_operator` question only when the task's own instructions settle it, such as stated scope or declared test accounts. Anything that needs a human decision goes to the human.

### `artex_goal(task, action, …)`

- `add` takes `text` and an optional `vulnclass`.
- `edit` takes `goal`, `text` and an optional `vulnclass`. Without `vulnclass` the goal keeps its class; the result names it: `edited goal #G (vulnclass IDOR)`.
- `waive` and `delete` take `goal` and `reason`. They are refused unless the operator set `operate.allow_goal_waive_delete`, because a waived goal counts as settled without proof.

### `artex_finding(finding, action, task?)`

- `deepen` takes `description`. It queues a new intent from the finding: `queued a deepen intent #I for finding #F`.
- `retest` takes `notes`: `started a retest of finding #F`.
- `set_status` takes `status`. It is refused unless the operator set `operate.allow_finding_status`.
- If you hold a wildcard grant, also pass `task`.

## Watching

### `artex_events(task, cursor?, wait_s?)`

The output starts with a status line:

```
status: <status> · observed <time> · source <source>
note: <note>
task: <status> · goals <met>/<total> · findings <n> · in-flight <n>
intents changed (<n>):
  #<id> <state>
activity (<n>):
  #<id> <kind> <tool>[ ERROR] <summary>
cursor: <opaque>
```

The `note`, `intents changed` and `activity` parts appear only when they have content. An `ok` poll with no new rows says `activity: none new`, and a `stale` result has no `task` line.

What each status means:

| Status | Meaning | What to do |
|---|---|---|
| `baseline` | The call had no cursor. It returns at once with the current state and a cursor. Earlier activity is not replayed. | Use `artex_activity` for history. |
| `ok` | New activity or state change since your cursor. After `wait_s` with nothing new, the note reads `no new activity or state change in this interval`. | Keep polling with the new cursor. |
| `resync` | The cursor did not verify for you and this task, so you got a new baseline. Cursors are bound to your token and the task, and do not survive a server restart. Events in between may be missing. | Fill the gap with `artex_activity`. |
| `stale` | ARTEX could not be read this poll: its activity, or the task and intent state. The cursor is unchanged, and this is not an empty interval: activity read in this poll comes again with the next. | Poll again. |

Other limits:

- A poll returns at most 200 activity rows, and only as many as fit in one result. `(more available; poll again)` means there are more; when rows were held back to fit, the note says how many. The cursor always continues right after the last row shown, so the next poll brings the rest.
- Intent states are sampled, so fast changes can merge into one. They cover the newest 200 intents; for a task with more, the note says `intent states cover the newest 200 of <n> intents`, and a change to an older intent is not reported.

### Other ways to look

- `artex_task(task, sections?)` is the dossier.
  - Default sections: `status`, `goals`, `intents`, `findings`, `approvals`, `routes`. Add `llm` and `coverage` by name.
  - The status lines read `status: … · goals a/b · in-flight n · turbo … · mode …`, `findings: …`, `tokens: …` and `planner: <state> — <reason>`.
  - A section ARTEX did not answer reads `<section>: unavailable (<reason>)`: it is missing, not empty. `intents (the newest 100; more not shown)` or `intents (states of the newest 100 of <n>)` means the task has more intents than listed.
- `artex_tasks(query?, status?)` lists tasks you hold a grant on. `status` is one of `created`, `running`, `paused`, `done`, `failed`.
- `brain_status` shows connectivity (`health: ARTEX=ok db=ok`; `db` is a live check of the read-only database, at most 15 seconds old), your ARTEX profile, attached labels, active leases, pending turns, routes and the sessions pinned to the upstream by `brain_release(to="upstream")`.

## Gates the human controls

| What | Why it is refused | Who can change it |
|---|---|---|
| `turbo: true` on `artex_task_create` | It auto-approves ARTEX approvals. | Operator config `operate.allow_turbo` |
| `artex_finding` with `set_status` | ARTEX keeps finding-status changes with humans. | `operate.allow_finding_status` |
| `artex_goal` with `waive` or `delete` | A waived goal counts as settled without proof. | `operate.allow_goal_waive_delete` |
| ARTEX approvals | Human-only, always. No artex-mcp tool decides one. | — |
| New hosts behind `target_gate` and `network_access` | A human approves them in ARTEX. | — |

Pending approvals show in three places:

- `artex_task` counts them under `pending approvals: n` and lists the newest 100 (`#id tool (agent x) — human decision only`);
- `artex_review` flags them;
- a served turn shows `waiting_on: approval #<id>`.

When you meet one, report it to the human and wait. Do not find another way around a refusal.
