package main

import (
	"context"
	"fmt"
	mathrand "math/rand/v2"
	"net"
	"sort"
	"sync"
	"sync/atomic"
	"time"
)

const (
	ecmpModeHybrid = "hybrid"
	ecmpModeRace   = "race"
	ecmpModePool   = "pool"

	ecmpDefaultPortMin               = 32768
	ecmpDefaultPortMax               = 60999
	ecmpDefaultRaceCount             = 4
	ecmpDefaultPoolSize              = 16
	ecmpDefaultProbeTimeoutMs        = 500
	ecmpDefaultProbeIntervalMs       = 250
	ecmpDefaultMaxConcurrency        = 2
	ecmpDefaultCooldownSec           = 125
	ecmpDefaultQualityTTLMin         = 60
	ecmpDefaultAutoRedialRatio       = 1.5
	ecmpDefaultAutoRedialMinExcessMs = 5
	ecmpDefaultAutoRedialHoldSec     = 30
	ecmpDefaultAutoRedialCooldownSec = 180

	ecmpMaxTargetSamples  = 64
	ecmpMaxControlSamples = 32
	ecmpMaxPoolAttempts   = 3
)

// ECMPConfig controls client-side ECMP source-port dialing and optional
// degraded-connection auto-redial. Zero wire-protocol changes are required:
// the client simply binds SO_MARK-tagged outbound sockets to selected source
// ports before connect().
type ECMPConfig struct {
	Enabled               bool    `json:"enabled,omitempty"`
	Mode                  string  `json:"mode,omitempty"` // "hybrid" (default) | "race" | "pool"
	PortMin               int     `json:"port_min,omitempty"`
	PortMax               int     `json:"port_max,omitempty"`
	RaceCount             int     `json:"race_count,omitempty"`
	PoolSize              int     `json:"pool_size,omitempty"`
	ProbeTimeoutMs        int     `json:"probe_timeout_ms,omitempty"`
	ProbeIntervalMs       int     `json:"probe_interval_ms,omitempty"`
	MaxConcurrency        int     `json:"max_concurrency,omitempty"`
	CooldownSec           int     `json:"cooldown_sec,omitempty"`
	QualityTTLMin         int     `json:"quality_ttl_min,omitempty"`
	MinGainUs             int     `json:"min_gain_us,omitempty"`
	AutoRedial            bool    `json:"auto_redial,omitempty"`
	AutoRedialRatio       float64 `json:"auto_redial_ratio,omitempty"`
	AutoRedialMinExcessMs int     `json:"auto_redial_min_excess_ms,omitempty"`
	AutoRedialHoldSec     int     `json:"auto_redial_hold_sec,omitempty"`
	AutoRedialCooldownSec int     `json:"auto_redial_cooldown_sec,omitempty"`
}

func (e *ECMPConfig) applyDefaults() {
	if e.Mode == "" {
		e.Mode = ecmpModeHybrid
	}
	if e.PortMin == 0 {
		e.PortMin = ecmpDefaultPortMin
	}
	if e.PortMax == 0 {
		e.PortMax = ecmpDefaultPortMax
	}
	if e.RaceCount == 0 {
		e.RaceCount = ecmpDefaultRaceCount
	}
	if e.PoolSize == 0 {
		e.PoolSize = ecmpDefaultPoolSize
	}
	if e.ProbeTimeoutMs == 0 {
		e.ProbeTimeoutMs = ecmpDefaultProbeTimeoutMs
	}
	if e.ProbeIntervalMs == 0 {
		e.ProbeIntervalMs = ecmpDefaultProbeIntervalMs
	}
	if e.MaxConcurrency == 0 {
		e.MaxConcurrency = ecmpDefaultMaxConcurrency
	}
	if e.CooldownSec == 0 {
		e.CooldownSec = ecmpDefaultCooldownSec
	}
	if e.QualityTTLMin == 0 {
		e.QualityTTLMin = ecmpDefaultQualityTTLMin
	}
	if e.AutoRedialRatio == 0 {
		e.AutoRedialRatio = ecmpDefaultAutoRedialRatio
	}
	if e.AutoRedialMinExcessMs == 0 {
		e.AutoRedialMinExcessMs = ecmpDefaultAutoRedialMinExcessMs
	}
	if e.AutoRedialHoldSec == 0 {
		e.AutoRedialHoldSec = ecmpDefaultAutoRedialHoldSec
	}
	if e.AutoRedialCooldownSec == 0 {
		e.AutoRedialCooldownSec = ecmpDefaultAutoRedialCooldownSec
	}
}

