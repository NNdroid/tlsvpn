package main

import (
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"math/big"
	"os"
	"path/filepath"
	"strings"
	"time"
	"testing"
)

func TestMergeConfigRejectsTrailingJSON(t *testing.T) {
	old := &Config{Mode: "client", PSK: "test-only-high-entropy-secret", Addr: "127.0.0.1:4000"}
	old.applyDefaults()
	posted := json.RawMessage(`{"mode":"client","psk":"test-only-high-entropy-secret","addr":"127.0.0.1:4000"} {}`)
	if _, _, err := mergeAndValidateConfig(old, posted, nil, nil); err == nil {
		t.Fatal("config endpoint must reject a second trailing JSON value")
	}
}

func rsaGenerateForTest() (*rsa.PrivateKey, error) {
	return rsa.GenerateKey(rand.Reader, 2048)
}

var randReaderForTest = rand.Reader

func sha256Hex(b []byte) string {
	sum := sha256.Sum256(b)
	return hexEncodeToString(sum[:])
}

func hexEncodeToString(b []byte) string {
	const hexDigits = "0123456789abcdef"
	out := make([]byte, len(b)*2)
	for i, v := range b {
		out[i*2] = hexDigits[v>>4]
		out[i*2+1] = hexDigits[v&0x0f]
	}
	return string(out)
}

func colonHex(h string) string {
	if len(h) < 2 {
		return h
	}
	parts := make([]string, 0, len(h)/2)
	for i := 0; i < len(h); i += 2 {
		parts = append(parts, h[i:i+2])
	}
	return strings.Join(parts, ":")
}

func writeTempConfig(t *testing.T, content string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "config.json")
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestLoadConfigFileValid(t *testing.T) {
	p := writeTempConfig(t, `{
		"mode": "client",
		"psk": "test-only-high-entropy-secret",
		"addr": "1.2.3.4:4000",
		"encrypt": true,
		"web": {"addr": "127.0.0.1:8080", "auth": "admin:pw"},
		"client": {"conns": 4, "fec": true, "fec_group": 8}
	}`)
	cfg, err := loadConfigFile(p)
	if err != nil {
		t.Fatal(err)
	}
	cfg.applyDefaults()
	if err := cfg.Validate(); err != nil {
		t.Fatal(err)
	}
	if cfg.PSK != "test-only-high-entropy-secret" || cfg.Client.Conns != 4 || cfg.Client.FecGroup != 8 {
		t.Fatalf("字段解析不符: %+v", cfg)
	}
	if cfg.Client.SNI != "www.cloudflare.com" {
		t.Fatalf("SNI 默认值缺失: %s", cfg.Client.SNI)
	}
	if cfg.Web.Auth != "admin:pw" {
		t.Fatalf("web.auth 解析不符: %s", cfg.Web.Auth)
	}
}

func TestLoadConfigRejectsDeprecatedSessionToken(t *testing.T) {
	p := writeTempConfig(t, `{
		"mode":"server",
		"psk":"test-only-high-entropy-secret",
		"addr":":4000",
		"server":{"session_token":false}
	}`)
	_, err := loadConfigFile(p)
	if err == nil || !strings.Contains(err.Error(), "unknown field") {
		t.Fatalf("removed server.session_token must be rejected, got %v", err)
	}
}

func TestLoadConfigUnknownField(t *testing.T) {
	p := writeTempConfig(t, `{"mode":"client","addr":"1.2.3.4:4000","conns":2}`)
	// conns 在 client 子对象之下，顶层 conns 属未知字段
	_, err := loadConfigFile(p)
	if err == nil || !strings.Contains(err.Error(), "unknown field") {
		t.Fatalf("未知字段应报错, got %v", err)
	}
}

func TestLoadConfigBadMode(t *testing.T) {
	p := writeTempConfig(t, `{"mode":"proxy","addr":"1.2.3.4:4000"}`)
	cfg, err := loadConfigFile(p)
	if err != nil {
		t.Fatal(err)
	}
	cfg.applyDefaults()
	if err := cfg.Validate(); err == nil {
		t.Fatal("非法 mode 应校验失败")
	}
}

func TestValidateServerBadCIDR(t *testing.T) {
	cfg := &Config{Mode: "server", PSK: "test-only-high-entropy-secret", Addr: ":4000",
		Server: ServerConfig{V4CIDR: "not-a-cidr", V6CIDR: "fd00::/64"}}
	cfg.applyDefaults()
	if err := cfg.Validate(); err == nil {
		t.Fatal("非法 v4_cidr 应校验失败")
	}
}

