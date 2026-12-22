package turnlog

import (
	"context"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"

	"artex-mcp/internal/auth"
	"artex-mcp/internal/core"
)

var (
	_ core.Recorder   = (*Store)(nil)
	_ core.RouteStore = (*Store)(nil)
	_ auth.GrantStore = (*Store)(nil)
)

// InvalidSession is stored in place of a session id that is not a plain
// identifier, so nothing but ids reaches the database.
const InvalidSession = "invalid"

const maxTokensPerRecord = 1 << 40

var (
	codeRE       = regexp.MustCompile(`^[a-z][a-z0-9_]{0,63}$`)
	argSegmentRE = regexp.MustCompile(`^([a-z][a-z0-9_]{0,63}|[0-9]{1,9})$`)
	sessionRE    = regexp.MustCompile(`^[A-Za-z0-9._:-]{1,128}$`)
	routeKinds   = []string{core.RouteUpstream, core.RouteAgent, "local"}
	outcomes     = []string{core.OutcomeAnswered, core.OutcomeUpstreamed, core.OutcomeFailed, core.OutcomeCancelled, core.OutcomeAborted, core.OutcomeLocal}
	decisions    = []string{"allow", "deny"}
	absentValues = []string{"", core.AbsentUpstream, core.AbsentWait, core.AbsentFail}
	autoSources  = []string{core.GrantSourceAddressed, core.GrantSourceCreator}
	knownGrants  = []core.Grant{core.GrantReview, core.GrantTranscript, core.GrantSession, core.GrantOperator}
)

func checkPrincipal(id string, optional bool) error {
	if (optional && id == "") || auth.ValidPrincipalID(id) {
		return nil
	}
	return fmt.Errorf("turnlog: malformed principal id")
}

func checkTime(name string, t time.Time) error {
	if t.IsZero() || t.Year() < 2000 || t.Year() > 9999 {
		return fmt.Errorf("turnlog: %s is not set", name)
	}
	return nil
}

