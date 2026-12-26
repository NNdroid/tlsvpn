package main

import (
	"encoding/binary"
	"errors"
	"sync"
	"sync/atomic"
	"time"
)

// Calibrated absolute one-way delay measurement frames (negotiated on v7 via
// handshake flag `abs_owd`). Separate from monotonic 0x08/0x09 frames so RTT,
// jitter, and loss remain immune to wall-clock steps.
const (
	controlKindAbsOwdProbe byte = 0x0A
	controlKindAbsOwdReply byte = 0x0B

	absOwdWireLen            = 42
	absOwdOffKind            = 0
	absOwdOffFlags           = 1
	absOwdOffEpoch           = 2
	absOwdOffSequence        = 6
	absOwdOffSendWallNS      = 10
	absOwdOffPeerRecvWallNS  = 18
	absOwdOffPeerSendWallNS  = 26
	absOwdOffPeerMaxErrUS    = 34
	absOwdOffReserved        = 38

	absOwdFlagPeerUnsynced byte = 0x01

	defaultClockMaxErrorUS = 5000
	minClockMaxErrorUS     = 100
	maxClockMaxErrorUS     = 1_000_000
	absOwdStaleAfter       = 30 * time.Second
	clockCalibCacheTTL     = 2 * time.Second

	clockStateUnavailable   = "unavailable"
	clockStateDisabled      = "disabled"
	clockStatePeerUnsup     = "peer_unsupported"
	clockStateUnsupportedOS = "unsupported_os"
	clockStateUnsynced      = "unsynced"
	clockStateErrBound      = "error_bound_exceeded"
	clockStateWaiting       = "waiting"
	clockStateCalibrated    = "calibrated"
)

var errAbsOwdMalformed = errors.New("malformed abs_owd frame")

type clockCalibration struct {
	Synced     bool
	MaxErrorUS uint64
	EstErrorUS uint64
	State      string
	Source     string
}

type cachedClockCalib struct {
	mu      sync.Mutex
	at      time.Time
	calib   clockCalibration
	readFn  func() clockCalibration
	nowFn   func() time.Time
}

var globalClockCalib = &cachedClockCalib{
	readFn: readSystemClockCalibration,
	nowFn:  time.Now,
}

func (c *cachedClockCalib) get() clockCalibration {
	c.mu.Lock()
	defer c.mu.Unlock()
	now := c.nowFn()
	if !c.at.IsZero() && now.Sub(c.at) < clockCalibCacheTTL {
		return c.calib
	}
	cal := c.readFn()
	c.at = now
	c.calib = cal
	return cal
}

type absOwdFrame struct {
	kind           byte
	flags          byte
	epoch          uint32
	sequence       uint32
	sendWallNS     uint64
	peerRecvWallNS uint64
	peerSendWallNS uint64
	peerMaxErrUS   uint32
}

func appendAbsOwdProbeFrame(dst []byte, epoch, seq uint32) []byte {
	start := len(dst)
	dst = append(dst, make([]byte, absOwdWireLen)...)
	dst[start+absOwdOffKind] = controlKindAbsOwdProbe
	binary.BigEndian.PutUint32(dst[start+absOwdOffEpoch:start+absOwdOffEpoch+4], epoch)
	binary.BigEndian.PutUint32(dst[start+absOwdOffSequence:start+absOwdOffSequence+4], seq)
	return dst
}

func appendAbsOwdReplyFrame(dst []byte, flags byte, epoch, seq uint32, sendWallNS, peerRecvWallNS uint64, peerMaxErrUS uint32) []byte {
	start := len(dst)
	dst = append(dst, make([]byte, absOwdWireLen)...)
	dst[start+absOwdOffKind] = controlKindAbsOwdReply
	dst[start+absOwdOffFlags] = flags
	binary.BigEndian.PutUint32(dst[start+absOwdOffEpoch:start+absOwdOffEpoch+4], epoch)
	binary.BigEndian.PutUint32(dst[start+absOwdOffSequence:start+absOwdOffSequence+4], seq)
	binary.BigEndian.PutUint64(dst[start+absOwdOffSendWallNS:start+absOwdOffSendWallNS+8], sendWallNS)
	binary.BigEndian.PutUint64(dst[start+absOwdOffPeerRecvWallNS:start+absOwdOffPeerRecvWallNS+8], peerRecvWallNS)
	binary.BigEndian.PutUint32(dst[start+absOwdOffPeerMaxErrUS:start+absOwdOffPeerMaxErrUS+4], peerMaxErrUS)
	return dst
}

