package actions

import (
	"strings"
	"testing"

	bridgeobserve "github.com/Christopher-Schulze/Artemis/bridge/observe"
)

func TestClickCountReachesThePage(t *testing.T) {
	f := newActionFixture(t)
	defer f.close()
	const counter = `document.querySelector('[aria-label="Counter"]')`
	requireAction(t, f.runtime.Execute(t.Context(), Request{Kind: KindEvaluate, Expression: `(()=>{const b=` + counter + `;window.seen='';for(const type of ['mousedown','mouseup','click','dblclick'])b.addEventListener(type,e=>{window.seen+=({mousedown:'v',mouseup:'^',click:'c',dblclick:'D'})[type]+e.detail+' '})})()`}))
	snapshot, err := f.observer.Capture(t.Context(), bridgeobserve.ModeFull, "")
	if err != nil {
		t.Fatal(err)
	}
	ref := oopifButton(t, snapshot, "Counter").Ref
	const once, twice = "v1 ^1 c1 ", "v1 ^1 c1 v2 ^2 c2 D2 "
	for _, tc := range []struct {
		name  string
		count int
		human *HumanProfile
		want  string
	}{
		{"default", 0, nil, once},
		{"single", 1, nil, once},
		{"double", 2, nil, twice},
		{"human single", 1, &HumanProfile{Seed: 11}, once},
		{"human double", 2, &HumanProfile{Seed: 11}, twice},
	} {
		// The browser would count a quick next click into the last one.
		requireAction(t, f.runtime.Execute(t.Context(), Request{Kind: KindEvaluate, Expression: `new Promise(done=>setTimeout(()=>{window.seen='';done(true)},600))`}))
		requireAction(t, f.runtime.Execute(t.Context(), Request{Kind: KindClick, Ref: ref, ClickCount: tc.count, Human: tc.human}))
		out := f.runtime.Execute(t.Context(), Request{Kind: KindEvaluate, Expression: "window.seen"})
		if out.Value != tc.want {
			t.Errorf("%s: page saw %q, want %q", tc.name, out.Value, tc.want)
		}
	}
	before := f.runtime.Execute(t.Context(), Request{Kind: KindEvaluate, Expression: "window.seen"}).Value
	if out := f.runtime.Execute(t.Context(), Request{Kind: KindClick, Ref: ref, ClickCount: 3}); out.Success || out.Evidence.Effect != EffectNotAttempted {
		t.Fatalf("three clicks: %+v", out)
	}
	if after := f.runtime.Execute(t.Context(), Request{Kind: KindEvaluate, Expression: "window.seen"}).Value; after != before {
		t.Fatalf("refused click reached the page: %v", after)
	}
}

func TestClickCountIsValidated(t *testing.T) {
	for name, tc := range map[string]struct {
		request Request
		want    string
	}{
		"negative":     {Request{Kind: KindClick, Ref: "e1", ClickCount: -1}, "1 or 2"},
		"three":        {Request{Kind: KindClick, Ref: "e1", ClickCount: 3}, "1 or 2"},
		"hover":        {Request{Kind: KindHover, Ref: "e1", ClickCount: 1}, "only applies to click"},
		"right button": {Request{Kind: KindClick, Ref: "e1", ClickCount: 2, Button: "right"}, "left button"},
		"right single": {Request{Kind: KindClick, Ref: "e1", ClickCount: 1, Button: "right"}, ""},
		"double":       {Request{Kind: KindClick, Ref: "e1", ClickCount: 2}, ""},
	} {
		err := ValidateRequest(tc.request)
		if (err == nil) != (tc.want == "") || (err != nil && !strings.Contains(err.Error(), tc.want)) {
			t.Errorf("%s: %v", name, err)
		}
	}
}
