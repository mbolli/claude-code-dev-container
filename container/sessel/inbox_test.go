package main

import "testing"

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
		{"moved to a spawner, no pane", inboxView{Found: true, Name: "ops"}, stepQueue},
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
