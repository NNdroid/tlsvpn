// Command probe is a self-contained protocol-v3 interoperability client.
// It intentionally does not import the main package, so it can detect wire
// incompatibilities instead of sharing the implementation under test.
package main

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/hkdf"
	"crypto/hmac"
	"crypto/md5" // UUID v3 is required to reproduce the established client-id namespace.
	"crypto/rand"
	"crypto/sha1" // UUID v5 is required by the established client-id derivation.
	"crypto/sha256"
	"crypto/tls"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"os"
	"strings"
	"time"

	"golang.org/x/crypto/chacha20poly1305"
)

const (
	headerSize = 10
	gcmTagSize = 16
	serverProofLabel = "tlsvpn server response proof v1"
	serverProofLen = 32
)

type handshakeReq struct {
	ProtocolVersion int    `json:"protocol_version"`
	ClientInstance  string `json:"client_instance"`
	ClientID        string `json:"client_id"`
	PSK             string `json:"psk"`
	MAC             string `json:"mac"`
	IPv4            string `json:"ipv4,omitempty"`
	Encrypt         bool   `json:"encrypt"`
	EncAlgo         int    `json:"enc_algo"`
	BrutalGroups    bool   `json:"brutal_groups,omitempty"`
	BrutalTotalTx   uint64 `json:"brutal_total_tx,omitempty"`
	BrutalTotalRx   uint64 `json:"brutal_total_rx,omitempty"`
	BrutalConns     int    `json:"brutal_conns,omitempty"`
	BrutalConnIndex int    `json:"brutal_conn_index,omitempty"`
}

type handshakeResp struct {
	ServerProof     string          `json:"server_proof"`
	ProtocolVersion int             `json:"protocol_version,omitempty"`
	SessionEpoch    uint64          `json:"session_epoch,omitempty"`
	Success         bool            `json:"success"`
	Message         string          `json:"message"`
	SessionID       string          `json:"session_id,omitempty"`
	ClientID        string          `json:"client_id"`
	IPv4            string          `json:"ipv4"`
	IPv6            string          `json:"ipv6"`
	GwV4            string          `json:"gw_v4,omitempty"`
	GwV6            string          `json:"gw_v6,omitempty"`
	Padding         string          `json:"padding,omitempty"`
	BrutalGroups    bool            `json:"brutal_groups,omitempty"`
	BrutalTotalTx   uint64          `json:"brutal_total_tx,omitempty"`
	BrutalTotalRx   uint64          `json:"brutal_total_rx,omitempty"`
	FEC             bool            `json:"fec,omitempty"`
	FecGroup        int             `json:"fec_group,omitempty"`
	RTTProbe        bool            `json:"rtt_probe,omitempty"`
	ClockOffset     bool            `json:"clock_offset,omitempty"`
	Encrypt         bool            `json:"encrypt,omitempty"`
	EncAlgo         int             `json:"enc_algo,omitempty"`
	EncSalt         string          `json:"enc_salt,omitempty"`
	EncSalt2        string          `json:"enc_salt2,omitempty"`
	SessionToken    string          `json:"session_token,omitempty"`
	TLS             *tlsHandshakeInfo `json:"tls,omitempty"`
	PeerInfo        json.RawMessage `json:"peer_info,omitempty"`
}

func verifyProbeServerResponse(resp handshakeResp, rawJSON, exporter []byte) bool {
	if len(exporter) != serverProofLen {
		return false
	}
	proof, err := hex.DecodeString(resp.ServerProof)
	if err != nil || len(proof) != sha256.Size {
		return false
	}
	needle := []byte("\"server_proof\":\"" + resp.ServerProof + "\"")
	if bytes.Count(rawJSON, needle) != 1 {
		return false
	}
	unsigned := bytes.Replace(rawJSON, needle, []byte("\"server_proof\":\"\""), 1)
	mac := hmac.New(sha256.New, exporter)
	_, _ = mac.Write([]byte("tlsvpn handshake response authentication v1\x00"))
	_, _ = mac.Write(unsigned)
	return hmac.Equal(proof, mac.Sum(nil))
}

type tlsHandshakeInfo struct {
	FingerprintKind         string   `json:"fingerprint_kind"`
	FingerprintSHA256       string   `json:"fingerprint_sha256"`
	VersionID               uint16   `json:"version_id"`
	CipherSuiteID           uint16   `json:"cipher_suite_id"`
	ALPN                    string   `json:"alpn"`
	SNI                     string   `json:"sni"`
	OfferedCipherSuites     []uint16 `json:"offered_cipher_suites"`
	OfferedSignatureSchemes []uint16 `json:"offered_signature_schemes"`
	OfferedGroups           []uint16 `json:"offered_groups"`
	OfferedALPN             []string `json:"offered_alpn"`
}

