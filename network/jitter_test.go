package network

import (
	"context"
	"errors"
	"math"
	"testing"
	"time"
)

type drawnValues []float64

func (d *drawnValues) NormFloat64() float64 {
	value := (*d)[0]
	if len(*d) > 1 {
		*d = (*d)[1:]
	}
	return value
}

func TestRequestDelayJitterIsNormalAroundItsBase(t *testing.T) {
	for want, draws := range map[time.Duration]drawnValues{
		200 * time.Millisecond: {0}, 250 * time.Millisecond: {1}, 150 * time.Millisecond: {-1},
		225 * time.Millisecond: {9, math.NaN(), math.Inf(-1), 0.5}, 201 * time.Millisecond: {-3.1, 0.02},
	} {
		if got := RequestDelayJitter(&draws); got != want {
			t.Errorf("jitter = %v, want %v", got, want)
		}
	}
	if got := RequestDelayJitter(&drawnValues{math.NaN()}); got != requestDelayBase {
		t.Errorf("a broken source gives %v", got)
	}
	const samples = 20000
	within := 0
	var sum time.Duration
	for range samples {
		delay := RequestDelayJitter(nil)
		if delay < 50*time.Millisecond || delay > 350*time.Millisecond {
			t.Fatalf("jitter %v is out of range", delay)
		}
		if sum += delay; delay >= 150*time.Millisecond && delay <= 250*time.Millisecond {
			within++
		}
	}
	// 68.4 percent of a normal distribution lies within one sigma; an even spread over
	// the same range would have 33 percent there.
	share, mean := float64(within)/samples, sum/samples
	if share < 0.66 || share > 0.71 || mean < 198*time.Millisecond || mean > 202*time.Millisecond {
		t.Fatalf("share within one sigma %.3f, mean %v", share, mean)
	}
}

func TestWaitRequestDelayAlwaysWaitsAndEndsWithItsContext(t *testing.T) {
	started := time.Now()
	if err := WaitRequestDelay(t.Context(), 0); err != nil || time.Since(started) < 50*time.Millisecond {
		t.Fatalf("waited %v, %v", time.Since(started), err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := WaitRequestDelay(ctx, time.Hour); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
}
