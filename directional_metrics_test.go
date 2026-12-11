package main

import (
	"math"
	"testing"
	"time"
)

func TestDelayVariationGoldenVectors(t *testing.T) {
	tests := []struct {
		name      string
		prevSend  uint64
		currSend  uint64
		prevRecv  uint64
		currRecv  uint64
		want      int64
		wantValid bool
	}{
		{name: "increase", prevSend: 0, currSend: 1_000_000_000, prevRecv: 0, currRecv: 1_012_000_000, want: 12_000_000, wantValid: true},
		{name: "decrease", prevSend: 0, currSend: 1_000_000_000, prevRecv: 0, currRecv: 992_000_000, want: -8_000_000, wantValid: true},
		{name: "non_monotonic_sender", prevSend: 10, currSend: 9, prevRecv: 0, currRecv: 1},
		{name: "non_monotonic_receiver", prevSend: 0, currSend: 1, prevRecv: 10, currRecv: 9},
		{name: "signed_overflow", prevSend: 0, currSend: math.MaxUint64, prevRecv: 0, currRecv: 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, valid := delayVariationNS(tt.prevSend, tt.currSend, tt.prevRecv, tt.currRecv)
			if got != tt.want || valid != tt.wantValid {
				t.Fatalf("got (%d,%v), want (%d,%v)", got, valid, tt.want, tt.wantValid)
			}
		})
	}
}

func TestDirectionalSequenceTrackerReorderDuplicateAndLate(t *testing.T) {
	tr := newDirectionalSequenceTracker()
	now := time.Now()

	tr.observe(7, 1, now)
	tr.observe(7, 3, now)
	if tr.stats.Pending != 1 {
		t.Fatalf("pending=%d want 1", tr.stats.Pending)
	}

	tr.observe(7, 2, now.Add(100*time.Millisecond))
	if tr.stats.Received != 3 || tr.stats.Reordered != 1 || tr.stats.Lost != 0 {
		t.Fatalf("reorder stats=%+v", tr.stats)
	}

	tr.observe(7, 3, now.Add(110*time.Millisecond))
	if tr.stats.Duplicates != 1 {
		t.Fatalf("duplicate stats=%+v", tr.stats)
	}

	tr.observe(7, 5, now.Add(200*time.Millisecond))
	tr.sweep(now.Add(directionalReorderDeadline + 300*time.Millisecond))
	if tr.stats.Lost != 1 {
		t.Fatalf("lost=%d want 1", tr.stats.Lost)
	}

	tr.observe(7, 4, now.Add(3*time.Second))
	if tr.stats.Late != 1 || tr.stats.Lost != 1 {
		t.Fatalf("late packet rewrote loss: %+v", tr.stats)
	}
	if ratio, ok := directionalLossRatio(tr.stats.Received, tr.stats.Lost); !ok || ratio <= 0 {
		t.Fatalf("loss ratio=(%v,%v)", ratio, ok)
	}
}

func TestLargeSequenceGapWaitsForReorderDeadline(t *testing.T) {
	tr := newDirectionalSequenceTracker()
	now := time.Now()

	tr.observe(9, 1, now)
	tr.observe(9, 5000, now)
	if tr.stats.Lost != 0 || tr.stats.Pending != 4998 {
		t.Fatalf("large gap finalized too early: %+v", tr.stats)
	}

	tr.sweep(now.Add(directionalReorderDeadline - time.Millisecond))
	if tr.stats.Lost != 0 {
		t.Fatalf("loss finalized before deadline: %+v", tr.stats)
	}

	tr.sweep(now.Add(directionalReorderDeadline + time.Millisecond))
	if tr.stats.Lost != 4998 || tr.stats.Pending != 0 {
		t.Fatalf("large gap finalization = %+v", tr.stats)
	}
}

func TestDirectionalVariationTrackerIgnoresReorderAndResetsEpoch(t *testing.T) {
	var tr directionalVariationTracker

	if _, ok := tr.observe(1, 1, 100, 200); ok {
		t.Fatal("first sample should establish baseline")
	}
	if got, ok := tr.observe(1, 2, 1_000_000_100, 1_012_000_200); !ok || got != 12_000_000 {
		t.Fatalf("variation=(%d,%v)", got, ok)
	}
	if _, ok := tr.observe(1, 1, 100, 200); ok {
		t.Fatal("reordered sample must not rewind baseline")
	}
	if _, ok := tr.observe(2, 1, 5, 5); ok {
		t.Fatal("new epoch should reset baseline")
	}
	if tr.count != 0 {
		t.Fatalf("count after epoch reset=%d", tr.count)
	}
}

func TestSchedulerSnapshotPublishesDirectionalTelemetry(t *testing.T) {
	b := &Backend{}
	b.txDelayVariationNS.Store(-12_000_000)
	b.txDelayVariationEWMANS.Store(-6_000_000)
	b.txDelayVariationSamples.Store(8)
	b.rxProbeDelayVariationNS.Store(3_000_000)
	b.rxProbeDelayVariationSamples.Store(7)
	b.rxReplyDelayVariationNS.Store(-2_000_000)
	b.rxReplyDelayVariationSamples.Store(6)
	b.peerProbeLossPPM.Store(25_000)
	b.peerProbeReceived.Store(39)
	b.peerProbeLost.Store(1)

	snapshot := schedulerSnapshot(b)
	if snapshot.TxDelayVariationNS != -12_000_000 ||
		snapshot.TxDelayVariationEWMANS != -6_000_000 ||
		snapshot.TxDelayVariationSamples != 8 {
		t.Fatalf("TX variation snapshot mismatch: %+v", snapshot)
	}
	if snapshot.RxProbeDelayVariationNS != 3_000_000 ||
		snapshot.RxProbeDelayVariationSamples != 7 ||
		snapshot.RxReplyDelayVariationNS != -2_000_000 ||
		snapshot.RxReplyDelayVariationSamples != 6 {
		t.Fatalf("RX variation snapshot mismatch: %+v", snapshot)
	}
	if snapshot.PeerProbeLossPPM != 25_000 ||
		snapshot.PeerProbeReceived != 39 ||
		snapshot.PeerProbeLost != 1 {
		t.Fatalf("sequence snapshot mismatch: %+v", snapshot)
	}
}
