package profile

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	formactions "github.com/Christopher-Schulze/Artemis/actions"
	"github.com/Christopher-Schulze/Artemis/bridge"
	bridgeactions "github.com/Christopher-Schulze/Artemis/bridge/actions"
)

// BrowserLoginExecutor adapts the secure authentication contract to one
// owned CDP page. Secret values are sent only in the bounded CDP command and
// are never retained in the executor or returned in evidence.
type BrowserLoginExecutor struct {
	page      *bridge.Page
	selectors LoginSelectors
	forms     *formactions.FormIntentRuntime
	// mfaSubmitted keeps a code field that is still visible after the code was sent
	// from being taken for a new request.
	mfaSubmitted bool
	// submitted describes the page and cookies before the credential was sent, so
	// that only what the login changed counts as its result.
	submitted *loginBaseline
}

type loginBaseline struct {
	document float64
	cookies  map[string]string
}

// loginSettle bounds how long a submitted login may take to show its result.
const loginSettle = 10 * time.Second

// sessionSettle bounds how long an existing session may take to become visible.
const sessionSettle = 3 * time.Second

const mfaFieldSelector = `input[autocomplete="one-time-code"],input[name*="otp" i],input[name*="mfa" i],input[name*="2fa" i],input[name="code" i]`

func NewBrowserLoginExecutor(page *bridge.Page, selectors LoginSelectors) (*BrowserLoginExecutor, error) {
	if page == nil {
		return nil, errors.New("browser login executor: page required")
	}
	forms, err := bridgeactions.NewPageFormIntentRuntime(page, nil)
	if err != nil {
		return nil, fmt.Errorf("browser login executor: form runtime: %w", err)
	}
	return &BrowserLoginExecutor{page: page, selectors: selectors, forms: forms}, nil
}

func (e *BrowserLoginExecutor) DetectLogin(ctx context.Context, _ string) (bool, error) {
	var state struct {
		Ready    string `json:"ready"`
		Password bool   `json:"password"`
		User     bool   `json:"user"`
		Submit   bool   `json:"submit"`
	}
	expression := fmt.Sprintf(`(() => ({ready:document.readyState,password:!!document.querySelector(%s),user:!!document.querySelector(%s),submit:!!document.querySelector(%s)}))()`, jsString(firstOr(e.selectors.PasswordField, `input[type="password"]`)), jsString(firstOr(e.selectors.UsernameField, `input[autocomplete="username"],input[type="email"],input[name*="user" i]`)), jsString(firstOr(e.selectors.SubmitButton, `button[type="submit"],input[type="submit"]`)))
	for {
		if err := e.evaluate(ctx, expression, &state); err != nil {
			return false, err
		}
		if state.Ready != "loading" {
			return state.Password && state.User && state.Submit, nil
		}
		select {
		case <-ctx.Done():
			return false, ctx.Err()
		case <-time.After(20 * time.Millisecond):
		}
	}
}

func (e *BrowserLoginExecutor) FillAndSubmit(ctx context.Context, record *StoredCredential, consume func(func(string) error) error) (bool, error) {
	if record == nil || consume == nil {
		return false, errors.New("browser login executor: credential and consumer required")
	}
	usernameSelector := firstOr(e.selectors.UsernameField, `input[autocomplete="username"],input[type="email"],input[name*="user" i]`)
	passwordSelector := firstOr(e.selectors.PasswordField, `input[type="password"]`)
	// The secret is unlocked only for a page and form that belong to the
	// credential's domain, and the check repeats right before the fill so a
	// navigation in between cannot redirect it.
	if err := e.verifyCredentialTarget(ctx, record.Domain, passwordSelector); err != nil {
		return false, err
	}
	var submitted bool
	err := consume(func(password string) error {
		if err := e.verifyCredentialTarget(ctx, record.Domain, passwordSelector); err != nil {
			return err
		}
		intent := formactions.FormIntent{
			SessionID: e.page.SessionID(), PageID: e.page.TargetID(), FormRoot: loginFormRoot(passwordSelector),
			Fields: []formactions.FormField{
				{Name: "username", Selector: usernameSelector, Value: record.Username},
				{Name: "password", Selector: passwordSelector, Value: password},
			},
		}
		baseline := &loginBaseline{}
		if err := e.evaluate(ctx, `performance.timeOrigin`, &baseline.document); err != nil {
			return err
		}
		var err error
		if baseline.cookies, err = e.cookies(ctx); err != nil {
			return err
		}
		e.submitted = baseline
		if _, err := e.forms.Execute(ctx, intent); err != nil {
			return fmt.Errorf("browser login executor: fill form intent: %w", err)
		}
		expression := fmt.Sprintf(`(() => {
  const user = document.querySelector(%s);
  const pass = document.querySelector(%s);
  if (!user || !pass) return false;
  const form = pass.form || user.form;
  if (form && typeof form.requestSubmit === "function") form.requestSubmit(); else if (form) form.submit(); else document.querySelector(%s)?.click();
  return true;
})()`, jsString(usernameSelector), jsString(passwordSelector), jsString(firstOr(e.selectors.SubmitButton, `button[type="submit"],input[type="submit"]`)))
		if err := e.evaluate(ctx, expression, &submitted); err != nil {
			return err
		}
		if !submitted {
			return errors.New("login form fields unavailable")
		}
		return nil
	})
	return submitted && err == nil, err
}

