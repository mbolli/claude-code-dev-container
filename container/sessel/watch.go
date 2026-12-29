package main

// sessel watch: every 30 seconds it delivers what waits in the inbox queues
// and the due reminders, follows a switch of the Claude account (account.go),
// keeps the Claude app's session list in order (phone.go),
// and runs each source in ~/.config/sessel/watch.json that is due. A source
// turns what it finds into a message for its inbox: "grafana" the newly
// firing alert rules, "command" whatever a command prints.

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

type source struct {
	Name  string `json:"name"`
	Kind  string `json:"kind"` // grafana or command
	Inbox string `json:"inbox"`
	Dir   string `json:"dir"`          // where the inbox starts its session
	Every string `json:"every"`        // how often it runs, default 2m
	At    string `json:"at,omitempty"` // instead of every: once a day at HH:MM, Europe/Zurich
	Note  string `json:"note"`         // appended to every message, e.g. what the session may do

	URL       string `json:"url,omitempty"`       // grafana
	TokenFile string `json:"tokenFile,omitempty"` // grafana: a Viewer service-account token
	Repeat    string `json:"repeat,omitempty"`    // grafana: report a firing rule again after this, default 6h

	Command string `json:"command,omitempty"` // command: sh -c, run in Dir; its stdout is the message
	Timeout string `json:"timeout,omitempty"` // command: how long it may run, default 5m
	// command: each output line is {"inbox", "dir", "message"}, one message per
	// inbox, so one source can feed several sessions.
	Routed bool `json:"routed,omitempty"`
}

type sourceState struct {
	LastRun time.Time            `json:"lastRun"`
	Sent    map[string]time.Time `json:"sent,omitempty"` // grafana: alertname -> last report
}

func configDir() string {
	dir, err := os.UserConfigDir()
	if err != nil {
		return ""
	}
	return filepath.Join(dir, "sessel")
}

func loadSources(path string) ([]source, error) {
	b, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var cfg struct{ Sources []source }
	if err := json.Unmarshal(b, &cfg); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	for i, s := range cfg.Sources {
		switch {
		case s.Name == "" || s.Inbox == "" || s.Dir == "":
			return nil, fmt.Errorf("%s: source %d needs name, inbox and dir", path, i+1)
		case s.Kind == "grafana" && (s.URL == "" || s.TokenFile == ""):
			return nil, fmt.Errorf("%s: grafana source %s needs url and tokenFile", path, s.Name)
		case s.Kind == "command" && s.Command == "":
			return nil, fmt.Errorf("%s: command source %s needs a command", path, s.Name)
		case s.Kind != "grafana" && s.Kind != "command":
			return nil, fmt.Errorf("%s: source %s: kind %q (use grafana or command)", path, s.Name, s.Kind)
		}
		if _, err := time.Parse("15:04", s.At); s.At != "" && err != nil {
			return nil, fmt.Errorf("%s: source %s: at %q: use HH:MM", path, s.Name, s.At)
		}
		for _, d := range []string{s.Every, s.Repeat, s.Timeout} {
			if _, err := time.ParseDuration(d); d != "" && err != nil {
				return nil, fmt.Errorf("%s: source %s: %w", path, s.Name, err)
			}
		}
	}
	return cfg.Sources, nil
}

type accountConfig struct {
	Report string `json:"report"` // the inbox that hears about an account switch, "" for none
	// Phone is the clauth profile the Claude app is signed in to. On another
	// account nothing goes on Remote Control: the app would not show it, and a
	// session that was on another account comes back without its history.
	Phone string `json:"phone"`
}

func loadAccountConfig(path string) accountConfig {
	var cfg accountConfig
	if b, err := os.ReadFile(path); err == nil {
		json.Unmarshal(b, &cfg)
	}
	return cfg
}

func (c accountConfig) onPhone(account string) bool {
	return c.Phone == "" || account == "clauth:"+c.Phone
}

// due says whether a source should run now: daily at src.At, else every src.Every.
func due(src source, last, now time.Time) bool {
	if src.At == "" {
		return now.Sub(last) >= duration(src.Every, 2*time.Minute)
	}
	at, err := time.ParseInLocation("15:04", src.At, zurich())
	if err != nil {
		return false
	}
	now = now.In(zurich())
	today := time.Date(now.Year(), now.Month(), now.Day(), at.Hour(), at.Minute(), 0, 0, zurich())
	return !now.Before(today) && last.Before(today)
}

func duration(s string, def time.Duration) time.Duration {
	if d, err := time.ParseDuration(s); err == nil && d > 0 {
		return d
	}
	return def
}

func expandHome(p string) string {
	if rest, ok := strings.CutPrefix(p, "~/"); ok {
		return filepath.Join(os.Getenv("HOME"), rest)
	}
	return p
}

func loadWatchState(path string) map[string]*sourceState {
	st := map[string]*sourceState{}
	if b, err := os.ReadFile(path); err == nil {
		json.Unmarshal(b, &st)
	}
	return st
}