type recordScanner struct {
	buf []byte
}

func (s *recordScanner) read(r net.Conn, deadline time.Time) ([]byte, uint32, error) {
	tmp := make([]byte, 16*1024)
	for {
		if len(s.buf) >= headerSize {
			dataLen := uint64(binary.BigEndian.Uint32(s.buf[:4]))
			padLen := uint64(binary.BigEndian.Uint16(s.buf[4:6]))
			total := uint64(headerSize) + dataLen + padLen
			if total > 128*1024+headerSize {
				return nil, 0, fmt.Errorf("record too large: %d", total)
			}
			if uint64(len(s.buf)) >= total {
				seq := binary.BigEndian.Uint32(s.buf[6:10])
				body := append([]byte(nil), s.buf[10:10+int(dataLen)]...)
				s.buf = append(s.buf[:0], s.buf[int(total):]...)
				return body, seq, nil
			}
		}
		if err := r.SetReadDeadline(deadline); err != nil {
			return nil, 0, err
		}
		n, err := r.Read(tmp)
		if n > 0 {
			s.buf = append(s.buf, tmp[:n]...)
			continue
		}
		if err != nil {
			return nil, 0, err
		}
	}
}

type probeCipher struct {
	aead         cipher.AEAD
	algo         int
	salt         [8]byte
	xnoncePrefix [20]byte
}

func newProbeCipher(psk string, salt []byte, algo int) (*probeCipher, error) {
	if len(salt) != 8 {
		return nil, fmt.Errorf("bad salt length %d", len(salt))
	}
	label := "_enc_key"
	keyLen := 32
	switch algo {
	case 2:
	case 4:
		label, keyLen = "_enc_key128", 16
	case 5:
		label, keyLen = "_enc_chacha20", chacha20poly1305.KeySize
	case 6:
		label, keyLen = "_enc_xchacha20", chacha20poly1305.KeySize
	default:
		return nil, fmt.Errorf("unsupported inner cipher %d", algo)
	}
	// 与主程序 crypto.go newInnerCipherDomainForAlgo 保持一致的 KDF：
	// HKDF-SHA256(ikm=psk, salt=encSalt, info=label)。探针不 import 主包，
	// 必须复制此处，否则无法检测 wire 不兼容。
	key, err := hkdf.Key(sha256.New, []byte(psk), salt, label, keyLen)
	if err != nil {
		return nil, fmt.Errorf("derive probe key: %w", err)
	}
	var aead cipher.AEAD
	switch algo {
	case 2, 4:
		var block cipher.Block
		block, err = aes.NewCipher(key)
		if err == nil {
			aead, err = cipher.NewGCM(block)
		}
	case 5:
		aead, err = chacha20poly1305.New(key)
	case 6:
		aead, err = chacha20poly1305.NewX(key)
	}
	if err != nil {
		return nil, err
	}
	pc := &probeCipher{aead: aead, algo: algo}
	copy(pc.salt[:], salt)
	if algo == 6 {
		h := sha256.New()
		h.Write([]byte("tlsvpn-xchacha20-nonce-v1"))
		h.Write(salt)
		sum := h.Sum(nil)
		copy(pc.xnoncePrefix[:], sum[:20])
	}
	return pc, nil
}

func (c *probeCipher) nonce(seq uint32) []byte {
	if c.algo == 6 {
		n := make([]byte, chacha20poly1305.NonceSizeX)
		copy(n[:20], c.xnoncePrefix[:])
		binary.BigEndian.PutUint32(n[20:], seq)
		return n
	}
	n := make([]byte, 12)
	binary.BigEndian.PutUint32(n[:4], seq)
	copy(n[4:], c.salt[:])
	return n
}

func record(seq uint32, plain []byte, c *probeCipher) []byte {
	wireLen := len(plain)
	if c != nil && seq != 0 && len(plain) > 0 {
		wireLen += gcmTagSize
	}
	const padLen = 100
	out := make([]byte, headerSize+wireLen+padLen)
	binary.BigEndian.PutUint32(out[:4], uint32(wireLen))
	binary.BigEndian.PutUint16(out[4:6], padLen)
	binary.BigEndian.PutUint32(out[6:10], seq)
	if c == nil || seq == 0 || len(plain) == 0 {
		copy(out[10:], plain)
	} else {
		// AAD = wireLen(4) || padLen(2) || seq(4)，绑定帧头完整字段（与主实现一致）
		var aad [10]byte
		binary.BigEndian.PutUint32(aad[:4], uint32(wireLen))
		binary.BigEndian.PutUint16(aad[4:6], padLen)
		binary.BigEndian.PutUint32(aad[6:], seq)
		sealed := c.aead.Seal(out[10:10], c.nonce(seq), plain, aad[:])
		if len(sealed) != wireLen {
			panic("unexpected AEAD length")
		}
	}
	for i := headerSize + wireLen; i < len(out); i++ {
		out[i] = byte(i)
	}
	return out
}

