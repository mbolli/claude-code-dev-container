package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// The updater only repoints ~/.local/bin/claude; running processes keep their
// binary, and a spawner starts its sessions with its own. upgrade restarts
// whatever runs an older version, but only once it has been idle for a while.
// A restarted spawner registers a new environment and takes back only the
// session in its bridge pointer; its other sessions are resumed in tmux.

const quietFor = 10 * time.Minute

type regEntry struct {
	PID             int    `json:"pid"`
	ProcStart       string `json:"procStart"`
	SessionID       string `json:"sessionId"`
	Name            string `json:"name"`
	NameSource      string `json:"nameSource"` // "user" for a given name, "derived" for <repo>-<hex>
	Cwd             string `json:"cwd"`
	Entrypoint      string `json:"entrypoint"`
	BridgeSessionID string `json:"bridgeSessionId"`
	Status          string `json:"status"`
	StatusUpdatedAt int64  `json:"statusUpdatedAt"`
}

// liveRegistry maps the pid of every running claude to its registry entry.
func liveRegistry() map[int]regEntry {
	out := map[int]regEntry{}
	files, _ := filepath.Glob(filepath.Join(claudeHome(), "sessions", "*.json"))
	for _, f := range files {
		b, err := os.ReadFile(f)
		if err != nil {
			continue
		}
		var r regEntry
		if json.Unmarshal(b, &r) == nil && alive(r.PID, r.ProcStart) {
			out[r.PID] = r
		}
	}
	return out
}

func quiet(r regEntry, ok bool) bool {
	return ok && r.Status == "idle" && time.Since(time.UnixMilli(r.StatusUpdatedAt)) > quietFor
}

// claudeVersion is the version of the binary a process runs, e.g. "2.1.289".
func claudeVersion(pid int) string {
	exe, err := os.Readlink(fmt.Sprintf("/proc/%d/exe", pid))
	if err != nil {
		return ""
	}
	exe = strings.TrimSuffix(exe, " (deleted)")
	if filepath.Base(filepath.Dir(exe)) != "versions" {
		return ""
	}
	return filepath.Base(exe)
}

func cmdline(pid int) []string {
	b, _ := os.ReadFile(fmt.Sprintf("/proc/%d/cmdline", pid))
	return strings.Split(strings.TrimRight(string(b), "\x00"), "\x00")
}

func childrenOf(pid int) []int {
	var out []int
	entries, _ := os.ReadDir("/proc")
	for _, e := range entries {
		if c, err := strconv.Atoi(e.Name()); err == nil && ppidOf(c) == pid {
			out = append(out, c)
		}
	}
	return out
}

// claudeIn finds the claude process of a pane: the pane process itself, or the
// child of a `bash -c 'claude …; exec bash'` wrapper.
func claudeIn(panePID int) int {
	if claudeVersion(panePID) != "" {
		return panePID
	}
	for _, c := range childrenOf(panePID) {
		if claudeVersion(c) != "" {
			return c
		}
	}
	return 0
}

type pane struct {
	ID, Session, Window, WindowID, Path, Start string
	PID                                        int
}

func panes() []pane {
	b, err := tmuxCmd("list-panes", "-a", "-F", "#{pane_id}\t#{session_name}\t#{window_name}\t#{window_id}\t#{pane_current_path}\t#{pane_pid}\t#{pane_start_command}").Output()
	if err != nil {
		return nil
	}
	var out []pane
	for _, line := range strings.Split(strings.TrimSpace(string(b)), "\n") {
		f := strings.SplitN(line, "\t", 7)
		if len(f) < 7 {
			continue
		}
		pid, _ := strconv.Atoi(f[5])
		out = append(out, pane{f[0], f[1], f[2], f[3], f[4], f[6], pid})
	}
	return out
}

func attached(session string) bool {
	b, _ := tmuxCmd("list-clients", "-t", "="+session).Output()
	return strings.TrimSpace(string(b)) != ""
}

func latestClaude() string {
	home, _ := os.UserHomeDir()
	p, err := filepath.EvalSymlinks(filepath.Join(home, ".local", "bin", "claude"))
	if err != nil {
		return ""
	}
	return filepath.Base(p)
}

func has(args []string, flag string) bool {
	for _, a := range args {
		if a == flag || strings.HasPrefix(a, flag+"=") {
			return true
		}
	}
	return false
}

func cmdUpgrade(args []string) error {
	fl := flag.NewFlagSet("upgrade", flag.ExitOnError)
	dry := fl.Bool("n", false, "only show what would be restarted")
	noFetch := fl.Bool("no-update", false, "skip `claude update`")
	fl.Parse(args)

	if err := reconcileCodexPreferred(*dry); err != nil {
		fmt.Fprintf(os.Stderr, "sessel: %v\n", err)
	}

	if !*noFetch && !*dry {
		if out, err := exec.Command("claude", "update").CombinedOutput(); err != nil {
			fmt.Fprintf(os.Stderr, "sessel: claude update: %s\n", strings.TrimSpace(string(out)))
		}
	}
	latest := latestClaude()
	if latest == "" {
		return fmt.Errorf("cannot resolve ~/.local/bin/claude")
	}
	restarted := restartPanes(func(pid int) bool { return claudeVersion(pid) != latest }, latest, -1, *dry, true)
	if restarted == 0 && !*dry {
		fmt.Printf("nothing restarted, latest is %s\n", latest)
	}
	return nil
}