func TestValidateWebAuthFormat(t *testing.T) {
	cfg := &Config{Mode: "client", PSK: "test-only-high-entropy-secret", Addr: "1.2.3.4:4000",
		Web: WebConfig{Addr: ":8080", Auth: "no-colon-here"}}
	cfg.applyDefaults()
	if err := cfg.Validate(); err == nil {
		t.Fatal("无冒号的 web.auth 应校验失败")
	}
}

func TestValidateCertSHA256Length(t *testing.T) {
	cfg := &Config{Mode: "client", PSK: "test-only-high-entropy-secret", Addr: "1.2.3.4:4000",
		Client: ClientConfig{CertSHA256: "aabb"}}
	cfg.applyDefaults()
	if err := cfg.Validate(); err == nil {
		t.Fatal("长度不足的 cert_sha256 应校验失败")
	}
	cfg.Client.CertSHA256 = strings.Repeat("ab", 32)
	if err := cfg.Validate(); err != nil {
		t.Fatalf("64 位 hex 指纹应通过: %v", err)
	}
}

// TestValidateInsecureRequiresCertSHA256 验证 insecure=true 的安全约束：
// 跳过系统 CA 校验却未锁定证书指纹，等于完全不验证对端身份，存在中间人
// 风险，必须在配置期就拒绝；提供 cert_sha256 后应通过。
func TestValidateInsecureRequiresCertSHA256(t *testing.T) {
	base := &Config{Mode: "client", PSK: "test-only-high-entropy-secret", Addr: "1.2.3.4:4000",
		Client: ClientConfig{Insecure: true}}
	base.applyDefaults()
	if err := base.Validate(); err == nil {
		t.Fatal("insecure=true 且无 cert_sha256 应校验失败（防中间人）")
	}
	// 显式锁定指纹后放行。
	base.Client.CertSHA256 = strings.Repeat("ab", 32)
	if err := base.Validate(); err != nil {
		t.Fatalf("insecure=true + cert_sha256 应通过: %v", err)
	}
	// insecure=false 时无需指纹（走系统 CA），不应被该约束拦截。
	base.Client.Insecure = false
	base.Client.CertSHA256 = ""
	if err := base.Validate(); err != nil {
		t.Fatalf("insecure=false 无需指纹应通过: %v", err)
	}
}

// TestValidatePSKMinLength 验证 PSK 最小长度安全约束：<16 字节的弱密钥被拒，
// ≥16 字节通过。短 PSK 是隧道唯一认证/加密输入，可被离线暴力破解。
func TestValidatePSKMinLength(t *testing.T) {
	cfg := &Config{Mode: "client", Addr: "1.2.3.4:4000"}
	cfg.applyDefaults()

	for _, short := range []string{"", "short", "123456789012345"} { // 0/5/15 字节
		cfg.PSK = short
		if err := cfg.Validate(); err == nil {
			t.Fatalf("PSK %q (len=%d) 应校验失败", short, len(short))
		}
	}

	// 恰好 16 字节通过；首尾空格不贡献有效熵，trim 后 <16 仍拒绝。
	cfg.PSK = "0123456789abcdef"
	if err := cfg.Validate(); err != nil {
		t.Fatalf("16 字节 PSK 应通过: %v", err)
	}
	cfg.PSK = "  0123456789ab  " // trim 后 12 字节
	if err := cfg.Validate(); err == nil {
		t.Fatal("trim 后不足 16 字节应校验失败（空格不贡献熵）")
	}
}

func TestInterfaceManagerDefaultsToSelf(t *testing.T) {
	cfg := &Config{
		Mode: "client",
		PSK:  "test-only-high-entropy-secret",
		Addr: "1.2.3.4:4000",
	}
	cfg.applyDefaults()
	if cfg.Client.InterfaceManager != "self" {
		t.Fatalf("default client.interface_manager = %q, want self", cfg.Client.InterfaceManager)
	}
	if err := cfg.Validate(); err != nil {
		t.Fatalf("default self-managed client should validate: %v", err)
	}
}

