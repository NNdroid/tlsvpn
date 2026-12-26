package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"

	"go.uber.org/zap/zapcore"
)

// ======================= JSON 配置文件 =======================
//
// -c <path> 指定 JSON 配置文件后，文件即唯一配置来源（其余命令行标志被忽略），
// 便于 review 与版本管理。字段与命令行标志一一对应：
//
//	{
//	  "mode": "client",
//	  "psk": "change-me",
//	  "addr": "1.2.3.4:4000,[::1]:4000",
//	  "conns": 4, "fec": true, "fec_group": 4,
//	  "encrypt": true, "enc_algo": "gcm256",
//	  "web": { "addr": ":8080", "auth": "admin:secret" }
//	}
//
// 未指定的字段取默认值；出现未知字段直接报错（防拼写错误静默失效）。

// 数据面写队列优先级默认值与范围。控制帧（心跳/RTT 探针/FEC 控制）默认
// 高于数据帧：探针与心跳是及时性敏感的少量帧，被数据洪流压后会延迟重拨
// 判死与单向时延收敛；数值相等则维持 select 随机竞争（现状）。
//
// 范围 [0,10]，数值越大优先级越高（帧越先处理）。0 是合法的**最低**优先级
// （不再当"未配置"哨兵）：nil 指针表示未配置并回落默认，显式 0 表示明确
// 最低。默认 control=7、data=5 保持"控制优先"语义，同时给两个方向都留出
// 调高空间（control 可到 8-10 更控制优先，data 可到 8-10 数据优先），避免
// 默认值落在边界上使"反方向"配置被默认值压制。
const (
	defaultPriorityControl = 7
	defaultPriorityData    = 5
	maxFramePriority       = 10
)

// defaultProbeMinHalfRTTUs 单向时延分解的物理锚定下界（µs），默认 1000µs(1ms)。
//
// 参考连接 ref 的自回包探针 decay 会被 decayed-min 采到极小极值（同机回环、
// 批处理对齐、亚毫秒采样），使 halfRef 地板成亚毫秒伪值，ref 自己的去/回程被
// 钉成"去程 1ms"这类物理上不可能（跨境最低光速延迟远超此）的读数。抬到应用层
// 最小可能的半程下界可消掉该伪值；不抬到内核 min_rtt/2 是为了避免跨尺度混用
// （探针尺度 vs 物理地板），后者会重新引入系统性偏高。
const defaultProbeMinHalfRTTUs = 1000

// intValue 解引用可选优先级指针；nil（未配置，理论不应出现于已归一化配置）
// 返回 0，即最低优先级。
func intValue(p *int) int {
	if p == nil {
		return 0
	}
	return *p
}

