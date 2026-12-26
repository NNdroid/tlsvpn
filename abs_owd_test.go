package main

import (
	"encoding/hex"
	"testing"
	"time"
)

func TestAbsOwdWireLayoutAndValidation(t *testing.T) {
	// Shared Go/Rust golden vectors: 42 bytes fixed layout sharing [kind][flags][epoch][seq]
	// prefix with 0x08/0x09.
	probe := make([]byte, 10)
	probe = appendAbsOwdProbeFrame(probe, 0x01020304, 0x05060708)
	patchAbsOwdSendWallTS(probe, 0x1112131415161718)
	const wantProbe = "0a0001020304050607081112131415161718000000000000000000000000000000000000000000000000"
	if got := hex.EncodeToString(probe[10:]); got != wantProbe {
		t.Fatalf("abs_owd probe=%s want=%s", got, wantProbe)
	}
	fr, err := parseAbsOwdFrame(probe[10:])
	if err != nil {
		t.Fatalf("parse probe: %v", err)
	}
	if fr.kind != controlKindAbsOwdProbe || fr.flags != 0 || fr.epoch != 0x01020304 || fr.sequence != 0x05060708 || fr.sendWallNS != 0x1112131415161718 {
		t.Fatalf("unexpected probe: %+v", fr)
	}

	reply := make([]byte, 10)
	reply = appendAbsOwdReplyFrame(reply, 0, 0x01020304, 0x05060708, 0x1112131415161718, 0x191a1b1c1d1e1f20, 1200)
	patchAbsOwdReplyWallTS(reply, 0x2122232425262728)
	const wantReply = "0b0001020304050607081112131415161718191a1b1c1d1e1f202122232425262728000004b000000000"
	if got := hex.EncodeToString(reply[10:]); got != wantReply {
		t.Fatalf("abs_owd reply=%s want=%s", got, wantReply)
	}
	rfr, err := parseAbsOwdFrame(reply[10:])
	if err != nil {
		t.Fatalf("parse reply: %v", err)
	}
	if rfr.kind != controlKindAbsOwdReply || rfr.flags != 0 || rfr.epoch != 0x01020304 || rfr.sequence != 0x05060708 || rfr.peerMaxErrUS != 1200 || rfr.peerSendWallNS != 0x2122232425262728 {
		t.Fatalf("unexpected reply: %+v", rfr)
	}

	// Unsynced reply uses flags=0x01 and peer_max_err_us=0 (no magic sentinel).
	unsync := make([]byte, 10)
	unsync = appendAbsOwdReplyFrame(unsync, absOwdFlagPeerUnsynced, 0x01020304, 0x05060708, 0x1112131415161718, 0x191a1b1c1d1e1f20, 0)
	patchAbsOwdReplyWallTS(unsync, 0x2122232425262728)
	const wantUnsync = "0b0101020304050607081112131415161718191a1b1c1d1e1f2021222324252627280000000000000000"
	if got := hex.EncodeToString(unsync[10:]); got != wantUnsync {
		t.Fatalf("abs_owd unsync=%s want=%s", got, wantUnsync)
	}
	ufr, err := parseAbsOwdFrame(unsync[10:])
	if err != nil || ufr.flags != absOwdFlagPeerUnsynced || ufr.peerMaxErrUS != 0 {
		t.Fatalf("unexpected unsync reply: fr=%+v err=%v", ufr, err)
	}

	// Malformed checks: short frame, zero epoch, probe flags, unknown reply flag,
	// unsynced flag with nonzero peer_max_err_us, nonzero reserved.
	if _, err := parseAbsOwdFrame(probe[10 : len(probe)-1]); err == nil {
		t.Fatal("accepted short abs_owd frame")
	}
	zeroEpoch := append([]byte(nil), probe[10:]...)
	for i := 0; i < 4; i++ {
		zeroEpoch[absOwdOffEpoch+i] = 0
	}
	if _, err := parseAbsOwdFrame(zeroEpoch); err == nil {
		t.Fatal("accepted abs_owd frame with zero epoch")
	}
	badProbeFlags := append([]byte(nil), probe[10:]...)
	badProbeFlags[absOwdOffFlags] = absOwdFlagPeerUnsynced
	if _, err := parseAbsOwdFrame(badProbeFlags); err == nil {
		t.Fatal("accepted abs_owd probe with nonzero flags")
	}
	badReplyFlags := append([]byte(nil), reply[10:]...)
	badReplyFlags[absOwdOffFlags] = 0x02
	if _, err := parseAbsOwdFrame(badReplyFlags); err == nil {
		t.Fatal("accepted abs_owd reply with unknown flags")
	}
	badUnsync := append([]byte(nil), reply[10:]...)
	badUnsync[absOwdOffFlags] = absOwdFlagPeerUnsynced
	if _, err := parseAbsOwdFrame(badUnsync); err == nil {
		t.Fatal("accepted abs_owd unsynced reply with nonzero peer_max_err_us")
	}
	badRes := append([]byte(nil), reply[10:]...)
	badRes[absOwdOffReserved+3] = 1
	if _, err := parseAbsOwdFrame(badRes); err == nil {
		t.Fatal("accepted abs_owd frame with nonzero reserved bytes")
	}
}

