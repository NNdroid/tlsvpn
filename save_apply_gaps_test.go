package main

import (
	"testing"
)

func TestCfgStampIncludesWebHost(t *testing.T) {
	a := &Config{Web: WebConfig{Bind: "listen", Addr: "127.0.0.1:8080"}}
	b := &Config{Web: WebConfig{Bind: "listen", Addr: "0.0.0.0:8080"}}
	if cfgStamp(a) == cfgStamp(b) {
		t.Fatalf("cfgStamp must differ when web.addr host changes: %q == %q", cfgStamp(a), cfgStamp(b))
	}
	c := &Config{Web: WebConfig{Bind: "tunnel", Addr: "127.0.0.1:8080"}}
	d := &Config{Web: WebConfig{Bind: "tunnel", Addr: "0.0.0.0:8080"}}
	if cfgStamp(c) != cfgStamp(d) {
		t.Fatalf("tunnel-mode cfgStamp should ignore listen host: %q != %q", cfgStamp(c), cfgStamp(d))
	}
}

func TestNeedsRestartCoversEcmpAddrMinEnc(t *testing.T) {
	boot := &Config{
		Mode:   "client",
		Addr:   "1.2.3.4:443",
		MinEnc: "gcm128",
		Client: ClientConfig{Conns: 2, ECMP: ECMPConfig{Enabled: false, Mode: "hybrid"}},
	}

	c := &Client{}
	c.bootCfg.Store(boot)
	nextCli := *boot
	nextCli.Client.ECMP.Enabled = true
	cliNR := c.NeedsRestart(&nextCli)
	if !containsString(cliNR, "client.ecmp") {
		t.Fatalf("Client.NeedsRestart missing client.ecmp: %v", cliNR)
	}

	s := &Server{bootCfg: boot}
	nextSrv := *boot
	nextSrv.Addr = "0.0.0.0:8443"
	nextSrv.MinEnc = "gcm256"
	srvNR := s.NeedsRestart(&nextSrv)
	for _, want := range []string{"addr", "min_enc"} {
		if !containsString(srvNR, want) {
			t.Fatalf("Server.NeedsRestart missing %s: %v", want, srvNR)
		}
	}
}

func containsString(list []string, target string) bool {
	for _, s := range list {
		if s == target {
			return true
		}
	}
	return false
}
