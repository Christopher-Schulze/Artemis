package input

import (
	"testing"
	"time"
)

func TestCubicBezierCurve(t *testing.T) {
	p0 := MousePoint{X: 0, Y: 0}
	p1 := MousePoint{X: 33, Y: 10}
	p2 := MousePoint{X: 66, Y: 10}
	p3 := MousePoint{X: 100, Y: 0}

	// At t=0, should be p0
	pt := CubicBezierCurve(p0, p1, p2, p3, 0)
	if pt.X != 0 || pt.Y != 0 {
		t.Errorf("t=0: got (%f,%f), want (0,0)", pt.X, pt.Y)
	}

	// At t=1, should be p3
	pt = CubicBezierCurve(p0, p1, p2, p3, 1)
	if pt.X != 100 || pt.Y != 0 {
		t.Errorf("t=1: got (%f,%f), want (100,0)", pt.X, pt.Y)
	}

	// At t=0.5, should be somewhere in the middle
	pt = CubicBezierCurve(p0, p1, p2, p3, 0.5)
	if pt.X <= 0 || pt.X >= 100 {
		t.Errorf("t=0.5: X=%f should be between 0 and 100", pt.X)
	}
}

func TestGenerateMousePathCubic(t *testing.T) {
	start := MousePoint{X: 0, Y: 0}
	end := MousePoint{X: 500, Y: 300}
	cfg := DefaultMouseMoveConfig()
	path := GenerateMousePath(start, end, cfg, nil)

	// 583px take 158ms, which is seven frames of 20ms.
	if len(path.Points) != 7 {
		t.Errorf("points len = %d, want 7", len(path.Points))
	}
	// Movement starts at the exact caller-provided pointer position.
	if path.Points[0] != start {
		t.Errorf("first point = %+v, want %+v", path.Points[0], start)
	}
	// Last point should be exactly end
	last := path.Points[len(path.Points)-1]
	if last.X != end.X || last.Y != end.Y {
		t.Errorf("last point (%f,%f), want (%f,%f)", last.X, last.Y, end.X, end.Y)
	}
	// Duration should be >= 100ms (spec: 100ms base)
	if path.Duration < 100*time.Millisecond {
		t.Errorf("duration = %v, want >= 100ms", path.Duration)
	}
}

// The step count follows the distance, so a replayed path takes about the
// computed duration at 16-23ms per frame.
func TestMousePathStepsFollowDistance(t *testing.T) {
	for _, test := range []struct {
		distance float64
		steps    int
	}{{10, 5}, {500, 7}, {2000, 15}, {4000, 25}, {20000, 30}} {
		path := MoveMouse(MousePoint{}, MousePoint{X: test.distance})
		if len(path.Points) != test.steps {
			t.Errorf("%.0fpx: %d steps, want %d", test.distance, len(path.Points), test.steps)
		}
	}
	sequence := GenerateClickSequence(MousePoint{}, MousePoint{X: 2000}, DefaultClickSequenceConfig(), nil)
	if steps := len(sequence.MovePath.Points); steps < 14 || steps > 15 {
		t.Errorf("click approach over 2000px uses %d steps", steps)
	}
}

func TestGenerateMousePathStepsClamped(t *testing.T) {
	start := MousePoint{X: 0, Y: 0}
	end := MousePoint{X: 100, Y: 100}
	// Too few steps: should clamp to 5
	cfg := MouseMoveConfig{Steps: 2, Jitter: 1.0}
	path := GenerateMousePath(start, end, cfg, nil)
	if len(path.Points) != 5 {
		t.Errorf("steps=2: got %d points, want 5 (clamped)", len(path.Points))
	}

	// Too many steps: should clamp to 30
	cfg = MouseMoveConfig{Steps: 100, Jitter: 1.0}
	path = GenerateMousePath(start, end, cfg, nil)
	if len(path.Points) != 30 {
		t.Errorf("steps=100: got %d points, want 30 (clamped)", len(path.Points))
	}
}

