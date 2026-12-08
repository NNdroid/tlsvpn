package main

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/hkdf"
	"crypto/hmac"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"math/big"
	"net"
	"runtime"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/crypto/chacha20poly1305"
)

// pskKey 由 PSK 派生的 32 字节密钥材料（hashPSK 的二进制形式）
func pskKey(psk string) []byte {
	h := sha256.Sum256([]byte(psk))
	return h[:]
}

func hashPSK(psk string) string { return hex.EncodeToString(pskKey(psk)) }

// newSessionToken 生成独立于共享 PSK 和可预测会话标识的重连凭据。共享 PSK
// 只证明“属于这个 VPN”，随机令牌才证明“拥有这个既有会话”。
func newSessionToken() (string, error) {
	var token [32]byte
	if _, err := rand.Read(token[:]); err != nil {
		return "", fmt.Errorf("generate session token: %w", err)
	}
	return hex.EncodeToString(token[:]), nil
}

func verifyRandomSessionToken(stored, want string) bool {
	return len(stored) == 64 && len(want) == 64 && hmac.Equal([]byte(stored), []byte(want))
}

// ======================= 内层加密 =======================

const (
	// encAlgoNone 未启用内层加密（encrypt=false）：线路负载即明文，只靠 TLS。
	encAlgoNone = 0
	// Algorithm IDs are stable wire identifiers; ID 3 is reserved and unsupported.
	// 新算法只扩展握手 enc_algo，帧头、16B tag、8B session salt 字段均保持不变。
	encAlgoGCM       = 2
	encAlgoGCM128    = 4
	encAlgoChaCha20  = 5
	encAlgoXChaCha20 = 6

	aeadTagSize       = 16
	standardNonceSize = 12
	xNonceSize        = 24
	encSaltSize       = 8

	gcmKeyLabel       = "_enc_key"
	gcm128KeyLabel    = "_enc_key128"
	chachaKeyLabel    = "_enc_chacha20"
	xchachaKeyLabel   = "_enc_xchacha20"
	xchachaNonceLabel = "tlsvpn-xchacha20-nonce-v1"
)

// innerCipher 是统一的内层 AEAD。AES-GCM 与 ChaCha20-Poly1305 使用 12B nonce：
// seq(4BE)||salt(8B)。XChaCha20-Poly1305 需要 24B nonce；为了不新增握手字段，
// 使用现有随机 salt 确定性派生 20B prefix，再追加 seq(4BE)。salt 每个 session
// epoch、每个方向都会重新随机，seq 在 epoch 内单调，因此 nonce 不复用。
type innerCipher struct {
	aead         cipher.AEAD
	algo         int
	salt         [encSaltSize]byte
	xnoncePrefix [20]byte
}

func newInnerCipherForAlgo(psk string, salt []byte, algo int) (*innerCipher, error) {
	return newInnerCipherDomainForAlgo(psk, salt, "data", algo)
}