func (e *ECMPConfig) Validate(conns int) error {
	switch e.Mode {
	case ecmpModeHybrid, ecmpModeRace, ecmpModePool:
	default:
		return fmt.Errorf("invalid client.ecmp.mode %q (want hybrid, race or pool)", e.Mode)
	}
	if e.PortMin < 1024 || e.PortMin > 65535 {
		return fmt.Errorf("client.ecmp.port_min %d must be in [1024, 65535]", e.PortMin)
	}
	if e.PortMax < 1024 || e.PortMax > 65535 {
		return fmt.Errorf("client.ecmp.port_max %d must be in [1024, 65535]", e.PortMax)
	}
	if e.PortMin > e.PortMax {
		return fmt.Errorf("client.ecmp.port_min %d must be <= port_max %d", e.PortMin, e.PortMax)
	}
	if e.RaceCount < 1 || e.RaceCount > 16 {
		return fmt.Errorf("client.ecmp.race_count %d must be in [1, 16]", e.RaceCount)
	}
	if e.PoolSize < 1 || e.PoolSize > 256 {
		return fmt.Errorf("client.ecmp.pool_size %d must be in [1, 256]", e.PoolSize)
	}
	if e.ProbeTimeoutMs < 50 || e.ProbeTimeoutMs > 10000 {
		return fmt.Errorf("client.ecmp.probe_timeout_ms %d must be in [50, 10000]", e.ProbeTimeoutMs)
	}
	if e.ProbeIntervalMs < 50 || e.ProbeIntervalMs > 60000 {
		return fmt.Errorf("client.ecmp.probe_interval_ms %d must be in [50, 60000]", e.ProbeIntervalMs)
	}
	if e.MaxConcurrency < 1 || e.MaxConcurrency > 8 {
		return fmt.Errorf("client.ecmp.max_concurrency %d must be in [1, 8]", e.MaxConcurrency)
	}
	if e.CooldownSec < 1 || e.CooldownSec > 3600 {
		return fmt.Errorf("client.ecmp.cooldown_sec %d must be in [1, 3600]", e.CooldownSec)
	}
	if e.QualityTTLMin < 1 || e.QualityTTLMin > 1440 {
		return fmt.Errorf("client.ecmp.quality_ttl_min %d must be in [1, 1440]", e.QualityTTLMin)
	}
	if e.MinGainUs < 0 || e.MinGainUs > 5_000_000 {
		return fmt.Errorf("client.ecmp.min_gain_us %d must be in [0, 5000000]", e.MinGainUs)
	}
	if e.AutoRedialRatio < 1.05 || e.AutoRedialRatio > 20.0 {
		return fmt.Errorf("client.ecmp.auto_redial_ratio %.2f must be in [1.05, 20.0]", e.AutoRedialRatio)
	}
	if e.AutoRedialMinExcessMs < 1 || e.AutoRedialMinExcessMs > 5000 {
		return fmt.Errorf("client.ecmp.auto_redial_min_excess_ms %d must be in [1, 5000]", e.AutoRedialMinExcessMs)
	}
	if e.AutoRedialHoldSec < 5 || e.AutoRedialHoldSec > 3600 {
		return fmt.Errorf("client.ecmp.auto_redial_hold_sec %d must be in [5, 3600]", e.AutoRedialHoldSec)
	}
	if e.AutoRedialCooldownSec < 10 || e.AutoRedialCooldownSec > 86400 {
		return fmt.Errorf("client.ecmp.auto_redial_cooldown_sec %d must be in [10, 86400]", e.AutoRedialCooldownSec)
	}
	if e.Enabled {
		need := conns
		if e.RaceCount > need {
			need = e.RaceCount
		}
		span := e.PortMax - e.PortMin + 1
		if span < need {
			return fmt.Errorf("client.ecmp port range [%d, %d] (span %d) must cover at least %d ports",
				e.PortMin, e.PortMax, span, need)
		}
	}
	return nil
}