func TestComputeCubicDuration(t *testing.T) {
	cfg := DefaultMouseMoveConfig()

	// 0 distance: should be 100ms base
	dur := computeCubicDuration(0, cfg)
	if dur < 100*time.Millisecond {
		t.Errorf("0 distance: duration = %v, want >= 100ms", dur)
	}

	// 2000px distance: should be 100ms + 200ms = 300ms
	dur = computeCubicDuration(2000, cfg)
	if dur < 300*time.Millisecond {
		t.Errorf("2000px: duration = %v, want >= 300ms", dur)
	}
}

func TestFrameInterval(t *testing.T) {
	interval := FrameInterval(nil)
	if interval < 16*time.Millisecond || interval > 23*time.Millisecond {
		t.Errorf("FrameInterval = %v, want 16-23ms", interval)
	}

	// nil rng should still provide a valid randomized frame interval
	interval = FrameInterval(nil)
	if interval < 16*time.Millisecond || interval > 23*time.Millisecond {
		t.Errorf("nil rng: FrameInterval = %v, want 16-23ms", interval)
	}
}

func TestDefaultClickSequenceConfig(t *testing.T) {
	cfg := DefaultClickSequenceConfig()
	if cfg.StartOffsetMinX != -50 {
		t.Errorf("StartOffsetMinX = %f, want -50", cfg.StartOffsetMinX)
	}
	if cfg.StartOffsetMaxX != 150 {
		t.Errorf("StartOffsetMaxX = %f, want 150", cfg.StartOffsetMaxX)
	}
	if cfg.MoveThreshold != 30 {
		t.Errorf("MoveThreshold = %f, want 30", cfg.MoveThreshold)
	}
	if cfg.PreClickDelayMin != 50*time.Millisecond {
		t.Errorf("PreClickDelayMin = %v, want 50ms", cfg.PreClickDelayMin)
	}
	if cfg.PreClickDelayMax != 199*time.Millisecond {
		t.Errorf("PreClickDelayMax = %v, want 199ms", cfg.PreClickDelayMax)
	}
	if cfg.HoldDurationMin != 30*time.Millisecond {
		t.Errorf("HoldDurationMin = %v, want 30ms", cfg.HoldDurationMin)
	}
	if cfg.HoldDurationMax != 119*time.Millisecond {
		t.Errorf("HoldDurationMax = %v, want 119ms", cfg.HoldDurationMax)
	}
	if cfg.ReleaseJitter != 1.0 {
		t.Errorf("ReleaseJitter = %f, want 1.0", cfg.ReleaseJitter)
	}
	if cfg.TargetOffsetMax != 5.0 {
		t.Errorf("TargetOffsetMax = %f, want 5.0", cfg.TargetOffsetMax)
	}
}

func TestGenerateClickSequence(t *testing.T) {
	currentPos := MousePoint{X: 100, Y: 100}
	boxCenter := MousePoint{X: 500, Y: 300}
	cfg := DefaultClickSequenceConfig()
	seq := GenerateClickSequence(currentPos, boxCenter, cfg, nil)

	// Start point should be offset from box center
	if seq.StartPoint.X < boxCenter.X-50 || seq.StartPoint.X > boxCenter.X+150 {
		t.Errorf("StartPoint.X = %f, should be in [-50, +150] from center", seq.StartPoint.X)
	}

	// Target point should be near box center +-5px
	if absf(seq.TargetPoint.X-boxCenter.X) > 5 {
		t.Errorf("TargetPoint.X = %f, should be within +-5px of center %f", seq.TargetPoint.X, boxCenter.X)
	}

	// Should have a move path since distance > 30px
	if seq.MovePath == nil {
		t.Error("MovePath should not be nil (distance > 30px)")
	}

	// Pre-click delay should be in 50-199ms range
	if seq.PreClickDelay < 50*time.Millisecond || seq.PreClickDelay > 199*time.Millisecond {
		t.Errorf("PreClickDelay = %v, should be 50-199ms", seq.PreClickDelay)
	}

	// Hold duration should be in 30-119ms range
	if seq.HoldDuration < 30*time.Millisecond || seq.HoldDuration > 119*time.Millisecond {
		t.Errorf("HoldDuration = %v, should be 30-119ms", seq.HoldDuration)
	}

	// Release point should be near target +-1px
	if absf(seq.ReleasePoint.X-seq.TargetPoint.X) > 1.0 {
		t.Errorf("ReleasePoint.X = %f, should be within +-1px of target %f", seq.ReleasePoint.X, seq.TargetPoint.X)
	}

	// Button should be left
	if seq.Button != "left" {
		t.Errorf("Button = %s, want left", seq.Button)
	}
}