// RecordTurn stores one model-port turn. Values must be ids and enumerated
// codes; a session id that is not a plain identifier is stored as
// InvalidSession.
func (s *Store) RecordTurn(ctx context.Context, r core.TurnRecord) error {
	switch {
	case r.TaskID < 0 || r.Seq < 0:
		return fmt.Errorf("turnlog: negative task id or seq")
	case !slices.Contains(routeKinds, r.RouteKind):
		return fmt.Errorf("turnlog: unknown route kind %q", r.RouteKind)
	case !slices.Contains(outcomes, r.Outcome):
		return fmt.Errorf("turnlog: unknown outcome %q", r.Outcome)
	case r.PromptTokens < 0 || r.CompletionTokens < 0 || r.PromptTokens > maxTokensPerRecord || r.CompletionTokens > maxTokensPerRecord:
		return fmt.Errorf("turnlog: token counts out of range")
	}
	if err := checkPrincipal(r.PrincipalID, true); err != nil {
		return err
	}
	if err := checkTime("started_at", r.StartedAt); err != nil {
		return err
	}
	if err := checkTime("ended_at", r.EndedAt); err != nil {
		return err
	}
	session := r.SessionID
	if session != "" && !sessionRE.MatchString(session) {
		session = InvalidSession
	}
	_, err := s.db.ExecContext(ctx, `INSERT INTO turns
		(task_id, session_id, seq, principal_id, route_kind, started_at, ended_at, outcome_code, prompt_tokens, completion_tokens, usage_estimated)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		r.TaskID, session, r.Seq, r.PrincipalID, r.RouteKind, ms(r.StartedAt), ms(r.EndedAt), r.Outcome,
		r.PromptTokens, r.CompletionTokens, r.UsageEstimated)
	if err != nil {
		return fmt.Errorf("turnlog: record turn: %w", err)
	}
	return nil
}

// RecordAction stores one MCP authorization decision. Operation and outcome
// must be lower-case codes (for example "brain_claim", "ok", "denied_grant").
func (s *Store) RecordAction(ctx context.Context, a core.ActionRecord) error {
	return s.insertAction(ctx, a, "")
}

// RecordRefusal stores a tool call refused before its tool ran (an unknown
// tool, or arguments its input schema refuses) as a deny action, with the
// JSON pointer of the argument at fault, or "" when there is none to name.
// The pointer may hold argument names and array indices, never a value.
func (s *Store) RecordRefusal(ctx context.Context, a core.ActionRecord, argPath string) error {
	switch {
	case a.Decision != "deny":
		return fmt.Errorf("turnlog: a refusal is a deny")
	case !validArgPath(argPath):
		return fmt.Errorf("turnlog: the argument path must be a JSON pointer of argument names and indices")
	}
	return s.insertAction(ctx, a, argPath)
}

// maxArgDepth bounds a refused argument's path.
const maxArgDepth = 16

// validArgPath reports whether p is "" or a JSON pointer of at most
// maxArgDepth argument names and array indices.
func validArgPath(p string) bool {
	if p == "" {
		return true
	}
	segs := strings.Split(p, "/")
	if segs[0] != "" || len(segs)-1 > maxArgDepth {
		return false
	}
	for _, seg := range segs[1:] {
		if !argSegmentRE.MatchString(seg) {
			return false
		}
	}
	return true
}

func (s *Store) insertAction(ctx context.Context, a core.ActionRecord, argPath string) error {
	switch {
	case a.TaskID < 0:
		return fmt.Errorf("turnlog: negative task id")
	case !codeRE.MatchString(a.Operation):
		return fmt.Errorf("turnlog: operation must be a lower-case code")
	case !slices.Contains(decisions, a.Decision):
		return fmt.Errorf("turnlog: decision must be allow or deny")
	case !codeRE.MatchString(a.Outcome):
		return fmt.Errorf("turnlog: outcome must be a lower-case code")
	}
	if err := checkPrincipal(a.PrincipalID, true); err != nil {
		return err
	}
	if err := checkTime("ts", a.TS); err != nil {
		return err
	}
	_, err := s.db.ExecContext(ctx, `INSERT INTO actions (ts, principal_id, operation_code, task_id, decision_code, outcome_code, arg_path)
		VALUES (?, ?, ?, ?, ?, ?, ?)`, ms(a.TS), a.PrincipalID, a.Operation, a.TaskID, a.Decision, a.Outcome, argPath)
	if err != nil {
		return fmt.Errorf("turnlog: record action: %w", err)
	}
	return nil
}

func validRoute(route string) bool {
	switch route {
	case "", core.RouteUpstream, core.RouteAgent:
		return true
	}
	label, ok := strings.CutPrefix(route, core.RouteAgentPrefix)
	return ok && auth.ValidLabel(label)
}

// LoadRoutes returns every route override.
func (s *Store) LoadRoutes(ctx context.Context) ([]core.RouteOverride, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT task_id, role, route, on_absent, set_by, set_at FROM routes ORDER BY task_id, role`)
	if err != nil {
		return nil, fmt.Errorf("turnlog: load routes: %w", err)
	}
	defer rows.Close()
	var out []core.RouteOverride
	for rows.Next() {
		var r core.RouteOverride
		var role string
		var at int64
		if err := rows.Scan(&r.TaskID, &role, &r.Route, &r.OnAbsent, &r.SetBy, &at); err != nil {
			return nil, fmt.Errorf("turnlog: load routes: %w", err)
		}
		r.Role, r.SetAt = core.Role(role), fromMS(at)
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("turnlog: load routes: %w", err)
	}
	return out, nil
}

// SaveRoute inserts or replaces the override for (task, role). Role "" is
// the task-wide on_absent override and carries no route. SetAt defaults to now.
func (s *Store) SaveRoute(ctx context.Context, r core.RouteOverride) error {
	switch {
	case r.TaskID <= 0:
		return fmt.Errorf("turnlog: invalid task id")
	case r.Role != "" && !slices.Contains(core.RoutableRoles, r.Role):
		return fmt.Errorf("turnlog: role %q cannot be routed", r.Role)
	case !validRoute(r.Route):
		return fmt.Errorf("turnlog: route must be upstream, agent or agent:<label>")
	case !slices.Contains(absentValues, r.OnAbsent):
		return fmt.Errorf("turnlog: on_absent must be upstream, wait or fail")
	case r.Role == "" && (r.Route != "" || r.OnAbsent == ""):
		return fmt.Errorf("turnlog: the task-wide override sets on_absent only")
	case r.Route == "" && r.OnAbsent == "":
		return fmt.Errorf("turnlog: empty override; delete it instead")
	}
	if err := checkPrincipal(r.SetBy, true); err != nil {
		return err
	}
	at := r.SetAt
	if at.IsZero() {
		at = s.now()
	}
	_, err := s.db.ExecContext(ctx, `INSERT INTO routes (task_id, role, route, on_absent, set_by, set_at) VALUES (?, ?, ?, ?, ?, ?)
		ON CONFLICT (task_id, role) DO UPDATE SET route = excluded.route, on_absent = excluded.on_absent, set_by = excluded.set_by, set_at = excluded.set_at`,
		r.TaskID, string(r.Role), r.Route, r.OnAbsent, r.SetBy, ms(at))
	if err != nil {
		return fmt.Errorf("turnlog: save route: %w", err)
	}
	return nil
}

