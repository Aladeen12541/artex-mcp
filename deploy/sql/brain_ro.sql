-- artex-mcp read-only access to the ARTEX database (implementation plan §6.8, §6.13).
--
-- Creates (or updates) the login role artex_brain_ro and the schema brain_ro
-- with curated views over ARTEX's tables. The role can read these views and
-- nothing else: it is granted no privilege on ARTEX's own tables, and every
-- view lists its columns explicitly. Never exposed: sealed columns
-- (llm_profiles.api_key/proxy/custom_headers, mcp_servers.env,
-- task_credentials.password, notification_channels.config,
-- chat_bridges.config, tools.exec, traffic_evidence_snapshots.req_head/
-- resp_head), exploration_nodes.unclaim_token, activity.detail,
-- activity.metadata and planner_progress.reason (both can hold provider
-- error text), llm_records,
-- intercept_pending.audit, users, user_sessions, user_identities and
-- chat_bridge_approvals. Rows of deleted tasks are not visible.
--
-- Every view carries task_id; artex-mcp filters each query by the caller's
-- task. The views are security barriers, so a caller's predicate cannot see
-- rows the view's own conditions exclude.
--
-- Run as ARTEX's database owner (a superuser in ARTEX's compose stack; else
-- the owner needs CREATEROLE). Idempotent: re-running replaces the views in
-- one transaction. The role gets no password here:
-- `artex-mcp setup apply` sets a SCRAM verifier separately, so the plain
-- password never reaches the server log. Remove everything with
-- brain_ro_drop.sql (stop artex-mcp first).

BEGIN;

-- Create the role, or refuse one that exists with more than it should have.
DO $$
DECLARE
    r pg_catalog.pg_roles%ROWTYPE;
BEGIN
    SELECT * INTO r FROM pg_catalog.pg_roles WHERE rolname = 'artex_brain_ro';
    IF NOT FOUND THEN
        CREATE ROLE artex_brain_ro LOGIN NOINHERIT CONNECTION LIMIT 4;
    ELSIF r.rolsuper OR r.rolcreatedb OR r.rolcreaterole OR r.rolreplication OR r.rolbypassrls THEN
        RAISE EXCEPTION 'role artex_brain_ro has elevated attributes; remove it with brain_ro_drop.sql first';
    ELSIF EXISTS (SELECT 1 FROM pg_catalog.pg_auth_members m WHERE m.member = r.oid) THEN
        RAISE EXCEPTION 'role artex_brain_ro is a member of other roles; remove it with brain_ro_drop.sql first';
    END IF;
    EXECUTE format('GRANT CONNECT ON DATABASE %I TO artex_brain_ro', current_database());
END
$$;

ALTER ROLE artex_brain_ro WITH LOGIN NOINHERIT CONNECTION LIMIT 4;
ALTER ROLE artex_brain_ro SET default_transaction_read_only = on;
ALTER ROLE artex_brain_ro SET statement_timeout = '5s';
ALTER ROLE artex_brain_ro SET idle_in_transaction_session_timeout = '30s';
ALTER ROLE artex_brain_ro SET search_path = brain_ro;

CREATE SCHEMA IF NOT EXISTS brain_ro;
REVOKE ALL ON SCHEMA brain_ro FROM PUBLIC;
GRANT USAGE ON SCHEMA brain_ro TO artex_brain_ro;

DROP VIEW IF EXISTS brain_ro.tasks;
DROP VIEW IF EXISTS brain_ro.planner_progress;
DROP VIEW IF EXISTS brain_ro.nodes;
DROP VIEW IF EXISTS brain_ro.edges;
DROP VIEW IF EXISTS brain_ro.activity;
DROP VIEW IF EXISTS brain_ro.findings;

-- One row per live task, with its exploration's planner round.
CREATE VIEW brain_ro.tasks WITH (security_barrier = true) AS
SELECT t.id              AS task_id,
       t.exploration_id,
       t.name,
       t.description,
       t.goal,
       t.status,
       t.paused,
       t.queued,
       t.task_mode,
       t.end_reason,
       t.turbo,
       t.target_gate,
       t.coverage_enabled,
       t.timeout_seconds,
       t.deadline_at,
       t.first_run_at,
       t.completed_at,
       t.archived_at,
       t.created_at,
       t.updated_at,
       e.status          AS exploration_status,
       e.round_no
  FROM public.tasks t
  JOIN public.explorations e ON e.id = t.exploration_id
 WHERE t.deleted_at IS NULL;

-- Planner recovery state. No reason (ARTEX stores the planner error there,
-- which can hold a provider's error body) and no input fingerprint.
CREATE VIEW brain_ro.planner_progress WITH (security_barrier = true) AS
SELECT t.id AS task_id,
       p.state,
       p.failures,
       p.next_check_at,
       p.updated_at
  FROM public.planner_progress p
  JOIN public.tasks t ON t.exploration_id = p.exploration_id
 WHERE t.deleted_at IS NULL;

-- Graph nodes with their payload (task data), without unclaim_token.
CREATE VIEW brain_ro.nodes WITH (security_barrier = true) AS
SELECT t.id AS task_id,
       n.id,
       n.exploration_id,
       n.kind,
       n.payload,
       n.priority,
       n.state,
       n.origin,
       n.owner,
       n.blocked_reason,
       n.delete_reason,
       n.content_version,
       n.cold_since_round,
       n.created_at,
       n.updated_at,
       n.completed_at,
       n.last_heartbeat_at
  FROM public.exploration_nodes n
  JOIN public.tasks t ON t.exploration_id = n.exploration_id
 WHERE t.deleted_at IS NULL;

CREATE VIEW brain_ro.edges WITH (security_barrier = true) AS
SELECT t.id AS task_id,
       e.src_id,
       e.dst_id,
       e.rel,
       e.created_at
  FROM public.exploration_edges e
  JOIN public.tasks t ON t.exploration_id = e.exploration_id
 WHERE t.deleted_at IS NULL;

-- Activity metadata: no detail (full tool input/output; read it through the
-- API) and no metadata (it can carry provider error text).
CREATE VIEW brain_ro.activity WITH (security_barrier = true) AS
SELECT t.id                    AS task_id,
       a.id,
       a.node_id,
       a.worker,
       a.kind,
       a.tool,
       a.tool_use_id,
       a.is_error,
       left(a.summary, 500)    AS summary,
       a.main_seg,
       a.input_tokens,
       a.output_tokens,
       a.cache_read_tokens,
       a.cache_write_tokens,
       octet_length(a.detail)  AS detail_bytes,
       a.created_at
  FROM public.activity a
  JOIN public.tasks t ON t.exploration_id = a.exploration_id
 WHERE t.deleted_at IS NULL;

-- Finding triage state (texts and reports through the API).
CREATE VIEW brain_ro.findings WITH (security_barrier = true) AS
SELECT f.task_id,
       f.id,
       f.node_id,
       f.vulnclass,
       f.name,
       f.severity,
       f.status,
       f.report_state,
       f.verification_status,
       f.poe_level,
       f.evidence_version,
       f.report_evidence_version,
       f.created_at
  FROM public.findings f
  JOIN public.tasks t ON t.id = f.task_id
 WHERE t.deleted_at IS NULL;

REVOKE ALL ON ALL TABLES IN SCHEMA brain_ro FROM PUBLIC;
GRANT SELECT ON ALL TABLES IN SCHEMA brain_ro TO artex_brain_ro;

COMMIT;
