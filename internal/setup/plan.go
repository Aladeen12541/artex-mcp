package setup

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	sqlfiles "artex-mcp/deploy/sql"
	"artex-mcp/internal/artexapi"
	"artex-mcp/internal/core"
)

// Plan verbs, as Preview prints them.
const (
	verbCreate    = "create"
	verbRecreate  = "recreate" // recorded, but gone
	verbKeep      = "keep"
	verbUpdate    = "update"
	verbAdopt     = "adopt" // pending, and found: the change took effect
	verbConflict  = "CONFLICT"
	verbUnchecked = "unchecked"
	verbWrite     = "write"
)

// item is one planned action.
type item struct {
	kind string
	verb string
	what string // "ARTEX user artex-mcp"
	why  string // the reason for a conflict, or a note
	step *step  // the manifest step, nil when there is none

	name, model, label string // profiles
	adoptID            int64  // verbAdopt profile or user, or a user whose id the manifest lacks: the id found
	adoptOID           uint32 // a read-only role whose OID the manifest lacks: the OID its login proved
	sum                string // files: checksum of the content at plan time; "" when there was no file
	ours               bool   // env file: its content is what setup last wrote
}

// sources is what the plan can see: nil db and listed=false mean "not
// checked" (Preview without the credentials).
type sources struct {
	db       database
	profiles []artexapi.Profile
	listed   bool
}

func (it *item) set(verb, why string) { it.verb, it.why = verb, why }

// plan compares the manifest, the env file, the database and ARTEX's
// profiles, and decides what Apply does for each resource.
func (r *run) plan(ctx context.Context, src sources, labels []string) ([]*item, error) {
	env, sec, err := r.planEnv()
	if err != nil {
		return nil, err
	}
	items := []*item{env}
	lostPassword := !sec.servicePassword.IsSet()

	user := r.cfg.Artex.Username
	it := &item{kind: kindServiceUser, what: "ARTEX user " + user, step: r.find(kindServiceUser, user)}
	if src.db == nil {
		it.set(verbUnchecked, "no admin DSN")
	} else if err := r.planUser(ctx, src.db, it, sec, lostPassword); err != nil {
		return nil, err
	}
	items = append(items, it)

	if rs := r.find(kindReadOnlyRole, ""); r.cfg.Artex.RODSNEnv != "" || rs != nil {
		it := &item{kind: kindReadOnlyRole, what: "read-only role " + sqlfiles.ReadOnlyRole + " and the brain_ro views", step: rs}
		if src.db == nil {
			it.set(verbUnchecked, "no admin DSN")
		} else if err := r.planRole(ctx, src.db, it, sec); err != nil {
			return nil, err
		}
		items = append(items, it)
	}

	for _, it := range r.desiredProfiles(labels) {
		switch {
		case it.verb != "": // recorded, no longer asked for: kept as is
		case src.listed:
			r.planProfile(it, src.profiles, sec)
		default:
			it.set(verbUnchecked, "no ARTEX admin account")
		}
		items = append(items, it)
	}
	pf, err := r.planProfilesFile()
	if err != nil {
		return nil, err
	}
	return append(items, pf), nil
}

// planFile looks at one of the state files setup writes. A file there that
// the manifest does not record is a conflict, and so is anything but a
// regular file: setup never replaces a file it did not write. It returns the
// item and the file's content, nil when there is no file.
func (r *run) planFile(kind, name, what string) (*item, []byte, error) {
	it := &item{kind: kind, what: what, step: r.find(kind, "")}
	data, err := readStateFile(r.path(name))
	switch {
	case errors.Is(err, errNotRegular):
		it.set(verbConflict, "is not a regular file; move it away")
		return it, nil, nil
	case err != nil:
		return nil, nil, err
	case data != nil && it.step == nil:
		it.set(verbConflict, "exists and was not written by setup; move it away")
		return it, nil, nil
	case data != nil:
		it.sum = fileSum(data)
	}
	return it, data, nil
}

