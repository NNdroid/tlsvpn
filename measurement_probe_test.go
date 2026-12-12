package main

import (
	"encoding/hex"
	"testing"
)

func TestMeasurementProbeWireGoldenVectors(t *testing.T) {
	probe := appendMeasurementProbeFrame(nil, 0x01020304, 0x05060708, 3)
	wireProbe := append(make([]byte, 10), probe...)
	patchMeasurementSendTS(wireProbe, 0x1112131415161718)
	wantProbe := "0800010203040506070800000003111213141516171800000000000000000000000000000000"
	if got := hex.EncodeToString(wireProbe[10:]); got != wantProbe {
		t.Fatalf("probe wire = %s, want %s", got, wantProbe)
	}
	fr, err := parseMeasurementProbeFrame(wireProbe[10:])
	if err != nil || fr.kind != controlKindMeasurementProbe || fr.epoch != 0x01020304 ||
		fr.sequence != 0x05060708 || fr.replyOn != 3 || fr.sendNS != 0x1112131415161718 {
		t.Fatalf("probe parse = %+v, %v", fr, err)
	}

	reply := appendMeasurementReplyFrame(nil, 0x01020304, 0x05060708, 0x1112131415161718, 0x191a1b1c1d1e1f20)
	wireReply := append(make([]byte, 10), reply...)
	patchMeasurementReplyTS(wireReply, 0x2122232425262728)
	wantReply := "09000102030405060708000000001112131415161718191a1b1c1d1e1f202122232425262728"
	if got := hex.EncodeToString(wireReply[10:]); got != wantReply {
		t.Fatalf("reply wire = %s, want %s", got, wantReply)
	}
	fr, err = parseMeasurementProbeFrame(wireReply[10:])
	if err != nil || fr.kind != controlKindMeasurementReply || fr.epoch != 0x01020304 ||
		fr.sequence != 0x05060708 || fr.sendNS != 0x1112131415161718 ||
		fr.peerRecvNS != 0x191a1b1c1d1e1f20 || fr.peerSendNS != 0x2122232425262728 {
		t.Fatalf("reply parse = %+v, %v", fr, err)
	}
}

func TestMeasurementProbeRejectsMalformedFrames(t *testing.T) {
	frame := appendMeasurementProbeFrame(nil, 1, 1, 0)
	if _, err := parseMeasurementProbeFrame(frame[:len(frame)-1]); err == nil {
		t.Fatal("short frame accepted")
	}
	frame[1] = 1
	if _, err := parseMeasurementProbeFrame(frame); err == nil {
		t.Fatal("nonzero flags accepted")
	}
	frame = appendMeasurementProbeFrame(nil, 0, 1, 0)
	if _, err := parseMeasurementProbeFrame(frame); err == nil {
		t.Fatal("zero epoch accepted")
	}
}

func TestMeasurementIdentityRotatesEpochAtSequenceWrap(t *testing.T) {
	epoch, sequence, rolled := nextMeasurementIdentity(7, ^uint32(0))
	if epoch != 8 || sequence != 1 || !rolled {
		t.Fatalf("wrap identity = (%d,%d,%v), want (8,1,true)", epoch, sequence, rolled)
	}
	epoch, sequence, rolled = nextMeasurementIdentity(0, 0)
	if epoch != 1 || sequence != 1 || rolled {
		t.Fatalf("initial identity = (%d,%d,%v), want (1,1,false)", epoch, sequence, rolled)
	}
}