func TestClientModeForcesMCPDeployInternal(t *testing.T) {
	for _, deploy := range []string{mcpDeployInternal, mcpDeployPublic, mcpDeployBoth, ""} {
		cfg := &Config{
			Mode: "client",
			PSK:  "test-only-high-entropy-secret",
			Addr: "1.2.3.4:4000",
			Web:  WebConfig{Addr: "127.0.0.1:8080", Auth: "admin:x", MCP: MCPConfig{Deploy: deploy, Path: "/a1b2c3d4e5f6a7b8c9d0"}},
		}
		cfg.applyDefaults()
		if cfg.Web.MCP.Deploy != mcpDeployInternal {
			t.Fatalf("client mode with deploy=%q: got %q, want internal", deploy, cfg.Web.MCP.Deploy)
		}
		if !cfg.Web.MCP.deployAllowsInternal() {
			t.Fatal("client mode should always allow the internal MCP face")
		}
		if err := cfg.Validate(); err != nil {
			t.Fatalf("client mode should validate after deploy normalization: %v", err)
		}
	}
}

func TestServerModePreservesMCPDeploy(t *testing.T) {
	for deploy, want := range map[string]string{
		mcpDeployInternal: mcpDeployInternal,
		mcpDeployPublic:   mcpDeployPublic,
		mcpDeployBoth:     mcpDeployBoth,
	} {
		cfg := &Config{
			Mode: "server",
			PSK:  "test-only-high-entropy-secret",
			Addr: ":4000",
			Web:  WebConfig{Addr: ":8080", Auth: "admin:x", MCP: MCPConfig{Deploy: deploy, Path: "/a1b2c3d4e5f6a7b8c9d0"}},
		}
		cfg.applyDefaults()
		if cfg.Web.MCP.Deploy != want {
			t.Fatalf("server mode with deploy=%q: got %q, want %q", deploy, cfg.Web.MCP.Deploy, want)
		}
	}
}

func TestValidateNetifdInterfaceManager(t *testing.T) {
	base := func() *Config {
		cfg := &Config{
			Mode:   "client",
			PSK:    "test-only-high-entropy-secret",
			Addr:   "1.2.3.4:4000",
			Client: ClientConfig{InterfaceManager: "netifd"},
		}
		cfg.applyDefaults()
		return cfg
	}

	if err := base().Validate(); err != nil {
		t.Fatalf("netifd mode without self-managed routing should validate: %v", err)
	}

	cfg := base()
	cfg.Client.Fwmark = 256
	if err := cfg.Validate(); err == nil || !strings.Contains(err.Error(), "netifd") {
		t.Fatalf("netifd mode must reject fwmark routing, got %v", err)
	}

	cfg = base()
	cfg.Client.ExtraRoutes = []string{"10.0.0.0/8"}
	if err := cfg.Validate(); err == nil || !strings.Contains(err.Error(), "netifd") {
		t.Fatalf("netifd mode must reject extra_routes, got %v", err)
	}

	cfg = base()
	cfg.Client.SourceRules = []SourceRule{{From: "10.0.0.0/8", Table: 100}}
	if err := cfg.Validate(); err == nil || !strings.Contains(err.Error(), "netifd") {
		t.Fatalf("netifd mode must reject source_rules, got %v", err)
	}

	cfg = base()
	cfg.Up = "/usr/libexec/tlsvpn-custom-up"
	if err := cfg.Validate(); err == nil || !strings.Contains(err.Error(), "netifd") {
		t.Fatalf("netifd mode must reject generic lifecycle hooks, got %v", err)
	}

	cfg = base()
	cfg.Client.InterfaceManager = "invalid"
	if err := cfg.Validate(); err == nil || !strings.Contains(err.Error(), "interface_manager") {
		t.Fatalf("invalid interface manager should fail, got %v", err)
	}
}

func TestValidateBrutalBounds(t *testing.T) {
	cfg := &Config{Mode: "client", PSK: "test-only-high-entropy-secret", Addr: "1.2.3.4:4000", Client: ClientConfig{Conns: 1}}
	cfg.applyDefaults()
	cfg.BrutalUp = maxBrutalRateMbps + 1
	if err := cfg.Validate(); err == nil {
		t.Fatal("超过内核 max_pacing_rate 的 brutal_up 应校验失败")
	}
	cfg.BrutalUp = 100
	cfg.Client.Conns = 65537
	if err := cfg.Validate(); err == nil {
		t.Fatal("超过握手上限的 client.conns 应校验失败")
	}
}

func TestExampleConfigParses(t *testing.T) {
	p := writeTempConfig(t, exampleConfigJSON)
	cfg, err := loadConfigFile(p)
	if err != nil {
		t.Fatalf("-print-config 模板必须始终可解析: %v", err)
	}
	cfg.applyDefaults()
	if err := cfg.Validate(); err == nil || !strings.Contains(err.Error(), "known placeholder") {
		t.Fatalf("模板的占位凭据必须阻止直接启动，实际: %v", err)
	}
	cfg.PSK = "test-only-high-entropy-secret-4e390397818f"
	cfg.Web.Auth = "admin:test-only-password-9b9f5d25"
	if err := cfg.Validate(); err != nil {
		t.Fatalf("替换占位凭据后模板必须通过校验: %v", err)
	}
}