// Config 顶层配置
type Config struct {
	Mode     string `json:"mode"`                // 必填：server | client
	PSK      string `json:"psk"`                 // 预共享密钥
	Tap      string `json:"tap,omitempty"`       // TAP 设备名（默认 tap0）
	Mac      string `json:"mac,omitempty"`       // 手动指定 MAC
	Addr     string `json:"addr"`                // server: 监听地址；client: 目标地址列表
	LogLevel string `json:"log_level,omitempty"` // 默认 info
	Up       string `json:"up,omitempty"`        // 隧道就绪后执行一次（直接 exec，不经 shell）
	Down     string `json:"down,omitempty"`      // 进程退出/启动回滚时执行一次
	// 内层加密（GCM 协商）。刻意不带 omitempty：否则面板"保存配置"会丢掉
	// 显式的 false，下次重载又被默认值翻回 true。
	Encrypt    bool   `json:"encrypt"`
	EncAlgo    string `json:"enc_algo,omitempty"` // gcm256（默认）| gcm128 | chacha20 | xchacha20
	MinEnc     string `json:"min_enc,omitempty"`  // 最低内层加密强度：gcm（空/any=不设下限）
	PadMode    string `json:"pad_mode,omitempty"` // 混淆填充：bucket | off（默认 bucket）
	Socks5     string `json:"socks5,omitempty"`   // 全局 SOCKS5 出口（client）
	Brutal     bool   `json:"brutal,omitempty"`
	BrutalUp   uint64 `json:"brutal_up"`   // Mbps; 0 is an explicit unlimited budget
	BrutalDown uint64 `json:"brutal_down"` // Mbps; 0 is an explicit unlimited budget
	// Presence bits distinguish an omitted rate (default 100/500) from explicit zero.
	brutalUpSet   bool `json:"-"`
	brutalDownSet bool `json:"-"`
	// 数据面写队列优先级：控制帧（心跳/RTT 探针/FEC 控制）与数据帧谁先写。
	// 范围 [0,10]，数值越高越先处理；默认控制=7、数据=5（控制优先）。
	// nil=未配置（回落默认）；显式 0=最低优先级（合法，不再当"未配置"）。
	// 指针区分"未配置"与"显式 0"：JSON 省略时 nil，序列化为 0 时非 nil，
	// 保证面板回传"priority_control:0"不会被静默改成默认值。
	// 仅影响同一条物理连接上两类帧的写出顺序，不进 TLSVPN 线路格式。
	PriorityControl *int `json:"priority_control,omitempty"`
	PriorityData    *int `json:"priority_data,omitempty"`
	// ProbeMinHalfRTTUs 单向时延分解的物理锚定下界（µs）。参考连接 ref 的自回包
	// decayed-min 可能采到亚毫秒极值，使 halfRef 地板成伪值，令 ref 自身去/回程
	// 显示成物理上不可能的小值。该下界防止锚定被污染。
	// nil=未配置（回落默认 1000µs）；0=显式禁用下界（不推荐，会复现伪值）。
	// 仅观测/分解用，不进 TLSVPN 线路格式。
	ProbeMinHalfRTTUs *int `json:"probe_min_half_rtt_us,omitempty"`
	// ClockSync enables opt-in calibrated absolute one-way delay measurement
	// using negotiated 0x0A/0x0B wall-clock frames guarded by kernel adjtimex(2)
	// error bounds. Default false (preserves v7 behavior).
	ClockSync       bool `json:"clock_sync,omitempty"`
	ClockMaxErrorUS int  `json:"clock_max_error_us,omitempty"`
	// RoutingAlgo 多路径调度器的选路算法（见 RoutingAlgo 常量）：auto / latency_strict /
	// latency_sticky / min_rtt_strict / min_rtt_adaptive / roundtrip_strict。默认 auto，
	// 可热更、无需重启。作用于本端 egress（client 上行 / server 下行）。
	RoutingAlgo string `json:"routing_algo,omitempty"`
	// SchedEnvelope 候选资格门（near-minRTT envelope）的度量维度：rtt（内核
	// min_rtt 往返地板，默认，历史行为）/ fwd（本端去程排名键）。
	// fwd 让"去程最快但往返很慢"的极不对称路径也能准入本端 egress 候选集——它慢的
	// 那一侧是对端发送方向，会被对端自己的门挡掉，两端各自按发送方向设门。
	// 可热更、无需重启。作用于本端 egress（client 上行 / server 下行）。
	SchedEnvelope string `json:"sched_envelope,omitempty"`
	// SchedEnvelopeMs fwd 模式的去程准入窗口（毫秒）：去程相对本组最小值的差
	// ≤ 该值即准入。默认 20，范围 [1,500]，可热更。与 fec_near_window_ms 同量纲
	// 但语义独立（这里管准入，那里管 parity 资格）。
	SchedEnvelopeMs int `json:"sched_envelope_ms,omitempty"`
	// SchedHealthPenaltyUs 路径健康罚时的单位值（µs）：每次探针连续超时、每个
	// 200ms 窗 TCP 重传段在排名键上加的罚时（总量各自封顶 10ms）。默认 2000，
	// 0=禁用健康罚时（背景丢包恒定的链路上，罚时会永久压制"仍是本组最快"的
	// 路径，此时可关）。可热更。
	SchedHealthPenaltyUs *int `json:"sched_health_penalty_us,omitempty"`
	// FecStrategy parity 分发策略（见 FecStrategy 常量）：auto（所有健康后端轮转，
	// 默认）/ near（只投到去程单程时延与数据路径相差 ≤ fec_near_window_ms 的连接）。
	// 可热更、无需重启。作用于本端 egress。
	FecStrategy string `json:"fec_strategy,omitempty"`
	// FecNearWindowMs near 策略的去程时延窗口（毫秒）。默认 10，范围 [1,100]，可热更。
	FecNearWindowMs int `json:"fec_near_window_ms,omitempty"`
	// 按日流量统计：traffic_days 为保留天数（默认 30，最大 3650，面板热更生效）；
	// traffic_file 为持久化文件，留空时默认放在配置文件同目录的
	// tlsvpn-traffic.json（经命令行标志启动、无配置文件来源时仅内存统计）。
	TrafficDays int          `json:"traffic_days,omitempty"`
	TrafficFile string       `json:"traffic_file,omitempty"`
	Web         WebConfig    `json:"web,omitempty"`
	Server      ServerConfig `json:"server,omitempty"`
	Client      ClientConfig `json:"client,omitempty"`

	// SourcePath 配置文件来源路径（-c 指定）；面板"保存配置"写回此文件。
	// 经命令行标志启动时为空，此时面板保存返回错误提示。
	SourcePath string `json:"-"`
	// EncryptPresent 标记配置文件里是否显式写了 encrypt。bool 无法自辨"字段
	// 缺失"与"显式 false"，靠这个标记让 loadConfigFile 能把"未写"当成开启处理。
	EncryptPresent bool `json:"-"`
}