func uuidFromHash(sum []byte, version byte) [16]byte {
	var id [16]byte
	copy(id[:], sum[:16])
	id[6] = (id[6] & 0x0f) | version<<4
	id[8] = (id[8] & 0x3f) | 0x80
	return id
}

func uuidBytes(s string) [16]byte {
	raw, err := hex.DecodeString(strings.ReplaceAll(s, "-", ""))
	if err != nil || len(raw) != 16 {
		panic("invalid UUID constant")
	}
	var id [16]byte
	copy(id[:], raw)
	return id
}

func namedUUID(namespace [16]byte, name string, version byte) [16]byte {
	input := append(namespace[:0:0], namespace[:]...)
	input = append(input, name...)
	if version == 3 {
		sum := md5.Sum(input)
		return uuidFromHash(sum[:], version)
	}
	sum := sha1.Sum(input)
	return uuidFromHash(sum[:], version)
}

func formatUUID(id [16]byte) string {
	return fmt.Sprintf("%08x-%04x-%04x-%04x-%012x",
		id[0:4], id[4:6], id[6:8], id[8:10], id[10:16])
}

func clientID(mac, psk string) string {
	urlNS := uuidBytes("6ba7b811-9dad-11d1-80b4-00c04fd430c8")
	ns := namedUUID(urlNS, "my_vpn_tunnel", 3)
	return formatUUID(namedUUID(ns, strings.ToLower(mac)+psk, 5))
}

func fatalf(format string, args ...any) {
	fmt.Fprintf(os.Stderr, "FAIL: "+format+"\n", args...)
	os.Exit(1)
}