// credentialTarget is the live destination a credential fill would reach.
type credentialTarget struct {
	Top          bool     `json:"top"`
	Protocol     string   `json:"protocol"`
	Host         string   `json:"host"`
	Hostname     string   `json:"hostname"`
	FormFound    bool     `json:"form_found"`
	Password     bool     `json:"password"`
	ActionTarget []string `json:"action_targets"`
}

// ErrCredentialTargetMismatch rejects filling a secret into a page or form
// whose real origin is not the credential's domain.
var ErrCredentialTargetMismatch = errors.New("browser login executor: credential target does not match its domain")

func (e *BrowserLoginExecutor) verifyCredentialTarget(ctx context.Context, domain, passwordSelector string) error {
	return VerifyCredentialTarget(ctx, e.evaluate, domain, passwordSelector, true)
}

// VerifyCredentialTarget checks, in the live page, that the field matched by
// fieldSelector sits in a top-level document and form whose host, scheme and
// every submission target belong to the credential domain. evaluate runs a
// by-value expression in the page. A password goes only into a password field, because
// other fields are readable in observations. Workflow credential inputs and the login
// executor share this rule.
func VerifyCredentialTarget(ctx context.Context, evaluate func(context.Context, string, any) error, domain, fieldSelector string, password bool) error {
	var target credentialTarget
	expression := fmt.Sprintf(`(() => {
  const pass = document.querySelector(%s);
  const form = pass && pass.form;
  const targets = [];
  if (form) {
    for (const value of [form.getAttribute("action") || location.href, ...Array.from(form.querySelectorAll("[formaction]"), (el) => el.getAttribute("formaction"))]) {
      const url = new URL(value, location.href);
      targets.push(url.protocol + "//" + url.host);
    }
  }
  return {top: window.top === window, protocol: location.protocol, host: location.host, hostname: location.hostname, form_found: !!form, password: !!pass && pass.type === "password", action_targets: targets};
})()`, jsString(fieldSelector))
	if err := evaluate(ctx, expression, &target); err != nil {
		return err
	}
	if password && !target.Password {
		return ErrCredentialTargetMismatch
	}
	return credentialTargetAllowed(domain, target)
}

// credentialTargetAllowed requires the top-level document and every form
// submission target to share the credential host and a secure scheme (plain
// http only on loopback), so a secret never leaves for another origin.
func credentialTargetAllowed(domain string, target credentialTarget) error {
	domain = strings.ToLower(strings.TrimSpace(domain))
	pageHost := strings.ToLower(target.Hostname)
	if strings.Contains(domain, ":") {
		pageHost = strings.ToLower(target.Host)
	}
	if domain == "" || !target.Top || !target.FormFound || len(target.ActionTarget) == 0 || pageHost != domain || !secureCredentialScheme(target.Protocol, target.Hostname) {
		return ErrCredentialTargetMismatch
	}
	pageOrigin := strings.ToLower(target.Protocol + "//" + target.Host)
	for _, action := range target.ActionTarget {
		if strings.ToLower(action) != pageOrigin {
			return ErrCredentialTargetMismatch
		}
	}
	return nil
}

func secureCredentialScheme(protocol, hostname string) bool {
	if protocol == "https:" {
		return true
	}
	return protocol == "http:" && (hostname == "localhost" || hostname == "127.0.0.1" || hostname == "[::1]" || hostname == "::1")
}

func (e *BrowserLoginExecutor) Close() error {
	if e == nil || e.forms == nil {
		return nil
	}
	return e.forms.Close()
}