// planEnv decides about the env file and returns the secrets it holds.
// Apply adds missing variables to the file it wrote and keeps the lines it
// did not write; once the file has such lines (or setup cannot tell), apply
// no longer records its checksum, so rollback leaves the file in place.
func (r *run) planEnv() (*item, secrets, error) {
	path := r.path(EnvFile)
	it, data, err := r.planFile(kindEnvFile, EnvFile, "env file "+path)
	switch {
	case err != nil:
		return nil, secrets{}, err
	case it.verb == verbConflict:
		return it, secrets{}, nil
	case data == nil && it.step != nil:
		it.set(verbRecreate, "generates "+strings.Join(r.secretVars(), ", "))
		return it, secrets{}, nil
	case data == nil:
		it.set(verbCreate, "generates "+strings.Join(r.secretVars(), ", "))
		return it, secrets{}, nil
	}
	e, err := readEnvFile(path)
	if err != nil {
		return nil, secrets{}, err
	}
	sec, missing, err := r.secretsFrom(e)
	if err != nil {
		return nil, secrets{}, err
	}
	it.ours = it.step.SHA256 == it.sum || it.step.SHA256 == "" && r.onlySetupLines(e)
	note := ""
	if !it.ours {
		note = "it changed since setup wrote it, so rollback will leave it"
	}
	if len(missing) > 0 {
		it.set(verbUpdate, strings.Join(append([]string{"adds " + strings.Join(missing, ", ")}, nonEmpty(note)...), "; "))
	} else {
		it.set(verbKeep, note)
	}
	return it, sec, nil
}

// onlySetupLines reports whether the env file holds nothing setup did not
// write: its header and one line per variable setup generates.
func (r *run) onlySetupLines(e *envFile) bool {
	header := strings.Split(envHeader, "\n")
	vars := r.secretVars()
	seen := map[string]bool{}
	for _, line := range e.lines {
		if slices.Contains(header, line) {
			continue
		}
		name, _, ok := strings.Cut(line, "=")
		if !ok || !slices.Contains(vars, name) || seen[name] {
			return false
		}
		seen[name] = true
	}
	return true
}

// planProfilesFile decides about profiles.json. Apply writes it anew each
// time, so a recorded file must still hold what setup wrote: its checksum
// matches, or it is byte for byte what setup writes for the profiles
// recorded (the proof for a manifest that records no checksum).
func (r *run) planProfilesFile() (*item, error) {
	path := r.path(ProfilesFile)
	it, data, err := r.planFile(kindProfilesFile, ProfilesFile, "profiles file "+path)
	if err != nil || it.verb == verbConflict {
		return it, err
	}
	it.set(verbWrite, "")
	if data == nil || it.step.SHA256 == it.sum {
		return it, nil
	}
	if want, err := r.profilesFileContent(); err != nil || bytes.Equal(data, want) {
		return it, err
	}
	if it.step.SHA256 == "" {
		it.set(verbConflict, "setup cannot tell that it wrote it (the manifest records no checksum for it); move it away")
	} else {
		it.set(verbConflict, "changed since setup wrote it; move it away")
	}
	return it, nil
}

func nonEmpty(s string) []string {
	if s == "" {
		return nil
	}
	return []string{s}
}

// planUser decides about the service user. The manifest records the id of
// the user setup created: a user with the name but another id replaced it.
func (r *run) planUser(ctx context.Context, db database, it *item, sec secrets, lostPassword bool) error {
	name := r.cfg.Artex.Username
	exists, err := db.UserExists(ctx, name)
	if err != nil {
		return err
	}
	switch {
	case exists && it.step == nil:
		it.set(verbConflict, "an ARTEX user with this name exists and was not created by setup; set artex.username to another name")
		return nil
	case exists && lostPassword:
		it.set(verbConflict, "the user exists but its password is not in the env file; run setup rollback, then setup apply")
		return nil
	case !exists && it.step != nil && it.step.State == stateDone:
		it.set(verbRecreate, "the recorded user is gone")
		return nil
	case !exists:
		it.set(verbCreate, "local account; password from the env file")
		return nil
	}
	id, ours, err := db.LocalUser(ctx, name, sec.servicePassword)
	if err != nil {
		return err
	}
	switch {
	case it.step.State == statePending && !ours:
		it.set(verbConflict, "the user exists with another password; setup cannot tell that it created it")
	case it.step.State == statePending:
		it.adoptID = id
		it.set(verbAdopt, "")
	case it.step.ID == 0 && ours: // a manifest that records no id: the password proves it
		it.adoptID = id
		it.set(verbKeep, "")
	case it.step.ID == 0:
		it.set(verbKeep, "the manifest records no id for it and its password is not the env file's, so rollback will leave it")
	case id != it.step.ID:
		it.set(verbConflict, fmt.Sprintf("a user with this name exists, but it is not the one setup created (id %d): it was replaced; "+
			"delete or rename it in ARTEX, or set artex.username to another name", it.step.ID))
	default:
		it.set(verbKeep, "")
	}
	return nil
}

