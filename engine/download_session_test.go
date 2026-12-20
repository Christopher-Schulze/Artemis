package engine

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/Christopher-Schulze/Artemis/network"
)

func TestDownloadSameNameIsolatedBySession(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain")
		writeTestBody(t, w, r.URL.Path)
	}))
	defer srv.Close()
	ingress := &recordingDownloadIngress{}
	cfg := testConfig(srv)
	cfg.DownloadRoot = t.TempDir()
	cfg.DownloadIngress = ingress
	cfg.RequireDownloadIngress = true
	eng, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer closeTestResource(t, "engine", eng.Close)
	const name = "report.txt"
	for _, session := range []string{"alpha", "beta"} {
		ctx := network.WithSessionID(t.Context(), session)
		receipt, err := eng.Download(ctx, srv.URL+"/"+session, name)
		if err != nil {
			t.Fatal(err)
		}
		body := "/" + session
		if receipt == nil || receipt.Filename != name || receipt.Size != int64(len(body)) || receipt.SHA256 != fmt.Sprintf("%x", sha256.Sum256([]byte(body))) {
			t.Fatalf("invalid receipt for %s: %+v", session, receipt)
		}
		if ingress.sessionID != session || ingress.filename != name || string(ingress.content) != body {
			t.Fatalf("wrong ingress: %+v", ingress)
		}
		expected, err := filepath.EvalSymlinks(filepath.Join(cfg.DownloadRoot, session, "downloads", name))
		if err != nil || receipt.Path != expected {
			t.Fatalf("receipt path %q, want %q (%v)", receipt.Path, expected, err)
		}
	}
	for _, session := range []string{"alpha", "beta"} {
		path := filepath.Join(cfg.DownloadRoot, session, "downloads", name)
		content, err := os.ReadFile(path)
		if err != nil || string(content) != "/"+session {
			t.Fatalf("session %s content=%q err=%v", session, content, err)
		}
	}
}

func TestInterruptedDownloadHasNoReceipt(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", "8192")
		writeTestBody(t, w, "partial")
		if err := http.NewResponseController(w).Flush(); err != nil {
			t.Errorf("flush: %v", err)
		}
		cancel()
	}))
	defer srv.Close()
	ingress := &recordingDownloadIngress{}
	cfg := testConfig(srv)
	cfg.DownloadRoot = t.TempDir()
	cfg.SessionID = "interrupted"
	cfg.DownloadIngress = ingress
	cfg.RequireDownloadIngress = true
	eng, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer closeTestResource(t, "engine", eng.Close)
	receipt, err := eng.Download(ctx, srv.URL, "report.txt")
	if err == nil || !errors.Is(ctx.Err(), context.Canceled) || receipt != nil || ingress.sessionID != "" {
		t.Fatalf("interrupted transfer: receipt=%+v err=%v context=%v ingress=%+v", receipt, err, ctx.Err(), ingress)
	}
	files, err := os.ReadDir(filepath.Join(cfg.DownloadRoot, cfg.SessionID, "downloads"))
	if err != nil && !errors.Is(err, os.ErrNotExist) || len(files) != 0 {
		t.Fatalf("unexpected files %v (%v)", files, err)
	}
}