// WebConfig Web 面板（可选，addr 留空则不启动）
type WebConfig struct {
	Addr string `json:"addr,omitempty"`
	Auth string `json:"auth,omitempty"` // user:pass
	Cert string `json:"cert,omitempty"` // HTTPS 证书（可选）
	Key  string `json:"key,omitempty"`  // HTTPS 私钥（可选）
	// Bind 面板监听位置：
	//   "tunnel" — 仅绑定隧道 IP（server 用网关 IP，client 用分配的 IP，
	//              IPv4+IPv6 各一个 listener），不占本机物理网卡端口，
	//              面板只有进入隧道才能访问；
	//   "all"    — 绑定全部接口（旧行为）。
	// 端口取自 Addr 的端口部分。
	Bind string `json:"bind,omitempty"` // 默认 all
	// BehindProxy 显式声明面板位于 TLS 终止反向代理之后：代理转发 https 请求
	// 到明文本进程，session cookie 因此一律标记 Secure，不再依赖客户端可控的
	// X-Forwarded-Proto 头。默认 false（直连或本进程自带 TLS listener）。
	BehindProxy bool      `json:"behind_proxy,omitempty"`
	MCP         MCPConfig `json:"mcp,omitempty"` // 同端口 MCP Server 的独立认证策略
}

// ServerConfig 服务端专属
type ServerConfig struct {
	V4CIDR string `json:"v4_cidr,omitempty"` // 默认 10.0.0.0/24
	V6CIDR string `json:"v6_cidr,omitempty"` // 默认 fd00::/64
	Cert   string `json:"cert,omitempty"`    // 留空则自动生成并持久化自签证书
	Key    string `json:"key,omitempty"`
	// MaxSessions 并发会话数上限（0 = 默认 1024）。v6 池在 /64 下实际不会
	// 枯竭，没有上限的话任何持 PSK 者轮换 MAC 即可无限创建会话（每会话
	// 3-4 个 goroutine + 4096 深发送队列 + 重排环形缓冲），直到 OOM。
	// 达到上限后新握手按认证失败处理（焦油坑）。可热更，作用于新会话。
	MaxSessions int `json:"max_sessions,omitempty"`
	// FecGroupMin/Max 是服务端接受的对端 FEC 分组大小 K 的区间。请求 FEC 而
	// K 越界的握手按请求形态错误拒连（不夹取、不降级，见 server.go 的拒连闸）。
	// 默认 [2, 64] = 协议允许范围，即默认不额外限制。
	// 方向注意：每个 FEC 组只发送一份 parity，冗余开销约 1/K —— K 越大开销越小，
	// 所以限带宽要调高 min（地板），调低 max 限的是待收帧缓冲与恢复时延上限。
	FecGroupMin int `json:"fec_group_min,omitempty"`
	FecGroupMax int `json:"fec_group_max,omitempty"`
}

// ClientConfig 客户端专属
type ClientConfig struct {
	// InterfaceManager controls who owns L3 interface configuration.
	// "self" keeps the existing Linux behavior: tlsvpn brings the TAP up,
	// assigns tunnel addresses and manages policy routing itself.
	// "netifd" is for OpenWrt protocol-handler integration: tlsvpn still
	// creates and owns the TAP/data plane, while netifd owns addresses,
	// routes, metrics and firewall lifecycle through fixed helper scripts.
	InterfaceManager string `json:"interface_manager,omitempty"`
	ReqV4            string `json:"req_v4,omitempty"`
	ReqV6            string `json:"req_v6,omitempty"`
	SNI              string `json:"sni,omitempty"` // 默认 www.cloudflare.com
	Insecure         bool   `json:"insecure,omitempty"`
	CertSHA256       string `json:"cert_sha256,omitempty"` // 证书指纹锁定
	Fwmark           int    `json:"fwmark,omitempty"`
	// FwmarkPriority 是策略路由规则的优先级；0 = 交给内核分配（默认）。
	// 混有其他 ip rule 的机器上用它压住或抬高本项目的规则。
	FwmarkPriority int `json:"fwmark_priority,omitempty"`
	// ExtraRoutes 是 fwmark 表里除默认路由外的额外路由，语法取 iproute2 的序列化
	// 形式：单个前缀 + 可选 dev，例如 "fd99:10:5:8::/64 dev tap0"。地址族由前缀
	// 自动判定，无需再写 -4/-6；未写 dev 时默认走隧道网卡。配置加载期即校验。
	ExtraRoutes []string `json:"extra_routes,omitempty"`
	// SourceRules 按源地址前缀安装策略路由规则（ip rule from <from> table <table>）。
	//
	// 它和 Fwmark 匹配的东西根本不同：Fwmark 走 SO_MARK，只标记本进程自己写的包；
	// SourceRules 匹配包上的源地址，内核转发的流量同样命中。转发包没有任何 socket，
	// SO_MARK 碰不到它，所以"给 socket 打 mark"这条路对转发流量不适用，也只有
	// netfilter（nftables）能在 PREROUTING 给转发包注入 mark——SourceRules 按源
	// 前缀匹配，两者都不需要。
	//
	// 典型用途是 NPT 网关的回程路由：NPT 把内网地址翻译成公网前缀后，回程包的
	// 源地址就落在该公网前缀里（conntrack 的反向 NAT 在 PREROUTING 完成，早于
	// 路由决策），按源前缀即可把回程精确导向承载该前缀的接口。
	SourceRules []SourceRule `json:"source_rules,omitempty"`
	Conns       int          `json:"conns,omitempty"` // 默认 1
	FEC         bool         `json:"fec,omitempty"`
	FecGroup    int          `json:"fec_group,omitempty"` // 默认 4
	ECMP        ECMPConfig   `json:"ecmp,omitempty"`
}

