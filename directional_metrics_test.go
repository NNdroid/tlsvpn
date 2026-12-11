package main

import (
	"math"
	"reflect"
	"testing"
)

func TestDelayVariationGoldenVectors(t *testing.T) {
	tests := []struct {
		name string
		ps, cs, pr, cr uint64
		want int64
		ok bool
	}{
		{"increase", 0, 1_000_000_000, 0, 1_012_000_000, 12_000_000, true},
		{"decrease", 0, 1_000_000_000, 0, 992_000_000, -8_000_000, true},
		{"non_monotonic_sender", 10, 9, 0, 1, 0, false},
		{"non_monotonic_receiver", 0, 1, 10, 9, 0, false},
		{"signed_overflow", 0, math.MaxUint64, 0, 1, 0, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, ok := delayVariationNS(tt.ps, tt.cs, tt.pr, tt.cr)
			if got != tt.want || ok != tt.ok {
				t.Fatalf("delayVariationNS() = (%d,%v), want (%d,%v)", got, ok, tt.want, tt.ok)
			}
		})
	}
}

func TestDirectionalLossRatio(t *testing.T) {
	if got, ok := directionalLossRatio(96, 4); !ok || math.Abs(got-0.04) > 1e-12 {
		t.Fatalf("loss ratio = (%v,%v), want (0.04,true)", got, ok)
	}
	if got, ok := directionalLossRatio(96, 4); !ok || got != 0.04 {
		t.Fatalf("duplicates must be excluded before aggregation; got %v,%v", got, ok)
	}
	if _, ok := directionalLossRatio(0, 0); ok {
		t.Fatal("empty window must be unknown")
	}
	if _, ok := directionalLossRatio(math.MaxUint64, 1); ok {
		t.Fatal("overflowing denominator must be rejected")
	}
}

func TestNearestRankPercentile(t *testing.T) {
	values := []uint64{20, 1, 19, 2, 18, 3, 17, 4, 16, 5, 15, 6, 14, 7, 13, 8, 12, 9, 11, 10}
	before := append([]uint64(nil), values...)
	got, ok := nearestRankPercentile(values, 95)
	if !ok || got != 19 {
		t.Fatalf("P95 = (%d,%v), want (19,true)", got, ok)
	}
	if !reflect.DeepEqual(values, before) {
		t.Fatal("nearestRankPercentile mutated caller slice")
	}
	if _, ok := nearestRankPercentile(nil, 95); ok {
		t.Fatal("empty percentile must be unknown")
	}
}