func newInnerCipherDomainForAlgo(psk string, salt []byte, domain string, algo int) (*innerCipher, error) {
	if domain != "data" && domain != "fec" {
		return nil, fmt.Errorf("unknown AEAD domain %q", domain)
	}
	if len(salt) != encSaltSize {
		return nil, fmt.Errorf("encryption salt must be %d bytes, got %d", encSaltSize, len(salt))
	}

	var label string
	var keyLen int
	switch algo {
	case encAlgoGCM:
		label, keyLen = gcmKeyLabel, 32
	case encAlgoGCM128:
		label, keyLen = gcm128KeyLabel, 16
	case encAlgoChaCha20:
		label, keyLen = chachaKeyLabel, chacha20poly1305.KeySize
	case encAlgoXChaCha20:
		label, keyLen = xchachaKeyLabel, chacha20poly1305.KeySize
	default:
		return nil, fmt.Errorf("unsupported inner AEAD algorithm %d", algo)
	}
	if domain == "fec" {
		label += "_fec"
	}
	// HKDF-SHA256(ikm=psk, salt=encSalt, info=label)。旧实现用裸
	// SHA-256(psk||label) 无盐派生，域分离弱：不同 label/方向的密钥共享同一
	// PSK 前缀，若泄露一个 key 的中间状态可能被关联到其他 key。加盐后每个
	// 方向（EncSalt/EncSalt2）、每个会话、每个 domain 的密钥彼此独立。
	//
	// 兼容性注意：这是数据面不兼容变更。握手认证（hashPSK）不变，所以新旧
	// 端仍能完成应用层握手，但派生出的 AEAD 密钥不同——旧 client 连新 server
	// （或反之）会握手成功后在数据面解密失败。升级需 client/server 同步，
	// 且旧会话的加密数据无法被新端解密。
	key, err := hkdf.Key(sha256.New, []byte(psk), salt, label, keyLen)
	if err != nil {
		return nil, fmt.Errorf("derive inner key: %w", err)
	}

	var aead cipher.AEAD
	switch algo {
	case encAlgoGCM, encAlgoGCM128:
		var block cipher.Block
		block, err = aes.NewCipher(key)
		if err == nil {
			aead, err = cipher.NewGCM(block)
		}
	case encAlgoChaCha20:
		aead, err = chacha20poly1305.New(key)
	case encAlgoXChaCha20:
		aead, err = chacha20poly1305.NewX(key)
	}
	if err != nil {
		return nil, err
	}
	if aead.Overhead() != aeadTagSize {
		return nil, fmt.Errorf("unexpected AEAD tag size %d", aead.Overhead())
	}

	ic := &innerCipher{aead: aead, algo: algo}
	copy(ic.salt[:], salt)
	if algo == encAlgoXChaCha20 {
		h := sha256.New()
		h.Write([]byte(xchachaNonceLabel))
		h.Write(salt)
		sum := h.Sum(nil)
		copy(ic.xnoncePrefix[:], sum[:20])
	}
	return ic, nil
}

func newRandomSalt() [encSaltSize]byte {
	var s [encSaltSize]byte
	if _, err := rand.Read(s[:]); err != nil {
		panic("Failed to generate encryption salt: " + err.Error())
	}
	return s
}

func encAlgoFromConfig(mode string) int {
	switch strings.ToLower(strings.TrimSpace(mode)) {
	case "gcm128":
		return encAlgoGCM128
	case "chacha20":
		return encAlgoChaCha20
	case "xchacha20":
		return encAlgoXChaCha20
	default:
		return encAlgoGCM
	}
}

func encAlgoLabel(algo int) string {
	switch algo {
	case encAlgoGCM128:
		return "gcm128"
	case encAlgoChaCha20:
		return "chacha20"
	case encAlgoXChaCha20:
		return "xchacha20"
	case encAlgoGCM:
		return "gcm256"
	default:
		return "none"
	}
}

func isGCMAlgo(algo int) bool { return algo == encAlgoGCM || algo == encAlgoGCM128 }
func isInnerAEADAlgo(algo int) bool {
	return isGCMAlgo(algo) || algo == encAlgoChaCha20 || algo == encAlgoXChaCha20
}

func (ic *innerCipher) isGCM() bool { return ic != nil && isGCMAlgo(ic.algo) }

// min_enc 的配置值 "gcm" 为历史兼容名称。过去全部内层认证加密都是 GCM，
// 所以它事实上承担的是“必须启用认证 AEAD”的策略。新增 ChaCha 后继续沿用同一
// 配置值，不增加配置项：gcm 表示任何受支持的认证内层 AEAD 均可，具体算法仍
// 由 enc_algo 精确匹配，不做隐式升级/降级。
const (
	minEncNone = 0
	minEncGCM  = 1
)

func minEncRank(mode string) int {
	if strings.EqualFold(strings.TrimSpace(mode), "gcm") {
		return minEncGCM
	}
	return minEncNone
}

func (ic *innerCipher) tagLen() int {
	if ic == nil {
		return 0
	}
	return ic.aead.Overhead()
}

// nonceAADScratch 同时容纳最大 24B nonce 与 10B AAD，避免热路径每帧分配。
type nonceAADScratch [xNonceSize + 10]byte