// SourceRule 一条按源地址前缀匹配的策略路由规则。
type SourceRule struct {
	// From 源地址前缀，缺掩码时按主机路由补全（/32 或 /128）。
	From string `json:"from"`
	// Table 路由表号，必须显式给出。Fwmark 的表号等于 mark 值、不用填，这里没有
	// 可推导的来源，所以不允许省略。
	Table int `json:"table"`
	// Priority 规则优先级；0 = 交给内核分配。
	Priority int `json:"priority,omitempty"`
	// Routes 该表里除默认路由外的额外路由，语法同 ExtraRoutes。默认路由由程序
	// 按握手下发的网关自动写入，无需在这里重复声明。
	Routes []string `json:"routes,omitempty"`
}

// exampleConfigJSON -print-config 输出的模板（可直接改用）
const exampleConfigJSON = `{
  "mode": "client",
	  "psk": "REPLACE-WITH-A-RANDOM-SECRET",
  "addr": "203.0.113.10:4000,[2001:db8::10]:4000",
  "log_level": "info",
  "up": "",
  "down": "",
  "encrypt": true,
  "enc_algo": "gcm256",
  "min_enc": "gcm",
  "pad_mode": "bucket",
  "brutal": true,
  "brutal_up": 100,
  "brutal_down": 500,
  "socks5": "",
  "routing_algo": "auto",
  "sched_envelope": "rtt",
  "sched_health_penalty_us": 2000,
  "sched_envelope_ms": 20,
  "fec_strategy": "auto",
  "fec_near_window_ms": 10,
  "tap": "tap0",
  "mac": "",
  "web": {
    "addr": ":8080",
	    "auth": "admin:REPLACE-WITH-A-RANDOM-PASSWORD",
	    "bind": "tunnel",
    "cert": "",
    "key": "",
    "mcp": {
      "auth_mode": "inherit_web",
      "username": "",
      "credential": "",
      "api_key_header": "X-API-Key",
      "deploy": "internal",
      "path": "/0123456789abcdef0123",
      "oauth": {
        "jwks_url": "",
        "issuer": "",
        "audience": "",
        "resource": "",
        "authorization_servers": [],
        "required_scopes": []
      }
    }
  },
  "client": {
    "interface_manager": "self",
    "conns": 4,
    "fec": true,
    "fec_group": 4,
    "sni": "www.cloudflare.com",
    "insecure": false,
    "cert_sha256": "",
    "req_v4": "",
    "req_v6": "",
		"fwmark": 0,
    "fwmark_priority": 0,
    "extra_routes": [],
    "source_rules": []
  },
  "server": {
    "v4_cidr": "10.0.0.0/24",
    "v6_cidr": "fd00::/64",
    "cert": "",
    "key": "",
    "max_sessions": 1024
  }
}`

// loadConfigFile 读取并解析 JSON 配置（未知字段报错），不包含默认值填充。
// 唯一例外是 encrypt：bool 无法自辨"字段缺失"与"显式 false"，而这里
// 是唯一还能看到原始 JSON 的地方，所以"未写按开启处理"的默认放在这里，
// 而不是放进共享的 applyDefaults。
func loadConfigFile(path string) (*Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read config: %v", err)
	}
	// 配置文件含 PSK 等敏感信息：group/other 可读时提示收紧到 600（仅告警，
	// 不拒绝加载）。权限位语义仅对类 Unix 平台成立——Windows 的 FileMode.Perm
	// 由只读属性映射而来，检查会误报。main() 在 initLogger 之前调用本函数，
	// 此时包级 log 尚未就绪，降级输出到 stderr。
	if fi, statErr := os.Stat(path); statErr == nil && runtime.GOOS != "windows" && fi.Mode().Perm()&0o077 != 0 {
		msg := fmt.Sprintf("config file %s is readable by group/other (perm %04o); consider: chmod 600 %s",
			path, fi.Mode().Perm(), path)
		if log != nil {
			log.Warnf("%s", msg)
		} else {
			fmt.Fprintln(os.Stderr, "tlsvpn: warning: "+msg)
		}
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	cfg := &Config{}
	if err := dec.Decode(cfg); err != nil {
		return nil, fmt.Errorf("parse config %s: %v", path, err)
	}
	var probe struct {
		Encrypt    *bool   `json:"encrypt"`
		BrutalUp   *uint64 `json:"brutal_up"`
		BrutalDown *uint64 `json:"brutal_down"`
	}
	if json.Unmarshal(data, &probe) == nil {
		cfg.brutalUpSet = probe.BrutalUp != nil
		cfg.brutalDownSet = probe.BrutalDown != nil
		cfg.EncryptPresent = probe.Encrypt != nil
		// 未写 encrypt 按开启处理：-print-config 模板一直输出 true，省略字段若仍
		// 按 bool 零值 false 处理，整条链路会静默跑明文，与模板读起来完全相反。
		// 只在这里默认，不进 applyDefaults——那是共享路径，按代码构造的
		// Config{Encrypt: false}（含测试与内嵌调用）不该被静默翻成加密。
		if probe.Encrypt == nil {
			cfg.Encrypt = true
		}
	}
	return cfg, nil
}

