package main

// An inbox is a named, long-lived Claude session that messages are delivered
// to: typed into its prompt while it sits idle, queued while it works or shows
// a dialog, resuming it when it is stopped and starting it on first use.
// sessel send delivers by hand or from scripts; sessel watch drains the queues
// and feeds its sources in.

import (
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/charmbracelet/x/ansi"
)

type inbox struct {
	Name  string   `json:"-"`
	UUID  string   `json:"uuid,omitempty"`
	Dir   string   `json:"dir"`
	Queue []string `json:"queue,omitempty"`
	// Aliases: other names a session of this inbox may carry, such as
	// ZWEIUNDEINS for the inbox 2und1.ch. Set by hand in the inbox's file.
	Aliases []string `json:"aliases,omitempty"`
	// Plain: an ordinary session (a reminder's target), not an inbox. It keeps
	// its own name and tmux session, and is never started fresh.
	Plain bool `json:"-"`
	// Paused: the last turn is over, and the session counts as busy only for a
	// workflow or agent it left in the background.
	Paused bool `json:"-"`
}

// sessionTarget wraps an existing session so a message reaches it the way
// one reaches an inbox.
func sessionTarget(s *Session) *inbox {
	return &inbox{Name: s.Title, UUID: s.UUID, Dir: s.Cwd, Plain: true}
}

