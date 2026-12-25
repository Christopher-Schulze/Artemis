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
	"testing"
	"time"

	artemis "github.com/Christopher-Schulze/Artemis"
	"github.com/Christopher-Schulze/Artemis/bridge/actions"
	"github.com/Christopher-Schulze/Artemis/diagnostics"
	"github.com/Christopher-Schulze/Artemis/profile"
	"github.com/Christopher-Schulze/Artemis/serve"
)

func loginSite(t *testing.T) *httptest.Server {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		http.SetCookie(w, &http.Cookie{Name: "csrf", Value: "same", Path: "/"})
		switch {
		case r.Method != http.MethodPost:
			_, _ = fmt.Fprint(w, `<!doctype html><title>Login</title><form method="post"><label>Name <input id="user" name="username" autocomplete="username"></label><label>Password <input id="pass" name="password" type="password"></label><button type="submit">Sign in</button></form>`)
		case r.URL.Path == "/locked":
			w.WriteHeader(http.StatusForbidden)
			_, _ = fmt.Fprint(w, `<!doctype html><title>Locked</title>This account is locked.`)
		case r.URL.Path == "/wrong" || r.FormValue("username") != "ada" || r.FormValue("password") != "s3cret-pw":
			_, _ = fmt.Fprint(w, `<!doctype html><title>Login</title><form method="post"><input name="username"><input name="password" type="password"><button type="submit">Sign in</button></form>`)
		case r.URL.Path == "/mfa":
			w.Header().Add("Set-Cookie", "pending=1; Path=/")
			_, _ = fmt.Fprint(w, `<!doctype html><title>Code</title><form method="post"><input name="otp" autocomplete="one-time-code"><button>Send</button></form>`)
		default:
			w.Header().Add("Set-Cookie", "auth=opaque; Path=/; HttpOnly")
			_, _ = fmt.Fprint(w, `<!doctype html><title>Account</title><a href="/logout">Log out</a>`)
		}
	}))
	t.Cleanup(server.Close)
	return server
}

