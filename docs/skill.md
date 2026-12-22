# The `artex` agent skill

artex-mcp ships an agent skill, `skills/artex`, that teaches an agent two jobs: how to drive ARTEX through the artex MCP server, and how to serve as ARTEX's LLM brain. The same directory works unchanged in Claude Code, Codex and Hermes. The binary embeds the skill and can install it.

| File | Contents |
|---|---|
| `SKILL.md` | Tool names per client, the 23 tools, access grants, the operate / serve / review loops, the rules, the limits |
| `references/serving.md` | Turns, views, replies, deltas, leases, release, routes, what each ARTEX role receives and should answer, serving in parallel |
| `references/operate.md` | `artex_task_create` (with `brain`), steering, `artex_events`, the gates a human controls |
| `references/review.md` | `artex_review`, the doctrine §19.2 checklist mapped to calls, checking goal proofs and findings, comparing an upstream run with an agent run |
| `references/troubleshooting.md` | The error strings artex-mcp returns, and what to do about each |

The skill assumes the MCP server is registered under the name `artex`, as `docs/clients/*.md` do. Under another name, the tool prefix changes (see the table in `SKILL.md`).

## Install

```sh
artex-mcp skill install --client all                    # per user, for all three clients
artex-mcp skill install --client codex --scope project  # into the current repository
artex-mcp skill install --dir ./somewhere               # ./somewhere/artex, for any other client
artex-mcp skill uninstall --client all
artex-mcp skill export --out ./dist                     # a copy: ./dist/artex
artex-mcp skill export --format claude-plugin --out ./artex-plugin
```

Flags: `--client claude-code|codex|hermes|all` (required unless `--dir`), `--scope user|project` (default `user`), `--dir DIR` (replaces `--scope`), `--force`. `artex-mcp skill help` prints the usage.

Where `install` writes the `artex` directory:

| Client | `--scope user` | `--scope project` |
|---|---|---|
| Claude Code | `$CLAUDE_CONFIG_DIR/skills`, else `~/.claude/skills` | `<root>/.claude/skills` |
| Codex | `$CODEX_HOME/skills`, else `~/.codex/skills` | `<root>/.agents/skills` |
| Hermes | `$HERMES_HOME/skills`, else `~/.hermes/skills` | `<root>/.agents/skills` |

`<root>` is the nearest directory upward that contains `.git`, or the working directory outside a repository. Codex and Hermes share the project directory. Hermes reads it only for a trusted checkout, so `install` prints the `hermes skills trust <root>` command to run once. Outside a git checkout, or with the home directory as the checkout, Hermes ignores project skills, and `install` says so.

How install and uninstall treat existing files:

- `install` writes `.artex-mcp-manifest.json` into the skill directory. It holds the artex-mcp version, the clients served and a `sha256:` checksum per file.
- A file is replaced only if it is identical to the shipped file or still matches the manifest checksum, which is the upgrade case. Any other existing file is a conflict. Then nothing in that directory is written, and the command exits 1 and names the files. `--force` overwrites them.
- A file that an earlier version shipped and this one does not is removed, if it is unchanged.
- `uninstall` removes only files whose checksum matches the manifest. Changed files stay, together with a manifest listing them, and the command exits 1; `--force` removes them as well. Files artex-mcp never wrote are never touched. A directory without a manifest is refused.
- When Codex and Hermes share a project directory, uninstalling one client only removes it from the manifest. The files go with the last client.
- Files are written 0644 and atomically. Directories are created 0755. The tool refuses to write or delete through a symlinked skill directory or subdirectory, and it replaces a symlinked file instead of writing through it.
- Repeating either command changes nothing: it reports `unchanged` or `not installed`.

`export --format claude-plugin` writes a Claude Code plugin:

```
.claude-plugin/plugin.json   {"name": "artex", "version": …, "description": …, "author": {"name": "artex-mcp"}}
.mcp.json                    {"mcpServers": {"artex": {"type": "http", "url": "http://127.0.0.1:8795/mcp",
                               "headers": {"Authorization": "Bearer ${ARTEX_MCP_TOKEN}"}}}}
skills/artex/…
```

`--mcp-url` changes the URL. Set `ARTEX_MCP_TOKEN`, then run `claude --plugin-dir ./artex-plugin`. The plugin's tools then appear as `mcp__plugin_artex_artex__<tool>`. Exports write no manifest. A file that differs from the one being exported is a conflict unless you pass `--force`.

## One directory for three clients

The skill uses the strictest subset of the three formats:

| Rule | Why |
|---|---|
| Frontmatter holds only `name` and `description` | Codex's skill-creator validator accepts only `name`, `description`, `license`, `allowed-tools` and `metadata`. Claude Code accepts more, but nothing else is needed. |
| `name: artex`, equal to the directory name | Agent Skills spec: 1-64 characters of `a-z`, `0-9` and single hyphens, matching the directory |
| `description` is one line of plain YAML, at most 1024 characters, with no `<`, `>`, `: ` or ` #` | The spec caps it at 1024. Codex's validator rejects angle brackets. A plain one-line scalar reads the same in every YAML parser. |
| The first sentence is at most 60 characters | Hermes's system-prompt skill index shows the first 60 characters of each description by default |
| None of Hermes's prompt-injection phrases appear anywhere in the skill | Hermes logs a security warning for a skill that contains one |
| `SKILL.md` stays under 300 lines; detail lives in `references/*.md`, linked one level deep | The spec and Claude Code ask for under 500 lines. Hermes lists `references/*.md` as linked files. |

`go test ./internal/skillpack` enforces each rule, and also checks the following:

- every `artex_*` and `brain_*` name in the skill is a tool the server registers;
- the tool lists in `SKILL.md` equal the default registered set;
- every relative link resolves inside the skill;
- the embedded files equal `skills/artex`.

## Verified facts per client

"Live" means a command was run with temporary `HOME`, `CLAUDE_CONFIG_DIR`, `CODEX_HOME` and `HERMES_HOME`, with no model calls. "Source" means the client's own code. "Docs" means published documentation, read 2026-12-21.

