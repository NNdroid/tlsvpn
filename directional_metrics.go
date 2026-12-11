package main

import (
	"math"
	"sort"
)

// delayVariationNS computes (receiver interval - sender interval). A fixed
// clock offset cancels; the result is a signed delay change, not absolute OWD.
func delayVariationNS(prevSend, currSend, prevRecv, currRecv uint64) (int64, bool) {
	if currSend <= prevSend || currRecv <= prevRecv {
		return 0, false
	}
	sendDelta := currSend - prevSend
	recvDelta := currRecv - prevRecv
	const maxInt64 = uint64(math.MaxInt64)
	if recvDelta >= sendDelta {
		d := recvDelta - sendDelta
		if d > maxInt64 {
			return 0, false
		}
		return int64(d), true
	}
	d := sendDelta - recvDelta
	if d > maxInt64 {
		return 0, false
	}
	return -int64(d), true
}

// directionalLossRatio computes loss / (unique received + lost). Duplicates
// are deliberately excluded by the caller. An empty window is unknown.
func directionalLossRatio(uniqueReceived, lost uint64) (float64, bool) {
	if uniqueReceived > math.MaxUint64-lost {
		return 0, false
	}
	total := uniqueReceived + lost
	if total == 0 {
		return 0, false
	}
	return float64(lost) / float64(total), true
}

// nearestRankPercentile returns sorted[ceil(p*n/100)-1]. It copies values so
// callers retain ownership of their sample slice.
func nearestRankPercentile(values []uint64, percentile uint) (uint64, bool) {
	if len(values) == 0 || percentile == 0 || percentile > 100 {
		return 0, false
	}
	sorted := append([]uint64(nil), values...)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i] < sorted[j] })
	rank := (uint64(percentile)*uint64(len(sorted)) + 99) / 100
	return sorted[rank-1], true
}
