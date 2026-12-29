package main

// Switching the Claude account (clauth switch, /login) cuts Remote Control in
// every running session, leaves the ones the old account's limit stopped
// standing, and leaves the spawners registered with the old account. sessel
// watch notices the switch and puts all three right; sessel reconnect does it
// by hand.

import (
	"bytes"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

const (
	accountFor    = 24 * time.Hour   // how long after a switch busy sessions are still picked up
	accountRetry  = 10 * time.Minute // before the same thing is typed into a session again
	accountReport = 10 * time.Minute // report by then, even if some sessions are still busy
	accountSettle = 3 * time.Minute  // sessions take a moment to notice the switch
	accountSpawns = 2                // spawners restarted per round
)

const resumeAfterLimit = "The Claude account on this machine was switched, so the usage limit that stopped your last turn no longer applies. " +
	"Continue where you stopped. If a Claude Security scan was running, resume it with `/claude-security continue the scan`."

type accountState struct {
	Account   string    `json:"account"`             // see currentAccount
	Candidate string    `json:"candidate,omitempty"` // seen once, a switch when seen again
	Changed   time.Time `json:"changed,omitzero"`
	// Spawners running at the switch, by pid with their start time.
	Spawners map[int]string       `json:"spawners,omitempty"`
	Tried    map[string]time.Time `json:"tried,omitempty"` // "<uuid> <what>" -> when it was typed in

	Reconnected int  `json:"reconnected,omitempty"`
	Resumed     int  `json:"resumed,omitempty"`
	Restarted   int  `json:"restarted,omitempty"`
	Reported    bool `json:"reported,omitempty"`
}

func accountStatePath() string { return filepath.Join(configDir(), "account.json") }

func loadAccountState() *accountState {
	st := &accountState{}
	if b, err := os.ReadFile(accountStatePath()); err == nil {
		json.Unmarshal(b, st)
	}
	return st
}

func (st *accountState) save() error {
	b, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		return err
	}
	if err := os.WriteFile(accountStatePath()+".tmp", b, 0o600); err != nil {
		return err
	}
	return os.Rename(accountStatePath()+".tmp", accountStatePath())
}

// currentAccount is clauth's active profile, else the account and organization
// uuid in ~/.claude.json, which a clauth switch can leave without an account.
func currentAccount() string {
	if cs := loadClauthStatus(); cs != nil && cs.ActiveProfile != "" {
		return "clauth:" + cs.ActiveProfile
	}
	home, _ := os.UserHomeDir()
	b, err := os.ReadFile(filepath.Join(home, ".claude.json"))
	if err != nil {
		return ""
	}
	var v struct {
		OAuth struct {
			Account string `json:"accountUuid"`
			Org     string `json:"organizationUuid"`
		} `json:"oauthAccount"`
	}
	if json.Unmarshal(b, &v) != nil || v.OAuth.Account == "" {
		return ""
	}
	return v.OAuth.Account + "/" + v.OAuth.Org
}

// accountReady: ~/.claude.json describes the account whose token is in use. A
// clauth switch can drop the description or leave the old one, and Remote
// Control does not start without it.
func accountReady() bool {
	home, _ := os.UserHomeDir()
	type ids struct {
		Account string `json:"accountUuid"`
		Org     string `json:"organizationUuid"`
	}
	var conf struct {
		OAuth ids `json:"oauthAccount"`
	}
	var cred struct {
		OAuth ids `json:"claudeAiOauth"`
	}
	a, err1 := os.ReadFile(filepath.Join(home, ".claude.json"))
	b, err2 := os.ReadFile(filepath.Join(claudeHome(), ".credentials.json"))
	if err1 != nil || err2 != nil || json.Unmarshal(a, &conf) != nil || json.Unmarshal(b, &cred) != nil {
		return false
	}
	return conf.OAuth.Account != "" && (cred.OAuth.Account == "" || conf.OAuth == cred.OAuth)
}

// refreshAccount makes claude fetch the description, which any call does.
func refreshAccount() {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	c := exec.CommandContext(ctx, "claude", "-p", "--model", "haiku", "--strict-mcp-config", "--no-session-persistence", "Reply with ok")
	c.Dir = os.TempDir()
	c.Run() // accountReady tells whether it helped
}

// observe records the account and reports a switch. A running claude may write
// its old copy of ~/.claude.json back for a moment, so a new account counts
// only when two rounds in a row see it.
func (st *accountState) observe(account string) bool {
	switch {
	case account == "" || account == st.Account:
		st.Candidate = ""
	case st.Account == "":
		st.Account = account
	case account != st.Candidate:
		st.Candidate = account
	default:
		return true
	}
	return false
}

// begin starts over for a switch to account.
func (st *accountState) begin(account string, now time.Time, spawners map[int]string) {
	*st = accountState{Account: account, Changed: now, Spawners: spawners}
}

func runningSpawners() map[int]string {
	out := map[int]string{}
	for _, p := range panes() {
		if pid := claudeIn(p.PID); pid != 0 && isSpawner(cmdline(pid)) {
			out[pid] = procStartOf(pid)
		}
	}
	return out
}