func saveWatchState(path string, st map[string]*sourceState) error {
	b, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		return err
	}
	if err := os.WriteFile(path+".tmp", b, 0o600); err != nil {
		return err
	}
	return os.Rename(path+".tmp", path)
}

func cmdWatch(args []string) error {
	fl := flag.NewFlagSet("watch", flag.ExitOnError)
	once := fl.Bool("once", false, "run every source once now, then exit")
	dry := fl.Bool("n", false, "with -once: print the messages, deliver nothing, remember nothing")
	cfgPath := fl.String("config", filepath.Join(configDir(), "watch.json"), "the sources")
	fl.Parse(args)
	statePath := filepath.Join(configDir(), "watch-state.json")
	var phone phoneSync
	for {
		sources, err := loadSources(*cfgPath)
		if err != nil {
			logf("%v", err)
		}
		startsLeft = 2
		if !*dry {
			if unlock, err := lockState(); err != nil {
				logf("%v", err)
			} else {
				drainAll()
				deliverReminders(time.Now())
				if err := accountRound(time.Now(), loadAccountConfig(*cfgPath)); err != nil {
					logf("account: %v", err)
				}
				unlock()
			}
		}
		if !*dry {
			phone.round(time.Now())
		}
		st := loadWatchState(statePath)
		for _, src := range sources {
			ss := st[src.Name]
			if ss == nil {
				ss = &sourceState{}
				st[src.Name] = ss
			}
			if !*once && !due(src, ss.LastRun, time.Now()) {
				continue
			}
			if err := runSource(src, ss, *dry); err != nil {
				logf("%s: %v", src.Name, err)
			}
		}
		if !*dry {
			if err := saveWatchState(statePath, st); err != nil {
				logf("%v", err)
			}
		}
		if *once {
			return nil
		}
		time.Sleep(30 * time.Second)
	}
}

func drainAll() {
	store := mustLoad()
	for _, in := range allInboxes() {
		if in.UUID == "" && in.session(store) != nil { // learnt once the session shows up
			if err := in.save(); err != nil {
				logf("inbox %s: %v", in.Name, err)
			}
		}
		ok, err := in.drain()
		if err != nil {
			logf("inbox %s: %v", in.Name, err)
		}
		if ok {
			logf("inbox %s: delivered a queued message", in.Name)
			if err := in.save(); err != nil {
				logf("inbox %s: %v", in.Name, err)
			}
		}
	}
}

// runSource asks the source and delivers what it has. LastRun moves only
// when the source answered, so a failed run is retried on the next tick.
func runSource(src source, ss *sourceState, dry bool) error {
	now := time.Now()
	var msg string
	var reported []string
	switch src.Kind {
	case "grafana":
		token, err := os.ReadFile(expandHome(src.TokenFile))
		if err != nil {
			return err
		}
		alerts, err := grafanaAlerts(src.URL, strings.TrimSpace(string(token)))
		if err != nil {
			return err
		}
		groups := newAlerts(alerts, ss.Sent, now, duration(src.Repeat, 6*time.Hour))
		if len(groups) > 0 {
			msg = alertMessage(src.URL, groups, zurich())
		}
		for n := range groups {
			reported = append(reported, n)
		}
	case "command":
		ctx, cancel := context.WithTimeout(context.Background(), duration(src.Timeout, 5*time.Minute))
		defer cancel()
		c := exec.CommandContext(ctx, "sh", "-c", src.Command)
		c.Dir = expandHome(src.Dir)
		c.Stderr = os.Stderr
		out, err := c.Output()
		if err != nil {
			return fmt.Errorf("%s: %w", src.Command, err)
		}
		if src.Routed {
			return deliverRouted(src, out, dry, &ss.LastRun, now)
		}
		msg = strings.TrimSpace(string(out))
	}
	if !dry {
		ss.LastRun = now
	}
	if msg == "" {
		return nil
	}
	if src.Note != "" {
		msg += "\n\n" + strings.TrimSpace(src.Note)
	}
	if dry {
		fmt.Printf("--- %s -> inbox %s\n%s\n", src.Name, src.Inbox, msg)
		return nil
	}
	unlock, err := lockState()
	if err != nil {
		return err
	}
	defer unlock()
	in, err := loadInbox(src.Inbox, expandHome(src.Dir))
	if err != nil {
		return err
	}
	how, err := in.deliver(msg)
	if err != nil {
		return err
	}
	if ss.Sent == nil {
		ss.Sent = map[string]time.Time{}
	}
	for _, n := range reported {
		ss.Sent[n] = now
	}
	for n, t := range ss.Sent {
		if now.Sub(t) > 7*24*time.Hour {
			delete(ss.Sent, n)
		}
	}
	logf("%s -> inbox %s: %s", src.Name, src.Inbox, how)
	return in.save()
}

type routedMsg struct {
	Inbox   string `json:"inbox"`
	Dir     string `json:"dir"`
	Message string `json:"message"`
}