// AAD = wireLen(4B) ‖ padLen(2B) ‖ seq(4B)：绑定帧头中除明文长度外全部
// 完整性相关字段。padLen 此前不被认证，能改内层流量的攻击者可翻转它使
// padding 字节被重新解析为下一帧头（连接级去同步 DoS）；纳入 AAD 后两端
// 按帧头实际 padLen 校验，篡改即解密失败。
func (ic *innerCipher) nonceAAD(seq uint32, wireLen uint32, padLen uint16, buf *nonceAADScratch) (nonce, aad []byte) {
	if ic.algo == encAlgoXChaCha20 {
		copy(buf[0:20], ic.xnoncePrefix[:])
		binary.BigEndian.PutUint32(buf[20:24], seq)
		binary.BigEndian.PutUint32(buf[24:28], wireLen)
		binary.BigEndian.PutUint16(buf[28:30], padLen)
		binary.BigEndian.PutUint32(buf[30:34], seq)
		return buf[:xNonceSize], buf[xNonceSize : xNonceSize+10]
	}
	binary.BigEndian.PutUint32(buf[0:4], seq)
	copy(buf[4:12], ic.salt[:])
	binary.BigEndian.PutUint32(buf[12:16], wireLen)
	binary.BigEndian.PutUint16(buf[16:18], padLen)
	binary.BigEndian.PutUint32(buf[18:22], seq)
	return buf[:standardNonceSize], buf[standardNonceSize : standardNonceSize+10]
}

// 历史测试辅助函数保留 AES-GCM 的 nonce/AAD 观察语义。
func (ic *innerCipher) gcmNonce(seq uint32) []byte {
	var nonce [standardNonceSize]byte
	binary.BigEndian.PutUint32(nonce[0:4], seq)
	copy(nonce[4:], ic.salt[:])
	return nonce[:]
}
func gcmAAD(wireLen uint32, padLen uint16, seq uint32) []byte {
	var aad [10]byte
	binary.BigEndian.PutUint32(aad[0:4], wireLen)
	binary.BigEndian.PutUint16(aad[4:6], padLen)
	binary.BigEndian.PutUint32(aad[6:10], seq)
	return aad[:]
}

func (ic *innerCipher) sealInPlaceWithScratch(region []byte, ptLen int, seq uint32, wireLen uint32, padLen uint16, scratch *nonceAADScratch) int {
	if ptLen == 0 || ic == nil {
		return ptLen
	}
	nonce, aad := ic.nonceAAD(seq, wireLen, padLen, scratch)
	out := ic.aead.Seal(region[:0], nonce, region[:ptLen], aad)
	return len(out)
}

// sealInPlace is retained for tests/cold callers (padLen=0: raw payload without
// frame padding). The hot writer path passes a goroutine-local scratch and the
// frame's final padLen explicitly via sealInPlaceWithScratch.
func (ic *innerCipher) sealInPlace(region []byte, ptLen int, seq uint32, wireLen uint32) int {
	var scratch nonceAADScratch
	return ic.sealInPlaceWithScratch(region, ptLen, seq, wireLen, 0, &scratch)
}

// sealInPlaceWithAAD nonce 仍由 (seq, salt) 派生，AAD 由调用方整体提供。
// FEC parity 用它把描述符（kind+groupStart+K+成员长度表）纳入认证——描述符
// 此前是 parity 路径唯一的未认证字段，成员长度表被篡改只能靠下游自洽性
// 检查兜底。
func (ic *innerCipher) sealInPlaceWithAAD(region []byte, ptLen int, seq uint32, aad []byte, scratch *nonceAADScratch) int {
	if ptLen == 0 || ic == nil {
		return ptLen
	}
	nonce, _ := ic.nonceAAD(seq, 0, 0, scratch)
	out := ic.aead.Seal(region[:0], nonce, region[:ptLen], aad)
	return len(out)
}

func (ic *innerCipher) openInPlaceWithScratch(data []byte, seq uint32, wireLen uint32, padLen uint16, scratch *nonceAADScratch) ([]byte, error) {
	if len(data) == 0 || ic == nil {
		return data, nil
	}
	if len(data) < ic.tagLen() {
		return nil, fmt.Errorf("AEAD payload too short: %d", len(data))
	}
	nonce, aad := ic.nonceAAD(seq, wireLen, padLen, scratch)
	return ic.aead.Open(data[:0], nonce, data, aad)
}

// openInPlace is retained for tests/cold callers (padLen=0). The hot reader
// path passes the frame header's padLen explicitly.
func (ic *innerCipher) openInPlace(data []byte, seq uint32, wireLen uint32) ([]byte, error) {
	var scratch nonceAADScratch
	return ic.openInPlaceWithScratch(data, seq, wireLen, 0, &scratch)
}

