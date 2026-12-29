package main

// The Claude app lists every Remote Control connection an account ever had.
// Its titles come from the conversation, and a connection cut by an account
// switch or a restart stays behind as offline. sessel watch gives the live
// ones the title sessel shows and archives the ones left behind. The API is
// the one Claude Code itself uses, and is not documented.

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

const (
	phoneEvery = 30 * time.Minute
	// phoneGrace: a restart or an upgrade cuts a session off for a while, and
	// it comes back on the same connection.
	phoneGrace = 30 * time.Minute
)

var phoneAPI = "https://api.anthropic.com"

type phoneSession struct {
	ID         string   `json:"id"`
	Title      string   `json:"title"`
	Status     string   `json:"status"`            // active or archived
	Connection string   `json:"connection_status"` // connected or disconnected
	Kind       string   `json:"environment_kind"`  // bridge for Remote Control
	Tags       []string `json:"tags"`
}

type phoneToken struct {
	Access  string `json:"accessToken"`
	Org     string `json:"organizationUuid"`
	Expires int64  `json:"expiresAt"` // ms
}

// phoneSync is what the watch remembers between rounds.
type phoneSync struct {
	last     time.Time
	cutSince map[string]time.Time // connection -> first seen left behind
	errs     map[string]string    // account -> last error, logged once
	refused  map[string]bool      // accounts that do not allow this machine to change the list
}

var errRefused = errors.New("the account does not allow this machine to change its session list, left alone from now on")

func bridgeKey(id string) string {
	_, k, _ := strings.Cut(id, "_")
	return k
}

// phoneTokens reads the logins of all clauth profiles, else the signed-in one.
// It never refreshes a token: that is clauth's and Claude Code's job.
func phoneTokens() map[string]phoneToken {
	files, _ := filepath.Glob(filepath.Join(clauthHome(), "profiles", "*", "credentials.json"))
	if len(files) == 0 {
		files = []string{filepath.Join(claudeHome(), ".credentials.json")}
	}
	out := map[string]phoneToken{}
	for _, f := range files {
		var c struct {
			OAuth phoneToken `json:"claudeAiOauth"`
		}
		b, err := os.ReadFile(f)
		if err == nil && json.Unmarshal(b, &c) == nil && c.OAuth.Access != "" {
			out[filepath.Base(filepath.Dir(f))] = c.OAuth
		}
	}
	return out
}

func (t phoneToken) call(method, path string, body, out any) error {
	var r io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return err
		}
		r = bytes.NewReader(b)
	}
	req, err := http.NewRequest(method, phoneAPI+path, r)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+t.Access)
	req.Header.Set("anthropic-version", "2023-06-01")
	req.Header.Set("anthropic-beta", "ccr-byoc-2025-07-29")
	req.Header.Set("x-organization-uuid", t.Org)
	req.Header.Set("Content-Type", "application/json")
	resp, err := (&http.Client{Timeout: 20 * time.Second}).Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusForbidden {
		return errRefused
	}
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("%s session list: %s", method, resp.Status)
	}
	if out == nil {
		return nil
	}
	return json.NewDecoder(resp.Body).Decode(out)
}

func (t phoneToken) sessions() ([]phoneSession, error) {
	var all []phoneSession
	cursor := ""
	for range 20 {
		var page struct {
			Data []phoneSession `json:"data"`
			Next string         `json:"next_cursor"`
		}
		if err := t.call("GET", "/v1/code/sessions?limit=100"+cursor, nil, &page); err != nil {
			return nil, err
		}
		all = append(all, page.Data...)
		if page.Next == "" {
			return all, nil
		}
		cursor = "&cursor=" + url.QueryEscape(page.Next)
	}
	return all, nil
}