// ECMPSnapshotJSON is exposed on client status snapshots when ECMP dialing is configured.
type ECMPSnapshotJSON struct {
	Enabled         bool   `json:"enabled"`
	Mode            string `json:"mode,omitempty"`
	BypassedReason  string `json:"bypassed_reason,omitempty"`
	PoolSize        int    `json:"pool_size"`
	InUsePorts      int    `json:"in_use_ports"`
	CooldownPorts   int    `json:"cooldown_ports"`
	TargetMedianUs  uint64 `json:"target_median_us,omitempty"`
	ControlMedianUs uint64 `json:"control_median_us,omitempty"`
	PoolHits        uint64 `json:"pool_hits"`
	RaceWins        uint64 `json:"race_wins"`
	Fallbacks       uint64 `json:"fallbacks"`
	Probes          uint64 `json:"probes"`
	ProbeErrors     uint64 `json:"probe_errors"`
	AutoRedials     uint64 `json:"auto_redials"`
}

type ecmpDialResult struct {
	conn       net.Conn
	localAddr  string
	srcPort    uint16
	source     string // "pool" | "race" | "fallback" | "off"
	probeRTTUs uint64
}

type ecmpPortEntry struct {
	port          uint16
	inUse         bool
	cooldownUntil time.Time
	lastRTTUs     uint64
	qualified     bool
	qualifiedAt   time.Time
	failures      uint32
}

type ecmpTargetState struct {
	ports          map[uint16]*ecmpPortEntry
	targetSamples  []uint64
	controlSamples []uint64
	probeSeq       uint64
	backoffLevel   int
	nextProbeAt    time.Time
}

func newECMPTargetState() *ecmpTargetState {
	return &ecmpTargetState{
		ports: make(map[uint16]*ecmpPortEntry),
	}
}

type ecmpDialFunc func(ctx context.Context, target string, srcPort uint16) (net.Conn, error)

// ECMPDialer manages per-target source-port pools, 125s cooldown barriers,
// dual-median scoring (rolling target median + random control median), and
// hybrid pool/race dialing.
type ECMPDialer struct {
	cfg            ECMPConfig
	socks5Bypassed bool
	dialFn         ecmpDialFunc
	nowFn          func() time.Time

	mu      sync.Mutex
	targets map[string]*ecmpTargetState

	poolHits    atomic.Uint64
	raceWins    atomic.Uint64
	fallbacks   atomic.Uint64
	probes      atomic.Uint64
	probeErrors atomic.Uint64
	autoRedials atomic.Uint64
}

func newECMPDialer(cfg ECMPConfig, socks5Enabled bool) *ECMPDialer {
	cfg.applyDefaults()
	return &ECMPDialer{
		cfg:            cfg,
		socks5Bypassed: socks5Enabled,
		dialFn: func(ctx context.Context, target string, srcPort uint16) (net.Conn, error) {
			if srcPort == 0 {
				return dialContext(ctx, "tcp", target)
			}
			return dialContextFromPort(ctx, "tcp", target, int(srcPort))
		},
		nowFn:   time.Now,
		targets: make(map[string]*ecmpTargetState),
	}
}

func (d *ECMPDialer) active() bool {
	return d != nil && d.cfg.Enabled && !d.socks5Bypassed
}

func (d *ECMPDialer) stateLocked(target string) *ecmpTargetState {
	st, ok := d.targets[target]
	if !ok {
		st = newECMPTargetState()
		d.targets[target] = st
	}
	return st
}

func (d *ECMPDialer) softRefreshTTL() time.Duration {
	return time.Duration(d.cfg.QualityTTLMin) * time.Minute * 3 / 4
}

func (d *ECMPDialer) hardTTL() time.Duration {
	return time.Duration(d.cfg.QualityTTLMin) * time.Minute
}

func (d *ECMPDialer) cooldownDur() time.Duration {
	return time.Duration(d.cfg.CooldownSec) * time.Second
}

func appendBoundedSample(buf []uint64, v uint64, limit int) []uint64 {
	if v == 0 {
		return buf
	}
	if len(buf) >= limit {
		copy(buf, buf[1:])
		buf[limit-1] = v
		return buf
	}
	return append(buf, v)
}

func medianUint64(samples []uint64) uint64 {
	n := len(samples)
	if n == 0 {
		return 0
	}
	tmp := make([]uint64, n)
	copy(tmp, samples)
	sort.Slice(tmp, func(i, j int) bool { return tmp[i] < tmp[j] })
	if n%2 == 1 {
		return tmp[n/2]
	}
	return (tmp[n/2-1] + tmp[n/2]) / 2
}