// deliverRouted hands each line of a routed command's output to its inbox.
// A line that does not parse is an error, and nothing is delivered then.
func deliverRouted(src source, out []byte, dry bool, lastRun *time.Time, now time.Time) error {
	msgs, err := parseRouted(out)
	if err != nil {
		return err
	}
	if !dry {
		*lastRun = now
	}
	if len(msgs) == 0 {
		return nil
	}
	if !dry {
		unlock, err := lockState()
		if err != nil {
			return err
		}
		defer unlock()
	}
	for _, m := range msgs {
		text := strings.TrimSpace(m.Message)
		if src.Note != "" {
			text += "\n\n" + strings.TrimSpace(src.Note)
		}
		if dry {
			fmt.Printf("--- %s -> inbox %s (%s)\n%s\n", src.Name, m.Inbox, m.Dir, text)
			continue
		}
		in, err := loadInbox(m.Inbox, expandHome(m.Dir))
		if err != nil {
			logf("%s: %v", src.Name, err)
			continue
		}
		how, err := in.deliver(text)
		if err != nil {
			logf("%s -> inbox %s: %v", src.Name, m.Inbox, err)
			continue
		}
		logf("%s -> inbox %s: %s", src.Name, m.Inbox, how)
		if err := in.save(); err != nil {
			logf("%s: %v", src.Name, err)
		}
	}
	return nil
}

func parseRouted(out []byte) ([]routedMsg, error) {
	var msgs []routedMsg
	for i, line := range strings.Split(string(out), "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		var m routedMsg
		if err := json.Unmarshal([]byte(line), &m); err != nil || m.Inbox == "" || strings.TrimSpace(m.Message) == "" {
			return nil, fmt.Errorf("routed output line %d is not {\"inbox\", \"dir\", \"message\"}: %.80s", i+1, line)
		}
		msgs = append(msgs, m)
	}
	return msgs, nil
}

func zurich() *time.Location {
	if loc, err := time.LoadLocation("Europe/Zurich"); err == nil {
		return loc
	}
	return time.Local
}

func logf(format string, a ...any) {
	fmt.Printf("%s %s\n", time.Now().Format(time.RFC3339), fmt.Sprintf(format, a...))
}

type alert struct {
	Labels      map[string]string `json:"labels"`
	Annotations map[string]string `json:"annotations"`
	StartsAt    time.Time         `json:"startsAt"`
}

func grafanaAlerts(baseURL, token string) ([]alert, error) {
	req, err := http.NewRequest("GET", strings.TrimRight(baseURL, "/")+
		"/api/alertmanager/grafana/api/v2/alerts?active=true&silenced=false&inhibited=false", nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := (&http.Client{Timeout: 30 * time.Second}).Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 300))
		return nil, fmt.Errorf("grafana: %s: %s", resp.Status, oneLine(string(b), 120))
	}
	var alerts []alert
	return alerts, json.NewDecoder(resp.Body).Decode(&alerts)
}

// newAlerts groups the firing alerts by rule and keeps the rules not
// reported within repeat.
func newAlerts(alerts []alert, sent map[string]time.Time, now time.Time, repeat time.Duration) map[string][]alert {
	groups := map[string][]alert{}
	for _, a := range alerts {
		name := a.Labels["alertname"]
		if name == "" {
			continue
		}
		if last, ok := sent[name]; ok && now.Sub(last) < repeat {
			continue
		}
		groups[name] = append(groups[name], a)
	}
	return groups
}

func alertMessage(url string, groups map[string][]alert, loc *time.Location) string {
	names := make([]string, 0, len(groups))
	for n := range groups {
		names = append(names, n)
	}
	sort.Strings(names)
	var b strings.Builder
	fmt.Fprintf(&b, "Grafana alert (%s):\n", strings.TrimPrefix(strings.TrimPrefix(url, "https://"), "http://"))
	for _, n := range names {
		g := groups[n]
		since := g[0].StartsAt
		for _, a := range g {
			if a.StartsAt.Before(since) {
				since = a.StartsAt
			}
		}
		fmt.Fprintf(&b, "\n- %s, firing since %s", n, since.In(loc).Format("2006-01-02 15:04"))
		if len(g) > 1 {
			fmt.Fprintf(&b, ", %d instances", len(g))
		}
		b.WriteString("\n")
		for i, a := range g {
			if i == 5 {
				fmt.Fprintf(&b, "  and %d more\n", len(g)-5)
				break
			}
			fmt.Fprintf(&b, "  %s\n", labelLine(a.Labels))
			for _, k := range []string{"summary", "description", "__value_string__"} {
				if v := strings.TrimSpace(a.Annotations[k]); v != "" {
					fmt.Fprintf(&b, "  %s: %s\n", k, oneLine(v, 300))
				}
			}
		}
	}
	return strings.TrimRight(b.String(), "\n")
}

func labelLine(labels map[string]string) string {
	keys := make([]string, 0, len(labels))
	for k := range labels {
		if k != "alertname" && k != "grafana_folder" && !strings.HasPrefix(k, "__") {
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)
	parts := make([]string, len(keys))
	for i, k := range keys {
		parts[i] = k + "=" + labels[k]
	}
	return strings.Join(parts, " ")
}