func (e *BrowserLoginExecutor) MFAFieldVisible(ctx context.Context, _ *StoredCredential) (bool, error) {
	selector := firstOr(e.selectors.MFAField, mfaFieldSelector)
	var visible bool
	err := e.evaluate(ctx, fmt.Sprintf(`(() => { const el = document.querySelector(%s); if (!el) return false; const r = el.getBoundingClientRect(); return r.width > 0 && r.height > 0; })()`, jsString(selector)), &visible)
	return visible, err
}

func (e *BrowserLoginExecutor) SubmitMFA(ctx context.Context, code string) error {
	selector := firstOr(e.selectors.MFAField, mfaFieldSelector)
	var submitted bool
	if err := e.evaluate(ctx, fmt.Sprintf(`(() => { const el = document.querySelector(%s); if (!el) return false; el.value = %s; el.dispatchEvent(new Event("input", {bubbles:true})); el.dispatchEvent(new Event("change", {bubbles:true})); const form = el.form; if (form && typeof form.requestSubmit === "function") form.requestSubmit(); else if (form) form.submit(); return true; })()`, jsString(selector), jsString(code)), &submitted); err != nil {
		return err
	}
	if !submitted {
		return errors.New("mfa field unavailable")
	}
	e.mfaSubmitted = true
	return nil
}

// ExistingSession reads whether the page of domain already shows a logged-in user. A
// cookie alone proves nothing here, because a site also sets cookies for guests. It
// waits a moment for a page that builds its content late.
func (e *BrowserLoginExecutor) ExistingSession(ctx context.Context, domain string) (AuthEvidence, error) {
	settled := time.Now().Add(sessionSettle)
	for {
		var page struct {
			Host     string `json:"host"`
			Hostname string `json:"hostname"`
			Ready    bool   `json:"ready"`
			Status   int    `json:"status"`
		}
		if err := e.evaluate(ctx, `(() => { const navigation = performance.getEntriesByType("navigation")[0]; return {host: location.host, hostname: location.hostname, ready: document.readyState === "complete", status: (navigation && navigation.responseStatus) || 0}; })()`, &page); err != nil {
			return AuthEvidence{}, err
		}
		evidence, _, err := e.authenticationState(ctx, nil)
		if err != nil {
			return evidence, err
		}
		evidence.CookieNames = nil
		domain = strings.TrimSpace(domain)
		if !strings.EqualFold(domain, page.Hostname) && !strings.EqualFold(domain, page.Host) || page.Status >= 400 {
			evidence.AuthenticatedSignals = nil
		}
		if evidence.MFAPending, err = e.MFAFieldVisible(ctx, nil); err != nil {
			return evidence, err
		}
		if page.Ready && (!evidence.LoginFormGone || evidence.MFAPending || evidence.Verified()) || time.Now().After(settled) {
			return evidence, nil
		}
		select {
		case <-ctx.Done():
			return evidence, ctx.Err()
		case <-time.After(50 * time.Millisecond):
		}
	}
}

// VerifyAuthenticated reads whether the page shows a logged-in user. After a
// submitted login it waits for the result and counts only cookies that the login
// set for the page; a new page that asks for the password again or answers with an
// error is a rejection.
func (e *BrowserLoginExecutor) VerifyAuthenticated(ctx context.Context, record *StoredCredential) (AuthEvidence, error) {
	settled := time.Now().Add(loginSettle)
	for {
		evidence, rejected, err := e.authenticationState(ctx, record)
		if err != nil {
			return evidence, err
		}
		if rejected || evidence.MFAPending || evidence.Verified() || (e.submitted != nil && time.Now().After(settled)) {
			return evidence, nil
		}
		select {
		case <-ctx.Done():
			return evidence, ctx.Err()
		case <-time.After(50 * time.Millisecond):
		}
	}
}

