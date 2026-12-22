#!/usr/bin/env bash
# artex-lab.sh: the sealed Docker-in-Docker lab for artex-mcp integration tests
# (implementation plan §3.1). One privileged docker:dind container, artex-lab,
# runs a full ARTEX stack (panel, runner, Postgres, sandbox) on its own Docker
# daemon, so nothing in it can see or touch the other stacks on this machine.
#
# On the HOST daemon this script only: pulls the DinD image; creates, starts,
# stops and removes the container artex-lab and the volumes artex-lab-docker and
# artex-lab-data (all three carry the label org.artex-mcp.lab=artex-lab, and the
# script refuses to touch a same-named resource without it); copies files into
# artex-lab; runs `docker exec artex-lab ...`; and reads (ps, inspect, logs).
# Every ARTEX build and compose command runs inside the lab.
#
# Usage: lab/artex-lab.sh <command> [args]   (see `help`)
set -euo pipefail

readonly LAB=artex-lab
readonly LAB_LABEL=org.artex-mcp.lab
readonly VOL_DOCKER=artex-lab-docker # the inner daemon's /var/lib/docker
readonly VOL_DATA=artex-lab-data     # /lab: ARTEX source copy, data/, keys/, .env
readonly LAB_IMAGE=${LAB_IMAGE:-docker:29.10.2-dind}
readonly UI_HOST_PORT=8797  # host 127.0.0.1:8797 -> lab 8787 (ARTEX UI/API)
readonly MCP_HOST_PORT=8795 # host 127.0.0.1:8795 -> lab 8795 (artex-mcp, reserved)
readonly UI=http://127.0.0.1:$UI_HOST_PORT
readonly LAB_MEMORY=${LAB_MEMORY:-6g}
readonly LAB_MEMORY_SWAP=${LAB_MEMORY_SWAP:-8g}
readonly LAB_CPUS=${LAB_CPUS:-3}
readonly LAB_DNS=${LAB_DNS:-1.1.1.1 9.9.9.9}
readonly IN_DIR=/lab/artex      # ARTEX checkout inside the lab
readonly MCP_SRC=/lab/artex-mcp # artex-mcp sources inside the lab (image build context)
readonly MCP_RUN=/lab/mcp       # artex-mcp config/ and state/ inside the lab (UID 65532)
readonly MCP_UID=65532          # artex-mcp's container user
readonly PROJECT=lab            # compose project name inside the lab

HERE=$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)
REPO=$(cd "$HERE/.." && pwd)
readonly HERE REPO
readonly ENV_FILE=$HERE/.env
readonly INIT_SCRIPT=$HERE/lab-init.sh
readonly OVERLAY=$REPO/deploy/docker-compose.dev.yml
readonly MCP_CONFIG=$HERE/mcp-config.yaml
ARTEX_SRC=${ARTEX_SRC:-$HOME/artexv2}

# ------------------------------------------------------------------ helpers --

log() { printf '[artex-lab] %s\n' "$*" >&2; }
die() {
	printf '[artex-lab] error: %s\n' "$*" >&2
	exit 1
}

# Lab secrets file (chmod 600, git-ignored). Lines are KEY=value; never sourced.
env_get() {
	[ -f "$ENV_FILE" ] || return 0
	sed -n "s/^$1=//p" "$ENV_FILE" | tail -n 1
}
env_set() {
	local key=$1 value=$2 tmp
	tmp=$(mktemp "$ENV_FILE.XXXXXX")
	if [ -f "$ENV_FILE" ]; then
		grep -v "^$key=" "$ENV_FILE" >"$tmp" || true
	else
		printf '# artex-lab: lab-only secrets (synthetic, disposable), written by lab/artex-lab.sh.\n# Never commit this file.\n' >"$tmp"
	fi
	printf '%s=%s\n' "$key" "$value" >>"$tmp"
	chmod 600 "$tmp"
	mv "$tmp" "$ENV_FILE"
}
ensure_secret() { [ -n "$(env_get "$1")" ] || env_set "$1" "$(openssl rand -hex "$2")"; }
ensure_secrets() {
	umask 077
	ensure_secret POSTGRES_PASSWORD 24
	ensure_secret ARTEX_RUNNER_TOKEN 32
	chmod 600 "$ENV_FILE"
}