// TestRepoExampleConfigsValid 保证仓库根目录的示例配置与 schema 同步：
// 配置结构体字段变更而示例未跟时，本测试立即失败。
// 注意：不与 TestSelfSignedCertPersistence 并行——该测试会 os.Chdir，
// 而本测试依赖仓库根目录的相对路径。
func TestRepoExampleConfigsValid(t *testing.T) {
	for _, name := range []string{"config.server.json", "config.client.json"} {
		cfg, err := loadConfigFile(name)
		if err != nil {
			t.Errorf("%s 解析失败: %v", name, err)
			continue
		}
		cfg.applyDefaults()
		cfg.PSK = "test-only-high-entropy-secret-4e390397818f"
		cfg.Web.Auth = "admin:test-only-password-9b9f5d25"
		if err := cfg.Validate(); err != nil {
			t.Errorf("%s 校验失败: %v", name, err)
			continue
		}
		switch name {
		case "config.server.json":
			if cfg.Mode != "server" {
				t.Errorf("%s 的 mode 应为 server", name)
			}
		case "config.client.json":
			if cfg.Mode != "client" || cfg.Client.Conns < 1 {
				t.Errorf("%s 的 client 段不完整", name)
			}
		}
	}
}

func TestCertHashVerification(t *testing.T) {
	// 生成一张临时自签证书
	key, err := rsaGenerateForTest()
	if err != nil {
		t.Fatal(err)
	}
	tmpl := x509.Certificate{SerialNumber: big.NewInt(2), Subject: pkix.Name{CommonName: "hash-test"}}
	der, err := x509.CreateCertificate(randReaderForTest, &tmpl, &tmpl, key.Public(), key)
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256Hex(der)
	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})

	// 正确指纹（大小写不敏感）
	if err := verifyCertHash([][]byte{der}, strings.ToUpper(sum)); err != nil {
		t.Fatalf("正确指纹应通过: %v", err)
	}
	// 冒号分隔格式
	if err := verifyCertHash([][]byte{der}, colonHex(sum)); err != nil {
		t.Fatalf("冒号分隔指纹应通过: %v", err)
	}
	// 错误指纹必须失败（回归：sha256.New().Sum() 旧实现恒失败）
	if err := verifyCertHash([][]byte{der}, strings.Repeat("ab", 32)); err == nil {
		t.Fatal("错误指纹必须失败")
	}
	// 空证书链
	if err := verifyCertHash(nil, sum); err == nil {
		t.Fatal("空证书链应失败")
	}
	_ = certPEM
}

func TestSelfSignedCertPersistence(t *testing.T) {
	dir := t.TempDir()
	oldWd, _ := os.Getwd()
	if err := os.Chdir(dir); err != nil {
		t.Fatal(err)
	}
	defer os.Chdir(oldWd)

	c1 := getServerTLSConfig("", "")
	if len(c1.Certificates) == 0 {
		t.Fatal("证书链为空")
	}
	if _, err := os.Stat(selfSignedCertFile); err != nil {
		t.Fatalf("自签证书应持久化到磁盘: %v", err)
	}
	if _, err := os.Stat(selfSignedKeyFile); err != nil {
		t.Fatalf("自签私钥应持久化到磁盘: %v", err)
	}
	// 重启（再次调用）必须复用同一证书 —— 指纹锁定不因重启失效
	cfg2 := getServerTLSConfig("", "")
	if len(cfg2.Certificates) == 0 {
		t.Fatal("证书链为空")
	}
	fp1 := certFingerprintHex(c1.Certificates[0].Certificate[0])
	fp2 := certFingerprintHex(cfg2.Certificates[0].Certificate[0])
	if fp1 != fp2 {
		t.Fatalf("两次启动应复用同一张自签证书: %s != %s", fp1, fp2)
	}
}