func tcpLocalAddrAndPort(conn net.Conn) (string, uint16) {
	if conn == nil || conn.LocalAddr() == nil {
		return "", 0
	}
	la := conn.LocalAddr().String()
	if ta, ok := conn.LocalAddr().(*net.TCPAddr); ok {
		return la, uint16(ta.Port)
	}
	_, p, err := net.SplitHostPort(la)
	if err != nil {
		return la, 0
	}
	var port uint16
	fmt.Sscanf(p, "%d", &port)
	return la, port
}

func (d *ECMPDialer) qualifiesLocked(st *ecmpTargetState, rttUs uint64) bool {
	if rttUs == 0 {
		return false
	}
	gain := uint64(d.cfg.MinGainUs)
	tMed := medianUint64(st.targetSamples)
	cMed := medianUint64(st.controlSamples)
	// Before benchmarks exist, allow initial samples to warm the pool.
	if tMed == 0 && cMed == 0 {
		return true
	}
	if tMed > 0 {
		limit := tMed
		if limit > gain {
			limit -= gain
		}
		if rttUs > limit {
			return false
		}
	}
	if cMed > 0 {
		limit := cMed
		if limit > gain {
			limit -= gain
		}
		if rttUs > limit {
			return false
		}
	}
	return true
}

func (d *ECMPDialer) recordSampleLocked(st *ecmpTargetState, port uint16, rttUs uint64, isControl bool, now time.Time) {
	if rttUs == 0 {
		return
	}
	if isControl {
		st.controlSamples = appendBoundedSample(st.controlSamples, rttUs, ecmpMaxControlSamples)
	} else {
		st.targetSamples = appendBoundedSample(st.targetSamples, rttUs, ecmpMaxTargetSamples)
	}
	if port == 0 {
		return
	}
	e, ok := st.ports[port]
	if !ok {
		e = &ecmpPortEntry{port: port}
		st.ports[port] = e
	}
	e.lastRTTUs = rttUs
	if d.qualifiesLocked(st, rttUs) {
		e.qualified = true
		e.qualifiedAt = now
		e.failures = 0
	} else {
		e.qualified = false
	}
}

func (d *ECMPDialer) pickPoolCandidates(target string, maxN int) []ecmpPortEntry {
	now := d.nowFn()
	hard := d.hardTTL()
	d.mu.Lock()
	defer d.mu.Unlock()
	st := d.stateLocked(target)
	var out []ecmpPortEntry
	for _, e := range st.ports {
		if e.inUse || !e.qualified {
			continue
		}
		if now.Before(e.cooldownUntil) {
			continue
		}
		if !e.qualifiedAt.IsZero() && now.Sub(e.qualifiedAt) >= hard {
			e.qualified = false
			continue
		}
		out = append(out, *e)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].lastRTTUs != out[j].lastRTTUs {
			return out[i].lastRTTUs < out[j].lastRTTUs
		}
		return out[i].port < out[j].port
	})
	if len(out) > maxN {
		out = out[:maxN]
	}
	// Reserve returned candidates immediately so concurrent callers do not collide.
	for _, c := range out {
		if e, ok := st.ports[c.port]; ok {
			e.inUse = true
		}
	}
	return out
}

