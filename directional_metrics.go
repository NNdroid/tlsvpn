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
		delta := recvDelta - sendDelta
		if delta > maxInt64 {
			return 0, false
		}
		return int64(delta), true
	}
	delta := sendDelta - recvDelta
	if delta > maxInt64 {
		return 0, false
	}
	return -int64(delta), true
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
	Received   uint64
	Lost       uint64
	Duplicates uint64
	Reordered  uint64
	Late       uint64
	Pending    uint64
}

type directionalOverflowGap struct {
	from  uint32
	until uint32
	at    time.Time
}

type directionalSequenceTracker struct {
	epoch        uint32
	highest      uint32
	seen         map[uint32]struct{}
	missing      map[uint32]time.Time
	overflowGaps []directionalOverflowGap
	stats        directionalSequenceSnapshot
}

func newDirectionalSequenceTracker() directionalSequenceTracker {
	return directionalSequenceTracker{
		seen:    make(map[uint32]struct{}, directionalSequenceHistory),
		missing: make(map[uint32]time.Time, 64),
	}
}

// directionalEpochIsNewer uses serial-number arithmetic. Epochs advance by one on sequence wrap.\nfunc directionalEpochIsNewer(candidate, current uint32) bool {\n\treturn int32(candidate-current) > 0\n}\n\nfunc (t *directionalSequenceTracker) reset(epoch uint32) {
	t.epoch = epoch
	t.highest = 0
	t.overflowGaps = nil
	clear(t.seen)
	clear(t.missing)
	t.stats = directionalSequenceSnapshot{}
}

// observe accepts unique in-order or timely reordered packets. A packet arriving
// after its gap deadline increments Late but never reverses finalized loss.
func (t *directionalSequenceTracker) observe(epoch, sequence uint32, now time.Time) {
	if epoch == 0 || sequence == 0 {
		return
	}
	if t.epoch == 0 || directionalEpochIsNewer(epoch, t.epoch) {\n\t\tt.reset(epoch)\n\t} else if epoch != t.epoch {\n\t\treturn // stale frame from a retired epoch\n\t}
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
			t.stats.Late++
			t.seen[sequence] = struct{}{}
		}
		t.prune()
		return
	}
	for i, gap := range t.overflowGaps {
		if sequence < gap.from || sequence > gap.until {
			continue
		}
		t.overflowGaps = append(t.overflowGaps[:i], t.overflowGaps[i+1:]...)
		if gap.from < sequence {
			t.overflowGaps = append(t.overflowGaps, directionalOverflowGap{from: gap.from, until: sequence - 1, at: gap.at})
		}
		if sequence < gap.until {
			t.overflowGaps = append(t.overflowGaps, directionalOverflowGap{from: sequence + 1, until: gap.until, at: gap.at})
		}
		if now.Sub(gap.at) <= directionalReorderDeadline {
			t.stats.Received++
			t.stats.Reordered++
		} else {
			t.stats.Lost++
			t.stats.Late++
		}
		t.prune()
		t.seen[sequence] = struct{}{}
		return
	}
	if sequence <= t.highest {
		t.stats.Late++
		t.seen[sequence] = struct{}{}
		t.prune()
		return
	}

	gap := sequence - t.highest - 1
	if gap > directionalSequenceHistory {
		overflowEnd := sequence - directionalSequenceHistory - 1
		t.overflowGaps = append(t.overflowGaps, directionalOverflowGap{
			from: t.highest + 1, until: overflowEnd, at: now,
		})
		start := sequence - directionalSequenceHistory
		for missing := start; missing < sequence; missing++ {
			t.missing[missing] = now
		}
	} else {
		for missing := t.highest + 1; missing < sequence; missing++ {
			t.missing[missing] = now
		}
	}
	t.highest = sequence
	t.seen[sequence] = struct{}{}
	t.stats.Received++
	t.prune()
}

func (t *directionalSequenceTracker) sweep(now time.Time) {
	if len(t.overflowGaps) > 0 {
		remaining := t.overflowGaps[:0]
		for _, gap := range t.overflowGaps {
			if now.Sub(gap.at) >= directionalReorderDeadline {
				t.stats.Lost += uint64(gap.until) - uint64(gap.from) + 1
			} else {
				remaining = append(remaining, gap)
			}
		}
		t.overflowGaps = remaining
	}
	for sequence, missingAt := range t.missing {
		if now.Sub(missingAt) >= directionalReorderDeadline {
			delete(t.missing, sequence)
			t.stats.Lost++
		}
	}
	t.prune()
}

func (t *directionalSequenceTracker) prune() {
	if t.highest > directionalSequenceHistory {
		floor := t.highest - directionalSequenceHistory
		for sequence := range t.seen {
			if sequence < floor {
				delete(t.seen, sequence)
			}
		}
	}
	pending := uint64(len(t.missing))
	for _, gap := range t.overflowGaps {
		pending += uint64(gap.until) - uint64(gap.from) + 1
	}
	t.stats.Pending = pending
}

type directionalVariationSample struct {
	epoch    uint32
	sequence uint32
	sendNS   uint64
	recvNS   uint64
}

type directionalVariationTracker struct {
	last    directionalVariationSample
	hasLast bool
	count   uint64
	lastNS  int64
	ewmaNS  int64
}

func (t *directionalVariationTracker) observe(epoch, sequence uint32, sendNS, recvNS uint64) (int64, bool) {
	if epoch == 0 || sequence == 0 || sendNS == 0 || recvNS == 0 {
		return 0, false
	}
	current := directionalVariationSample{
		epoch: epoch, sequence: sequence, sendNS: sendNS, recvNS: recvNS,
	}
	if !t.hasLast {\n\t\tt.last = current\n\t\tt.hasLast = true\n\t\treturn 0, false\n\t}\n\tif t.last.epoch != epoch {\n\t\tif !directionalEpochIsNewer(epoch, t.last.epoch) {\n\t\t\treturn 0, false // stale epoch must not replace the current baseline\n\t\t}\n\t\tt.last = current\n\t\tt.count, t.lastNS, t.ewmaNS = 0, 0, 0\n\t\treturn 0, false\n\t}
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
