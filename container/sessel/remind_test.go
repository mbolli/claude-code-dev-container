package main

import (
	"strings"
	"testing"
	"time"
)

func TestParseWhen(t *testing.T) {
	loc := zurich()
	now := time.Date(2026, 12, 17, 12, 0, 0, 0, loc)
	cases := map[string]time.Time{
		"2027-01-20":       time.Date(2027, 1, 20, 9, 0, 0, 0, loc),
		"2027-01-20 14:30": time.Date(2027, 1, 20, 14, 30, 0, 0, loc),
		"in 3d":            now.Add(72 * time.Hour),
		"in 90m":           now.Add(90 * time.Minute),
		"in 2w":            now.Add(14 * 24 * time.Hour),
	}
	for in, want := range cases {
		if got, err := parseWhen(in, now, loc); err != nil || !got.Equal(want) {
			t.Errorf("%q: got %v %v, want %v", in, got, err, want)
		}
	}
	for _, bad := range []string{"tomorrow", "20.01.2027", "in 3 years"} {
		if _, err := parseWhen(bad, now, loc); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
}

func TestNext(t *testing.T) {
	loc := zurich()
	due := time.Date(2026, 3, 31, 9, 0, 0, 0, loc)
	now := time.Date(2026, 12, 17, 12, 0, 0, 0, loc)
	// a quarterly reminder delivered late skips to the first date after now
	if got, ok := next(due, "quarter", now); !ok || !got.Equal(time.Date(2026, 12, 31, 9, 0, 0, 0, loc)) {
		t.Errorf("quarter: got %v %v", got, ok)
	}
	if got, ok := next(due, "month", time.Date(2026, 4, 1, 0, 0, 0, 0, loc)); !ok || !got.Equal(time.Date(2026, 4, 30, 9, 0, 0, 0, loc)) {
		t.Errorf("month after 31 March: got %v, want 30 April", got)
	}
	if got, ok := next(due, "year", now); !ok || got.Year() != 2027 {
		t.Errorf("year: got %v %v", got, ok)
	}
	if _, ok := next(due, "", now); ok {
		t.Error("a one-off reminder repeats")
	}
}

func TestReminderMessage(t *testing.T) {
	r := &reminder{Text: "Lohnmeldung AHV, due 30.01.", Created: time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC),
		From: "u1", Session: "u1"}
	if got := r.message(time.UTC); !strings.HasPrefix(got, "Reminder you set on 17.12.2026:") {
		t.Errorf("own reminder: %q", got)
	}
	r.Session, r.FromAs, r.Every = "u2", "ZWEIUNDEINS BOOKINGS", "year"
	if got := r.message(time.UTC); !strings.Contains(got, `by the session "ZWEIUNDEINS BOOKINGS", every year:`) {
		t.Errorf("someone else's: %q", got)
	}
}