// Dots are allowed so an inbox can carry a repo's name, such as 2und1.ch.
var inboxNameOK = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_.-]*$`)

func inboxDir() string {
	dir, err := os.UserConfigDir()
	if err != nil {
		return ""
	}
	return filepath.Join(dir, "sessel", "inbox")
}

// loadInbox reads the inbox called name; dir is where a new one starts.
func loadInbox(name, dir string) (*inbox, error) {
	if !inboxNameOK.MatchString(name) {
		return nil, fmt.Errorf("inbox name %q: use letters, digits, ., - and _", name)
	}
	in := &inbox{Name: name}
	b, err := os.ReadFile(filepath.Join(inboxDir(), name+".json"))
	switch {
	case err == nil:
		if err := json.Unmarshal(b, in); err != nil {
			return nil, fmt.Errorf("inbox %s: %w", name, err)
		}
	case os.IsNotExist(err):
		if dir == "" {
			return nil, fmt.Errorf("no inbox %q yet; give the folder it starts in with -C", name)
		}
	default:
		return nil, err
	}
	if in.Dir == "" {
		abs, err := filepath.Abs(dir)
		if err != nil {
			return nil, err
		}
		in.Dir = abs
	}
	return in, nil
}

func (in *inbox) save() error {
	if err := os.MkdirAll(inboxDir(), 0o700); err != nil {
		return err
	}
	b, err := json.MarshalIndent(in, "", "  ")
	if err != nil {
		return err
	}
	p := filepath.Join(inboxDir(), in.Name+".json")
	if err := os.WriteFile(p+".tmp", b, 0o600); err != nil {
		return err
	}
	return os.Rename(p+".tmp", p)
}

func allInboxes() []*inbox {
	files, _ := filepath.Glob(filepath.Join(inboxDir(), "*.json"))
	var out []*inbox
	for _, f := range files {
		if in, err := loadInbox(strings.TrimSuffix(filepath.Base(f), ".json"), ""); err == nil {
			out = append(out, in)
		}
	}
	return out
}

// tmuxSession is where sessel starts the inbox; '@' keeps it apart from the
// <repo> and <repo>-<uuid8> sessions, as for codex and agy.
func (in *inbox) tmuxSession() string {
	if in.Plain {
		return tmuxName(in.Dir) + "-" + in.UUID[:8] // as ResumeDetached names it
	}
	return tmuxUnsafe.ReplaceAllString(in.Name, "_") + "@inbox"
}

// session is the inbox's session as the store sees it: by the remembered
// uuid, else a session that already carries its name (in any folder and
// spelling, running before stopped, the oldest first, which is the user's own
// rather than one sessel started), else the Claude in its tmux session.
func (in *inbox) session(store *Store) *Session {
	if in.UUID != "" {
		if s := store.Get(in.UUID); s != nil {
			return s
		}
	}
	if !in.Plain {
		if s := namedSession(store.Sessions, in.names()...); s != nil {
			in.UUID = s.UUID
			return s
		}
	}
	for _, s := range store.Sessions {
		if strings.HasPrefix(s.Tmux, in.tmuxSession()+":") && s.AgentName() == AgentClaude {
			in.UUID = s.UUID
			return s
		}
	}
	return nil
}

func (in *inbox) names() []string { return append([]string{in.Name}, in.Aliases...) }

// hasName matches the names a session goes by: while it runs, after it
// stopped (the registry keeps it), and its transcript title.
func hasName(s *Session, names ...string) bool {
	for _, n := range names {
		if strings.EqualFold(s.LiveName, n) || strings.EqualFold(s.LastName, n) || strings.EqualFold(s.Title, n) {
			return true
		}
	}
	return false
}

func namedSession(sessions []*Session, names ...string) *Session {
	var best *Session
	for _, s := range sessions {
		if s.AgentName() != AgentClaude || !hasName(s, names...) {
			continue
		}
		switch {
		case best == nil:
			best = s
		case (s.State != Dead) != (best.State != Dead):
			if s.State != Dead {
				best = s
			}
		case s.Stats.FirstAt != "" && (best.Stats.FirstAt == "" || s.Stats.FirstAt < best.Stats.FirstAt):
			best = s
		}
	}
	return best
}

// deliver hands msg to the session, or queues it behind earlier messages
// while the session cannot take it, and says which.
func (in *inbox) deliver(msg string) (string, error) {
	if len(in.Queue) > 0 {
		in.Queue = append(in.Queue, msg)
		return "queued behind earlier messages", nil
	}
	how, ok, err := in.try(msg)
	if err == nil && !ok {
		in.Queue = append(in.Queue, msg)
	}
	return how, err
}

// drain delivers the oldest queued message if the session takes it now; one
// per call, so the session's status has caught up before the next.
func (in *inbox) drain() (bool, error) {
	if len(in.Queue) == 0 {
		return false, nil
	}
	_, ok, err := in.try(in.Queue[0])
	if err != nil || !ok {
		return false, err
	}
	in.Queue = in.Queue[1:]
	return true, nil
}

// What the inbox's session looks like right now, and what to do about a
// message. Kept apart from tmux and the store, so the cases a night brings
// (restart, upgrade, rebind, a new auto title) are tested in inbox_test.go.
type inboxView struct {
	Found      bool // a session with the inbox's uuid, or in its tmux session
	TmuxExists bool // tmux session <name>@inbox exists
	Dead       bool // its claude process is gone
	InTmux     bool // it runs in a tmux pane sessel can type into
	Outside    bool // it runs without a pane sessel can type into (a spawner's)
	IdleFor    time.Duration
	Busy       bool   // it is working on a turn
	Dialog     bool   // it shows a permission or question dialog
	Draft      bool   // its prompt holds unsent text, which a paste would join
	Name       string // the running process's name, which the phone shows
}

type step int

const (
	stepQueue    step = iota
	stepStart         // new session in a new tmux session
	stepResume        // resume in a new tmux session
	stepResumeIn      // resume in a new window of the leftover tmux session
	stepType          // type the message in
	stepRename        // type /rename <name>, then the message
	stepMove          // stop it and resume it in tmux with the message, as sessel open does
)

func plan(v inboxView, name string, plain bool) (step, string) {
	switch {
	case plain && !v.Found:
		return stepQueue, "queued: the session is gone"
	case !v.Found && v.TmuxExists:
		return stepQueue, "queued: the session is starting"
	case !v.Found:
		return stepStart, "started"
	case v.Dead && v.TmuxExists:
		return stepResumeIn, "resumed in a new window" // rebind's `exec bash` outlives claude
	case v.Dead:
		return stepResume, "resumed"
	case v.Outside && (v.Busy || v.Dialog || v.IdleFor < moveAfter):
		return stepQueue, "queued: the session runs outside tmux and was in use in the last 10 minutes"
	case v.Outside:
		return stepMove, "moved into tmux and resumed"
	case !v.InTmux:
		return stepQueue, "queued: the session runs outside tmux"
	case v.Busy:
		return stepQueue, "queued: the session is working"
	case v.Dialog:
		return stepQueue, "queued: the session waits for an answer"
	case v.Draft:
		return stepQueue, "queued: someone is typing in the session"
	case !plain && !strings.EqualFold(v.Name, name): // keep the user's spelling (LIBRETTO)
		return stepRename, "renamed back to " + name + " and typed in"
	}
	return stepType, "typed in"
}

// moveAfter: a session outside tmux is moved in only after this long idle,
// as sessel upgrade waits before it restarts one.
const moveAfter = 10 * time.Minute

// startsLeft caps how many sessions one round of sessel watch starts or
// resumes, so a nightly report for a dozen projects does not start a dozen
// Claudes at once; the rest wait in their queues. Negative: no cap.
var startsLeft = -1

// try delivers msg if the session can take it now (ok true), else says why not.
func (in *inbox) try(msg string) (how string, ok bool, err error) {
	ts := in.tmuxSession()
	s := in.session(mustLoad())
	v := inboxView{Found: s != nil, TmuxExists: hasTmuxSession(ts)}
	if s != nil {
		v.Dead, v.InTmux, v.Busy, v.Name = s.State == Dead, s.State == LiveTmux && s.Tmux != "", s.Busy && !in.Paused, s.LiveName
		v.Outside = s.State == LiveOutside && s.PID != 0
		if v.Outside {
			v.Dialog = s.Waiting
			if !s.Busy && !s.Waiting && !s.StatusSince.IsZero() {
				v.IdleFor = time.Since(s.StatusSince)
			}
		}
		if v.InTmux && !v.Dead && !v.Busy {
			screen, err := tmuxCmd("capture-pane", "-p", "-e", "-t", s.Tmux, "-S", "-30").Output()
			v.Dialog = s.Waiting || err != nil || dialogShown(ansi.Strip(string(screen)))
			v.Draft = err == nil && draftShown(string(screen))
			v.Busy = in.Paused && strings.Contains(ansi.Strip(string(screen)), "esc to interrupt")
		}
	}
	st, how := plan(v, in.Name, in.Plain)
	if st == stepRename && s != nil && hasName(&Session{LiveName: s.LiveName}, in.Aliases...) {
		st, how = stepType, "typed in" // it carries one of the inbox's other names
	}
	// --name makes the name the user's, which sessel upgrade and rebind keep;
	// --remote-control NAME alone gives way to an automatic title. A session
	// adopted under one of the inbox's names keeps its own spelling.
	name := in.Name
	if s != nil && hasName(s, in.names()...) {
		name = s.Title
		if s.LiveName != "" && hasName(&Session{LiveName: s.LiveName}, in.names()...) {
			name = s.LiveName
		}
	}
	argv := []string{"claude", "--name", name, "--remote-control", name}
	if in.Plain {
		argv = []string{"claude", "--remote-control", s.Title} // as ResumeDetached
	}
	if st == stepStart || st == stepResume || st == stepResumeIn || st == stepMove {
		if startsLeft == 0 {
			return "queued: enough sessions started this round", false, nil
		}
		startsLeft--
		// An untrusted folder stops a fresh claude at the trust dialog, unattended.
		dir := in.Dir
		if s != nil {
			dir = s.Cwd
		}
		if filepath.Dir(filepath.Clean(dir)) == developRoot {
			if err := trust(dir); err != nil {
				return how, false, err
			}
		}
	}
	switch st {
	case stepQueue:
		return how, false, nil
	case stepStart:
		return how, true, ensureSession(ts, in.Dir, append(argv, msg)...)
	case stepMove:
		// Its Remote Control id changes, as with sessel open; the name stays.
		if err := Stop(s); err != nil {
			return how, false, err
		}
		if !in.Plain {
			KeepName(s, name)
		}
		return how, true, ensureSession(ts, s.Cwd, append(argv, "--resume", s.UUID, msg)...)
	case stepResume, stepResumeIn:
		if !in.Plain {
			KeepName(s, name)
		}
		argv = append(argv, "--resume", s.UUID, msg)
		if st == stepResume {
			return how, true, ensureSession(ts, s.Cwd, argv...)
		}
		args := append([]string{"new-window", "-t", "=" + ts + ":", "-c", s.Cwd}, argv...)
		if out, err := tmuxCmd(args...).CombinedOutput(); err != nil {
			return how, false, fmt.Errorf("tmux: %s", strings.TrimSpace(string(out)))
		}
		return how, true, nil
	case stepRename:
		if err := typeInto(s.Tmux, "/rename "+in.Name); err != nil {
			return how, false, err
		}
		time.Sleep(2 * time.Second)
	}
	before := fileSize(s.File)
	if err := typeInto(s.Tmux, msg); err != nil {
		return how, false, err
	}
	// A dialog that opened after the check swallows the message without a
	// trace; a submitted one lands in the transcript within a second or two.
	for i := 0; i < 20; i++ {
		if fileSize(s.File) > before {
			return how, true, nil
		}
		time.Sleep(500 * time.Millisecond)
	}
	return "queued: typed in, but the session did not take it", false, nil
}

func fileSize(p string) int64 {
	fi, err := os.Stat(p)
	if err != nil {
		return -1
	}
	return fi.Size()
}

// Claude Code shows its suggested next prompt dimmed (SGR 2) until it is reset.
var dimmed = regexp.MustCompile(`\x1b\[2m[^\x1b]*`)

// draftShown is true when the prompt line (the last one starting with ❯)
// holds text someone has typed and not sent. screen carries the pane's colours,
// so a dimmed suggestion does not count.
func draftShown(screen string) bool {
	lines := strings.Split(screen, "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		l := strings.TrimSpace(ansi.Strip(dimmed.ReplaceAllString(lines[i], "")))
		if rest, ok := strings.CutPrefix(l, "❯"); ok {
			return strings.TrimSpace(strings.Trim(rest, "\u00a0")) != ""
		}
	}
	return false
}

// dialogShown backs up the registry's "waiting", which a dialog Claude opens
// on its own (such as "Teach auto mode about your environment?") may not set.
func dialogShown(screen string) bool {
	// Only dialog footers: a reply that asks "Do you want me to …" is no dialog.
	screen = strings.ToLower(screen)
	for _, marker := range []string{"esc to cancel", "enter to select", "to navigate"} {
		if strings.Contains(screen, marker) {
			return true
		}
	}
	return false
}

// typeInto pastes msg as one bracketed paste, so its newlines do not submit
// it line by line, then presses Enter.
func typeInto(target, msg string) error {
	const buf = "sessel-inbox"
	load := tmuxCmd("load-buffer", "-b", buf, "-")
	load.Stdin = strings.NewReader(msg)
	if out, err := load.CombinedOutput(); err != nil {
		return fmt.Errorf("tmux load-buffer: %s", strings.TrimSpace(string(out)))
	}
	if out, err := tmuxCmd("paste-buffer", "-d", "-p", "-b", buf, "-t", target).CombinedOutput(); err != nil {
		return fmt.Errorf("tmux paste-buffer: %s", strings.TrimSpace(string(out)))
	}
	time.Sleep(time.Second) // the TUI folds a long paste before it takes Enter
	if out, err := tmuxCmd("send-keys", "-t", target, "Enter").CombinedOutput(); err != nil {
		return fmt.Errorf("tmux send-keys: %s", strings.TrimSpace(string(out)))
	}
	return nil
}

func cmdSend(args []string) error {
	fl := flag.NewFlagSet("send", flag.ExitOnError)
	dir := fl.String("C", "", "folder a new inbox starts its session in")
	fl.Parse(args)
	if fl.NArg() != 2 {
		return fmt.Errorf("usage: sessel send [-C dir] <inbox> <text|->")
	}
	msg := fl.Arg(1)
	if msg == "-" {
		b, err := io.ReadAll(os.Stdin)
		if err != nil {
			return err
		}
		msg = string(b)
	}
	msg = strings.TrimRight(msg, "\n")
	if strings.TrimSpace(msg) == "" {
		return fmt.Errorf("nothing to send")
	}
	unlock, err := lockState()
	if err != nil {
		return err
	}
	defer unlock()
	in, err := loadInbox(fl.Arg(0), *dir)
	if err != nil {
		return err
	}
	how, err := in.deliver(msg)
	if err != nil {
		return err
	}
	fmt.Println(how)
	return in.save()
}

func cmdInbox(args []string) error {
	if len(args) > 0 {
		return fmt.Errorf("usage: sessel inbox")
	}
	ins := allInboxes()
	sort.Slice(ins, func(i, j int) bool { return ins[i].Name < ins[j].Name })
	store := mustLoad()
	w := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
	fmt.Fprintln(w, "INBOX\tFOLDER\tSTATE\tQUEUED\tNAME\tUUID")
	for _, in := range ins {
		state, title, uuid := "none yet", "-", "-"
		if s := in.session(store); s != nil {
			state, title, uuid = s.State.String(), oneLine(s.Title, 40), s.UUID
			if s.LiveName != "" {
				title = oneLine(s.LiveName, 40)
			}
			if s.Busy {
				state += ", working"
			}
		}
		fmt.Fprintf(w, "%s\t%s\t%s\t%d\t%s\t%s\n", in.Name, in.Dir, state, len(in.Queue), title, uuid)
	}
	return w.Flush()
}
