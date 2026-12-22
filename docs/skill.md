# The `artex` agent skill

artex-mcp ships an agent skill, `skills/artex`, that teaches an agent two jobs: how to drive ARTEX through the artex MCP server, and how to serve as ARTEX's LLM brain. The same directory works unchanged in Claude Code, Codex and Hermes. The binary embeds the skill and can install it.

| File | Contents |
|---|---|
| `SKILL.md` | Tool names per client, the 23 tools, access grants, the operate / serve / review loops, the rules, the limits |
| `references/serving.md` | Turns, views, replies, deltas, leases, release, routes, what each ARTEX role receives and should answer, serving in parallel |
| `references/operate.md` | `artex_task_create` (with `brain`), steering, `artex_events`, the gates a human controls |
| `references/review.md` | `artex_review`, the review checklist mapped to calls, checking goal proofs and findings, comparing an upstream run with an agent run |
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
