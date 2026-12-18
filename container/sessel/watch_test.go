package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestNewAlertsSkipsRulesReportedWithinRepeat(t *testing.T) {
	now := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)
	repeat := 6 * time.Hour
	alerts := []alert{
		{Labels: map[string]string{"alertname": "Disk full", "instance": "a"}},
		{Labels: map[string]string{"alertname": "Disk full", "instance": "b"}},
		{Labels: map[string]string{"alertname": "5xx rate"}},
		{Labels: map[string]string{"alertname": "Old news"}},
		{Labels: map[string]string{}},
	}
	sent := map[string]time.Time{
		"5xx rate": now.Add(-repeat - time.Minute),
		"Old news": now.Add(-time.Hour),
	}
	got := newAlerts(alerts, sent, now, repeat)
	if len(got) != 2 || len(got["Disk full"]) != 2 || len(got["5xx rate"]) != 1 {
		t.Fatalf("got %v, want Disk full (2) and 5xx rate (1)", got)
	}
}

func TestAlertMessage(t *testing.T) {
	start := time.Date(2026, 12, 17, 9, 30, 0, 0, time.UTC)
	msg := alertMessage("https://grafana.example.ch", map[string][]alert{
		"External endpoint unreachable": {{
			Labels:      map[string]string{"alertname": "External endpoint unreachable", "instance": "https://example.ch", "grafana_folder": "infra", "__alert_rule_uid__": "x"},
			Annotations: map[string]string{"summary": "probe failed"},
			StartsAt:    start,
		}},
	}, time.UTC)
	for _, want := range []string{
		"Grafana alert (grafana.example.ch):",
		"- External endpoint unreachable, firing since 2026-12-17 09:30",
		"  instance=https://example.ch\n",
		"  summary: probe failed",
	} {
		if !strings.Contains(msg, want) {
			t.Errorf("message lacks %q:\n%s", want, msg)
		}
	}
	if strings.Contains(msg, "__alert_rule_uid__") || strings.Contains(msg, "grafana_folder") {
		t.Errorf("message carries internal labels:\n%s", msg)
	}
}

func TestLoadSources(t *testing.T) {
	p := filepath.Join(t.TempDir(), "watch.json")
	os.WriteFile(p, []byte(`{"sources":[{"name":"a","kind":"command","inbox":"x","dir":"/tmp","command":"true","every":"1h"}]}`), 0o600)
	if src, err := loadSources(p); err != nil || len(src) != 1 || duration(src[0].Every, 0) != time.Hour {
		t.Fatalf("got %v, %v", src, err)
	}
	os.WriteFile(p, []byte(`{"sources":[{"name":"a","kind":"grafana","inbox":"x","dir":"/tmp"}]}`), 0o600)
	if _, err := loadSources(p); err == nil {
		t.Fatal("grafana source without url and token accepted")
	}
	if src, err := loadSources(filepath.Join(t.TempDir(), "none.json")); err != nil || src != nil {
		t.Fatalf("missing config: got %v, %v, want nothing", src, err)
	}
}

func TestDialogShown(t *testing.T) {
	if dialogShown("  ⏵⏵ auto mode on (shift+tab to cycle)") {
		t.Error("idle prompt taken for a dialog")
	}
	if dialogShown("  Do you want me to bump Go to 1.27.5 and rebuild the ten VPS apps?\n❯ \n  ⏵⏵ auto mode on") {
		t.Error("a reply asking a question taken for a dialog")
	}
	if !dialogShown(" Do you want to proceed?\n ❯ 1. Yes\n   2. No\n Esc to cancel") {
		t.Error("permission dialog not recognised")
	}
	if !dialogShown("  Teach auto mode about your environment?\n    Continue\n  ↑/↓ to navigate · space to toggle · esc to cancel") {
		t.Error("auto-mode setup dialog not recognised")
	}
}

func TestDeliverQueuesBehindEarlierMessages(t *testing.T) {
	in := &inbox{Name: "t", Queue: []string{"first"}}
	how, err := in.deliver("second")
	if err != nil || !strings.HasPrefix(how, "queued") || len(in.Queue) != 2 || in.Queue[1] != "second" {
		t.Fatalf("got %q %v %v, want second queued after first", how, err, in.Queue)
	}
}

func TestInboxName(t *testing.T) {
	if _, err := loadInbox("../etc", "/tmp"); err == nil {
		t.Fatal("a path got through as inbox name")
	}
}

func TestDueAt(t *testing.T) {
	loc := zurich()
	src := source{At: "03:00"}
	day := func(d, h, m int) time.Time { return time.Date(2026, 12, d, h, m, 0, 0, loc) }
	cases := []struct {
		last, now time.Time
		want      bool
	}{
		{day(17, 3, 1), day(17, 12, 0), false}, // ran this morning
		{day(16, 3, 1), day(17, 2, 59), false}, // not yet 03:00
		{day(16, 3, 1), day(17, 3, 0), true},
		{day(14, 3, 1), day(17, 9, 0), true}, // tower was down at 03:00: catch up
		{time.Time{}, day(17, 9, 0), true},
	}
	for i, c := range cases {
		if got := due(src, c.last, c.now); got != c.want {
			t.Errorf("case %d: got %v, want %v", i, got, c.want)
		}
	}
}

func TestParseRouted(t *testing.T) {
	out := []byte(`{"inbox":"libretto","dir":"/develop/libretto","message":"Go 1.27.4 -> 1.27.5"}

{"inbox":"ops","dir":"/develop/host","message":"reboot"}
`)
	msgs, err := parseRouted(out)
	if err != nil || len(msgs) != 2 || msgs[0].Inbox != "libretto" || msgs[1].Message != "reboot" {
		t.Fatalf("got %v, %v", msgs, err)
	}
	if _, err := parseRouted([]byte("Security check: 3 new\n")); err == nil {
		t.Fatal("plain text accepted as routed output")
	}
}

func TestInboxNames(t *testing.T) {
	for _, ok := range []string{"ops", "2und1.ch", "nfsen-ng", "unterwegs.2und1.ch"} {
		if !inboxNameOK.MatchString(ok) {
			t.Errorf("%q refused", ok)
		}
	}
	for _, bad := range []string{"../etc", ".hidden", "a/b", ""} {
		if inboxNameOK.MatchString(bad) {
			t.Errorf("%q accepted", bad)
		}
	}
	if got := (&inbox{Name: "2und1.ch"}).tmuxSession(); got != "2und1_ch@inbox" {
		t.Errorf("tmux session %q", got)
	}
}

func TestDraftShown(t *testing.T) {
	idle := "● done\n──────\n❯ \n──────\n  ⏵⏵ auto mode on"
	draft := "● Do you want me to bump Go?\n──────\n❯ yes, bump Go and fix the comparison\n──────\n  ⏵⏵ auto mode on"
	if draftShown(idle) {
		t.Error("an empty prompt taken for a draft")
	}
	if !draftShown(draft) {
		t.Error("unsent text in the prompt not noticed")
	}
	suggestion := "● done\n──────\n\x1b[39m❯\u00a0\x1b[2mfix the FuzzCoreActions failure\x1b[0m\n──────"
	if draftShown(suggestion) {
		t.Error("Claude's dimmed prompt suggestion taken for a draft")
	}
	typed := "● done\n──────\n\x1b[39m❯\u00a0\x1b[39myes, bump Go\x1b[0m\n──────"
	if !draftShown(typed) {
		t.Error("coloured unsent text not noticed")
	}
}
