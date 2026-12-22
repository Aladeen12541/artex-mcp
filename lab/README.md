# artex-lab: the sealed ARTEX integration lab

`artex-lab` is one Docker-in-Docker container on the host. A full ARTEX stack
(panel, sandbox runner, Postgres, and the per-task worker and egress proxy
containers) runs inside it on **the lab's own Docker daemon**. Nothing in the
lab can see or touch the other stacks on the same host (another ARTEX stack
among them), and their runners cannot see the lab's containers. This is the
environment of implementation plan §3.1.
artex-mcp and a fake upstream run on the same daemon, next to the panel
("artex-mcp in the lab" below).

ARTEX source: a copy of the tracked files of `~/artexv2` (pinned at `6519b6ed`,
`v0.7.2-173-g6519b6ed`). `~/artexv2` is only read.

## Quick start

```bash
lab/artex-lab.sh create   # pull docker:29.10.2-dind, create volumes + container, start it
lab/artex-lab.sh sync     # copy the ARTEX source into the lab
lab/artex-lab.sh up       # build the 4 ARTEX images inside the lab, start the stack
lab/artex-lab.sh init     # first run only: set the ARTEX admin password
lab/artex-lab.sh probe    # prove the sandbox works in the lab (no LLM involved)
lab/artex-lab.sh status
```

UI and API: <http://127.0.0.1:8797>, user `ARTEX`, password `ARTEX_ADMIN_PASSWORD`
in `lab/.env`.

## Commands

| Command | What it does |
|---|---|
| `create` | Checks the names and host ports, pulls the DinD image, creates the volumes `artex-lab-docker` and `artex-lab-data` and the container `artex-lab`, copies `lab-init.sh` in as its entry point, starts it, waits for the inner daemon and checks the network seal. On an existing lab it only starts it. |
| `sync` | Copies the tracked files of `$ARTEX_SRC` (default `~/artexv2`) to `/lab/artex`: no `.git`, `data/`, `keys/`, `node_modules`, build outputs, `.env` or untracked notes. Keeps the lab's own `data/`, `keys/` (created empty the first time). Writes `/lab/artex/.env` (lab secrets and settings), `/lab/artex/docker-compose.lab.yml` (the overlay) and `/lab/artex/.lab-source` (commit and sync time). Copies this repository (the files git tracks or would track; not `lab/.env`) to `/lab/artex-mcp` and `lab/mcp-config.yaml` to `/lab/mcp/config/config.yaml`; `/lab/mcp/config` and `/lab/mcp/state` are owned by UID 65532, mode 0700. |
| `up [--no-build]` | Inside the lab: checks the merged compose configuration, builds `artex-runner`, `artex-egress-proxy`, `artex-worker`, `artex`, `artex-mcp` and `labupstream`, runs `docker compose up -d` (the ARTEX stack; artex-mcp is started separately), and waits until the runner is healthy and `/api/health` answers through `127.0.0.1:8797`. |
| `init` | First run: reads the one-time setup token from the panel's stderr (`initSetupToken`, `server/auth.go:847`), generates the admin password, calls `POST /api/auth/init`, stores the password in `lab/.env` and checks that it logs in. Does nothing more once a password is set. |
| `probe` | The LLM-free sandbox proof, described below. Exit status 0 when every check passes. |
| `mcp <args...>` | Runs an artex-mcp admin command (`token ...`, `setup ...`) in a one-off `artex-mcp-admin` container on the stack's network. |
| `mcp-setup <action>` | `setup preview\|apply\|rollback\|verify` with the lab's paths and accounts (state in `/lab/mcp/state`, Postgres owner from the stack's `.env`, ARTEX account `ARTEX`). The ARTEX admin password goes from `lab/.env` to the container through the environment. |
| `mcp-token <label> [--create-tasks]` | Makes sure `<label>` has a token and keeps its value in `lab/.env` as `MCP_TOKEN_<LABEL>` (for the end-to-end tests; never printed). A label whose token is not in `lab/.env` gets a new one. |
| `mcp-up` | Starts artex-mcp, the lab upstream and the lab target (compose profile `mcp`, no build) and waits until the MCP port answers on `127.0.0.1:8795`. |
| `status` | Lab container, inner daemon, disk use, stack state, panel and runner health, number of sandbox containers. |
| `logs [svc\|lab] [-f]` | Compose logs of `artex`, `artex-runner`, `postgres`, `artex-mcp` or `labupstream` (all if omitted); `lab` shows the inner dockerd. `TAIL=n` sets the line count. |
| `exec <cmd...>` | Runs a command in the lab, in `/lab/artex` (for example `exec docker compose ps`, `exec docker ps`). |
| `down` | Removes the runner's sandbox containers and networks (task networks, `egress-net`), then `docker compose down` (artex-mcp included). Data, keys, Postgres, artex-mcp's tokens, setup state and turn log stay. |
| `stop` | Stops the lab container; `create` starts it again. |
| `destroy [-y]` | Removes `artex-lab`, `artex-lab-docker` and `artex-lab-data`. Nothing else. |

