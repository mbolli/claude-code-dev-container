package main

// Reminders: a session sets one with sessel remind, for itself by default
// (CLAUDE_CODE_SESSION_ID), and sessel watch delivers it when due the way an
// inbox message is delivered. One file per reminder in
// ~/.config/sessel/reminders; an undelivered one stays and is tried again.

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"text/tabwriter"
	"time"
)

type reminder struct {
	ID      string    `json:"id"`
	Due     time.Time `json:"due"`
	Every   string    `json:"every,omitempty"` // day, week, month, quarter or year
	Inbox   string    `json:"inbox,omitempty"` // the target: an inbox,
	Session string    `json:"session,omitempty"`
	Text    string    `json:"text"`
	From    string    `json:"from,omitempty"` // uuid of the session that set it
	FromAs  string    `json:"fromAs,omitempty"`
	Created time.Time `json:"created"`
}

func remindersDir() string { return filepath.Join(configDir(), "reminders") }

// lockState serialises sessel's read-modify-write of its state files across
// processes: sessel watch, and sessel send or remind from any session.
func lockState() (func(), error) {
	if err := os.MkdirAll(configDir(), 0o700); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(filepath.Join(configDir(), ".lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
		f.Close()
		return nil, err
	}
	return func() { syscall.Flock(int(f.Fd()), syscall.LOCK_UN); f.Close() }, nil
}

var relWhen = regexp.MustCompile(`^in (\d+) ?(m|min|h|d|w)$`)

// parseWhen reads 2027-01-20 (09:00), 2027-01-20 14:30, or in 30m / 2h / 3d / 1w.
func parseWhen(s string, now time.Time, loc *time.Location) (time.Time, error) {
	s = strings.TrimSpace(s)
	if m := relWhen.FindStringSubmatch(s); m != nil {
		n, _ := strconv.Atoi(m[1])
		unit := map[string]time.Duration{"m": time.Minute, "min": time.Minute, "h": time.Hour, "d": 24 * time.Hour, "w": 7 * 24 * time.Hour}[m[2]]
		return now.Add(time.Duration(n) * unit), nil
	}
	for _, layout := range []string{"2006-01-02 15:04", "2006-01-02T15:04", "2006-01-02"} {
		if t, err := time.ParseInLocation(layout, s, loc); err == nil {
			if layout == "2006-01-02" {
				t = t.Add(9 * time.Hour)
			}
			return t, nil
		}
	}
	return time.Time{}, fmt.Errorf("when %q: use 2027-01-20, \"2027-01-20 14:30\" or \"in 3d\" (m, h, d, w)", s)
}

// next is the due time after t for a repeating reminder, past now. Months
// count from t and stop at the month's last day, so 31 March stays at the end
// of each quarter.
func next(t time.Time, every string, now time.Time) (time.Time, bool) {
	months := map[string]int{"month": 1, "quarter": 3, "year": 12}
	days := map[string]int{"day": 1, "week": 7}
	switch {
	case days[every] > 0:
		for !t.After(now) {
			t = t.AddDate(0, 0, days[every])
		}
		return t, true
	case months[every] > 0:
		for k := 1; ; k++ {
			if n := addMonths(t, k*months[every]); n.After(now) {
				return n, true
			}
		}
	}
	return t, false
}

func addMonths(t time.Time, n int) time.Time {
	first := time.Date(t.Year(), t.Month()+time.Month(n), 1, t.Hour(), t.Minute(), 0, 0, t.Location())
	last := first.AddDate(0, 1, -1).Day()
	return first.AddDate(0, 0, min(t.Day(), last)-1)
}

func (r *reminder) message(loc *time.Location) string {
	set := r.Created.In(loc).Format("02.01.2006")
	var head string
	switch {
	case r.From != "" && r.From == r.Session:
		head = "Reminder you set on " + set
	case r.FromAs != "":
		head = fmt.Sprintf("Reminder set on %s by the session %q", set, r.FromAs)
	default:
		head = "Reminder set on " + set
	}
	if r.Every != "" {
		head += ", every " + r.Every
	}
	return head + ":\n\n" + r.Text
}

func (r *reminder) save() error {
	if err := os.MkdirAll(remindersDir(), 0o700); err != nil {
		return err
	}
	b, err := json.MarshalIndent(r, "", "  ")
	if err != nil {
		return err
	}
	p := filepath.Join(remindersDir(), r.ID+".json")
	if err := os.WriteFile(p+".tmp", b, 0o600); err != nil {
		return err
	}
	return os.Rename(p+".tmp", p)
}

func loadReminders() []*reminder {
	files, _ := filepath.Glob(filepath.Join(remindersDir(), "*.json"))
	var out []*reminder
	for _, f := range files {
		b, err := os.ReadFile(f)
		if err != nil {
			continue
		}
		r := &reminder{}
		if json.Unmarshal(b, r) == nil && r.ID != "" {
			out = append(out, r)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Due.Before(out[j].Due) })
	return out
}

func newID() string {
	b := make([]byte, 4)
	rand.Read(b)
	return hex.EncodeToString(b)
}

func cmdRemind(args []string) error {
	fl := flag.NewFlagSet("remind", flag.ExitOnError)
	to := fl.String("to", "", "an inbox or a session id (default: the session running this)")
	every := fl.String("every", "", "repeat: day, week, month, quarter or year")
	rm := fl.String("rm", "", "remove the reminder with this id")
	fl.Parse(args)
	if *rm != "" {
		unlock, err := lockState()
		if err != nil {
			return err
		}
		defer unlock()
		if !regexp.MustCompile(`^[0-9a-f]+$`).MatchString(*rm) {
			return fmt.Errorf("no reminder %q", *rm)
		}
		if err := os.Remove(filepath.Join(remindersDir(), *rm+".json")); err != nil {
			return fmt.Errorf("no reminder %q", *rm)
		}
		fmt.Println("removed", *rm)
		return nil
	}
	if fl.NArg() != 2 {
		return fmt.Errorf("usage: sessel remind [-to inbox|session] [-every day|week|month|quarter|year] <when> <text|->")
	}
	if _, ok := next(time.Now(), *every, time.Now()); *every != "" && !ok {
		return fmt.Errorf("-every %q: use day, week, month, quarter or year", *every)
	}
	now := time.Now()
	due, err := parseWhen(fl.Arg(0), now, zurich())
	if err != nil {
		return err
	}
	text := fl.Arg(1)
	if text == "-" {
		b, err := io.ReadAll(os.Stdin)
		if err != nil {
			return err
		}
		text = string(b)
	}
	if text = strings.TrimSpace(text); text == "" {
		return fmt.Errorf("nothing to remind of")
	}
	r := &reminder{ID: newID(), Due: due, Every: *every, Text: text, Created: now,
		From: os.Getenv("CLAUDE_CODE_SESSION_ID")}
	store := mustLoad()
	if r.From != "" {
		if s := store.Get(r.From); s != nil {
			r.FromAs = s.Title
		}
	}
	switch {
	case *to != "" && inboxExists(*to):
		r.Inbox = *to
	case *to != "":
		s, err := store.Resolve(*to)
		if err != nil {
			return fmt.Errorf("-to %s: no inbox or session of that id", *to)
		}
		r.Session = s.UUID
	case r.From != "":
		r.Session = r.From
	default:
		return fmt.Errorf("not inside a Claude session: say where it goes with -to")
	}
	if err := r.save(); err != nil {
		return err
	}
	fmt.Printf("reminder %s for %s, %s\n", r.ID, due.In(zurich()).Format("Mon 02.01.2006 15:04"), targetLabel(r, store))
	return nil
}

func inboxExists(name string) bool {
	if !inboxNameOK.MatchString(name) {
		return false
	}
	_, err := os.Stat(filepath.Join(inboxDir(), name+".json"))
	return err == nil
}

func targetLabel(r *reminder, store *Store) string {
	if r.Inbox != "" {
		return "inbox " + r.Inbox
	}
	if r.Session == r.From {
		return "this session"
	}
	if s := store.Get(r.Session); s != nil {
		return fmt.Sprintf("session %q", s.Title)
	}
	return "session " + r.Session[:8]
}

func cmdReminders(args []string) error {
	if len(args) > 0 {
		return fmt.Errorf("usage: sessel reminders")
	}
	store := mustLoad()
	w := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
	fmt.Fprintln(w, "ID\tDUE\tEVERY\tTO\tTEXT")
	for _, r := range loadReminders() {
		to := "inbox " + r.Inbox
		if r.Inbox == "" {
			to = "-"
			if s := store.Get(r.Session); s != nil {
				to = oneLine(s.Title, 30)
			}
		}
		fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\n", r.ID, r.Due.In(zurich()).Format("02.01.2006 15:04"),
			orDash(r.Every), to, oneLine(r.Text, 60))
	}
	return w.Flush()
}

