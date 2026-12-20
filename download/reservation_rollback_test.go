package download

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

type failedRelease struct {
	failure  error
	admitted string
	releases int
	replace  func()
}

func (r *failedRelease) Admit(ctx context.Context, id, owner string, spec StorageReservationSpec) (AdmissionResult, error) {
	if ctx.Err() != nil || owner == "" || id == "" || spec.EstimatedBytes <= 0 {
		return AdmissionResult{}, errors.New("invalid admission")
	}
	r.admitted = id
	return AdmissionResult{Admitted: true}, nil
}

func (r *failedRelease) Release(ctx context.Context, id string) error {
	r.releases++
	if ctx.Err() != nil || id != r.admitted || id == "" {
		return errors.New("wrong release")
	}
	if r.replace != nil {
		r.replace()
	}
	return r.failure
}

func TestDownloadReservationFailureRollsBackOwnedFile(t *testing.T) {
	for _, mode := range []string{"store", "stage", "adopt"} {
		for _, swap := range []bool{false, true} {
			name := mode
			if swap {
				name += "/replacement"
			}
			t.Run(name, func(t *testing.T) {
				manager := newTestManager(t, 64, 1024, []string{"text/plain"})
				authority := &failedRelease{failure: errors.New("release rejected")}
				manager.reservation = authority
				const filename = "report.txt"
				target := filepath.Join(manager.Directory(), filename)
				if swap {
					replacement := filepath.Join(t.TempDir(), filename)
					if err := os.WriteFile(replacement, []byte("replacement"), 0600); err != nil {
						t.Fatal(err)
					}
					authority.replace = func() {
						if err := os.Rename(replacement, target); err != nil {
							t.Fatal(err)
						}
					}
				}
				data := []byte("download")
				var result *Download
				var err error
				switch mode {
				case "store":
					result, err = manager.StoreContext(t.Context(), filename, "text/plain", data)
				case "stage":
					stage, createErr := manager.NewBrowserStage()
					if createErr != nil {
						t.Fatal(createErr)
					}
					if writeErr := os.WriteFile(filepath.Join(stage.Directory(), filename), data, 0600); writeErr != nil {
						t.Fatal(writeErr)
					}
					result, err = stage.AdoptContext(t.Context(), filename, "text/plain")
					if closeErr := stage.Close(); closeErr != nil {
						t.Fatal(closeErr)
					}
				case "adopt":
					if writeErr := os.WriteFile(target, data, 0600); writeErr != nil {
						t.Fatal(writeErr)
					}
					result, err = manager.AdoptContext(t.Context(), target, "text/plain")
				}
				if result != nil || !errors.Is(err, authority.failure) || authority.releases != 1 {
					t.Errorf("receipt=%+v err=%v releases=%d", result, err, authority.releases)
				}
				if !swap {
					assertDirectoryEmpty(t, manager.Directory())
					return
				}
				if b, err := os.ReadFile(target); err != nil || string(b) != "replacement" {
					t.Fatalf("replacement lost: %q, %v", b, err)
				}
			})
		}
	}
}

func TestDownloadReplacementCannotReceiveReceipt(t *testing.T) {
	manager := newTestManager(t, 64, 1024, []string{"text/plain"})
	const name = "report.txt"
	replacement := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(replacement, []byte("different"), 0o600); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(manager.Directory(), name)
	manager.reservation = &failedRelease{replace: func() {
		if err := os.Rename(replacement, target); err != nil {
			t.Fatal(err)
		}
	}}
	if receipt, err := manager.StoreContext(t.Context(), name, "text/plain", []byte("original")); receipt != nil || err == nil {
		t.Fatalf("replaced target accepted: %+v %v", receipt, err)
	}
	if b, err := os.ReadFile(target); err != nil || string(b) != "different" {
		t.Fatalf("replacement lost: %q, %v", b, err)
	}
}

func TestDownloadRejectsUnownedTargets(t *testing.T) {
	manager := newTestManager(t, 64, 1024, []string{"text/plain"})
	dir := filepath.Join(manager.Directory(), "folder")
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	if _, err := manager.ResolveTarget(filepath.Join(dir, "other.txt")); err == nil {
		t.Fatal("nested target accepted")
	}
	for _, target := range []string{dir, filepath.Join(manager.Directory(), "alias")} {
		if target != dir {
			if err := os.Symlink(dir, target); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := manager.AdoptContext(t.Context(), target, ""); err == nil {
			t.Fatal("accepted non-regular file")
		}
		if _, err := os.Lstat(target); err != nil {
			t.Fatalf("unowned target removed: %v", err)
		}
	}
}
