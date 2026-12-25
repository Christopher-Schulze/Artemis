package profile

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// secretTool answers like the secret store of an operating system.
type secretTool struct {
	entry  string
	denied bool
	args   []string
}

func (s *secretTool) run(_ context.Context, stdin, name string, args ...string) (string, int, error) {
	s.args = append(s.args, name+" "+strings.Join(args, " "))
	if s.denied {
		return "", 1, errors.New(name + ": exit 1: the store is locked")
	}
	switch {
	case name == "security" && args[0] == "-i":
		if s.entry != "" {
			return "", 45, errors.New("security: exit 45: already exists")
		}
		fields := strings.Fields(stdin)
		s.entry = fields[len(fields)-1]
	case name == "secret-tool" && args[0] == "store":
		s.entry = stdin
	case s.entry == "" && name == "security":
		return "", keychainNotFound, errors.New("security: exit 44: not found")
	case s.entry == "":
		return "", 1, errors.New("secret-tool: exit 1: ")
	}
	return s.entry + "\n", 0, nil
}

func TestCredentialKeyComesFromTheSystemSecretStore(t *testing.T) {
	for _, name := range []string{KeySourceKeychain, KeySourceSecretTool} {
		tool, path := &secretTool{}, filepath.Join(t.TempDir(), "credentials.enc")
		source := platformKeySource{name, tool.run}
		store, health, err := OpenCredentialStore(t.Context(), path, source)
		if err != nil || !health.Approved || health.Degraded || health.Source != name {
			t.Fatalf("%s: %+v, %v", name, health, err)
		}
		if _, err := store.StoreCredential("work", "example.com", "ada", "s3cret", LoginSelectors{}); err != nil {
			t.Fatal(err)
		}
		if raw, err := os.ReadFile(path); err != nil || strings.Contains(string(raw), "s3cret") {
			t.Fatalf("%s: the file holds the password: %v", name, err)
		}
		if len(tool.entry) != 64 || strings.Contains(strings.Join(tool.args, "\n"), tool.entry) {
			t.Fatalf("%s: the key is visible in the arguments %q", name, tool.args)
		}
		again, _, err := OpenCredentialStore(t.Context(), path, source)
		if err != nil {
			t.Fatal(err)
		}
		if _, password, err := again.GetCredential("work", "example.com"); err != nil || password != "s3cret" {
			t.Fatalf("%s: %q, %v", name, password, err)
		}
	}
}

func TestCredentialStoreStaysClosedWithoutAnApprovedKey(t *testing.T) {
	path := filepath.Join(t.TempDir(), "credentials.enc")
	tool := &secretTool{}
	source := platformKeySource{KeySourceKeychain, tool.run}
	store, _, err := OpenCredentialStore(t.Context(), path, source)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.StoreCredential("work", "example.com", "ada", "s3cret", LoginSelectors{}); err != nil {
		t.Fatal(err)
	}
	key := tool.entry
	for name, broken := range map[string]*secretTool{
		"denied access": {denied: true, entry: key}, "missing key": {}, "malformed key": {entry: "abc"},
		"another key": {entry: strings.Repeat("0", 64)},
	} {
		before := broken.entry
		store, health, err := OpenCredentialStore(t.Context(), path, platformKeySource{KeySourceKeychain, broken.run})
		if err == nil || store != nil || health.Approved || health.Reason == "" || broken.entry != before {
			t.Fatalf("%s: store %v, health %+v, entry %q, %v", name, store, health, broken.entry, err)
		}
	}
	if entries, err := os.ReadDir(filepath.Dir(path)); err != nil || len(entries) != 3 {
		t.Fatalf("a key file appeared: %v, %v", entries, err)
	}
}

func TestCredentialKeyFileMustBePrivateAndIsDegraded(t *testing.T) {
	dir := t.TempDir()
	path, keyFile := filepath.Join(dir, "credentials.enc"), filepath.Join(dir, "dev.key")
	if _, health, err := OpenCredentialStore(t.Context(), path, FileKeySource(keyFile)); err != nil || !health.Approved || !health.Degraded || health.Reason == "" {
		t.Fatalf("%+v, %v", health, err)
	}
	if info, err := os.Stat(keyFile); err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("key file %v, %v", info, err)
	}
	link := filepath.Join(dir, "link.key")
	if err := os.Symlink(keyFile, link); err != nil {
		t.Fatal(err)
	}
	if _, _, err := OpenCredentialStore(t.Context(), path, FileKeySource(link)); err == nil {
		t.Fatal("a linked key file was accepted")
	}
	if err := os.Chmod(keyFile, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, health, err := OpenCredentialStore(t.Context(), path, FileKeySource(keyFile)); err == nil || health.Approved {
		t.Fatalf("a readable key file was accepted: %+v", health)
	}
}

