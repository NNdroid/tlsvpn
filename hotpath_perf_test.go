package main

import (
	"os"
	"strings"
	"testing"
)

func TestHotPathLazyClockAndCoalesceSelect(t *testing.T) {
	cli, err := os.ReadFile("client.go")
	if err != nil {
		t.Fatalf("read client.go: %v", err)
	}
	if strings.Contains(string(cli), "time.Sleep(150 * time.Microsecond)") {
		t.Errorf("client.go AsyncPort.run still uses blind time.Sleep(150µs) instead of wakeable timer+select coalescing")
	}

	buf, err := os.ReadFile("buffer.go")
	if err != nil {
		t.Fatalf("read buffer.go: %v", err)
	}
	if strings.Contains(string(buf), "refreshGapLocked(time.Now())") {
		t.Errorf("buffer.go still calls time.Now() unconditionally before checking hasGap && gapSince.IsZero()")
	}
}