`ARTEX_SRC`, `LAB_IMAGE`, `LAB_MEMORY` (default `6g`), `LAB_MEMORY_SWAP` (`8g`),
`LAB_CPUS` (`3`) and `LAB_DNS` (`1.1.1.1 9.9.9.9`) can be set in the
environment; the last four apply when `create` makes the container.

## Files

| Path | Role |
|---|---|
| `lab/artex-lab.sh` | The controller. Runs on the host. |
| `lab/lab-init.sh` | Entry point of the lab container: applies the network seal, then starts the stock DinD entrypoint with a unix-socket-only dockerd. |
| `lab/.env` | Lab-only secrets: `POSTGRES_PASSWORD`, `ARTEX_RUNNER_TOKEN`, `ARTEX_ADMIN_PASSWORD`. Mode 600, git-ignored, never printed. Optional settings: `ARTEX_LANDLOCK` (`required` or `enforce`), `ARTEX_LLM_PRIVATE_ENDPOINTS` (default `artex-mcp:8790,labupstream:8080`). |
| `lab/mcp-config.yaml` | artex-mcp's configuration in the lab: ARTEX at `http://artex:8787`, the fake upstream, defaults for the rest. `sync` installs it. |
| `deploy/docker-compose.dev.yml` | The lab overlay for ARTEX's `docker-compose.yml`, copied into the lab as `docker-compose.lab.yml`. It also defines `artex-mcp`, `labupstream` (profile `mcp`) and `artex-mcp-admin` (profile `mcp-admin`). |

Inside the lab, `/lab/artex/.env` sets `COMPOSE_PROJECT_NAME=lab` and
`COMPOSE_FILE=docker-compose.yml:docker-compose.lab.yml`, so a plain
`docker compose ...` in `/lab/artex` uses both files. Containers are
`lab-artex-1`, `lab-artex-runner-1`, `lab-postgres-1`, and once started
`lab-artex-mcp-1`, `lab-labupstream-1`; sandboxes are `artex-worker-<task>` and
`artex-egress-<task>` on `artex-task-<task>`.

## What is isolated, and how

**Its own Docker daemon.** ARTEX builds `artex:local`, `artex-runner:local`,
`artex-worker:local` and `artex-egress-proxy:local`, and its runner adopts or
force-removes containers by name (`artex-worker-<id>`) and label
(`artex.managed_by=artex-runner`) (plan §3). In the lab all of that happens on
the inner daemon: the host's own images (such as the `artex:local` of another
ARTEX stack on the same host), its `egress-net` and other projects' sandbox
containers are not visible from it. The probe checks
that no `artex-worker-*`/`artex-egress-*` container of the probe appears on the
host daemon.

