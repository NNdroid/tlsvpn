package main

import (
	"os"
	"strings"
	"testing"
)

func TestRxDiagHotPathHasNoUnconditionalClockOrEnv(t *testing.T) {
	// 1. rxDiagEnabled must not call os.Getenv on every packet/batch.
	rxBatch, err := os.ReadFile("rx_batch.go")
	if err != nil {
		t.Fatalf("read rx_batch.go: %v", err)
	}
	rxSrc := string(rxBatch)
	if strings.Contains(rxSrc, `func rxDiagEnabled() bool { return os.Getenv("TLSVPN_RX_DIAG") == "1" }`) {
		t.Errorf("rx_batch.go calls os.Getenv on every rxDiagEnabled() call instead of caching at init")
	}
	if strings.Contains(rxSrc, "\tstarted := time.Now()\n\tif !p.worker.enqueue(") {
		t.Errorf("rx_batch.go Flush() calls time.Now() unconditionally even when TLSVPN_RX_DIAG is disabled")
	}

	// 2. buffer.go outputBatch must not call time.Now() unconditionally per packet.
	bufData, err := os.ReadFile("buffer.go")
	if err != nil {
		t.Fatalf("read buffer.go: %v", err)
	}
	bufSrc := string(bufData)
	if strings.Contains(bufSrc, "\t\t\t\tstarted := time.Now()\n\t\t\t\trb.outFunc(frame)") {
		t.Errorf("buffer.go outputBatch() calls time.Now() unconditionally per frame even when TLSVPN_RX_DIAG is disabled")
	}
}