// planRole decides about the read-only role. The manifest records the OID of
// the role setup created: a role with the name but another OID replaced it.
// A step without an OID (written by an older artex-mcp, or a create that did
// not finish) needs proof that the role is setup's: the read-only DSN setup
// wrote to the env file, with the password setup generated, logs in as it.
func (r *run) planRole(ctx context.Context, db database, it *item, sec secrets) error {
	oid, err := db.RoleOID(ctx)
	if err != nil {
		return err
	}
	exists := oid != 0
	switch {
	case exists && it.step == nil:
		it.set(verbConflict, "the role exists and was not created by setup; drop it with deploy/sql/brain_ro_drop.sql if it is a leftover")
		return nil
	case exists && it.step.OID != 0 && it.step.OID != oid:
		it.set(verbConflict, fmt.Sprintf("a role with this name exists, but it is not the one setup created (OID %d): it was replaced; "+
			"drop it with deploy/sql/brain_ro_drop.sql if it is a leftover", it.step.OID))
		return nil
	case exists && it.step.OID == 0:
		ours, err := r.provesRole(ctx, db, oid, sec)
		switch {
		case err != nil:
			return err
		case ours:
			it.adoptOID = oid
		case r.cfg.Artex.RODSNEnv == "" && it.step.State == stateDone:
			// Apply leaves it as it is, like a user whose id the manifest lacks.
			it.set(verbKeep, "the manifest records no OID for it and setup cannot log in as it (artex.ro_dsn_env is empty), so rollback will leave it")
			return nil
		default:
			it.set(verbConflict, "the manifest records no OID for it and setup cannot log in as it with the read-only DSN in the env file, "+
				"so setup cannot tell that it created it; drop it with deploy/sql/brain_ro_drop.sql if it is a leftover")
			return nil
		}
	}
	switch {
	case r.cfg.Artex.RODSNEnv == "":
		it.set(verbKeep, "artex.ro_dsn_env is empty, so it is not refreshed; rollback removes it")
	case exists:
		it.set(verbUpdate, "views and password are applied again")
	case it.step != nil && it.step.State == stateDone:
		it.set(verbRecreate, "the recorded role is gone")
	default:
		it.set(verbCreate, "")
	}
	return nil
}

// provesRole reports whether the role with the OID is the one setup created:
// the read-only DSN in the env file logs in as it. Setup generated that
// password, and only setup sets it.
func (r *run) provesRole(ctx context.Context, db database, oid uint32, sec secrets) (bool, error) {
	if !sec.roDSN.IsSet() {
		return false, nil
	}
	got, ok, err := db.RoleLogin(ctx, sec.roDSN)
	if err != nil {
		return false, err
	}
	return ok && got == oid, nil
}

// desiredProfiles lists the profiles Apply manages: one per label and the
// upstream one, then any recorded profile whose label is no longer asked for.
func (r *run) desiredProfiles(labels []string) []*item {
	var items []*item
	add := func(label, model, fresh string) {
		it := &item{kind: kindProfile, label: label, model: model, name: fresh, step: r.findProfile(model)}
		if it.step != nil {
			it.name = it.step.Name
		}
		items = append(items, it)
	}
	for _, l := range labels {
		add(l, core.RouteAgentPrefix+l, profileName(l))
	}
	add("", core.RouteUpstream, upstreamProfileName(r.cfg.Upstream.Model))

	// A new profile whose name another profile has (a recorded one, or two
	// labels that read alike) is named after its raw label.
	taken := map[string]int{}
	for _, it := range items {
		taken[it.name]++
	}
	if r.m != nil {
		for _, s := range r.m.Steps {
			if s.Kind == kindProfile && !slices.ContainsFunc(items, func(it *item) bool { return it.step == s }) {
				taken[s.Name]++
			}
		}
	}
	for _, it := range items {
		if it.step == nil && it.label != "" && taken[it.name] > 1 {
			it.name = it.label + " (MCP)"
		}
	}
	for _, it := range items {
		it.what = fmt.Sprintf("ARTEX profile %q (model %s)", it.name, it.model)
	}

	if r.m != nil {
		for _, s := range r.m.Steps {
			if s.Kind == kindProfile && !slices.ContainsFunc(items, func(it *item) bool { return it.step == s }) {
				items = append(items, &item{kind: kindProfile, verb: verbKeep, step: s, name: s.Name, model: s.Model, label: s.Label,
					what: fmt.Sprintf("ARTEX profile %q (model %s)", s.Name, s.Model),
					why:  "no longer asked for; setup rollback removes it"})
			}
		}
	}
	return items
}

