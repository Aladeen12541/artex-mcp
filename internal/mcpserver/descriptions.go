package mcpserver

// Tool descriptions (doctrine §19.2). They are hints to the model; keep them
// short and action-oriented.
const (
	descBrainStatus     = "Server health, your own ARTEX agent profile, agents attached by label, the route map, pending model-port turns and sessions pinned to the upstream, for your tasks."
	descBrainRoute      = "Set a task's per-role routes (goals|planner|worker|mainagent|compactor|btw → upstream|agent|agent:<label>|default) and its on_absent fallback. Turns that no agent has claimed yet follow the change at once. Needs operator access on the task."
	descBrainNext       = "Long-poll (≤40s) for unleased sessions with a pending turn that you may serve. Each entry has role, task, intent summary, wait time and route."
	descBrainClaim      = "Take a lease on a session and get the serving rules plus the view: system-prompt page, tool index, catch-up history and the pending turn. The view fits one result; parts that do not fit end with brain_read pointers."
	descBrainRead       = "Page one part of the current turn: the system prompt, the tool index, the history, or one message. A page fits one result; follow its pointer for the next. Counts as seeing the turn you reply to."
	descBrainToolSchema = "Full JSON schemas for named tools, exactly as ARTEX offered them this turn."
	descBrainReply      = "Submit this turn's assistant message (text and/or tool_calls), then wait ≤40s for the next turn. It answers the turn you last saw: if ARTEX replaced the pending turn since, it is refused (call brain_wait or brain_read). Invalid tool calls and empty replies are refused; the turn stays open."
	descBrainWait       = "Wait ≤40s for the next turn, or {running|ended|cancelled}, without replying. If you have not answered the current turn, it comes back at once, headed YOUR TURN. Each brain_wait, brain_reply, brain_read and brain_tool_schema call renews your lease."
	descBrainRelease    = "Drop your lease. to=queue: the pending turn goes back to the queue for any eligible agent. to=upstream: the pending turn and every later turn of this session go to the configured upstream (brain_status lists the session as pinned)."

	descArtexTasks      = "List or search ARTEX tasks with live status. Shows only tasks you may see."
	descArtexTask       = "Task dossier: live status, goals and proofs, intents by state, findings summary, coverage, pending approvals, the LLM chain and route map, planner state and clock."
	descArtexGraph      = "Filter a task's exploration nodes by kind, state or text (ARTEX API)."
	descArtexNode       = "One node with payload and edges, and optionally its last 40 activity rows. Says how many edges and activity rows it scanned (up to 20,000 rows) and whether that was complete."
	descArtexActivity   = "A task's activity feed over all its sessions, or one session's or intent's. include_detail shows tool input/output (size-capped)."
	descArtexEvents     = "Long-poll (≤40s) for new activity and sampled intent/task state changes since an opaque cursor. Reconciles against ARTEX so dropped events are not silently missed."
	descArtexTranscript = "The exact turn a role saw and said. Disabled unless a read-only transcript source is configured."
	descArtexFindings   = "A task's findings, or one finding: severity, status, vulnclass, verification, PoE level, traffic count, summary and report text (not its evidence or traffic bindings); report=true returns the task report."
	descArtexTraffic    = "Search a task's captured traffic, or fetch one exchange or part. Lists what was recorded even when ARTEX's capture is off now, and says so."
	descArtexSQL        = "Read-only SQL over the brain_ro views. Disabled by default: a shared role cannot enforce per-caller task isolation."
	descArtexReview     = "A computed audit of a run: facts backed by tool output, met goals' proofs, blocked/exhausted intents, unverified findings, error-heavy sessions, pending approvals and token usage, each with ids to drill into. It reads up to 20,000 facts, intents and activity rows each, and says what it did not read."

	descArtexTaskCreate = "Create a task. Its LLM chain is fixed at creation: brain=self routes the task to you through your own agent profile (self_then_upstream adds the upstream profile as ARTEX's failover); or pass llm_profile_ids, limited to your own agent profile and non-agent profiles. turbo is sent false unless enabled. Needs the create-tasks permission."
	descArtexControl    = "Operate a task or one of its intents: pause, resume, wake_planner, extend; intent pause/resume/cancel/rerun/rerun_blocked/message. Needs operator access."
	descArtexGoal       = "Add or edit a goal (an edit without vulnclass keeps the current one); waive or delete it (gated, because a waived goal counts as settled without proof). Needs operator access."
	descArtexChat       = "Send a message to a task's main agent, or stop its current reply. The main agent can add intents, hints and steering. Needs operator access."
	descArtexFinding    = "Deepen a finding into a new intent, start a retest, or set its status (gated). Needs operator access on the finding's task."
)

// Prompt descriptions (doctrine §19.3).
const (
	descPromptDrive        = "Dispatcher playbook: orient, set routes, then loop brain_next → hand each session to a serving context → watch artex_events → intervene."
	descPromptServeSession = "The serving rules and the claim → reply → wait loop for one session."
	descPromptReview       = "A review checklist over artex_review, artex_activity and artex_findings for a finished or running task."
	descPromptNewTask      = "Safe task creation: scope, turbo off, a chain that routes the task to you (brain=self), route choice and timeout."
)