func TestEvalAbsOwdSampleAndBounds(t *testing.T) {
	base := uint64(1_700_000_000_000_000_000)
	// Valid asymmetric sample: fwd=30ms, ret=20ms, peer processing=1ms, unc=2.7ms <= 5ms.
	s := evalAbsOwdSample(true, 1500, true, 1200, 5000,
		base, base+30_000_000, base+31_000_000, base+51_000_000)
	if !s.OK || s.State != clockStateCalibrated || s.FwdUS != 30_000 || s.RetUS != 20_000 || s.UncertaintyUS != 2700 {
		t.Fatalf("unexpected valid sample: %+v", s)
	}
	// Unsynced peer rejected.
	if bad := evalAbsOwdSample(true, 1000, false, 1000, 5000, base, base+10_000_000, base+11_000_000, base+21_000_000); bad.OK || bad.State != clockStateUnsynced {
		t.Fatalf("expected unsynced rejection, got %+v", bad)
	}
	// Error bound exceeded rejected.
	if bad := evalAbsOwdSample(true, 3000, true, 3000, 5000, base, base+10_000_000, base+11_000_000, base+21_000_000); bad.OK || bad.State != clockStateErrBound {
		t.Fatalf("expected error_bound_exceeded rejection, got %+v", bad)
	}
	// Negative delay beyond uncertainty rejected (clock step).
	if bad := evalAbsOwdSample(true, 1000, true, 1000, 5000, base+10_000_000, base, base+1_000_000, base+20_000_000); bad.OK || bad.State != clockStateUnsynced {
		t.Fatalf("expected clock step rejection, got %+v", bad)
	}
	// Small negative within uncertainty clamped to 0.
	clamped := evalAbsOwdSample(true, 1000, true, 1000, 5000, base+500_000, base, base+1_000_000, base+5_000_000)
	if !clamped.OK || clamped.FwdUS != 0 {
		t.Fatalf("expected clamped valid sample, got %+v", clamped)
	}
}

func TestDispatchControlFrameAbsOwdFailClosedWhenDisabled(t *testing.T) {
	rtt := newRttProbeScheduler(t.Context(), func(int) *Backend { return nil }, func() []int { return nil }, nil)
	probe := appendAbsOwdProbeFrame(nil, 1, 1)
	binaryPut := uint64(1_700_000_000_000_000_000)
	buf := make([]byte, 10)
	buf = append(buf, probe...)
	patchAbsOwdSendWallTS(buf, binaryPut)
	wire := buf[10:]

	if dispatchControlFrame(wire, 0, rtt, nil) {
		t.Fatal("abs_owd frame must NOT be claimed when abs_owd was not negotiated")
	}
	rtt.enableAbsOwd(5000)
	if !dispatchControlFrame(wire, 0, rtt, nil) {
		t.Fatal("abs_owd frame must be claimed once negotiated")
	}
}

func TestAbsOwdEpochSrcConnAndMaxSendRecvError(t *testing.T) {
	b := &Backend{}
	rtt := newRttProbeScheduler(t.Context(), func(i int) *Backend {
		if i == 3 {
			return b
		}
		return nil
	}, func() []int { return []int{3} }, nil)
	rtt.enableAbsOwd(5000)
	rtt.absOwdEpoch = 7

	orig := globalClockCalib
	globalClockCalib = &cachedClockCalib{
		readFn: func() clockCalibration {
			return clockCalibration{Synced: true, MaxErrorUS: 500, State: clockStateCalibrated}
		},
		nowFn: time.Now,
	}
	defer func() { globalClockCalib = orig }()

	now := time.Now()
	base := uint64(1_700_000_000_000_000_000)
	rtt.absOwdPending[42] = absOwdPendingProbe{connIndex: 3, issued: now, sendMaxErrUS: 4800}
	mkReply := func(epoch uint32, srcConn int) absOwdInboundFrame {
		return absOwdInboundFrame{
			fr: absOwdFrame{
				kind:           controlKindAbsOwdReply,
				flags:          0,
				epoch:          epoch,
				sequence:       42,
				sendWallNS:     base,
				peerRecvWallNS: base + 10_000_000,
				peerSendWallNS: base + 11_000_000,
				peerMaxErrUS:   400,
			},
			srcConn: srcConn,
			recvAt:  now,
		}
	}
	rtt.handleAbsOwdFrame(mkReply(6, 3))
	if _, ok := rtt.absOwdPending[42]; !ok {
		t.Fatal("wrong epoch must not consume pending probe")
	}
	rtt.handleAbsOwdFrame(mkReply(7, 9))
	if _, ok := rtt.absOwdPending[42]; !ok {
		t.Fatal("wrong srcConn must not consume pending probe")
	}
	// sendMaxErrUS(4800) + peerMaxErrUS(400) = 5200 > maxBound(5000), even though recv MaxErrorUS=500.
	rtt.handleAbsOwdFrame(mkReply(7, 3))
	if _, ok := rtt.absOwdPending[42]; ok {
		t.Fatal("matching epoch+srcConn should consume pending probe")
	}
	avail, st, _, _, unc := b.absOwd.snapshot(uint64(now.UnixMilli()))
	if avail || st != clockStateErrBound || unc != 5200 {
		t.Fatalf("expected error_bound_exceeded from max(send,recv), got avail=%v st=%s unc=%d", avail, st, unc)
	}
}

func TestAbsOwdStateStaleness(t *testing.T) {
	var a absOwdState
	a.configure(true, 5000)
	now := uint64(time.Now().UnixMilli())
	a.record(absOwdSample{OK: true, State: clockStateCalibrated, FwdUS: 12000, RetUS: 8000, UncertaintyUS: 1500}, now)
	avail, st, f, r, u := a.snapshot(now + 1000)
	if !avail || st != clockStateCalibrated || f != 12000 || r != 8000 || u != 1500 {
		t.Fatalf("fresh snapshot unexpected: avail=%v st=%s f=%d r=%d u=%d", avail, st, f, r, u)
	}
	avail, st, _, _, _ = a.snapshot(now + uint64(absOwdStaleAfter/time.Millisecond) + 1)
	if avail || st != clockStateWaiting {
		t.Fatalf("stale snapshot should degrade to waiting: avail=%v st=%s", avail, st)
	}
}
