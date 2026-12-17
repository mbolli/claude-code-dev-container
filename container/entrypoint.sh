#!/bin/bash
set -euo pipefail

HOME_DIR=/home/dev
WORKDIR=/develop

# The bind mount arrives owned by whatever the host says; make sure dev can use it.
chown 99:100 "$HOME_DIR" 2>/dev/null || true
mkdir -p "$HOME_DIR/.ssh" "$HOME_DIR/.sshd" "$HOME_DIR/go" "$HOME_DIR/.local/bin"
chown -R 99:100 "$HOME_DIR/.ssh" "$HOME_DIR/.sshd" "$HOME_DIR/go" 2>/dev/null || true
chown 99:100 "$HOME_DIR/.local" "$HOME_DIR/.local/bin" 2>/dev/null || true
chmod 700 "$HOME_DIR/.ssh"

# The host docker socket arrives owned by the host's docker group (281 here).
# Mirror that gid inside the container and put dev in it, otherwise every
# docker call from an ssh session fails with permission denied on the socket.
# Read at runtime rather than hardcoded: Unraid renumbers the group whenever
# the docker.img is recreated.
if [ -S /var/run/docker.sock ]; then
  sock_gid=$(stat -c %g /var/run/docker.sock)
  getent group "$sock_gid" >/dev/null || groupadd -g "$sock_gid" docker-host
  usermod -aG "$(getent group "$sock_gid" | cut -d: -f1)" dev
fi

# Seed a shell profile only if the persisted home doesn't have one yet.
if [ ! -f "$HOME_DIR/.bashrc" ]; then
  cat > "$HOME_DIR/.bashrc" <<'RC'
export PATH=$HOME/.local/bin:/usr/local/go/bin:$HOME/go/bin:/usr/local/bin:$PATH
export GOPATH=$HOME/go
export EDITOR=vi
alias ll='ls -alF'
RC
  chown 99:100 "$HOME_DIR/.bashrc"
fi

# Claude Code, native build, into the persisted home. The image ships none, so
# this runs once on a fresh home and is a no-op afterwards; from then on Claude
# updates itself in place, which the old root-owned npm install could not do.
if [ ! -x "$HOME_DIR/.local/bin/claude" ]; then
  su dev -c 'curl -fsSL https://claude.ai/install.sh | bash -s latest' \
    || echo "entrypoint: claude install failed, continuing" >&2
fi

# Codex and the Antigravity CLI the same way: into ~/.local/bin, self-updating.
if [ ! -x "$HOME_DIR/.local/bin/codex" ]; then
  su dev -c 'curl -fsSL https://chatgpt.com/codex/install.sh | sh' \
    || echo "entrypoint: codex install failed, continuing" >&2
fi
if [ ! -x "$HOME_DIR/.local/bin/agy" ]; then
  su dev -c 'curl -fsSL https://antigravity.google/cli/install.sh | bash' \
    || echo "entrypoint: agy install failed, continuing" >&2
fi
if [ ! -x "$HOME_DIR/.local/bin/clauth" ]; then
  su dev -c 'curl -fsSL https://raw.githubusercontent.com/uwuclxdy/clauth/mommy/install.sh | bash -s -- --nocargo' \
    || echo "entrypoint: clauth install failed, continuing" >&2
fi

# Pre-accept the workspace trust dialog for everything under $WORKDIR. Claude
# does not inherit trust across a repository root, so the ~45 clones in there
# each need their own entry; see the script for the details.
su dev -c "/usr/local/bin/trust-develop.sh $WORKDIR" || true

# Persist sshd host keys in the volume, otherwise every image rebuild trips
# VS Code's "REMOTE HOST IDENTIFICATION HAS CHANGED" warning.
if [ ! -f "$HOME_DIR/.sshd/ssh_host_ed25519_key" ]; then
  ssh-keygen -t ed25519 -N '' -f "$HOME_DIR/.sshd/ssh_host_ed25519_key" >/dev/null
fi
chmod 600 "$HOME_DIR/.sshd/ssh_host_ed25519_key"

mkdir -p /etc/ssh/sshd_config.d
cat > /etc/ssh/sshd_config.d/dev.conf <<EOF
Port 22
HostKey $HOME_DIR/.sshd/ssh_host_ed25519_key
PermitRootLogin no
PasswordAuthentication no
KbdInteractiveAuthentication no
PubkeyAuthentication yes
AuthorizedKeysFile $HOME_DIR/.ssh/authorized_keys
AllowUsers dev
AcceptEnv LANG LC_*
EOF

/usr/sbin/sshd -D &
SSHD_PID=$!


