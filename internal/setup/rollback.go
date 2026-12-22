package setup

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"

	sqlfiles "artex-mcp/deploy/sql"
	"artex-mcp/internal/artexapi"
)

// rollback removes, in reverse order, what the manifest records. A resource
// that changed since setup created it, or that setup cannot prove it
// created, is left in place: it is reported, moved to the manifest's
// released list and never touched again. The manifest goes once nothing is
// left in it.
func rollback(ctx context.Context, o Options, d deps) (RollbackResult, error) {
	r, err := newRun(o, d, false)
	if err != nil {
		return RollbackResult{}, err
	}
	if _, err := os.Stat(r.dir); errors.Is(err, os.ErrNotExist) {
		r.printf("Nothing to roll back: %s does not exist.\n", r.dir)
		return RollbackResult{}, nil
	}
	if err := r.lock(); err != nil {
		return RollbackResult{}, err
	}
	defer r.close()
	if err := r.loadManifest(); err != nil {
		return RollbackResult{}, err
	}
	if r.m == nil {
		r.printf("Nothing to roll back: no manifest in %s.\n", r.dir)
		return RollbackResult{}, nil
	}
	var needDB, needAPI bool
	for _, s := range r.m.Steps {
		needDB = needDB || s.Kind == kindServiceUser || s.Kind == kindReadOnlyRole
		needAPI = needAPI || s.Kind == kindProfile
	}
	if needDB && !o.AdminDSN.IsSet() {
		return RollbackResult{}, errors.New("setup: rollback needs the Postgres admin DSN: the manifest records database changes")
	}
	if needAPI && (o.AdminUser == "" || !o.AdminPass.IsSet()) {
		return RollbackResult{}, errors.New("setup: rollback needs an ARTEX account (user and password): the manifest records ARTEX profiles")
	}
	var db database
	if needDB {
		db = d.db(o.AdminDSN)
	}
	var api profileAPI
	var list []artexapi.Profile
	if needAPI {
		if api, err = d.profiles(r.adminOptions()); err != nil {
			return RollbackResult{}, err
		}
		defer api.Close(context.WithoutCancel(ctx))
		if list, err = api.Profiles(ctx); err != nil {
			return RollbackResult{}, fmt.Errorf("setup: list ARTEX's profiles: %w", err)
		}
	}
	// The generated passwords prove that a pending user or role step took
	// effect, and the model-port key's hint is part of what setup gave its
	// profiles; a missing or unreadable env file only means that evidence is
	// unavailable.
	sec, _, _ := r.readSecrets()

	r.printf("artex-mcp setup rollback (state directory %s); artex-mcp should be stopped\n", r.dir)
	for _, s := range r.m.Released {
		r.line("left", fmt.Sprintf("%s: %s (handed back %s)", r.describe(s), s.Reason, s.Updated.Format("2006-01-02")))
	}
	for i := len(r.m.Steps) - 1; i >= 0; i-- {
		s := r.m.Steps[i]
		var why string
		switch s.Kind {
		case kindProfilesFile, kindEnvFile:
			why, err = r.undoFile(s)
		case kindProfile:
			why, err = r.undoProfile(ctx, api, list, s, sec)
		case kindReadOnlyRole:
			why, err = r.undoRole(ctx, db, s, sec)
		case kindServiceUser:
			why, err = r.undoUser(ctx, db, s, sec)
		}
		if err != nil {
			return r.result(), err
		}
		if why != "" {
			r.line("left", r.describe(s)+": "+why)
			err = r.release(s, why)
		} else {
			err = r.forget(s)
		}
		if err != nil {
			return r.result(), err
		}
	}
	if len(r.m.Released) == 0 {
		if err := removeFile(r.path(ManifestFile)); err != nil {
			return RollbackResult{}, fmt.Errorf("setup: remove the manifest: %w", err)
		}
		r.printf("Rollback is complete: everything setup recorded is gone. Remove artex-mcp's env file from the deployment.\n")
		return RollbackResult{}, nil
	}
	r.printf("Rollback is complete, except for %d resource(s) left in place (\"left\" above). Setup no longer manages them: "+
		"delete them yourself if they should go. %s keeps the list; delete it when you are done. "+
		"Remove artex-mcp's env file from the deployment.\n", len(r.m.Released), r.path(ManifestFile))
	return r.result(), nil
}

// result lists what the manifest records as handed back.
func (r *run) result() RollbackResult {
	var res RollbackResult
	for _, s := range r.m.Released {
		res.Kept = append(res.Kept, Kept{Kind: s.Kind, What: r.describe(s), Reason: s.Reason, Since: s.Updated})
	}
	return res
}

// describe names a step's resource for the operator.
func (r *run) describe(s *step) string {
	switch s.Kind {
	case kindEnvFile:
		return "env file " + r.path(s.Name)
	case kindProfilesFile:
		return "profiles file " + r.path(s.Name)
	case kindServiceUser:
		return "ARTEX user " + s.Name
	case kindReadOnlyRole:
		return "read-only role " + s.Name
	case kindProfile:
		if s.ID > 0 {
			return fmt.Sprintf("ARTEX profile #%d %q", s.ID, s.Name)
		}
		return fmt.Sprintf("ARTEX profile %q", s.Name)
	}
	return s.Kind + " " + s.Name
}

