package main

import (
	"encoding/binary"
	"errors"
)

// Protocol-v7 paired probes carry timestamps in each endpoint's local monotonic
// domain. Cross-host timestamps are never subtracted directly.
const (
	controlKindMeasurementProbe byte = 0x08
	controlKindMeasurementReply byte = 0x09

	measurementProbeWireLen = 38
	measurementOffKind      = 0
	measurementOffFlags     = 1
	measurementOffEpoch     = 2
	measurementOffSequence  = 6
	measurementOffReplyOn   = 10
	measurementOffSendNS    = 14
	measurementOffPeerRecvNS = 22
	measurementOffPeerSendNS = 30
)

// nextMeasurementIdentity advances the per-session 32-bit sequence. On wrap,
// rotate the epoch so trackers never mistake sequence 1 for an old late packet.
func nextMeasurementIdentity(epoch, sequence uint32) (uint32, uint32, bool) {
	if epoch == 0 {
		epoch = 1
	}
	if sequence == ^uint32(0) {
		epoch++
		if epoch == 0 {
			epoch = 1
		}
		return epoch, 1, true
	}
	sequence++
	if sequence == 0 {
		sequence = 1
	}
	return epoch, sequence, false
}

var errMeasurementProbeMalformed = errors.New("malformed directional measurement frame")

type measurementProbeFrame struct {
	kind        byte
	epoch       uint32
	sequence    uint32
	replyOn     uint32
	sendNS      uint64
	peerRecvNS  uint64
	peerSendNS  uint64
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

func appendMeasurementReplyFrame(dst []byte, epoch, sequence uint32, sendNS, peerRecvNS uint64) []byte {
	start := len(dst)
	dst = append(dst, make([]byte, measurementProbeWireLen)...)
	dst[start+measurementOffKind] = controlKindMeasurementReply
	binary.BigEndian.PutUint32(dst[start+measurementOffEpoch:start+measurementOffEpoch+4], epoch)
	binary.BigEndian.PutUint32(dst[start+measurementOffSequence:start+measurementOffSequence+4], sequence)
	binary.BigEndian.PutUint64(dst[start+measurementOffSendNS:start+measurementOffSendNS+8], sendNS)
	binary.BigEndian.PutUint64(dst[start+measurementOffPeerRecvNS:start+measurementOffPeerRecvNS+8], peerRecvNS)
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
		peerRecvNS: binary.BigEndian.Uint64(payload[measurementOffPeerRecvNS:measurementOffPeerRecvNS+8]),
		peerSendNS: binary.BigEndian.Uint64(payload[measurementOffPeerSendNS:measurementOffPeerSendNS+8]),
	}
	if fr.epoch == 0 || fr.sequence == 0 || fr.sendNS == 0 {
		return measurementProbeFrame{}, errMeasurementProbeMalformed
	}
	if kind == controlKindMeasurementProbe && (fr.peerRecvNS != 0 || fr.peerSendNS != 0) {
		return measurementProbeFrame{}, errMeasurementProbeMalformed
	}
	if kind == controlKindMeasurementReply && (fr.replyOn != 0 || fr.peerRecvNS == 0 || fr.peerSendNS == 0) {
		return measurementProbeFrame{}, errMeasurementProbeMalformed
	}
	return fr, nil
}

func isMeasurementProbeFrame(payload []byte) bool {
	_, err := parseMeasurementProbeFrame(payload)
	return err == nil
}

func patchMeasurementSendTS(sendBuffer []byte, nowNS uint64) {
	patchMeasurementTimestamp(sendBuffer, measurementOffSendNS, nowNS)
}

func patchMeasurementReplyTS(sendBuffer []byte, nowNS uint64) {
	patchMeasurementTimestamp(sendBuffer, measurementOffPeerSendNS, nowNS)
}

func patchMeasurementTimestamp(sendBuffer []byte, fieldOffset int, nowNS uint64) {
	off := 10 + fieldOffset
	if off+8 <= len(sendBuffer) {
		binary.BigEndian.PutUint64(sendBuffer[off:off+8], nowNS)
	}
}