func parseAbsOwdFrame(payload []byte) (absOwdFrame, error) {
	if len(payload) != absOwdWireLen {
		return absOwdFrame{}, errAbsOwdMalformed
	}
	kind := payload[absOwdOffKind]
	flags := payload[absOwdOffFlags]
	if kind != controlKindAbsOwdProbe && kind != controlKindAbsOwdReply {
		return absOwdFrame{}, errAbsOwdMalformed
	}
	if kind == controlKindAbsOwdProbe && flags != 0 {
		return absOwdFrame{}, errAbsOwdMalformed
	}
	if kind == controlKindAbsOwdReply && (flags&^absOwdFlagPeerUnsynced) != 0 {
		return absOwdFrame{}, errAbsOwdMalformed
	}
	reserved := binary.BigEndian.Uint32(payload[absOwdOffReserved : absOwdOffReserved+4])
	if reserved != 0 {
		return absOwdFrame{}, errAbsOwdMalformed
	}
	fr := absOwdFrame{
		kind:           kind,
		flags:          flags,
		epoch:          binary.BigEndian.Uint32(payload[absOwdOffEpoch : absOwdOffEpoch+4]),
		sequence:       binary.BigEndian.Uint32(payload[absOwdOffSequence : absOwdOffSequence+4]),
		sendWallNS:     binary.BigEndian.Uint64(payload[absOwdOffSendWallNS : absOwdOffSendWallNS+8]),
		peerRecvWallNS: binary.BigEndian.Uint64(payload[absOwdOffPeerRecvWallNS : absOwdOffPeerRecvWallNS+8]),
		peerSendWallNS: binary.BigEndian.Uint64(payload[absOwdOffPeerSendWallNS : absOwdOffPeerSendWallNS+8]),
		peerMaxErrUS:   binary.BigEndian.Uint32(payload[absOwdOffPeerMaxErrUS : absOwdOffPeerMaxErrUS+4]),
	}
	if fr.epoch == 0 || fr.sequence == 0 || fr.sendWallNS == 0 {
		return absOwdFrame{}, errAbsOwdMalformed
	}
	if kind == controlKindAbsOwdProbe && (fr.peerRecvWallNS != 0 || fr.peerSendWallNS != 0 || fr.peerMaxErrUS != 0) {
		return absOwdFrame{}, errAbsOwdMalformed
	}
	if kind == controlKindAbsOwdReply {
		if fr.peerRecvWallNS == 0 || fr.peerSendWallNS == 0 {
			return absOwdFrame{}, errAbsOwdMalformed
		}
		if (flags&absOwdFlagPeerUnsynced) != 0 && fr.peerMaxErrUS != 0 {
			return absOwdFrame{}, errAbsOwdMalformed
		}
	}
	return fr, nil
}

func isAbsOwdFrame(payload []byte) bool {
	_, err := parseAbsOwdFrame(payload)
	return err == nil
}

func patchAbsOwdSendWallTS(sendBuffer []byte, wallNS uint64) {
	off := 10 + absOwdOffSendWallNS
	if off+8 <= len(sendBuffer) {
		binary.BigEndian.PutUint64(sendBuffer[off:off+8], wallNS)
	}
}

func patchAbsOwdReplyWallTS(sendBuffer []byte, wallNS uint64) {
	off := 10 + absOwdOffPeerSendWallNS
	if off+8 <= len(sendBuffer) {
		binary.BigEndian.PutUint64(sendBuffer[off:off+8], wallNS)
	}
}

func effectiveAbsOwdMaxErrUS(a, b uint32) uint32 {
	if a == 0 {
		a = defaultClockMaxErrorUS
	}
	if b == 0 {
		b = defaultClockMaxErrorUS
	}
	if a < b {
		return a
	}
	return b
}

