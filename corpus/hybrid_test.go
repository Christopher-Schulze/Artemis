package corpus

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/Christopher-Schulze/Artemis/process"
)

func TestRunHybridRejectsChangedSourceForeignRunnerAndMissingOwner(t *testing.T) {
	manifests, data, err := DefaultAssets("hybrid")
	if err != nil {
		t.Fatal(err)
	}
	changed := append([]byte{}, data...)
	changed[0] ^= 1
	if result, err := RunHybrid(t.Context(), manifests[0], changed, process.LaunchConfig{}); err == nil || result.Passed || result.StatusCode != 0 {
		t.Fatal("corrupt source reached execution")
	}
	foreign, source, err := DefaultAssets("chromium")
	if err != nil {
		t.Fatal(err)
	}
	if result, err := RunHybrid(t.Context(), foreign[0], source, process.LaunchConfig{}); err == nil || result.Passed || result.StatusCode != 0 {
		t.Fatal("foreign runner fell back")
	}
	cancelled, cancel := context.WithCancel(t.Context())
	cancel()
	if result, err := RunHybrid(cancelled, manifests[0], data, process.LaunchConfig{}); !errors.Is(err, context.Canceled) || result.Passed || result.StatusCode != 0 {
		t.Fatal("cancelled owner acquired coverage")
	}
	if result, err := RunHybrid(nil, manifests[0], data, process.LaunchConfig{}); err == nil || result.Passed {
		t.Fatal("missing owning context acquired coverage")
	}
	if result, err := RunHybrid(t.Context(), manifests[0], data, process.LaunchConfig{ExtraArgs: []string{"--no-sandbox"}}); err == nil || result.Passed || result.StatusCode != 0 {
		t.Fatal("unscoped launch acquired coverage")
	}
}

func TestRunHybridActualPinnedHTMLAndNativeFrame(t *testing.T) {
	manifests, data, err := DefaultAssets("hybrid")
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"html-001", "frame-001-inner", "js-001", "spa-001", "websocket-001", "service-worker-001"} {
		t.Run(id, func(t *testing.T) {
			for _, manifest := range manifests {
				if !strings.HasSuffix(manifest.ID, ":"+id) {
					continue
				}
				result, err := RunHybrid(t.Context(), manifest, data, process.LaunchConfig{})
				if err != nil || !result.Passed || result.StatusCode != 200 || result.FixtureManifest.ID != manifest.ID || result.Text+result.EvalResult == "" {
					t.Fatalf("actual hybrid source/outcome %s: status=%d title=%q passed=%t err=%v", id, result.StatusCode, result.Title, result.Passed, err)
				}
				return
			}
			t.Fatal("required real source case missing")
		})
	}
}
