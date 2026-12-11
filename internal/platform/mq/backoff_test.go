package mq

import (
	"testing"
	"time"
)

func TestBackoffGrowsAndCaps(t *testing.T) {
	minGap, maxGap := 100*time.Millisecond, 2*time.Second
	for attempt, want := range []time.Duration{100, 200, 400, 800, 1600, 2000, 2000} {
		want *= time.Millisecond
		for range 50 {
			got := backoff(attempt, minGap, maxGap)
			if got < want/2 || got > want {
				t.Fatalf("attempt %d: got %v, want in [%v, %v]", attempt, got, want/2, want)
			}
		}
	}
	// 次数很大时不能溢出成负数或 0
	if got := backoff(1000, minGap, maxGap); got < maxGap/2 || got > maxGap {
		t.Fatalf("attempt 1000: got %v", got)
	}
}