**Host footprint.** The container `artex-lab`, the volumes `artex-lab-docker`
(the inner `/var/lib/docker`, including containerd's store) and
`artex-lab-data` (`/lab`), all labelled `org.artex-mcp.lab=artex-lab`, and the
cached image `docker:29.10.2-dind`. The script refuses to act on a same-named
container or volume without that label, and refuses to create the lab when
host port 8797 or 8795 is taken. On the host daemon it never runs compose,
builds, prune, `rmi` or network commands, and the only things it removes there
are its own labelled container and volumes (`destroy`).

**Mounts.** The lab container has the two volumes and nothing else: no bind
mount, no host Docker socket. Inside, the ARTEX runner mounts the *lab's*
daemon socket, as ARTEX's design requires; the panel and runner bind only
directories under `/lab/artex`, the artex-mcp services only `/lab/mcp/config`
(read-only for `artex-mcp`) and `/lab/mcp/state` (`artex-mcp-admin`). `up`
refuses to start if the merged compose configuration has another service,
another bind, another published port (artex-mcp may publish 8795 only, never
the model port 8790), a privileged service, a host namespace, an artex-mcp
service that is not UID 65532 with a read-only root, `cap_drop: ALL` and
`no-new-privileges`, `ARTEX_SANDBOX` other than `required` or `ARTEX_LANDLOCK`
other than `required`/`enforce`.

**Ports.** Host `127.0.0.1:8797` → lab `8787` (ARTEX UI and API).
Host `127.0.0.1:8795` → lab `8795`, artex-mcp's MCP port (published inside
the lab once artex-mcp runs). Postgres, the recording proxy (8788) and the
model port (8790) are not published. Inside the lab the panel publishes 8787 on all lab addresses so the
host mapping can reach it; the seal below keeps that to the host.

**Network seal** (`lab-init.sh`, mangle table of the lab's namespace, applied
before dockerd starts on every lab start; dockerd never manages that table):

- inbound: a new connection on the host-bridge interface is accepted only from
  the bridge gateway (`172.17.0.1`), where the host's port mappings come from.
  New connections from other containers on the host's default bridge are
  dropped (rule in place; not tested with traffic, see "Verified").
- outbound: a new connection from the lab or anything in it may only go to
  public addresses. The host itself, its other Docker networks, the LAN, the
  tailnet (`100.64.0.0/10`, which includes MagicDNS) and the other private and
  special-use ranges are dropped. IPv6 on that interface is dropped both ways.
- DNS: `1.1.1.1` and `9.9.9.9`, no search domain (the host's tailnet search
  domain is not inherited).
- dockerd listens on its unix socket only (no TCP API, TLS or not).

**Sandbox on.** The overlay fixes `ARTEX_SANDBOX=required` on the panel (no
local fallback) and sets `ARTEX_LANDLOCK=required` on the runner by default, so
a worker that cannot apply the Landlock policy refuses the command (exit 126)
instead of running unconfined. ARTEX's own default is `enforce`.

**Resources.** The lab container is capped at 6 GiB memory (8 GiB with swap)
and 3 CPUs, so builds and tasks cannot take all of the host's memory or CPU.

**Not isolated, by design or by necessity:**

- The lab container is `--privileged` (Docker-in-Docker requires it): root in
  the lab is root on the host kernel. Only synthetic data goes in.
- Everything shares the host kernel: the Landlock ABI the workers get is the
  host's (Linux 7.2), and the inner containers' seccomp and cgroup limits are
  enforced by it.
- AppArmor does not confine containers inside the lab (they run
  `unconfined`): the inner daemon has no `apparmor_parser`, and loading
  profiles would change the host kernel's global AppArmor policy. On a normal
  host, ARTEX's workers also get `docker-default`. The other worker controls
  (uid 10001, read-only root, `cap_drop ALL`, `no-new-privileges`, seccomp,
  Landlock, internal task network, egress proxy) are unaffected.
- The lab reaches the public internet: image builds need it, and so does
  in-scope worker egress.

## artex-mcp in the lab

artex-mcp joins the lab's stack on the default network, next to the panel.
The panel reaches its model port as `artex-mcp:8790` (the stack's `.env` sets
`ARTEX_LLM_PRIVATE_ENDPOINTS=artex-mcp:8790,labupstream:8080`, which ARTEX
requires for a private model URL; `labupstream:8080` is for the direct profile
that E5 fails over to); agents on the host reach its MCP port at
`http://127.0.0.1:8795/mcp`. The upstream is `labupstream`, an offline
OpenAI-compatible server. It runs with `-target`, so ARTEX's goals, planner and
worker turns follow a script that runs the task against the lab target, and
every other completion gets "ok". Nothing leaves the lab. Setup creates the service
user, the read-only role, the profiles "<Label> (MCP)" and "Upstream (via
MCP)", and writes the secrets to `/lab/mcp/state/artex-mcp.env`.