// A login that the command line stores is used by the running server: for its own
// profile only, without the password in any answer, and with an audit record.
func TestServeLogsInWithAStoredCredential(t *testing.T) {
	if root := os.Getenv("ARTEMIS_TEST_LOGIN_ROOT"); root != "" {
		os.Exit(cmdServe([]string{"--port", "0", "--ready-json", "--client-rate", "6000", "--client-burst", "200", "--rate", "200", "--burst", "200", "--token", "login-test", "--block-private-ips=false", "--allowed-port", os.Getenv("ARTEMIS_TEST_LOGIN_PORT"), "--profile-root", root, "--dev-key-file", filepath.Join(root, "dev.key"), "--action-policy", filepath.Join(root, "policy.json")}))
	}
	site, root := loginSite(t), t.TempDir()
	keyFile, audit := filepath.Join(root, "dev.key"), filepath.Join(t.TempDir(), "audit.jsonl")
	if err := os.WriteFile(filepath.Join(root, "policy.json"), []byte(`{"default":"allow"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	command := exec.Command(os.Args[0], "-test.run=^TestServeLogsInWithAStoredCredential$")
	command.Env = append(os.Environ(), "ARTEMIS_TEST_LOGIN_ROOT="+root, "ARTEMIS_TEST_LOGIN_PORT="+site.URL[strings.LastIndex(site.URL, ":")+1:], "ARTEMIS_DIAGNOSTICS_FILE="+audit)
	var log strings.Builder
	command.Stderr = &log
	output, err := command.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := command.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := errors.Join(command.Process.Signal(os.Interrupt), command.Wait()); err != nil {
			t.Errorf("serve: %v\n%s", err, log.String())
		}
		if !strings.Contains(log.String(), "only as safe as their key file") {
			t.Errorf("the development key file gave no warning:\n%s", log.String())
		}
	})
	var ready serve.Readiness
	if err := json.NewDecoder(output).Decode(&ready); err != nil {
		t.Fatalf("serve did not start: %v\n%s", err, log.String())
	}

	stdout, err := os.Create(filepath.Join(t.TempDir(), "out"))
	if err != nil {
		t.Fatal(err)
	}
	defer closeTestResource(t, "output", stdout.Close)
	for _, name := range []string{"work", "private"} {
		if code := runCredentials([]string{"--root", root, "--dev-key-file", keyFile, "--op", "add", "--profile", name, "--domain", "127.0.0.1", "--username", "ada"}, strings.NewReader("s3cret-pw\n"), stdout); code != 0 {
			t.Fatalf("add returned %d", code)
		}
	}
	if code := runCredentials([]string{"--root", root, "--dev-key-file", keyFile, "--op", "add", "--profile", "work", "--domain", "long.example", "--username", "ada"}, strings.NewReader(strings.Repeat("x", 5000)), stdout); code != 2 {
		t.Fatalf("a password that is too long returned %d", code)
	}
	client, err := serve.Dial(t.Context(), "ws://"+ready.Address, "login-test", "")
	if err != nil {
		t.Fatal(err)
	}
	defer closeTestResource(t, "client", client.Close)
	var session serve.SessionNewResult
	if err := client.Call(t.Context(), serve.CmdSessionNew, serve.SessionNewParams{ProfileID: "work", Class: "persistent"}, &session); err != nil {
		t.Fatal(err)
	}
	open := func(sessionID, path string) string {
		var page struct {
			PageID string `json:"pageId"`
		}
		if err := client.Call(t.Context(), serve.CmdChromiumOpen, map[string]any{"sessionId": sessionID, "url": site.URL + path}, &page); err != nil || page.PageID == "" {
			t.Fatalf("open %s: %+v, %v", path, page, err)
		}
		return page.PageID
	}
	login := func(sessionID, pageID, domain string) (profile.AuthenticationOutcome, error) {
		var raw json.RawMessage
		err := client.Call(t.Context(), serve.CmdSessionLogin, serve.SessionLoginParams{SessionID: sessionID, PageID: pageID, Domain: domain, Purpose: "read mail"}, &raw)
		if strings.Contains(string(raw), "s3cret-pw") {
			t.Fatalf("the answer holds the password: %s", raw)
		}
		var outcome profile.AuthenticationOutcome
		if err == nil {
			err = json.Unmarshal(raw, &outcome)
		}
		return outcome, err
	}
	if outcome, err := login(session.SessionID, open(session.SessionID, "/"), "127.0.0.1"); err != nil || outcome.Status != profile.AuthStatusAuthenticated {
		t.Fatalf("login = %+v, %v", outcome, err)
	}
	if outcome, err := login(session.SessionID, open(session.SessionID, "/mfa"), "127.0.0.1"); err != nil || outcome.Status != profile.AuthStatusMFARequired {
		t.Fatalf("login with a second factor = %+v, %v", outcome, err)
	}
	for _, path := range []string{"/wrong", "/locked"} {
		started := time.Now()
		if outcome, err := login(session.SessionID, open(session.SessionID, path), "127.0.0.1"); err != nil || outcome.Status != profile.AuthStatusFailed || time.Since(started) > 8*time.Second {
			t.Fatalf("a refused login at %s = %+v, %v after %v", path, outcome, err, time.Since(started))
		}
	}
	if outcome, err := login(session.SessionID, open(session.SessionID, "/"), "other.example"); err == nil {
		t.Fatalf("a domain without a credential gave %+v", outcome)
	}
	var plain serve.SessionNewResult
	if err := client.Call(t.Context(), serve.CmdSessionNew, serve.SessionNewParams{}, &plain); err != nil {
		t.Fatal(err)
	}
	if outcome, err := login(plain.SessionID, open(plain.SessionID, "/"), "127.0.0.1"); err == nil {
		t.Fatalf("a session without a profile gave %+v", outcome)
	}

	run := func(owner, field string) (artemis.WorkflowRunResult, error) {
		var result artemis.WorkflowRunResult
		err := client.Call(t.Context(), serve.CmdWorkflowRun, serve.WorkflowRunParams{
			SessionID: session.SessionID, PageID: open(session.SessionID, "/"),
			Definition: artemis.WorkflowDefinition{Version: artemis.WorkflowVersion, Name: "fill", Origins: []string{site.URL},
				Params: []artemis.WorkflowParam{{Name: "password", Sensitive: true}},
				Steps:  []artemis.WorkflowStep{{Action: actions.KindFill, Target: &artemis.WorkflowTarget{Role: "textbox", Name: field}, Param: "password"}}},
			Inputs: map[string]artemis.WorkflowInput{"password": {Credential: &artemis.CredentialRef{Profile: owner, Domain: "127.0.0.1", Field: "password"}}},
		}, &result)
		return result, err
	}
	if result, err := run("work", "Password"); err != nil || !result.Success {
		t.Fatalf("workflow = %+v, %v", result, err)
	}
	if result, err := run("work", "Name"); err != nil || result.Success {
		t.Fatalf("a password went into a readable field: %+v, %v", result, err)
	}
	if result, err := run("private", "Password"); err == nil {
		t.Fatalf("a workflow used the credential of another profile: %+v", result)
	}

	records, err := diagnostics.NewStore(diagnostics.Config{Path: audit})
	if err != nil {
		t.Fatal(err)
	}
	snapshot, err := records.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	used := map[string]int{}
	for _, record := range snapshot {
		if record.Policy != nil && record.Policy.Operation == "browser_session_authority" {
			used[record.Policy.Result+" "+record.Policy.ReasonCode]++
		}
	}
	if used["allow submit"] != 4 || used["allow fill_form"] != 1 || used["deny credential_refused"] != 4 || len(used) != 3 {
		t.Fatalf("audit = %v", used)
	}
}

func TestServeRefusesNamedProfilesWithoutAnApprovedKey(t *testing.T) {
	root := t.TempDir()
	keyFile := filepath.Join(root, "dev.key")
	if err := os.WriteFile(keyFile, []byte("not a key"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("ARTEMIS_DIAGNOSTICS_FILE", filepath.Join(t.TempDir(), "audit.jsonl"))
	started := time.Now()
	if code := cmdServe([]string{"--port", "0", "--chromium=false", "--token", "t", "--profile-root", root, "--dev-key-file", keyFile}); code != 1 || time.Since(started) > 5*time.Second {
		t.Fatalf("serve returned %d", code)
	}
}
