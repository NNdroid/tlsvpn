package main

import (
	"encoding/hex"
	"testing"
)

func TestProtocolV3VersionAndControlKinds(t *testing.T) {
	if protocolVersion != 7 {
		t.Fatalf("protocolVersion=%d want=7 (v7: directional measurement frames)", protocolVersion)
	}
	for _, kind := range []byte{controlKindActivePaths} {
		got, err := parseControlKind([]byte{kind})
		if err != nil || got != kind {
			t.Fatalf("kind=0x%02x got=0x%02x err=%v", kind, got, err)
		}
	}
	// 0x07 帧编解码往返 + 长度/类型拒绝
	bm := uint16(0b0000000000100101)
	buf := appendActivePathsFrame(nil, bm)
	if len(buf) != activePathsWireLen {
		t.Fatalf("active-paths wire len=%d want %d", len(buf), activePathsWireLen)
	}
	if got, ok := parseActivePathsFrame(buf); !ok || got != bm {
		t.Fatalf("roundtrip got=%d ok=%v want %d", got, ok, bm)
	}
	if _, ok := parseActivePathsFrame(buf[:activePathsWireLen-1]); ok {
		t.Fatal("accepted short active-paths frame")
	}
	if _, ok := parseActivePathsFrame(append(buf, 0)); ok {
		t.Fatal("accepted long active-paths frame")
	}
	if isActivePathsFrame(appendRttProbeFrame(nil, 1, 2)) {
		t.Fatal("misidentified rtt probe as active-paths frame")
	}
	for _, kind := range []byte{controlKindFECParity, controlKindFECMode, controlKindMeasurementProbe, controlKindMeasurementReply} {
		got, err := parseControlKind([]byte{kind})
		if err != nil || got != kind {
			t.Fatalf("kind=0x%02x got=0x%02x err=%v", kind, got, err)
		}
	}
	for _, retired := range []byte{controlKindRttProbe, controlKindRttReply, controlKindClockProbe, controlKindClockReply} {
		if _, err := parseControlKind([]byte{retired}); err == nil {
			t.Fatalf("retired v6 control kind 0x%02x was accepted in v7", retired)
		}
	}
	if _, err := parseControlKind([]byte{0x7f}); err == nil {
		t.Fatal("unknown v3 control kind was accepted")
	}
	if _, err := parseControlKind(nil); err == nil {
		t.Fatal("empty keepalive payload was accepted as typed control")
	}
}

func TestProtocolV3FECModeWireLayout(t *testing.T) {
	payload := appendFECModeControl(nil, fecModeControl{
		Generation: 0x0102030405060708,
		Op:         fecControlSuspend,
		Boundary:   9,
	})
	const want = "02010000010203040506070800000009"
	if got := hex.EncodeToString(payload); got != want {
		t.Fatalf("FEC_MODE payload=%s want=%s", got, want)
	}
	ctrl, ok := parseFECModeControl(payload)
	if !ok || ctrl.Generation != 0x0102030405060708 || ctrl.Op != fecControlSuspend || ctrl.Boundary != 9 {
		t.Fatalf("decoded control=%+v ok=%v", ctrl, ok)
	}
}

func TestProtocolV3DecoderRejectsUnknownOrMalformedControls(t *testing.T) {
	d := NewFECDecoder(4, nil, nil)
	if err := d.OnControl([]byte{0x7f, 1, 2, 3}); err == nil {
		t.Fatal("unknown typed control was silently ignored")
	}
	for _, retired := range []byte{controlKindRttProbe, controlKindRttReply, controlKindClockProbe, controlKindClockReply} {
		if err := d.OnControl([]byte{retired}); err == nil {
			t.Fatalf("retired v6 control kind 0x%02x was silently consumed by FEC", retired)
		}
	}
	bad := appendFECModeControl(nil, fecModeControl{Generation: 1, Op: fecControlSuspend, Boundary: 5})
	bad[2] = 1 // flags are reserved and MUST be zero in v3.
	if err := d.OnControl(bad); err == nil {
		t.Fatal("malformed FEC_MODE was silently ignored")
	}
}

func TestProtocolV3ParityUsesTypedControlKind(t *testing.T) {
	e := newFECEncoder(2, nil)
	if p := e.add(VPNFrame{Seq: 1, Data: []byte{1, 2}}); p != nil {
		putFrame(p)
		t.Fatal("unexpected early parity")
	}
	p := e.add(VPNFrame{Seq: 2, Data: []byte{3, 4}})
	if p == nil {
		t.Fatal("missing parity")
	}
	defer putFrame(p)
	if p[0] != controlKindFECParity {
		t.Fatalf("parity kind=0x%02x want=0x%02x", p[0], controlKindFECParity)
	}
	if err := NewFECDecoder(2, nil, nil).OnControl(p); err != nil {
		t.Fatalf("valid FEC_PARITY control rejected: %v", err)
	}
}
