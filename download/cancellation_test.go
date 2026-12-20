package download

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

type cancelingReservation struct {
	cancel   context.CancelFunc
	released string
	admitted string
}

func (r *cancelingReservation) Admit(ctx context.Context, id, owner string, spec StorageReservationSpec) (AdmissionResult, error) {
	if err := ctx.Err(); err != nil {
		return AdmissionResult{}, err
	}
	r.admitted = id
	r.cancel()
	return AdmissionResult{Admitted: true}, nil
}

func (r *cancelingReservation) Release(ctx context.Context, id string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if r.released != "" {
		return errors.New("duplicate reservation release")
	}
	r.released = id
	return nil
}

func TestCanceledStagePreservesExistingDownload(t *testing.T) {
	manager := newTestManager(t, 64, 1024, []string{"text/plain"})
	existing, err := manager.Store("proof.txt", "text/plain", []byte("original"))
	if err != nil {
		t.Fatal(err)
	}
	stage, err := manager.NewBrowserStage()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(stage.Directory(), existing.Filename), []byte("new"), 0o600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if receipt, err := stage.AdoptContext(ctx, existing.Filename, "text/plain"); receipt != nil || !errors.Is(err, context.Canceled) {
		t.Fatalf("adoption returned %+v, %v", receipt, err)
	}
	if err := stage.Close(); err != nil {
		t.Fatal(err)
	}
	if data, err := os.ReadFile(existing.Path); err != nil || string(data) != "original" {
		t.Fatalf("previous download changed: %q, %v", data, err)
	}
}

func TestDownloadCancellationBeforeCommit(t *testing.T) {
	for _, mode := range []string{"store", "stage", "adopt"} {
		for _, when := range []string{"before", "admission"} {
			t.Run(mode+"/"+when, func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				manager := newTestManager(t, 64, 1024, []string{"text/plain"})
				authority := &cancelingReservation{cancel: cancel}
				if when == "before" {
					cancel()
				} else {
					manager.reservation = authority
				}
				const name = "proof.txt"
				data := []byte("verified bytes")
				var receipt *Download
				var err error
				switch mode {
				case "store":
					receipt, err = manager.StoreContext(ctx, name, "text/plain", data)
				case "stage":
					stage, stageErr := manager.NewBrowserStage()
					if stageErr != nil {
						t.Fatal(stageErr)
					}
					if writeErr := os.WriteFile(filepath.Join(stage.Directory(), name), data, 0600); writeErr != nil {
						t.Fatal(writeErr)
					}
					receipt, err = stage.AdoptContext(ctx, name, "text/plain")
					if closeErr := stage.Close(); closeErr != nil {
						t.Fatal(closeErr)
					}
					if _, statErr := os.Stat(stage.Directory()); !errors.Is(statErr, os.ErrNotExist) {
						t.Fatalf("stage remained: %v", statErr)
					}
				case "adopt":
					target := filepath.Join(manager.Directory(), name)
					if writeErr := os.WriteFile(target, data, 0600); writeErr != nil {
						t.Fatal(writeErr)
					}
					receipt, err = manager.AdoptContext(ctx, target, "text/plain")
				}
				if receipt != nil || !errors.Is(err, context.Canceled) {
					t.Fatalf("canceled transfer returned %+v, %v", receipt, err)
				}
				if when == "admission" && (authority.admitted == "" || authority.released != authority.admitted) {
					t.Fatalf("release=%q admission=%q", authority.released, authority.admitted)
				}
				assertDirectoryEmpty(t, manager.Directory())
				manager.reservation = nil
				if _, err := manager.StoreContext(t.Context(), name, "text/plain", data); err != nil {
					t.Fatal(err)
				}
			})
		}
	}
}