// TestEncryptDefaultWhenAbsent 省略 encrypt 必须按开启处理：-print-config 模板
// 输出的是 true，省略字段若按 bool 零值 false 处理会让链路静默跑明文。
// 同时显式 "encrypt": false 必须原样保留，不能被默认值覆盖。
func TestEncryptDefaultWhenAbsent(t *testing.T) {
	cases := []struct {
		name    string
		body    string
		wantEnc bool
		wantSet bool
	}{
		{"省略 encrypt", `{"mode":"client","addr":"1.2.3.4:4000"}`, true, false},
		{"显式 true", `{"mode":"client","addr":"1.2.3.4:4000","encrypt":true}`, true, true},
		{"显式 false", `{"mode":"client","addr":"1.2.3.4:4000","encrypt":false}`, false, true},
	}
	for _, tc := range cases {
		cfg, err := loadConfigFile(writeTempConfig(t, tc.body))
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		if cfg.EncryptPresent != tc.wantSet {
			t.Fatalf("%s: EncryptPresent 期望 %v，实际 %v", tc.name, tc.wantSet, cfg.EncryptPresent)
		}
		cfg.applyDefaults()
		if cfg.Encrypt != tc.wantEnc {
			t.Errorf("%s: Encrypt 期望 %v，实际 %v", tc.name, tc.wantEnc, cfg.Encrypt)
		}
	}

	// 回归：默认只作用于"从配置文件加载"这一条路径。按代码构造的 Config
	//（测试、内嵌调用）显式写 Encrypt=false 必须原样保留，不能被翻成加密。
	lit := &Config{Mode: "client", Addr: "1.2.3.4:4000", Encrypt: false}
	lit.applyDefaults()
	if lit.Encrypt {
		t.Errorf("代码构造的 Encrypt=false 被 applyDefaults 翻成 true")
	}
}

// TestSaveConfigFileKeepsExplicitEncryptFalse 面板"保存配置"必须原样写回显式的
// "encrypt": false。Encrypt 刻意不带 omitempty：带了的话 false 会被省略，重载
// 时又被 loadConfigFile 的默认值翻回 true，用户显式关闭内层加密的意图静默丢失。
func TestSaveConfigFileKeepsExplicitEncryptFalse(t *testing.T) {
	p := writeTempConfig(t, `{"mode":"client","addr":"1.2.3.4:4000","encrypt":false}`)
	cfg, err := loadConfigFile(p)
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	cfg.SourcePath = p
	if err := SaveConfigFile(cfg); err != nil {
		t.Fatalf("save: %v", err)
	}
	round, err := loadConfigFile(p)
	if err != nil {
		t.Fatalf("reload: %v", err)
	}
	round.applyDefaults()
	if round.Encrypt {
		t.Fatalf("保存重载后 Encrypt 应为 false，实际 true（omitempty 丢掉了显式值）")
	}
	if !round.EncryptPresent {
		t.Fatalf("保存重载后 encrypt 字段应仍存在，实际缺失")
	}
}

func TestEncAlgoDefaultsAndValidation(t *testing.T) {
	base := Config{
		Mode:    "client",
		PSK:     "0123456789abcdef0123456789abcdef",
		Addr:    "127.0.0.1:4000",
		Encrypt: true,
		Client:  ClientConfig{Conns: 1},
	}
	base.applyDefaults()
	if base.EncAlgo != "gcm256" {
		t.Fatalf("default enc_algo=%q, want gcm256", base.EncAlgo)
	}
	if err := base.Validate(); err != nil {
		t.Fatalf("default gcm256 config rejected: %v", err)
	}

	fast := base
	fast.EncAlgo = "gcm128"
	if err := fast.Validate(); err != nil {
		t.Fatalf("explicit gcm128 config rejected: %v", err)
	}

	for _, algo := range []string{"chacha20", "xchacha20"} {
		cfg := base
		cfg.EncAlgo = algo
		if err := cfg.Validate(); err != nil {
			t.Fatalf("explicit %s config rejected: %v", algo, err)
		}
	}

	bad := base
	bad.EncAlgo = "bogus"
	if err := bad.Validate(); err == nil {
		t.Fatal("unknown enc_algo must be rejected")
	}

	plain := base
	plain.Encrypt = false
	plain.EncAlgo = "gcm128"
	plain.MinEnc = ""
	if err := plain.Validate(); err == nil {
		t.Fatal("enc_algo with encrypt=false must be rejected")
	}
}

// TestServerCertFingerprintSnapshot 验证 getServerTLSConfig 会把本机证书的
// SHA-256 指纹填入全局快照，供服务端 WebUI 连接列表展示 cert_sha256。
func TestServerCertFingerprintSnapshot(t *testing.T) {
	dir := t.TempDir()
	oldWd, _ := os.Getwd()
	if err := os.Chdir(dir); err != nil {
		t.Fatal(err)
	}
	defer os.Chdir(oldWd)

	cfg := getServerTLSConfig("", "")
	if len(cfg.Certificates) == 0 {
		t.Fatal("证书链为空")
	}
	want := certFingerprintHex(cfg.Certificates[0].Certificate[0])
	if got := serverCertFingerprint(); got != want {
		t.Fatalf("serverCertFingerprint() = %q, want %q", got, want)
	}
	if want == "" {
		t.Fatal("证书指纹不应为空")
	}
}