func (ic *innerCipher) openToWithScratch(dst, src []byte, seq uint32, wireLen uint32, padLen uint16, scratch *nonceAADScratch) ([]byte, error) {
	if ic == nil {
		if len(dst) < len(src) {
			return nil, fmt.Errorf("plaintext destination too small: %d < %d", len(dst), len(src))
		}
		copy(dst, src)
		return dst[:len(src)], nil
	}
	if len(src) < ic.tagLen() {
		return nil, fmt.Errorf("AEAD payload too short: %d", len(src))
	}
	nonce, aad := ic.nonceAAD(seq, wireLen, padLen, scratch)
	return ic.aead.Open(dst[:0], nonce, src, aad)
}

// openToWithAAD nonce 仍由 (seq, salt) 派生，AAD 由调用方整体提供（FEC parity
// 的描述符，见 sealInPlaceWithAAD）。
func (ic *innerCipher) openToWithAAD(dst, src []byte, seq uint32, aad []byte, scratch *nonceAADScratch) ([]byte, error) {
	if ic == nil {
		if len(dst) < len(src) {
			return nil, fmt.Errorf("plaintext destination too small: %d < %d", len(dst), len(src))
		}
		copy(dst, src)
		return dst[:len(src)], nil
	}
	if len(src) < ic.tagLen() {
		return nil, fmt.Errorf("AEAD payload too short: %d", len(src))
	}
	nonce, _ := ic.nonceAAD(seq, 0, 0, scratch)
	return ic.aead.Open(dst[:0], nonce, src, aad)
}

// openTo is retained for tests/cold callers (padLen=0). FEC RX passes its
// connection-local scratch explicitly via openToWithScratch.
func (ic *innerCipher) openTo(dst, src []byte, seq uint32, wireLen uint32) ([]byte, error) {
	var scratch nonceAADScratch
	return ic.openToWithScratch(dst, src, seq, wireLen, 0, &scratch)
}

// ======================= 握手 PSK 证明 =======================
//
// 协议 v3 及以前，握手"证明"就是静态的 sha256(PSK) 本身：拿到一次握手明文
// （harvest-now-decrypt-later / CA 失陷）即可在其他连接上永久重放该 hash。
// v4 把证明绑定到当前 TLS 连接的 exporter 密钥材料（RFC 5705）：同一连接
// 两端导出相同值，不同连接（包括录制的旧握手）导出值必然不同，静态凭据
// 重放被消除。hashPSK 仍保留用于会话复活时校验"同一 PSK 创建的会话"。

// pskProofLabel 是握手 PSK 证明的 TLS exporter label，两端硬编码一致。
const pskProofLabel = "tlsvpn psk proof v1"

// serverProofLabel derives independent exporter material for authenticating the
// complete server handshake response.
const serverProofLabel = "tlsvpn server response proof v1"

// pskProofLen 是 exporter 导出长度（字节）。
const pskProofLen = 32

// pskProofHex 计算握手 PSK 证明：HMAC-SHA256(key=sha256(psk), msg=exporter)。
// exporter 由调用方从各自 TLS 连接上导出（两端同连接同值）。
func pskProofHex(psk string, exporter []byte) string {
	key := sha256.Sum256([]byte(psk))
	mac := hmac.New(sha256.New, key[:])
	mac.Write(exporter)
	return hex.EncodeToString(mac.Sum(nil))
}

// verifyPSKProof 常量时间比较客户端提交的证明（限流与焦油坑挡不住时序预言机）。
func verifyPSKProof(proofHex, psk string, exporter []byte) bool {
	want := pskProofHex(psk, exporter)
	return hmac.Equal([]byte(proofHex), []byte(want))
}

// handshakePSKVerify 握手 PSK 证明校验入口。生产实现从连接包装里解出
// *tls.Conn 导出 exporter；无 TLS 密钥材料（裸 TCP 直连，仅测试可能出现）
// 一律 fail-closed。测试可注入替代实现以绕开真实 TLS 握手。
var handshakePSKVerify = func(conn net.Conn, proof, psk string) bool {
	exporter := tlsExporterFromConn(conn)
	if exporter == nil {
		return false
	}
	return verifyPSKProof(proof, psk, exporter)
}

// tlsExporterFromConn 解出握手连接的 TLS exporter 密钥材料。生产路径 conn
// 恒为包着 *tls.Conn 的 PrefixConn；解包失败或导出失败返回 nil。
func tlsExporterFromConn(conn net.Conn) []byte {
	return tlsExporterFromConnLabel(conn, pskProofLabel)
}

