// Package profile implements the enterprise browser profile system
// (spec ss28.17): encrypted credential store, multi-profile manager,
// auto-login, session health, cookie + storage management.
package profile

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/google/uuid"
)

// LoginSelectors are CSS selectors / ARIA refs for auto-login.
type LoginSelectors struct {
	UsernameField string `json:"username_field"`
	PasswordField string `json:"password_field"`
	SubmitButton  string `json:"submit_button"`
	SuccessCheck  string `json:"success_check"`
	MFAField      string `json:"mfa_field"`
}

// StoredCredential is one encrypted credential entry.
type StoredCredential struct {
	ID          string         `json:"id"`
	ProfileName string         `json:"profile_name"`
	Domain      string         `json:"domain"`
	Username    string         `json:"username"`
	Password    []byte         `json:"password"` // AES-256-GCM ciphertext
	Nonce       []byte         `json:"nonce"`
	Selectors   LoginSelectors `json:"selectors"`
	CreatedAt   time.Time      `json:"created_at"`
	LastUsedAt  time.Time      `json:"last_used_at"`
	LastLoginOK bool           `json:"last_login_ok"`
}

// MarshalJSON makes the encrypted password field's serialization explicit.
// The ciphertext is required for persistence and is never the plaintext value.
func (r StoredCredential) MarshalJSON() ([]byte, error) {
	type storedCredentialWire StoredCredential
	return json.Marshal(storedCredentialWire(r))
}

// CredentialSummary is the password-less projection for ListCredentials.
type CredentialSummary struct {
	ID          string    `json:"id"`
	ProfileName string    `json:"profile_name"`
	Domain      string    `json:"domain"`
	Username    string    `json:"username"`
	CreatedAt   time.Time `json:"created_at"`
	LastUsedAt  time.Time `json:"last_used_at"`
	LastLoginOK bool      `json:"last_login_ok"`
}

// CredentialLease owns one decrypted password for the shortest possible
// credentialed operation. The password is never serializable or printable and
// is wiped when Close is called.
type CredentialLease struct {
	mu       sync.Mutex
	record   StoredCredential
	password []byte
	closed   bool
}

func (l *CredentialLease) Record() *StoredCredential {
	if l == nil {
		return nil
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.closed {
		return nil
	}
	record := l.record
	record.Password = append([]byte(nil), l.record.Password...)
	record.Nonce = append([]byte(nil), l.record.Nonce...)
	return &record
}

// WithPassword invokes fn while the decrypted value is live. The callback is
// the only API that can consume the password.
func (l *CredentialLease) WithPassword(fn func(string) error) error {
	if l == nil || fn == nil {
		return errors.New("credential lease: callback required")
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.closed || len(l.password) == 0 {
		return errors.New("credential lease: closed")
	}
	return fn(string(l.password))
}

func (l *CredentialLease) Close() {
	if l == nil {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	for i := range l.password {
		l.password[i] = 0
	}
	l.password = nil
	l.closed = true
}

// CredentialStore is the AES-256-GCM encrypted credential store backed by
// a JSON file in the browser data dir.
//
// The master key is 32 bytes (AES-256). OpenCredentialStore resolves it through a
// KeySource. Every operation reads the file under a lock, so a running server and
// the command line can share one store.
type CredentialStore struct {
	mu      sync.Mutex
	key     []byte
	path    string
	records map[string]*StoredCredential // keyed by ID
}

// NewCredentialStore creates a store at path with the given 32-byte master
// key. The file is created empty if it does not exist.
func NewCredentialStore(path string, key []byte) (*CredentialStore, error) {
	if len(key) != 32 {
		return nil, errors.New("credential store: key must be 32 bytes (AES-256)")
	}
	s := &CredentialStore{
		key:     append([]byte(nil), key...),
		path:    path,
		records: make(map[string]*StoredCredential),
	}
	return s, s.locked(func() error { return nil })
}

// DefaultCredentialPath returns the browser credentials file path.
func DefaultCredentialPath() string {
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return ""
	}
	return filepath.Join(home, ".artemis", "browser", "credentials.enc")
}

// locked runs fn on the current content of the file, which no other process
// changes meanwhile.
func (s *CredentialStore) locked(fn func() error) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return withFileLock(s.path+".lock", func() error {
		if err := s.load(); err != nil {
			return err
		}
		return fn()
	})
}

// withFileLock runs fn while no other process holds the lock file at path.
func withFileLock(path string, fn func() error) (err error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return fmt.Errorf("credential store: mkdir: %w", err)
	}
	lock, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0o600) // #nosec G304 -- lock file beside the credential store.
	if err != nil {
		return fmt.Errorf("credential store: lock: %w", err)
	}
	defer func() { err = errors.Join(err, lock.Close()) }()
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX); err != nil {
		return fmt.Errorf("credential store: lock: %w", err)
	}
	return fn()
}

