package main

import (
	"encoding/hex"
	"testing"
)

func TestMeasurementProbeWireGoldenVectors(t *testing.T) {
	probe := appendMeasurementProbeFrame(nil, 0x01020304, 0x05060708, 3)
	patchMeasurementSendTS(append(make([]byte, 10), probe...), 0x1112131415161718)
	wireProbe := append(make([]byte, 10), probe...)
	patchMeasurementSendTS(wireProbe, 0x1112131415161718)
	wantProbe := "080001020304050607080000000311121314151617180000000000000000"
	if got := hex.EncodeToString(wireProbe[10:]); got != wantProbe {
		t.Fatalf("probe wire = %s, want %s", got, wantProbe)
	}
	fr, err := parseMeasurementProbeFrame(wireProbe[10:])
	if err != nil || fr.kind != controlKindMeasurementProbe || fr.epoch != 0x01020304 ||
		fr.sequence != 0x05060708 || fr.replyOn != 3 || fr.sendNS != 0x1112131415161718 {
		t.Fatalf("probe parse = %+v, %v", fr, err)
	}

	reply := appendMeasurementReplyFrame(nil, 0x01020304, 0x05060708, 0x1112131415161718)
	wireReply := append(make([]byte, 10), reply...)
	patchMeasurementReplyTS(wireReply, 0x2122232425262728)
	wantReply := "090001020304050607080000000011121314151617182122232425262728"
	if got := hex.EncodeToString(wireReply[10:]); got != wantReply {
		t.Fatalf("reply wire = %s, want %s", got, wantReply)
	}
	fr, err = parseMeasurementProbeFrame(wireReply[10:])
	if err != nil || fr.kind != controlKindMeasurementReply || fr.epoch != 0x01020304 ||
		fr.sequence != 0x05060708 || fr.sendNS != 0x1112131415161718 ||
		fr.replySendNS != 0x2122232425262728 {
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
