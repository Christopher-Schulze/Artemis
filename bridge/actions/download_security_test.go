package actions

import (
	"context"
	"strings"
	"testing"

	bridgeobserve "github.com/Christopher-Schulze/Artemis/bridge/observe"
)

func TestDownloadRequestRejectsCallerControlledDirectory(t *testing.T) {
	err := ValidateRequest(Request{Kind: KindDownload, Ref: "e1", DownloadDir: "/tmp/unowned"})
	if err == nil || !strings.Contains(err.Error(), "forbidden") {
		t.Fatalf("error=%v", err)
	}
	if err := ValidateRequest(Request{Kind: KindDownload, Ref: "e1"}); err != nil {
		t.Fatalf("owned download request rejected: %v", err)
	}
}

func TestDownloadRequiresInjectedManager(t *testing.T) {
	runtime := &Runtime{}
	if _, err := runtime.downloadManager(); err == nil || !strings.Contains(err.Error(), "download manager required") {
		t.Fatalf("missing download manager err=%v", err)
	}
	outcome := runtime.download(context.Background(), bridgeobserve.Node{}, Request{Kind: KindDownload}, Evidence{})
	if outcome.Success || outcome.Failure != FailureValidation || !strings.Contains(outcome.Error, "download manager required") {
		t.Fatalf("ungoverned download outcome=%+v", outcome)
	}
}