func TestGenerateClickSequenceNoMoveWhenClose(t *testing.T) {
	currentPos := MousePoint{X: 100, Y: 100}
	boxCenter := MousePoint{X: 105, Y: 105} // only ~7px away
	cfg := DefaultClickSequenceConfig()
	seq := GenerateClickSequence(currentPos, boxCenter, cfg, nil)
	if seq.MovePath != nil {
		t.Error("MovePath should be nil when distance <= 30px")
	}
}

func TestBoxModelCenter(t *testing.T) {
	box := BoxModel{
		BackendNodeID: 42,
		Quad:          []float64{0, 0, 100, 0, 100, 100, 0, 100}, // 100x100 box
	}
	center := box.Center()
	if center.X != 50 || center.Y != 50 {
		t.Errorf("Center = (%f,%f), want (50,50)", center.X, center.Y)
	}
}

func TestBoxModelCenterEmpty(t *testing.T) {
	box := BoxModel{BackendNodeID: 1}
	center := box.Center()
	if center.X != 0 || center.Y != 0 {
		t.Errorf("empty quad Center = (%f,%f), want (0,0)", center.X, center.Y)
	}
}

func TestBoxModelCenterRejectsIncompleteQuad(t *testing.T) {
	box := BoxModel{BackendNodeID: 1, Quad: []float64{0, 0, 100, 0, 100, 100}}
	center := box.Center()
	if center != (MousePoint{}) {
		t.Fatalf("incomplete quad Center = %+v, want zero point", center)
	}
}

func TestGenerateClickSequenceSubMillisecondRangesDoNotPanic(t *testing.T) {
	cfg := DefaultClickSequenceConfig()
	cfg.PreClickDelayMax = cfg.PreClickDelayMin + time.Nanosecond
	cfg.HoldDurationMax = cfg.HoldDurationMin + time.Nanosecond

	seq := GenerateClickSequence(MousePoint{}, MousePoint{X: 100, Y: 100}, cfg, nil)
	if seq.PreClickDelay != cfg.PreClickDelayMin {
		t.Fatalf("pre-click delay = %v, want %v", seq.PreClickDelay, cfg.PreClickDelayMin)
	}
	if seq.HoldDuration != cfg.HoldDurationMin {
		t.Fatalf("hold duration = %v, want %v", seq.HoldDuration, cfg.HoldDurationMin)
	}
}

func TestGenerateClickSequenceFromBox(t *testing.T) {
	currentPos := MousePoint{X: 0, Y: 0}
	box := BoxModel{
		BackendNodeID: 42,
		Quad:          []float64{200, 200, 300, 200, 300, 300, 200, 300},
	}
	cfg := DefaultClickSequenceConfig()
	seq := GenerateClickSequenceFromBox(currentPos, box, cfg, nil)
	// Target should be near box center (250, 250) +-5px
	if absf(seq.TargetPoint.X-250) > 10 {
		t.Errorf("TargetPoint.X = %f, should be near 250", seq.TargetPoint.X)
	}
}

func absf(x float64) float64 {
	if x < 0 {
		return -x
	}
	return x
}