func (r *run) planProfile(it *item, list []artexapi.Profile, sec secrets) {
	lostKey := !sec.modelPortKey.IsSet()
	var byID, byName *artexapi.Profile
	for i := range list {
		p := &list[i]
		if it.step != nil && it.step.State == stateDone && int64(p.ID) == it.step.ID {
			byID = p
		}
		if p.Name == it.name {
			byName = p
		}
	}
	switch {
	case byID != nil && lostKey:
		it.set(verbConflict, "the profile exists but the model-port key it holds is not in the env file; run setup rollback, then setup apply")
	case byID != nil && len(profileChanges(it.step, *byID, sec.modelPortKey)) > 0:
		it.set(verbKeep, fmt.Sprintf("profile #%d was changed in ARTEX (%s); setup leaves it alone, and rollback will too",
			byID.ID, strings.Join(profileChanges(it.step, *byID, sec.modelPortKey), "; ")))
	case byID != nil:
		it.set(verbKeep, fmt.Sprintf("profile #%d", byID.ID))
	case byName != nil && it.step != nil && it.step.State == statePending &&
		len(profileChanges(it.step, *byName, sec.modelPortKey)) == 0:
		if lostKey {
			it.set(verbConflict, "the profile exists but the model-port key it holds is not in the env file; run setup rollback, then setup apply")
		} else {
			it.adoptID = int64(byName.ID)
			it.set(verbAdopt, fmt.Sprintf("profile #%d", byName.ID))
		}
	case byName != nil:
		it.set(verbConflict, fmt.Sprintf("profile #%d has this name and was not created by setup; rename or delete it in ARTEX", byName.ID))
	case it.step != nil && it.step.State == stateDone:
		it.set(verbRecreate, "the recorded profile is gone")
	default:
		it.set(verbCreate, "")
	}
}

func conflicts(items []*item) int {
	n := 0
	for _, it := range items {
		if it.verb == verbConflict {
			n++
		}
	}
	return n
}

func (r *run) printPlan(items []*item) {
	for _, it := range items {
		what := it.what
		if it.why != "" {
			what += ": " + it.why
		}
		r.line(it.verb, what)
	}
}

// preview prints the plan. It changes nothing: no directory, no lock, no
// manifest.
func preview(ctx context.Context, o Options, d deps) error {
	r, err := newRun(o, d, false)
	if err != nil {
		return err
	}
	if err := r.loadManifest(); err != nil {
		return err
	}
	labels, err := r.labels(ctx)
	if err != nil {
		return err
	}
	var src sources
	if o.AdminDSN.IsSet() {
		src.db = d.db(o.AdminDSN)
	}
	if o.AdminUser != "" && o.AdminPass.IsSet() {
		api, err := d.profiles(r.adminOptions())
		if err != nil {
			return err
		}
		defer api.Close(context.WithoutCancel(ctx))
		if src.profiles, err = api.Profiles(ctx); err != nil {
			return fmt.Errorf("setup: list ARTEX's profiles: %w", err)
		}
		src.listed = true
	}
	items, err := r.plan(ctx, src, labels)
	if err != nil {
		return err
	}
	state := "no manifest yet"
	if r.m != nil {
		state = fmt.Sprintf("manifest with %d step(s)", len(r.m.Steps))
	}
	r.printf("artex-mcp setup preview: nothing is changed (state directory %s: %s)\n", r.dir, state)
	r.printPlan(items)
	if len(labels) == 0 {
		r.printf("No agent labels: the tokens file has no principals. Add tokens, then apply again to add their profiles.\n")
	}
	r.printf("Profiles point at %s. ARTEX must be allowed to call it: ARTEX_LLM_PRIVATE_ENDPOINTS on the ARTEX panel must list %s.\n",
		r.baseURL, r.privateEndpoint())
	if n := conflicts(items); n > 0 {
		return fmt.Errorf("setup: %d conflict(s): apply would refuse", n)
	}
	return nil
}

// adminOptions is the ARTEX account that creates and deletes profiles.
func (r *run) adminOptions() artexapi.Options {
	return artexapi.Options{BaseURL: r.cfg.Artex.URL, Username: r.o.AdminUser, Password: r.o.AdminPass}
}
