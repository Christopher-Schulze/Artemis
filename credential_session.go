package artemis

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/Christopher-Schulze/Artemis/bridge"
	"github.com/Christopher-Schulze/Artemis/bridge/actions"
	"github.com/Christopher-Schulze/Artemis/profile"
)

// CredentialTrace records the decision about one credentialed effect before the
// effect happens. An error refuses the effect. err is nil for an allowed effect.
type CredentialTrace func(lease *profile.BrowserSessionLease, err error) error

// SetCredentialStore gives the sessions of named profiles access to the stored
// credentials of their own profile.
func (a *Agent) SetCredentialStore(store *profile.CredentialStore, trace CredentialTrace) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.credentials, a.credentialTrace = store, trace
}

func (a *Agent) credentialAuthority() (*profile.CredentialStore, CredentialTrace) {
	a.mu.RLock()
	defer a.mu.RUnlock()
	return a.credentials, a.credentialTrace
}

// credentialEffect issues a lease for one credentialed effect on the page as it is
// now. The returned function spends it immediately before the effect.
func (s *Session) credentialEffect(ctx context.Context, pageID string, scope profile.BrowserSessionScope) (func(context.Context) error, error) {
	state := func(ctx context.Context) (string, error) {
		pageURL, taskErr := s.PageURL(ctx, pageID)
		if taskErr != nil {
			return "", taskErr
		}
		return profile.SessionStateHash(pageID, pageURL), nil
	}
	scope.CallerUserRef = s.UserID()
	var err error
	if scope.SessionStateHash, err = state(ctx); err != nil {
		return nil, err
	}
	lease, err := profile.NewBrowserSessionLease(scope, time.Now())
	if err != nil {
		return nil, err
	}
	_, trace := s.owner.credentialAuthority()
	return func(ctx context.Context) error {
		current := scope
		var err error
		if current.SessionStateHash, err = state(ctx); err == nil {
			err = lease.Consume(current, time.Now())
		}
		if trace != nil {
			if traceErr := trace(lease, err); traceErr != nil {
				return errors.Join(err, fmt.Errorf("credential decision not recorded: %w", traceErr))
			}
		}
		return err
	}, nil
}

// refuseCredential records that a request for a credential was refused before any
// lease existed.
func (s *Session) refuseCredential(scope profile.BrowserSessionScope, reason error) error {
	scope.CallerUserRef = s.UserID()
	if _, trace := s.owner.credentialAuthority(); trace != nil {
		if err := trace(&profile.BrowserSessionLease{Scope: scope}, reason); err != nil {
			return errors.Join(reason, fmt.Errorf("credential decision not recorded: %w", err))
		}
	}
	return reason
}

// Login makes sure that an open Chromium page is logged in at domain, to which the page
// must belong. A page that asks for a password is filled and submitted with the
// credential that the session's profile holds. Any other page is loaded again first,
// because its content can be older than the session: if the site still knows the user,
// no credential is used. A second factor is reported as mfa_required and stays with the
// user.
func (s *Session) Login(ctx context.Context, pageID, domain, purpose string) (profile.AuthenticationOutcome, *TaskError) {
	var none profile.AuthenticationOutcome
	if strings.TrimSpace(domain) == "" || strings.TrimSpace(purpose) == "" {
		return none, newTaskError(TaskErrorInvalidInput, "login", errors.New("domain and purpose required"))
	}
	execCtx, done, taskErr := s.chromiumOperation(ctx)
	if taskErr != nil {
		return none, taskErr
	}
	defer done()
	store, _ := s.owner.credentialAuthority()
	if store == nil {
		return none, newTaskError(TaskErrorCapabilityUnavailable, "login", errors.New("no credential store is configured"))
	}
	scope := profile.BrowserSessionScope{
		ProfileRef: s.profileID, Domain: domain, PurposeRef: purpose,
		OperationClass: profile.OperationSubmit, AuthorityRef: profile.AuthorityCurrentUserTurn,
	}
	if s.profileID == "" {
		return none, newTaskError(TaskErrorPolicyDenied, "login", s.refuseCredential(scope, errors.New("only a session of a named profile may use credentials")))
	}
	page, pageLease, taskErr := s.leaseChromiumPage(execCtx, pageID)
	if taskErr != nil {
		return none, taskErr
	}
	defer pageLease.Release()
	execCtx = pageLease.Context()
	if taskErr := s.authorizeWrite(ctx, page, false); taskErr != nil {
		return none, taskErr
	}
	for _, action := range []string{"fill", "click"} {
		if taskErr := s.authorizeChromiumOperation(execCtx, page, action, ""); taskErr != nil {
			return none, newTaskError(taskErr.Code, "login", s.refuseCredential(scope, taskErr))
		}
	}
	selectors, err := store.LoginSelectors(s.profileID, domain)
	if err != nil {
		return none, newTaskError(TaskErrorPolicyDenied, "login", s.refuseCredential(scope, err))
	}
	executor, err := profile.NewBrowserLoginExecutor(page.page, selectors)
	if err != nil {
		return none, classifyTaskError("login", err)
	}
	evidence, err := s.existingSession(execCtx, page, pageLease, executor, domain)
	if err != nil {
		return none, classifyTaskError("login", errors.Join(err, executor.Close()))
	}
	if evidence.Verified() {
		outcome := profile.AuthenticationOutcome{Status: profile.AuthStatusAuthenticated, Reason: "session_valid", ProfileName: s.profileID, Domain: domain, Evidence: evidence}
		if err := executor.Close(); err != nil {
			return outcome, classifyTaskError("login", err)
		}
		return outcome, nil
	}
	authorize, err := s.credentialEffect(execCtx, pageID, scope)
	if err != nil {
		return none, classifyTaskError("login", errors.Join(err, executor.Close()))
	}
	authenticator := profile.Authenticator{Store: store, Executor: executor, Authorize: authorize, Policy: profile.AuthenticationPolicy{
		AllowedDomains: []string{domain}, AllowedModes: []profile.AuthenticationMode{profile.AuthModeProvidedCredentials}, AllowMFA: true,
	}}
	outcome, err := authenticator.Authenticate(execCtx, profile.AuthenticationRequest{
		ProfileName: s.profileID, Domain: domain, Purpose: purpose, Mode: profile.AuthModeProvidedCredentials,
	})
	if err = errors.Join(err, executor.Close()); err != nil {
		return outcome, classifyTaskError("login", err)
	}
	return outcome, nil
}

// existingSession loads a page without a login form again and reads whether the site
// still knows the user. A page that asks for a code keeps its state.
func (s *Session) existingSession(ctx context.Context, page *ownedChromiumPage, lease *bridge.PageLease, executor *profile.BrowserLoginExecutor, domain string) (profile.AuthEvidence, error) {
	evidence, err := executor.ExistingSession(ctx, domain)
	if err != nil || !evidence.LoginFormGone || evidence.MFAPending {
		return profile.AuthEvidence{}, err
	}
	address, err := page.page.CurrentURL(ctx)
	if err != nil {
		return profile.AuthEvidence{}, err
	}
	if err := s.owner.authorizeBrowserRequest(ctx, bridge.PolicyRequest{Action: "navigate", URL: address, Method: "GET"}); err != nil {
		return profile.AuthEvidence{}, err
	}
	if outcome := page.actions.ExecuteLeased(actions.Request{Kind: actions.KindNavigate, URL: address}, lease); !outcome.Success {
		return profile.AuthEvidence{}, fmt.Errorf("load the page again: %s", outcome.Error)
	}
	return executor.ExistingSession(ctx, domain)
}
