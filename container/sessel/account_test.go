package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const (
	lost    = `{"type":"system","subtype":"informational","content":"Remote Control disconnected — signed-in claude.ai account or organization changed on this machine — run /remote-control"}` + "\n"
	offline = `{"type":"system","subtype":"informational","content":"Remote Control disconnected — could not reach the Remote Control server for about 30 minutes"}` + "\n"
	active  = `{"type":"system","subtype":"bridge_status","content":"/remote-control is active"}` + "\n"
	limit   = `{"type":"assistant","timestamp":"2026-12-27T14:38:51.408Z","isApiErrorMessage":true,"apiError":"usage_limit_reached","quotaLimits":{"resetsAt":1798491600},"message":{"content":[]}}` + "\n"
	stopped = `{"type":"system","subtype":"informational","content":"Automatic continue stopped · your login changed or ended · send a prompt to continue"}` + "\n"
	reply   = `{"type":"assistant","timestamp":"2026-12-27T14:40:00Z","message":{"content":[{"type":"text","text":"Remote Control disconnected"}]}}` + "\n"
	sub     = `{"type":"assistant","isSidechain":true,"timestamp":"2026-12-27T14:40:00Z","message":{"content":[]}}` + "\n"
	notice  = `{"type":"user","message":{"content":"<task-notification>"}}` + "\n"
)

func TestParseTail(t *testing.T) {
	switched := time.Date(2026, 12, 27, 15, 27, 0, 0, time.UTC)
	cases := []struct {
		name, in       string
		rcLost, resume bool
	}{
		{"cut in half, then a reply", `ssage":{"x":1}}` + "\n" + reply, false, false},
		{"switched", reply + lost, true, false},
		{"reconnected", lost + active, false, false},
		{"lost again after a reconnect", lost + active + lost, true, false},
		{"lost for another reason", offline, false, false},
		{"stopped by the limit, a task ended since", limit + notice, false, true},
		{"stopped by the limit and cut off", limit + lost, true, true},
		{"went on after the limit", limit + reply, false, false},
		{"wrapped up at the limit, then the login changed", reply + stopped, false, true},
		{"continued after the login changed", stopped + reply, false, false},
		{"the new account ran out too", stopped + strings.Replace(limit, "T14:", "T16:", 1), false, false},
		{"only a subagent went on", limit + sub, false, true},
	}
	for _, c := range cases {
		got := parseTail([]byte(c.in))
		if got.RCLost != c.rcLost || got.stoppedBy(switched) != c.resume {
			t.Errorf("%s: lost %v, resume %v", c.name, got.RCLost, got.stoppedBy(switched))
		}
	}
	tl := parseTail([]byte(limit))
	if tl.stoppedBy(tl.LimitAt.Add(-time.Minute)) {
		t.Error("the new account's own limit taken for the old one's")
	}
	if tl.stoppedBy(tl.ResetsAt.Add(time.Hour)) {
		t.Error("a limit that had reset before the switch resumed")
	}
}

func TestObserveAccount(t *testing.T) {
	st := &accountState{}
	for i, c := range []struct {
		account string
		want    bool
	}{
		{"a", false}, // the first run only remembers
		{"a", false},
		{"b", false}, // seen once
		{"a", false}, // an old copy written back
		{"b", false},
		{"", false}, // unreadable for a moment
		{"b", false},
		{"b", true},
	} {
		if got := st.observe(c.account); got != c.want {
			t.Errorf("round %d (%q): got %v", i, c.account, got)
		}
	}
}

func TestNeeds(t *testing.T) {
	dir := t.TempDir()
	mk := func(id, content string, state State, agent string) *Session {
		f := filepath.Join(dir, id+".jsonl")
		if err := os.WriteFile(f, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		return &Session{UUID: id, File: f, State: state, Tmux: "x:@1.%1", Agent: agent}
	}
	started := func(s *Session, connected bool) *Session {
		s.startedAt, s.Connected = time.Date(2026, 12, 27, 4, 0, 0, 0, time.UTC), connected
		return s
	}
	st := &accountState{Changed: time.Date(2026, 12, 27, 15, 27, 0, 0, time.UTC)}
	all := []*Session{
		mk("both", limit+lost, LiveTmux, AgentClaude),
		mk("limit", limit, LiveTmux, AgentClaude),
		mk("paused", reply+stopped, LiveTmux, AgentClaude),
		started(mk("pushed out of the tail", reply, LiveTmux, AgentClaude), false),
		started(mk("connected", lost, LiveTmux, AgentClaude), true),
		mk("fine", reply, LiveTmux, AgentClaude),
		mk("stopped", limit+lost, Dead, AgentClaude),
		mk("codex", lost, LiveTmux, AgentCodex),
	}
	got := st.needs(all, true)
	if len(got) != 4 || got[3].key() != "pushed out of the tail reconnect" || got[0].key() != "both reconnect" || got[1].key() != "limit resume" || !got[1].paused || got[2].key() != "paused resume" || !got[2].paused {
		t.Fatalf("got %v", got)
	}
	got = st.needs(all, false)
	if len(got) != 3 || got[0].key() != "both resume" {
		t.Fatalf("on an account the app does not use: got %v, want the resumes only", got)
	}
}

func TestAccountReady(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("CLAUDE_HOME", home)
	write := func(name, s string) {
		if err := os.WriteFile(filepath.Join(home, name), []byte(s), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write(".credentials.json", `{"claudeAiOauth":{"accountUuid":"a","organizationUuid":"o"}}`)
	for conf, want := range map[string]bool{
		`{}`: false,
		`{"oauthAccount":{"accountUuid":"a","organizationUuid":"o"}}`:   true,
		`{"oauthAccount":{"accountUuid":"a","organizationUuid":"old"}}`: false,
	} {
		write(".claude.json", conf)
		if accountReady() != want {
			t.Errorf("%s: want %v", conf, want)
		}
	}
}

func TestOnPhone(t *testing.T) {
	if !(accountConfig{}).onPhone("clauth:work") {
		t.Error("without a phone account every account counts")
	}
	c := accountConfig{Phone: "private"}
	if !c.onPhone("clauth:private") || c.onPhone("clauth:work") {
		t.Error("phone account not told apart")
	}
}
