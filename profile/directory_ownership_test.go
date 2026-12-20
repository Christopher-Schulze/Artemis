package profile

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestProfileDirectoryRejectsAlias(t *testing.T) {
	root := t.TempDir()
	manager := NewProfileManager(root, nil)
	outside := t.TempDir()
	if err := os.Symlink(outside, filepath.Join(root, "owner")); err != nil {
		t.Fatal(err)
	}
	if err := manager.Create(&BrowserProfile{Name: "alpha", OwnerUserRef: "owner"}); err == nil {
		t.Fatal("owner link accepted")
	}
	if files, err := os.ReadDir(outside); err != nil || len(files) != 0 {
		t.Fatalf("outside tree changed: %v %v", files, err)
	}
	if err := manager.Create(&BrowserProfile{Name: "alpha", OwnerUserRef: "other", DataDir: outside}); err == nil {
		t.Fatal("arbitrary directory accepted")
	}
}

func TestProfileDirectoryRollbackOnlyOwnsEmptyLeaf(t *testing.T) {
	for _, mode := range []string{"existing", "replaced", "nonempty", "link"} {
		t.Run(mode, func(t *testing.T) {
			root := t.TempDir()
			path := filepath.Join(root, "profile")
			if mode == "link" {
				if err := os.Symlink(t.TempDir(), path); err != nil {
					t.Fatal(err)
				}
				if _, err := prepareProfileDirectory(root, path); err == nil {
					t.Fatal("symbolic leaf accepted")
				}
				return
			}
			dir, err := prepareProfileDirectory(root, path)
			if err != nil || !dir.created || dir.identity.Mode().Perm() != 0o700 {
				t.Fatalf("private leaf: %+v %v", dir, err)
			}
			switch mode {
			case "existing":
				dir, err = prepareProfileDirectory(root, path)
				if err != nil || dir.created {
					t.Fatalf("second caller gained ownership: %+v %v", dir, err)
				}
			case "replaced":
				if err := os.Rename(path, path+".original"); err != nil {
					t.Fatal(err)
				}
				if err := os.Mkdir(path, 0o700); err != nil {
					t.Fatal(err)
				}
			case "nonempty":
				if err := os.WriteFile(filepath.Join(path, "Cookies"), []byte("state"), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			if err := dir.removeOwned(false); (err == nil) != (mode == "existing") {
				t.Fatalf("unexpected rollback: %v", err)
			}
			if info, err := os.Stat(path); err != nil || !info.IsDir() {
				t.Fatalf("directory lost: %v", err)
			}
		})
	}
}

func TestRuntimeDirectoryEphemeralIsolation(t *testing.T) {
	root := t.TempDir()
	manager, err := NewRuntimeManager(root)
	if err != nil {
		t.Fatal(err)
	}
	req := OpenSessionRequest{Class: ProfileEphemeral, OwnerUserRef: "owner", ProfileID: "alpha"}
	first, err := manager.Open(t.Context(), req)
	if err != nil {
		t.Fatal(err)
	}
	second, err := manager.Open(t.Context(), req)
	if err != nil || first.DataDir == second.DataDir {
		t.Fatalf("shared ephemeral state: %v %v", second, err)
	}
	req.DataDir = second.DataDir
	if _, err := manager.Open(t.Context(), req); err == nil {
		t.Fatal("accepted another session's ephemeral directory")
	}
	if err := os.Rename(first.DataDir, first.DataDir+".old"); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(first.DataDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := manager.Close(t.Context(), first.ID, "owner"); err == nil {
		t.Fatal("closed a replacement directory")
	}
	if _, err := os.Stat(first.DataDir); err != nil {
		t.Fatal(err)
	}
	if err := manager.Close(t.Context(), second.ID, "owner"); err != nil {
		t.Fatal(err)
	}
}

func TestRuntimeDirectoryPreservesReplacedLock(t *testing.T) {
	root := t.TempDir()
	m, err := NewRuntimeManager(root)
	if err != nil {
		t.Fatal(err)
	}
	session, err := m.Open(t.Context(), OpenSessionRequest{ProfileID: "shared", OwnerUserRef: "owner", Class: ProfilePersistent})
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(root, "locks", "shared.lock")
	if err := os.Rename(path, path+".old"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("other"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := m.Close(t.Context(), session.ID, "owner"); err == nil {
		t.Fatal("lock replacement went unreported")
	}
	if data, err := os.ReadFile(path); err != nil || string(data) != "other" {
		t.Fatalf("replacement lost: %q, %v", data, err)
	}
}

func TestRuntimeDirectoryAndLockOwnership(t *testing.T) {
	for _, mode := range []string{"failure", "close", "expire", "stale close"} {
		t.Run(mode, func(t *testing.T) {
			root := t.TempDir()
			m, err := NewRuntimeManager(root)
			if err != nil {
				t.Fatal(err)
			}
			now := time.Now()
			m.now = func() time.Time { return now }
			req := OpenSessionRequest{ProfileID: "shared", OwnerUserRef: "owner", Class: ProfilePersistent}
			first, err := m.Open(t.Context(), req)
			if err != nil {
				t.Fatal(err)
			}
			if mode == "stale close" {
				if err := m.Close(t.Context(), first.ID, "owner"); err != nil {
					t.Fatal(err)
				}
				previous := first
				first, err = m.Open(t.Context(), req)
				if err != nil {
					t.Fatal(err)
				}
				if err := m.Close(t.Context(), previous.ID, "owner"); err != nil && !isRuntimeClass(err, FailureConflict) {
					t.Fatal(err)
				}
			} else {
				scratch := req
				scratch.Class = ProfileEphemeral
				scratch.Lifetime = time.Second
				if mode == "failure" {
					scratch.DataDir = filepath.Join(root, "..", "outside")
					if _, err := m.Open(t.Context(), scratch); err == nil {
						t.Fatal("invalid ephemeral path accepted")
					}
				} else {
					session, err := m.Open(t.Context(), scratch)
					if err != nil {
						t.Fatal(err)
					}
					if mode == "close" {
						if err := m.Close(t.Context(), session.ID, "owner"); err != nil {
							t.Fatal(err)
						}
					} else {
						now = now.Add(2 * time.Second)
						if _, err := m.Expire(t.Context()); err != nil {
							t.Fatal(err)
						}
					}
				}
			}
			if _, err := m.Open(t.Context(), req); !isRuntimeClass(err, FailureConflict) {
				t.Fatalf("lost lock: %v", err)
			}
			if err := m.Close(t.Context(), first.ID, "owner"); err != nil {
				t.Fatal(err)
			}
		})
	}
}