// tlsExporterFromConnLabel exports connection-bound key material under a
// purpose-specific TLS exporter label. A failed unwrap/export is fail-closed.
func tlsExporterFromConnLabel(conn net.Conn, label string) []byte {
	pc, ok := conn.(*PrefixConn)
	if !ok {
		return nil
	}
	tc, ok := pc.Conn.(*tls.Conn)
	if !ok {
		return nil
	}
	cs := tc.ConnectionState()
	exp, err := cs.ExportKeyingMaterial(label, nil, pskProofLen)
	if err != nil {
		return nil
	}
	return exp
}

// handshakeRespProofHex authenticates the complete HandshakeResp wire object.
// The server serializes it with server_proof set to the empty string, computes
// the MAC over those exact JSON bytes, then serializes the populated response.
func handshakeRespProofHex(resp HandshakeResp, exporter []byte) (string, error) {
	if len(exporter) != pskProofLen {
		return "", fmt.Errorf("invalid server response exporter length %d", len(exporter))
	}
	resp.ServerProof = ""
	payload, err := json.Marshal(resp)
	if err != nil {
		return "", fmt.Errorf("marshal unsigned server response: %w", err)
	}
	return serverResponseProofForPayload(payload, exporter), nil
}

func serverResponseProofForPayload(payload, exporter []byte) string {
	mac := hmac.New(sha256.New, exporter)
	_, _ = mac.Write([]byte("tlsvpn handshake response authentication v1\x00"))
	_, _ = mac.Write(payload)
	return hex.EncodeToString(mac.Sum(nil))
}

// verifyHandshakeRespProof authenticates the exact received JSON bytes. It
// replaces only the single parsed server_proof value with an empty string;
// this avoids cross-language JSON re-serialization and escaping differences.
func hasUniqueTopLevelJSONKeys(rawJSON []byte) bool {
	dec := json.NewDecoder(bytes.NewReader(rawJSON))
	token, err := dec.Token()
	if err != nil || token != json.Delim('{') {
		return false
	}
	seen := make(map[string]struct{})
	for dec.More() {
		token, err = dec.Token()
		if err != nil {
			return false
		}
		key, ok := token.(string)
		if !ok {
			return false
		}
		if _, exists := seen[key]; exists {
			return false
		}
		seen[key] = struct{}{}
		var value json.RawMessage
		if err := dec.Decode(&value); err != nil {
			return false
		}
	}
	token, err = dec.Token()
	if err != nil || token != json.Delim('}') {
		return false
	}
	_, err = dec.Token()
	return err == io.EOF
}

func verifyHandshakeRespProof(resp HandshakeResp, rawJSON, exporter []byte) bool {
	if !hasUniqueTopLevelJSONKeys(rawJSON) {
		return false
	}
	if len(exporter) != pskProofLen || len(resp.ServerProof) != sha256.Size*2 {
		return false
	}
	if _, err := hex.DecodeString(resp.ServerProof); err != nil {
		return false
	}
	needle := []byte("\"server_proof\":\"" + resp.ServerProof + "\"")
	if bytes.Count(rawJSON, needle) != 1 {
		return false
	}
	unsigned := bytes.Replace(rawJSON, needle, []byte("\"server_proof\":\"\""), 1)
	want, err := hex.DecodeString(serverResponseProofForPayload(unsigned, exporter))
	if err != nil {
		return false
	}
	got, _ := hex.DecodeString(resp.ServerProof)
	return hmac.Equal(got, want)
}

// verifyCertHash 用服务器证书叶子证书的 SHA-256 指纹校验 -cert-sha256。
// expected 为 hex 编码（大小写不敏感、允许冒号分隔格式）。返回的 mismatch
// 用常量时间比较（hmac.Equal），避免指纹比较的时序侧信道。
func verifyCertHash(rawCerts [][]byte, expected string) error {
	if len(rawCerts) == 0 {
		return fmt.Errorf("no certificates provided")
	}
	want := strings.ToLower(strings.ReplaceAll(expected, ":", ""))
	if len(want) != sha256.Size*2 {
		return fmt.Errorf("invalid cert SHA-256 fingerprint %q (want 64 hex chars)", expected)
	}
	sum := sha256.Sum256(rawCerts[0])
	got := hex.EncodeToString(sum[:])
	if !hmac.Equal([]byte(got), []byte(want)) {
		return fmt.Errorf("cert SHA-256 mismatch: expected %s, got %s", want, got)
	}
	return nil
}

