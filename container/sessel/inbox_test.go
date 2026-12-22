package main

import (
	"testing"
	"time"
)

// The cases a night brings: sessel upgrade resumes the session under another
// tmux name, a container restart leaves it stopped or rebind's shell behind,
// and Claude gives it an automatic title in place of the inbox's name.
func TestPlanAfterANight(t *testing.T) {
	cases := []struct {
		name string
		v    inboxView
		want step
	}{
		{"first message", inboxView{}, stepStart},
		{"started, transcript not there yet", inboxView{TmuxExists: true}, stepQueue},
		{"idle under its name", inboxView{Found: true, InTmux: true, Name: "ops"}, stepType},
		{"upgrade resumed it in tmux host-9226a6be", inboxView{Found: true, InTmux: true, Name: "ops"}, stepType},
		{"auto title replaced the name", inboxView{Found: true, InTmux: true, Name: "Libretto server ops session"}, stepRename},
		{"container restart stopped it", inboxView{Found: true, Dead: true, Name: "ops"}, stepResume},
		{"claude exited, rebind's shell stays", inboxView{Found: true, Dead: true, TmuxExists: true}, stepResumeIn},
		{"working", inboxView{Found: true, InTmux: true, Busy: true, Name: "ops"}, stepQueue},
		{"permission dialog", inboxView{Found: true, InTmux: true, Dialog: true, Name: "ops"}, stepQueue},
		{"under a spawner, idle for an hour", inboxView{Found: true, Outside: true, IdleFor: time.Hour, Name: "ops"}, stepMove},
		{"under a spawner, used 2 minutes ago", inboxView{Found: true, Outside: true, IdleFor: 2 * time.Minute, Name: "ops"}, stepQueue},
		{"under a spawner, working", inboxView{Found: true, Outside: true, Busy: true, Name: "ops"}, stepQueue},
		{"no pane and no process sessel knows", inboxView{Found: true, Name: "ops"}, stepQueue},
		{"your own session, in capitals", inboxView{Found: true, InTmux: true, Name: "OPS"}, stepType},
		{"you are typing in it", inboxView{Found: true, InTmux: true, Draft: true, Name: "ops"}, stepQueue},
	}
	for _, c := range cases {
		if got, how := plan(c.v, "ops", false); got != c.want {
			t.Errorf("%s: got step %d (%s), want %d", c.name, got, how, c.want)
		}
	}
}

func TestPlanPlainSession(t *testing.T) {
	v := inboxView{Found: true, InTmux: true, Name: "an automatic title"}
	if got, how := plan(v, "ZWEIUNDEINS BOOKINGS", true); got != stepType {
		t.Errorf("an ordinary session got step %d (%s), want typed in without a rename", got, how)
	}
	if got, _ := plan(inboxView{}, "x", true); got != stepQueue {
		t.Errorf("a vanished session got step %d, want it kept for later", got)
	}
}

func TestNamedSessionPrefersTheUsersOwn(t *testing.T) {
	mine := &Session{UUID: "mine", Agent: AgentClaude, Title: "nfsen-ng", Cwd: "/develop", State: LiveTmux,
		Stats: Stats{FirstAt: "2026-12-01T10:00:00Z"}}
	started := &Session{UUID: "started", Agent: AgentClaude, LiveName: "nfsen-ng", Cwd: "/develop/nfsen-ng", State: LiveTmux,
		Stats: Stats{FirstAt: "2026-12-18T03:04:00Z"}}
	shouty := &Session{UUID: "shouty", Agent: AgentClaude, Title: "KAFI-ROULETTE", Cwd: "/develop/tower", State: LiveTmux}
	old := &Session{UUID: "old", Agent: AgentClaude, Title: "lith", State: Dead, Stats: Stats{FirstAt: "2026-01-01T00:00:00Z"}}
	live := &Session{UUID: "live", Agent: AgentClaude, Title: "LITH", State: LiveTmux, Stats: Stats{FirstAt: "2026-12-01T00:00:00Z"}}
	all := []*Session{started, mine, shouty, old, live}
	for name, want := range map[string]string{"nfsen-ng": "mine", "kafi-roulette": "shouty", "lith": "live"} {
		if got := namedSession(all, name); got == nil || got.UUID != want {
			t.Errorf("%s: got %v, want %s", name, got, want)
		}
	}
	if namedSession(all, "kanban") != nil {
		t.Error("kanban matched a session of another name")
	}
}

func TestNamedSessionAliases(t *testing.T) {
	z := &Session{UUID: "z", Agent: AgentClaude, Title: "ZWEIUNDEINS", State: Dead}
	b := &Session{UUID: "b", Agent: AgentClaude, Title: "ZWEIUNDEINS BOOKINGS", State: LiveTmux}
	in := &inbox{Name: "2und1.ch", Aliases: []string{"ZWEIUNDEINS"}}
	if got := namedSession([]*Session{b, z}, in.names()...); got == nil || got.UUID != "z" {
		t.Fatalf("got %v, want the ZWEIUNDEINS session and not ZWEIUNDEINS BOOKINGS", got)
	}
}

func TestNamedSessionFindsAStoppedOneByItsRegistryName(t *testing.T) {
	// LIBRETTO's transcript title is its first prompt; only the registry keeps the name.
	l := &Session{UUID: "l", Agent: AgentClaude, Title: "what php commits? whats the state", LastName: "LIBRETTO", State: Dead}
	if got := namedSession([]*Session{l}, "libretto"); got == nil {
		t.Fatal("a stopped session known only by its registry name was not found")
	}
}

func TestResolveShort(t *testing.T) {
	lib := &Session{UUID: "68dbdb3f-ca63-59ad-9db3-f20a7f462604", Agent: AgentClaude, Title: "what php commits?", UserName: "LIBRETTO", LastName: "LIBRETTO", State: Dead}
	a := &Session{UUID: "68dbaaaa-0000-0000-0000-000000000000", Agent: AgentClaude, Title: "other"}
	st := &Store{Sessions: []*Session{lib, a}}
	if s, err := st.resolveShort("68dbdb3f"); err != nil || s != lib {
		t.Errorf("uuid prefix: %v %v", s, err)
	}
	if _, err := st.resolveShort("68db"); err == nil {
		t.Error("an ambiguous prefix picked one")
	}
	if s, err := st.resolveShort("libretto"); err != nil || s != lib {
		t.Errorf("name in other capitals: %v %v", s, err)
	}
	if lib.Name() != "LIBRETTO" || a.Name() != "other" {
		t.Errorf("Name: %q %q", lib.Name(), a.Name())
	}
}