// deliverReminders hands every due reminder to its target. Delivered ones go,
// or move to their next date; one the target cannot take yet stays due.
func deliverReminders(now time.Time) {
	for _, r := range loadReminders() {
		if r.Due.After(now) {
			continue
		}
		var how string
		var ok bool
		var err error
		msg := r.message(zurich())
		if r.Inbox != "" {
			in, lerr := loadInbox(r.Inbox, "")
			if lerr != nil {
				logf("reminder %s: %v", r.ID, lerr)
				continue
			}
			how, err = in.deliver(msg) // an inbox queues it itself
			ok = err == nil
			if ok {
				err = in.save()
			}
		} else {
			s := mustLoad().Get(r.Session)
			if s == nil {
				logf("reminder %s: session %s is gone; kept", r.ID, r.Session)
				continue
			}
			how, ok, err = sessionTarget(s).try(msg)
		}
		if err != nil {
			logf("reminder %s: %v", r.ID, err)
			continue
		}
		if !ok {
			continue // tried again next round
		}
		logf("reminder %s: %s", r.ID, how)
		if t, repeats := next(r.Due, r.Every, now); repeats {
			r.Due = t
			if err := r.save(); err != nil {
				logf("reminder %s: %v", r.ID, err)
			}
			continue
		}
		os.Remove(filepath.Join(remindersDir(), r.ID+".json"))
	}
}