// applyDefaults 填充未指定的默认值（与命令行标志默认值保持一致）
func (c *Config) applyDefaults() {
	if c.Tap == "" {
		c.Tap = "tap0"
	}
	if c.TrafficDays <= 0 {
		c.TrafficDays = defaultTrafficDays
	}
	if c.LogLevel == "" {
		c.LogLevel = "info"
	}
	if c.PadMode == "" {
		c.PadMode = padModeBucket // 小帧填充到固定长度桶，额外线路开销远低于随机填充
	}
	if !c.brutalUpSet && c.BrutalUp == 0 {
		c.BrutalUp = 100
	}
	if !c.brutalDownSet && c.BrutalDown == 0 {
		c.BrutalDown = 500
	}
	// nil=未配置：回落默认（控制优先）。显式 0 是合法的最低优先级，与缺失
	// 区分开（指针非 nil），applyDefaults 不得覆盖。
	if c.PriorityControl == nil {
		v := defaultPriorityControl
		c.PriorityControl = &v
	}
	if c.PriorityData == nil {
		v := defaultPriorityData
		c.PriorityData = &v
	}
	// nil=未配置：回落默认 1000µs(1ms)。显式 0 是合法值（禁用下界），指针非
	// nil，applyDefaults 不得覆盖——与优先级字段的"未配置 vs 显式 0"纪律一致。
	if c.ProbeMinHalfRTTUs == nil {
		v := defaultProbeMinHalfRTTUs
		c.ProbeMinHalfRTTUs = &v
	}
	if c.ClockMaxErrorUS == 0 {
		c.ClockMaxErrorUS = defaultClockMaxErrorUS
	}
	if c.Web.Bind == "" {
		c.Web.Bind = "all"
	}
	c.Web.MCP.applyDefaults()
	// 客户端没有公网 VPN listener：deploy 的 public/both 面只存在于服务端
	// （server.addr 的 TLS 后分派，见 publicMCPDispatcher）。client 模式强制
	// deploy=internal，否则 deploy=public 会让 deployAllowsInternal()=false 而
	// 客户端又无公网面，导致客户端 MCP 整体不可达。
	if c.Mode == "client" {
		c.Web.MCP.Deploy = mcpDeployInternal
	}
	if c.Encrypt {
		if c.EncAlgo == "" {
			c.EncAlgo = "gcm256"
		}
		if c.MinEnc == "" {
			c.MinEnc = "gcm"
		}
	}
	if c.Mode == "server" {
		if c.Addr == "" {
			c.Addr = "0.0.0.0:4000"
		}
		if c.Server.V4CIDR == "" {
			c.Server.V4CIDR = "10.0.0.0/24"
		}
		if c.Server.V6CIDR == "" {
			c.Server.V6CIDR = "fd00::/64"
		}
		if c.Server.MaxSessions == 0 {
			c.Server.MaxSessions = 1024
		}
		// 区间默认取协议边界，即未配置时不额外限制
		if c.Server.FecGroupMin == 0 {
			c.Server.FecGroupMin = fecMinGroup
		}
		if c.Server.FecGroupMax == 0 {
			c.Server.FecGroupMax = fecMaxGroup
		}
	}
	if c.Mode == "client" {
		if c.Client.InterfaceManager == "" {
			c.Client.InterfaceManager = "self"
		}
		if c.Client.SNI == "" {
			c.Client.SNI = "www.cloudflare.com"
		}
		if c.Client.Conns == 0 {
			c.Client.Conns = 1
		}
		if c.Client.FecGroup == 0 {
			c.Client.FecGroup = 4
		}
		c.Client.ECMP.applyDefaults()
	}
	// 调度/FEC 策略字段是全局的（client 上行 / server 下行都用），无 mode 语义，
	// 放在顶层对所有 mode 无条件填充默认。
	if c.RoutingAlgo == "" {
		c.RoutingAlgo = string(RoutingAlgoAuto)
	}
	if c.SchedEnvelope == "" {
		c.SchedEnvelope = string(SchedEnvelopeRTT)
	}
	if c.SchedEnvelopeMs == 0 {
		c.SchedEnvelopeMs = schedEnvelopeDefaultMs
	}
	if c.SchedHealthPenaltyUs == nil {
		v := schedHealthPenaltyDefaultUS
		c.SchedHealthPenaltyUs = &v
	}
	if c.FecStrategy == "" {
		c.FecStrategy = string(FecStrategyAuto)
	}
	if c.FecNearWindowMs == 0 {
		c.FecNearWindowMs = fecNearWindowDefaultMs
	}
}