// tail is what the end of a transcript says about the account.
type tail struct {
	RCLost   bool      // Remote Control went because the account changed
	LimitAt  time.Time // the last turn ended on a usage limit
	ResetsAt time.Time // when that limit resets
	// Claude Code continues by itself once a limit resets, or resumes a
	// workflow, but gave that up because the login changed.
	Cancelled bool
}

func (t tail) stoppedBy(switched time.Time) bool {
	return t.Cancelled || !t.LimitAt.IsZero() && t.LimitAt.Before(switched) && (t.ResetsAt.IsZero() || t.ResetsAt.After(switched))
}

// over: the limit or the login change ended the last turn.
func (t tail) over() bool { return t.Cancelled || !t.LimitAt.IsZero() }

func readTail(path string) (tail, error) {
	const size = 2 << 20
	f, err := os.Open(path)
	if err != nil {
		return tail{}, err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return tail{}, err
	}
	off := max(0, fi.Size()-size)
	b := make([]byte, fi.Size()-off)
	n, err := f.ReadAt(b, off)
	if n < len(b) && err != nil {
		return tail{}, err
	}
	return parseTail(b), nil
}

func parseTail(b []byte) tail {
	var t tail
	for line := range bytes.SplitSeq(b, []byte("\n")) {
		if !bytes.Contains(line, []byte(`"type":"assistant"`)) && !bytes.Contains(line, []byte(`"type":"system"`)) {
			continue
		}
		var r struct {
			Type      string    `json:"type"`
			Subtype   string    `json:"subtype"`
			Sidechain bool      `json:"isSidechain"`
			Timestamp time.Time `json:"timestamp"`
			Content   any       `json:"content"`
			IsError   bool      `json:"isApiErrorMessage"`
			APIError  string    `json:"apiError"`
			Quota     struct {
				ResetsAt int64 `json:"resetsAt"`
			} `json:"quotaLimits"`
		}
		if json.Unmarshal(line, &r) != nil || r.Sidechain {
			continue
		}
		text, _ := r.Content.(string)
		switch {
		case r.Type == "system" && r.Subtype == "bridge_status":
			t.RCLost = false
		case r.Type == "system" && strings.HasPrefix(text, "Remote Control disconnected"):
			t.RCLost = strings.Contains(text, "account or organization changed")
		case r.Type == "system" && strings.Contains(text, "your login changed") &&
			(strings.HasPrefix(text, "Automatic continue stopped") || strings.HasPrefix(text, "Workflow paused")):
			t.Cancelled = true
		case r.Type == "assistant" && r.IsError && r.APIError == "usage_limit_reached":
			t.LimitAt, t.ResetsAt, t.Cancelled = r.Timestamp, time.Time{}, false
			if r.Quota.ResetsAt > 0 {
				t.ResetsAt = time.Unix(r.Quota.ResetsAt, 0)
			}
		case r.Type == "assistant" && !r.IsError:
			t.LimitAt, t.ResetsAt, t.Cancelled = time.Time{}, time.Time{}, false
		}
	}
	return t
}

// need is one thing to type into a session.
type need struct {
	s    *Session
	what string // reconnect or resume
	// paused: the last turn is over, whatever still runs in the background
	paused bool
}

func (n need) key() string { return n.s.UUID + " " + n.what }

func (n need) text() string {
	if n.what == "reconnect" {
		return "/remote-control"
	}
	return resumeAfterLimit
}

// needs lists what the sessions in tmux still lack, at most one thing each:
// Remote Control first, so the phone shows the resumed turn.
func (st *accountState) needs(sessions []*Session) []need {
	var out []need
	for _, s := range sessions {
		if s.AgentName() != AgentClaude || s.State != LiveTmux || s.Tmux == "" {
			continue
		}
		t, err := readTail(s.File)
		switch {
		case err != nil:
		case !s.Connected && (t.RCLost || !s.startedAt.IsZero() && s.startedAt.Before(st.Changed)):
			out = append(out, need{s, "reconnect", t.over()})
		case t.stoppedBy(st.Changed):
			out = append(out, need{s, "resume", t.over()})
		}
	}
	return out
}

func (st *accountState) spawnerLeft(pid int) bool {
	start, ok := st.Spawners[pid]
	return ok && alive(pid, start)
}

// accountRound is one round of sessel watch: notice a switch, then type what
// the sessions need and restart a few spawners. Whatever is busy, shows a
// dialog or holds a draft is tried again next round.
func accountRound(now time.Time, reportTo string) error {
	st := loadAccountState()
	before, _ := json.Marshal(st)
	if account := currentAccount(); st.observe(account) {
		st.begin(account, now, runningSpawners())
		logf("account: switched%s, %d spawners to restart", profileLabel(), len(st.Spawners))
	}
	if !st.Changed.IsZero() && now.Sub(st.Changed) < accountFor {
		st.work(now, reportTo)
	}
	if after, _ := json.Marshal(st); bytes.Equal(before, after) {
		return nil
	}
	return st.save()
}