type absOwdSample struct {
	OK            bool
	State         string
	FwdUS         uint64
	RetUS         uint64
	UncertaintyUS uint64
}

// evalAbsOwdSample validates a 4-wall-timestamp sample against independent
// kernel error bounds. Rejects unsynced clocks, excessive error bounds, clock
// steps, and physically inconsistent sums.
func evalAbsOwdSample(
	localSynced bool,
	localMaxErrUS uint64,
	peerSynced bool,
	peerMaxErrUS uint64,
	maxBoundUS uint64,
	sendWallNS uint64,
	peerRecvWallNS uint64,
	peerSendWallNS uint64,
	localRecvWallNS uint64,
) absOwdSample {
	if !localSynced || !peerSynced {
		return absOwdSample{State: clockStateUnsynced}
	}
	uncUS := localMaxErrUS + peerMaxErrUS
	if maxBoundUS == 0 {
		maxBoundUS = defaultClockMaxErrorUS
	}
	if localMaxErrUS > maxBoundUS || peerMaxErrUS > maxBoundUS || uncUS > maxBoundUS {
		return absOwdSample{State: clockStateErrBound, UncertaintyUS: uncUS}
	}
	fwdNS := int64(peerRecvWallNS) - int64(sendWallNS)
	retNS := int64(localRecvWallNS) - int64(peerSendWallNS)
	rttNS := int64(localRecvWallNS) - int64(sendWallNS)
	uncNS := int64(uncUS) * 1000
	if rttNS < 0 || fwdNS < -uncNS || retNS < -uncNS || fwdNS+retNS > rttNS+uncNS {
		return absOwdSample{State: clockStateUnsynced, UncertaintyUS: uncUS}
	}
	if fwdNS < 0 {
		fwdNS = 0
	}
	if retNS < 0 {
		retNS = 0
	}
	return absOwdSample{
		OK:            true,
		State:         clockStateCalibrated,
		FwdUS:         uint64(fwdNS / 1000),
		RetUS:         uint64(retNS / 1000),
		UncertaintyUS: uncUS,
	}
}

// absOwdState holds per-Backend calibrated absolute one-way delay state.
type absOwdState struct {
	enabled    atomic.Bool
	maxBoundUS atomic.Uint32
	available  atomic.Bool
	state      atomic.Value // string
	fwdUS      atomic.Uint64
	retUS      atomic.Uint64
	uncUS      atomic.Uint64
	updatedMs  atomic.Uint64
}

func (a *absOwdState) configure(enabled bool, maxBoundUS uint32) {
	a.enabled.Store(enabled)
	if maxBoundUS == 0 {
		maxBoundUS = defaultClockMaxErrorUS
	}
	a.maxBoundUS.Store(maxBoundUS)
	if !enabled {
		a.available.Store(false)
		a.state.Store(clockStateDisabled)
	} else if !a.available.Load() {
		a.state.Store(clockStateWaiting)
	}
}

func (a *absOwdState) record(sample absOwdSample, nowMs uint64) {
	a.state.Store(sample.State)
	a.uncUS.Store(sample.UncertaintyUS)
	if sample.OK {
		a.fwdUS.Store(sample.FwdUS)
		a.retUS.Store(sample.RetUS)
		a.updatedMs.Store(nowMs)
		a.available.Store(true)
	} else {
		a.available.Store(false)
	}
}

func (a *absOwdState) snapshot(nowMs uint64) (avail bool, state string, fwdUS, retUS, uncUS uint64) {
	if !a.enabled.Load() {
		return false, clockStateUnavailable, 0, 0, 0
	}
	if v, ok := a.state.Load().(string); ok && v != "" {
		state = v
	} else {
		state = clockStateWaiting
	}
	uncUS = a.uncUS.Load()
	if !a.available.Load() {
		return false, state, 0, 0, uncUS
	}
	updated := a.updatedMs.Load()
	if updated == 0 || nowMs > updated+uint64(absOwdStaleAfter/time.Millisecond) {
		return false, clockStateWaiting, 0, 0, uncUS
	}
	return true, clockStateCalibrated, a.fwdUS.Load(), a.retUS.Load(), uncUS
}