// Validate 校验配置合法性。在 applyDefaults 之后调用。
func (c *Config) Validate() error {
	if err := validateHookPath("up", c.Up); err != nil {
		return err
	}
	if err := validateHookPath("down", c.Down); err != nil {
		return err
	}
	if c.BrutalUp > maxBrutalRateMbps || c.BrutalDown > maxBrutalRateMbps {
		return fmt.Errorf("brutal_up/brutal_down must not exceed %d Mbps", maxBrutalRateMbps)
	}
	// 优先级范围 [0,10]，0=最低（合法）。负值越界，>maxFramePriority 越界；
	// nil 只在绕过 applyDefaults 直接 Validate 时出现，同样拒绝。
	if c.PriorityControl == nil || *c.PriorityControl < 0 || *c.PriorityControl > maxFramePriority {
		return fmt.Errorf("priority_control must be in [0, %d]", maxFramePriority)
	}
	if c.PriorityData == nil || *c.PriorityData < 0 || *c.PriorityData > maxFramePriority {
		return fmt.Errorf("priority_data must be in [0, %d]", maxFramePriority)
	}
	// 物理锚定下界非负：负值无物理意义；nil 只在绕过 applyDefaults 直接 Validate
	// 时出现，拒绝。上限 3_600_000µs（=3.6s，低于 oneWayRankZeroUS=4s 的编码
	// 零点，留 0.4s 余量）防误配成天文数字把选路全废。
	if c.ProbeMinHalfRTTUs == nil || *c.ProbeMinHalfRTTUs < 0 || *c.ProbeMinHalfRTTUs > 3_600_000 {
		return fmt.Errorf("probe_min_half_rtt_us must be in [0, 3600000]")
	}
	if c.TrafficDays < 1 || c.TrafficDays > maxTrafficDays {
		return fmt.Errorf("traffic_days must be between 1 and %d", maxTrafficDays)
	}
	if c.Mode == "client" && c.Client.Conns > 1<<16 {
		return fmt.Errorf("client.conns must not exceed 65536")
	}
	switch c.Mode {
	case "server", "client":
	case "":
		return fmt.Errorf("mode is required (server or client)")
	default:
		return fmt.Errorf("invalid mode %q (must be server or client)", c.Mode)
	}
	if c.Addr == "" {
		return fmt.Errorf("addr is required")
	}
	// client 模式下 addr 是逗号分隔的目标列表：全空/全分隔符的字符串会在
	// parseServerAddresses 得到空表，空表会让 dialAndServe 的取模除零 panic。
	// 在校验层直接拒绝，避免面板/MCP 热更绕过启动路径的 log.Fatalf 防线。
	if c.Mode == "client" && len(parseServerAddresses(c.Addr)) == 0 {
		return fmt.Errorf("addr must contain at least one target address (comma-separated)")
	}
	psk := strings.TrimSpace(c.PSK)
	if psk == "" {
		return fmt.Errorf("psk is required; generate a high-entropy random secret")
	}
	// 最小 16 字节（128 位熵下限）。PSK 是隧道唯一的认证与加密输入，短密钥
	// 可被离线暴力破解；长度校验基于 trim 后的有效字节（首尾空格不贡献熵）。
	// 推荐 32+ 字节随机；此处只设下限，上界由用户自行把握。
	if len(psk) < 16 {
		return fmt.Errorf("psk must be at least 16 bytes (got %d); generate a high-entropy random secret", len(psk))
	}
	switch strings.ToLower(psk) {
	case "quic_secret", "change-me", "change-me-please", "replace-with-a-random-secret":
		return fmt.Errorf("psk uses a known placeholder; replace it with a high-entropy random secret")
	}
	if c.Mac != "" && !isValidMACString(c.Mac) {
		return fmt.Errorf("invalid mac %q (want a non-zero unicast aa:bb:cc:dd:ee:ff address)", c.Mac)
	}
	var l zapcore.Level
	if err := l.UnmarshalText([]byte(c.LogLevel)); err != nil {
		return fmt.Errorf("invalid log_level %q", c.LogLevel)
	}
	if err := ensureBasicAuthFormat(c.Web.Auth); err != nil {
		return err
	}
	if strings.EqualFold(c.Web.Auth, "admin:change-me") || strings.EqualFold(c.Web.Auth, "admin:replace-with-a-random-password") {
		return fmt.Errorf("web.auth uses a known placeholder; replace it with a unique password")
	}
	if err := c.Web.MCP.Validate(); err != nil {
		return err
	}
	if (c.Web.Cert == "") != (c.Web.Key == "") {
		return fmt.Errorf("web.cert and web.key must be provided together")
	}
	if c.Web.Bind != "all" && c.Web.Bind != "tunnel" {
		return fmt.Errorf("invalid web.bind %q (want all or tunnel)", c.Web.Bind)
	}
	if c.Web.Addr != "" && c.Web.Auth == "" {
		return fmt.Errorf("web.auth is required whenever the dashboard is enabled")
	}
	if c.Web.Addr != "" && c.Web.Bind == "all" && webAddrIsPublic(c.Web.Addr) {
		if c.Web.Cert == "" || c.Web.Key == "" {
			return fmt.Errorf("web.cert and web.key are required for a non-loopback dashboard listener")
		}
	}
	switch c.EncAlgo {
	case "", "gcm256", "gcm128", "chacha20", "xchacha20":
	default:
		return fmt.Errorf("invalid enc_algo %q (want gcm256, gcm128, chacha20 or xchacha20)", c.EncAlgo)
	}
	if c.EncAlgo != "" && !c.Encrypt {
		return fmt.Errorf("enc_algo %q requires encrypt=true", c.EncAlgo)
	}
	switch c.MinEnc {
	case "", "any", "gcm":
	default:
		return fmt.Errorf("invalid min_enc %q (want gcm, any or empty)", c.MinEnc)
	}
	switch c.PadMode {
	case padModeOff, padModeBucket:
	default:
		return fmt.Errorf("invalid pad_mode %q (want %s or %s)",
			c.PadMode, padModeOff, padModeBucket)
	}
	if c.MinEnc != "" && c.MinEnc != "any" && !c.Encrypt {
		return fmt.Errorf("min_enc %q requires encrypt=true", c.MinEnc)
	}
	if c.ClockMaxErrorUS < minClockMaxErrorUS || c.ClockMaxErrorUS > maxClockMaxErrorUS {
		return fmt.Errorf("clock_max_error_us %d must be in [%d, %d]", c.ClockMaxErrorUS, minClockMaxErrorUS, maxClockMaxErrorUS)
	}

	if c.Mode == "server" {
		if c.Server.MaxSessions < 0 || c.Server.MaxSessions > 1<<20 {
			return fmt.Errorf("server.max_sessions %d out of range [0, 1048576]", c.Server.MaxSessions)
		}
		if c.Server.FecGroupMin < fecMinGroup || c.Server.FecGroupMin > fecMaxGroup {
			return fmt.Errorf("server.fec_group_min %d must be in [%d, %d]", c.Server.FecGroupMin, fecMinGroup, fecMaxGroup)
		}
		if c.Server.FecGroupMax < fecMinGroup || c.Server.FecGroupMax > fecMaxGroup {
			return fmt.Errorf("server.fec_group_max %d must be in [%d, %d]", c.Server.FecGroupMax, fecMinGroup, fecMaxGroup)
		}
		if c.Server.FecGroupMin > c.Server.FecGroupMax {
			return fmt.Errorf("server.fec_group_min %d must be <= fec_group_max %d", c.Server.FecGroupMin, c.Server.FecGroupMax)
		}
		for name, cidr := range map[string]string{"v4_cidr": c.Server.V4CIDR, "v6_cidr": c.Server.V6CIDR} {
			if _, _, err := net.ParseCIDR(cidr); err != nil {
				return fmt.Errorf("invalid server.%s %q: %v", name, cidr, err)
			}
		}
	}

	if c.Mode == "client" {
		switch c.Client.InterfaceManager {
		case "self", "netifd":
		default:
			return fmt.Errorf(
				"invalid client.interface_manager %q (want self or netifd)",
				c.Client.InterfaceManager,
			)
		}
		if c.Client.InterfaceManager == "netifd" &&
			(c.Client.Fwmark != 0 || len(c.Client.ExtraRoutes) != 0 || len(c.Client.SourceRules) != 0) {
			return fmt.Errorf(
				"client.interface_manager=netifd requires fwmark=0 and no extra_routes/source_rules; netifd must own OpenWrt routing",
			)
		}
		if c.Client.InterfaceManager == "netifd" && (c.Up != "" || c.Down != "") {
			return fmt.Errorf(
				"client.interface_manager=netifd does not allow top-level up/down hooks; netifd owns OpenWrt interface lifecycle",
			)
		}
		if c.Client.Conns < 1 {
			return fmt.Errorf("client.conns must be >= 1")
		}
		if c.Client.FecGroup < fecMinGroup || c.Client.FecGroup > fecMaxGroup {
			return fmt.Errorf("client.fec_group must be in [%d, %d]", fecMinGroup, fecMaxGroup)
		}
		if err := c.Client.ECMP.Validate(c.Client.Conns); err != nil {
			return err
		}
		if c.Client.Fwmark < 0 {
			return fmt.Errorf("client.fwmark must be >= 0")
		}
		// 优先级是 uint32；0 是"交给内核分配"的保留值，所以区间是 [0, 2^32)
		// ip rule 的 priority 是 uint32。负值不是合法的 uint32；上界不用
		// 裸 0xffffffff 常量（32 位平台上 int 只有 32 位，常量直接溢出），
		// 改用往返比较兜住两个方向。
		if c.Client.FwmarkPriority < 0 || int(uint32(c.Client.FwmarkPriority)) != c.Client.FwmarkPriority {
			return fmt.Errorf("client.fwmark_priority %d must be a uint32 in [0, 4294967295]", c.Client.FwmarkPriority)
		}
		if err := validateExtraRoutes(c.Client.ExtraRoutes); err != nil {
			return err
		}
		if err := validateSourceRules(c.Client.SourceRules); err != nil {
			return err
		}
		if c.Client.CertSHA256 != "" {
			cleaned := strings.ToLower(strings.ReplaceAll(c.Client.CertSHA256, ":", ""))
			if len(cleaned) != 64 {
				return fmt.Errorf("client.cert_sha256 must be 64 hex chars (sha256)")
			}
		}
		// insecure=true 跳过系统 CA 校验；若无 cert_sha256 指纹锁定，对端证书
		// 完全不受验证，任何能劫持连接的中间人都能伪装服务端。强制要求两者
		// 二选一：要么走系统 CA（insecure=false），要么显式锁定证书指纹。
		if c.Client.Insecure && c.Client.CertSHA256 == "" {
			return fmt.Errorf("client.insecure=true requires client.cert_sha256 (disable insecure or pin the server certificate fingerprint)")
		}
	}
	// 调度/FEC 策略字段是全局的（client 上行 / server 下行都用），对所有 mode 校验。
	if !ValidRoutingAlgo(c.RoutingAlgo) {
		return fmt.Errorf(
			"invalid routing_algo %q (want auto, latency_strict, latency_sticky, min_rtt_strict, min_rtt_adaptive or roundtrip_strict)",
			c.RoutingAlgo,
		)
	}
	if !ValidSchedEnvelope(c.SchedEnvelope) {
		return fmt.Errorf("invalid sched_envelope %q (want rtt or fwd)", c.SchedEnvelope)
	}
	if c.SchedEnvelopeMs < schedEnvelopeMinMs || c.SchedEnvelopeMs > schedEnvelopeMaxMs {
		return fmt.Errorf("sched_envelope_ms must be in [%d, %d]", schedEnvelopeMinMs, schedEnvelopeMaxMs)
	}
	if c.SchedHealthPenaltyUs == nil || *c.SchedHealthPenaltyUs < 0 || *c.SchedHealthPenaltyUs > schedHealthPenaltyMaxConfigUS {
		return fmt.Errorf("sched_health_penalty_us must be in [0, %d]", schedHealthPenaltyMaxConfigUS)
	}
	if !ValidFecStrategy(c.FecStrategy) {
		return fmt.Errorf("invalid fec_strategy %q (want auto or near)", c.FecStrategy)
	}
	if c.FecNearWindowMs < fecNearWindowMinMs || c.FecNearWindowMs > fecNearWindowMaxMs {
		return fmt.Errorf("fec_near_window_ms must be in [%d, %d]", fecNearWindowMinMs, fecNearWindowMaxMs)
	}
	return nil
}

