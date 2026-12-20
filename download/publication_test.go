package download

import (
	"context"
	"errors"
	"os"
	"testing"
)

func TestDownloadPublicationCancellationCleansOwnedFile(t *testing.T) {
	m := newTestManager(t, 64, 1024, []string{"text/plain"})
	target, err := m.ResolveTarget("test.txt")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	calls := 0
	got, err := m.StoreAndPublish(ctx, "test.txt", "text/plain", []byte("body"), func() error {
		calls++
		if size, err := m.DiskUsage(); err != nil || size != 4 {
			t.Fatalf("usage=%d err=%v", size, err)
		}
		cancel()
		return nil
	})
	if calls != 1 || got != nil || !errors.Is(err, context.Canceled) {
		t.Fatalf("calls=%d got=%v err=%v", calls, got, err)
	}
	if _, err := os.Lstat(target); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("canceled publication cleanup: %v", err)
	}
}