// TestPeerCertSHA256NilSafe 验证 peerCertSHA256 对 nil 连接返回空串（无对端
// 证书场景不 panic），采集函数可安全用于未握手/纯 PSK 连接。
func TestPeerCertSHA256NilSafe(t *testing.T) {
	if got := peerCertSHA256(nil); got != "" {
		t.Fatalf("peerCertSHA256(nil) = %q, want empty", got)
	}
}

// TestConnCertSHA256JSONContract 验证连接快照的 cert_sha256 字段在 JSON 序列化
// 时按契约出现——MCP tlsvpn_connections 透传的就是这两个快照，WebUI 连接列表
// 也读同一字段。保证客户端与服务端两侧都能向 MCP/WebUI 暴露证书指纹。
func TestConnCertSHA256JSONContract(t *testing.T) {
	clientSnap := connSnapshot{CertSHA256: "abc123"}
	clientJSON, err := json.Marshal(clientSnap)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(clientJSON), `"cert_sha256":"abc123"`) {
		t.Fatalf("connSnapshot 缺少 cert_sha256 字段: %s", clientJSON)
	}
	serverSnap := serverConnSnapshot{CertSHA256: "def456"}
	serverJSON, err := json.Marshal(serverSnap)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(serverJSON), `"cert_sha256":"def456"`) {
		t.Fatalf("serverConnSnapshot 缺少 cert_sha256 字段: %s", serverJSON)
	}
	// 空指纹应被 omitempty 省略（未握手/纯 PSK 连接不产生空字段）
	emptyJSON, err := json.Marshal(connSnapshot{})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(emptyJSON), "cert_sha256") {
		t.Fatalf("空 CertSHA256 应被 omitempty 省略: %s", emptyJSON)
	}
}

// TestMCPConfigSetCertSHA256 验证 MCP 的通用配置保存路径（mergeAndValidateConfig）
// 能设置 client.cert_sha256 并执行长度校验——MCP tlsvpn_config_save 控制证书
// 指纹锁定的入口。
func TestMCPConfigSetCertSHA256(t *testing.T) {
	old := &Config{}
	// client 模式必填 addr/psk；用合法值填充以便仅验证 cert_sha256 的校验路径。
	valid := `{"mode":"client","addr":"1.2.3.4:4000","psk":"` + strings.Repeat("a1", 32) + `","client":{"cert_sha256":"` + strings.Repeat("ab", 32) + `"}}`
	cfg, _, err := mergeAndValidateConfig(old, json.RawMessage(valid), nil, nil)
	if err != nil {
		t.Fatalf("合法 cert_sha256 应通过: %v", err)
	}
	if cfg.Client.CertSHA256 != strings.Repeat("ab", 32) {
		t.Fatalf("cert_sha256 未被设置: %q", cfg.Client.CertSHA256)
	}
	invalid := `{"mode":"client","addr":"1.2.3.4:4000","psk":"` + strings.Repeat("a1", 32) + `","client":{"cert_sha256":"short"}}`
	if _, _, err := mergeAndValidateConfig(old, json.RawMessage(invalid), nil, nil); err == nil {
		t.Fatal("非法 cert_sha256（非 64 hex）必须被拒绝")
	}
}

