package profile

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestProfileManagerCreateRollsBackDataDirOnPersistFailure(t *testing.T) {
	root := t.TempDir()
	manager := NewProfileManager(root, nil)
	if err := manager.Err(); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(root, "profiles.json"), 0o700); err != nil {
		t.Fatal(err)
	}
	profile := &BrowserProfile{Name: "rollback", OwnerUserRef: "owner"}
	if err := manager.Create(profile); err == nil {
		t.Fatal("persistence failure was not reported")
	}
	if _, err := manager.Get("rollback", "owner"); err == nil {
		t.Fatal("failed create remained visible")
	}
	if _, err := os.Stat(profile.DataDir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("failed create retained data dir: %v", err)
	}
}

func TestProfileManagerMutationsRollBackOnPersistFailure(t *testing.T) {
	root := t.TempDir()
	manager := NewProfileManager(root, nil)
	if err := manager.Err(); err != nil {
		t.Fatal(err)
	}
	if err := manager.Create(&BrowserProfile{Name: "first", OwnerUserRef: "owner"}); err != nil {
		t.Fatal(err)
	}
	if err := manager.Create(&BrowserProfile{Name: "second", OwnerUserRef: "owner"}); err != nil {
		t.Fatal(err)
	}
	if _, err := manager.SwitchProfile("first", "owner"); err != nil {
		t.Fatal(err)
	}
	metadata := filepath.Join(root, "profiles.json")
	if err := os.Remove(metadata); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(metadata, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := manager.Delete("first", "owner"); err == nil {
		t.Fatal("delete persistence failure was not reported")
	}
	if _, err := manager.Get("first", "owner"); err != nil {
		t.Fatalf("failed delete lost profile: %v", err)
	}
	if _, err := manager.SwitchProfile("second", "owner"); err == nil {
		t.Fatal("switch persistence failure was not reported")
	}
	first, err := manager.Get("first", "owner")
	if err != nil {
		t.Fatal(err)
	}
	second, err := manager.Get("second", "owner")
	if err != nil {
		t.Fatal(err)
	}
	if !first.IsActive || second.IsActive {
		t.Fatalf("failed switch changed active state: first=%v second=%v", first.IsActive, second.IsActive)
	}
}

func TestRuntimeManagerOpenRollsBackDataDirAndLockOnPersistFailure(t *testing.T) {
	root := t.TempDir()
	manager, err := NewRuntimeManager(root)
	if err != nil {
		t.Fatal(err)
	}
	manifest := filepath.Join(root, "sessions.json")
	if err := os.Mkdir(manifest, 0o700); err != nil {
		t.Fatal(err)
	}
	request := OpenSessionRequest{ProfileID: "persist-fail", OwnerUserRef: "owner", Class: ProfilePersistent}
	if _, err := manager.Open(context.Background(), request); err == nil {
		t.Fatal("persistence failure was not reported")
	}
	if len(manager.List("owner")) != 0 {
		t.Fatal("failed open remained visible")
	}
	dataDir := filepath.Join(root, "persistent", "persist-fail")
	if _, err := os.Stat(dataDir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("failed open retained data dir: %v", err)
	}
	lockPath := filepath.Join(root, "locks", "persist-fail.lock")
	if _, err := os.Stat(lockPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("failed open retained profile lock: %v", err)
	}
	if err := os.Remove(manifest); err != nil {
		t.Fatal(err)
	}
	session, err := manager.Open(context.Background(), request)
	if err != nil || session == nil {
		t.Fatalf("retry after failed persistence was blocked: session=%+v err=%v", session, err)
	}
}

func TestCredentialStoreMutationsRollBackOnPersistFailure(t *testing.T) {
	dir := t.TempDir()
	key := make([]byte, 32)
	for i := range key {
		key[i] = byte(i + 1)
	}
	store, err := NewCredentialStore(filepath.Join(dir, "credentials.enc"), key)
	if err != nil {
		t.Fatal(err)
	}
	id, err := store.StoreCredential("profile", "example.com", "user", "secret", LoginSelectors{})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })
	if _, err := store.StoreCredential("profile", "other.example", "user", "secret", LoginSelectors{}); err == nil {
		t.Fatal("store persistence failure was not reported")
	}
	if len(listCredentials(t, store, "profile")) != 1 {
		t.Fatal("failed store remained visible")
	}
	if err := store.DeleteCredential(id); err == nil {
		t.Fatal("delete persistence failure was not reported")
	}
	if len(listCredentials(t, store, "profile")) != 1 {
		t.Fatal("failed delete lost the credential")
	}
	if err := store.UpdateLastUsed(id, true); err == nil {
		t.Fatal("update persistence failure was not reported")
	}
	record, password, err := store.GetCredential("profile", "example.com")
	if err != nil || password != "secret" || record.LastLoginOK {
		t.Fatalf("failed update changed credential: record=%+v password=%q err=%v", record, password, err)
	}
}