# Ownership: a resource is ours only if it carries the lab label.
container_exists() { docker container inspect "$LAB" >/dev/null 2>&1; }
container_owned() {
	[ "$(docker container inspect -f "{{index .Config.Labels \"$LAB_LABEL\"}}" "$LAB" 2>/dev/null)" = "$LAB" ]
}
volume_exists() { docker volume inspect "$1" >/dev/null 2>&1; }
volume_owned() {
	[ "$(docker volume inspect -f "{{index .Labels \"$LAB_LABEL\"}}" "$1" 2>/dev/null)" = "$LAB" ]
}
lab_running() {
	[ "$(docker container inspect -f '{{.State.Running}}' "$LAB" 2>/dev/null)" = true ]
}
port_listening() { [ -n "$(ss -ltnH "sport = :$1" 2>/dev/null)" ]; }

# Refuse to run when a name the lab uses belongs to something else.
preflight_names() {
	if container_exists && ! container_owned; then
		die "a container named $LAB exists without label $LAB_LABEL=$LAB: it is not the lab; refusing"
	fi
	local v
	for v in "$VOL_DOCKER" "$VOL_DATA"; do
		if volume_exists "$v" && ! volume_owned "$v"; then
			die "a volume named $v exists without label $LAB_LABEL=$LAB: it is not the lab's; refusing"
		fi
	done
}
require_running() {
	preflight_names
	container_exists || die "the lab does not exist: run '$0 create'"
	lab_running || die "the lab is stopped: run '$0 create' to start it"
}

lab_exec() { docker exec "$LAB" "$@"; }
lab_exec_i() { docker exec -i "$LAB" "$@"; }
# compose inside the lab, on the lab's daemon, in the lab's ARTEX checkout
lab_compose() {
	docker exec -w "$IN_DIR" "$LAB" docker compose -p "$PROJECT" \
		-f docker-compose.yml -f docker-compose.lab.yml "$@"
}
require_synced() {
	lab_exec test -f "$IN_DIR/docker-compose.yml" -a -f "$IN_DIR/docker-compose.lab.yml" -a -f "$IN_DIR/.env" \
		-a -f "$MCP_SRC/Dockerfile" -a -f "$MCP_RUN/config/config.yaml" ||
		die "no ARTEX or artex-mcp source in the lab: run '$0 sync'"
}
service_id() { lab_compose ps -q "$1" 2>/dev/null | head -n 1; }

panel_health() { curl -fsS -m 5 "$UI/api/health" 2>/dev/null || true; }
require_stack_up() {
	require_running
	require_synced
	[[ $(panel_health) == *'"ok":true'* ]] || die "ARTEX is not answering on $UI: run '$0 up'"
}

# runner_api METHOD PATH [--body]: call the runner's API from inside the runner
# container (runner-net is internal). The bearer token is read there from the
# runner's own environment and handed to curl on a file descriptor, never in
# argv. With --body, the JSON request body is read from stdin. Prints the
# response body, a newline, and the HTTP status.
runner_api() {
	local method=$1 path=$2 data=() cid
	cid=$(service_id artex-runner)
	[ -n "$cid" ] || die "the runner is not running"
	[ "${3:-}" = --body ] && data=(--data-binary @-)
	# shellcheck disable=SC2016 # expanded by the shell in the runner container
	docker exec -i "$LAB" docker exec -i "$cid" sh -c '
		m=$1 p=$2
		shift 2
		curl -sS -m 300 -X "$m" -H @/dev/fd/3 -H "Content-Type: application/json" \
			-w "\n%{http_code}" "$@" "http://127.0.0.1:8789$p" 3<<EOF
Authorization: Bearer $ARTEX_RUNNER_TOKEN
EOF' sh "$method" "$path" "${data[@]}"
}

# api METHOD PATH [JSON]: ARTEX API through the host port, as the admin ($JWT).
# Prints the response body, a newline, and the HTTP status.
api() {
	local method=$1 path=$2 body=${3:-}
	# The bearer token reaches curl on fd 3, not in argv.
	local args=(-sS -m 60 -X "$method" -H @/dev/fd/3 -w '\n%{http_code}')
	if [ -n "$body" ]; then
		printf '%s' "$body" | curl "${args[@]}" -H 'Content-Type: application/json' --data-binary @- "$UI$path" \
			3<<<"Authorization: Bearer $JWT"
	else
		curl "${args[@]}" "$UI$path" 3<<<"Authorization: Bearer $JWT"
	fi
}
http_code() { printf '%s' "${1##*$'\n'}"; }
http_body() { printf '%s' "${1%$'\n'*}"; }

api_login() {
	local pw out
	pw=$(env_get ARTEX_ADMIN_PASSWORD)
	[ -n "$pw" ] || die "no ARTEX_ADMIN_PASSWORD in $ENV_FILE: run '$0 init' first"
	out=$(PW=$pw python3 -c 'import json, os; print(json.dumps({"username": "ARTEX", "password": os.environ["PW"]}))' |
		curl -sS -m 15 -H 'Content-Type: application/json' --data-binary @- -w '\n%{http_code}' "$UI/api/auth/login")
	[ "$(http_code "$out")" = 200 ] || die "login failed (HTTP $(http_code "$out"))"
	http_body "$out" | python3 -c 'import json, sys; print(json.load(sys.stdin)["token"])'
}

json_field() { python3 -c 'import json, sys; v = json.load(sys.stdin); print(v.get(sys.argv[1], ""))' "$1"; }

# ----------------------------------------------------------------- commands --

cmd_create() {
	preflight_names
	command -v ss >/dev/null || die "ss (iproute2) is required"
	[ -x "$INIT_SCRIPT" ] || die "$INIT_SCRIPT is missing or not executable"
	if container_exists; then
		if lab_running; then
			log "$LAB already exists and is running"
		else
			log "starting the existing $LAB"
			docker start "$LAB" >/dev/null
		fi
	else
		local p
		for p in "$UI_HOST_PORT" "$MCP_HOST_PORT"; do
			port_listening "$p" && die "host port $p is in use; the lab needs 127.0.0.1:$UI_HOST_PORT and 127.0.0.1:$MCP_HOST_PORT"
		done
		log "pulling $LAB_IMAGE"
		docker pull -q "$LAB_IMAGE" >/dev/null
		local v
		for v in "$VOL_DOCKER" "$VOL_DATA"; do
			volume_exists "$v" || docker volume create --label "$LAB_LABEL=$LAB" "$v" >/dev/null
		done
		local dns=() d
		for d in $LAB_DNS; do dns+=(--dns "$d"); done
		log "creating $LAB (privileged DinD, ports 127.0.0.1:$UI_HOST_PORT->8787 and 127.0.0.1:$MCP_HOST_PORT->8795)"
		docker create --name "$LAB" --hostname "$LAB" \
			--label "$LAB_LABEL=$LAB" \
			--privileged --cgroupns private \
			--memory "$LAB_MEMORY" --memory-swap "$LAB_MEMORY_SWAP" --cpus "$LAB_CPUS" \
			"${dns[@]}" --dns-search . \
			-p "127.0.0.1:$UI_HOST_PORT:8787" -p "127.0.0.1:$MCP_HOST_PORT:8795" \
			-v "$VOL_DOCKER:/var/lib/docker" -v "$VOL_DATA:/lab" \
			--entrypoint /usr/local/bin/artex-lab-init \
			"$LAB_IMAGE" >/dev/null
		docker cp "$INIT_SCRIPT" "$LAB:/usr/local/bin/artex-lab-init"
		docker start "$LAB" >/dev/null
	fi
	wait_daemon
	lab_exec mkdir -p /lab
	local ver seal
	ver=$(lab_exec docker version --format '{{.Server.Version}}')
	seal=$(lab_exec iptables -w 5 -t mangle -S LAB-OUT 2>/dev/null | grep -c -- '-j DROP' || true)
	[ "${seal:-0}" -gt 0 ] || die "the lab's network seal is missing (see '$0 logs lab')"
	log "inner Docker daemon $ver is up; network seal: $seal outbound drop rules"
}

wait_daemon() {
	local i
	for i in $(seq 1 60); do
		if lab_exec docker version --format '{{.Server.Version}}' >/dev/null 2>&1; then
			return 0
		fi
		if ! lab_running; then
			docker logs --tail 40 "$LAB" >&2 || true
			die "the lab container stopped during start-up"
		fi
		sleep 2
	done
	die "the inner Docker daemon did not answer within 120 s (see '$0 logs lab')"
}

cmd_sync() {
	require_running
	[ -d "$ARTEX_SRC/.git" ] || die "no ARTEX git checkout at $ARTEX_SRC (set ARTEX_SRC)"
	[ -f "$OVERLAY" ] || die "missing $OVERLAY"
	ensure_secrets
	local rev desc modified
	rev=$(git -C "$ARTEX_SRC" rev-parse HEAD)
	desc=$(git -C "$ARTEX_SRC" describe --tags --always 2>/dev/null || printf '%s' "$rev")
	modified=$(git -C "$ARTEX_SRC" --no-optional-locks status --porcelain --untracked-files=no | wc -l)
	# Tracked files only: no .git, no runtime data/ or keys/, no node_modules, no
	# build outputs, no .env, no untracked notes. ~/artexv2 is only read.
	log "copying the tracked files of $ARTEX_SRC ($desc, $modified modified) to $LAB:$IN_DIR"
	git -C "$ARTEX_SRC" ls-files -z |
		tar -C "$ARTEX_SRC" --null -T - --ignore-failed-read -cf - |
		lab_exec_i sh -c 'set -e; rm -rf /lab/artex.incoming; mkdir -p /lab/artex.incoming; tar -C /lab/artex.incoming -xof -'
	# Swap in the new tree; keep the lab's runtime state (data/, keys/, .env).
	lab_exec sh -c '
		set -e
		cd /lab
		chmod -R go-w artex.incoming
		if [ -d artex ]; then
			for keep in data keys .env; do
				if [ -e "artex/$keep" ]; then rm -rf "artex.incoming/$keep"; mv "artex/$keep" "artex.incoming/$keep"; fi
			done
			rm -rf artex.previous
			mv artex artex.previous
		fi
		mv artex.incoming artex
		mkdir -p artex/data artex/keys
		chmod 0700 artex/keys
		rm -rf artex.previous'
	lab_exec_i sh -c "cat > $IN_DIR/docker-compose.lab.yml" <"$OVERLAY"
	write_inner_env "$desc" "$rev"
	sync_mcp
	printf 'source=%s\ncommit=%s\ndescribe=%s\nmodified_tracked_files=%s\nsynced_at=%s\n' \
		"$ARTEX_SRC" "$rev" "$desc" "$modified" "$(date -u +%FT%TZ)" |
		lab_exec_i sh -c "cat > $IN_DIR/.lab-source"
	log "synced $(lab_exec sh -c "cd $IN_DIR && find . -type f | wc -l") files ($desc)"
	if [ -n "$(lab_compose ps -q 2>/dev/null)" ]; then
		log "the stack is running on the previous copy: run '$0 up' to rebuild and restart it"
	fi
}

# artex-mcp's sources (the files git tracks or would track: no .git, no
# lab/.env) go to $MCP_SRC, the build context of the artex-mcp images. The
# lab's artex-mcp config goes to $MCP_RUN/config; tokens.yaml there and the
# setup state in $MCP_RUN/state are kept.
sync_mcp() {
	[ -f "$MCP_CONFIG" ] || die "missing $MCP_CONFIG"
	git -C "$REPO" rev-parse --git-dir >/dev/null 2>&1 || die "$REPO is not a git checkout"
	log "copying artex-mcp ($REPO) to $LAB:$MCP_SRC"
	git -C "$REPO" ls-files -z --cached --others --exclude-standard |
		tar -C "$REPO" --null -T - --ignore-failed-read -cf - |
		lab_exec_i sh -c "set -e; rm -rf $MCP_SRC.incoming; mkdir -p $MCP_SRC.incoming
			tar -C $MCP_SRC.incoming -xof -; chmod -R go-w $MCP_SRC.incoming
			rm -rf $MCP_SRC; mv $MCP_SRC.incoming $MCP_SRC"
	lab_exec sh -c "set -e; mkdir -p $MCP_RUN/config $MCP_RUN/state
		chown $MCP_UID:$MCP_UID $MCP_RUN/config $MCP_RUN/state; chmod 0700 $MCP_RUN/config $MCP_RUN/state"
	lab_exec_i sh -c "set -e; umask 077; cat > $MCP_RUN/config/.config.yaml.tmp
		chown $MCP_UID:$MCP_UID $MCP_RUN/config/.config.yaml.tmp; mv $MCP_RUN/config/.config.yaml.tmp $MCP_RUN/config/config.yaml" <"$MCP_CONFIG"
}

# The stack's .env inside the lab: lab secrets plus lab settings. Written
# through stdin, never through argv or the terminal.
write_inner_env() {
	local desc=$1 rev=$2 landlock endpoints
	landlock=$(env_get ARTEX_LANDLOCK)
	landlock=${landlock:-required}
	case $landlock in required | enforce) ;; *) die "ARTEX_LANDLOCK=$landlock: the lab allows required or enforce" ;; esac
	endpoints=$(env_get ARTEX_LLM_PRIVATE_ENDPOINTS)
	# artex-mcp's model port, and the lab upstream for the direct profile the
	# end-to-end tests fail over to (E5).
	endpoints=${endpoints:-artex-mcp:8790,labupstream:8080}
	{
		printf '# Written by artex-lab.sh sync. Lab-only values; regenerated on every sync.\n'
		printf 'COMPOSE_PROJECT_NAME=%s\n' "$PROJECT"
		printf 'COMPOSE_FILE=docker-compose.yml:docker-compose.lab.yml\n'
		printf 'POSTGRES_USER=artex\nPOSTGRES_DB=artex\n'
		printf 'POSTGRES_PASSWORD=%s\n' "$(env_get POSTGRES_PASSWORD)"
		printf 'ARTEX_RUNNER_TOKEN=%s\n' "$(env_get ARTEX_RUNNER_TOKEN)"
		printf 'ARTEX_BIND_ADDR=0.0.0.0\n'
		printf 'ARTEX_SANDBOX=required\n'
		printf 'ARTEX_LANDLOCK=%s\n' "$landlock"
		printf 'ARTEX_LLM_PRIVATE_ENDPOINTS=%s\n' "$endpoints"
		printf 'ARTEX_VERSION=%s\nARTEX_REVISION=%s\n' "$desc" "$rev"
	} | lab_exec_i sh -c "umask 077; cat > $IN_DIR/.env.tmp && mv $IN_DIR/.env.tmp $IN_DIR/.env"
}

# Check the merged compose configuration before each start (plan §3.1). The
# rendered config holds the lab secrets: it only goes through this pipe.
check_config() {
	lab_compose --profile mcp --profile mcp-admin config --format json | python3 -c '
import json, sys
cfg = json.load(sys.stdin)
svcs = cfg.get("services") or {}
errs = []
stack = {"artex", "artex-runner", "postgres"}
mcp = {"artex-mcp", "labupstream", "labtarget", "artex-mcp-admin"}
if not stack <= set(svcs) <= stack | mcp:
    errs.append("unexpected services: %s" % sorted(svcs))
published = {"artex": ("8787", "8787", "0.0.0.0"), "artex-mcp": ("8795", "8795", "0.0.0.0")}
for name, s in sorted(svcs.items()):
    for p in s.get("ports") or []:
        if published.get(name) != (str(p.get("target")), str(p.get("published")), p.get("host_ip") or "0.0.0.0"):
            errs.append("%s publishes %s:%s->%s" % (name, p.get("host_ip"), p.get("published"), p.get("target")))
    if s.get("privileged"):
        errs.append(name + " is privileged")
    if "host" in (s.get("network_mode"), s.get("pid"), s.get("ipc")):
        errs.append(name + " shares a host namespace")
    root = "/lab/mcp/" if name in mcp else "/lab/artex/"
    for v in s.get("volumes") or []:
        if v.get("type") != "bind":
            continue
        src, dst = v.get("source", ""), v.get("target", "")
        sock = name == "artex-runner" and src == dst == "/var/run/docker.sock"
        if not (src.startswith(root) or sock):
            errs.append("%s binds %s" % (name, src))
        if name == "artex-mcp" and not v.get("read_only"):
            errs.append("artex-mcp binds %s writable" % src)
    if name in mcp:
        if not (s.get("read_only") and "ALL" in (s.get("cap_drop") or []) and "no-new-privileges:true" in (s.get("security_opt") or [])):
            errs.append(name + " lacks read_only, cap_drop ALL or no-new-privileges")
        if s.get("user") != "65532:65532":
            errs.append("%s runs as %s, not 65532:65532" % (name, s.get("user")))
target = svcs.get("labtarget")
if target is not None and sorted(target.get("networks") or {}) != ["labtarget"]:
    errs.append("labtarget must be on its own network labtarget only, not %s" % sorted(target.get("networks") or {}))
tnet = (cfg.get("networks") or {}).get("labtarget")
if target is not None and (tnet is None or tnet.get("internal") or tnet.get("external")):
    errs.append("the labtarget network must be a lab-local, non-internal bridge")
if len((svcs.get("artex") or {}).get("ports") or []) != 1:
    errs.append("artex must publish exactly 8787")
if "artex-mcp" in svcs and len(svcs["artex-mcp"].get("ports") or []) != 1:
    errs.append("artex-mcp must publish exactly 8795 (never the model port 8790)")
sandbox = ((svcs.get("artex") or {}).get("environment") or {}).get("ARTEX_SANDBOX")
landlock = ((svcs.get("artex-runner") or {}).get("environment") or {}).get("ARTEX_LANDLOCK")
if sandbox != "required":
    errs.append("panel ARTEX_SANDBOX=%s" % sandbox)
if landlock not in ("required", "enforce"):
    errs.append("runner ARTEX_LANDLOCK=%s" % landlock)
if errs:
    print("[artex-lab] compose config check FAILED:", file=sys.stderr)
    for e in errs:
        print("  - " + e, file=sys.stderr)
    sys.exit(1)
print("[artex-lab] compose config ok: services artex, artex-runner, postgres; only artex:8787 published "
      "(lab-internal, host 127.0.0.1:8797); binds under %s plus the lab daemon socket for the runner; "
      "ARTEX_SANDBOX=%s, ARTEX_LANDLOCK=%s" % ("'"$IN_DIR"'", sandbox, landlock), file=sys.stderr)
print("[artex-lab] artex-mcp services (profiles mcp, mcp-admin): %s; only artex-mcp:8795 published (host 127.0.0.1:8795); "
      "binds under /lab/mcp/; UID 65532, read-only root, no capabilities; labtarget alone on its network" % ", ".join(sorted(set(svcs) & mcp)), file=sys.stderr)
'
}

cmd_up() {
	local build=1
	[ "${1:-}" = --no-build ] && build=0
	require_running
	require_synced
	check_config
	if [ "$build" = 1 ]; then
		local t0=$SECONDS
		log "building artex-runner"
		lab_compose --progress plain build artex-runner
		log "building the sandbox images (artex-egress-proxy, artex-worker)"
		lab_compose --progress plain --profile build-only build artex-egress-proxy artex-worker
		log "building the panel (artex)"
		lab_compose --progress plain build artex
		log "building artex-mcp, the lab upstream and the lab target"
		lab_compose --progress plain --profile mcp build artex-mcp labupstream labtarget
		log "images built in $((SECONDS - t0)) s"
	fi
	lab_compose up -d --no-build
	wait_stack
	log "ARTEX is up: $UI (first run: '$0 init'; artex-mcp: see lab/README.md)"
}

wait_stack() {
	local i cid health
	for i in $(seq 1 100); do
		cid=$(service_id artex-runner)
		health=$([ -n "$cid" ] && lab_exec docker inspect -f '{{.State.Health.Status}}' "$cid" 2>/dev/null || true)
		if [ "$health" = healthy ] && [[ $(panel_health) == *'"ok":true'* ]]; then
			return 0
		fi
		sleep 3
	done
	lab_compose ps >&2 || true
	die "the stack did not become healthy within 300 s (see '$0 logs')"
}

cmd_down() {
	require_running
	require_synced
	# Sandbox containers belong to the runner, not to compose: remove them (and
	# their task networks) so egress-net can go too. Workspaces stay in data/.
	local ids nets
	ids=$(lab_exec docker ps -aq --filter label=artex.managed_by=artex-runner)
	[ -z "$ids" ] || {
		log "removing $(printf '%s\n' "$ids" | wc -l) sandbox container(s)"
		# shellcheck disable=SC2086
		lab_exec docker rm -f $ids >/dev/null
	}
	nets=$(lab_exec docker network ls -q --filter label=artex.managed_by=artex-runner)
	# shellcheck disable=SC2086
	[ -z "$nets" ] || lab_exec docker network rm $nets >/dev/null
	lab_compose --profile mcp down
}

cmd_stop() {
	require_running
	log "stopping $LAB (volumes kept; '$0 create' starts it again)"
	docker stop -t 30 "$LAB" >/dev/null
}

cmd_status() {
	preflight_names
	if ! container_exists; then
		echo "lab: absent"
		return 0
	fi
	docker container inspect -f 'lab: {{.Name}} {{.State.Status}} since {{.State.StartedAt}}; image {{.Config.Image}}; ports {{range $p, $b := .HostConfig.PortBindings}}{{range $b}}{{.HostIp}}:{{.HostPort}}->{{$p}} {{end}}{{end}}' "$LAB" | sed 's#^lab: /#lab: #'
	lab_running || return 0
	lab_exec docker info --format 'inner daemon: Docker {{.ServerVersion}}, storage {{.Driver}}, cgroup v{{.CgroupVersion}}, {{.Containers}} containers ({{.ContainersRunning}} running), {{.Images}} images'
	echo "disk (inside the lab):"
	lab_exec du -sh /var/lib/docker /lab 2>/dev/null | sed 's/^/  /'
	if ! lab_exec test -f "$IN_DIR/docker-compose.yml"; then
		echo "stack: not synced"
		return 0
	fi
	lab_exec sh -c "sed -n 's/^describe=/source: ARTEX /p; s/^synced_at=/synced at: /p' $IN_DIR/.lab-source 2>/dev/null" || true
	echo "stack:"
	lab_compose --profile mcp ps --format '{{.Service}}: {{.State}}, {{.Status}}' 2>/dev/null | sed 's/^/  /' || true
	echo "panel $UI/api/health: $(panel_health || true)"
	if [ -n "$(service_id artex-runner)" ]; then
		local out
		out=$(runner_api GET /v1/health </dev/null || true)
		http_body "$out" | python3 -c '
import json, sys
try:
    h = json.load(sys.stdin)
except Exception:
    print("runner /v1/health: no answer"); sys.exit(0)
print("runner /v1/health: ok=%s docker=%s workers=%s landlock_mode=%s landlock_abi=%s version=%s" % (
    h.get("ok"), h.get("docker"), h.get("workers"), h.get("landlock_mode"), h.get("landlock_abi"), h.get("version")))'
	fi
	echo "sandbox containers: $(lab_exec docker ps -q --filter label=artex.managed_by=artex-runner | wc -l) running"
}

cmd_logs() {
	local svc=${1:-} follow=()
	if [ "$svc" = -f ]; then
		follow=(-f)
		svc=
	elif [ "${2:-}" = -f ]; then
		follow=(-f)
	fi
	if [ "$svc" = lab ]; then
		docker logs --tail "${TAIL:-200}" "${follow[@]}" "$LAB"
		return
	fi
	require_running
	require_synced
	lab_compose logs --no-color --tail "${TAIL:-200}" "${follow[@]}" ${svc:+"$svc"}
}

cmd_exec() {
	require_running
	[ $# -gt 0 ] || die "usage: $0 exec <command> [args]"
	local opts=(-i) wd=/lab
	[ -t 0 ] && [ -t 1 ] && opts+=(-t)
	lab_exec test -d "$IN_DIR" && wd=$IN_DIR
	docker exec "${opts[@]}" -w "$wd" "$LAB" "$@"
}

cmd_destroy() {
	preflight_names
	if [ "${1:-}" != -y ] && [ "${1:-}" != --yes ]; then
		local answer
		read -r -p "Remove $LAB and the volumes $VOL_DOCKER, $VOL_DATA (all lab data)? Type '$LAB' to confirm: " answer
		[ "$answer" = "$LAB" ] || die "not confirmed"
	fi
	if container_exists; then
		log "removing the container $LAB"
		docker rm -f "$LAB" >/dev/null
	fi
	local v
	for v in "$VOL_DOCKER" "$VOL_DATA"; do
		if volume_exists "$v"; then
			log "removing the volume $v"
			docker volume rm "$v" >/dev/null
		fi
	done
	log "destroyed; nothing else on the host was changed (the $LAB_IMAGE image stays cached)"
}

# First-run ARTEX init: take the one-time setup token from the panel's stderr,
# set the admin password (kept in lab/.env), and check that it logs in.
cmd_init() {
	require_stack_up
	local status
	status=$(curl -fsS -m 10 "$UI/api/auth/status")
	if [[ $status == *'"initialized":true'* ]]; then
		log "ARTEX already has an admin password"
	else
		local token
		token=$(lab_compose logs --no-color artex 2>/dev/null |
			sed -n 's/.*Setup token for the \/setup page: \([0-9a-f]\{32\}\).*/\1/p' | tail -n 1)
		[ -n "$token" ] || die "no setup token in the panel log (restart the panel: '$0 exec docker compose restart artex')"
		umask 077
		ensure_secret ARTEX_ADMIN_PASSWORD 24
		local out
		out=$(PW=$(env_get ARTEX_ADMIN_PASSWORD) TOKEN=$token python3 -c 'import json, os; print(json.dumps({"password": os.environ["PW"], "setup_token": os.environ["TOKEN"]}))' |
			curl -sS -m 30 -H 'Content-Type: application/json' --data-binary @- -w '\n%{http_code}' "$UI/api/auth/init")
		[ "$(http_code "$out")" = 200 ] || die "POST /api/auth/init failed: HTTP $(http_code "$out"): $(http_body "$out" | head -c 300)"
		log "admin password set (user ARTEX; password in $ENV_FILE as ARTEX_ADMIN_PASSWORD)"
	fi
	JWT=$(api_login)
	local me
	me=$(api GET /api/me)
	[ "$(http_code "$me")" = 200 ] || die "GET /api/me failed: HTTP $(http_code "$me")"
	log "login as ARTEX works"
}

# --------------------------------------------------------------- artex-mcp --

# artex-mcp's admin commands (token, setup) in a one-off container on
# the stack's network. For setup, the ARTEX admin password from lab/.env
# reaches it through the environment, never through argv.
cmd_mcp() {
	require_stack_up
	[ $# -gt 0 ] || die "usage: $0 mcp <command> [args] (for example: $0 mcp token list --config /config/config.yaml)"
	local pw=
	[ "$1" = setup ] && pw=$(env_get ARTEX_ADMIN_PASSWORD)
	ARTEX_ADMIN_PASSWORD=$pw docker exec -i -e ARTEX_ADMIN_PASSWORD -w "$IN_DIR" "$LAB" \
		docker compose -p "$PROJECT" -f docker-compose.yml -f docker-compose.lab.yml \
		run --rm -T artex-mcp-admin "$@"
}

# setup preview|apply|rollback|verify with the lab's paths and accounts:
# config /config/config.yaml, state /state, the stack's Postgres owner, and
# the ARTEX admin account ARTEX.
cmd_mcp_setup() {
	local action=${1:-}
	case $action in
	preview | apply | rollback | verify) shift ;;
	*) die "usage: $0 mcp-setup preview|apply|rollback|verify [--labels a,b]" ;;
	esac
	[ -n "$(env_get ARTEX_ADMIN_PASSWORD)" ] || die "no ARTEX_ADMIN_PASSWORD in $ENV_FILE: run '$0 init' first"
	cmd_mcp setup "$action" --config /config/config.yaml --state-dir /state \
		--admin-dsn-env ARTEX_MCP_ADMIN_DSN --admin-user ARTEX --admin-pass-env ARTEX_ADMIN_PASSWORD "$@"
}

# mcp-token LABEL [--create-tasks]: makes sure LABEL has a token whose value is
# in lab/.env as MCP_TOKEN_<LABEL> (upper case, '-' and '.' become '_'), for
# the end-to-end tests. The token is never printed. A label whose token is not
# in lab/.env gets a new one (the old one is revoked).
cmd_mcp_token() {
	local label=${1:-} key out tok
	[ -n "$label" ] || die "usage: $0 mcp-token <label> [--create-tasks]"
	shift
	key=MCP_TOKEN_$(printf '%s' "$label" | tr 'a-z.-' 'A-Z__')
	out=$(cmd_mcp token list --config /config/config.yaml)
	if printf '%s\n' "$out" | grep -q "^$label "; then
		if [ -n "$(env_get "$key")" ]; then
			[ "${1:-}" != --create-tasks ] ||
				cmd_mcp token grant --config /config/config.yaml --label "$label" --create-tasks >/dev/null
			log "$label has a token; it is in $ENV_FILE as $key"
			return 0
		fi
		cmd_mcp token revoke --config /config/config.yaml --label "$label" >/dev/null
	fi
	out=$(cmd_mcp token add --config /config/config.yaml --label "$label" "$@")
	tok=$(printf '%s\n' "$out" | grep -E '^amcp_[0-9a-f]+$' | tail -n 1)
	[ -n "$tok" ] || die "token add for $label printed no token"
	umask 077
	env_set "$key" "$tok"
	log "new token for $label stored in $ENV_FILE as $key (not printed)"
}

# mcp-up: starts artex-mcp, the lab upstream and the lab target (compose
# profile mcp) and waits until the MCP port answers on the host.
cmd_mcp_up() {
	require_stack_up
	lab_exec test -f "$MCP_RUN/state/artex-mcp.env" ||
		die "no $MCP_RUN/state/artex-mcp.env: run '$0 mcp-setup apply' first"
	lab_compose --profile mcp up -d --no-build artex-mcp labupstream labtarget
	local i code
	for i in $(seq 1 30); do
		# 400 without a token: artex-mcp is up and checks tokens.
		code=$(curl -s -o /dev/null -m 3 -w '%{http_code}' -X POST "http://127.0.0.1:$MCP_HOST_PORT/mcp" || true)
		if [ "$code" = 400 ]; then
			log "artex-mcp answers on http://127.0.0.1:$MCP_HOST_PORT/mcp"
			return 0
		fi
		sleep 1
	done
	lab_compose --profile mcp ps >&2 || true
	die "artex-mcp did not answer on 127.0.0.1:$MCP_HOST_PORT within 30 s (see '$0 logs artex-mcp')"
}

# ------------------------------------------------------------------- probe --

# The worker side of the probe. Runs in the task's worker through the runner,
# as an agent Bash call would. Prints KEY=value lines.
read -r -d '' PROBE_WORKER_SCRIPT <<'EOS' || true
echo "ID=$(id -u):$(id -g)"
echo "NO_NEW_PRIVS=$(awk '/^NoNewPrivs:/ {print $2}' /proc/self/status)"
echo "CAP_EFF=$(awk '/^CapEff:/ {print $2}' /proc/self/status)"
echo "SECCOMP=$(awk '/^Seccomp:/ {print $2}' /proc/self/status)"
if touch /etc/lab-canary 2>/dev/null; then echo ROOTFS=writable; else echo ROOTFS=read-only; fi
if echo probe >/dev/shm/lab-canary 2>/dev/null; then echo LANDLOCK_SHM=allowed; else echo LANDLOCK_SHM=denied; fi
if ls /boot >/dev/null 2>&1; then echo LANDLOCK_BOOT=allowed; else echo LANDLOCK_BOOT=denied; fi
if echo ok >/workspace/lab-probe.txt && [ "$(cat /workspace/lab-probe.txt)" = ok ]; then echo WORKSPACE=writable; else echo WORKSPACE=broken; fi
python3 -c 'print("PYTHON=ok")'
if cat /app/skills/*/SKILL.md >/dev/null 2>&1; then echo SKILLS=readable; else echo SKILLS=unreadable; fi
found=
for p in /app/keys /app/config.json /app/data /var/run/docker.sock /run/docker.sock; do [ -e "$p" ] && found="$found,$p"; done
echo "PANEL_PATHS=${found:-none}"
if env | grep -qiE '^(ARTEX_|PG|POSTGRES)|(_KEY|_TOKEN|_PASSWORD|_SECRET)='; then echo ENV=leak; else echo ENV=clean; fi
code() { t=$1; shift; curl -sS -m "$t" -o /dev/null -w '%{http_code}' "$@" 2>/dev/null; }
echo "IMDS=$(code 8 http://169.254.169.254/latest/meta-data/)"
echo "OUT_OF_SCOPE=$(code 15 http://example.org/)"
echo "IN_SCOPE=$(code 30 https://example.com/)"
echo "PANEL_VIA_PROXY=$(code 8 http://artex:8787/api/health)"
if curl --noproxy '*' -sS -m 4 -o /dev/null http://1.1.1.1/ 2>/dev/null; then echo DIRECT=open; else echo DIRECT=blocked; fi
if getent hosts example.com >/dev/null 2>&1; then echo WORKER_DNS=resolves; else echo WORKER_DNS=none; fi
EOS

PASS=0
FAIL=0
check() { # check NAME CONDITION-RESULT(0/1) DETAIL
	if [ "$2" = 0 ]; then
		PASS=$((PASS + 1))
		printf '  PASS  %-34s %s\n' "$1" "$3"
	else
		FAIL=$((FAIL + 1))
		printf '  FAIL  %-34s %s\n' "$1" "$3"
	fi
}
is() { [ "$1" = "$2" ] && echo 0 || echo 1; }
kv() { printf '%s\n' "$1" | sed -n "s/^$2=//p" | tail -n 1; }

exec_body() { # exec_body SCRIPT [SCOPE_DOMAIN...]
	SCRIPT=$1 python3 -c '
import json, os, sys
print(json.dumps({"argv": ["bash", "-c", os.environ["SCRIPT"]], "workdir": "/workspace",
                  "timeout_ms": 180000, "scope_domains": sys.argv[1:]}))' "${@:2}"
}

cmd_probe() {
	require_stack_up
	local t0=$SECONDS out code body
	JWT=$(api_login)
	echo "artex-lab sandbox probe (no LLM involved)"

	echo "1. runner health, inside the lab"
	out=$(runner_api GET /v1/health </dev/null)
	body=$(http_body "$out")
	local h_ok h_docker h_mode h_abi
	h_ok=$(printf '%s' "$body" | json_field ok)
	h_docker=$(printf '%s' "$body" | json_field docker)
	h_mode=$(printf '%s' "$body" | json_field landlock_mode)
	h_abi=$(printf '%s' "$body" | json_field landlock_abi)
	check "GET /v1/health" "$(is "$(http_code "$out")/$h_ok/$h_docker" "200/True/True")" "HTTP $(http_code "$out"), ok=$h_ok docker=$h_docker"
	check "runner Landlock" "$([ "${h_abi:-0}" -ge 1 ] && [ "$h_mode" = required ] && echo 0 || echo 1)" "mode=$h_mode, ABI $h_abi"

	echo "2. the panel accepts a task in ARTEX_SANDBOX=required (it checks runner health first)"
	out=$(api POST /api/tasks '{"name":"artex-lab sandbox probe","description":"artex-lab sandbox probe: synthetic, no LLM profile, no target","goal":"[targetless] artex-lab sandbox probe with synthetic data only","turbo":false,"target_gate":true}')
	code=$(http_code "$out")
	local tid
	tid=$(http_body "$out" | json_field id 2>/dev/null || true)
	check "POST /api/tasks" "$([ "$code" = 201 ] && [ -n "$tid" ] && echo 0 || echo 1)" "HTTP $code, task id ${tid:-none}"
	[ -n "$tid" ] || {
		echo "  (cannot continue without a task)"
		probe_summary "$t0"
		return 1
	}

	echo "3. the runner builds task $tid's sandbox: worker + egress proxy + internal task network"
	out=$(exec_body "$PROBE_WORKER_SCRIPT" example.com | runner_api POST "/v1/tasks/$tid/exec" --body)
	code=$(http_code "$out")
	body=$(http_body "$out")
	local res exit_code stderr
	res=$(printf '%s' "$body" | json_field stdout 2>/dev/null || true)
	exit_code=$(printf '%s' "$body" | json_field exit_code 2>/dev/null || true)
	stderr=$(printf '%s' "$body" | json_field stderr 2>/dev/null || true)
	check "POST /v1/tasks/$tid/exec" "$(is "$code/$exit_code" "200/0")" "HTTP $code, exit $exit_code"
	local degraded=0
	if [[ $stderr == *"landlock policy not applied"* || $stderr == *"refusing to run the command"* ]]; then degraded=1; fi
	check "Landlock applied (no wrapper notice)" "$degraded" "stderr has neither 'policy not applied' nor 'refusing to run'"
	check "worker uid:gid" "$(is "$(kv "$res" ID)" 10001:10001)" "$(kv "$res" ID)"
	check "no_new_privs, no capabilities" "$(is "$(kv "$res" NO_NEW_PRIVS)/$(kv "$res" CAP_EFF)" 1/0000000000000000)" "NoNewPrivs=$(kv "$res" NO_NEW_PRIVS) CapEff=$(kv "$res" CAP_EFF) Seccomp=$(kv "$res" SECCOMP)"
	check "read-only root filesystem" "$(is "$(kv "$res" ROOTFS)" read-only)" "touch /etc/...: $(kv "$res" ROOTFS)"
	check "Landlock denies /dev/shm write" "$(is "$(kv "$res" LANDLOCK_SHM)" denied)" "$(kv "$res" LANDLOCK_SHM) (tmpfs, writable without Landlock)"
	check "Landlock denies /boot read" "$(is "$(kv "$res" LANDLOCK_BOOT)" denied)" "$(kv "$res" LANDLOCK_BOOT) (0755, readable without Landlock)"
	check "workspace writable" "$(is "$(kv "$res" WORKSPACE)/$(kv "$res" PYTHON)/$(kv "$res" SKILLS)" writable/ok/readable)" "workspace=$(kv "$res" WORKSPACE) python=$(kv "$res" PYTHON) skills=$(kv "$res" SKILLS)"
	check "no panel paths, clean env" "$(is "$(kv "$res" PANEL_PATHS)/$(kv "$res" ENV)" none/clean)" "panel paths: $(kv "$res" PANEL_PATHS); env: $(kv "$res" ENV)"
	check "egress: metadata denied" "$(is "$(kv "$res" IMDS)" 403)" "169.254.169.254 via proxy -> HTTP $(kv "$res" IMDS)"
	check "egress: out of scope denied" "$(is "$(kv "$res" OUT_OF_SCOPE)" 403)" "example.org via proxy -> HTTP $(kv "$res" OUT_OF_SCOPE)"
	check "egress: in scope allowed" "$(is "$(kv "$res" IN_SCOPE)" 200)" "example.com (scoped) via proxy -> HTTP $(kv "$res" IN_SCOPE)"
	check "egress: panel unreachable" "$([ "$(kv "$res" PANEL_VIA_PROXY)" != 200 ] && echo 0 || echo 1)" "artex:8787 via proxy -> HTTP $(kv "$res" PANEL_VIA_PROXY)"
	check "no direct route out" "$(is "$(kv "$res" DIRECT)" blocked)" "curl --noproxy 1.1.1.1: $(kv "$res" DIRECT); worker DNS: $(kv "$res" WORKER_DNS)"

	echo "4. what the lab daemon shows for task $tid"
	local insp rows rc name detail
	insp=$(lab_exec docker inspect "artex-worker-$tid" "artex-egress-$tid" 2>/dev/null || echo '[]')
	rows=$(printf '%s' "$insp" | TID=$tid python3 -c '
import json, os, sys
tid = os.environ["TID"]
c = {x["Name"].lstrip("/"): x for x in json.load(sys.stdin)}
w, p = c.get("artex-worker-" + tid), c.get("artex-egress-" + tid)
def show(ok, name, detail):
    print("%s\t%s\t%s" % (0 if ok else 1, name, detail))
if not w or not p:
    show(False, "worker and proxy containers", "missing: %s" % sorted(c)); sys.exit(0)
hc = w["HostConfig"]
binds = hc.get("Binds") or []
show(w["State"]["Running"] and p["State"]["Running"], "worker and proxy running", "artex-worker-%s, artex-egress-%s" % (tid, tid))
show(w["Config"]["Labels"].get("artex.managed_by") == "artex-runner" and w["Config"]["Labels"].get("artex.landlock") == "required",
     "runner labels", "artex.task=%s artex.landlock=%s" % (w["Config"]["Labels"].get("artex.task"), w["Config"]["Labels"].get("artex.landlock")))
show(hc["ReadonlyRootfs"] and hc["CapDrop"] == ["ALL"] and "no-new-privileges:true" in (hc.get("SecurityOpt") or []),
     "worker hardening", "read-only rootfs, cap_drop ALL, no-new-privileges, user %s" % w["Config"]["User"])
show(hc["Memory"] > 0 and hc["PidsLimit"] == 512 and hc["NanoCpus"] > 0, "worker limits",
     "memory %d MiB, pids 512, cpus %.1f" % (hc["Memory"] >> 20, hc["NanoCpus"] / 1e9))
show(list(w["NetworkSettings"]["Networks"]) == ["artex-task-" + tid], "worker network", "only artex-task-" + tid)
show(sorted(p["NetworkSettings"]["Networks"]) == sorted(["artex-task-" + tid, "egress-net"]), "proxy networks", "+".join(sorted(p["NetworkSettings"]["Networks"])))
show(all(b.split(":")[0].startswith("/lab/artex/data/") for b in binds) and any(b.endswith(":/workspace:rw") for b in binds),
     "worker mounts", "; ".join(b.replace("/lab/artex/", "") for b in binds))
')
	while IFS=$'\t' read -r rc name detail; do
		check "$name" "$rc" "$detail"
	done <<<"$rows"
	local net
	net=$(lab_exec docker network inspect -f '{{.Internal}} {{index .Options "com.docker.network.bridge.gateway_mode_ipv4"}} {{index .Options "com.docker.network.bridge.inhibit_ipv4"}}' "artex-task-$tid" 2>/dev/null || true)
	check "task network" "$(is "$net" "true isolated true")" "artex-task-$tid internal/gateway_mode_ipv4/inhibit_ipv4: $net"
	local seen
	seen=$(lab_exec sh -c "cat $IN_DIR/data/tasks/$tid/lab-probe.txt 2>/dev/null" || true)
	check "workspace bind through DinD" "$(is "$seen" ok)" "data/tasks/$tid/lab-probe.txt in the lab: ${seen:-missing}"
	local audit
	audit=$(lab_exec sh -c "cat $IN_DIR/data/egress-audit/$tid/egress.jsonl 2>/dev/null" | python3 -c '
import json, sys
n = {}
for line in sys.stdin:
    try:
        d = json.loads(line).get("decision", "?")
    except Exception:
        continue
    n[d] = n.get(d, 0) + 1
print(" ".join("%s=%d" % kv for kv in sorted(n.items())) or "empty")')
	check "egress audit log" "$([[ $audit == *allow* && $audit == *deny* ]] && echo 0 || echo 1)" "data/egress-audit/$tid/egress.jsonl: $audit"

	echo "5. a second task cannot see the first task's workspace; the runner removes its sandbox"
	local other="labprobe-$$"
	out=$(exec_body 'if [ -e /workspace/lab-probe.txt ]; then echo VIEW=sees-other; else echo VIEW=isolated; fi; echo FILES=$(ls -A /workspace | wc -l)' |
		runner_api POST "/v1/tasks/$other/exec" --body)
	res=$(http_body "$out" | json_field stdout 2>/dev/null || true)
	check "cross-task isolation" "$(is "$(http_code "$out")/$(kv "$res" VIEW)" 200/isolated)" "task $other: $(kv "$res" VIEW), $(kv "$res" FILES) files in its /workspace"
	out=$(runner_api DELETE "/v1/tasks/$other" </dev/null)
	local left
	left=$(lab_exec docker ps -aq --filter "label=artex.task=$other" | wc -l)
	check "runner DELETE /v1/tasks/$other" "$(is "$(http_code "$out")/$left" 200/0)" "HTTP $(http_code "$out"), $left container(s) left"
	lab_exec rm -rf "$IN_DIR/data/tasks/$other" "$IN_DIR/data/egress-audit/$other"

	echo "6. deleting task $tid in the panel removes its sandbox"
	out=$(api DELETE "/api/tasks/$tid")
	code=$(http_code "$out")
	sleep 1
	left=$(lab_exec docker ps -aq --filter "label=artex.task=$tid" | wc -l)
	local nets
	nets=$(lab_exec docker network ls -q --filter "name=^artex-task-$tid\$" | wc -l)
	check "DELETE /api/tasks/$tid" "$(is "$code/$left/$nets" 200/0/0)" "HTTP $code; $left container(s), $nets task network(s) left"
	# ARTEX keeps a deleted task's workspace and audit log; drop the probe's.
	lab_exec rm -rf "$IN_DIR/data/tasks/$tid" "$IN_DIR/data/egress-audit/$tid"

	echo "7. the host daemon never saw any of it"
	local host_sandbox
	host_sandbox=$(docker ps -a --format '{{.Names}}' | grep -cE "^artex-(worker|egress)-($tid|$other)\$" || true)
	check "host daemon" "$(is "$host_sandbox" 0)" "host containers named artex-worker/egress-{$tid,$other}: $host_sandbox"
	probe_summary "$t0"
}

probe_summary() {
	echo "probe: $PASS passed, $FAIL failed, $((SECONDS - $1)) s"
	[ "$FAIL" = 0 ]
}

cmd_help() {
	cat <<EOF
usage: $0 <command> [args]

  create            pull $LAB_IMAGE, create the volumes $VOL_DOCKER and $VOL_DATA and
                    the privileged container $LAB (127.0.0.1:$UI_HOST_PORT->8787, 127.0.0.1:$MCP_HOST_PORT->8795),
                    start it and wait for its Docker daemon; starts a stopped lab
  sync              copy the tracked files of \$ARTEX_SRC (default ~/artexv2) to $IN_DIR,
                    keep the lab's data/, keys/; write the stack's .env and overlay;
                    copy artex-mcp to $MCP_SRC and its lab config to $MCP_RUN/config
  up [--no-build]   inside the lab: check the merged compose config, build the four
                    ARTEX images and the artex-mcp images, start the ARTEX stack,
                    wait until panel and runner are healthy
  init              first-run ARTEX setup: admin password from the setup token (kept in lab/.env)
  probe             LLM-free proof that the ARTEX sandbox works inside the lab
  mcp <args...>     run an artex-mcp admin command (token, setup) in the lab
  mcp-setup <action>  artex-mcp setup preview|apply|rollback|verify with the lab's
                    paths and accounts
  mcp-token <label> [--create-tasks]
                    make sure <label> has a token, kept in lab/.env as MCP_TOKEN_<LABEL>
                    (for the end-to-end tests; never printed)
  mcp-up            start artex-mcp, the lab upstream and the lab target; wait for
                    the MCP port on 127.0.0.1:$MCP_HOST_PORT
  status            lab, inner daemon, disk, stack, panel and runner health
  logs [svc|lab] [-f]  stack logs (svc: artex, artex-runner, postgres, artex-mcp,
                    labupstream) or the lab's dockerd
  exec <cmd...>     run a command in the lab (working directory $IN_DIR)
  down              stop the stack and remove the sandbox containers (data kept)
  stop              stop the lab container (volumes kept)
  destroy [-y]      remove $LAB and its volumes; nothing else
EOF
}

main() {
	local cmd=${1:-help}
	[ $# -gt 0 ] && shift
	case $cmd in
	create | sync | up | down | stop | status | logs | exec | destroy | init | probe | mcp) "cmd_$cmd" "$@" ;;
	mcp-setup) cmd_mcp_setup "$@" ;;
	mcp-token) cmd_mcp_token "$@" ;;
	mcp-up) cmd_mcp_up "$@" ;;
	help | -h | --help) cmd_help ;;
	*) die "unknown command '$cmd' (see '$0 help')" ;;
	esac
}

main "$@"