// TestMCPConfigSchedulerFields 验证 MCP 的通用配置路径覆盖调度设置字段
// （routing_algo / fec_strategy / fec_near_window_ms）：tlsvpn_config_get 经
// mcpRedactedConfig 保留它们，tlsvpn_config_save 经 mergeAndValidateConfig
// 能设置并校验。
func TestMCPConfigSchedulerFields(t *testing.T) {
	// 读取：mcpRedactedConfig 不得把调度字段当秘密抹掉
	src := &Config{RoutingAlgo: string(RoutingAlgoAuto), FecStrategy: string(FecStrategyNear), FecNearWindowMs: 20}
	redacted := mcpRedactedConfig(src)
	if redacted.RoutingAlgo != string(RoutingAlgoAuto) || redacted.FecStrategy != string(FecStrategyNear) || redacted.FecNearWindowMs != 20 {
		t.Fatalf("mcpRedactedConfig 丢了调度字段: %+v", redacted)
	}

	// 保存：合法调度字段应能通过并生效
	old := &Config{}
	valid := `{"mode":"client","addr":"1.2.3.4:4000","psk":"` + strings.Repeat("a1", 32) +
		`","routing_algo":"min_rtt_strict","fec_strategy":"near","fec_near_window_ms":15}`
	cfg, _, err := mergeAndValidateConfig(old, json.RawMessage(valid), nil, nil)
	if err != nil {
		t.Fatalf("合法调度字段应通过: %v", err)
	}
	if cfg.RoutingAlgo != "min_rtt_strict" || cfg.FecStrategy != "near" || cfg.FecNearWindowMs != 15 {
		t.Fatalf("调度字段未被设置: routing=%q fec=%q win=%d", cfg.RoutingAlgo, cfg.FecStrategy, cfg.FecNearWindowMs)
	}

	// 非法值必须被拒
	invalid := `{"mode":"client","addr":"1.2.3.4:4000","psk":"` + strings.Repeat("a1", 32) +
		`","routing_algo":"bogus"}`
	if _, _, err := mergeAndValidateConfig(old, json.RawMessage(invalid), nil, nil); err == nil {
		t.Fatal("非法 routing_algo 必须被拒绝")
	}
	badWin := `{"mode":"client","addr":"1.2.3.4:4000","psk":"` + strings.Repeat("a1", 32) +
		`","fec_near_window_ms":200}`
	if _, _, err := mergeAndValidateConfig(old, json.RawMessage(badWin), nil, nil); err == nil {
		t.Fatal("越界 fec_near_window_ms 必须被拒绝")
	}
}


func TestSelfSignedCertHasValidServerAuthMetadata(t *testing.T) {
	dir := t.TempDir()
	oldWd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir(dir); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := os.Chdir(oldWd); err != nil {
			t.Errorf("restore working directory: %v", err)
		}
	}()

	cfg := getServerTLSConfig("", "")
	if len(cfg.Certificates) != 1 || len(cfg.Certificates[0].Certificate) == 0 {
		t.Fatal("expected exactly one generated certificate")
	}
	leaf, err := x509.ParseCertificate(cfg.Certificates[0].Certificate[0])
	if err != nil {
		t.Fatalf("parse generated certificate: %v", err)
	}
	now := time.Now()
	if now.Before(leaf.NotBefore) || !now.Before(leaf.NotAfter) {
		t.Fatalf("generated certificate is not currently valid: NotBefore=%s NotAfter=%s now=%s",
			leaf.NotBefore, leaf.NotAfter, now)
	}
	if leaf.NotAfter.Before(now.AddDate(9, 0, 0)) {
		t.Fatalf("generated certificate lifetime is unexpectedly short: NotAfter=%s", leaf.NotAfter)
	}
	if leaf.SerialNumber == nil || leaf.SerialNumber.Sign() <= 0 || len(leaf.SerialNumber.Bytes()) > 16 {
		t.Fatalf("certificate serial must be a positive random 128-bit value: %v", leaf.SerialNumber)
	}
	if leaf.Subject.CommonName != "TLSVPN Self-Signed" || len(leaf.Subject.Organization) == 0 {
		t.Fatalf("certificate subject metadata missing: %+v", leaf.Subject)
	}
	if leaf.KeyUsage&x509.KeyUsageDigitalSignature == 0 || leaf.KeyUsage&x509.KeyUsageKeyEncipherment == 0 {
		t.Fatalf("certificate key usage is incomplete: %v", leaf.KeyUsage)
	}
	serverAuth := false
	for _, usage := range leaf.ExtKeyUsage {
		if usage == x509.ExtKeyUsageServerAuth {
			serverAuth = true
			break
		}
	}
	if !serverAuth {
		t.Fatalf("certificate lacks server-auth EKU: %v", leaf.ExtKeyUsage)
	}
	if len(leaf.DNSNames) == 0 || leaf.DNSNames[0] != "localhost" {
		t.Fatalf("certificate DNS SAN missing: %v", leaf.DNSNames)
	}
	if len(leaf.IPAddresses) < 2 {
		t.Fatalf("certificate loopback IP SANs missing: %v", leaf.IPAddresses)
	}
}