func (s *CredentialStore) load() error {
	s.records = make(map[string]*StoredCredential)
	data, err := os.ReadFile(s.path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return fmt.Errorf("credential store: read: %w", err)
	}
	if len(data) == 0 {
		return nil
	}
	var records []*StoredCredential
	if err := json.Unmarshal(data, &records); err != nil {
		return fmt.Errorf("credential store: parse: %w", err)
	}
	for _, r := range records {
		s.records[r.ID] = r
	}
	return nil
}

func (s *CredentialStore) save() (returnErr error) {
	records := make([]*StoredCredential, 0, len(s.records))
	for _, r := range s.records {
		records = append(records, r)
	}
	sort.Slice(records, func(i, j int) bool { return records[i].ID < records[j].ID })
	data, err := json.MarshalIndent(records, "", "  ")
	if err != nil {
		return fmt.Errorf("credential store: marshal: %w", err)
	}
	dir := filepath.Dir(s.path)
	if dir == "" {
		dir = "."
	}
	if dir != "" {
		if mkdirErr := os.MkdirAll(dir, 0o700); mkdirErr != nil {
			return fmt.Errorf("credential store: mkdir: %w", mkdirErr)
		}
	}
	tmp, err := os.CreateTemp(dir, ".credentials-*.tmp")
	if err != nil {
		return fmt.Errorf("credential store: temp: %w", err)
	}
	name := tmp.Name()
	defer func() {
		if cleanupErr := removeTemporaryFile(name); cleanupErr != nil {
			returnErr = errors.Join(returnErr, cleanupErr)
		}
	}()
	if err := tmp.Chmod(0o600); err != nil {
		return closeTemporaryFile(tmp, err)
	}
	if _, err := tmp.Write(data); err != nil {
		return closeTemporaryFile(tmp, fmt.Errorf("credential store: write: %w", err))
	}
	if err := tmp.Sync(); err != nil {
		return closeTemporaryFile(tmp, err)
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(name, s.path); err != nil {
		return fmt.Errorf("credential store: replace: %w", err)
	}
	return nil
}

// credentialBinding ties a sealed password to its record, so that it cannot be
// moved to another profile, domain or user in the file.
func credentialBinding(r *StoredCredential) []byte {
	binding, _ := json.Marshal([]string{r.ID, r.ProfileName, r.Domain, r.Username})
	return binding
}

// encryptPassword seals the plaintext password with AES-256-GCM.
func (s *CredentialStore) encryptPassword(plaintext string, binding []byte) ([]byte, []byte, error) {
	if len(plaintext) == 0 {
		return nil, nil, errors.New("credential store: empty password")
	}
	block, err := aes.NewCipher(s.key)
	if err != nil {
		return nil, nil, fmt.Errorf("credential store: cipher: %w", err)
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, nil, fmt.Errorf("credential store: gcm: %w", err)
	}
	nonce := make([]byte, gcm.NonceSize())
	if _, err := io.ReadFull(rand.Reader, nonce); err != nil {
		return nil, nil, fmt.Errorf("credential store: nonce: %w", err)
	}
	ct := gcm.Seal(nil, nonce, []byte(plaintext), binding)
	return ct, nonce, nil
}

// decryptPassword opens an AES-256-GCM ciphertext.
func (s *CredentialStore) decryptPassword(r *StoredCredential, binding []byte) (string, error) {
	ct, nonce := r.Password, r.Nonce
	if len(ct) == 0 || len(nonce) == 0 {
		return "", errors.New("credential store: missing ciphertext or nonce")
	}
	block, err := aes.NewCipher(s.key)
	if err != nil {
		return "", fmt.Errorf("credential store: cipher: %w", err)
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return "", fmt.Errorf("credential store: gcm: %w", err)
	}
	pt, err := gcm.Open(nil, nonce, ct, binding)
	if err != nil {
		return "", fmt.Errorf("credential store: decrypt: %w", err)
	}
	return string(pt), nil
}

// StoreCredential encrypts and persists a new credential, returning its ID
// (API).
func (s *CredentialStore) StoreCredential(profileName, domain, username, password string, selectors LoginSelectors) (string, error) {
	if strings.TrimSpace(profileName) == "" || strings.TrimSpace(domain) == "" || strings.TrimSpace(username) == "" {
		return "", errors.New("credential store: profile, domain, username required")
	}
	id := uuid.NewString()
	now := time.Now().UTC()
	rec := &StoredCredential{
		ID:          id,
		ProfileName: profileName,
		Domain:      domain,
		Username:    username,
		Selectors:   selectors,
		CreatedAt:   now,
		LastUsedAt:  now,
	}
	var err error
	if rec.Password, rec.Nonce, err = s.encryptPassword(password, credentialBinding(rec)); err != nil {
		return "", err
	}
	if err := s.locked(func() error { s.records[id] = rec; return s.save() }); err != nil {
		return "", err
	}
	return id, nil
}

// find returns a copy of the newest credential for (profile, domain).
func (s *CredentialStore) find(profileName, domain string) (*StoredCredential, error) {
	var found *StoredCredential
	err := s.locked(func() error {
		for _, r := range s.records {
			if r.ProfileName == profileName && r.Domain == domain && (found == nil || r.CreatedAt.After(found.CreatedAt)) {
				found = r
			}
		}
		if found == nil {
			return errors.New("credential store: not found")
		}
		return nil
	})
	return found, err
}

// LoginSelectors returns how the login form of a stored credential is found.
func (s *CredentialStore) LoginSelectors(profileName, domain string) (LoginSelectors, error) {
	record, err := s.find(profileName, domain)
	if err != nil {
		return LoginSelectors{}, err
	}
	return record.Selectors, nil
}

// openAny opens a password that is bound to its record, or one of the earlier format
// that was not.
func (s *CredentialStore) openAny(r *StoredCredential) (password string, bound bool, err error) {
	if password, err = s.decryptPassword(r, credentialBinding(r)); err == nil {
		return password, true, nil
	}
	password, unboundErr := s.decryptPassword(r, nil)
	if unboundErr != nil {
		return "", false, err
	}
	return password, false, nil
}

// contents reports how many credentials the store holds and whether the key opens
// all of them.
func (s *CredentialStore) contents() (count int, err error) {
	err = s.locked(func() error {
		count = len(s.records)
		for _, r := range s.records {
			if _, _, err := s.openAny(r); err != nil {
				return err
			}
		}
		return nil
	})
	return count, err
}

// reseal seals every password under key and binds it to its record. The file changes
// only when all passwords open.
func (s *CredentialStore) reseal(key []byte) error {
	return s.locked(func() error {
		target := &CredentialStore{key: append([]byte(nil), key...)}
		changed := !bytes.Equal(key, s.key)
		for _, r := range s.records {
			password, bound, err := s.openAny(r)
			if err != nil {
				return err
			}
			changed = changed || !bound
			if r.Password, r.Nonce, err = target.encryptPassword(password, credentialBinding(r)); err != nil {
				return err
			}
		}
		if !changed || len(s.records) == 0 {
			return nil
		}
		return s.save()
	})
}

// GetCredential returns the decrypted credential for (profile, domain)
// (API).
func (s *CredentialStore) GetCredential(profileName, domain string) (*StoredCredential, string, error) {
	record, err := s.find(profileName, domain)
	if err != nil {
		return nil, "", err
	}
	password, err := s.decryptPassword(record, credentialBinding(record))
	if err != nil {
		return nil, "", err
	}
	return record, password, nil
}

// AcquireCredential decrypts one credential into a short-lived lease. The
// encrypted record remains the only persisted representation.
func (s *CredentialStore) AcquireCredential(profileName, domain string) (*CredentialLease, error) {
	record, password, err := s.GetCredential(profileName, domain)
	if err != nil {
		return nil, err
	}
	return &CredentialLease{record: *record, password: []byte(password)}, nil
}

// ListCredentials returns password-less summaries, optionally filtered by
// profile (API: NO password).
func (s *CredentialStore) ListCredentials(profileName string) ([]CredentialSummary, error) {
	out := []CredentialSummary{}
	err := s.locked(func() error {
		for _, r := range s.records {
			if profileName != "" && r.ProfileName != profileName {
				continue
			}
			out = append(out, CredentialSummary{
				ID:          r.ID,
				ProfileName: r.ProfileName,
				Domain:      r.Domain,
				Username:    r.Username,
				CreatedAt:   r.CreatedAt,
				LastUsedAt:  r.LastUsedAt,
				LastLoginOK: r.LastLoginOK,
			})
		}
		return nil
	})
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out, err
}

// DeleteCredential removes a credential by ID (API).
func (s *CredentialStore) DeleteCredential(id string) error {
	return s.locked(func() error {
		if _, ok := s.records[id]; !ok {
			return errors.New("credential store: not found")
		}
		delete(s.records, id)
		return s.save()
	})
}

// UpdateLastUsed marks a credential as used at now, auto on login success
// (API).
func (s *CredentialStore) UpdateLastUsed(id string, loginOK bool) error {
	return s.locked(func() error {
		r, ok := s.records[id]
		if !ok {
			return errors.New("credential store: not found")
		}
		r.LastUsedAt, r.LastLoginOK = time.Now().UTC(), loginOK
		return s.save()
	})
}

// DecryptPassword exposes the decrypted password for a record (used by
// auto-login; never logged).
func (s *CredentialStore) DecryptPassword(r *StoredCredential) (string, error) {
	return s.decryptPassword(r, credentialBinding(r))
}
