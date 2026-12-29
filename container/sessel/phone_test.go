package main

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestPhonePlan(t *testing.T) {
	list := []phoneSession{
		{ID: "cse_a", Title: "Chat on f50973c65bd7", Status: "active", Connection: "connected", Kind: "bridge", Tags: []string{"machine-id:tower"}},
		{ID: "cse_b", Title: "ops", Status: "active", Connection: "connected", Kind: "bridge"},
		{ID: "cse_old", Title: "LIBRETTO", Status: "active", Connection: "disconnected", Kind: "bridge"},
		{ID: "cse_spawned", Title: "zeit", Status: "active", Connection: "disconnected", Kind: "bridge", Tags: []string{"machine-id:tower"}},
		{ID: "cse_laptop", Title: "2FA", Status: "active", Connection: "disconnected", Kind: "bridge", Tags: []string{"machine-id:laptop"}},
		{ID: "cse_cloud", Title: "Libretto B2B proposal", Status: "active", Connection: "disconnected", Kind: "anthropic_cloud"},
		{ID: "cse_done", Title: "old", Status: "archived", Connection: "disconnected", Kind: "bridge", Tags: []string{"machine-id:tower"}},
		{ID: "cse_back", Title: "trips", Status: "active", Connection: "disconnected", Kind: "bridge", Tags: []string{"machine-id:tower"}},
		{ID: "cse_empty", Title: "php-via", Status: "active", Connection: "connected", Kind: "bridge"},
	}
	sessions := []*Session{
		{Title: "LIBRETTO", TitleSource: "name", Connected: true, Bridges: []string{"session_a", "session_old"}},
		{Title: "ops", TitleSource: "name", Connected: true, Bridges: []string{"session_b"}},
		{Title: "(empty session)", TitleSource: "none", Connected: true, Bridges: []string{"session_empty"}},
	}
	titles, left := phonePlan(list, sessions, map[string]bool{"a": true, "b": true, "back": true, "empty": true})
	if len(titles) != 1 || titles["cse_a"] != "LIBRETTO" {
		t.Errorf("titles %v", titles)
	}
	if len(left) != 2 || left[0].ID != "cse_old" || left[1].ID != "cse_spawned" {
		t.Errorf("left behind %v", left)
	}
}

func TestPhoneArchivesAfterGrace(t *testing.T) {
	var ps phoneSync
	now := time.Now()
	a, b := phoneSession{ID: "cse_a"}, phoneSession{ID: "cse_b"}
	if got := ps.due([]phoneSession{a, b}, now); len(got) != 0 {
		t.Fatalf("archived at first sight: %v", got)
	}
	ps.due([]phoneSession{a}, now.Add(10*time.Minute)) // b came back
	if got := ps.due([]phoneSession{a, b}, now.Add(phoneGrace)); len(got) != 1 || got[0].ID != "cse_a" {
		t.Fatalf("got %v, want only the one cut off all along", got)
	}
}

func TestPhoneStopsWhenRefused(t *testing.T) {
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		w.WriteHeader(http.StatusForbidden)
	}))
	defer srv.Close()
	defer func(old string) { phoneAPI = old }(phoneAPI)
	phoneAPI = srv.URL
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("CLAUDE_HOME", home)
	t.Setenv("CLAUTH_HOME", home)
	dir := filepath.Join(home, "profiles", "work")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "credentials.json"), []byte(`{"claudeAiOauth":{"accessToken":"x","expiresAt":99999999999999}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	var ps phoneSync
	now := time.Now()
	ps.round(now)
	ps.round(now.Add(2 * phoneEvery))
	if calls != 1 {
		t.Fatalf("asked %d times, want it to stop after the refusal", calls)
	}
}