// DeleteRoute removes the override for (task, role); a missing one is not an error.
func (s *Store) DeleteRoute(ctx context.Context, taskID int64, role core.Role) error {
	if _, err := s.db.ExecContext(ctx, `DELETE FROM routes WHERE task_id = ? AND role = ?`, taskID, string(role)); err != nil {
		return fmt.Errorf("turnlog: delete route: %w", err)
	}
	return nil
}

// DeleteTaskRoutes removes every override of a task.
func (s *Store) DeleteTaskRoutes(ctx context.Context, taskID int64) error {
	if _, err := s.db.ExecContext(ctx, `DELETE FROM routes WHERE task_id = ?`, taskID); err != nil {
		return fmt.Errorf("turnlog: delete task routes: %w", err)
	}
	return nil
}

// LoadAutoGrants returns every persisted automatic grant.
func (s *Store) LoadAutoGrants(ctx context.Context) ([]auth.AutoGrant, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT principal_id, task_id, grant_code, source, granted_at FROM grants ORDER BY principal_id, task_id, grant_code`)
	if err != nil {
		return nil, fmt.Errorf("turnlog: load grants: %w", err)
	}
	defer rows.Close()
	var out []auth.AutoGrant
	for rows.Next() {
		var g auth.AutoGrant
		var code string
		var at int64
		if err := rows.Scan(&g.PrincipalID, &g.TaskID, &code, &g.Source, &at); err != nil {
			return nil, fmt.Errorf("turnlog: load grants: %w", err)
		}
		g.Grant, g.GrantedAt = core.Grant(code), fromMS(at)
		out = append(out, g)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("turnlog: load grants: %w", err)
	}
	return out, nil
}

// SaveAutoGrants stores grants in one transaction; existing rows keep their
// original source and time.
func (s *Store) SaveAutoGrants(ctx context.Context, gs []auth.AutoGrant) error {
	for _, g := range gs {
		switch {
		case !auth.ValidPrincipalID(g.PrincipalID):
			return fmt.Errorf("turnlog: malformed principal id")
		case g.TaskID <= 0:
			return fmt.Errorf("turnlog: invalid task id")
		case !slices.Contains(knownGrants, g.Grant):
			return fmt.Errorf("turnlog: unknown grant %q", g.Grant)
		case !slices.Contains(autoSources, g.Source):
			return fmt.Errorf("turnlog: unknown grant source %q", g.Source)
		}
		if err := checkTime("granted_at", g.GrantedAt); err != nil {
			return err
		}
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("turnlog: save grants: %w", err)
	}
	defer tx.Rollback()
	for _, g := range gs {
		if _, err := tx.ExecContext(ctx, `INSERT INTO grants (principal_id, task_id, grant_code, source, granted_at) VALUES (?, ?, ?, ?, ?)
			ON CONFLICT (principal_id, task_id, grant_code) DO NOTHING`,
			g.PrincipalID, g.TaskID, string(g.Grant), g.Source, ms(g.GrantedAt)); err != nil {
			return fmt.Errorf("turnlog: save grants: %w", err)
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("turnlog: save grants: %w", err)
	}
	return nil
}

// DeleteAutoGrants removes a principal's automatic grants on one task
// (taskID > 0) or every task (0); only the listed grants, or all when empty.
func (s *Store) DeleteAutoGrants(ctx context.Context, principalID string, taskID int64, grants []core.Grant) error {
	if taskID < 0 {
		return fmt.Errorf("turnlog: invalid task id")
	}
	q := `DELETE FROM grants WHERE principal_id = ?`
	args := []any{principalID}
	if taskID > 0 {
		q += ` AND task_id = ?`
		args = append(args, taskID)
	}
	if len(grants) > 0 {
		q += ` AND grant_code IN (?` + strings.Repeat(", ?", len(grants)-1) + `)`
		for _, g := range grants {
			args = append(args, string(g))
		}
	}
	if _, err := s.db.ExecContext(ctx, q, args...); err != nil {
		return fmt.Errorf("turnlog: delete grants: %w", err)
	}
	return nil
}