After `create`, `sync`, `up` and `init`:

```bash
# one token per agent; the token is printed once, keep it for the client
lab/artex-lab.sh mcp token add --config /config/config.yaml --label claude-code --create-tasks

# first pass: env file, service user, read-only role. It stops at the
# profiles, because ARTEX cannot resolve artex-mcp until it runs.
lab/artex-lab.sh mcp-setup preview
lab/artex-lab.sh mcp-setup apply

# start artex-mcp and the fake upstream with the env file setup wrote
lab/artex-lab.sh exec docker compose --profile mcp up -d

# second pass: the profiles; then check everything
lab/artex-lab.sh mcp-setup apply
lab/artex-lab.sh mcp-setup verify
lab/artex-lab.sh exec docker compose exec -T artex-mcp /artex-mcp check --config /config/config.yaml
```

Then point a client at `http://127.0.0.1:8795/mcp` with the token
(`docs/clients/`). In the ARTEX UI (<http://127.0.0.1:8797>), pick the profile
"Claude Code (MCP)" for a task to have the agent serve its turns.

Later changes:

```bash
lab/artex-lab.sh mcp token list --config /config/config.yaml
lab/artex-lab.sh mcp token add --config /config/config.yaml --label codex
lab/artex-lab.sh mcp-setup apply                               # adds the new label's profile
lab/artex-lab.sh sync && lab/artex-lab.sh up                   # rebuild after code changes
lab/artex-lab.sh exec docker compose --profile mcp up -d       # restart artex-mcp on the new image
lab/artex-lab.sh logs artex-mcp
```

To remove what setup created, stop artex-mcp first, then roll back:

```bash
lab/artex-lab.sh exec docker compose --profile mcp stop artex-mcp
lab/artex-lab.sh mcp-setup rollback
```

## End-to-end tests

The suite in `test/e2e` (build tag `e2e`) runs on the host against
`127.0.0.1:8795` and `127.0.0.1:8797`; scripted agents (`test/fakeagent`)
serve the turns, `labupstream` plays the same script in scripted mode, and the
only target is `labtarget` (`lab/target`, `10.231.0.10:8080` on its own lab
network), which each test puts in its task's scope. Once per lab, after
`create`, `sync`, `up`, `init` and the setup above:

```bash
lab/artex-lab.sh mcp-token claude-code --create-tasks
lab/artex-lab.sh mcp-token codex
lab/artex-lab.sh mcp-setup apply      # adds the profile of each new label
lab/artex-lab.sh mcp-up
make e2e                               # E1–E9, lease expiry, hygiene, hardening, rollback
make e2e E2E_RUN=TestE4                # one test
make headercheck                       # Phase 0 header check: in process, then live (E1)
make compat                            # ARTEX main and its Norma: header check, N1–N12, E1
```

`make compat` fetches ARTEX main and its Norma into a temporary directory
(`~/artexv2` is only read), rebuilds the lab on ARTEX main for E1, and then
rebuilds it on `ARTEX_SRC`. ARTEX main's database migrations would keep the
pinned ARTEX from starting, so it first saves the lab's state with the stack
stopped (the Postgres and turn-log volumes, ARTEX's `data/` and `keys/`, in
`/lab/compat-snapshot`) and puts it back afterwards. After an interrupted run,
`test/compat.sh restore` does that; a new run refuses to start while a
snapshot is there.

## The sandbox probe

`probe` needs no LLM. It logs in as the admin and:

1. calls the runner's `GET /v1/health` inside the runner container (the bearer
   token stays in the runner's environment): `ok`, `docker`, Landlock mode and
   ABI;
2. creates a panel task (`POST /api/tasks`, `[targetless]` goal, no LLM
   profile, `turbo:false`, `target_gate:true`). In `ARTEX_SANDBOX=required` the
   panel checks runner health first and answers 503 if the runner is down. With
   no LLM profile the task's loops stay idle;
3. calls the runner's `POST /v1/tasks/<id>/exec`, the endpoint the panel uses
   for an agent's `Bash` call, with `example.com` as the task scope. The runner creates
   `artex-worker-<id>`, `artex-egress-<id>` and the internal network
   `artex-task-<id>`, and the command checks from inside the worker: uid
   10001, `NoNewPrivs`, no effective capabilities, read-only root, Landlock
   denials that plain permissions would allow (write to `/dev/shm`, list
   `/boot`), a writable `/workspace`, no panel files or secrets in the
   environment, and egress: metadata 403, out-of-scope host 403, in-scope
   `https://example.com` 200, the panel not reachable, no direct route;
4. inspects the containers and the network on the lab daemon (labels,
   hardening, limits, networks, mounts, isolated gateway mode), the workspace
   file through the bind mount, and the egress audit log (allow and deny
   entries);
5. runs a second, runner-only task, checks it cannot see the first task's
   workspace, and removes its sandbox with `DELETE /v1/tasks/<id>`;
6. deletes the panel task (`DELETE /api/tasks/<id>`) and checks that the panel's
   call to the runner removed the worker, the proxy and the task network;
7. checks that the host daemon has no container of either task.

It does not run an agent: a real `Bash` call from a model needs an LLM or the
fake upstream (plan Phase 0, item 6).

Two Landlock checks would pass for the wrong reason if the image itself
forbade them, so this control was run once: the same worker image, user,
read-only root and `cap_drop ALL`, but started without ARTEX's exec wrapper
(so without Landlock), can write `/dev/shm` and list `/boot`. In the probe,
both are denied.

ARTEX's own sandbox end-to-end tests also run in the lab, in a Go container
on the lab daemon. The temp dir is mounted at the same path, because the
tests hand their temp dirs to the daemon as bind sources:

```bash
lab/artex-lab.sh exec sh -c 'mkdir -p /lab/e2e-tmp && chmod 1777 /lab/e2e-tmp'
lab/artex-lab.sh exec docker run --rm --name lab-artex-e2e \
  -v /var/run/docker.sock:/var/run/docker.sock -v /lab/artex:/src:ro \
  -v /lab/e2e-tmp:/lab/e2e-tmp -v lab-e2e-gomod:/go/pkg/mod -v lab-e2e-gocache:/root/.cache \
  -e TMPDIR=/lab/e2e-tmp -e ARTEX_SANDBOX_DOCKER_TEST=1 -e GOTOOLCHAIN=local \
  -w /src golang:1.26.12-bookworm go test ./sandbox -count=1 -v \
  -run 'TestDockerSandbox|TestDockerLandlock|TestDockerTimeout|TestDockerCommandExit124|TestArtexPot'
```

Result on 2026-12-21 (ARTEX `6519b6ed`): 6 pass, 1 skip.
`TestDockerLandlockModesOnUnsupportedKernel` needs the docker CLI, which the Go
image lacks; it simulates an old kernel and says nothing about this one.

## Verified on 2026-12-21

Host: Kali, kernel 7.2.15, Docker 28.5.2, cgroup v2. Lab: `docker:29.10.2-dind`
(Docker 29.10.2, containerd image store, overlayfs, iptables nf_tables backend).
ARTEX `v0.7.2-173-g6519b6ed`.

| Step | Time |
|---|---|
| `create` (image already pulled) | 6 s; 3 s to start a stopped lab |
| `sync` (2,228 files) | 1 s |
| `up`, first build | 18 min 10 s, of which image builds 17 min 43 s, mostly the panel image (its bbot dependency step alone: 7.6 min) |
| stack back after `stop` + `create` | about 9 s, without `up` (`restart: unless-stopped`) |
| `init` | under 1 s |
| `probe` | 6 s, 31 of 31 checks pass, also after a lab restart and after `down` + `up --no-build` |
| `down` with a live sandbox, then `up --no-build` | 2 s, then 10 s; sandbox and networks gone, admin login kept |
| ARTEX sandbox e2e tests | 54 s with module download and compile |

Also checked: the inner dockerd has no TCP listener; the lab's DNS resolves
through 1.1.1.1/9.9.9.9; from the lab and from the ARTEX panel container inside
it, connections to the host (`172.17.0.1:22`, another stack's `:8790`), the
LAN, `10.0.0.0/8` and the tailnet are dropped by the seal (drop counters
rise) while public HTTPS works; on the host, no container, network or volume
was created besides `artex-lab`, `artex-lab-docker`, `artex-lab-data`, and
8795/8797 listen on 127.0.0.1 only; `status`, `create`, `sync` refuse
when the lab's names carry an unexpected label (tested with a copy of the
script expecting another label), and `destroy` without confirmation removes
nothing. Not checked by traffic: inbound from
another container on the host bridge, since creating one on the host is out
of bounds; the rule is in place, and the host's own path through the gateway
works.

Disk after the first build: about 25 GB in `artex-lab-docker` (images 9.8 GB,
of which the panel image is 7.5 GB; build cache 13.5 GB) and 34 MB in
`artex-lab-data`.

## Teardown

```bash
lab/artex-lab.sh down      # stop ARTEX, keep everything
lab/artex-lab.sh stop      # also stop the lab container
lab/artex-lab.sh destroy   # remove the container and both volumes
```

`destroy` leaves the host as it was, except for the cached
`docker:29.10.2-dind` image. `lab/.env` stays on disk: delete it for fresh
secrets (the Postgres password must match the data volume, so only after
`destroy`).

## Troubleshooting

- **Name or port in use.** `create` stops if a container or volume called
  `artex-lab`, `artex-lab-docker` or `artex-lab-data` exists without the label
  `org.artex-mcp.lab=artex-lab`, or if 127.0.0.1:8797 or :8795 is taken.
  Rename or free the other resource; the script will not touch it.
- **DNS inside the lab.** The host resolves through Tailscale MagicDNS
  (100.100.100.100) and has a tailnet search domain. The seal blocks the
  tailnet, so the lab uses `LAB_DNS` (default `1.1.1.1 9.9.9.9`) and no search
  domain. If public DNS is blocked where you are, set `LAB_DNS` to a public
  resolver that works, then `destroy` and `create`.
- **File ownership after `sync`.** The DinD image's tar (busybox) keeps the
  host uid (1000) when it extracts as root, and a umask-002 checkout has
  group-writable files. `sync` extracts with `-o` and removes group/other write
  bits, so the tree in the lab is root-owned and not group-writable.
- **Harmless dockerd warnings** in `logs lab`: "Running with experimental
  embedded-containerd mode", "failed check for fsverity support", "Failed to
  find nft tool".
- **Slow first `up`.** About 18 minutes, mostly the panel image
  (Chromium, the bbot dependencies, scanner downloads). Later builds use the
  lab's build cache. `up --no-build` restarts without building.
- **Stack not healthy.** `up` waits up to 300 s for the runner health check
  and `/api/health`. See `status`, then `logs artex-runner` or `logs artex`.
- **`init` finds no setup token.** The panel prints it to stderr at start-up
  while no admin password is set. Restart the panel:
  `lab/artex-lab.sh exec docker compose restart artex`, then `init` again.
- **After a host reboot** the lab stays stopped (no restart policy). `create`
  starts it; the seal is applied again before dockerd starts, and the stack
  comes back by itself.
- **Disk.** About 25 GB after the first build. Inside the lab,
  `lab/artex-lab.sh exec docker builder prune -f` frees build cache (lab daemon
  only). `destroy` frees everything.
- **Leftover sandbox containers** after an interrupted run:
  `lab/artex-lab.sh down` removes every runner-managed container and network,
  then the stack. The probe deletes its own tasks, sandboxes, workspaces and
  audit logs.
- **`mcp-setup apply` stops at the profiles** with "ARTEX refused profile …":
  ARTEX resolves the profile's host before it saves it. Start artex-mcp
  (`exec docker compose --profile mcp up -d`), then run `mcp-setup apply`
  again; the finished steps are kept.
- **artex-mcp restarts in a loop** right after `up`: it was started before
  setup wrote `/lab/mcp/state/artex-mcp.env`. Run `mcp-setup apply`, then
  `exec docker compose --profile mcp up -d`. `logs artex-mcp` names the
  missing variables.
- **Editing `artex-lab.sh` during a long `up`.** bash reads scripts as it
  goes. Editors that replace the file are safe; an editor that rewrites it in
  place can make the running copy execute garbage.