// ======================= TLS 伪装 =======================
const (
	selfSignedCertFile = "tlsvpn-selfsigned-cert.pem"
	selfSignedKeyFile  = "tlsvpn-selfsigned-key.pem"
)

func getServerTLSConfig(certFile, keyFile string) *tls.Config {
	var cert tls.Certificate
	var err error

	if certFile != "" && keyFile != "" {
		cert, err = tls.LoadX509KeyPair(certFile, keyFile)
		if err != nil {
			log.Fatalf("Failed to load custom TLS pair: %v", err)
		}
	} else {
		cert = loadOrGenerateSelfSigned()
	}

	// 有效期快照供面板显示"证书剩余天数"：过期前运维就能看到，而不是等客户端全挂
	serverCertExp.Store(certExpiryInfo(&cert, certFile == "" || keyFile == ""))
	// 本机证书指纹快照：服务端 WebUI 连接列表展示对端应锁定的证书 SHA-256。
	if len(cert.Certificate) > 0 {
		hash := certFingerprintHex(cert.Certificate[0])
		serverCertSHA256.Store(&hash)
	}

	return &tls.Config{
		Certificates: []tls.Certificate{cert},
		NextProtos:   []string{"h2", "http/1.1"},
		// TLSVPN 是长连接 bulk transport。固定最大 record 可减少高吞吐数据面
		// 的 TLS record/AEAD/write 次数；不改变 TLS 协议或对端兼容性。
		DynamicRecordSizingDisabled: true,
	}
}

// certExpiry 监听证书的有效期。面板协议的一部分，只有一份定义。
type certExpiry struct {
	notAfter   time.Time
	selfSigned bool
}

var serverCertExp atomic.Pointer[certExpiry]

// serverCertSHA256 是本机 TLS 证书叶子证书 DER 的 SHA-256 指纹（hex）。
// 服务端启动时由 getServerTLSConfig 填充；客户端 WebUI 展示的是对端（服务端）
// 证书指纹，由客户端握手后本地采集，不依赖此变量。
var serverCertSHA256 atomic.Pointer[string]

// serverCertFingerprint 返回本机证书指纹（nil-safe，未初始化时为空串）。
func serverCertFingerprint() string {
	if p := serverCertSHA256.Load(); p != nil {
		return *p
	}
	return ""
}

// certExpiryInfo 解析证书有效期。LoadX509KeyPair 会填 Leaf，自签生成的证书
// 只有 DER，两种都要处理；解析失败返回零值，面板按"未知"渲染。
func certExpiryInfo(cert *tls.Certificate, selfSigned bool) *certExpiry {
	var leaf *x509.Certificate
	if cert.Leaf != nil {
		leaf = cert.Leaf
	} else if len(cert.Certificate) > 0 {
		leaf, _ = x509.ParseCertificate(cert.Certificate[0])
	}
	if leaf == nil {
		return &certExpiry{selfSigned: selfSigned}
	}
	return &certExpiry{notAfter: leaf.NotAfter, selfSigned: selfSigned}
}

// selfSignedMu 串行化自签证书的首次生成/加载。
//
// 生产路径 getServerTLSConfig 只在进程启动时调用一次，但 e2e 测试夹具会在同
// 一进程内并发触发：server 监听 goroutine（getServerTLSConfig 构造 tls.Config）
// 与客户端指纹辅助函数（e2eServerCertFingerprint → getServerTLSConfig）同时首启。
// 若无保护，两处都会通过 os.Stat 的"不存在"分支各自 rsa.GenerateKey，生成两把
// 不同私钥/两份不同证书，且非原子落盘还可能把 key 与 cert 交叉写成混合对——
// 后到者 pin 到的是全局指纹（最后写入者），服务端持的却是自己生成的那份证书，
// 握手因证书哈希不匹配而持续失败（CI group G 首测 "tunnel did not come up"
// 即此竞态：仅首测触发，文件生成后所有后续 harness 从磁盘加载同一份，全部通过）。
// 持锁完成"检查→生成→落盘"，后到者重查 os.Stat 走加载分支，拿到同一份证书。
var selfSignedMu sync.Mutex