// phonePlan compares an account's list with the sessions here: titles to set
// by connection id, and the connections this machine left behind. Those of
// other machines and cloud sessions are left alone.
func phonePlan(list []phoneSession, sessions []*Session, live map[string]bool) (titles map[string]string, left []phoneSession) {
	want, mine, machines := map[string]string{}, map[string]bool{}, map[string]bool{}
	for _, s := range sessions {
		if s.AgentName() != AgentClaude {
			continue
		}
		for _, b := range s.Bridges {
			mine[bridgeKey(b)] = true
		}
		if s.Connected && slices.Contains([]string{"custom", "name", "ai"}, s.TitleSource) {
			want[bridgeKey(s.Bridge())] = s.Title
		}
	}
	for _, p := range list {
		if live[bridgeKey(p.ID)] {
			for _, t := range p.Tags {
				if strings.HasPrefix(t, "machine-id:") {
					machines[t] = true
				}
			}
		}
	}
	titles = map[string]string{}
	for _, p := range list {
		k := bridgeKey(p.ID)
		here := mine[k] || slices.ContainsFunc(p.Tags, func(t string) bool { return machines[t] })
		switch {
		case p.Kind != "bridge" || p.Status != "active":
		case live[k]:
			if t := want[k]; t != "" && t != p.Title {
				titles[p.ID] = t
			}
		case here && p.Connection == "disconnected":
			left = append(left, p)
		}
	}
	return titles, left
}

// due returns the connections left behind for phoneGrace, and forgets the
// ones that came back.
func (ps *phoneSync) due(left []phoneSession, now time.Time) []phoneSession {
	since := map[string]time.Time{}
	var out []phoneSession
	for _, p := range left {
		first, ok := ps.cutSince[p.ID]
		if !ok {
			first = now
		}
		since[p.ID] = first
		if now.Sub(first) >= phoneGrace {
			out = append(out, p)
		}
	}
	ps.cutSince = since
	return out
}

func (ps *phoneSync) round(now time.Time) {
	if now.Sub(ps.last) < phoneEvery {
		return
	}
	ps.last = now
	if ps.errs == nil {
		ps.errs, ps.refused = map[string]string{}, map[string]bool{}
	}
	// The registry is read after the lists, so a session that connects in
	// between is not taken for one left behind.
	type account struct {
		token phoneToken
		list  []phoneSession
	}
	accounts := map[string]account{}
	fail := func(name string, err error) {
		if errors.Is(err, errRefused) {
			ps.refused[name] = true
		}
		if err != nil && ps.errs[name] != err.Error() {
			logf("phone: %s: %v", name, err)
		}
		if err != nil {
			ps.errs[name] = err.Error()
		} else {
			delete(ps.errs, name)
		}
	}
	for name, t := range phoneTokens() {
		if ps.refused[name] || t.Expires < now.Add(time.Minute).UnixMilli() {
			continue
		}
		list, err := t.sessions()
		fail(name, err)
		if err == nil {
			accounts[name] = account{t, list}
		}
	}
	live := map[string]bool{}
	for _, r := range liveRegistry() {
		if r.BridgeSessionID != "" {
			live[bridgeKey(r.BridgeSessionID)] = true
		}
	}
	sessions := mustLoad().Sessions
	var left []phoneSession
	owner := map[string]string{}
	for name, a := range accounts {
		titles, l := phonePlan(a.list, sessions, live)
		for id, title := range titles {
			if err := a.token.call("PUT", "/v1/code/sessions/"+id, map[string]string{"title": title}, nil); err != nil {
				fail(name, err)
				break
			}
			logf("phone: %s: title %q", name, title)
		}
		for _, p := range l {
			owner[p.ID] = name
		}
		left = append(left, l...)
	}
	for _, p := range ps.due(left, now) {
		name := owner[p.ID]
		if ps.refused[name] {
			continue
		}
		if err := accounts[name].token.call("POST", "/v1/code/sessions/"+p.ID+"/archive", struct{}{}, nil); err != nil {
			fail(name, err)
			continue
		}
		logf("phone: %s: archived %q, not connected any more", name, p.Title)
	}
}
