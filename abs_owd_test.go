package main

import (
	"encoding/hex"
	"testing"
	"time"
)

func TestAbsOwdWireLayoutAndValidation(t *testing.T) {
	// Shared Go/Rust golden vector: 42 bytes fixed layout.
	probe := make([]byte, 10)
	probe = appendAbsOwdProbeFrame(probe, 0x01020304, 1500)
	patchAbsOwdSendWallTS(probe, 0x1112131415161718)
	const wantProbe = "0a0001020304000005dc1112131415161718000000000000000000000000000000000000000000000000"
	if got := hex.EncodeToString(probe[10:]); got != wantProbe {
		t.Fatalf("abs_owd probe=%s want=%s", got, wantProbe)
	}
	fr, err := parseAbsOwdFrame(probe[10:])
	if err != nil {
		t.Fatalf("parse probe: %v", err)
	}
	if fr.kind != controlKindAbsOwdProbe || fr.sequence != 0x01020304 || fr.sendMaxErrUS != 1500 || fr.sendWallNS != 0x1112131415161718 {
		t.Fatalf("unexpected probe: %+v", fr)
	}

	reply := make([]byte, 10)
	reply = appendAbsOwdReplyFrame(reply, 0x01020304, 1500, 0x1112131415161718, 0x191a1b1c1d1e1f20, 1200)
	patchAbsOwdReplyWallTS(reply, 0x2122232425262728)
	const wantReply = "0b0001020304000005dc1112131415161718191a1b1c1d1e1f202122232425262728000004b000000000"
	if got := hex.EncodeToString(reply[10:]); got != wantReply {
		t.Fatalf("abs_owd reply=%s want=%s", got, wantReply)
	}
	rfr, err := parseAbsOwdFrame(reply[10:])
	if err != nil {
		t.Fatalf("parse reply: %v", err)
	}
	if rfr.kind != controlKindAbsOwdReply || rfr.peerMaxErrUS != 1200 || rfr.peerSendWallNS != 0x2122232425262728 {
		t.Fatalf("unexpected reply: %+v", rfr)
	}

	// Malformed checks: short frame, nonzero flags, nonzero reserved.
	if _, err := parseAbsOwdFrame(probe[10 : len(probe)-1]); err == nil {
		t.Fatal("accepted short abs_owd frame")
	}
	badFlags := append([]byte(nil), probe[10:]...)
	badFlags[absOwdOffFlags] = 1
	if _, err := parseAbsOwdFrame(badFlags); err == nil {
		t.Fatal("accepted abs_owd frame with nonzero flags")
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
	probe := appendAbsOwdProbeFrame(nil, 1, 500)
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
