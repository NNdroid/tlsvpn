package main

import (
	"context"
	"net"
	"testing"
	"time"
)

func TestECMPConfigDefaultsAndValidation(t *testing.T) {
	var cfg ECMPConfig
	cfg.applyDefaults()
	if cfg.Mode != ecmpModeHybrid {
		t.Fatalf("mode=%q want=%q", cfg.Mode, ecmpModeHybrid)
	}
	if cfg.PortMin != 32768 || cfg.PortMax != 60999 {
		t.Fatalf("port range=%d..%d want=32768..60999", cfg.PortMin, cfg.PortMax)
	}
	if cfg.CooldownSec != 125 {
		t.Fatalf("cooldown_sec=%d want=125", cfg.CooldownSec)
	}
	if err := cfg.Validate(4); err != nil {
		t.Fatalf("unexpected validation error: %v", err)
	}

	cfg.Enabled = true
	cfg.PortMin = 40000
	cfg.PortMax = 40001
	cfg.RaceCount = 4
	if err := cfg.Validate(2); err == nil {
		t.Fatal("expected port range span error")
	}

	cfg.PortMax = 40010
	cfg.Mode = "bogus"
	if err := cfg.Validate(2); err == nil {
		t.Fatal("expected invalid mode error")
	}
}

func TestECMPDialerCooldownAndUniqueness(t *testing.T) {
	now := time.Now()
	d := newECMPDialer(ECMPConfig{
		Enabled:     true,
		PortMin:     40000,
		PortMax:     40003,
		RaceCount:   2,
		CooldownSec: 125,
	}, false)
	d.nowFn = func() time.Time { return now }

	p1 := d.reserveRandomPorts("127.0.0.1:4000", 2)
	if len(p1) != 2 || p1[0] == p1[1] {
		t.Fatalf("expected 2 distinct ports, got %v", p1)
	}
	p2 := d.reserveRandomPorts("127.0.0.1:4000", 2)
	if len(p2) != 2 {
		t.Fatalf("expected 2 remaining ports, got %v", p2)
	}
	for _, a := range p1 {
		for _, b := range p2 {
			if a == b {
				t.Fatalf("duplicate reserved port %d", a)
			}
		}
	}
	if got := d.reserveRandomPorts("127.0.0.1:4000", 1); len(got) != 0 {
		t.Fatalf("expected exhausted pool, got %v", got)
	}

	d.Release("127.0.0.1:4000", p1[0], false)
	if got := d.reserveRandomPorts("127.0.0.1:4000", 1); len(got) != 0 {
		t.Fatalf("released port must honor 125s cooldown, got %v", got)
	}

	now = now.Add(126 * time.Second)
	got := d.reserveRandomPorts("127.0.0.1:4000", 1)
	if len(got) != 1 || got[0] != p1[0] {
		t.Fatalf("expected cooled-down port %d, got %v", p1[0], got)
	}
}

func TestECMPDialerHybridRaceAndPoolHit(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			_ = c.Close()
		}
	}()

	d := newECMPDialer(ECMPConfig{
		Enabled:     true,
		Mode:        ecmpModeHybrid,
		PortMin:     42000,
		PortMax:     42100,
		RaceCount:   2,
		PoolSize:    4,
		CooldownSec: 125,
	}, false)
	d.dialFn = func(ctx context.Context, target string, srcPort uint16) (net.Conn, error) {
		nd := &net.Dialer{Timeout: 2 * time.Second}
		if srcPort > 0 {
			nd.LocalAddr = &net.TCPAddr{Port: int(srcPort)}
		}
		return nd.DialContext(ctx, "tcp", target)
	}

	res, err := d.Dial(context.Background(), ln.Addr().String())
	if err != nil {
		t.Fatalf("hybrid cold race dial failed: %v", err)
	}
	if res.source != "race" {
		t.Fatalf("source=%q want=race", res.source)
	}
	if res.srcPort < 42000 || res.srcPort > 42100 {
		t.Fatalf("srcPort=%d outside configured range", res.srcPort)
	}
	_ = res.conn.Close()
	d.Release(ln.Addr().String(), res.srcPort, false)

	// Add a cooled-down qualified port and confirm hybrid selects it as a pool hit.
	d.mu.Lock()
	st := d.stateLocked(ln.Addr().String())
	st.ports[42055] = &ecmpPortEntry{
		port:        42055,
		qualified:   true,
		qualifiedAt: time.Now(),
		lastRTTUs:   1200,
	}
	d.mu.Unlock()

	res2, err := d.Dial(context.Background(), ln.Addr().String())
	if err != nil {
		t.Fatalf("hybrid pool dial failed: %v", err)
	}
	if res2.source != "pool" || res2.srcPort != 42055 {
		t.Fatalf("got source=%q port=%d want pool/42055", res2.source, res2.srcPort)
	}
	_ = res2.conn.Close()
}