func (e *BrowserLoginExecutor) authenticationState(ctx context.Context, record *StoredCredential) (evidence AuthEvidence, rejected bool, err error) {
	var state struct {
		Document  float64  `json:"document"`
		Ready     bool     `json:"ready"`
		Status    int      `json:"status"`
		LoginForm bool     `json:"login_form"`
		Success   bool     `json:"success"`
		Signals   []string `json:"signals"`
		URL       string   `json:"url"`
	}
	if err := e.evaluate(ctx, fmt.Sprintf(`(() => {
  const visible = (el) => { if (!el) return false; const r = el.getBoundingClientRect(); return r.width > 0 && r.height > 0; };
  const signals = [];
  if (document.querySelector("a[href*='logout' i],button[data-testid*='logout' i], [aria-label*='account' i]")) signals.push("account_control");
  if (document.querySelector("[data-testid*='profile' i],[aria-label*='profile' i]")) signals.push("profile_control");
  const check = %s;
  const navigation = performance.getEntriesByType("navigation")[0];
  return {document:performance.timeOrigin,ready:document.readyState === "complete",status:(navigation && navigation.responseStatus) || 0,login_form:visible(document.querySelector("input[type='password']")),success:!!check && visible(document.querySelector(check)),signals:signals,url:location.href};
})()`, jsString(strings.TrimSpace(e.selectors.SuccessCheck))), &state); err != nil {
		return evidence, false, err
	}
	evidence.LoginFormGone = !state.LoginForm
	evidence.AuthenticatedSignals = append([]string(nil), state.Signals...)
	address := strings.ToLower(state.URL)
	evidence.ProtectedURL = !strings.Contains(address, "login") && !strings.Contains(address, "signin")
	if strings.TrimSpace(e.selectors.SuccessCheck) != "" {
		// The configured check decides alone.
		evidence.AuthenticatedSignals = nil
		if state.Success {
			evidence.AuthenticatedSignals = []string{"success_check"}
		}
	} else {
		cookies, err := e.cookies(ctx)
		if err != nil {
			return evidence, false, err
		}
		for cookie, value := range cookies {
			if e.submitted == nil || e.submitted.cookies[cookie] != value {
				evidence.CookieNames = append(evidence.CookieNames, strings.SplitN(cookie, "\x00", 2)[0])
			}
		}
		sort.Strings(evidence.CookieNames)
	}
	if e.submitted == nil {
		return evidence, false, nil
	}
	replaced := state.Document != e.submitted.document
	if !state.Ready || (replaced && state.Status >= 400) {
		evidence.AuthenticatedSignals, evidence.CookieNames = nil, nil
	}
	if state.Ready && record != nil && evidence.LoginFormGone && len(evidence.AuthenticatedSignals) == 0 {
		asked, err := e.MFAFieldVisible(ctx, record)
		if err != nil {
			return evidence, false, err
		}
		evidence.MFAPending = asked && !e.mfaSubmitted
		if asked {
			evidence.CookieNames = nil
		}
	}
	return evidence, state.Ready && replaced && (state.LoginForm || state.Status >= 400), nil
}

// cookies returns the values of the cookies that the current page receives, keyed by
// name, domain and path.
func (e *BrowserLoginExecutor) cookies(ctx context.Context) (map[string]string, error) {
	var result struct {
		Cookies []struct {
			Name   string `json:"name"`
			Value  string `json:"value"`
			Domain string `json:"domain"`
			Path   string `json:"path"`
		} `json:"cookies"`
	}
	if err := e.page.Call(ctx, "Network.getCookies", nil, &result); err != nil {
		return nil, err
	}
	values := make(map[string]string, len(result.Cookies))
	for _, cookie := range result.Cookies {
		if cookie.Name != "" {
			values[cookie.Name+"\x00"+cookie.Domain+"\x00"+cookie.Path] = cookie.Value
		}
	}
	return values, nil
}

func (e *BrowserLoginExecutor) evaluate(ctx context.Context, expression string, output any) error {
	var result struct {
		ExceptionDetails json.RawMessage `json:"exceptionDetails,omitempty"`
		Result           struct {
			Value json.RawMessage `json:"value"`
		} `json:"result"`
	}
	if err := e.page.Call(ctx, "Runtime.evaluate", map[string]any{"expression": expression, "returnByValue": true, "awaitPromise": true}, &result); err != nil {
		return err
	}
	if len(result.ExceptionDetails) > 0 && string(result.ExceptionDetails) != "null" {
		return errors.New("browser login executor: page evaluation failed")
	}
	if output == nil || len(result.Result.Value) == 0 || string(result.Result.Value) == "null" {
		return nil
	}
	return json.Unmarshal(result.Result.Value, output)
}

func jsString(value string) string {
	encoded, _ := json.Marshal(value)
	return string(encoded)
}

func firstOr(value, fallback string) string {
	if strings.TrimSpace(value) != "" {
		return value
	}
	return fallback
}

func loginFormRoot(passwordSelector string) string {
	return "form:has(" + passwordSelector + ")"
}
