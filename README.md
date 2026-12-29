# claude-code-dev-container

A self-hosted development container that runs [Claude Code](https://claude.ai/code),
Codex and Antigravity (`agy`) alongside a full PHP / Go / Node / Python
toolchain, reachable over SSH from VS Code Remote-SSH and from the mobile app.

It runs on an Unraid box, but nothing here is Unraid-specific beyond the
`nobody:users` (99:100) uid convention and the share paths.

The point of it: one always-on box holds every repo and every Claude session.
You open a repo in VS Code from your laptop, and pick the same work up on your
phone without the laptop staying awake.

## Layout

```
conf.d/      client side: the dev* commands          (fisher installs these)
completions/ client side: tab completion for them    (fisher installs these)
container/   server side: image, entrypoint, helper scripts
docs/        images for this README
install.fish fisher-less installer, symlinks into ~/.config/fish
```

`conf.d/` and `completions/` sit at the repo root because that is the only
place [fisher](https://github.com/jorgebucaran/fisher) looks. Fisher copies
`functions/`, `completions/`, `conf.d/` and `themes/` from the root and ignores
everything else, so `container/`, `docs/` and this README are simply skipped.

## The container

`container/rebuild.sh` is the source of truth for how the container runs. It is
**not** defined by an Unraid template, so a change made through the Unraid UI or
an ad-hoc `docker run` is lost the moment the container is removed. Edit the
script instead.

```sh
./container/rebuild.sh
```

| Path | Purpose |
| --- | --- |
| `Dockerfile` | Debian trixie base plus the toolchain |
| `entrypoint.sh` | sshd, Claude, Codex and agy install, Remote Control host, session rebind |
| `trust-develop.sh` | Pre-accepts the workspace trust dialog for every repo |
| `rebind-sessions.sh` | Restores the previous run's Claude sessions on start |
| `wait-for-login.sh` | Holds Remote Control back until Claude can make an API call |
| `sessel/` | The session browser and spawner manager, see [sessel](#sessel) |
| `rebuild.sh` | Build and recreate the container |

### Persistence boundary

Only two volumes survive a rebuild:

| Volume | Holds |
| --- | --- |
| `/home/dev` | Claude, Codex and agy installs, credentials, session history, shell profile |
| `/develop` | Your repos |

Anything installed into the image filesystem at runtime is discarded. Put it in
the `Dockerfile`.

`/home/dev` is bind-mounted at runtime and never built into the image, which is
what `.dockerignore` is for: without it the ~5 GB home is sent to the daemon as
build context on every build.

### What is inside

Base is Debian trixie (stable), because Sury builds PHP for stable; on sid its
packages stopped installing. Most of this comes from trixie's apt. Versions
below are what the running image has today, not pins. Only the `ARG` lines at
the top of the `Dockerfile` are pinned.

**Runtimes**

| | Version | Why |
| --- | --- | --- |
| nodejs | 24.22 | Runs Claude Code and most tooling. From NodeSource (`ARG NODE_MAJOR`): trixie has only 20 |
| npm | 11.19 | Ships with nodejs |
| python3 | 3.13 | From trixie. `pipx` and `venv` included |
| php | 8.5.12 | From Sury's trixie suite |
| go | 1.26.5 | Pinned via `ARG GO_VERSION`, installed from go.dev |

**PHP extensions worth calling out**

| | Version | Why |
| --- | --- | --- |
| openswoole | 26.2.0 | Built from PECL: Sury ships no 8.5 build, since openswoole lags new PHP releases |
| brotli | 0.21.0 | From PECL, bundled libbrotli |
| xdebug | installed | `phpdismod`-ed by default. `phpenmod -v 8.5 xdebug` to turn it on |
| redis, imagick, igbinary | apt | Common enough to be worth having preinstalled |

**Package and task managers**

| | Version | Why |
| --- | --- | --- |
| composer | 2.10.3 | PHP dependencies |
| pnpm | 12.6 | Preferred node package manager |
| yarn | 1.22 | For repos that still expect it |
| uv | 0.12.20 | Lets individual projects pin their own Python without rebuilding the image |
| task | 3.45.4 | Pinned via `ARG TASK_VERSION` |

**Browser and media**

| | Version | Why |
| --- | --- | --- |
| chromium | 154 | From apt, so puppeteer and lighthouse reuse it instead of each downloading a copy |
| lighthouse | 13.5.0 | Audits, against the apt chromium |
| ffmpeg | 9.0.2 | Media conversion |
| imagemagick | 7.1.2 | Image conversion |

**Shell and CLI**

| | Version | Why |
| --- | --- | --- |
| claude | updates itself | Installed by `entrypoint.sh` into the persisted home, not into the image |
| codex | updates itself | Same as claude. Logged in with ChatGPT |
| agy | updates itself | Antigravity CLI, same as claude. Logged in with Google AI Pro; token in `~/.gemini/antigravity-cli/`, no keyring needed |
| clauth | 0.18.0 | Multi-account pool and private->work quota fallback for Claude and Codex (`~/.clauth`) |
| bubblewrap | apt | The sandbox Codex and agy run commands in |
| git | 2.55.0 | |
| gh | 2.46.0 | Used by `devclone` |
| tmux | 3.7c | Holds the Remote Control host and rebound sessions |
| ripgrep | 15.2.0 | Claude Code leans on it for search |
| fd | 10.5.0 | Symlinked from `fdfind` |
| bat | 0.26.1 | Symlinked from `batcat` |
| jq | 1.8.2 | |
| shellcheck | 0.11.0 | |
| sqlite3 | 3.53.4 | |
| mariadb-client | 11.8.9 | Matches the mariadb container it talks to |
| mdbook | 0.5.4 | From its GitHub release (`ARG MDBOOK_VERSION`): trixie has 0.4 |
| rsync | 3.5.1 | |

Both `fd` and `bat` are symlinked into `/usr/local/bin` because Debian ships
them as `fdfind` and `batcat` to avoid name clashes.

### Container gotchas worth knowing

All are already handled, and all cost real debugging time to find:

**Codex and agy need `seccomp=unconfined`.** Their auto modes run commands in a
bubblewrap sandbox, which needs unprivileged user namespaces. Docker's default
seccomp profile blocks those, and bwrap fails with "No permissions to create a
new namespace". `rebuild.sh` turns the profile off. The mounted docker socket is
root on the host anyway, so the profile protected little.

**`pam_loginuid` makes SSH silently do nothing.** sshd in a container cannot
write `/proc/self/loginuid`. PAM runs the rest of the stack, the MOTD even
prints, then the session is marked failed and sshd closes it *without* exec-ing
your command. SSH appears to connect, then exits 254. The `Dockerfile`
downgrades that module to `optional`, the standard container fix, which avoids
running privileged.

**Claude Code is deliberately not installed in the image.** An npm global
install lands in root-owned `/usr/local`, which the `dev` user cannot write, so
every auto-update dies with `no_permissions`. The entrypoint installs the native
build into the persisted home instead: `dev` owns it, it survives an image
rebuild, and it can update itself.

Host SSH keys are persisted in `/home/dev/.sshd` too, otherwise every rebuild
trips VS Code's "REMOTE HOST IDENTIFICATION HAS CHANGED" warning.

## Host setup

Add to `~/.ssh/config` on your workstation:

```ssh-config
Host tower
    HostName your-host.example
    User root
    IdentityFile ~/.ssh/id_tower
    IdentitiesOnly yes

Host tower-dev
    HostName your-host.example
    Port 2222
    User dev
    IdentityFile ~/.ssh/id_tower
    IdentitiesOnly yes
```

`tower` reaches the Docker host, `tower-dev` reaches the container. Put your
public key in `/home/dev/.ssh/authorized_keys` inside the volume. The fish
commands use both aliases, so keep the names or edit `conf.d/tower.fish`.

## The fish commands

With [fisher](https://github.com/jorgebucaran/fisher):

```sh
fisher install mbolli/claude-code-dev-container
fisher remove  mbolli/claude-code-dev-container
```

Without fisher:

```sh
./install.fish            # symlink into ~/.config/fish
./install.fish --uninstall
```

`install.fish` symlinks, so the file you edit is the file you commit. Existing
regular files are moved to `<name>.pre-install` rather than overwritten.

> Fisher refuses to install over files it does not own, with
> `Cannot install: please remove or move conflicting files first`. If you
> already have `~/.config/fish/conf.d/tower.fish` or any `completions/dev*.fish`
> from a manual install, remove them first (or `./install.fish --uninstall` if
> they are symlinks from this repo).

Every command that takes a repo accepts `swisscyberguard`,
`/develop/swisscyberguard` or `develop/swisscyberguard`, and tab-completes
against the live repo list (cached 10 minutes, with live descent into
subdirectories).

| Command | Does |
| --- | --- |
| `dev` | SSH into the container |
| `devcode <repo>` | Open a repo in VS Code over Remote-SSH |
| `devclone <owner/repo>` | Clone from GitHub into `/develop` and trust it |
| `devlink` | Print the claude.ai/code environment URL, with QR and clipboard |
| `sessel [cmd]` | Browse, peek, resume and delete sessions (see below) |
| `clauth [cmd]` | Manage Claude and Codex accounts and fallback chains on tower (forwards OAuth callback ports) |
| `devwork <repo>` | Start or reattach a session for a repo, under tmux |
| `devls [-a] [-agent ...]` | List sessions with titles; either id in it works for `devresume` |
| `devstatus` | Container status and Remote Control state |
| `devrc` | Attach to the Remote Control tmux session |
| `devresume [id]` | Resume by uuid, `session_` id or claude.ai URL; the sessel TUI with none |
| `devcontinue [dir]` | Continue the last session in a directory |
| `devattach <id\|url> [dir]` | Re-attach a Remote Control session by id or URL |
| `devhoststart` / `devhoststop` | Start or stop the Remote Control spawner |
| `devtrust` | Pre-accept the trust dialog for every repo |
| `devrestart` / `devrebuild` | Restart or rebuild the container |

## Remote Control and the mobile app

`entrypoint.sh` starts a Remote Control host in `/develop` under tmux, in
`same-dir` mode with capacity 8. `same-dir` rather than `worktree` because
`/develop` holds many repos and is not itself a git repository, which worktree
mode requires. Press `w` in the pane to toggle when the cwd is a single repo.
The host exits when its own session is deleted on claude.ai, so it runs in a
restart loop; `devhoststop` ends the loop too.

`devlink` gives you the URL and QR code to open on your phone.

Two things that are easy to get wrong:

**One Remote Control process serves one directory**, and the phone can only
start sessions where one runs. The `/develop` host covers `/develop` itself;
`sessel serve` runs one more per recently used repo, so those show up on the
phone too. The entrypoint starts it at boot and it re-checks hourly. Repos
listed in `~/.claude/serve-pins` (one name per line) are served even when
unused. A spawner whose repo has a bridge pointer from the last 48 hours takes
that session back on start. The pointer only ever holds the spawner's own
pre-created session; sessions started from the phone are resumed from their
transcripts instead, under a new Remote Control id.
A second `remote-control` in a served folder fails with "already served".

**Updates need a restart.** The updater only repoints `~/.local/bin/claude`;
running processes keep their binary, and a spawner starts its sessions with its
own. `sessel upgrade` runs `claude update`, then restarts every spawner and
interactive `--remote-control` session on an older version, but only once its
sessions have been idle for 10 minutes and nobody is attached to the tmux
session. A restarted spawner takes back only the session in its bridge
pointer, its own pre-created one; the sessions it ran for the phone are resumed
with `sessel open -d`, under a new Remote Control id. It runs hourly after
`sessel serve`.

**Every session is on the phone.** The container's settings turn on
`remoteControlAtStartup`, and `devwork` and sessel also pass `--remote-control`
explicitly, named after the repo or the session's title.

## sessel

`sessel` (in `container/sessel`, Go, built into the image) manages Claude,
Codex and Antigravity (`agy`) sessions in the container. For Claude it knows
every session by either of its two ids: the transcript uuid, which
`claude --resume` takes, and the Remote Control id (`session_01…`, also
`cse_01…` or the end of a claude.ai/code URL), which the phone shows. The
Remote Control id changes every time a session is re-bridged, so the id on the
phone is often an older one; sessel resolves all of them. `claude` and `agy`
sessions resumed or started in tmux run with `--remote-control` enabled.

Run it with no arguments for the browser, from the laptop as `sessel` or
`devresume`:

![sessel: sessions on the left, the selected one's ids, opening prompt and last turns on the right](docs/sessel.png)

| Key | Does |
| --- | --- |
| `↑` `↓`, `k` `j`, `pgup` `pgdn`, `g` `G` | Move through the session list (`g`/`G` jump to newest/oldest). The right pane pins the session's title, agent, repo, branch, state, UUID, phone ID and PR links at the top, and shows the opening prompt and latest turns below |
| `enter` | Open the selected session: resumes a stopped session in its own `tmux` session (`<repo>-<uuid8>`, `<repo>@codex-<uuid8>` or `<repo>@agy-<uuid8>`), attaches directly if it already runs in `tmux` (`●`/`◉`), or asks `y/N` before stopping a headless spawner (`◦`) or outside-tmux (`◐`) process and continuing its transcript in `tmux` |
| `/` | Live filter by title, repo, branch, agent, UUID or phone `session_01…` / `cse_01…` ID. While typing: `↑`/`↓` moves selection, `enter` opens the selected session immediately, `tab` keeps the filter active for batch actions, and `esc` clears it |
| `f` | Cycle agent filter (`all` -> `claude` -> `codex` -> `agy` -> `all`) |
| `l` | Toggle live-only filter (show only running sessions) |
| `a` | Toggle `/tmp` scratchpad and subagent probe sessions (hidden by default) |
| `esc` | Close help, or clear any active `/`, `f`, or `l` filters (press `esc` again with no filters, or `q`, to quit) |
| `s` | Switch the right pane between the conversation peek and session stats (disk footprint across all folders, prompts, turns, tool calls, runtime span, token usage, cache hits, models, bridge IDs, PR links) |
| `J` `K`, `ctrl+d` `ctrl+u` | Scroll the right pane by 3 lines (`J`/`K`) or half a page (`ctrl+d`/`ctrl+u`) without leaving the session list |
| `tab`, `→` | Focus the right pane for full keyboard scrolling (`tab`, `←`, `h` or `esc` returns to the list). A live session's peek starts at the bottom and follows new turns automatically |
| `space`, `d` | Mark/unmark sessions (`✗`) and advance (`space`); delete all marked sessions or the current one after a `y/N` confirmation showing total file count and byte size (`d`) |
| `R` | Rename a stopped session (updates the Claude transcript, Codex SQLite/index, or `agy` summary DB). Running sessions must be renamed from inside the session so the running process does not write its old title back |
| `n` | New project: creates `/develop/<name>` (or `<agent>:<name>` such as `codex:my-tool` or `agy:my-repo`), runs `git init`, starts a phone spawner for Claude, and opens the first session in `tmux` |
| `r` | Reload transcripts and live state immediately (also refreshes every 2 seconds) |
| `u` | Accounts view: every `clauth` account for Claude and Codex in fallback order, with plan, chain position, handover threshold, and a bar and reset time per usage window |
| `?`, `F1` | Toggle the in-app keyboard shortcuts guide and status marker legend (`◉` busy mid-reply, `●` live in tmux, `◦` idle in background spawner, `◐` live outside tmux, `✗` marked) |
| `q`, `ctrl+c` | Quit |

The same things are subcommands: `sessel ls` (`-agent claude|codex|agy`),
`open`, `peek`, `rename`, `rm`, `new` (`-agent claude|codex|agy` or
`<agent>:<name>`), `serve`, `upgrade`, `accounts`, `resolve`, `json`. `sessel --help`
lists them.

**Delete is real.** For Claude it removes the transcript, the session's
subagent and tool result directory, its file history, uploads, session env,
scratchpad, registry records and the per-process key files while keeping your
prompt history (`~/.claude/history.jsonl`) and the project's memory. For Codex
it runs `codex delete --force` (or, if `codex` is not installed, removes the
rollout JSONL, shell snapshot, thread writer lock,
`tui-thread-reference-capabilities` entry and SQLite rows in `state_5.sqlite`
with foreign-key cascades, `thread_history_1.sqlite` and `logs_2.sqlite`). For
`agy` it removes the brain directory, conversation database, annotations,
presence lock and summary row in `conversation_summaries.db`. A running session
is stopped first. `sessel rm -n <id>` shows exactly what would go.

A session is live only if its pid still belongs to the same process: pids
start from 1 after every rebuild, so an existing pid is often someone else.

### Session rebind on restart

Claude sessions are server-side objects, separate from the local transcript
UUIDs under `~/.claude/projects`. The entrypoint snapshots the session registry
(`~/.claude/sessions/*.json`) and each directory's `bridge-pointer.json`
*before* the host starts, because new processes reuse the old pids and the host
rewrites its pointer within a second. `rebind-sessions.sh` then brings back
every bridged session active in the last `REBIND_MAX_AGE_H` hours: spawner
sessions in a folder without a spawner as windows in the `rc` tmux session,
reattached under their old id, and interactive `--remote-control` sessions
resumed from their transcript in a tmux session of their old name.
In a folder that has a spawner, the spawner reclaims its pointer's session and
the others are resumed from their transcripts with `sessel open -d`.

`sessel open -d <id>` revives a stopped session in tmux without attaching. It
takes the uuid or its first characters, or the session's name in any capitals
(`sessel open -d libretto`), and resumes it under the name you gave it
(`claude --name`, `/rename`), which the registry keeps after the session
stopped; the list and its `/` filter show and search that name too.

Tunables, as environment variables read by the entrypoint:

| Variable | Default | Meaning |
| --- | --- | --- |
| `REBIND_ENABLE` | `1` | Rebind at all |
| `REBIND_MAX` | `20` | Most sessions to restore |
| `REBIND_MAX_AGE_H` | `168` | Only sessions active within this many hours |
| `REBIND_POINTERS` | `1` | Use the pointer snapshot |

`cat /tmp/rebind.log` in the container shows the last run.

### Inboxes: named sessions that messages go to

An inbox is one long-lived Claude session under a fixed name, in a fixed
folder, that scripts and watchers send messages to. `sessel send [-C dir]
<inbox> <text|->` types the message into its prompt while it sits idle, and
queues it while the session works or shows a permission dialog (Enter would
pick an option there). A stopped session is resumed with the message; the
first message starts it in `dir`. The session stays the same, so it remembers
earlier messages. `sessel inbox` lists them; their state is in
`~/.config/sessel/inbox/<name>.json`.

A session that runs without a pane (one a spawner started for the phone) is
moved into tmux once it has been idle for 10 minutes, as `sessel open` does:
sessel stops it and resumes the conversation in tmux with the message, under
the same name and a new Remote Control id. Until then the message waits.

An inbox adopts a session that already carries its name or one of its
`aliases` (set by hand in the inbox's file, such as `ZWEIUNDEINS` for
`2und1.ch`), in any folder and spelling, also a stopped one: the registry keeps
a session's name after it stopped, where the transcript title is often its
first prompt. A running one wins over a stopped one, the oldest over newer
ones, and the session keeps its spelling.

Sessel finds the session by its uuid, so a resume under another tmux name
(`sessel upgrade`, rebind after a restart) does not lose it. It starts and
resumes with `--name <inbox>`, which makes the name the user's: Claude
otherwise replaces a `--remote-control` name with an automatic title, and
upgrade and rebind keep only user names. If the name changed anyway, sessel
types `/rename <inbox>` before the next message. `TestPlanAfterANight` covers
these cases.

`sessel watch` delivers the queued messages every 30 seconds and runs the
sources in `~/.config/sessel/watch.json` when they are due:

```json
{"sources": [
  {"name": "libretto-grafana", "kind": "grafana", "inbox": "ops", "dir": "/develop/host",
   "every": "2m", "url": "https://grafana.libretto.ch",
   "tokenFile": "~/.config/grafana-libretto-token", "repeat": "6h",
   "note": "Find out what is behind it, read-only ..."},
  {"name": "nightly", "kind": "command", "inbox": "ops", "dir": "/develop/host",
   "every": "24h", "command": "./scripts/check.sh"}
]}
```

A source runs `every` so often (default 2m) or once a day `at` "HH:MM"
(Europe/Zurich), catching up when tower was down at that time. A `command`
source may run for `timeout` (default 5m). With `"routed": true` it prints one
JSON line per message, `{"inbox", "dir", "message"}`, and each goes to its own
inbox, started in `dir` on first use; the nightly security check
(`/develop/host/ops-check`) sends each project's findings to the session named
after its repo this way. A new inbox adopts the newest session in its folder
that already has its name. One round of the watch starts or resumes at most two
sessions; further messages wait in their queues.

A `grafana` source sends the newly firing alert rules, each again after
`repeat` at the earliest; its token belongs to a Viewer service account
(`sessel-watch` on grafana.libretto.ch). A `command` source sends what the
command prints, nothing when it prints nothing. `note` is appended to every
message. The entrypoint starts the watch; its log is `/tmp/watch.log`.
`sessel watch -once -n` prints what the sources would send.

### Account switches

Switching the Claude account (`clauth switch`, clauth's own fallback, `/login`)
cuts Remote Control in every running session, and the spawners stay registered
with the old account. `sessel watch` compares clauth's active profile (without
clauth, the account id in `~/.claude.json`) with the last one it saw, and after
a switch it

- types `/remote-control` into each session in tmux that lost Remote Control or
  has been without it since before the switch,
- tells sessions whose last turn ended on the old account's usage limit to
  continue. Claude Code continues by itself when a limit resets, but a login
  change cancels that,
- restarts the spawners that were running at the switch, two per round, under
  the same conditions as `sessel upgrade`.

Remote Control needs the account's description in `~/.claude.json`, which a
clauth switch can drop. The watch then has `claude -p` fetch it, and reconnects
and restarts nothing until it matches the token in use.

A session that is working, shows a dialog or holds a draft gets its turn later,
for up to 24 hours. Each step is a line in `/tmp/watch.log`. With
`"report": "ops"` in `watch.json`, that inbox gets a summary after 3 to 10
minutes and sends it to the phone. `"phone": "private"` names the clauth profile
the Claude app is signed in to: on any other account the watch leaves Remote
Control and the spawners alone. A session that connects under another account
loses its earlier messages in the app when it comes back, while one that stayed
off returns to its old entry. `sessel reconnect` starts the same by hand,
`-n` only lists what it would do. The state is in `~/.config/sessel/account.json`.

### Session list in the Claude app

The app titles a Remote Control connection after the conversation and keeps
connections that were cut off as offline. Every 30 minutes `sessel watch` reads
the list of each clauth account, gives connected sessions the title sessel
shows, and archives this machine's connections that have been cut off for 30
minutes. An account that refuses changes from this machine (`work` asks for a
trusted device) is left alone. Other machines' connections and cloud sessions are left alone, and an
archived one can be brought back in the app. This uses the stored logins and
the API Claude Code uses itself, which is not documented: if it changes, the
watch logs one `phone:` line and the rest keeps working.

### Reminders

`sessel remind <when> <text>` sets a reminder that comes back to the session
that set it (`CLAUDE_CODE_SESSION_ID`); `-to` sends it to an inbox or another
session instead. `<when>` is `2027-01-20` (09:00), `"2027-01-20 14:30"` or
`"in 3d"` (m, h, d, w); `-every day|week|month|quarter|year` repeats it, and a
month-end date stays at month end. `sessel watch` delivers due reminders the
way it delivers inbox messages, except that an ordinary session keeps its own
name. A reminder stays until its session has taken it: sessel checks that the
transcript grew after typing, since a dialog can open between the check and
the paste. `sessel reminders` lists them, `sessel remind -rm <id>` removes one.
Each is a file in `~/.config/sessel/reminders/`; a `flock` on
`~/.config/sessel/.lock` keeps sessel watch and the sessions that call send
and remind from overwriting each other.

## Multi-account pools (`clauth`)

[clauth](https://github.com/uwuclxdy/clauth) manages multiple Claude Code and
Codex subscriptions in `~/.clauth/` and runs as a background daemon (`tmux`
session `clauth`, started by `entrypoint.sh`).

Both harnesses are configured to use the private plan first and automatically
overflow into the work plan only when the private plan's usage window is
exhausted:

- **Claude Code** (`~/.clauth/profiles.toml`): `fallback_chain = ["private", "work"]`.
  `private` has `preferred = true` and `check_weekly = false` (drains to 95% on
  the 5h window or 100% on the 7d window before switching `~/.claude/.credentials.json`
  in place to `work`, where `last_resort = true`). Live Claude sessions pick up
  the rotated credentials on their next turn without restarting, and `clauth`
  walks back to `private` automatically as soon as its window resets.
- **Codex** (`~/.clauth/codex-profiles.toml`): `fallback_chain = ["codex-private", "codex-work"]`.
  When `codex-private` reaches 95% (5h) or 98% (7d), `clauth` switches
  `~/.codex/auth.json` to `codex-work`. Once `codex-private`'s window resets
  below 90%, `sessel upgrade` switches Codex back to `codex-private`.

Log in or inspect accounts from the workstation (the `clauth` fish wrapper
forwards localhost ports `1455` and `1457` so browser OAuth callbacks land
inside the container):

```sh
clauth login work                        # add or refresh the work Claude account
clauth login codex-work --codex --browser # add or refresh the work Codex account
clauth list                              # check active profiles and 5h/7d usage windows
clauth                                   # interactive account and usage TUI
```

`sessel` shows the active `clauth` profiles and window percentages in the
session list header (highlighting overflowed accounts with `↪`). Press `u` for
the full accounts view, or run `sessel accounts` for the same as plain text.
