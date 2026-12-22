#!/usr/bin/env bash
# Compatibility check (implementation plan §9.5) and the Phase 0 header check
# (plan §8, Phase 0 item 6): `make compat` and `make headercheck`.
#
#   test/compat.sh              fetch ARTEX main and the Norma it builds with
#                               into a temporary directory, then
#                               1. the header check, in process, against them,
#                               2. the Norma contract tests N1–N13 against that
#                                  Norma,
#                               3. artex-mcp setup verify and E1 in artex-lab
#                                  rebuilt on ARTEX main (E1 also makes the
#                                  live header check).
#                               The lab's state is saved before the switch and
#                               put back afterwards, and the lab is rebuilt on
#                               $ARTEX_SRC: ARTEX main's database migrations
#                               would keep the pinned ARTEX from starting.
#   test/compat.sh headercheck  the header check against $ARTEX_SRC:
#                               (a) in process (test/headercheck),
#                               (b) live: E1 in artex-lab as it runs now; its
#                                   turn log and status.json must show ARTEX's
#                                   real session ids at the model port.
#   test/compat.sh restore      put the lab back after an interrupted run, or
#                               after COMPAT_RESTORE=0.
#
# The local ARTEX checkout ($ARTEX_SRC, default ~/artexv2) is only read and
# nothing is fetched into it. The repository's go.mod files are not changed:
# the checks build with copies of them in the temporary directory. Step 3 and
# (b) need artex-lab up with artex-mcp set up (lab/README.md).
#
# Environment: ARTEX_REPO (default ARTEX's GitHub repository), ARTEX_REF
# (default main), NORMA_REF (default: the version ARTEX_REF pins; for example
# main for Norma's latest), ARTEX_SRC, COMPAT_RESTORE=0 to leave the lab on
# ARTEX main, GO.
set -euo pipefail

