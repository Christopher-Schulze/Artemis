package engine

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

type replacingDownloadIngress struct {
	path   string
	reject bool
}

func (r replacingDownloadIngress) PublishDownload(context.Context, string, string, string, []byte) error {
	if err := os.Rename(r.path, r.path+".original"); err != nil {
		return err
	}
	if err := os.WriteFile(r.path, []byte("replacement"), 0600); err != nil {
		return err
	}
	if r.reject {
		return errors.New("publication rejected")
	}
	return nil
}

func TestPageDownloadPreservesReplacementDuringIngress(t *testing.T) {
	for _, reject := range []bool{false, true} {
		root := t.TempDir()
		path := filepath.Join(root, "owner", "downloads", "file.txt")
		eng, err := New(Config{DownloadRoot: root, SessionID: "owner", DownloadIngress: replacingDownloadIngress{path, reject}, RequireDownloadIngress: true})
		if err != nil {
			t.Fatal(err)
		}
		defer closeTestResource(t, "engine", eng.Close)
		got, err := eng.storePageDownload("owner", "file.txt", "text/plain", []byte("original"))
		if got != nil || err == nil {
			t.Errorf("receipt=%v err=%v", got, err)
		}
		if data, err := os.ReadFile(path); err != nil || string(data) != "replacement" {
			t.Fatalf("changed file lost: %q, %v", data, err)
		}
	}
}