func TestLegacyCredentialKeyMovesIntoTheSecretStore(t *testing.T) {
	legacyKey := strings.Repeat("ab", 32)
	for name, test := range map[string]struct {
		tool  *secretTool
		moved bool
	}{
		"empty store": {&secretTool{}, true}, "same key": {&secretTool{entry: legacyKey}, true},
		"denied store": {&secretTool{denied: true}, false}, "other key": {&secretTool{entry: strings.Repeat("cd", 32)}, true},
	} {
		dir := t.TempDir()
		legacy, path := filepath.Join(dir, ".encryption-key"), filepath.Join(dir, "credentials.enc")
		old, err := NewCredentialStore(path, bytes.Repeat([]byte{0xab}, 32))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := old.StoreCredential("work", "example.com", "ada", "s3cret", LoginSelectors{}); err != nil {
			t.Fatal(err)
		}
		unbind(t, old)
		stale := filepath.Join(dir, ".master-key")
		if err := os.WriteFile(stale, []byte(strings.Repeat("ef", 32)), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(legacy, []byte(legacyKey+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		before := test.tool.entry
		store, _, err := OpenCredentialStore(t.Context(), path, platformKeySource{KeySourceKeychain, test.tool.run})
		_, statErr := os.Stat(legacy)
		if (err == nil) != test.moved || os.IsNotExist(statErr) != test.moved {
			t.Fatalf("%s: open %v, legacy file %v", name, err, statErr)
		}
		if _, err := os.Stat(stale); err != nil {
			t.Fatalf("%s: a key that opens nothing was erased: %v", name, err)
		}
		if !test.moved {
			continue
		}
		if want := cmp.Or(before, legacyKey); test.tool.entry != want {
			t.Fatalf("%s: the secret store holds %q", name, test.tool.entry)
		}
		if _, password, err := store.GetCredential("work", "example.com"); err != nil || password != "s3cret" {
			t.Fatalf("%s: the credential opens as %q, %v", name, password, err)
		}
	}
}

// unbind rewrites the credentials in the earlier format, which was not bound to the
// record.
func unbind(t *testing.T, store *CredentialStore) {
	t.Helper()
	if err := store.locked(func() error {
		for _, record := range store.records {
			password, err := store.DecryptPassword(record)
			if err != nil {
				return err
			}
			if record.Password, record.Nonce, err = store.encryptPassword(password, nil); err != nil {
				return err
			}
		}
		return store.save()
	}); err != nil {
		t.Fatal(err)
	}
}

// A sealed password belongs to its record: in the file it cannot be moved to
// another domain. Two open stores see each other's changes.
func TestSealedCredentialsStayWithTheirRecord(t *testing.T) {
	path, key := filepath.Join(t.TempDir(), "credentials.enc"), []byte(strings.Repeat("k", 32))
	first, err := NewCredentialStore(path, key)
	if err != nil {
		t.Fatal(err)
	}
	second, err := NewCredentialStore(path, key)
	if err != nil {
		t.Fatal(err)
	}
	id, err := first.StoreCredential("work", "bank.example", "ada", "s3cret", LoginSelectors{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := second.StoreCredential("work", "shop.example", "ada", "other", LoginSelectors{}); err != nil {
		t.Fatal(err)
	}
	if err := first.UpdateLastUsed(id, true); err != nil || len(listCredentials(t, first, "work")) != 2 {
		t.Fatalf("a store lost the change of the other: %v", err)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var records []map[string]any
	if err := json.Unmarshal(raw, &records); err != nil {
		t.Fatal(err)
	}
	for _, record := range records {
		if record["id"] == id {
			record["domain"] = "evil.example"
		}
	}
	if raw, err = json.Marshal(records); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, password, err := first.GetCredential("work", "evil.example"); err == nil {
		t.Fatalf("a moved password opened as %q", password)
	}
}

func TestBrowserSessionLeaseAllowsOneMatchingEffectInTime(t *testing.T) {
	now := time.Now()
	scope := BrowserSessionScope{ProfileRef: "work", CallerUserRef: "ada", Domain: "example.com", PurposeRef: "mail", OperationClass: OperationSubmit, AuthorityRef: AuthorityCurrentUserTurn, SessionStateHash: SessionStateHash("p1", "https://example.com/login")}
	issue := func() *BrowserSessionLease {
		lease, err := NewBrowserSessionLease(scope, now)
		if err != nil {
			t.Fatal(err)
		}
		return lease
	}
	lease := issue()
	if err := lease.Consume(scope, now.Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	if err := lease.Consume(scope, now.Add(time.Second)); !errors.Is(err, ErrSessionLease) {
		t.Fatalf("a lease worked twice: %v", err)
	}
	if err := issue().Consume(scope, now.Add(SessionLeaseTTL)); !errors.Is(err, ErrSessionLease) {
		t.Fatalf("an expired lease worked: %v", err)
	}
	other := scope
	other.SessionStateHash = SessionStateHash("p1", "https://example.com/other")
	if err := issue().Consume(other, now); !errors.Is(err, ErrSessionLease) {
		t.Fatalf("a lease worked on another page state: %v", err)
	}
	scope.PurposeRef = " "
	if _, err := NewBrowserSessionLease(scope, now); err == nil {
		t.Fatal("a lease without a purpose was issued")
	}
}
