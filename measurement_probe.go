package main

import (
	"encoding/binary"
	"errors"
)

// Directional measurement protocol v7. Probe and reply carry a session epoch,
// a monotonic sequence, the sender's monotonic timestamp, and (reply only) the
// responder's monotonic send timestamp. The peer never subtracts timestamps
// from different hosts; it uses same-direction interval deltas instead.
const (
	controlKindMeasurementProbe byte = 0x08
	controlKindMeasurementReply byte = 0x09

	measurementProbeWireLen = 30
	measurementOffKind      = 0
	measurementOffFlags     = 1
	measurementOffEpoch     = 2
	measurementOffSequence  = 6
	measurementOffReplyOn   = 10
	measurementOffSendNS    = 14
	measurementOffReplyNS   = 22
)

var errMeasurementProbeMalformed = errors.New("malformed directional measurement frame")

type measurementProbeFrame struct {
	kind       byte
	epoch      uint32
	sequence   uint32
	replyOn    uint32
	sendNS     uint64
	replySendNS uint64
}

func appendMeasurementProbeFrame(dst []byte, epoch, sequence, replyOn uint32) []byte {
	start := len(dst)
	dst = append(dst, make([]byte, measurementProbeWireLen)...)
	dst[start+measurementOffKind] = controlKindMeasurementProbe
	binary.BigEndian.PutUint32(dst[start+measurementOffEpoch:start+measurementOffEpoch+4], epoch)
	binary.BigEndian.PutUint32(dst[start+measurementOffSequence:start+measurementOffSequence+4], sequence)
	binary.BigEndian.PutUint32(dst[start+measurementOffReplyOn:start+measurementOffReplyOn+4], replyOn)
	return dst
}

func appendMeasurementReplyFrame(dst []byte, epoch, sequence uint32, sendNS uint64) []byte {
	start := len(dst)
	dst = append(dst, make([]byte, measurementProbeWireLen)...)
	dst[start+measurementOffKind] = controlKindMeasurementReply
	binary.BigEndian.PutUint32(dst[start+measurementOffEpoch:start+measurementOffEpoch+4], epoch)
	binary.BigEndian.PutUint32(dst[start+measurementOffSequence:start+measurementOffSequence+4], sequence)
	binary.BigEndian.PutUint64(dst[start+measurementOffSendNS:start+measurementOffSendNS+8], sendNS)
	return dst
}

func parseMeasurementProbeFrame(payload []byte) (measurementProbeFrame, error) {
	if len(payload) != measurementProbeWireLen || payload[measurementOffFlags] != 0 {
		return measurementProbeFrame{}, errMeasurementProbeMalformed
	}
	kind := payload[measurementOffKind]
	if kind != controlKindMeasurementProbe && kind != controlKindMeasurementReply {
		return measurementProbeFrame{}, errMeasurementProbeMalformed
	}
	fr := measurementProbeFrame{
		kind: kind,
		epoch: binary.BigEndian.Uint32(payload[measurementOffEpoch:measurementOffEpoch+4]),
		sequence: binary.BigEndian.Uint32(payload[measurementOffSequence:measurementOffSequence+4]),
		replyOn: binary.BigEndian.Uint32(payload[measurementOffReplyOn:measurementOffReplyOn+4]),
		sendNS: binary.BigEndian.Uint64(payload[measurementOffSendNS:measurementOffSendNS+8]),
		replySendNS: binary.BigEndian.Uint64(payload[measurementOffReplyNS:measurementOffReplyNS+8]),
	}
	if fr.epoch == 0 || fr.sequence == 0 || fr.sendNS == 0 {
		return measurementProbeFrame{}, errMeasurementProbeMalformed
	}
	if kind == controlKindMeasurementProbe && fr.replySendNS != 0 {
		return measurementProbeFrame{}, errMeasurementProbeMalformed
	}
	if kind == controlKindMeasurementReply && (fr.replyOn != 0 || fr.replySendNS == 0) {
		return measurementProbeFrame{}, errMeasurementProbeMalformed
	}
	return fr, nil
}

func isMeasurementProbeFrame(payload []byte) bool {
	if len(payload) != measurementProbeWireLen {
		return false
	}
	return payload[measurementOffKind] == controlKindMeasurementProbe ||
		payload[measurementOffKind] == controlKindMeasurementReply
}

// Patch the timestamp in the sender's monotonic clock domain immediately
// before the TLS write. Probe and reply timestamps occupy distinct fields.
func patchMeasurementSendTS(sendBuffer []byte, nowNS uint64) {
	patchMeasurementTimestamp(sendBuffer, measurementOffSendNS, nowNS)
}

func patchMeasurementReplyTS(sendBuffer []byte, nowNS uint64) {
	patchMeasurementTimestamp(sendBuffer, measurementOffReplyNS, nowNS)
}

func patchMeasurementTimestamp(sendBuffer []byte, fieldOffset int, nowNS uint64) {
	off := 10 + fieldOffset
	if off+8 > len(sendBuffer) {
		return
	}
	binary.BigEndian.PutUint64(sendBuffer[off:off+8], nowNS)
}