func validateHookPath(name, value string) error {
	if value == "" {
		return nil
	}
	if strings.IndexByte(value, 0) >= 0 || strings.ContainsAny(value, "\r\n") {
		return fmt.Errorf("%s hook path contains control characters", name)
	}
	// filepath.IsAbs follows the host OS, but config files are intentionally
	// portable. Accept POSIX absolute paths, Windows drive-rooted paths and UNC
	// paths regardless of which OS performs validation.
	isWindowsAbs := len(value) >= 3 &&
		((value[0] >= 'A' && value[0] <= 'Z') || (value[0] >= 'a' && value[0] <= 'z')) &&
		value[1] == ':' && (value[2] == '\\' || value[2] == '/')
	isUNC := strings.HasPrefix(value, "\\\\") || strings.HasPrefix(value, "//")
	if !filepath.IsAbs(value) && !strings.HasPrefix(value, "/") && !isWindowsAbs && !isUNC {
		return fmt.Errorf("%s hook must be an absolute executable path", name)
	}
	return nil
}

func webAddrIsPublic(addr string) bool {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return true
	}
	host = strings.Trim(host, "[]")
	if host == "" {
		return true
	}
	ip := net.ParseIP(host)
	return ip == nil || !ip.IsLoopback()
}

// saveConfigMu 串行化配置写回。Web 面板与 MCP 是两个并发入口，若各自向同一个
// 固定临时文件写数据再 rename，交错写出会发布损坏的 JSON。
var saveConfigMu sync.Mutex

