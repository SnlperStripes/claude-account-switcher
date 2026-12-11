package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeSessions is a remote session API that knows the sessions in titles.
// The path /v1/code/sessions/ answers 404 when oldPathOnly is set.
type fakeSessions struct {
	mu          sync.Mutex
	titles      map[string]string
	oldPathOnly bool
	gets        int
	patches     []string
	headers     http.Header
}

func (f *fakeSessions) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.headers = r.Header.Clone()
	path := r.URL.Path
	if f.oldPathOnly && strings.HasPrefix(path, "/v1/code/") {
		http.NotFound(w, r)
		return
	}
	id := path[strings.LastIndex(path, "/")+1:]
	title, ok := f.titles[id]
	if !ok {
		http.NotFound(w, r)
		return
	}
	switch r.Method {
	case http.MethodGet:
		f.gets++
		json.NewEncoder(w).Encode(map[string]string{"id": id, "title": title})
	case http.MethodPatch:
		var body struct{ Title string }
		json.NewDecoder(r.Body).Decode(&body)
		f.titles[id] = body.Title
		f.patches = append(f.patches, id+"="+body.Title)
		w.Write([]byte(`{}`))
	default:
		w.WriteHeader(http.StatusMethodNotAllowed)
	}
}

func titlesSetup(t *testing.T, api *fakeSessions) (*switcher, string) {
	t.Helper()
	f := fakeApp(t)
	s := f.newSwitcher(t)
	s.st.Accounts = []*Account{{UUID: "acct-a", Org: "org-a"}}
	cfg := `{"lastKnownAccountUuid":"acct-a","oauth:tokenCacheV2":"sealed"}`
	if err := os.WriteFile(f.d.configPath(), []byte(cfg), 0o600); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(f.d.sessionsDir(), "acct-a", "org-a")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(api)
	t.Cleanup(srv.Close)
	oldAPI, oldToken := sessionsAPI, readToken
	t.Cleanup(func() { sessionsAPI, readToken = oldAPI, oldToken })
	sessionsAPI = srv.URL
	readToken = func(cache, account string) (string, error) {
		if cache != "sealed" || account != "acct-a" {
			t.Errorf("token asked for cache %q account %q", cache, account)
		}
		return "tok", nil
	}
	return s, dir
}

func writeChat(t *testing.T, dir, id, entry string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, "local_"+id+".json"), []byte(entry), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestKeepRemoteTitlesRenamesFreshSessions(t *testing.T) {
	api := &fakeSessions{titles: map[string]string{
		"session_old": "Old",
		"session_new": "Chat on desktop-k9g9s8r",
		"session_ok":  "Fine already",
	}}
	s, dir := titlesSetup(t, api)
	// The newest bridge session is the one in use; the old one is left.
	writeChat(t, dir, "1", `{"title":"Steward","bridgeSessionIds":["session_old","session_new"]}`)
	writeChat(t, dir, "2", `{"title":"Fine already","bridgeSessionIds":["session_ok"]}`)
	writeChat(t, dir, "3", `{"title":"No remote"}`)
	writeChat(t, dir, "4", `{"title":"","bridgeSessionIds":["session_x"]}`)
	writeChat(t, dir, "5", `{"title":"Archived","isArchived":true,"bridgeSessionIds":["session_y"]}`)

	s.keepRemoteTitles(context.Background(), false)

	if got := api.titles["session_new"]; got != "Steward" {
		t.Fatalf("session_new title = %q, want Steward", got)
	}
	if got := api.titles["session_old"]; got != "Old" {
		t.Fatalf("an old bridge session was renamed to %q", got)
	}
	if len(api.patches) != 1 {
		t.Fatalf("patches = %v, want only session_new", api.patches)
	}
	h := api.headers
	if h.Get("Authorization") != "Bearer tok" || h.Get("x-organization-uuid") != "org-a" ||
		!strings.Contains(h.Get("anthropic-beta"), "oauth-2025-04-20") {
		t.Fatalf("headers = %v", h)
	}

	// Within titlesEvery nothing is asked again; forced, nothing known is
	// asked again either.
	gets := api.gets
	s.keepRemoteTitles(context.Background(), false)
	s.keepRemoteTitles(context.Background(), true)
	if api.gets != gets {
		t.Fatalf("asked again about sessions already named: %d gets, then %d", gets, api.gets)
	}

	// A new session for the same chat, as after a switch, is named too.
	api.titles["session_newer"] = "Resume interrupted session"
	writeChat(t, dir, "1", `{"title":"Steward","bridgeSessionIds":["session_old","session_new","session_newer"]}`)
	s.titlesSoon()
	s.keepRemoteTitles(context.Background(), false)
	if got := api.titles["session_newer"]; got != "Steward" {
		t.Fatalf("session_newer title = %q, want Steward", got)
	}
}

func TestKeepRemoteTitlesOlderPath(t *testing.T) {
	api := &fakeSessions{oldPathOnly: true, titles: map[string]string{"session_a": "Chat on pc"}}
	s, dir := titlesSetup(t, api)
	writeChat(t, dir, "1", `{"title":"Mine","bridgeSessionIds":["session_a"]}`)
	s.keepRemoteTitles(context.Background(), true)
	if got := api.titles["session_a"]; got != "Mine" {
		t.Fatalf("title = %q, want Mine", got)
	}
}

func TestKeepRemoteTitlesLeavesUnknownAndOldChats(t *testing.T) {
	api := &fakeSessions{titles: map[string]string{"session_old": "Chat on pc"}}
	s, dir := titlesSetup(t, api)
	writeChat(t, dir, "1", `{"title":"Gone","bridgeSessionIds":["session_gone"]}`)
	writeChat(t, dir, "2", `{"title":"Untouched","bridgeSessionIds":["session_old"]}`)
	long := time.Now().Add(-recentChats - time.Hour)
	if err := os.Chtimes(filepath.Join(dir, "local_2.json"), long, long); err != nil {
		t.Fatal(err)
	}
	s.keepRemoteTitles(context.Background(), true)
	s.keepRemoteTitles(context.Background(), true)
	if api.gets != 0 || len(api.patches) != 0 {
		t.Fatalf("gets %d, patches %v; want none", api.gets, api.patches)
	}
	if got := api.titles["session_old"]; got != "Chat on pc" {
		t.Fatalf("a chat untouched for weeks was renamed to %q", got)
	}
}

func TestKeepRemoteTitlesSignedOut(t *testing.T) {
	api := &fakeSessions{titles: map[string]string{"session_a": "x"}}
	s, dir := titlesSetup(t, api)
	writeChat(t, dir, "1", `{"title":"Mine","bridgeSessionIds":["session_a"]}`)
	os.WriteFile(filepath.Join(s.app().dir, "config.json"), []byte(`{}`), 0o600)
	s.keepRemoteTitles(context.Background(), true)
	if api.gets != 0 {
		t.Fatalf("asked the server while signed out")
	}
}