func TestExpiredSelfSignedCertIsRegenerated(t *testing.T) {
	dir := t.TempDir()
	oldWd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir(dir); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := os.Chdir(oldWd); err != nil {
			t.Errorf("restore working directory: %v", err)
		}
	}()

	key, err := rsaGenerateForTest()
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	oldTemplate := x509.Certificate{
		SerialNumber: big.NewInt(7),
		Subject:      pkix.Name{CommonName: "legacy TLSVPN"},
		NotBefore:    now.Add(-48 * time.Hour),
		NotAfter:     now.Add(-24 * time.Hour),
	}
	oldDER, err := x509.CreateCertificate(rand.Reader, &oldTemplate, &oldTemplate, key.Public(), key)
	if err != nil {
		t.Fatal(err)
	}
	oldFingerprint := certFingerprintHex(oldDER)
	oldCertPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: oldDER})
	oldKeyPEM := pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)})
	if err := os.WriteFile(selfSignedCertFile, oldCertPEM, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(selfSignedKeyFile, oldKeyPEM, 0o600); err != nil {
		t.Fatal(err)
	}

	cfg := getServerTLSConfig("", "")
	if len(cfg.Certificates) != 1 || len(cfg.Certificates[0].Certificate) == 0 {
		t.Fatal("expected regenerated certificate")
	}
	newDER := cfg.Certificates[0].Certificate[0]
	if got := certFingerprintHex(newDER); got == oldFingerprint {
		t.Fatal("expired legacy certificate was reused instead of regenerated")
	}
	leaf, err := x509.ParseCertificate(newDER)
	if err != nil {
		t.Fatal(err)
	}
	if !leaf.NotAfter.After(time.Now()) {
		t.Fatalf("regenerated certificate is still expired: %s", leaf.NotAfter)
	}
	if _, err := tls.LoadX509KeyPair(selfSignedCertFile, selfSignedKeyFile); err != nil {
		t.Fatalf("regenerated certificate/key pair was not persisted consistently: %v", err)
	}
}


// TestBrutalRatesPreserveExplicitZero verifies that omitted rates receive defaults,
// while explicit zero survives load, applyDefaults, save, and reload.
func TestBrutalRatesPreserveExplicitZero(t *testing.T) {
	cases := []struct {
		name string
		body string
		up, down uint64
	}{
		{"omitted", `{"mode":"client","addr":"1.2.3.4:4000"}`, 100, 500},
		{"explicit zero", `{"mode":"client","addr":"1.2.3.4:4000","brutal_up":0,"brutal_down":0}`, 0, 0},
		{"mixed", `{"mode":"client","addr":"1.2.3.4:4000","brutal_up":0,"brutal_down":250}`, 0, 250},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p := writeTempConfig(t, tc.body)
			cfg, err := loadConfigFile(p)
			if err != nil { t.Fatal(err) }
			cfg.applyDefaults()
			if cfg.BrutalUp != tc.up || cfg.BrutalDown != tc.down {
				t.Fatalf("loaded rates = %d/%d, want %d/%d", cfg.BrutalUp, cfg.BrutalDown, tc.up, tc.down)
			}
			cfg.SourcePath = p
			if err := SaveConfigFile(cfg); err != nil { t.Fatal(err) }
			reloaded, err := loadConfigFile(p)
			if err != nil { t.Fatal(err) }
			reloaded.applyDefaults()
			if reloaded.BrutalUp != tc.up || reloaded.BrutalDown != tc.down {
				t.Fatalf("round-trip rates = %d/%d, want %d/%d", reloaded.BrutalUp, reloaded.BrutalDown, tc.up, tc.down)
			}
		})
	}
}

func TestBrutalRatesAPIExplicitZero(t *testing.T) {
	old := &Config{
		Mode: "client", PSK: "0123456789abcdef0123456789abcdef",
		Addr: "127.0.0.1:4000",
	}
	zero := json.RawMessage(`{"mode":"client","psk":"0123456789abcdef0123456789abcdef","addr":"127.0.0.1:4000","brutal_up":0,"brutal_down":0}`)
	cfg, _, err := mergeAndValidateConfig(old, zero, nil, nil)
	if err != nil { t.Fatalf("explicit zero rates rejected: %v", err) }
	if cfg.BrutalUp != 0 || cfg.BrutalDown != 0 {
		t.Fatalf("API explicit zero rates normalized to %d/%d", cfg.BrutalUp, cfg.BrutalDown)
	}
	omitted := json.RawMessage(`{"mode":"client","psk":"0123456789abcdef0123456789abcdef","addr":"127.0.0.1:4000"}`)
	cfg, _, err = mergeAndValidateConfig(old, omitted, nil, nil)
	if err != nil { t.Fatalf("omitted rates rejected: %v", err) }
	if cfg.BrutalUp != 100 || cfg.BrutalDown != 500 {
		t.Fatalf("omitted rates defaults = %d/%d, want 100/500", cfg.BrutalUp, cfg.BrutalDown)
	}
}