# /tmp is a bind mount that outlives the container: open it to all and drop
# tmux sockets left by the previous run.
chmod 1777 /tmp
rm -rf /tmp/tmux-*

# Snapshot each directory's Remote Control pointer BEFORE the host starts. The
# host pre-creates a session in its cwd and rewrites bridge-pointer.json within
# a second, which would otherwise destroy the previous run's session id.
POINTER_LIST=/tmp/rebind-pointers.tsv
: > "$POINTER_LIST"
for ptr in "$HOME_DIR"/.claude/projects/*/bridge-pointer.json; do
  [ -f "$ptr" ] || continue
  sid=$(grep -o '"sessionId":"[^"]*"' "$ptr" | sed -E 's/^"sessionId":"(.*)"$/\1/')
  [ -n "$sid" ] && printf '%s\t%s\n' "$sid" "$(dirname "$ptr")" >> "$POINTER_LIST"
done
chown 99:100 "$POINTER_LIST" 2>/dev/null || true

# Same for the session registry: it knows every bridged session, not just the
# newest per directory, but pids restart from 1 so new processes overwrite it.
REGISTRY_LIST=/tmp/rebind-registry.tsv
: > "$REGISTRY_LIST"
for f in "$HOME_DIR"/.claude/sessions/*.json; do
  [ -f "$f" ] || continue
  jq -r '[.updatedAt // 0, .bridgeSessionId // "", .sessionId // "", .cwd // "",
          .entrypoint // "", (.tmux // "" | split(":")[0]), .name // "",
          .nameSource // ""] | @tsv' \
    "$f" >> "$REGISTRY_LIST" 2>/dev/null || true
done
chown 99:100 "$REGISTRY_LIST" 2>/dev/null || true

# Everything below needs a working login. Without one, remote-control exits at
# once and the rebind windows give up after three tries, so nothing comes back
# after a later /login. Wait for the login first, in the background so sshd and
# the shell stay usable for running /login. Progress lands in /tmp/login.log.
start_remote_control() {
# Remote Control under tmux so it survives docker exec sessions detaching.
#
# same-dir, not worktree: $WORKDIR holds many repos and is not itself a git
# repository, which worktree mode requires. Press 'w' in the pane to toggle at
# runtime when the cwd is a single repo. The host exits when its session is
# deleted on claude.ai, so it restarts in a loop; devhoststop ends both.
su dev -c "cd $WORKDIR && tmux new-session -d -s rc \
  'while :; do claude remote-control --name tower --spawn same-dir --capacity 8; sleep 5; done'" || true

# A spawner per recently used repo, so the phone can start sessions in any of
# them rather than only /develop. Reconciled hourly; see sessel serve. The same
# loop moves idle spawners and sessions onto a newer claude (sessel upgrade).
su dev -c "sessel serve" >/tmp/serve.log 2>&1 || true
su dev -c "while sleep 3600; do sessel serve; sessel upgrade; done" >>/tmp/serve.log 2>&1 &

# Inbox queues and watch.json's sources, such as Grafana's alerts for the ops
# session (README "Inboxes").
su dev -c "while :; do sessel watch; sleep 60; done" >>/tmp/watch.log 2>&1 &

# Expire scratchpad files after 14 days; mindepth 4 keeps each scratchpad itself.
su dev -c "while sleep 86400; do
  find /tmp/claude-99 -xdev -type f -mtime +14 -delete
  find /tmp/claude-99 -xdev -mindepth 4 -type d -empty -delete
done" >/dev/null 2>&1 &

# Re-attach sessions from the previous run, each in its own tmux window.
# Backgrounded: it waits for the tmux session above and then adds windows, and
# nothing else should block on it. See rebind-sessions.sh for the reasoning.
su dev -c "cd $WORKDIR && REBIND_POINTER_LIST=$POINTER_LIST \
  REBIND_REGISTRY_LIST=$REGISTRY_LIST \
  REBIND_ENABLE=${REBIND_ENABLE:-1} REBIND_MAX=${REBIND_MAX:-20} \
  REBIND_MAX_AGE_H=${REBIND_MAX_AGE_H:-168} \
  REBIND_POINTERS=${REBIND_POINTERS:-1} \
  /usr/local/bin/rebind-sessions.sh" >/tmp/rebind.log 2>&1 &
}

# Account pool and private->work fallback daemon for Claude and Codex. Outside
# the login wait on purpose: the daemon is what switches an exhausted account
# for a fresh one, so it must not wait for a working login itself.
su dev -c "tmux new-session -d -s clauth \
  'while :; do clauth daemon; sleep 30; done'" || true

( su dev -c /usr/local/bin/wait-for-login.sh >/tmp/login.log 2>&1
  start_remote_control ) &

wait $SSHD_PID