// SaveConfigFile 把配置以缩进 JSON 写回来源文件（面板"保存配置"用）。
// 写入采用 临时文件 + rename 原子替换，避免半写状态损坏配置。
// SourcePath 为空（命令行标志启动）时返回错误。
func SaveConfigFile(cfg *Config) error {
	if cfg.SourcePath == "" {
		return fmt.Errorf("configuration was not loaded from a file; specify -c to enable saving")
	}
	cfg.applyDefaults()
	data, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal config: %v", err)
	}
	data = append(data, '\n')
	saveConfigMu.Lock()
	defer saveConfigMu.Unlock()
	// 临时文件名带随机后缀：残余的旧临时文件不会与新写入交错，也不会把
	// 陈旧权限带进本次发布；CreateTemp 的权限可能不同，写前强制收紧到 0600。
	tmp, err := os.CreateTemp(filepath.Dir(cfg.SourcePath), filepath.Base(cfg.SourcePath)+".*.tmp")
	if err != nil {
		return fmt.Errorf("create temp config: %v", err)
	}
	tmpPath := tmp.Name()
	if err := os.Chmod(tmpPath, 0o600); err != nil {
		tmp.Close()
		os.Remove(tmpPath)
		return fmt.Errorf("chmod temp config: %v", err)
	}
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		os.Remove(tmpPath)
		return fmt.Errorf("write temp config: %v", err)
	}
	if err := tmp.Close(); err != nil {
		os.Remove(tmpPath)
		return fmt.Errorf("close temp config: %v", err)
	}
	if err := os.Rename(tmpPath, cfg.SourcePath); err != nil {
		os.Remove(tmpPath)
		return fmt.Errorf("replace config: %v", err)
	}
	return nil
}