func main() {
	addr := flag.String("addr", "127.0.0.1:4400", "server address")
	psk := flag.String("psk", "e2e_secret", "pre-shared key")
	mac := flag.String("mac", "aa:bb:cc:dd:ee:ff", "client MAC")
	sni := flag.String("sni", "www.cloudflare.com", "TLS server name sent in ClientHello")
	sendN := flag.Int("send", 8, "number of encrypted data records")
	timeoutSec := flag.Int("timeout", 10, "overall timeout in seconds")
	encAlgo := flag.Int("enc-algo", 2, "declared inner encryption algorithm")
	flag.Parse()

	ctx, cancel := context.WithTimeout(context.Background(), time.Duration(*timeoutSec)*time.Second)
	defer cancel()
	d := &tls.Dialer{Config: &tls.Config{ // Test-only probe; production clients must verify or pin the certificate.
		InsecureSkipVerify: true, //nolint:gosec
		ServerName:         *sni,
		NextProtos:         []string{"h2", "http/1.1"},
	}}
	connRaw, err := d.DialContext(ctx, "tcp", *addr)
	if err != nil {
		fatalf("dial: %v", err)
	}
	defer connRaw.Close()
	conn := connRaw.(*tls.Conn)

	var instance [16]byte
	if _, err := io.ReadFull(rand.Reader, instance[:]); err != nil {
		fatalf("random client instance: %v", err)
	}
	// 协议 v4：握手 PSK 证明绑定本条 TLS 连接的 exporter 密钥材料，
	// 静态 hashPSK 不再是可重放凭据（与主实现 crypto.go pskProofHex 一致）。
	cs := conn.ConnectionState()
	exporter, err := (&cs).ExportKeyingMaterial(pskProofLabel, nil, pskProofLen)
	if err != nil {
		fatalf("export TLS keying material: %v", err)
	}
	req := handshakeReq{
		ProtocolVersion: 6,
		ClientInstance:  hex.EncodeToString(instance[:]),
		ClientID:        clientID(*mac, *psk),
		PSK:             pskProofHex(*psk, exporter),
		MAC:             strings.ToLower(*mac),
		IPv4:            "10.7.0.77",
		Encrypt:         true,
		EncAlgo:         *encAlgo,
		BrutalGroups:    true,
		BrutalTotalTx:   100,
		BrutalTotalRx:   500,
		BrutalConns:     1,
		BrutalConnIndex: 0,
	}
	reqJSON, err := json.Marshal(req)
	if err != nil {
		fatalf("marshal handshake: %v", err)
	}
	if _, err := conn.Write(record(0, reqJSON, nil)); err != nil {
		fatalf("write handshake: %v", err)
	}

	scanner := &recordScanner{buf: make([]byte, 0, 64*1024)}
	body, seq, err := scanner.read(conn, time.Now().Add(5*time.Second))
	if err != nil {
		fatalf("read handshake: %v", err)
	}
	var resp handshakeResp
	if err := json.Unmarshal(body, &resp); err != nil {
		fatalf("decode handshake: %v", err)
	}
	if !resp.Success {
		fatalf("handshake rejected: %s", resp.Message)
	}
	if resp.ProtocolVersion != 6 || resp.SessionEpoch == 0 {
		fatalf("server lacks protocol-v6 authenticated key epochs: version=%d epoch=%d", resp.ProtocolVersion, resp.SessionEpoch)
	}
	responseState := conn.ConnectionState()
	serverExporter, exportErr := (&responseState).ExportKeyingMaterial(serverProofLabel, nil, serverProofLen)
	if exportErr != nil || !verifyProbeServerResponse(resp, body, serverExporter) {
		fatalf("server handshake response authentication failed")
	}
	if len(resp.TLS) == 0 {
		fatalf("server did not return server-observed TLS summary")
	}
	var tlsInfo tlsHandshakeInfo
	if err := json.Unmarshal(resp.TLS, &tlsInfo); err != nil {
		fatalf("decode server-observed TLS summary: %v", err)
	}
	state := conn.ConnectionState()
	if tlsInfo.FingerprintKind != "tls-clienthello-v1" || len(tlsInfo.FingerprintSHA256) != 64 {
		fatalf("invalid TLS fingerprint metadata: kind=%q sha256=%q", tlsInfo.FingerprintKind, tlsInfo.FingerprintSHA256)
	}
	if tlsInfo.VersionID != state.Version || tlsInfo.CipherSuiteID != state.CipherSuite ||
		tlsInfo.ALPN != state.NegotiatedProtocol || !strings.EqualFold(tlsInfo.SNI, *sni) {
		fatalf("server-observed TLS negotiation mismatch: server=%+v local={version=%#x cipher=%#x alpn=%q sni=%q}",
			tlsInfo, state.Version, state.CipherSuite, state.NegotiatedProtocol, *sni)
	}
	if len(tlsInfo.OfferedCipherSuites) == 0 || len(tlsInfo.OfferedSignatureSchemes) == 0 || len(tlsInfo.OfferedGroups) == 0 || len(tlsInfo.OfferedALPN) == 0 {
		fatalf("server returned incomplete ClientHello feature lists: %+v", tlsInfo)
	}
	if !resp.Encrypt || (resp.EncAlgo != 2 && resp.EncAlgo != 4 && resp.EncAlgo != 5 && resp.EncAlgo != 6) {
		fatalf("unexpected encryption negotiation: enabled=%v algo=%d", resp.Encrypt, resp.EncAlgo)
	}
	salt, err := hex.DecodeString(resp.EncSalt)
	if err != nil {
		fatalf("decode c2s salt: %v", err)
	}
	tx, err := newProbeCipher(*psk, salt, resp.EncAlgo)
	if err != nil {
		fatalf("create c2s cipher: %v", err)
	}

	for i := 0; i < *sendN; i++ {
		payload := []byte(fmt.Sprintf("PROBE-DATA-GO-%04d", i))
		if _, err := conn.Write(record(uint32(i+1), payload, tx)); err != nil {
			fatalf("write data: %v", err)
		}
	}

	deadline := time.Now().Add(time.Duration(*timeoutSec) * time.Second)
	for time.Now().Before(deadline) {
		body, seq, err = scanner.read(conn, deadline)
		if err != nil {
			var ne net.Error
			if errors.As(err, &ne) && ne.Timeout() {
				break
			}
			fatalf("read data: %v", err)
		}
		if seq == 0 && len(body) == 0 {
			fmt.Printf("PASS protocol=3 epoch=%d algo=%d session=%s ipv4=%s tls=%s:%s\n", resp.SessionEpoch, resp.EncAlgo, resp.SessionID, resp.IPv4, resp.TLS.FingerprintKind, resp.TLS.FingerprintSHA256)
			return
		}
		if seq != 0 && bytes.HasPrefix(body, []byte("FAIL")) {
			fatalf("server returned failure data")
		}
	}
	fatalf("no server heartbeat before timeout")
}

// ======================= 协议 v4 握手 PSK 证明 =======================
// 与主实现 crypto.go 保持一致：证明 = HMAC-SHA256(key=sha256(psk), msg=exporter)。

const pskProofLabel = "tlsvpn psk proof v1"
const pskProofLen = 32

func pskProofHex(psk string, exporter []byte) string {
	key := sha256.Sum256([]byte(psk))
	mac := hmac.New(sha256.New, key[:])
	mac.Write(exporter)
	return hex.EncodeToString(mac.Sum(nil))
}