// undoFile deletes a state file while it holds what setup last wrote. It
// returns why it left the file in place, or "".
func (r *run) undoFile(s *step) (string, error) {
	path := r.path(s.Name)
	data, err := readStateFile(path)
	switch {
	case errors.Is(err, errNotRegular):
		return "it is not a regular file", nil
	case err != nil:
		return "", err
	case data == nil:
		r.line("gone", r.describe(s))
		return "", nil
	case s.SHA256 == "":
		return "setup cannot tell that it wrote it: the manifest records no checksum for it (it predates checksums, or setup was interrupted while writing it)", nil
	case fileSum(data) != s.SHA256:
		return "changed since setup wrote it", nil
	}
	if err := removeFile(path); err != nil {
		return "", fmt.Errorf("setup: delete %s: %w", path, err)
	}
	r.line("deleted", r.describe(s))
	return "", nil
}

// undoProfile deletes a profile setup created while it has every setting
// setup gave it. It returns why it left the profile in place, or "".
func (r *run) undoProfile(ctx context.Context, api profileAPI, list []artexapi.Profile, s *step, sec secrets) (string, error) {
	var p *artexapi.Profile
	for i := range list {
		c := &list[i]
		if s.State == stateDone && int64(c.ID) == s.ID || s.State == statePending && c.Name == s.Name {
			p = c
			break
		}
	}
	if p == nil {
		r.line("gone", r.describe(s))
		return "", nil
	}
	if changes := profileChanges(s, *p, sec.modelPortKey); len(changes) > 0 {
		if s.State == statePending {
			return fmt.Sprintf("profile #%d has this name, but setup cannot tell that it created it (%s)", p.ID, strings.Join(changes, "; ")), nil
		}
		return "changed in ARTEX since setup created it (" + strings.Join(changes, "; ") + ")", nil
	}
	what := fmt.Sprintf("ARTEX profile #%d %q", p.ID, p.Name)
	err := api.DeleteProfile(ctx, int64(p.ID))
	switch artexapi.StatusOf(err) {
	case 0:
		if err != nil {
			return "", fmt.Errorf("setup: delete %s: %w", what, err)
		}
	case 404:
		r.line("gone", what)
		return "", nil
	case 409:
		return "", fmt.Errorf("setup: ARTEX refuses to delete %s: it is ARTEX's active profile, or a task is switching to it. "+
			"Activate another profile in ARTEX, then run setup rollback again: %w", what, err)
	default:
		return "", fmt.Errorf("setup: delete %s: %w", what, err)
	}
	r.line("deleted", what)
	return "", nil
}

// roleDropHint ends each reason rollback gives for leaving the read-only role:
// the script drops whatever role has the name, so it is the operator's call.
const roleDropHint = "; drop it with deploy/sql/brain_ro_drop.sql if it should go"

// undoRole drops the read-only role setup created, the role with the recorded
// OID, and the brain_ro views with it. It returns why it left a role with the
// name in place, or "".
func (r *run) undoRole(ctx context.Context, db database, s *step, sec secrets) (string, error) {
	what := "read-only role " + sqlfiles.ReadOnlyRole + " and the brain_ro views"
	cur, err := db.RoleOID(ctx)
	if err != nil {
		return "", err
	}
	if cur == 0 {
		r.line("gone", what)
		return "", nil
	}
	oid := s.OID
	switch {
	case oid != 0:
	case s.State == statePending:
		// The create may or may not have happened: a login with the password
		// setup generated proves it did.
		ours, err := r.provesRole(ctx, db, cur, sec)
		if err != nil {
			return "", err
		}
		if !ours {
			return "it exists, but setup cannot log in as it with the read-only DSN in the env file, so setup cannot tell that it created it" + roleDropHint, nil
		}
		oid = cur
	default:
		return "setup cannot tell that it is the role it created: the manifest, written by an older artex-mcp, records no role OID" + roleDropHint, nil
	}
	dropped, err := db.DropRole(ctx, oid)
	if err != nil {
		return "", fmt.Errorf("setup: drop the read-only role (stop artex-mcp first: its connections use the role): %w", err)
	}
	if !dropped {
		if cur, err = db.RoleOID(ctx); err != nil {
			return "", err
		}
		if cur != 0 {
			return fmt.Sprintf("a role with this name exists, but it is not the one setup created (OID %d): it was replaced", oid) + roleDropHint, nil
		}
		r.line("gone", what)
		return "", nil
	}
	r.line("dropped", what)
	return "", nil
}

// undoUser deletes the service user setup created: the user with the
// recorded id and name. It returns why it left a user with the name in
// place, or "".
func (r *run) undoUser(ctx context.Context, db database, s *step, sec secrets) (string, error) {
	what := r.describe(s)
	exists, err := db.UserExists(ctx, s.Name)
	if err != nil {
		return "", err
	}
	if !exists {
		r.line("gone", what)
		return "", nil
	}
	id := s.ID
	switch {
	case s.State == statePending:
		// The insert may or may not have happened: the generated password
		// proves it did.
		uid, ours, err := db.LocalUser(ctx, s.Name, sec.servicePassword)
		if err != nil {
			return "", err
		}
		if !ours {
			return "it exists, but its password is not the one setup generated, so setup cannot tell that it created it", nil
		}
		id = uid
	case id == 0:
		return "setup cannot tell that it is the user it created: the manifest, written by an older artex-mcp, records no user id", nil
	}
	deleted, err := db.DeleteUser(ctx, id, s.Name)
	if err != nil {
		return "", fmt.Errorf("setup: delete %s: %w", what, err)
	}
	if !deleted {
		if exists, err = db.UserExists(ctx, s.Name); err != nil {
			return "", err
		}
		if exists {
			return fmt.Sprintf("a user with this name exists, but it is not the one setup created (id %d): it was replaced or changed since", id), nil
		}
		r.line("gone", what)
		return "", nil
	}
	r.line("deleted", what+" (its ARTEX sessions end with it)")
	return "", nil
}