func (st *accountState) work(now time.Time, reportTo string) {
	if st.Tried == nil {
		st.Tried = map[string]time.Time{}
	}
	todo := st.needs(mustLoad().Sessions)
	left := len(todo)
	ready := accountReady()
	if !ready && left+len(st.Spawners) > 0 && now.Sub(st.Tried["refresh"]) >= accountRetry {
		st.Tried["refresh"] = now
		refreshAccount()
		if ready = accountReady(); !ready {
			logf("account: ~/.claude.json does not describe the new account; Remote Control waits")
		}
	}
	for _, n := range todo {
		if now.Sub(st.Tried[n.key()]) < accountRetry || (n.what == "reconnect" && !ready) {
			continue
		}
		in := sessionTarget(n.s)
		in.Paused = n.paused
		how, ok, err := in.try(n.text())
		if err != nil {
			logf("account: %s %s: %v", n.what, n.s.Name(), err)
		}
		if err != nil || !ok {
			if strings.Contains(how, "did not take it") {
				st.Tried[n.key()] = now
			}
			continue
		}
		st.Tried[n.key()] = now
		logf("account: %s %s", n.what, n.s.Name())
		if n.what == "reconnect" {
			st.Reconnected++
			if err := nameOnPhone(n.s, in); err != nil {
				logf("account: title of %s: %v", n.s.Name(), err)
			}
		} else {
			st.Resumed++
		}
	}
	if ready {
		st.Restarted += restartPanes(st.spawnerLeft, "the new account", accountSpawns, false, false)
	}
	for pid := range st.Spawners {
		if !st.spawnerLeft(pid) {
			delete(st.Spawners, pid)
		}
	}

	since := now.Sub(st.Changed)
	if st.Reported || since < accountSettle || (left+len(st.Spawners) > 0 && since < accountReport) {
		return
	}
	st.Reported = true
	msg := st.report(todo)
	logf("account: %s", msg)
	if reportTo == "" {
		return
	}
	in, err := loadInbox(reportTo, "")
	if err == nil {
		_, err = in.deliver("sessel watch: " + msg + "\n\nTell the user in one short phone notification (PushNotification). Nothing else to do.")
	}
	if err == nil {
		err = in.save()
	}
	if err != nil {
		logf("account: report to inbox %s: %v", reportTo, err)
	}
}

// nameOnPhone gives a new Remote Control connection the session's name; it
// starts out titled after the conversation. /remote-control NAME does not do
// it: Claude Code 2.1.358 sends the name as a prompt.
func nameOnPhone(s *Session, in *inbox) error {
	if s.UserName == "" {
		return nil
	}
	for i := 0; liveRegistry()[s.PID].BridgeSessionID == ""; i++ {
		if i == 20 {
			return fmt.Errorf("not connected after 10 seconds")
		}
		time.Sleep(500 * time.Millisecond)
	}
	how, ok, err := in.try("/rename " + s.UserName)
	if err == nil && !ok {
		err = fmt.Errorf("%s", how)
	}
	return err
}

func (st *accountState) report(todo []need) string {
	msg := fmt.Sprintf("the Claude account was switched%s. Remote Control reconnected in %d sessions, %d sessions stopped by the limit resumed, %d spawners restarted.",
		profileLabel(), st.Reconnected, st.Resumed, st.Restarted)
	var waiting []string
	for _, n := range todo {
		if st.Tried[n.key()].IsZero() {
			waiting = append(waiting, n.s.Name()+" ("+n.what+")")
		}
	}
	if len(waiting) > 0 {
		msg += " Not free yet, done once they are: " + strings.Join(waiting, ", ") + "."
	}
	if len(st.Spawners) > 0 {
		msg += fmt.Sprintf(" %d spawners still have a session in use.", len(st.Spawners))
	}
	return msg
}

func profileLabel() string {
	if cs := loadClauthStatus(); cs != nil && cs.ActiveProfile != "" {
		return " to " + cs.ActiveProfile
	}
	return ""
}

func cmdReconnect(args []string) error {
	fl := flag.NewFlagSet("reconnect", flag.ExitOnError)
	dry := fl.Bool("n", false, "only show what would be done")
	fl.Parse(args)
	account := currentAccount()
	if account == "" {
		return fmt.Errorf("no active clauth profile and no signed-in account in ~/.claude.json")
	}
	unlock, err := lockState()
	if err != nil {
		return err
	}
	defer unlock()
	st := &accountState{}
	st.begin(account, time.Now(), runningSpawners())
	for _, n := range st.needs(mustLoad().Sessions) {
		fmt.Printf("%-9s %s\n", n.what, n.s.Name())
	}
	fmt.Printf("%d spawners to restart\n", len(st.Spawners))
	if *dry {
		return nil
	}
	fmt.Println("sessel watch does this over the next minutes, see its log")
	return st.save()
}
