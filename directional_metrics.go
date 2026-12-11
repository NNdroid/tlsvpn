package main

import (
	"math"
	"sort"
	"time"
)

const (
	directionalReorderDeadline = 2 * time.Second
	directionalSequenceHistory = uint32(4096)
)

// delayVariationNS computes (receiver interval - sender interval). A fixed
// clock offset cancels; the result is signed delay variation, not absolute OWD.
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

// directionalLossRatio computes loss / (unique on-time received + finalized loss).
// Duplicates and late packets are reported separately and do not rewrite loss.
func directionalLossRatio(uniqueReceived, lost uint64) (float64, bool) {
	if uniqueReceived > ^uint64(0)-lost {
		return 0, false
	}
	total := uniqueReceived + lost
	if total == 0 {
		return 0, false
	}
	return float64(lost) / float64(total), true
}

// nearestRankPercentile returns sorted[ceil(p*n/100)-1].
func nearestRankPercentile(values []uint64, percentile uint) (uint64, bool) {
	if len(values) == 0 || percentile == 0 || percentile > 100 {
		return 0, false
	}
	sorted := append([]uint64(nil), values...)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i] < sorted[j] })
	rank := (uint64(percentile)*uint64(len(sorted)) + 99) / 100
	return sorted[rank-1], true
}

type directionalSequenceSnapshot struct {
	Received  uint64
	Lost      uint64
	Duplicates uint64
	Reordered uint64
	Late      uint64
	Pending   uint64
}

type directionalSequenceTracker struct {
	epoch uint32
	highest uint32
	seen map[uint32]struct{}
	missing map[uint32]time.Time
	finalized map[uint32]struct{}
	stats directionalSequenceSnapshot
}

func newDirectionalSequenceTracker() directionalSequenceTracker {
	return directionalSequenceTracker{
		seen: make(map[uint32]struct{}, directionalSequenceHistory),
		missing: make(map[uint32]time.Time, 64),
		finalized: make(map[uint32]struct{}, directionalSequenceHistory),
	}
}

func (t *directionalSequenceTracker) reset(epoch uint32) {
	t.epoch, t.highest = epoch, 0
	clear(t.seen)
	clear(t.missing)
	clear(t.finalized)
	t.stats = directionalSequenceSnapshot{}
}

// observe accepts unique in-order or timely reordered packets. A packet arriving
// after its gap deadline increments Late but never reverses finalized loss.
func (t *directionalSequenceTracker) observe(epoch, sequence uint32, now time.Time) {
	if epoch == 0 || sequence == 0 {
		return
	}
	if t.epoch != epoch {
		t.reset(epoch)
	}
	if _, ok := t.seen[sequence]; ok {
		t.stats.Duplicates++
		return
	}
	if missingAt, ok := t.missing[sequence]; ok {
		delete(t.missing, sequence)
		if now.Sub(missingAt) <= directionalReorderDeadline {
			t.seen[sequence] = struct{}{}
			t.stats.Received++
			t.stats.Reordered++
		} else {
			t.stats.Lost++
			t.finalized[sequence] = struct{}{}
			t.stats.Late++
		}
		t.prune()
		return
	}
	if sequence <= t.highest {
		if _, wasLost := t.finalized[sequence]; wasLost {
			t.stats.Late++
		} else {
			t.stats.Late++
		}
		return
	}
	gap := sequence - t.highest - 1
	if gap > directionalSequenceHistory {
		t.stats.Lost += uint64(gap - directionalSequenceHistory)
		for s := t.highest + 1; s <= sequence-directionalSequenceHistory-1; s++ {
			t.finalized[s] = struct{}{}
		}
		start := sequence - directionalSequenceHistory
		for s := start; s < sequence; s++ {
			t.missing[s] = now
		}
	} else {
		for s := t.highest + 1; s < sequence; s++ {
			t.missing[s] = now
		}
	}
	t.highest = sequence
	t.seen[sequence] = struct{}{}
	t.stats.Received++
	t.prune()
}

func (t *directionalSequenceTracker) sweep(now time.Time) {
	for sequence, missingAt := range t.missing {
		if now.Sub(missingAt) >= directionalReorderDeadline {
			delete(t.missing, sequence)
			t.finalized[sequence] = struct{}{}
			t.stats.Lost++
		}
	}
	t.prune()
}

func (t *directionalSequenceTracker) prune() {
	if t.highest <= directionalSequenceHistory {
		t.stats.Pending = uint64(len(t.missing))
		return
	}
	floor := t.highest - directionalSequenceHistory
	for seq := range t.seen {
		if seq < floor {
			delete(t.seen, seq)
		}
	}
	for seq := range t.finalized {
		if seq < floor {
			delete(t.finalized, seq)
		}
	}
	t.stats.Pending = uint64(len(t.missing))
}

type directionalVariationSample struct {
	epoch uint32
	sequence uint32
	sendNS uint64
	recvNS uint64
}

type directionalVariationTracker struct {
	last directionalVariationSample
	hasLast bool
	count uint64
	lastNS int64
	ewmaNS int64
}

func (t *directionalVariationTracker) observe(epoch, sequence uint32, sendNS, recvNS uint64) (int64, bool) {
	if epoch == 0 || sequence == 0 || sendNS == 0 || recvNS == 0 {
		return 0, false
	}
	current := directionalVariationSample{epoch: epoch, sequence: sequence, sendNS: sendNS, recvNS: recvNS}
	if !t.hasLast || t.last.epoch != epoch {
		t.last, t.hasLast = current, true
		t.count, t.lastNS, t.ewmaNS = 0, 0, 0
		return 0, false
	}
	if sequence <= t.last.sequence {
		return 0, false
	}
	variation, ok := delayVariationNS(t.last.sendNS, sendNS, t.last.recvNS, recvNS)
	if !ok {
		return 0, false
	}
	t.last = current
	t.count++
	t.lastNS = variation
	if t.count == 1 {
		t.ewmaNS = variation
	} else {
		t.ewmaNS = t.ewmaNS/2 + variation/2 + (t.ewmaNS%2+variation%2)/2
	}
	return variation, true
}