**Agent Skills specification** (docs, https://agentskills.io/specification):

- `name` is required: 1-64 characters, lowercase `a-z`, `0-9` and `-`, not starting or ending with a hyphen, no `--`, and equal to the parent directory.
- `description` is required: 1-1024 characters.
- Optional fields are `license`, `compatibility` (at most 500 characters), `metadata` and `allowed-tools`.
- Keep `SKILL.md` under 500 lines (under 5000 tokens is recommended) and file references one level deep.

**Claude Code 2.1.353:**

- Personal skills live in `~/.claude/skills/<name>/SKILL.md`. Project skills live in `.claude/skills/`, which Claude Code reads in the start directory and each parent up to the repository root. Plugin skills live in `<plugin>/skills/<name>/SKILL.md`. Every frontmatter field is optional, and a description is cut at 1,536 characters in the listing. Claude Code picks up skill changes during a session; `/reload-skills` reloads them. (Docs: https://code.claude.com/docs/en/skills)
- `CLAUDE_CONFIG_DIR` moves the skills directory, although the docs (https://code.claude.com/docs/en/env-vars) name only settings, history and plugins. Live check: probe skills-dir plugins in `$CLAUDE_CONFIG_DIR/skills` and in `$HOME/.claude/skills`. `claude plugin list --json` listed only the first while the variable was set, and the second once it was unset.
- `claude plugin validate DIR` parses the frontmatter of skills under `DIR/skills`. It reports nothing for the installed `artex`, and `YAML frontmatter failed to parse` for a broken control copy (live). Claude Code has no command that lists plain skills without a model call, so discovery of the installed skill itself was not observed.
- Plugin layout: `.claude-plugin/plugin.json`, where `name` is the only required key; `.mcp.json` at the plugin root; and `${VAR}` expansion in an http server's `url` and `headers`. (Docs: https://code.claude.com/docs/en/plugins-reference)
- Tools of a plugin's MCP server are named `mcp__plugin_<plugin>_<server>__<tool>`; other servers' tools are `mcp__<server>__<tool>`. (Docs: https://code.claude.com/docs/en/mcp)
- The exported plugin, live:
  - `claude plugin validate` passes. It lists server `artex` (http, 127.0.0.1:8795) and skill `artex:artex`. The only notes are directory-listing ones: no README, license, icon or privacy URL.
  - `claude --plugin-dir DIR plugin list` shows `artex@inline`.
  - `plugin details` shows Skills (1) `artex` and MCP servers (1) `artex`, with about 90 always-on tokens.
  - `claude --plugin-dir DIR mcp list`, pointed at a local probe, sent `Authorization: Bearer <value of ARTEX_MCP_TOKEN>`. With the variable unset, it sent `${ARTEX_MCP_TOKEN}` literally.

**Codex (codex-cli 0.179.0):**

- The docs list user skills in `$HOME/.agents/skills`. Repository skills live in `.agents/skills` in each directory from the working directory up to the repository root. `name` and `description` are required. Codex detects new skills automatically; restart it if one does not appear. (Docs: https://learn.chatgpt.com/docs/build-skills, which `developers.openai.com/codex/skills` redirects to)
- `$CODEX_HOME/skills` is also a user location. The docs do not mention it, but the app-server `skills/list` returned it with scope `user`, and Codex's bundled skill-installer installs there (live). artex-mcp uses it so that `CODEX_HOME` is respected.
- The skill-creator's `quick_validate.py` (bundled in `$CODEX_HOME/skills/.system`) allows only `name`, `description`, `license`, `allowed-tools` and `metadata`, with a description of at most 1024 characters and no `<` or `>`. On the installed skill it printed `Skill is valid!` (live).
- `skills/list` returned `artex` in two places (live):
  - scope `user` at `$CODEX_HOME/skills/artex`, with the full description parsed;
  - scope `repo` at `<repo>/.agents/skills/artex`, when run from a subdirectory of the repository.
- MCP tools are named `mcp__<server>__<tool>` (source: strings in the Codex binary).

**Hermes (CLI v1.0.8, source in `~/.hermes/hermes-agent`):**

- User skills live in `get_hermes_home()/skills`, which is `$HERMES_HOME`, else `~/.hermes` plus `HERMES_DATA_DIR_SUFFIX`, with `~` and `$VAR` expanded. (Source: `hermes_constants.py`)
- Project skills come from `<git root>/.hermes/skills` and `<git root>/.agents/skills`, and only for a root that `hermes skills trust` added (`agent/skill_utils.py` `PROJECT_SKILLS_SUBDIRS`, `find_project_root`). The home directory never counts as a project. The same skill in both project directories is reported as ambiguous, so artex-mcp uses only `.agents/skills`.
- Listing truncates names to 64 characters (`tools/skills_tool.py`) and descriptions to 1024 (`tools/skills_tool_plugin.py`). The system-prompt index shows 60 characters by default (`agent/skill_utils.py` `SKILL_PROMPT_DESC_LIMIT`).
- `_INJECTION_PATTERNS` in `tools/skills_tool_plugin.py` lists the phrases that trigger a warning.
- Linked files come from `references/`, `templates/`, `assets/` and `scripts/`.
- MCP tools are named `mcp__<server>__<tool>` (`tools/mcp/schema.py` `mcp_prefixed_tool_name`).
- Live checks:
  - `hermes skills list --source local` showed `artex` (local, enabled).
  - For the project install, `hermes skills list` showed nothing before `hermes skills trust <repo>`, and showed `artex` (source `project`, enabled) after it.
  - `skill_view("artex")`, called directly, returned the skill and its four linked reference files. `skill_view("artex", file_path="references/serving.md")` returned that file.
  - `tools/skills_guard.scan_skill` gave verdict `safe` with 0 findings, even as a `community` source.

**artex-mcp** (live, 2026-12-21, temporary homes):

- `skill install --client all` at user scope created 5 files per client with modes 0644 and 0755. A second run reported `unchanged`.
- An edited file made `install` exit 1 and write nothing. `uninstall` kept the edited file and exited 1. `install --force` restored it.
- Project scope in a scratch git repository wrote `.claude/skills/artex` and a shared `.agents/skills/artex`. Uninstalling `codex` kept the files for `hermes`, and `--client all` removed them.

## Used in real sessions (2026-12-21)

The plan §9.4 check asked each client, in a real model session, to load the skill and follow it. Each guide in `docs/clients/` has the details.

- **Claude Code 2.1.354** loaded the skill with its `Skill` tool from a project's `.claude/skills/artex`. It read `references/operate.md` and `references/serving.md` with `Read`.
- **Codex 0.179.0** found the skill in the repository's `.agents/skills/artex`. It read it with `cat` in its read-only sandbox.
- **Hermes v1.0.8** loaded the skill and its reference files with `skill_view`, in a chat served by the gateway. They came from a temporary profile's `skills/`, which is the user-scope location (`$HERMES_HOME/skills`) for that profile.

In each session, the model followed the skill to the end:

1. created a task with `brain: "self"`;
2. routed the other roles to the upstream;
3. claimed the goals session and served two turns;
4. released the session to the upstream.

## Not verified

- Claude Code discovery of a plain (non-plugin) skill under `CLAUDE_CONFIG_DIR`: inferred from the skills-dir plugin probe, which reads the same directory. The real session used a project skill.
- A real session that uses the Claude Code user-scope install (`~/.claude/skills`), the Claude Code plugin export, or the Codex user-scope install (`$CODEX_HOME/skills`). The sessions above used project copies for those clients.