cd "$(dirname "$0")/.."
root=$PWD
GO=${GO:-go}
ARTEX_REPO=${ARTEX_REPO:-https://github.com/BaaRai/ARTEX.git}
ARTEX_REF=${ARTEX_REF:-main}
ARTEX_SRC=${ARTEX_SRC:-$HOME/artexv2}
COMPAT_RESTORE=${COMPAT_RESTORE:-1}
readonly NORMA=github.com/Autumn-27/norma
# The lab's state while it runs ARTEX main (inside the lab, never on the host).
readonly SNAPSHOT=/lab/compat-snapshot

log() { printf '[compat] %s\n' "$*" >&2; }
die() {
	log "error: $*"
	exit 1
}
lab() { "$root/lab/artex-lab.sh" "$@"; }

tmp=$(mktemp -d "${TMPDIR:-/tmp}/artex-compat.XXXXXX")
trap 'rm -rf "$tmp"' EXIT

# norma_source DIR: where the ARTEX module at DIR takes Norma from: "module
# PATH VERSION" (its replace, else its requirement) or "dir PATH" (a directory
# replace, relative to DIR unless absolute).
norma_source() {
	"$GO" mod edit -json "$1/go.mod" | python3 -I -c '
import json, sys
mod, norma = json.load(sys.stdin), sys.argv[1]
for r in mod.get("Replace") or []:
    if r["Old"]["Path"] == norma:
        new = r["New"]
        print("module %s %s" % (new["Path"], new["Version"]) if new.get("Version") else "dir " + new["Path"])
        sys.exit()
for r in mod.get("Require") or []:
    if r["Path"] == norma:
        print("module %s %s" % (norma, r["Version"]))
        sys.exit()
sys.exit("go.mod does not use " + norma)' "$NORMA"
}

# norma_replacement DIR: the target of a replace of Norma that builds what
# the ARTEX module at DIR builds (module@version or a directory).
norma_replacement() {
	local kind path ver
	read -r kind path ver < <(norma_source "$1") || return 1
	case $kind/$path in
	module/*) printf '%s@%s\n' "$path" "$ver" ;;
	dir//*) printf '%s\n' "$path" ;;
	*) printf '%s/%s\n' "$1" "$path" ;;
	esac
}

# fetch_norma ARTEX DEST: Norma's source into DEST, from the repository the
# ARTEX module at ARTEX builds it from, at NORMA_REF or else at the version
# ARTEX pins. Prints what it fetched.
fetch_norma() {
	local artex=$1 dest=$2 kind path ver ref
	read -r kind path ver < <(norma_source "$artex") || return 1
	if [ "$kind" = dir ]; then
		[ -z "${NORMA_REF:-}" ] || die "ARTEX builds Norma from its directory $path: NORMA_REF does not apply"
		case $path in /*) ;; *) path=$artex/$path ;; esac
		cp -R "$path" "$dest"
		printf 'the directory %s of ARTEX\n' "${path#"$artex"/}"
		return 0
	fi
	ref=${NORMA_REF:-$ver}
	if [[ $ref =~ [.-][0-9]{14}-([0-9a-f]{12})$ ]]; then # a pseudo-version: its commit
		git clone --quiet --filter=blob:none "https://$path.git" "$dest"
		git -C "$dest" checkout --quiet "${BASH_REMATCH[1]}"
	else # a tag or a branch
		git clone --quiet --depth 1 --branch "$ref" "https://$path.git" "$dest"
	fi
	grep -q "^module $NORMA\$" "$dest/go.mod" || die "$path $ref does not declare the module $NORMA"
	printf '%s %s (commit %s)\n' "$path" "$ref" "$(git -C "$dest" rev-parse --short HEAD)"
}

# headercheck ARTEX NORMA: the in-process header check (test/headercheck)
# built against the ARTEX source at ARTEX and Norma from NORMA (a directory or
# module@version). The test itself runs `go list -m`, so the copied go.mod
# goes through GOFLAGS, not a flag of `go test`.
headercheck() {
	local artex=$1 norma=$2 mod=$tmp/headercheck
	mkdir -p "$mod"
	cp test/headercheck/go.mod test/headercheck/go.sum "$mod/"
	"$GO" mod edit -replace "github.com/Autumn-27/artex=$artex" -replace "artex-mcp=$root" \
		-replace "$NORMA=$norma" "$mod/go.mod"
	log "header check (a), in process: ARTEX $artex, Norma $norma"
	(cd test/headercheck && GOFLAGS="-mod=mod -modfile=$mod/go.mod" "$GO" test -count=1 -v ./... 2>&1) >"$tmp/headercheck.log" || {
		tail -n 40 "$tmp/headercheck.log" >&2
		return 1
	}
	log "header check (a): $(grep -c -- '--- PASS' "$tmp/headercheck.log") tests and subtests pass"
}

# normatests NORMA: N1–N13 with artex-mcp's Norma replaced by NORMA.
normatests() {
	local norma=$1 mod=$tmp/main out=$tmp/norma.log st=0 n
	mkdir -p "$mod"
	cp go.mod go.sum "$mod/"
	"$GO" mod edit -replace "$NORMA=$norma" "$mod/go.mod"
	log "Norma contract tests N1–N13 against Norma $norma"
	GOFLAGS="-mod=mod -modfile=$mod/go.mod" "$GO" test -race -count=1 -run '^TestN([1-9]|1[0-3])_' -v ./test/norma/ >"$out" 2>&1 || st=$?
	grep -E '^(--- |ok|FAIL)' "$out" >&2 || true
	n=$(grep -c '^--- PASS: TestN' "$out" || true)
	if [ "$st" -ne 0 ] || [ "$n" -ne 13 ]; then
		tail -n 30 "$out" >&2
		log "N1–N13: $n of 13 pass"
		return 1
	fi
}

# e1: E1 in artex-lab (test/e2e), which includes the live header check.
e1() {
	"$GO" test -tags e2e -count=1 -v -timeout 20m -run '^TestE1AgentServesEveryRole$' ./test/e2e/
}

# lab_stop: the runner's sandboxes and task networks removed, every container
# of the lab's compose project stopped. By label, so it works whatever compose
# files the lab holds.
lab_stop() {
	lab exec sh -c '
		ids=$(docker ps -aq --filter label=artex.managed_by=artex-runner)
		[ -z "$ids" ] || docker rm -f $ids >/dev/null
		nets=$(docker network ls -q --filter label=artex.managed_by=artex-runner)
		[ -z "$nets" ] || docker network rm $nets >/dev/null
		ids=$(docker ps -q --filter label=com.docker.compose.project=lab)
		[ -z "$ids" ] || docker stop -t 30 $ids >/dev/null'
}

# snapshot_lab: with the stack stopped, saves what ARTEX main could change and
# the pinned ARTEX could not read back: the Postgres volume, ARTEX's data/ and
# keys/, and artex-mcp's turn log (task ids are reused after the restore).
snapshot_lab() {
	log "saving the lab's state in $SNAPSHOT (inside the lab), with the stack stopped"
	lab_stop
	# Written aside and renamed when complete: a snapshot that exists is whole.
	lab exec sh -c '
		set -e
		snap=$1
		rm -rf "$snap.partial"
		mkdir -m 0700 "$snap.partial"
		tar --numeric-owner -C /lab/artex -cf "$snap.partial/artex-files.tar" data keys
		for v in lab_pgdata lab_artex-mcp-data; do
			tar --numeric-owner -C "$(docker volume inspect -f "{{.Mountpoint}}" "$v")" -cf "$snap.partial/$v.tar" .
		done
		mv "$snap.partial" "$snap"' sh "$SNAPSHOT"
}

# restore_lab: puts the saved state back, with the stack stopped. The
# snapshot stays until the lab runs again (lab_back).
restore_lab() {
	log "putting the lab's saved state back from $SNAPSHOT"
	lab exec test -f "$SNAPSHOT/lab_pgdata.tar" || die "no saved lab state in $SNAPSHOT"
	lab_stop
	lab exec sh -c '
		set -e
		snap=$1
		cd /lab/artex
		rm -rf data keys
		tar --numeric-owner -xf "$snap/artex-files.tar"
		for v in lab_pgdata lab_artex-mcp-data; do
			d=$(docker volume inspect -f "{{.Mountpoint}}" "$v")
			find "$d" -mindepth 1 -delete
			tar --numeric-owner -C "$d" -xf "$snap/$v.tar"
		done' sh "$SNAPSHOT"
}

# lab_up SRC: artex-lab rebuilt on the ARTEX checkout at SRC, artex-mcp up.
lab_up() {
	ARTEX_SRC=$1 lab sync && lab up && lab mcp-up
}

# lab_on SRC: lab_up, and artex-mcp's setup verified.
lab_on() {
	lab_up "$1" && lab mcp-setup verify
}

# lab_back: the saved state put back and the lab rebuilt on $ARTEX_SRC; the
# snapshot is removed only then, so a failed attempt can be repeated with
# `test/compat.sh restore`.
lab_back() {
	restore_lab && lab_on "$ARTEX_SRC" && lab exec rm -rf "$SNAPSHOT"
}

case ${1:-all} in
headercheck)
	[ -f "$ARTEX_SRC/go.mod" ] || die "no ARTEX checkout at $ARTEX_SRC (set ARTEX_SRC)"
	a=FAIL b=FAIL
	headercheck "$ARTEX_SRC" "$(norma_replacement "$ARTEX_SRC")" && a=PASS
	log "header check (b), live: E1 in artex-lab ($(lab exec sed -n 's/^describe=//p' /lab/artex/.lab-source 2>/dev/null || echo 'lab not reachable'))"
	e1 && b=PASS
	log "header check against $ARTEX_SRC: (a) in process $a, (b) live $b"
	[ "$a" = PASS ] && [ "$b" = PASS ]
	exit
	;;
restore)
	lab_back
	exit
	;;
all) ;;
*) die "usage: $0 [headercheck|restore]" ;;
esac

if lab exec test -e "$SNAPSHOT"; then
	die "the lab holds the state of an earlier run that was not put back ($SNAPSHOT): run '$0 restore' first"
fi

log "fetching ARTEX $ARTEX_REF from $ARTEX_REPO into $tmp/artex"
git clone --quiet --depth 1 --branch "$ARTEX_REF" "$ARTEX_REPO" "$tmp/artex"
rev=$(git -C "$tmp/artex" log -1 --format='%h %cs')
log "ARTEX $ARTEX_REF is $rev; fetching its Norma into $tmp/norma"
norma=$(fetch_norma "$tmp/artex" "$tmp/norma")
log "Norma: $norma"

declare -A result
headercheck "$tmp/artex" "$tmp/norma" && result[headercheck]=PASS || result[headercheck]=FAIL
normatests "$tmp/norma" && result[norma]=PASS || result[norma]=FAIL

restored=1
if snapshot_lab; then
	if lab_up "$tmp/artex"; then
		log "artex-mcp setup verify, then E1, in artex-lab on ARTEX $rev"
		lab mcp-setup verify && result[verify]=PASS || result[verify]=FAIL
		e1 && result[e1]=PASS || result[e1]=FAIL
	else
		result[verify]="FAIL (the lab did not come up on ARTEX $rev)"
		result[e1]=${result[verify]}
	fi
	if [ "$COMPAT_RESTORE" = 1 ]; then
		log "putting the lab back on $ARTEX_SRC"
		if ! lab_back; then
			restored=0
			log "warning: the lab did not come back on $ARTEX_SRC; run: $0 restore"
		fi
	else
		log "the lab stays on ARTEX $rev (COMPAT_RESTORE=0); '$0 restore' puts it back"
	fi
else
	result[verify]="FAIL (could not save the lab's state; the lab was not switched)"
	result[e1]=${result[verify]}
	lab exec rm -rf "$SNAPSHOT.partial" || true
	if ! { lab up --no-build && lab mcp-up; }; then
		restored=0
		log "warning: the lab did not start again; run: lab/artex-lab.sh up --no-build && lab/artex-lab.sh mcp-up"
	fi
fi

status=0
log "ARTEX $ARTEX_REF $rev, Norma $norma:"
for k in headercheck norma verify e1; do
	log "  $k: ${result[$k]}"
	[ "${result[$k]}" = PASS ] || status=1
done
[ "$restored" = 1 ] || status=1
exit $status