func (d *ECMPDialer) reserveRandomPorts(target string, count int) []uint16 {
	if count <= 0 {
		return nil
	}
	now := d.nowFn()
	minP := d.cfg.PortMin
	span := d.cfg.PortMax - minP + 1
	if span <= 0 {
		return nil
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	st := d.stateLocked(target)
	chosen := make([]uint16, 0, count)
	seen := make(map[uint16]struct{}, count)
	tryReserve := func(port uint16) bool {
		if _, dup := seen[port]; dup {
			return false
		}
		if e, ok := st.ports[port]; ok {
			if e.inUse || now.Before(e.cooldownUntil) {
				return false
			}
			e.inUse = true
		} else {
			st.ports[port] = &ecmpPortEntry{port: port, inUse: true}
		}
		seen[port] = struct{}{}
		chosen = append(chosen, port)
		return true
	}
	maxTries := count * 16
	for i := 0; i < maxTries && len(chosen) < count; i++ {
		p := uint16(minP + mathrand.IntN(span))
		tryReserve(p)
	}
	if len(chosen) < count {
		start := mathrand.IntN(span)
		for i := 0; i < span && len(chosen) < count; i++ {
			p := uint16(minP + (start+i)%span)
			tryReserve(p)
		}
	}
	return chosen
}

// Release frees a source port and puts it into the cooldown barrier.
func (d *ECMPDialer) Release(target string, srcPort uint16, failedFast bool) {
	if d == nil || srcPort == 0 {
		return
	}
	now := d.nowFn()
	d.mu.Lock()
	defer d.mu.Unlock()
	st := d.stateLocked(target)
	e, ok := st.ports[srcPort]
	if !ok {
		e = &ecmpPortEntry{port: srcPort}
		st.ports[srcPort] = e
	}
	e.inUse = false
	e.cooldownUntil = now.Add(d.cooldownDur())
	if failedFast {
		e.qualified = false
		e.failures++
	}
}

// Renew extends a port's quality lifetime from a live connection sample.
func (d *ECMPDialer) Renew(target string, srcPort uint16, rttUs uint64) {
	if !d.active() || srcPort == 0 || rttUs == 0 {
		return
	}
	now := d.nowFn()
	d.mu.Lock()
	defer d.mu.Unlock()
	st := d.stateLocked(target)
	e, ok := st.ports[srcPort]
	if !ok {
		e = &ecmpPortEntry{port: srcPort}
		st.ports[srcPort] = e
	}
	e.lastRTTUs = rttUs
	if d.qualifiesLocked(st, rttUs) {
		e.qualified = true
		e.qualifiedAt = now
		e.failures = 0
	}
}

// RecordAutoRedial increments the auto-redial counter.
func (d *ECMPDialer) RecordAutoRedial() {
	if d != nil {
		d.autoRedials.Add(1)
	}
}

// TargetBaselineUs returns the rolling target median RTT in microseconds (0 if unknown).
func (d *ECMPDialer) TargetBaselineUs(target string) uint64 {
	if !d.active() {
		return 0
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	st, ok := d.targets[target]
	if !ok {
		return 0
	}
	return medianUint64(st.targetSamples)
}

// HasBetterPoolPort reports whether an idle, cooled-down qualified port exists
// that is faster than currentRTTUs.
func (d *ECMPDialer) HasBetterPoolPort(target string, currentRTTUs uint64) bool {
	if !d.active() || currentRTTUs == 0 {
		return false
	}
	now := d.nowFn()
	hard := d.hardTTL()
	d.mu.Lock()
	defer d.mu.Unlock()
	st, ok := d.targets[target]
	if !ok {
		return false
	}
	for _, e := range st.ports {
		if e.inUse || !e.qualified || now.Before(e.cooldownUntil) {
			continue
		}
		if !e.qualifiedAt.IsZero() && now.Sub(e.qualifiedAt) >= hard {
			continue
		}
		if e.lastRTTUs > 0 && e.lastRTTUs < currentRTTUs {
			return true
		}
	}
	return false
}

// Dial connects to target using the configured ECMP strategy. When disabled or
// bypassed by SOCKS5, it delegates directly to dialFn(ctx, target, 0).
func (d *ECMPDialer) Dial(ctx context.Context, target string) (ecmpDialResult, error) {
	if !d.active() {
		conn, err := d.dialFn(ctx, target, 0)
		if err != nil {
			return ecmpDialResult{}, err
		}
		la, sp := tcpLocalAddrAndPort(conn)
		return ecmpDialResult{conn: conn, localAddr: la, srcPort: sp, source: "off"}, nil
	}

	// 1. Pool / hybrid: attempt best vetted source ports first.
	if d.cfg.Mode == ecmpModePool || d.cfg.Mode == ecmpModeHybrid {
		cands := d.pickPoolCandidates(target, ecmpMaxPoolAttempts)
		for i, c := range cands {
			conn, err := d.dialFn(ctx, target, c.port)
			if err == nil {
				// Release any unused reserved pool candidates immediately without cooldown.
				d.unreserveUnused(target, cands[i+1:])
				d.poolHits.Add(1)
				la, sp := tcpLocalAddrAndPort(conn)
				if sp == 0 {
					sp = c.port
				}
				return ecmpDialResult{
					conn:       conn,
					localAddr:  la,
					srcPort:    sp,
					source:     "pool",
					probeRTTUs: c.lastRTTUs,
				}, nil
			}
			d.Release(target, c.port, true)
		}
	}

	// 2. Race / hybrid fallback: dial multiple distinct ports concurrently and keep the winner.
	if d.cfg.Mode == ecmpModeRace || d.cfg.Mode == ecmpModeHybrid {
		if res, ok := d.dialRace(ctx, target); ok {
			d.raceWins.Add(1)
			return res, nil
		}
	}

	// 3. Final non-blocking fallback to OS-assigned ephemeral port.
	conn, err := d.dialFn(ctx, target, 0)
	if err != nil {
		return ecmpDialResult{}, err
	}
	d.fallbacks.Add(1)
	la, sp := tcpLocalAddrAndPort(conn)
	return ecmpDialResult{conn: conn, localAddr: la, srcPort: sp, source: "fallback"}, nil
}

func (d *ECMPDialer) unreserveUnused(target string, unused []ecmpPortEntry) {
	if len(unused) == 0 {
		return
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	st := d.stateLocked(target)
	for _, c := range unused {
		if e, ok := st.ports[c.port]; ok {
			e.inUse = false
		}
	}
}

func (d *ECMPDialer) dialRace(parentCtx context.Context, target string) (ecmpDialResult, bool) {
	ports := d.reserveRandomPorts(target, d.cfg.RaceCount)
	if len(ports) == 0 {
		return ecmpDialResult{}, false
	}
	timeout := time.Duration(d.cfg.ProbeTimeoutMs*3) * time.Millisecond
	if timeout < 1500*time.Millisecond {
		timeout = 1500 * time.Millisecond
	}
	if timeout > 5*time.Second {
		timeout = 5 * time.Second
	}
	raceCtx, cancel := context.WithTimeout(parentCtx, timeout)
	defer cancel()

	type outcome struct {
		port    uint16
		conn    net.Conn
		rttUs   uint64
		err     error
	}
	ch := make(chan outcome, len(ports))
	for _, port := range ports {
		p := port
		go func() {
			start := d.nowFn()
			conn, err := d.dialFn(raceCtx, target, p)
			elapsed := d.nowFn().Sub(start)
			rttUs := uint64(elapsed.Microseconds())
			if rttUs == 0 && err == nil {
				rttUs = 1
			}
			ch <- outcome{port: p, conn: conn, rttUs: rttUs, err: err}
		}()
	}

	var winner *outcome
	remaining := len(ports)
	for remaining > 0 {
		res := <-ch
		remaining--
		if res.err == nil && winner == nil {
			r := res
			winner = &r
			// Record winner latency and stop losing attempts right away.
			now := d.nowFn()
			d.mu.Lock()
			st := d.stateLocked(target)
			d.recordSampleLocked(st, r.port, r.rttUs, false, now)
			d.mu.Unlock()
			cancel()
			continue
		}
		if res.conn != nil {
			_ = res.conn.Close()
		}
		d.Release(target, res.port, res.err != nil && winner == nil)
	}
	if winner == nil {
		return ecmpDialResult{}, false
	}
	la, sp := tcpLocalAddrAndPort(winner.conn)
	if sp == 0 {
		sp = winner.port
	}
	return ecmpDialResult{
		conn:       winner.conn,
		localAddr:  la,
		srcPort:    sp,
		source:     "race",
		probeRTTUs: winner.rttUs,
	}, true
}

func (d *ECMPDialer) targetNeedsProbe(target string, now time.Time) (bool, bool) {
	soft := d.softRefreshTTL()
	hard := d.hardTTL()
	d.mu.Lock()
	defer d.mu.Unlock()
	st := d.stateLocked(target)
	if now.Before(st.nextProbeAt) {
		return false, false
	}
	usable := 0
	needsRefresh := false
	for port, e := range st.ports {
		if e.qualified && !e.qualifiedAt.IsZero() && now.Sub(e.qualifiedAt) >= hard {
			e.qualified = false
		}
		if !e.qualified {
			if !e.inUse && !now.Before(e.cooldownUntil) {
				delete(st.ports, port)
			}
			continue
		}
		usable++
		if !e.qualifiedAt.IsZero() && now.Sub(e.qualifiedAt) >= soft {
			needsRefresh = true
		}
	}
	if usable < d.cfg.PoolSize || needsRefresh || len(st.controlSamples) == 0 {
		st.probeSeq++
		isControl := len(st.controlSamples) == 0 || st.probeSeq%4 == 0
		return true, isControl
	}
	return false, false
}

// ProbeOnce runs a single bounded TCP connect probe for target and updates scoring.
func (d *ECMPDialer) ProbeOnce(ctx context.Context, target string, isControl bool) bool {
	if !d.active() {
		return false
	}
	ports := d.reserveRandomPorts(target, 1)
	if len(ports) == 0 {
		return false
	}
	port := ports[0]
	timeout := time.Duration(d.cfg.ProbeTimeoutMs) * time.Millisecond
	pCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	d.probes.Add(1)
	start := d.nowFn()
	conn, err := d.dialFn(pCtx, target, port)
	elapsed := d.nowFn().Sub(start)
	now := d.nowFn()
	if err != nil {
		d.probeErrors.Add(1)
		d.mu.Lock()
		st := d.stateLocked(target)
		st.backoffLevel++
		if st.backoffLevel > 6 {
			st.backoffLevel = 6
		}
		gap := time.Duration(d.cfg.ProbeIntervalMs) * time.Millisecond * time.Duration(1<<st.backoffLevel)
		if gap > 30*time.Second {
			gap = 30 * time.Second
		}
		st.nextProbeAt = now.Add(gap)
		d.mu.Unlock()
		d.Release(target, port, true)
		return false
	}
	_ = conn.Close()
	rttUs := uint64(elapsed.Microseconds())
	if rttUs == 0 {
		rttUs = 1
	}
	d.mu.Lock()
	st := d.stateLocked(target)
	st.backoffLevel = 0
	st.nextProbeAt = now.Add(time.Duration(d.cfg.ProbeIntervalMs) * time.Millisecond)
	d.recordSampleLocked(st, port, rttUs, isControl, now)
	d.mu.Unlock()
	d.Release(target, port, false)
	return true
}

// RunBackground replenishes the source-port pool until ctx is canceled.
func (d *ECMPDialer) RunBackground(ctx context.Context, targetsFn func() []string) {
	if !d.active() || d.cfg.Mode == ecmpModeRace {
		return
	}
	interval := time.Duration(d.cfg.ProbeIntervalMs) * time.Millisecond
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	sem := make(chan struct{}, d.cfg.MaxConcurrency)
	var wg sync.WaitGroup
	defer wg.Wait()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			targets := targetsFn()
			now := d.nowFn()
			for _, t := range targets {
				need, isControl := d.targetNeedsProbe(t, now)
				if !need {
					continue
				}
				select {
				case sem <- struct{}{}:
					wg.Add(1)
					target := t
					ctrl := isControl
					go func() {
						defer wg.Done()
						defer func() { <-sem }()
						d.ProbeOnce(ctx, target, ctrl)
					}()
				default:
				}
			}
		}
	}
}

// Snapshot returns aggregate ECMP dialer observability metrics.
func (d *ECMPDialer) Snapshot() ECMPSnapshotJSON {
	if d == nil {
		return ECMPSnapshotJSON{}
	}
	snap := ECMPSnapshotJSON{
		Enabled:     d.cfg.Enabled,
		Mode:        d.cfg.Mode,
		PoolHits:    d.poolHits.Load(),
		RaceWins:    d.raceWins.Load(),
		Fallbacks:   d.fallbacks.Load(),
		Probes:      d.probes.Load(),
		ProbeErrors: d.probeErrors.Load(),
		AutoRedials: d.autoRedials.Load(),
	}
	if d.cfg.Enabled && d.socks5Bypassed {
		snap.BypassedReason = "socks5"
	}
	now := d.nowFn()
	hard := d.hardTTL()
	d.mu.Lock()
	defer d.mu.Unlock()
	var tMeds, cMeds []uint64
	for _, st := range d.targets {
		for _, e := range st.ports {
			if e.inUse {
				snap.InUsePorts++
			}
			if now.Before(e.cooldownUntil) {
				snap.CooldownPorts++
			}
			if e.qualified && (e.qualifiedAt.IsZero() || now.Sub(e.qualifiedAt) < hard) {
				snap.PoolSize++
			}
		}
		if m := medianUint64(st.targetSamples); m > 0 {
			tMeds = append(tMeds, m)
		}
		if m := medianUint64(st.controlSamples); m > 0 {
			cMeds = append(cMeds, m)
		}
	}
	snap.TargetMedianUs = medianUint64(tMeds)
	snap.ControlMedianUs = medianUint64(cMeds)
	return snap
}

type ecmpConnHealth struct {
	index    int
	target   string
	rttUs    uint64
	ageSec   uint64
	up       bool
	hasPort  bool
	srcPort  uint16
}

// pickAutoRedialSlot selects at most one persistently degraded connection whose
// RTT exceeds both baseline*ratio and baseline+minExcessUs for >= holdDur.
func (d *ECMPDialer) pickAutoRedialSlot(
	conns []ecmpConnHealth,
	degradedSince map[int]time.Time,
	lastRedialAt time.Time,
	now time.Time,
) (int, bool) {
	if !d.active() || !d.cfg.AutoRedial {
		return -1, false
	}
	if !lastRedialAt.IsZero() && now.Sub(lastRedialAt) < time.Duration(d.cfg.AutoRedialCooldownSec)*time.Second {
		return -1, false
	}
	minExcessUs := uint64(d.cfg.AutoRedialMinExcessMs) * 1000
	holdDur := time.Duration(d.cfg.AutoRedialHoldSec) * time.Second

	// Compute per-target peer median fallback when probe baseline is not yet established.
	peerSamples := make(map[string][]uint64)
	for _, c := range conns {
		if c.up && c.ageSec >= 10 && c.rttUs > 0 {
			peerSamples[c.target] = append(peerSamples[c.target], c.rttUs)
		}
	}

	bestIdx := -1
	var bestExcess uint64
	for _, c := range conns {
		if !c.up || c.ageSec < 10 || c.rttUs == 0 {
			delete(degradedSince, c.index)
			continue
		}
		baseline := d.TargetBaselineUs(c.target)
		if baseline == 0 && len(peerSamples[c.target]) >= 2 {
			baseline = medianUint64(peerSamples[c.target])
		}
		if baseline == 0 {
			delete(degradedSince, c.index)
			continue
		}
		ratioLimit := uint64(float64(baseline) * d.cfg.AutoRedialRatio)
		if c.rttUs <= ratioLimit || c.rttUs < baseline+minExcessUs {
			delete(degradedSince, c.index)
			continue
		}
		since, ok := degradedSince[c.index]
		if !ok {
			degradedSince[c.index] = now
			continue
		}
		if now.Sub(since) < holdDur {
			continue
		}
		if d.cfg.Mode == ecmpModePool && !d.HasBetterPoolPort(c.target, c.rttUs) {
			continue
		}
		excess := c.rttUs - baseline
		if bestIdx == -1 || excess > bestExcess {
			bestIdx = c.index
			bestExcess = excess
		}
	}
	if bestIdx < 0 {
		return -1, false
	}
	return bestIdx, true
}

func (c *Client) runECMPRedialMonitor(ctx context.Context) {
	ticker := time.NewTicker(2 * time.Second)
	defer ticker.Stop()
	degradedSince := make(map[int]time.Time)
	var lastRedialAt time.Time
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if c.ecmpDialer == nil || !c.ecmpDialer.active() || !c.ecmpDialer.cfg.AutoRedial {
				continue
			}
			now := time.Now()
			nowSec := now.Unix()
			c.connsMu.Lock()
			health := make([]ecmpConnHealth, 0, len(c.conns))
			handles := make(map[int]*clientConnInfo, len(c.conns))
			for idx, ci := range c.conns {
				state, _ := ci.state.Load().(string)
				var rttUs uint64
				if ci.rttCache != nil && ci.rttMeasured.Load() {
					rttUs = uint64(atomic.LoadUint32(ci.rttCache))
				}
				var ageSec uint64
				if la := atomic.LoadInt64(&ci.linkedAt); la > 0 && nowSec >= la {
					ageSec = uint64(nowSec - la)
				}
				sp := uint16(ci.ecmpSrcPort.Load())
				health = append(health, ecmpConnHealth{
					index:   idx,
					target:  ci.target,
					rttUs:   rttUs,
					ageSec:  ageSec,
					up:      state == "up",
					hasPort: sp > 0,
					srcPort: sp,
				})
				handles[idx] = ci
				if state == "up" && rttUs > 0 && sp > 0 {
					c.ecmpDialer.Renew(ci.target, sp, rttUs)
				}
			}
			c.connsMu.Unlock()

			idx, ok := c.ecmpDialer.pickAutoRedialSlot(health, degradedSince, lastRedialAt, now)
			if !ok {
				continue
			}
			ci := handles[idx]
			if ci == nil {
				continue
			}
			lastRedialAt = now
			delete(degradedSince, idx)
			ci.redialGen.Add(1)
			c.ecmpDialer.RecordAutoRedial()
			log.Infof("[ECMP] Auto-redialing degraded conn %d (target=%s, old_port=%d)",
				idx, ci.target, ci.ecmpSrcPort.Load())
			if h, ok := ci.conn.Load().(connHolder); ok {
				h.CloseIfOpen()
			}
		}
	}
}