func TestECMPDialerSOCKS5Bypass(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		if c, err := ln.Accept(); err == nil {
			_ = c.Close()
		}
	}()
	d := newECMPDialer(ECMPConfig{Enabled: true}, true)
	if d.active() {
		t.Fatal("SOCKS5 mode must bypass ECMP dialing")
	}
	if got := d.Snapshot().BypassedReason; got != "socks5" {
		t.Fatalf("bypassed_reason=%q want=socks5", got)
	}
	res, err := d.Dial(context.Background(), ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	if res.source != "off" {
		t.Fatalf("source=%q want=off", res.source)
	}
	_ = res.conn.Close()
}

func TestECMPAutoRedialHysteresisAndCooldown(t *testing.T) {
	t0 := time.Now()
	d := newECMPDialer(ECMPConfig{
		Enabled:               true,
		Mode:                  ecmpModeHybrid,
		AutoRedial:            true,
		AutoRedialRatio:       1.5,
		AutoRedialMinExcessMs: 5,
		AutoRedialHoldSec:     30,
		AutoRedialCooldownSec: 180,
	}, false)
	d.mu.Lock()
	st := d.stateLocked("1.2.3.4:4000")
	st.targetSamples = []uint64{10_000, 10_000, 10_000}
	d.mu.Unlock()

	conns := []ecmpConnHealth{
		{index: 0, target: "1.2.3.4:4000", rttUs: 10_000, ageSec: 60, up: true, srcPort: 40001},
		{index: 1, target: "1.2.3.4:4000", rttUs: 25_000, ageSec: 60, up: true, srcPort: 40002},
	}
	degraded := make(map[int]time.Time)

	if _, ok := d.pickAutoRedialSlot(conns, degraded, time.Time{}, t0); ok {
		t.Fatal("first observation must start hold timer, not redial immediately")
	}
	if _, ok := d.pickAutoRedialSlot(conns, degraded, time.Time{}, t0.Add(20*time.Second)); ok {
		t.Fatal("must not redial before hold duration elapses")
	}
	idx, ok := d.pickAutoRedialSlot(conns, degraded, time.Time{}, t0.Add(31*time.Second))
	if !ok || idx != 1 {
		t.Fatalf("got idx=%d ok=%v want idx=1 ok=true", idx, ok)
	}
	// Global cooldown prevents back-to-back churn.
	if _, ok := d.pickAutoRedialSlot(conns, degraded, t0.Add(31*time.Second), t0.Add(60*time.Second)); ok {
		t.Fatal("must honor auto_redial_cooldown_sec")
	}
}

func TestECMPPrunesExpiredAndDeadPortEntries(t *testing.T) {
	t0 := time.Now()
	d := newECMPDialer(ECMPConfig{
		Enabled:       true,
		Mode:          ecmpModeHybrid,
		PoolSize:      4,
		QualityTTLMin: 10,
		CooldownSec:   120,
	}, false)
	d.mu.Lock()
	st := d.stateLocked("1.2.3.4:4000")
	// 1) Dead unqualified port (past cooldown, not in use) -> must be pruned.
	st.ports[40001] = &ecmpPortEntry{port: 40001, cooldownUntil: t0.Add(-time.Second)}
	// 2) Expired qualified port (past hardTTL and cooldown, not in use) -> must be pruned.
	st.ports[40002] = &ecmpPortEntry{port: 40002, qualified: true, qualifiedAt: t0.Add(-11 * time.Minute), cooldownUntil: t0.Add(-time.Second)}
	// 3) Still in-use port -> must be kept.
	st.ports[40003] = &ecmpPortEntry{port: 40003, inUse: true}
	// 4) Still cooling port -> must be kept.
	st.ports[40004] = &ecmpPortEntry{port: 40004, cooldownUntil: t0.Add(30 * time.Second)}
	// 5) Still qualified port -> must be kept.
	st.ports[40005] = &ecmpPortEntry{port: 40005, qualified: true, qualifiedAt: t0.Add(-2 * time.Minute)}
	d.mu.Unlock()

	d.targetNeedsProbe("1.2.3.4:4000", t0)

	d.mu.Lock()
	defer d.mu.Unlock()
	st = d.stateLocked("1.2.3.4:4000")
	if _, ok := st.ports[40001]; ok {
		t.Error("dead unqualified port 40001 was not pruned")
	}
	if _, ok := st.ports[40002]; ok {
		t.Error("expired qualified port 40002 was not pruned")
	}
	for _, keep := range []uint16{40003, 40004, 40005} {
		if _, ok := st.ports[keep]; !ok {
			t.Errorf("active/cooling/qualified port %d must be kept", keep)
		}
	}
}
