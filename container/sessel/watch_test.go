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