func isSpawner(args []string) bool { return has(args, "remote-control") && has(args, "--spawn") }

// restartPanes restarts the claude of every pane that stale picks once it has
// been idle for a while, at most limit of them (negative: all), and returns
// how many. to names what they move to; waits also prints the busy ones.
func restartPanes(stale func(pid int) bool, to string, limit int, dry, waits bool) int {
	reg := liveRegistry()
	restarted := 0

	for _, p := range panes() {
		if restarted == limit {
			break
		}
		pid := claudeIn(p.PID)
		if pid == 0 || !stale(pid) {
			continue
		}
		ver := claudeVersion(pid)
		args := cmdline(pid)
		label := fmt.Sprintf("%s:%s (%s, %s)", p.Session, p.Window, ver, strings.Join(args[1:min(len(args), 3)], " "))
		var argv []string      // empty: respawn with the pane's own start command
		var orphans []regEntry // spawner sessions the restarted spawner will not take back
		var named *regEntry    // a session whose given name must survive the resume
		switch {
		case isSpawner(args):
			for _, c := range childrenOf(pid) {
				if r, ok := reg[c]; !quiet(r, ok) {
					if waits {
						fmt.Printf("wait   %s: session %s is %s\n", label, r.Name, orUnknown(r.Status))
					}
					goto next
				}
			}
			if p.Session == serveTmux {
				argv = spawnerArgv(p.Path)
			}
			keep := reclaimedSession(p.Path)
			for _, c := range childrenOf(pid) {
				if r := reg[c]; r.SessionID != "" && (keep == "" || r.BridgeSessionID != keep) {
					orphans = append(orphans, r)
				}
			}
		case has(args, "--remote-control"):
			r, ok := reg[pid]
			if !quiet(r, ok) || attached(p.Session) {
				if waits {
					fmt.Printf("wait   %s: %s, attached=%v\n", label, orUnknown(r.Status), attached(p.Session))
				}
				continue
			}
			// resume this conversation, never start a fresh one in its place
			argv = []string{"claude", "--remote-control", r.Name, "--resume", r.SessionID}
			if r.NameSource == "user" {
				named = &r
			}
		default:
			continue // workers follow their spawner; single-session hosts end on their own
		}
		fmt.Printf("restart %s -> %s\n", label, to)
		if !dry {
			// one remote-control per folder: the old one must be gone before the new one starts.
			// Keep the pane while it is empty, or a pane running claude directly closes with it.
			tmuxCmd("set-option", "-p", "-t", p.ID, "remain-on-exit", "on").Run()
			stop(pid)
			if named != nil {
				keepName(*named)
			}
			rargs := []string{"respawn-pane", "-k", "-t", p.ID, "-c", p.Path}
			if len(argv) > 0 {
				rargs = append(rargs, "-e", "LANG=C.UTF-8")
				rargs = append(rargs, argv...)
			}
			out, err := tmuxCmd(rargs...).CombinedOutput()
			tmuxCmd("set-option", "-p", "-u", "-t", p.ID, "remain-on-exit").Run()
			for _, r := range orphans {
				resumeOrphan(r)
			}
			if err != nil {
				fmt.Fprintf(os.Stderr, "sessel: %s: %s\n", label, strings.TrimSpace(string(out)))
				continue
			}
			restarted++
		} else {
			for _, r := range orphans {
				fmt.Printf("resume %s (%s) in tmux\n", r.SessionID, r.Name)
			}
		}
	next:
	}
	return restarted
}

func keepName(r regEntry) {
	s, err := mustLoad().Resolve(r.SessionID)
	if err == nil {
		err = KeepName(s, r.Name)
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "sessel: keep name %s for %s: %v\n", r.Name, r.SessionID, err)
	}
}

// resumeOrphan continues a session whose spawner was replaced, as sessel open
// does. Its Remote Control id changes: a folder with a spawner has no room for
// a second remote-control server to reattach the old one.
func resumeOrphan(r regEntry) {
	for i := 0; i < 30 && alive(r.PID, r.ProcStart); i++ {
		time.Sleep(500 * time.Millisecond)
	}
	s, err := mustLoad().Resolve(r.SessionID)
	if err == nil && s.State != Dead {
		err = fmt.Errorf("still running")
	}
	if err == nil {
		var name string
		if name, err = ResumeDetached(s); err == nil {
			fmt.Printf("resume %s (%s) in tmux %s\n", s.UUID, s.Title, name)
		}
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "sessel: resume %s: %v\n", r.SessionID, err)
	}
}

func stop(pid int) {
	if proc, err := os.FindProcess(pid); err == nil {
		proc.Signal(syscall.SIGTERM)
	}
	for i := 0; i < 30 && claudeVersion(pid) != ""; i++ {
		time.Sleep(500 * time.Millisecond)
	}
}

func orUnknown(s string) string {
	if s == "" {
		return "unknown"
	}
	return s
}