// loadOrGenerateSelfSigned 加载/生成自签名证书并持久化到磁盘：
// 每次重启复用同一证书，客户端的 -cert-sha256 指纹锁定不会因重启失效。
func loadOrGenerateSelfSigned() tls.Certificate {
	selfSignedMu.Lock()
	defer selfSignedMu.Unlock()

	if _, err1 := os.Stat(selfSignedCertFile); err1 == nil {
		if _, err2 := os.Stat(selfSignedKeyFile); err2 == nil {
			cert, err := tls.LoadX509KeyPair(selfSignedCertFile, selfSignedKeyFile)
			if err == nil && selfSignedCertificateUsable(cert, time.Now()) {
				log.Infof("Loaded existing self-signed certificate from %s (fingerprint sha256 %s)",
					selfSignedCertFile, certFingerprintHex(cert.Certificate[0]))
				return cert
			}
			if err != nil {
				log.Warnf("Failed to load existing self-signed pair (%v), regenerating", err)
			} else {
				log.Warnf("Existing self-signed certificate is expired or lacks server-auth extensions; regenerating")
			}
		}
	}

	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		panic(err)
	}
	serialLimit := new(big.Int).Lsh(big.NewInt(1), 128)
	serial, err := rand.Int(rand.Reader, serialLimit)
	if err != nil {
		panic(fmt.Errorf("generate self-signed certificate serial: %w", err))
	}
	if serial.Sign() == 0 {
		serial.SetInt64(1)
	}
	now := time.Now()
	template := x509.Certificate{
		SerialNumber:          serial,
		Subject:               pkix.Name{CommonName: "TLSVPN Self-Signed", Organization: []string{"TLSVPN"}},
		NotBefore:             now.Add(-5 * time.Minute),
		NotAfter:              now.AddDate(10, 0, 0),
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true,
		DNSNames:              []string{"localhost"},
		IPAddresses:           []net.IP{net.ParseIP("127.0.0.1"), net.ParseIP("::1")},
	}
	certDER, err := x509.CreateCertificate(rand.Reader, &template, &template, &key.PublicKey, key)
	if err != nil {
		panic(err)
	}
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)})
	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: certDER})

	// 先写同目录临时文件并 fsync，再 rename，避免进程中断留下半截 PEM。
	// 两个文件不能由普通文件系统 rename 原子地作为一个事务提交；若跨文件
	// 更新中断，下一次 LoadX509KeyPair 会检测不匹配并重新生成。
	if err := writeSelfSignedFileAtomic(selfSignedKeyFile, keyPEM, 0o600); err != nil {
		log.Warnf("Could not persist self-signed key: %v", err)
	} else if err := writeSelfSignedFileAtomic(selfSignedCertFile, certPEM, 0o644); err != nil {
		log.Warnf("Could not persist self-signed cert: %v", err)
	} else {
		log.Infof("Generated self-signed certificate, saved to %s (fingerprint sha256 %s). "+
			"Pin it on clients with -cert-sha256 %s",
			selfSignedCertFile, certFingerprintHex(certDER), certFingerprintHex(certDER))
	}
	cert, err := tls.X509KeyPair(certPEM, keyPEM)
	if err != nil {
		panic(err)
	}
	return cert
}

func selfSignedCertificateUsable(cert tls.Certificate, now time.Time) bool {
	if len(cert.Certificate) == 0 {
		return false
	}
	leaf, err := x509.ParseCertificate(cert.Certificate[0])
	if err != nil || now.Before(leaf.NotBefore) || !now.Before(leaf.NotAfter) {
		return false
	}
	if leaf.KeyUsage&x509.KeyUsageDigitalSignature == 0 {
		return false
	}
	for _, usage := range leaf.ExtKeyUsage {
		if usage == x509.ExtKeyUsageServerAuth {
			return true
		}
	}
	return false
}

func writeSelfSignedFileAtomic(path string, data []byte, mode os.FileMode) error {
	tmp, err := os.CreateTemp(".", ".tlsvpn-selfsigned-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)
	if err := tmp.Chmod(mode); err != nil {
		_ = tmp.Close()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if runtime.GOOS == "windows" {
		// Windows 不允许 Rename 覆盖已存在的目标文件。临时文件已完整写入并
		// fsync；先移除旧文件再替换。若进程在两步之间退出，下次启动会检测
		// 到文件缺失/密钥对不匹配并重新生成。
		if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
			return err
		}
	}
	return os.Rename(tmpName, path)
}

// certFingerprintHex 证书 DER 的 SHA-256 十六进制指纹
func certFingerprintHex(der []byte) string {
	sum := sha256.Sum256(der)
	return hex.EncodeToString(sum[:])
}
