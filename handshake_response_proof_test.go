package main

import (
	"bytes"
	"encoding/json"
	"testing"
)

func TestHandshakeResponseProofAuthenticatesAllFields(t *testing.T) {
	exporter := make([]byte, pskProofLen)
	for i := range exporter {
		exporter[i] = byte(i + 1)
	}
	resp := HandshakeResp{
		ProtocolVersion: protocolVersion,
		SessionEpoch: 42,
		Success: true,
		Message: "OK",
		SessionID: "session-1",
		ClientID: "client-1",
		IPv4: "10.0.0.2/24",
		IPv6: "fd00::2/64",
		GwV4: "10.0.0.1",
		GwV6: "fd00::1",
		FEC: true,
		FecGroup: 4,
		Encrypt: true,
		EncAlgo: encAlgoChaCha20,
		EncSalt: "0011223344556677",
		EncSalt2: "8899aabbccddeeff",
		SessionToken: "resume-token",
		PeerInfo: &PeerInfo{Implementation: "go"},
	}
	proof, err := handshakeRespProofHex(resp, exporter)
	if err != nil {
		t.Fatalf("create response proof: %v", err)
	}
	resp.ServerProof = proof

	wire, err := json.Marshal(resp)
	if err != nil {
		t.Fatal(err)
	}
	var decoded HandshakeResp
	if err := json.Unmarshal(wire, &decoded); err != nil {
		t.Fatal(err)
	}
	if !verifyHandshakeRespProof(decoded, wire, exporter) {
		t.Fatal("valid server response proof was rejected")
	}

	tamperCases := []struct {
		name string
		mutate func(*HandshakeResp)
	}{
		{"route_ipv4", func(r *HandshakeResp) { r.IPv4 = "10.0.0.99/24" }},
		{"gateway_ipv6", func(r *HandshakeResp) { r.GwV6 = "fd00::99" }},
		{"fec", func(r *HandshakeResp) { r.FEC = false }},
		{"cipher", func(r *HandshakeResp) { r.EncAlgo = encAlgoGCM }},
		{"session_token", func(r *HandshakeResp) { r.SessionToken = "attacker-token" }},
		{"peer_info", func(r *HandshakeResp) { r.PeerInfo = &PeerInfo{Implementation: "attacker"} }},
		{"session_epoch", func(r *HandshakeResp) { r.SessionEpoch++ }},
	}
	for _, tc := range tamperCases {
		t.Run(tc.name, func(t *testing.T) {
			changed := decoded
			tc.mutate(&changed)
				changedWire, err := json.Marshal(changed)
				if err != nil {
					t.Fatal(err)
				}
			if verifyHandshakeRespProof(changed, changedWire, exporter) {
				t.Fatal("tampered response was accepted")
			}
		})
	}

	wrongExporter := append([]byte(nil), exporter...)
	wrongExporter[0] ^= 0xff
	if verifyHandshakeRespProof(decoded, wire, wrongExporter) {
		t.Fatal("response proof verified with a different TLS exporter")
	}
	missing := decoded
	missing.ServerProof = ""
	missingWire, err := json.Marshal(missing)
	if err != nil {
		t.Fatal(err)
	}
	if verifyHandshakeRespProof(missing, missingWire, exporter) {
		t.Fatal("response without server_proof was accepted")
	}
}

func TestHandshakeResponseProofRejectsDuplicateTopLevelKeys(t *testing.T) {
	exporter := bytes.Repeat([]byte{0x5a}, pskProofLen)
	resp := HandshakeResp{ProtocolVersion: protocolVersion, Success: true}
	unsigned, err := json.Marshal(resp)
	if err != nil {
		t.Fatal(err)
	}
	emptyMember := []byte("\"server_proof\":\"\"")
	duplicateUnsigned := bytes.Replace(
		unsigned,
		emptyMember,
		[]byte("\"server_proof\":\"untrusted\",\"server_proof\":\"\""),
		1,
	)
	proof := serverResponseProofForPayload(duplicateUnsigned, exporter)
	duplicateWire := bytes.Replace(
		duplicateUnsigned,
		emptyMember,
		[]byte("\"server_proof\":\""+proof+"\""),
		1,
	)
	var decoded HandshakeResp
	if err := json.Unmarshal(duplicateWire, &decoded); err != nil {
		t.Fatal(err)
	}
	if verifyHandshakeRespProof(decoded, duplicateWire, exporter) {
		t.Fatal("response with duplicate top-level JSON keys was accepted")
	}
}

func TestHandshakeResponseProofRejectsInvalidExporterLength(t *testing.T) {
	if _, err := handshakeRespProofHex(HandshakeResp{Success: true}, []byte("short")); err == nil {
		t.Fatal("expected short exporter to be rejected")
	}
}
