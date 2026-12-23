package main

import (
	"encoding/json"
	"math"
	"os"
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
	tr.observe(7, 4, now.Add(3100*time.Millisecond))
	if tr.stats.Late != 1 || tr.stats.Lost != 1 || tr.stats.Duplicates != 2 {
		t.Fatalf("late packet/duplicate accounting mismatch: %+v", tr.stats)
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

func TestOversizedGapsKeepIndependentDeadlines(t *testing.T) {
	tr := newDirectionalSequenceTracker()
	now := time.Now()
	tr.observe(9, 1, now)
	tr.observe(9, 5000, now)
	tr.observe(9, 10000, now.Add(1900*time.Millisecond))

	tr.sweep(now.Add(2100 * time.Millisecond))
	if tr.stats.Lost != 4998 || tr.stats.Pending != 4999 {
		t.Fatalf("first gap deadline should expire independently: %+v", tr.stats)
	}

	tr.sweep(now.Add(4 * time.Second))
	if tr.stats.Lost != 9997 || tr.stats.Pending != 0 {
		t.Fatalf("second gap should expire at its own deadline: %+v", tr.stats)
	}
}

func TestOversizedGapLateArrivalDoesNotRemainLost(t *testing.T) {
	tr := newDirectionalSequenceTracker()
	now := time.Now()
	tr.observe(3, 1, now)
	tr.observe(3, 5000, now)

	tr.observe(3, 2, now.Add(100*time.Millisecond))
	if tr.stats.Received != 2 || tr.stats.Reordered != 1 || tr.stats.Pending != 4997 || tr.stats.Lost != 0 {
		t.Fatalf("overflow-gap reorder accounting mismatch: %+v", tr.stats)
	}
	tr.observe(3, 2, now.Add(110*time.Millisecond))
	if tr.stats.Duplicates != 1 {
		t.Fatalf("repeated overflow-gap arrival should be duplicate: %+v", tr.stats)
	}
	tr.sweep(now.Add(3 * time.Second))
	if tr.stats.Lost != 4997 || tr.stats.Pending != 0 {
		t.Fatalf("reordered packet must not be counted lost: %+v", tr.stats)
	}
}

func TestExpiredOversizedGapLateArrivalIsNotDoubleCounted(t *testing.T) {
	tr := newDirectionalSequenceTracker()
	now := time.Now()
	tr.observe(4, 1, now)
	tr.observe(4, 5000, now)

	tr.observe(4, 2, now.Add(3*time.Second))
	if tr.stats.Lost != 1 || tr.stats.Late != 1 || tr.stats.Pending != 4997 {
		t.Fatalf("expired overflow arrival accounting mismatch: %+v", tr.stats)
	}
	tr.sweep(now.Add(4 * time.Second))
	if tr.stats.Lost != 4998 || tr.stats.Pending != 0 {
		t.Fatalf("expired overflow arrival was double-counted: %+v", tr.stats)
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

func TestDirectionalTrackersIgnoreStaleEpochAfterRollover(t *testing.T) {
	tr := newDirectionalSequenceTracker()
	now := time.Now()
	tr.observe(^uint32(0), 1, now)
	tr.observe(^uint32(0), 3, now)
	tr.observe(1, 1, now.Add(time.Second))
	before := tr.stats
	tr.observe(^uint32(0), 2, now.Add(time.Second+time.Millisecond))
	if tr.stats != before {
		t.Fatalf("stale epoch rewound sequence tracker: before=%+v after=%+v", before, tr.stats)
	}
	tr.observe(1, 2, now.Add(time.Second+2*time.Millisecond))
	if tr.stats.Received != 2 {
		t.Fatalf("current epoch did not continue: %+v", tr.stats)
	}

	var variation directionalVariationTracker
	variation.observe(^uint32(0), 1, 100, 200)
	variation.observe(^uint32(0), 2, 1_000_000_100, 1_000_000_200)
	variation.observe(1, 1, 5, 5)
	if _, ok := variation.observe(^uint32(0), 3, 10, 10); ok {
		t.Fatal("stale epoch unexpectedly produced a variation sample")
	}
	if variation.last.epoch != 1 || variation.count != 0 {
		t.Fatalf("stale epoch rewound variation tracker: %+v", variation)
	}
	if _, ok := variation.observe(1, 2, 1_000_000_005, 1_000_000_015); !ok {
		t.Fatal("current epoch baseline was lost after stale frame")
	}
	// A restarted peer may choose an unrelated random session epoch; accept it,
	// then continue rejecting frames from the just-retired session.
	tr.observe(0x87654321, 1, now.Add(2*time.Second))
	sessionSnapshot := tr.stats
	tr.observe(1, 3, now.Add(2*time.Second+time.Millisecond))
	if tr.stats != sessionSnapshot {
		t.Fatalf("retired session epoch rewound sequence tracker: before=%+v after=%+v", sessionSnapshot, tr.stats)
	}
	variation.observe(0x87654321, 1, 20, 30)
	if _, ok := variation.observe(1, 3, 40, 50); ok || variation.last.epoch != 0x87654321 {
		t.Fatalf("retired session epoch rewound variation tracker: %+v", variation)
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
	if snapshot.AbsoluteOneWayDelayAvailable || snapshot.ClockCalibrationState != "unavailable" {
		t.Fatalf("uncalibrated absolute OWD must be explicitly unavailable: %+v", snapshot)
	}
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

func TestSharedOneWayMeasurementGoldenVectors(t *testing.T) {
	type vector struct {
		Name                 string   `json:"name"`
		T2MinusT1NS          uint64   `json:"t2_minus_t1_ns"`
		T4MinusT3NS          uint64   `json:"t4_minus_t3_ns"`
		ComputedThetaLikeNS  int64    `json:"computed_theta_like_ns"`
		SendDeltaNS          uint64   `json:"send_delta_ns"`
		ReceiveDeltaNS       uint64   `json:"receive_delta_ns"`
		DelayVariationNS     int64    `json:"delay_variation_ns"`
		UniqueReceived       uint64   `json:"unique_received"`
		Lost                 uint64   `json:"lost_after_reorder_deadline"`
		LossRatio            float64  `json:"loss_ratio"`
		SortedSamples        []uint64 `json:"sorted_samples"`
		P95                  uint64   `json:"p95"`
	}
	var fixture struct {
		Vectors []vector `json:"vectors"`
	}
	data, err := os.ReadFile("testdata/one_way_delay_vectors.json")
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(data, &fixture); err != nil {
		t.Fatal(err)
	}
	for _, v := range fixture.Vectors {
		t.Run(v.Name, func(t *testing.T) {
			switch v.Name {
			case "four_timestamp_asymmetry_is_not_clock_offset":
				got := (int64(v.T2MinusT1NS) - int64(v.T4MinusT3NS)) / 2
				if got != v.ComputedThetaLikeNS {
					t.Fatalf("composite statistic=%d want=%d", got, v.ComputedThetaLikeNS)
				}
			case "constant_offset_cancels_in_delay_variation", "delay_improvement":
				got, ok := delayVariationNS(0, v.SendDeltaNS, 0, v.ReceiveDeltaNS)
				if !ok || got != v.DelayVariationNS {
					t.Fatalf("variation=(%d,%v), want=%d", got, ok, v.DelayVariationNS)
				}
			case "directional_loss", "duplicates_do_not_inflate_received":
				got, ok := directionalLossRatio(v.UniqueReceived, v.Lost)
				if !ok || math.Abs(got-v.LossRatio) > 1e-12 {
					t.Fatalf("loss=(%v,%v), want=%v", got, ok, v.LossRatio)
				}
			case "nearest_rank_p95":
				got, ok := nearestRankPercentile(v.SortedSamples, 95)
				if !ok || got != v.P95 {
					t.Fatalf("P95=(%d,%v), want=%d", got, ok, v.P95)
				}
			default:
				t.Fatalf("unhandled shared vector %q", v.Name)
			}
		})
	}
}
