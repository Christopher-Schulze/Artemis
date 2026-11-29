package actions

import (
	"context"
	"errors"
	"testing"

	"github.com/Christopher-Schulze/Artemis/bridge"
	bridgeobserve "github.com/Christopher-Schulze/Artemis/bridge/observe"
)

func TestNativeScreenshotAdmitsResolvedCropBeforeCapture(t *testing.T) {
	f := newActionFixture(t)
	requireAction(t, f.runtime.Execute(t.Context(), Request{Kind: KindEvaluate, Expression: `Object.assign(document.querySelector('[aria-label="Counter"]').style, {width:'120px', height:'90px', boxSizing:'border-box'})`}))
	snapshot, err := f.observer.Capture(t.Context(), bridgeobserve.ModeFull, "")
	if err != nil {
		t.Fatal(err)
	}
	var ref string
	for _, node := range snapshot.Nodes {
		if node.Name == "Counter" {
			ref = node.Ref
			break
		}
	}
	if ref == "" {
		t.Fatal("fixture has no current element reference")
	}
	var event bridge.ImageMetricEvent
	f.runtime.imageMetrics = func(observation bridge.ImageMetricEvent) { event = observation }
	denied := true
	f.runtime.screenshotWork = func(ctx context.Context, width, height int, cropped bool, capture func(context.Context) error) error {
		if !cropped || width != 120 || height != 90 {
			t.Fatalf("native admission geometry differed from resolved target: %dx%d crop=%t", width, height, cropped)
		}
		if denied {
			return errors.New("fixture admission denied")
		}
		return capture(ctx)
	}
	request := Request{Kind: KindScreenshot, Ref: ref}
	result := f.runtime.Execute(t.Context(), request)
	if result.Success || event.CaptureAttempts != 0 || len(result.Bytes) != 0 {
		t.Fatalf("native capture started before admission: %+v attempts=%d", result, event.CaptureAttempts)
	}
	denied = false
	result = f.runtime.Execute(t.Context(), request)
	requireAction(t, result)
	if result.Width != 120 || result.Height != 90 || event.CaptureAttempts != 1 {
		t.Fatalf("admitted native crop differs: %dx%d attempts=%d", result.Width, result.Height, event.CaptureAttempts)
	}
	requireAction(t, f.runtime.Execute(t.Context(), Request{Kind: KindEvaluate, Expression: `(()=>{Object.defineProperty(window,'innerWidth',{value:1});Object.defineProperty(window,'devicePixelRatio',{value:1/100});return true})()`}))
	var contentWidth, contentHeight int
	f.runtime.screenshotWork = func(ctx context.Context, width, height int, cropped bool, capture func(context.Context) error) error {
		if cropped || width <= 120 || height < 3000 {
			t.Fatalf("whole scrollable page was not measured independently: %dx%d crop=%t", width, height, cropped)
		}
		contentWidth, contentHeight = width, height
		return capture(ctx)
	}
	result = f.runtime.Execute(t.Context(), Request{Kind: KindScreenshot})
	requireAction(t, result)
	if result.Width != contentWidth || result.Height != contentHeight || event.CaptureAttempts != 1 {
		t.Fatalf("whole native page %dx%d differs from admitted %dx%d", result.Width, result.Height, contentWidth, contentHeight)
	}
}
