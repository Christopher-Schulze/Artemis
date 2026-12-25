package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/Christopher-Schulze/Artemis/profile"
	"github.com/Christopher-Schulze/Artemis/serve"
)

// memberSite knows its users by a cookie that lasts, and can end every session.
type memberSite struct {
	*httptest.Server
	logins, epoch atomic.Int64
	closed        atomic.Bool
}

func newMemberSite(t *testing.T) *memberSite {
	site := &memberSite{}
	site.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		// Guests get a lasting cookie too.
		http.SetCookie(w, &http.Cookie{Name: "visitor", Value: "same", Path: "/", MaxAge: 3600})
		current := fmt.Sprintf("member-%d", site.epoch.Load())
		member, err := r.Cookie("auth")
		known := err == nil && member.Value == current
		if r.Method == http.MethodPost && !site.closed.Load() && r.FormValue("username") == "ada" && r.FormValue("password") == "s3cret-pw" {
			site.logins.Add(1)
			http.SetCookie(w, &http.Cookie{Name: "auth", Value: current, Path: "/", MaxAge: 3600, HttpOnly: true})
			known = true
		}
		if known {
			_, _ = fmt.Fprint(w, `<!doctype html><title>Account</title><a href="/logout">Log out</a>`)
			return
		}
		_, _ = fmt.Fprint(w, `<!doctype html><title>Login</title><form method="post"><label>Name <input name="username" autocomplete="username"></label><label>Password <input name="password" type="password"></label><button type="submit">Sign in</button></form>`)
	}))
	t.Cleanup(site.Close)
	return site
}

// startLoginServe runs the server of TestServeLogsInWithAStoredCredential as its own process.
func startLoginServe(t *testing.T, root, siteURL string) (*serve.Client, func()) {
	t.Helper()
	command := exec.Command(os.Args[0], "-test.run=^TestServeLogsInWithAStoredCredential$")
	command.Env = append(os.Environ(), "ARTEMIS_TEST_LOGIN_ROOT="+root, "ARTEMIS_TEST_LOGIN_PORT="+siteURL[strings.LastIndex(siteURL, ":")+1:], "ARTEMIS_DIAGNOSTICS_FILE="+filepath.Join(t.TempDir(), "audit.jsonl"))
	var log strings.Builder
	command.Stderr = &log
	output, err := command.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := command.Start(); err != nil {
		t.Fatal(err)
	}
	stopped := false
	stop := func() {
		if stopped {
			return
		}
		stopped = true
		if err := errors.Join(command.Process.Signal(os.Interrupt), command.Wait()); err != nil {
			t.Errorf("serve: %v\n%s", err, log.String())
		}
	}
	t.Cleanup(stop)
	var ready serve.Readiness
	if err := json.NewDecoder(output).Decode(&ready); err != nil {
		t.Fatalf("serve did not start: %v\n%s", err, log.String())
	}
	client, err := serve.Dial(t.Context(), "ws://"+ready.Address, "login-test", "")
	if err != nil {
		t.Fatal(err)
	}
	return client, func() {
		if err := client.Close(); err != nil {
			t.Error(err)
		}
		stop()
	}
}

// A persistent profile keeps its login over a restart of the server. An expired one is
// renewed with the stored credential, and only a page that then shows the user counts.
func TestAPersistentProfileKeepsAndRenewsItsLogin(t *testing.T) {
	site, root := newMemberSite(t), t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "policy.json"), []byte(`{"default":"allow"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	stdout, err := os.Create(filepath.Join(t.TempDir(), "out"))
	if err != nil {
		t.Fatal(err)
	}
	defer closeTestResource(t, "output", stdout.Close)
	var client *serve.Client
	session := func(class string) (string, error) {
		var created serve.SessionNewResult
		err := client.Call(t.Context(), serve.CmdSessionNew, serve.SessionNewParams{ProfileID: "work", Class: class}, &created)
		return created.SessionID, err
	}
	open := func(sessionID string) string {
		t.Helper()
		var page struct {
			PageID string `json:"pageId"`
		}
		if err := client.Call(t.Context(), serve.CmdChromiumOpen, map[string]any{"sessionId": sessionID, "url": site.URL}, &page); err != nil {
			t.Fatal(err)
		}
		return page.PageID
	}
	login := func(sessionID, pageID, status, reason string, logins int64) {
		t.Helper()
		var outcome profile.AuthenticationOutcome
		if err := client.Call(t.Context(), serve.CmdSessionLogin, serve.SessionLoginParams{SessionID: sessionID, PageID: pageID, Domain: "127.0.0.1", Purpose: "read mail"}, &outcome); err != nil {
			t.Fatal(err)
		}
		if string(outcome.Status) != status || outcome.Reason != reason || site.logins.Load() != logins {
			t.Fatalf("login = %+v after %d logins", outcome, site.logins.Load())
		}
	}

	var stop func()
	client, stop = startLoginServe(t, root, site.URL)
	if code := runCredentials([]string{"--root", root, "--dev-key-file", filepath.Join(root, "dev.key"), "--op", "add", "--profile", "work", "--domain", "127.0.0.1", "--username", "ada"}, strings.NewReader("s3cret-pw\n"), stdout); code != 0 {
		t.Fatalf("add returned %d", code)
	}
	first, err := session("persistent")
	if err != nil {
		t.Fatal(err)
	}
	login(first, open(first), "authenticated", "authenticated_postcondition", 1)
	if _, err := session("persistent"); err == nil {
		t.Fatal("two sessions opened the same data directory")
	}
	stop()

	client, stop = startLoginServe(t, root, site.URL)
	defer stop()
	second, err := session("persistent")
	if err != nil {
		t.Fatal(err)
	}
	page := open(second)
	login(second, page, "authenticated", "session_valid", 1)
	temporary, err := session("ephemeral")
	if err != nil {
		t.Fatal(err)
	}
	login(temporary, open(temporary), "authenticated", "authenticated_postcondition", 2)

	// The site ends the session, while the page still shows the user.
	site.epoch.Add(1)
	login(second, page, "authenticated", "authenticated_postcondition", 3)
	site.epoch.Add(1)
	site.closed.Store(true)
	login(second, page, "failed", "authenticated_postcondition_missing", 3)
}
