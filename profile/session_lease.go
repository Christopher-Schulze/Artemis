package profile

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"strings"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
)

// SessionLeaseTTL bounds the time between the decision to use a credential and its
// effect in the page.
const SessionLeaseTTL = 30 * time.Second

// Operation classes and authorities of a browser session lease.
const (
	OperationFillForm        = "fill_form"
	OperationSubmit          = "submit"
	AuthorityCurrentUserTurn = "current_user_turn"
	AuthorityApprovedPlan    = "approved_plan"
)

// ErrSessionLease refuses a credentialed effect whose lease does not cover it.
var ErrSessionLease = errors.New("browser session lease: not valid for this effect")

// BrowserSessionScope is what a lease allows: one operation of one caller with one
// profile on one page state.
type BrowserSessionScope struct {
	ProfileRef     string `json:"profile_ref"`
	CallerUserRef  string `json:"caller_user_ref"`
	Domain         string `json:"domain"`
	PurposeRef     string `json:"purpose_ref"`
	OperationClass string `json:"operation_class"`
	AuthorityRef   string `json:"authority_ref"`
	// SessionStateHash names the page the decision was made for.
	SessionStateHash string `json:"session_state_hash"`
}

// BrowserSessionLease allows one credentialed effect within SessionLeaseTTL. It
// holds no secret.
type BrowserSessionLease struct {
	ID        string
	Scope     BrowserSessionScope
	ExpiresAt time.Time
	used      atomic.Bool
}

// SessionStateHash identifies a page state without storing its address.
func SessionStateHash(pageID, pageURL string) string {
	sum := sha256.Sum256([]byte(pageID + "\x00" + pageURL))
	return hex.EncodeToString(sum[:])
}

// NewBrowserSessionLease issues a lease; every part of the scope is required.
func NewBrowserSessionLease(scope BrowserSessionScope, now time.Time) (*BrowserSessionLease, error) {
	for _, value := range []string{scope.ProfileRef, scope.CallerUserRef, scope.Domain, scope.PurposeRef, scope.OperationClass, scope.AuthorityRef, scope.SessionStateHash} {
		if strings.TrimSpace(value) == "" {
			return nil, errors.New("browser session lease: profile, caller, domain, purpose, operation, authority and page state required")
		}
	}
	return &BrowserSessionLease{ID: uuid.NewString(), Scope: scope, ExpiresAt: now.Add(SessionLeaseTTL)}, nil
}

// Consume spends the lease for the effect that is about to happen. The first call
// spends it, also when it is refused.
func (l *BrowserSessionLease) Consume(scope BrowserSessionScope, now time.Time) error {
	if l == nil || l.used.Swap(true) || !now.Before(l.ExpiresAt) || scope != l.Scope {
		return ErrSessionLease
	}
	return nil
}
