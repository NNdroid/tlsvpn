package main

import (
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"os"
	"runtime"
	"runtime/debug"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

var errInvalidWebAuth = errors.New("-web-auth must be in the form user:password")

var processStart = time.Now()
var dashboardInstanceID = fmt.Sprintf("%d", processStart.UnixNano())

// ensureBasicAuthFormat 校验 -web-auth 格式 user:password
func ensureBasicAuthFormat(v string) error {
	if v == "" {
		return nil // 未配置认证是合法状态，运行时按需告警
	}
	if !strings.Contains(v, ":") {
		return errInvalidWebAuth
	}
	return nil
}

func constantTimeCredentialEqual(got, want string) bool {
	gotHash := sha256.Sum256([]byte(got))
	wantHash := sha256.Sum256([]byte(want))
	return subtle.ConstantTimeCompare(gotHash[:], wantHash[:]) == 1
}

// appVersion 为可注入版本：`go build -ldflags "-X main.appVersion=<ver>"`
// 由 scripts/build.sh 从 git tag 写入；默认值保证 go test / 直接构建可用。
var appVersion = "1.1.0"

// ======================= Web UI 与 监控 API =======================

type WebStats struct {
	InstanceID       string                 `json:"instance_id"`
	SampleTimeMs     int64                  `json:"sample_time_ms"`
	AccountingScope  string                 `json:"accounting_scope"`
	RetainedSessions int                    `json:"retained_sessions"`
	Mode             string                 `json:"mode"`
	Version          string                 `json:"version"`
	UptimeSec        uint64                 `json:"uptime_sec"`
	ActiveClients    int                    `json:"active_clients"`
	Clients          map[string]interface{} `json:"clients,omitempty"`
	GlobalTxBytes    uint64                 `json:"global_tx_bytes"`
	GlobalRxBytes    uint64                 `json:"global_rx_bytes"`
	// 扩展观测
	LogLevel  string `json:"log_level"`
	Dropped   uint64 `json:"dropped_frames"`
	TapErrors uint64 `json:"tap_write_errors"`
	// 丢帧原因分解与防护路径计数：总量在 dropped_frames，这里给出为什么丢，
	// 以及伪装站点到底挡了多少扫描流量
	DropBreakdown dropBreakdownJSON `json:"drop_breakdown"`
	Protect       *protectStatsJSON `json:"protect,omitempty"`
	// 混淆填充的线路开销（off 模式没有已填充记录时不下发）
	Pad      *padStatsJSON   `json:"pad,omitempty"`
	Sessions *sessionsJSON   `json:"sessions,omitempty"`
	Cert     *certInfoJSON   `json:"cert,omitempty"`
	Hooks    *hookStatusJSON `json:"hooks,omitempty"`
	// 内核态观测：策略路由的实际内容、TAP 链路层统计、进程 CPU 占用
	// （非 Linux 或缺少条件时缺位，面板不渲染对应卡片）
	Routes  *routeStateJSON `json:"routes,omitempty"`
	TapLink *tapLinkJSON    `json:"tap_link,omitempty"`
	CPU     *cpuJSON        `json:"cpu,omitempty"`
	// 全局包计数与客户端重连次数：此前只出现在 /metrics，面板拿不到
	GlobalTxPackets   uint64               `json:"global_tx_packets"`
	GlobalRxPackets   uint64               `json:"global_rx_packets"`
	ReconnectAttempts uint64               `json:"reconnect_attempts"`
	LiveConns         int                  `json:"live_conns"`
	Fec               fecStatsJSON         `json:"fec"`
	Reorder           reorderStatsJSON     `json:"reorder"`
	Mem               memStatsJSON         `json:"mem"`
	IPPool            *ipPoolJSON          `json:"ip_pool,omitempty"`
	Banned            map[string]int64     `json:"banned,omitempty"`
	MACs              []MACEntry           `json:"mac_table,omitempty"`
	Conns             []connSnapshot       `json:"conns,omitempty"`        // client 模式连接明细
	ServerConns       []serverConnSnapshot `json:"server_conns,omitempty"` // server 模式物理连接明细
	ECMP              *ECMPSnapshotJSON    `json:"ecmp,omitempty"`         // client 模式 ECMP 源端口拨号统计
	// SchedLog client 模式本端 egress 端口（txPort）的选路决策流水。服务端模式
	// 逐会话，见 server_conns[].sched_log。
	SchedLog []schedDecisionEntry `json:"sched_log,omitempty"`
	FecMode  string               `json:"fec_mode,omitempty"` // client 模式 FEC 状态
	EncAlgo  int                  `json:"enc_algo,omitempty"`
	// client 模式会话级密钥代际。服务端逐连接有 session_epoch，客户端只有一条
	// 逻辑会话，故放在顶层；连接表按列展示它，代际漂移一眼可见。
	SessionEpoch uint64 `json:"session_epoch,omitempty"`
	// Peer is the authenticated remote endpoint self-reported diagnostic metadata.
	Peer *PeerInfo `json:"peer,omitempty"`
	// 按日流量统计（上行=client→server，下行=server→client，线路字节口径）
	Traffic *trafficSnapshotJSON `json:"traffic,omitempty"`
	// 服务端模式下各客户端的按日流量历史（客户端模式缺位）
	ClientTraffic []clientTrafficJSON `json:"client_traffic,omitempty"`
	// 面板"状态"页数据源：生效配置、运行时协商、宿主系统
	Cfg       runtimeCfgJSON `json:"cfg"`
	Negotiate runtimeNegJSON `json:"negotiate"`
	System    sysInfoJSON    `json:"system"`
}

// serverConnSnapshot 服务端单条物理连接的明细快照
type serverConnSnapshot struct {
	TCP       *tcpSocketSnapshot `json:"tcp,omitempty"`
	ClientID  string             `json:"client_id"`
	ConnID    string             `json:"conn_id,omitempty"`
	Remote    string             `json:"remote"`
	RttMs     uint32             `json:"rtt_ms"`
	Scheduler schedulerConnJSON  `json:"scheduler"`
	TxBytes   uint64             `json:"tx_bytes"`
	RxBytes   uint64             `json:"rx_bytes"`
	TxPackets uint64             `json:"tx_packets"`
	RxPackets uint64             `json:"rx_packets"`
	AgeSec    uint64             `json:"age_sec"`
	// 本连接的协商结果：FEC 分组、内层加密、密钥代际
	FEC        string `json:"fec"`
	EncAlgo    int    `json:"enc_algo"`
	SessionEnc bool   `json:"session_encrypt"`
	// FecStrategy 该会话下行（服务端 egress）的 FEC parity 分发策略（auto/near），
	// 与 FEC 分组（"xor K=N"）正交，来源是该会话 Port 的运行时状态。
	FecStrategy     string `json:"fec_strategy,omitempty"`
	FecNearWindowMs int    `json:"fec_near_window_ms,omitempty"`
	// SchedLog 该会话下行端口的选路决策流水（最近至多 schedDecisionRingCap 条，
	// 仅记录原因或所选路径发生变化的决策）。面板"选路理由"数据源。
	SchedLog []schedDecisionEntry `json:"sched_log,omitempty"`
	Epoch    uint64               `json:"session_epoch"`
	// TCP Brutal：本连接实际生效的整形速率与生效结果
	BrutalApplied bool   `json:"brutal_applied"`
	BrutalErr     string `json:"brutal_error,omitempty"`
	BrutalSrvTx   uint64 `json:"brutal_srv_tx_mbps"` // 服务端下发方向整形速率
	BrutalCliTx   uint64 `json:"brutal_cli_tx_mbps"` // 客户端上行方向整形速率
	// 本连接 TLS 握手观测摘要（来自该客户端的 ClientHello）
	SNI        string `json:"sni,omitempty"`
	TLSVersion string `json:"tls_version,omitempty"`
	TLSCipher  string `json:"tls_cipher,omitempty"`
	TLSALPN    string `json:"tls_alpn,omitempty"`
	// CertSHA256 是服务端本机证书的 SHA-256 指纹（hex），客户端应以此锁定 -cert-sha256。
	CertSHA256 string `json:"cert_sha256,omitempty"`
	// Stalled 表示调度器已判定该连接不健康（读写失败/连续 RTT 采样失败），
	// 不再向其分配数据；面板据此提示用户该路径已失效。
	Stalled bool `json:"stalled"`
}

type fecStatsJSON struct {
	CounterDomain    string `json:"counter_domain,omitempty"`
	ParityAttempts   uint64 `json:"parity_attempts"`
	DataTx           uint64 `json:"data_tx"`
	ControlTx        uint64 `json:"control_tx"`
	DataWireBytes    uint64 `json:"data_wire_bytes"`
	ParityWireBytes  uint64 `json:"parity_wire_bytes"`
	EnabledSessions  int    `json:"enabled_sessions"`
	TXActiveSessions int    `json:"tx_active_sessions"`
	RXBypassSessions int    `json:"rx_bypass_sessions"`
	Group            int    `json:"group,omitempty"`

	Enabled   bool   `json:"enabled"`
	ParityTx  uint64 `json:"parity_tx"`
	Recovered uint64 `json:"recovered"`
	Lost      uint64 `json:"lost"`
}

type reorderStatsJSON struct {
	GapEvents      uint64 `json:"gap_events"`
	TimeoutFlushes uint64 `json:"timeout_flushes"`
	SkippedFrames  uint64 `json:"skipped_frames"`
	DroppedFrames  uint64 `json:"dropped_frames"` // deliver queue 满时丢帧（慢 TAP 兜底）
}

func addReorderStats(dst *reorderStatsJSON, src ReorderBufferStats) {
	dst.GapEvents += src.GapEvents
	dst.TimeoutFlushes += src.TimeoutFlushes
	dst.SkippedFrames += src.SkippedFrames
	dst.DroppedFrames += src.DroppedFrames
}

type memStatsJSON struct {
	HeapAllocMB  float64 `json:"heap_alloc_mb"`
	SysMB        float64 `json:"sys_mb"`
	NumGoroutine int     `json:"num_goroutine"`
}

type ipPoolJSON struct {
	V4Used  int `json:"v4_used"`
	V4Total int `json:"v4_total"`
	V6Used  int `json:"v6_used"`
}

// dropBreakdownJSON 丢帧按原因分解。总量在 dropped_frames 里，这里给出为什么丢：
// 限速口溢出是拥塞，伪造源 MAC 是攻击，两者要分得开才好决策。
type dropBreakdownJSON struct {
	Backpressure uint64 `json:"backpressure"`
	SpoofedSrc   uint64 `json:"spoofed_src"`
	Broadcast    uint64 `json:"broadcast"`
	Reorder      uint64 `json:"reorder"`
}

// pskFailJSON 单个远端地址的 PSK 猜测失败记录。窗口计数，不含握手报文。
type pskFailJSON struct {
	Remote    string `json:"remote"`
	Count     int    `json:"count"`
	WindowSec uint64 `json:"window_sec"`
}

// protectStatsJSON 防护路径的计数。这些拒绝过去只进日志，面板看不到就无法
// 量化"伪装站点到底挡住了多少扫描"。
type protectStatsJSON struct {
	ConnsRejected    uint64        `json:"conns_rejected"`
	TLSHandshakeFail uint64        `json:"tls_handshake_fail"`
	FallbackHTTP     uint64        `json:"fallback_http"`
	Tarpit           uint64        `json:"tarpit"`
	FECGroupRejected uint64        `json:"fec_group_rejected"`
	PSKFail          []pskFailJSON `json:"psk_fail,omitempty"`
}

// Padding counters cover successful non-heartbeat application records during
// the current padding-policy epoch. Wire includes headers and inner AEAD tags;
// off mode still counts wire bytes and correctly reports zero padding overhead.
type padStatsJSON struct {
	Epoch       uint64  `json:"epoch"`
	Mode        string  `json:"mode"`
	WireBytes   uint64  `json:"wire_bytes"`
	PadBytes    uint64  `json:"pad_bytes"`
	OverheadPct float64 `json:"overhead_pct"`
}

// certInfoJSON 服务端证书有效期快照。过期前就能在面板上提前看到，
// 而不是等客户端全部握手失败才回来看日志。days_left 为负即已过期。
type certInfoJSON struct {
	NotAfter   string `json:"not_after,omitempty"`
	DaysLeft   int64  `json:"days_left"`
	SelfSigned bool   `json:"self_signed"`
}

// hookStatusJSON up/down 钩子的配置路径与最近一次执行结果。
type hookStatusJSON struct {
	Configured bool   `json:"configured"`
	UpPath     string `json:"up_path,omitempty"`
	DownPath   string `json:"down_path,omitempty"`
	UpRan      bool   `json:"up_ran"`
	UpOK       bool   `json:"up_ok"`
	UpMs       int64  `json:"up_ms"`
	UpAt       string `json:"up_at,omitempty"`
	UpOut      string `json:"up_out,omitempty"`
	UpErr      string `json:"up_error,omitempty"`
	DownRan    bool   `json:"down_ran"`
	DownOK     bool   `json:"down_ok"`
	DownMs     int64  `json:"down_ms"`
	DownAt     string `json:"down_at,omitempty"`
	DownOut    string `json:"down_out,omitempty"`
	DownErr    string `json:"down_error,omitempty"`
}

// sessionsJSON 会话水位：当前活跃数与配置上限。
type sessionsJSON struct {
	Active int `json:"active"`
	Max    int `json:"max"`
}

// routeStateJSON 内核里**实际生效**的策略路由内容（netlink 实时读取）。
// 与配置值分开显示：手工改动、其他进程或 hook 脚本都可能让它漂移。
type routeStateJSON struct {
	Rules  []string `json:"rules,omitempty"`
	Routes []string `json:"routes,omitempty"`
	AgeSec int64    `json:"age_sec"`
	Err    string   `json:"error,omitempty"`
}

// tapLinkJSON TAP 设备在链路层的统计。与隧道层计数不是同一个口径：
// 这里记的是内核接口的收发与错误/丢弃，TAP 写失败之前内核先记一笔。
type tapLinkJSON struct {
	Up      bool   `json:"up"`
	MTU     int    `json:"mtu"`
	RxBytes uint64 `json:"rx_bytes"`
	TxBytes uint64 `json:"tx_bytes"`
	RxPkts  uint64 `json:"rx_pkts"`
	TxPkts  uint64 `json:"tx_pkts"`
	RxErrs  uint64 `json:"rx_errs"`
	TxErrs  uint64 `json:"tx_errs"`
	RxDrops uint64 `json:"rx_drops"`
	TxDrops uint64 `json:"tx_drops"`
}

// cpuJSON 本进程的 CPU 占用（相邻两次采样差值，单位：单核百分比）
type cpuJSON struct {
	Percent float64 `json:"percent"`
}

// sysInfoJSON 宿主平台与进程信息：面板用来区分"本机运行"与"经隧道访问"，
// 也用来判断 TCP Brutal 这类内核调优在架构上是否有意义（客户端跑 Windows、
// 服务端跑 Linux 时只有服务端真正做了 shaping）。
type sysInfoJSON struct {
	OS        string   `json:"os"`
	Arch      string   `json:"arch"`
	GoVersion string   `json:"go_version"`
	NumCPU    int      `json:"num_cpu"`
	Host      string   `json:"host,omitempty"`
	CfgPath   string   `json:"cfg_path,omitempty"`
	RestartNR []string `json:"needs_restart,omitempty"`
	// 尽力而为的系统指标：Linux 缺文件或非 Linux 时缺位，面板不渲染对应行
	Load      *loadJSON `json:"load,omitempty"`
	Mem       *memJSON  `json:"mem,omitempty"`
	FdOpen    int       `json:"fd_open,omitempty"`
	NumGC     uint32    `json:"num_gc,omitempty"`
	GCPauseMs float64   `json:"gc_pause_ms,omitempty"`
}

// brutalInfoJSON 服务端 TCP Brutal 的协商与生效结果。
// 配置值与内核实际状态分开设：内核没装 brutal 模块时 apply 必然失败，
// 把两者混在一起就无法区分"没配置"和"配置了但没生效"。
type brutalInfoJSON struct {
	Enabled       bool     `json:"enabled"`
	UpMbps        uint64   `json:"up_mbps"`
	DownMbps      uint64   `json:"down_mbps"`
	Supported     bool     `json:"kernel_supported"`
	KernelCurrent string   `json:"kernel_current,omitempty"`
	KernelAvail   []string `json:"kernel_available,omitempty"`
	AppliedConns  int      `json:"applied_conns"`
	TotalConns    int      `json:"total_conns"`
	MinUpMbps     uint64   `json:"min_up_mbps,omitempty"`
	MaxUpMbps     uint64   `json:"max_up_mbps,omitempty"`
	MinDownMbps   uint64   `json:"min_down_mbps,omitempty"`
	MaxDownMbps   uint64   `json:"max_down_mbps,omitempty"`
	Errors        []string `json:"errors,omitempty"`
}

// runtimeCfgJSON 生效配置的扁平快照（已脱敏）。不直接下发完整 Config：
// 面板需要的是"哪些开关现在是开/关"，而不是让浏览器缓存一份可保存的配置。
type runtimeCfgJSON struct {
	Mode             string       `json:"mode"`
	Encrypt          bool         `json:"encrypt"`
	EncAlgo          string       `json:"enc_algo"`
	MinEnc           string       `json:"min_enc"`
	PadMode          string       `json:"pad_mode"`
	Brutal           bool         `json:"brutal"`
	BrutalUp         uint64       `json:"brutal_up"`
	BrutalDown       uint64       `json:"brutal_down"`
	PriorityControl  *int         `json:"priority_control,omitempty"` // 数据面控制帧写优先级（nil=未配置）
	PriorityData     *int         `json:"priority_data,omitempty"`    // 数据面数据帧写优先级（nil=未配置）
	Socks5           bool         `json:"socks5"`
	FEC              bool         `json:"fec"`
	FecGroup         int          `json:"fec_group"`
	FecGroupMin      int          `json:"fec_group_min,omitempty"` // 服务端：接受的对端 FEC 分组 K 下限
	FecGroupMax      int          `json:"fec_group_max,omitempty"` // 服务端：接受的对端 FEC 分组 K 上限
	LogLevel         string       `json:"log_level"`
	Conns            int          `json:"conns"`
	Tap              string       `json:"tap"`
	Mac              string       `json:"mac"`
	Addr             string       `json:"addr"`
	WebAddr          string       `json:"web_addr"`
	WebAuth          bool         `json:"web_auth"`
	WebBind          string       `json:"web_bind"`
	WebHTTPS         bool         `json:"web_https"`
	EncryptPSK       bool         `json:"encrypt_psk"`
	SessionEnc       bool         `json:"session_encrypt"`
	MaxSess          int          `json:"max_sessions"`
	V4CIDR           string       `json:"v4_cidr,omitempty"`
	V6CIDR           string       `json:"v6_cidr,omitempty"`
	GwV4             string       `json:"gw_v4,omitempty"`
	GwV6             string       `json:"gw_v6,omitempty"`
	Fwmark           int          `json:"fwmark,omitempty"`          // 客户端：策略路由标记
	FwmarkPriority   int          `json:"fwmark_priority,omitempty"` // 0 = 交给内核分配
	FwmarkTable      int          `json:"fwmark_table,omitempty"`    // 与 fwmark 同号
	ExtraRoutes      []string     `json:"extra_routes,omitempty"`    // 额外路由（iproute2 语法）
	SourceRules      []SourceRule `json:"source_rules,omitempty"`    // 按源地址前缀的规则
	Insecure         bool         `json:"insecure,omitempty"`
	CertSHA256       string       `json:"cert_sha256,omitempty"`
	SNI              string       `json:"sni,omitempty"`
	ReqV4            string       `json:"req_v4,omitempty"`
	ReqV6            string       `json:"req_v6,omitempty"`
	InterfaceManager string       `json:"interface_manager,omitempty"`
	RoutingAlgo      string       `json:"routing_algo,omitempty"`       // 本端 egress 多路径选路算法（auto/...）
	SchedEnvelope    string       `json:"sched_envelope,omitempty"`     // 候选资格门维度（rtt/fwd）
	SchedEnvelopeMs  int          `json:"sched_envelope_ms,omitempty"`  // fwd 门去程准入窗口（ms）
	FecStrategy      string       `json:"fec_strategy,omitempty"`       // 本端 egress parity 分发策略（auto/near）
	FecNearWindowMs  int          `json:"fec_near_window_ms,omitempty"` // near 窗口（ms）
	// ProbeMinHalfRTTUs / SchedHealthPenaltyUs 与 Config 同形（*int+omitempty）：
	// 0 是合法值（前者禁用锚定、后者禁用健康罚时），omitempty 让显式 0 显示为
	// 0 而不是整行消失——用户配了 0 就要能在生效配置快照里核实它生效了。
	ProbeMinHalfRTTUs    *int   `json:"probe_min_half_rtt_us,omitempty"`
	SchedHealthPenaltyUs *int   `json:"sched_health_penalty_us,omitempty"`
	TrafficDays          int    `json:"traffic_days,omitempty"`
	TrafficFile          string `json:"traffic_file,omitempty"`
	HooksUp              string `json:"hooks_up,omitempty"`
	HooksDown            string `json:"hooks_down,omitempty"`
}

// runtimeNegJSON 运行时协商结果快照。客户端模式是端到端会话的实际参数，
// 服务端模式是本机作为接收端的配置意图（真实结果逐连接看 server_conns）。
type runtimeNegJSON struct {
	ProtocolVersion int               `json:"protocol_version"`
	FEC             bool              `json:"fec"`
	FecGroup        int               `json:"fec_group"`
	EncAlgo         int               `json:"enc_algo"`
	PadMode         string            `json:"pad_mode"`
	MinEnc          string            `json:"min_enc,omitempty"`
	SessionToken    bool              `json:"session_token"`
	SessionEpoch    uint64            `json:"session_epoch"`
	TxRateMbps      uint64            `json:"tx_rate_mbps"`
	RxRateMbps      uint64            `json:"rx_rate_mbps"`
	TLS             *TLSHandshakeInfo `json:"tls,omitempty"`
	Brutal          brutalInfoJSON    `json:"brutal"`
	// 策略路由生效状态。fwmark>0 但这里为 false 就意味着规则没装进内核，
	// 隧道在线而本机不通，只能靠面板看到。用 *bool 而非 bool+omitempty：
	// bool 的 omitempty 会把 false 整个字段省掉，前端"未生效"三分支
	// （true/false/缺省=未配置）永远收不到 false，失败被当成未配置静默跳过。
	PolicyRouting    *bool  `json:"policy_routing,omitempty"`
	PolicyRoutingErr string `json:"policy_routing_error,omitempty"`
}

// csrfGuard 管理动作的跨站防护：要求请求携带自定义头 X-Requested-With。
// Basic Auth 凭据会被浏览器自动附带，恶意网页可诱导管理员浏览器跨站 POST；
// 自定义头无法通过跨站 <form> 携带，且其存在不会触发 CORS 预检放行
// （响应侧不设 Access-Control-Allow-Origin，跨站脚本同样读不到结果）。
// basicAuthWrapper 为测试/脚本构造的简单 Basic Auth 门；生产管理面走
// WebManager.auth 的 cookie 会话中间件。expected 为空时放行。
func basicAuthWrapper(expected string, next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if expected == "" {
			next(w, r)
			return
		}
		user, pass, ok := r.BasicAuth()
		if !ok || !constantTimeCredentialEqual(user+":"+pass, expected) {
			w.Header().Set("WWW-Authenticate", `Basic realm="tlsvpn dashboard"`)
			http.Error(w, "Unauthorized", 401)
			return
		}
		next(w, r)
	}
}

func csrfGuard(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Requested-With") != "tlsvpn" {
			http.Error(w, "Missing X-Requested-With header (CSRF protection)", 403)
			return
		}
		next(w, r)
	}
}

func startWebServer(addr string, srv *Server, cli *Client, webAuth, webCert, webKey string, cfg *Config) {
	mgr := NewWebManager(srv, cli, cfg, nil)
	mgr.diagnostics = &diagnosticHistory{}
	// 公网 VPN listener 的 TLS 后分派按需暴露 MCP（deploy=public|both）。
	if srv != nil {
		srv.SetPublicMCP(mgr)
	}
	mux := http.NewServeMux()
	mgr.mux = mux
	auth := mgr.auth // 认证串可热更：经 mgr 读取当前配置

	// 趋势 RTT 采样与每客户端流量差分都依赖 mode 侧回调，在这里挂上
	if srv != nil {
		srv.installTrafficAccounting(dailyTraffic)
	} else if cli != nil {
		dailyTraffic.SetRTTSampler(cli.avgRTT)
	}

	// 仪表盘静态资源（与 API 一致地受认证保护）；no-store 语义见 webuiHandler
	mux.Handle("/", auth(webuiHandler().ServeHTTP))

	// WebUI 单一 SSE 数据通道；兼容 JSON API 仍保留给脚本/测试。
	mux.HandleFunc("/api/stream", auth(func(w http.ResponseWriter, r *http.Request) {
		handleDashboardStream(w, r, srv, cli, mgr.diagnostics)
	}))
	mux.HandleFunc("/api/diagnostics", auth(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(mgr.diagnostics.snapshot(r.URL.Query().Get("range")))
	}))

	// 状态统计 API
	mux.HandleFunc("/api/stats", auth(func(w http.ResponseWriter, r *http.Request) {
		startWebStatsHandler(w, r, srv, cli)
	}))

	// 当前生效配置（面板"设置"页）
	mux.HandleFunc("/api/config", auth(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		// 回显接口禁缓存：保存（save/save_apply）后面板立即重新 GET 回显归一化
		// 结果，中间层/浏览器若返回缓存旧值，编辑器会对齐到保存前的状态。
		w.Header().Set("Cache-Control", "no-store")
		redacted := *mgr.Config()
		redacted.PSK = ""
		redacted.Web.Auth = ""
		redacted.Socks5 = ""
		// MCP credential 是 sha256 验证器（防重放），但拿到验证器即可对弱口令
		// 离线字典爆破；与其他秘密同等待遇，GET 一律脱敏。脱敏前派生
		// credential_set 布尔量：面板此前拿不到任何"已配置"信号，保存成功后
		// 状态也一直显示"尚未配置"（用户感知为保存不上）。
		redacted.Web.MCP.CredentialSet = redacted.Web.MCP.Credential != ""
		redacted.Web.MCP.Credential = ""
		data, _ := json.MarshalIndent(&redacted, "", "  ")
		w.Write(data)
	}))

	// 日志尾随（环形缓冲）
	mux.HandleFunc("/api/logs", auth(func(w http.ResponseWriter, r *http.Request) {
		after := uint64(0)
		fmt.Sscanf(r.URL.Query().Get("after"), "%d", &after)
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(logRing.snapshot(after))
	}))

	// MCP 访问日志（独立环形缓冲；SSE 通道走 mcp_logs frame，这里供脚本/测试）
	mux.HandleFunc("/api/mcp-logs", auth(func(w http.ResponseWriter, r *http.Request) {
		after := uint64(0)
		fmt.Sscanf(r.URL.Query().Get("after"), "%d", &after)
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(mcpAccess.snapshot(after))
	}))

	// 事件流：SSE 长连接，?stream=0 时为一次性增量 JSON 快照（见 handleEvents）
	mux.HandleFunc("/api/events", auth(handleEvents))

	// 吞吐/RTT 趋势：range=2m 取 1 秒粒度的最近 2 分钟，1h|24h 取分钟粒度长周期。
	// 三者共用 trendSnapshotJSON，前端只按 t/up/down/rtt 读取。
	mux.HandleFunc("/api/trend", auth(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Query().Get("range") {
		case "2m":
			json.NewEncoder(w).Encode(dailyTraffic.RecentSnapshot())
		case "24h":
			json.NewEncoder(w).Encode(dailyTraffic.TrendSnapshot(1440))
		default:
			json.NewEncoder(w).Encode(dailyTraffic.TrendSnapshot(60))
		}
	}))

	// Prometheus 文本格式指标
	mux.HandleFunc("/metrics", auth(handleMetrics(srv, cli)))

	// 控制 API（管理动作统一走 CSRF 头防护）
	mux.HandleFunc("/api/control", auth(csrfGuard(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "POST" {
			http.Error(w, "Method not allowed", 405)
			return
		}
		var req struct {
			Action     string          `json:"action"`
			ClientID   string          `json:"client_id"`
			Level      string          `json:"level"`
			TTLMinutes int             `json:"ttl_minutes"`
			Config     json.RawMessage `json:"config"`
		}
		r.Body = http.MaxBytesReader(w, r.Body, 64<<10)
		dec := json.NewDecoder(r.Body)
		dec.DisallowUnknownFields()
		if err := dec.Decode(&req); err != nil {
			http.Error(w, err.Error(), 400)
			return
		}
		if err := dec.Decode(&struct{}{}); err != io.EOF {
			http.Error(w, "request body must contain exactly one JSON value", 400)
			return
		}

		switch {
		case srv != nil && req.Action == "kick":
			srv.mu.RLock()
			session, exists := srv.activeClients[req.ClientID]
			srv.mu.RUnlock()
			if exists {
				srv.kickSession(session)
				session.sessionMu.Lock()
				n := len(session.conns)
				session.sessionMu.Unlock()
				log.Infof("[WebUI] Force kicked client: %s (%d conns)", req.ClientID, n)
			}
			writeOK(w)

		case srv != nil && req.Action == "ban":
			if err := validateBanTTLMinutes(req.TTLMinutes); err != nil {
				http.Error(w, err.Error(), 400)
				return
			}
			ttl := time.Duration(req.TTLMinutes) * time.Minute
			if srv.Ban(req.ClientID, ttl) {
				log.Infof("[WebUI] Banned client %s (ttl=%s)", req.ClientID, ttl)
			}
			writeOK(w)

		case srv != nil && req.Action == "unban":
			srv.Unban(req.ClientID)
			log.Infof("[WebUI] Unbanned client %s", req.ClientID)
			writeOK(w)

		case srv != nil && req.Action == "kickall":
			srv.mu.RLock()
			sessions := make([]*ClientSession, 0, len(srv.activeClients))
			for _, s2 := range srv.activeClients {
				sessions = append(sessions, s2)
			}
			srv.mu.RUnlock()
			for _, s2 := range sessions {
				srv.kickSession(s2)
			}
			log.Infof("[WebUI] Kicked all clients (%d)", len(sessions))
			writeOK(w)

		case req.Action == "loglevel":
			if err := setRuntimeLogLevel(req.Level); err != nil {
				http.Error(w, err.Error(), 400)
				return
			}
			log.Infof("[WebUI] Log level set to %s", currentLogLevelName())
			evBus.emit("loglevel", "info", "", currentLogLevelName())
			writeOK(w)

		case cli != nil && req.Action == "reconnect":
			cli.ForceReconnect()
			log.Infof("[WebUI] Forced reconnect triggered")
			evBus.emit("reconnect", "warn", "", "all tunnels torn down and re-dialed")
			writeOK(w)

		case req.Action == "gc":
			debug.FreeOSMemory()
			log.Infof("[WebUI] Manual GC triggered")
			evBus.emit("gc", "info", "", "manual memory reclaim")
			writeOK(w)

		case req.Action == "save" || req.Action == "save_apply":
			apply := req.Action == "save_apply"
			newCfg, needsRestart, err := mergeAndValidateConfig(mgr.Config(), req.Config, srv, cli)
			if err != nil {
				http.Error(w, err.Error(), 400)
				return
			}
			// 1) 原子写回 JSON 文件（-c 启动时才有来源路径）
			if err := SaveConfigFile(newCfg); err != nil {
				http.Error(w, err.Error(), 400)
				return
			}
			// 2) 运行态配置对象与磁盘保持一致：save 即更新 mgr 持有的配置（GET /api/config
			// 立即反映刚保存的值），否则用户连续两次保存时，第二次提交的内容
			// 来自第一次保存前的旧运行态，第一次改的字段会被静默回滚——
			// 表现就是"保存了但没生效"。
			//
			// 数据面（日志级别 / Server / Client ApplyConfig）仍只在
			// save_apply 时热应用：仅保存不得重启隧道或断开现有连接。
			// dailyTraffic 只影响流量统计的保留天数与文件路径，不碰隧道，
			// 因此随保存一起生效，保证运行态与磁盘一致。
			mgr.SetConfig(newCfg)
			dailyTraffic.OnConfig(newCfg)
			// 保存目标态同步：无论是否热应用，数据面"期望配置"都更新为刚保存的
			// 值，使状态卡（/api/stats 的 cfg）与 PendingRestart 立即反映"已保存
			// 但未生效"的字段。ApplyConfig 内部也会 Store，这里覆盖仅保存路径。
			if srv != nil {
				srv.setSavedCfg(newCfg)
			}
			if cli != nil {
				cli.setSavedCfg(newCfg)
			}
			if apply {
				setRuntimeLogLevel(newCfg.LogLevel)
				if srv != nil {
					srv.ApplyConfig(newCfg)
				}
				if cli != nil {
					cli.ApplyConfig(newCfg)
				}
			}
			log.Infof("[WebUI] Config %s (needs_restart: %v)", req.Action, needsRestart)
			evBus.emit("config", "info", "", fmt.Sprintf("%s (needs_restart: %v)", req.Action, needsRestart))
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(map[string]interface{}{"status": "ok", "needs_restart": needsRestart})

		default:
			http.Error(w, "Unknown action", 400)
		}
	})))

	log.Infof("🚀 Web Dashboard manager started (bind=%s, tls=%v)", mgr.Config().Web.Bind, webCert != "")
	goSafe(mgr.Run)
}

// mergeAndValidateConfig 解析面板提交的新配置，校验并计算需重启字段。
// 需重启字段只比较「启动时配置」与提交值，与是否热应用无关：即使仅保存
// （不热应用），调用方也必须知道哪些字段要重启才能生效。热应用与否由调用方
// 在返回后按自己的 apply 标记决定，本函数不据此改变行为。
func mergeAndValidateConfig(old *Config, posted json.RawMessage, srv *Server, cli *Client) (*Config, []string, error) {
	dec := json.NewDecoder(strings.NewReader(string(posted)))
	dec.DisallowUnknownFields()
	newCfg := &Config{}
	if err := dec.Decode(newCfg); err != nil {
		return nil, nil, fmt.Errorf("invalid config: %v", err)
	}
	if err := dec.Decode(&struct{}{}); err != io.EOF {
		return nil, nil, fmt.Errorf("invalid config: expected exactly one JSON value")
	}
	// 面板提交的内容不允许自行改写来源路径与 mode 切换（mode 切换等于换进程形态）。
	// mode 只固定 SourcePath 不固定会把错误角色持久化进配置文件——下次重启
	// 服务端/客户端身份静默互换。运行中配置恒有 mode；old.Mode 为空（单元测试
	// 构造的裸配置）时不固定，交由 Validate 按提交值校验。
	var brutalPresence struct {
		BrutalUp   *uint64 `json:"brutal_up"`
		BrutalDown *uint64 `json:"brutal_down"`
	}
	if err := json.Unmarshal(posted, &brutalPresence); err != nil {
		return nil, nil, fmt.Errorf("invalid config: %v", err)
	}
	newCfg.brutalUpSet = brutalPresence.BrutalUp != nil
	newCfg.brutalDownSet = brutalPresence.BrutalDown != nil

	newCfg.SourcePath = old.SourcePath
	if old.Mode != "" {
		newCfg.Mode = old.Mode
	}
	// GET /api/config 对凭据做了脱敏；面板回传空值表示“保留现有 secret”，
	// 而不是把运行中的认证信息清空。
	if newCfg.PSK == "" {
		newCfg.PSK = old.PSK
	}
	if newCfg.Web.Auth == "" {
		newCfg.Web.Auth = old.Web.Auth
	}
	if newCfg.Socks5 == "" {
		newCfg.Socks5 = old.Socks5
	}
	// web.mcp.credential 与 PSK 同理：GET 已脱敏，面板回传空值表示保留现有
	// 验证器——但仅当认证模式未变。切换模式（如 basic→api_key）必须显式提供
	// 新凭据，避免把旧验证器静默套到新用户名/头上。
	if newCfg.Web.MCP.Credential == "" &&
		normalizeMCPAuthMode(newCfg.Web.MCP.AuthMode) == normalizeMCPAuthMode(old.Web.MCP.AuthMode) {
		newCfg.Web.MCP.Credential = old.Web.MCP.Credential
	}
	// credential_set 是 GET 回显的派生量，绝不接受面板回传/落盘——否则保存
	// 的 JSON 里会固化一个可能与真实凭据脱节的陈旧标志。
	newCfg.Web.MCP.CredentialSet = false
	newCfg.applyDefaults()
	if err := newCfg.Validate(); err != nil {
		return nil, nil, err
	}
	// needs_restart 只比较「启动时配置」与提交的目标配置，与 apply 无关：
	// 即使仅保存（不热应用），用户也必须知道哪些字段要重启才能生效，
	// 否则面板提示"已保存"却无任何"需重启生效"提示，改动可能永不生效
	// （数据面仍跑旧配置）。save 与 save_apply 都返回完整差异。
	var needsRestart []string
	if srv != nil {
		needsRestart = append(needsRestart, srv.NeedsRestart(newCfg)...)
	}
	if cli != nil {
		needsRestart = append(needsRestart, cli.NeedsRestart(newCfg)...)
	}
	return newCfg, needsRestart, nil
}

func tlsScheme(cert, key string) string {
	if cert != "" && key != "" {
		return "https"
	}
	return "http"
}

func writeOK(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "application/json")
	w.Write([]byte(`{"status": "ok"}`))
}

// maxBanTTLMinutes 封禁 TTL 上限（7 天），MCP 路径与 /api/control 共用。
const maxBanTTLMinutes = 7 * 24 * 60

// validateBanTTLMinutes 统一校验 ban 的 TTL：0 表示永久，1..10080 分钟为有限期。
// 负值/超大值经 time.Duration 乘法会整型回绕成 <=0，Server.Ban 把 ttl<=0 当
// 永久封禁——等于把"输入错误"放大成"永久封禁"，必须在两个入口都拦下。
func validateBanTTLMinutes(ttl int) error {
	if ttl < 0 || ttl > maxBanTTLMinutes {
		return fmt.Errorf("ttl_minutes must be 0 (permanent) or between 1 and %d", maxBanTTLMinutes)
	}
	return nil
}

// handleMetrics 输出 Prometheus 文本格式指标
func handleMetrics(srv *Server, cli *Client) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ms := systemMetrics().ms
		var b strings.Builder
		emit := func(name, help, typ, val string) {
			b.WriteString("# HELP " + name + " " + help + "\n# TYPE " + name + " " + typ + "\n" + name + " " + val + "\n")
		}
		emit("tlsvpn_uptime_seconds", "Process uptime in seconds", "gauge", fmt.Sprint(uint64(time.Since(processStart)/time.Second)))
		emit("tlsvpn_go_goroutines", "Number of goroutines", "gauge", fmt.Sprint(runtime.NumGoroutine()))
		emit("tlsvpn_heap_alloc_bytes", "Heap bytes allocated and still in use", "gauge", fmt.Sprint(ms.HeapAlloc))
		emit("tlsvpn_sys_bytes", "Total bytes of memory obtained from the OS", "gauge", fmt.Sprint(ms.Sys))

		if srv != nil {
			srv.mu.RLock()
			n := 0
			var tx, rx, pk uint64
			for _, s2 := range srv.activeClients {
				s2.sessionMu.RLock()
				if s2.ActiveConns > 0 {
					n++
				}
				s2.sessionMu.RUnlock()
			}
			tx, rx, pk = srv.txBytesTotal.Load(), srv.rxBytesTotal.Load(), srv.txPacketsTotal.Load()+srv.rxPacketsTotal.Load()
			srv.mu.RUnlock()
			emit("tlsvpn_active_clients", "Number of active client sessions", "gauge", fmt.Sprint(n))
			emit("tlsvpn_tx_bytes_total", "Total bytes sent to clients", "counter", fmt.Sprint(tx))
			emit("tlsvpn_rx_bytes_total", "Total bytes received from clients", "counter", fmt.Sprint(rx))
			emit("tlsvpn_packets_total", "Total frames relayed (tx+rx)", "counter", fmt.Sprint(pk))
			v4u, v4t, v6u := srv.IPPoolStatus()
			emit("tlsvpn_ip_pool_v4_used", "Allocated IPv4 addresses", "gauge", fmt.Sprint(v4u))
			emit("tlsvpn_ip_pool_v4_total", "IPv4 pool capacity", "gauge", fmt.Sprint(v4t))
			emit("tlsvpn_ip_pool_v6_used", "Allocated IPv6 addresses", "gauge", fmt.Sprint(v6u))
			srv.mu.RLock()
			var rec, lost, parity, portDropped uint64
			portDropped = srv.retiredDropped
			var reorder = srv.retiredReorder
			for _, s2 := range srv.activeClients {
				s2.sessionMu.RLock()
				if s2.FecDec != nil {
					r2, l2 := s2.FecDec.FECStats()
					rec += r2
					lost += l2
				}
				parity += s2.Port.ParitySent()
				portDropped += s2.Port.Dropped()
				if s2.RxReorder != nil {
					addReorderStats(&reorder, s2.RxReorder.Stats())
				}
				s2.sessionMu.RUnlock()
			}
			srv.mu.RUnlock()
			_ = rec
			_ = lost
			emit("tlsvpn_fec_recovered_frames_total", "Frames recovered by XOR FEC", "counter", fmt.Sprint(srv.fecLifetime.recovered.Load()))
			emit("tlsvpn_fec_lost_frames_total", "Frames confirmed lost despite FEC", "counter", fmt.Sprint(srv.fecLifetime.lost.Load()))
			_ = parity
			emit("tlsvpn_fec_parity_frames_total", "Parity frames successfully written", "counter", fmt.Sprint(srv.written.parityFrames.Load()))
			emit("tlsvpn_port_dropped_frames_total", "Frames dropped due to backpressure", "counter", fmt.Sprint(portDropped))
			emit("tlsvpn_reorder_gap_events_total", "Observed sequence gaps", "counter", fmt.Sprint(reorder.GapEvents))
			emit("tlsvpn_reorder_timeout_flushes_total", "Gap timeouts that resumed delivery", "counter", fmt.Sprint(reorder.TimeoutFlushes))
			emit("tlsvpn_reorder_skipped_frames_total", "Missing sequence slots skipped after timeout", "counter", fmt.Sprint(reorder.SkippedFrames))
			emit("tlsvpn_tap_write_errors_total", "Frames dropped on TAP write failure", "counter", fmt.Sprint(srv.tapWriteErrs.Load()))
			if srv.vswitch != nil {
				emit("tlsvpn_spoofed_src_dropped_frames_total", "Frames dropped claiming another session's source MAC", "counter", fmt.Sprint(srv.vswitch.spoofDrops.Load()))
				emit("tlsvpn_broadcast_dropped_frames_total", "Broadcast frames dropped over the per-port flood budget", "counter", fmt.Sprint(srv.vswitch.floodDrops.Load()))
			}
			srv.bannedMu.Lock()
			banned := len(srv.banned)
			srv.bannedMu.Unlock()
			srv.pskFailMu.Lock()
			pskBuckets := len(srv.pskFail)
			srv.pskFailMu.Unlock()
			emit("tlsvpn_banned_clients", "Currently banned clients", "gauge", fmt.Sprint(banned))
			emit("tlsvpn_psk_fail_buckets", "Remote addresses with recent PSK failures", "gauge", fmt.Sprint(pskBuckets))
		}
		if cli != nil {
			emit("tlsvpn_tx_bytes_total", "Total bytes sent", "counter", fmt.Sprint(cli.TxBytes.Load()))
			emit("tlsvpn_rx_bytes_total", "Total bytes received", "counter", fmt.Sprint(cli.RxBytes.Load()))
			emit("tlsvpn_live_connections", "Live physical connections", "gauge", fmt.Sprint(atomic.LoadInt32(&cli.liveConns)))
			emit("tlsvpn_reconnect_attempts_total", "Reconnect attempts", "counter", fmt.Sprint(cli.ReconnectAttempts()))
			emit("tlsvpn_port_dropped_frames_total", "Frames dropped due to backpressure", "counter", fmt.Sprint(cli.txPort.Dropped()))
			emit("tlsvpn_fec_recovered_frames_total", "Frames recovered by XOR FEC", "counter", fmt.Sprint(cli.FECRecovered()))
			emit("tlsvpn_fec_lost_frames_total", "Frames confirmed lost despite FEC", "counter", fmt.Sprint(cli.FECLost()))
			if cli.rxReorder != nil {
				reorder := cli.rxReorder.Stats()
				emit("tlsvpn_reorder_gap_events_total", "Observed sequence gaps", "counter", fmt.Sprint(reorder.GapEvents))
				emit("tlsvpn_reorder_timeout_flushes_total", "Gap timeouts that resumed delivery", "counter", fmt.Sprint(reorder.TimeoutFlushes))
				emit("tlsvpn_reorder_skipped_frames_total", "Missing sequence slots skipped after timeout", "counter", fmt.Sprint(reorder.SkippedFrames))
			}
			emit("tlsvpn_tap_write_errors_total", "Frames dropped on TAP write failure", "counter", fmt.Sprint(cli.tapWriteErrs.Load()))
		}
		w.Header().Set("Content-Type", "text/plain; version=0.0.4")
		w.Write([]byte(b.String()))
	}
}

// startWebStatsHandler 输出运行状态 JSON（server/client 两种模式）。
func startWebStatsHandler(w http.ResponseWriter, r *http.Request, srv *Server, cli *Client) {
	w.Header().Set("Content-Type", "application/json")
	// SSE 经 dashboardStatsBytes 的 dashboardCapture 复用本 handler：多个 viewer
	// 同一秒内各 emit 一次，各自全量构建（遍历会话拿多把锁 + 系统 metrics）
	// 纯属重复。capture 路径命中 1s 进程级缓存直接回放；/api/stats 与测试直调
	// 不经 capture，保持实时构建——读到的永远是当下状态（既有 webstats_* 断言
	// 依赖同一实例上连续两次调用能看到状态变化）。缓存失败回落实时构建。
	if _, isCapture := w.(*dashboardCapture); isCapture {
		if _, encoded, err := cachedWebStats(srv, cli); err == nil {
			// 末尾补换行，与 json.NewEncoder(w).Encode 的输出逐字节一致
			_, _ = w.Write(encoded)
			_, _ = w.Write([]byte("\n"))
			return
		}
	}
	stats, err := buildWebStatsStruct(srv, cli)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	json.NewEncoder(w).Encode(stats)
}

const webStatsCacheTTL = time.Second

// webStatsCache 进程级 stats 快照缓存（结构体 + JSON 字节）。字段全部在持有
// mu 时读写。
var webStatsCache struct {
	mu      sync.Mutex
	srv     *Server
	cli     *Client
	stats   *WebStats
	encoded []byte
	at      time.Time
}

// cachedWebStats 返回 TTL 内复用的 stats 快照。命中条件除 TTL 外还要求
// srv/cli 指针一致：测试与嵌入场景可能临时构造不同实例，避免跨实例串值。
// 未命中时构建一次：结构体给 MCP（SDK 直接编码），字节给 SSE 回放。
func cachedWebStats(srv *Server, cli *Client) (*WebStats, []byte, error) {
	now := time.Now()
	webStatsCache.mu.Lock()
	defer webStatsCache.mu.Unlock()
	if webStatsCache.stats != nil && webStatsCache.srv == srv && webStatsCache.cli == cli &&
		now.Sub(webStatsCache.at) < webStatsCacheTTL {
		return webStatsCache.stats, webStatsCache.encoded, nil
	}
	stats, err := buildWebStatsStruct(srv, cli)
	if err != nil {
		return nil, nil, err
	}
	encoded, err := json.Marshal(stats)
	if err != nil {
		return nil, nil, err
	}
	webStatsCache.srv = srv
	webStatsCache.cli = cli
	webStatsCache.stats = stats
	webStatsCache.encoded = encoded
	webStatsCache.at = now
	return stats, encoded, nil
}

// buildWebStatsStruct 构建运行状态快照结构体（server/client 两种模式）。
// 此前构建逻辑内嵌在 HTTP handler 里，MCP 复用时走 capture→Marshal→Unmarshal
// 的绕路、SDK 再 Marshal 一次；抽出后 MCP 直接复用结构体，消除三重序列化，
// /api/stats 与 SSE 各自直接编码一次。error 保留给未来可能失败的构建步骤，
// 当前恒为 nil。
func buildWebStatsStruct(srv *Server, cli *Client) (*WebStats, error) {
	stats := WebStats{InstanceID: dashboardInstanceID, SampleTimeMs: time.Now().UnixMilli(), AccountingScope: "application_wire_excluding_heartbeat", Version: appVersion, Clients: make(map[string]interface{}), LogLevel: currentLogLevelName()}

	// 系统指标走共享 1 秒缓存：多个 dashboard 连接同 tick 各读一遍 /proc 并
	// 调 runtime.ReadMemStats（短暂 STW）既浪费又污染 readProcCPU 差分基线。
	sm := systemMetrics()
	ms := sm.ms
	stats.Mem = memStatsJSON{
		HeapAllocMB:  float64(ms.HeapAlloc) / 1024 / 1024,
		SysMB:        float64(ms.Sys) / 1024 / 1024,
		NumGoroutine: runtime.NumGoroutine(),
	}

	if srv != nil {
		stats.Mode = "server"
		stats.UptimeSec = uint64(time.Since(srv.startedAt) / time.Second)
		srv.mu.RLock()
		stats.RetainedSessions = len(srv.activeClients)
		type tmpSession struct {
			v4, v6, mac, fec        string
			conns, enc              int
			txB, rxB, txP, rxP, age uint64
			peer                    PeerInfo
		}
		snapClients := make(map[string]tmpSession, len(srv.activeClients))
		for id, session := range srv.activeClients {
			session.sessionMu.Lock()
			conns := session.ActiveConns
			if conns > 0 {
				stats.ActiveClients++
			}
			stats.LiveConns += conns
			if session.FecDec != nil {
				stats.Fec.EnabledSessions++
				if conns >= 2 && session.Port.fecTXArmed.Load() {
					stats.Fec.TXActiveSessions++
				}
				if session.FecDec.bypassSnapshot() {
					stats.Fec.RXBypassSessions++
				}
			}
			session.sessionMu.Unlock()
			txB := session.TxBytes.Load()
			rxB := session.RxBytes.Load()
			txP := session.TxPackets.Load()
			rxP := session.RxPackets.Load()
			snapClients[id] = tmpSession{
				v4: session.IPv4, v6: session.IPv6, mac: session.MAC, fec: session.FecMode, enc: session.EncAlgo, conns: conns,
				txB: txB, rxB: rxB, txP: txP, rxP: rxP,
				age: uint64(time.Since(session.CreatedAt) / time.Second), peer: session.PeerInfo,
			}
		}
		stats.Banned = srv.BanList()
		var rec, lost, parity, portDropped uint64
		var reorder reorderStatsJSON
		for _, session := range srv.activeClients {
			session.sessionMu.RLock()
			if session.FecDec != nil {
				r2, l2 := session.FecDec.FECStats()
				rec += r2
				lost += l2
			}
			parity += session.Port.ParitySent()
			portDropped += session.Port.Dropped()
			if session.RxReorder != nil {
				addReorderStats(&reorder, session.RxReorder.Stats())
			}
			session.sessionMu.RUnlock()
		}
		portDropped += srv.retiredDropped
		parity += srv.retiredParityAttempts
		mergeReorderJSON(&reorder, srv.retiredReorder)
		srv.mu.RUnlock()
		// 注意：snapshotServerConns 内部会再次拿读锁，必须在 RUnlock 之后调用，
		// 否则同 goroutine 递归 RLock 在写者排队时会死锁。
		stats.IPPool = &ipPoolJSON{}
		stats.IPPool.V4Used, stats.IPPool.V4Total, stats.IPPool.V6Used = srv.IPPoolStatus()
		stats.MACs = srv.MACSnapshot()
		stats.ServerConns = srv.snapshotServerConns()
		stats.Fec.Enabled = stats.Fec.EnabledSessions > 0
		stats.Fec.ParityAttempts = parity
		stats.Fec.Recovered = srv.fecLifetime.recovered.Load()
		stats.Fec.Lost = srv.fecLifetime.lost.Load()
		stats.Fec.setWritten(srv.written.snapshot())
		stats.Dropped = portDropped
		stats.Reorder = reorder
		stats.TapErrors = srv.tapWriteErrs.Load()
		// Process totals include retired sessions; session rows keep their own lifetime.
		stats.GlobalTxBytes, stats.GlobalRxBytes = srv.txBytesTotal.Load(), srv.rxBytesTotal.Load()
		stats.GlobalTxPackets, stats.GlobalRxPackets = srv.txPacketsTotal.Load(), srv.rxPacketsTotal.Load()
		stats.DropBreakdown = dropBreakdownJSON{
			Backpressure: portDropped,
			SpoofedSrc:   srv.vswitch.spoofDrops.Load(),
			Broadcast:    srv.vswitch.floodDrops.Load(),
			Reorder:      reorder.DroppedFrames,
		}
		stats.Protect = &protectStatsJSON{
			ConnsRejected:    srv.protectConnsRejected.Load(),
			TLSHandshakeFail: srv.protectTLSHandshakeFail.Load(),
			FallbackHTTP:     srv.protectFallbackHTTP.Load(),
			Tarpit:           protectTarpit.Load(),
			FECGroupRejected: srv.protectFECGroupRejected.Load(),
			PSKFail:          srv.pskFailSnapshot(),
		}
		stats.Pad = padStatsJSONPtr()
		stats.Cert = certInfoSnapshot()
		if srv.hooks != nil {
			stats.Hooks = srv.hooks.Status()
		}

		cfg := srv.curCfg()
		// 状态卡配置回显用「保存目标态」：仅保存后立即显示已保存的值，与设置页
		// 一致；数据面真实生效值见 curCfg（会话水位/路由/TAP 链路仍用生效值）。
		stats.Cfg = snapshotCfg(srv.savedCfg(), "server")
		if cfg != nil {
			// 会话水位：active 对 max_sessions（0 = 不限，面板按"无上限"渲染）
			stats.Sessions = &sessionsJSON{Active: stats.RetainedSessions, Max: cfg.Server.MaxSessions}
			stats.Routes = routeStateSnapshot(cfg.Client.Fwmark)
			stats.TapLink = tapLinkStats(cfg.Tap)
		}
		stats.Negotiate = srv.negSnapshot()
		// 逐连接 brutal 生效统计（服务端在握手时为每条 TCP 连接单独 setsockopt）
		if sb := srv.serverConnsBrutal(); sb.TotalConns > 0 {
			stats.Negotiate.Brutal.AppliedConns = sb.AppliedConns
			stats.Negotiate.Brutal.TotalConns = sb.TotalConns
			stats.Negotiate.Brutal.MinUpMbps = sb.MinUpMbps
			stats.Negotiate.Brutal.MaxUpMbps = sb.MaxUpMbps
			stats.Negotiate.Brutal.MinDownMbps = sb.MinDownMbps
			stats.Negotiate.Brutal.MaxDownMbps = sb.MaxDownMbps
			stats.Negotiate.Brutal.Errors = sb.Errors
		}
		var cfgPath string
		if cfg != nil {
			cfgPath = cfg.SourcePath
		}
		stats.System = sysInfo(cfgPath, srv.PendingRestart())

		for id, snap := range snapClients {
			stats.Clients[id] = map[string]interface{}{
				"ipv4": snap.v4, "ipv6": snap.v6, "mac": snap.mac, "active_conns": snap.conns,
				"tx_bytes": snap.txB, "rx_bytes": snap.rxB, "tx_packets": snap.txP, "rx_packets": snap.rxP,
				"fec": snap.fec, "enc_algo": snap.enc, "uptime_sec": snap.age,
				"peer_info": func() interface{} {
					if peerInfoEmpty(snap.peer) {
						return nil
					}
					return snap.peer
				}(),
			}
		}
	} else if cli != nil {
		stats.Mode = "client"
		stats.UptimeSec = uint64(time.Since(cli.startedAt) / time.Second)
		cli.sessionMu.Lock()
		v4, v6 := cli.assignedV4, cli.assignedV6
		mac := cli.macAddr
		sessionEpoch := cli.sessionEpoch
		fec, enc, decoder, rxReorder := "off", cli.encAlgo, cli.fecDec, cli.rxReorder
		negotiatedFEC := cli.negInfo != nil && cli.negInfo.FEC
		if negotiatedFEC {
			fec = fmt.Sprintf("xor K=%d", cli.negInfo.FecGroup)
		}
		cli.sessionMu.Unlock()
		stats.SessionEpoch = sessionEpoch
		if p := cli.remotePeerInfoSnapshot(); p != nil {
			stats.Peer = p
		}
		conns := int(atomic.LoadInt32(&cli.liveConns))
		// encAlgoNone=0（TLS only）/ 2（AES-256-GCM）/ 4（AES-128-GCM）/ 5（ChaCha20）/ 6（XChaCha20）。
		// 算法号本身已无歧义，直接下发。
		if conns > 0 {
			stats.ActiveClients = 1
		}
		stats.RetainedSessions = 1
		stats.Clients["local"] = map[string]interface{}{
			"client_id": cli.clientID, "ipv4": v4, "ipv6": v6, "mac": mac, "active_conns": conns,
			"tx_bytes": cli.TxBytes.Load(), "rx_bytes": cli.RxBytes.Load(),
			"tx_packets": cli.TxPackets.Load(), "rx_packets": cli.RxPackets.Load(),
			"fec": fec, "enc_algo": enc,
		}
		stats.Conns = cli.snapshotConns()
		if cli.ecmpDialer != nil && cli.ecmpDialer.cfg.Enabled {
			es := cli.ecmpDialer.Snapshot()
			stats.ECMP = &es
		}
		if cli.txPort != nil {
			stats.Dropped = cli.txPort.Dropped()
			stats.SchedLog = cli.txPort.schedDecisionSnapshot()
			rec, lost := cli.FECStats()
			fecEnabled := negotiatedFEC && decoder != nil
			stats.Fec = fecStatsJSON{Enabled: fecEnabled, ParityAttempts: cli.txPort.ParitySent(), Recovered: rec, Lost: lost}
			stats.Fec.setWritten(cli.txPort.written.snapshot())
			if fecEnabled {
				stats.Fec.EnabledSessions = 1
				stats.Fec.Group = decoder.k
				if conns >= 2 && cli.txPort.fecTXArmed.Load() {
					stats.Fec.TXActiveSessions = 1
				}
				if decoder.bypassSnapshot() {
					stats.Fec.RXBypassSessions = 1
				}
			}
		}
		if rxReorder != nil {
			addReorderStats(&stats.Reorder, rxReorder.Stats())
		}
		stats.TapErrors = cli.tapWriteErrs.Load()
		stats.FecMode = fec
		stats.EncAlgo = enc
		// 客户端只有一条逻辑会话，全局计数等于会话计数
		stats.GlobalTxBytes = cli.TxBytes.Load()
		stats.GlobalRxBytes = cli.RxBytes.Load()
		stats.GlobalTxPackets = cli.TxPackets.Load()
		stats.GlobalRxPackets = cli.RxPackets.Load()
		stats.ReconnectAttempts = cli.ReconnectAttempts()
		stats.LiveConns = conns
		// 客户端不做转发，没有交换机丢帧；只有限速口与乱序缓冲两个来源
		stats.DropBreakdown = dropBreakdownJSON{
			Backpressure: stats.Dropped,
			Reorder:      stats.Reorder.DroppedFrames,
		}
		stats.Pad = padStatsJSONPtr()
		if cli.hooks != nil {
			stats.Hooks = cli.hooks.Status()
		}

		cfg := cli.curCfg()
		// 状态卡配置回显用「保存目标态」：仅保存后立即显示已保存的值，与设置页
		// 一致；数据面真实生效值见 curCfg（会话水位/路由/TAP 链路仍用生效值）。
		stats.Cfg = snapshotCfg(cli.savedCfg(), "client")
		stats.Negotiate = cli.negSnapshot()
		if cfg != nil {
			// 客户端"会话水位"是本机并发连接数对 conns 上限
			stats.Sessions = &sessionsJSON{Active: conns, Max: cfg.Client.Conns}
			stats.Routes = routeStateSnapshot(cfg.Client.Fwmark)
			stats.TapLink = tapLinkStats(cfg.Tap)
		}
		var cfgPath string
		if cfg != nil {
			cfgPath = cfg.SourcePath
		}
		stats.System = sysInfo(cfgPath, cli.PendingRestart())
	}

	stats.System.Load = sm.load
	stats.System.Mem = sm.mem
	stats.System.FdOpen = sm.fd
	stats.System.NumGC = ms.NumGC
	stats.System.GCPauseMs = float64(ms.PauseTotalNs) / 1e6
	stats.CPU = sm.cpu
	if ct := dailyTraffic.ClientSnapshot(); len(ct) > 0 {
		stats.ClientTraffic = ct
	}
	ts := dailyTraffic.Snapshot()
	stats.Traffic = &ts

	return &stats, nil
}

// ======================= 运行时状态快照（面板"状态"页） =======================

// osType 平台类型：面板用它决定 brutal / 内核调优这类能力是否可能有意义。
func osType() string {
	switch runtime.GOOS {
	case "linux":
		return "Linux"
	case "windows":
		return "Windows"
	case "darwin":
		return "macOS"
	default:
		return runtime.GOOS
	}
}

// snapshotCfg 把生效配置压平成面板可直接渲染的扁平结构。
// 只读快照，不含任何密钥材料。
func snapshotCfg(cfg *Config, mode string) runtimeCfgJSON {
	out := runtimeCfgJSON{Mode: mode}
	if cfg == nil {
		return out
	}
	out.Encrypt = cfg.Encrypt
	out.EncAlgo = cfg.EncAlgo
	out.MinEnc = cfg.MinEnc
	out.PadMode = padModeName()
	out.Brutal = cfg.Brutal
	out.BrutalUp = cfg.BrutalUp
	out.BrutalDown = cfg.BrutalDown
	out.PriorityControl = cfg.PriorityControl
	out.PriorityData = cfg.PriorityData
	out.Socks5 = cfg.Socks5 != ""
	out.LogLevel = cfg.LogLevel
	out.Conns = cfg.Client.Conns
	out.Tap = cfg.Tap
	out.Mac = cfg.Mac
	out.Addr = cfg.Addr
	out.WebAddr = cfg.Web.Addr
	out.WebAuth = cfg.Web.Auth != ""
	out.WebBind = cfg.Web.Bind
	out.WebHTTPS = cfg.Web.Cert != "" && cfg.Web.Key != ""
	// EncryptPSK 回显"PSK 已配置"：此前硬编码 true，没配 PSK 的实例也在
	// 生效配置快照里显示已配置（与 credential_set 同类的"无数据源状态"）。
	out.EncryptPSK = cfg.PSK != ""
	out.SessionEnc = cfg.Encrypt
	out.MaxSess = cfg.Server.MaxSessions
	out.V4CIDR = cfg.Server.V4CIDR
	out.V6CIDR = cfg.Server.V6CIDR
	out.FEC = cfg.Client.FEC
	out.FecGroup = cfg.Client.FecGroup
	out.FecGroupMin = cfg.Server.FecGroupMin
	out.FecGroupMax = cfg.Server.FecGroupMax
	out.Fwmark = cfg.Client.Fwmark
	out.FwmarkPriority = cfg.Client.FwmarkPriority
	// 表号永远等于 fwmark 值，这不是巧合而是约定：面板把它显式列出来，
	// 免得用户拿错表号去看 ip route。
	out.FwmarkTable = cfg.Client.Fwmark
	out.ExtraRoutes = cfg.Client.ExtraRoutes
	out.SourceRules = cfg.Client.SourceRules
	// TLS 客户端选项：insecure / cert_sha256 / sni 决定本端是否可能被中间人替换
	out.Insecure = cfg.Client.Insecure
	out.CertSHA256 = cfg.Client.CertSHA256
	out.SNI = cfg.Client.SNI
	out.ReqV4 = cfg.Client.ReqV4
	out.ReqV6 = cfg.Client.ReqV6
	out.InterfaceManager = cfg.Client.InterfaceManager
	out.RoutingAlgo = cfg.RoutingAlgo
	out.SchedEnvelope = cfg.SchedEnvelope
	out.SchedEnvelopeMs = cfg.SchedEnvelopeMs
	out.FecStrategy = cfg.FecStrategy
	out.ProbeMinHalfRTTUs = cfg.ProbeMinHalfRTTUs
	out.SchedHealthPenaltyUs = cfg.SchedHealthPenaltyUs
	out.FecNearWindowMs = cfg.FecNearWindowMs
	// 流量历史保留策略与 up/down 钩子路径（最近一次执行结果见 WebStats.Hooks）
	out.TrafficDays = cfg.TrafficDays
	out.TrafficFile = cfg.TrafficFile
	out.HooksUp = cfg.Up
	out.HooksDown = cfg.Down
	return out
}

// padOverhead 填充占线路字节的百分比；wire=0 返回 0，避免面板出现 NaN。
func padOverhead(wire, pad uint64) float64 {
	if wire == 0 {
		return 0
	}
	return float64(pad) * 100 / float64(wire)
}

// padStatsJSONPtr 混淆填充的线路开销快照。off 模式或还没有已发出的记录时
// 返回全零（mode 仍如实报告）而不是 nil：面板据此显示 0.0%，而不是"未启用"——
// 后者会把"填充已正确关闭"说成"没配置"。
func padStatsJSONPtr() *padStatsJSON {
	wire, pad := padWireC.v.Load(), padPadC.v.Load()
	return &padStatsJSON{Mode: padModeName(), WireBytes: wire, PadBytes: pad, OverheadPct: padOverhead(wire, pad), Epoch: padStatsEpoch.Load()}
}

// certInfoSnapshot 证书有效期换算成面板可直接读的形式；证书信息不可用时返回
// nil，面板不渲染证书行。days_left 为负表示已过期，0 表示当天到期。
func certInfoSnapshot() *certInfoJSON {
	ce := serverCertExp.Load()
	if ce == nil {
		return nil
	}
	if ce.notAfter.IsZero() {
		// 解析不到有效期（例如仅持有 DER 且解析失败），只显示是否自签
		return &certInfoJSON{SelfSigned: ce.selfSigned}
	}
	// 向下取整：今天到期的证书算 0 天，今天内已过期的算 -1 天。
	// 直接 int64() 截断会把"刚过期一小时"和"还有 23 小时到期"都算成 0，
	// 面板的"已过期"红色告警就抓不到前者。
	days := int64(math.Floor(ce.notAfter.Sub(time.Now()).Hours() / 24))
	return &certInfoJSON{
		NotAfter:   ce.notAfter.UTC().Format("2006-01-02T15:04:05Z"),
		DaysLeft:   days,
		SelfSigned: ce.selfSigned,
	}
}

// pskFailSnapshot 当前 PSK 失败计数表。窗口计数按远端地址聚合，不含握手报文；
// 条目变多即有人在猜密钥，这是运维最该被告警的一条。
func (s *Server) pskFailSnapshot() []pskFailJSON {
	s.pskFailMu.Lock()
	defer s.pskFailMu.Unlock()
	if len(s.pskFail) == 0 {
		return nil
	}
	now := time.Now()
	out := make([]pskFailJSON, 0, len(s.pskFail))
	for remote, b := range s.pskFail {
		out = append(out, pskFailJSON{
			Remote:    remote,
			Count:     b.count,
			WindowSec: uint64(now.Sub(b.first).Seconds()),
		})
	}
	// 失败次数多的在前，同级按地址排序：面板直接当排行榜渲染
	sort.Slice(out, func(i, j int) bool {
		if out[i].Count != out[j].Count {
			return out[i].Count > out[j].Count
		}
		return out[i].Remote < out[j].Remote
	})
	return out
}

// sysInfo 宿主进程信息；Hostname 失败时留空（容器场景常见）。
func sysInfo(cfgPath string, pendingRestart []string) sysInfoJSON {
	host, _ := os.Hostname()
	return sysInfoJSON{
		OS:        osType(),
		Arch:      runtime.GOARCH,
		GoVersion: runtime.Version(),
		NumCPU:    runtime.NumCPU(),
		Host:      host,
		CfgPath:   cfgPath,
		RestartNR: pendingRestart,
	}
}

// serverNegSnapshot 服务端"本端视图"的协商快照。
// 服务端不消费单一会话：这里报告的是配置意图 + 按连接数摊薄后的每连接速率，
// 逐连接的真实结果在 server_conns 里。
func (s *Server) negSnapshot() runtimeNegJSON {
	s.mu.RLock()
	cfg := s.cfg.Load()
	encrypt := s.encrypt
	encAlgo := s.encAlgo
	minEnc := s.minEnc
	s.mu.RUnlock()

	n := runtimeNegJSON{ProtocolVersion: protocolVersion, SessionToken: true, PadMode: padModeName()}
	s.mu.RLock()
	group, mixed := 0, false
	for _, session := range s.activeClients {
		session.sessionMu.RLock()
		if session.FecDec != nil {
			n.FEC = true
			k := session.FecEncK
			if group == 0 {
				group = k
			} else if group != k {
				mixed = true
			}
		}
		session.sessionMu.RUnlock()
	}
	s.mu.RUnlock()
	if !mixed {
		n.FecGroup = group
	}
	if cfg != nil {

		// 服务端预算按逻辑客户端分组，不是全机连接数均分。逐会话的实际范围
		// 由 serverConnsBrutal 在握手快照后补入。
		n.Brutal = brutalSummary(cfg.Brutal, cfg.BrutalUp, cfg.BrutalDown, 0)
	}
	if encrypt {
		n.EncAlgo = encAlgo
	}
	if minEnc > 0 {
		n.MinEnc = "gcm"
	}
	return n
}

// clientNegSnapshot 客户端端到端协商结果：服务端实际回传的取值 + 本机 shaping 状态。
func (c *Client) negSnapshot() runtimeNegJSON {
	c.sessionMu.Lock()
	neg := c.negInfo
	epoch := c.sessionEpoch
	c.sessionMu.Unlock()

	n := runtimeNegJSON{PadMode: padModeName()}
	if neg != nil {
		n.ProtocolVersion = neg.ProtocolVersion
		n.FEC = neg.FEC
		n.FecGroup = neg.FecGroup
		n.EncAlgo = neg.EncAlgo
		n.SessionToken = neg.SessionToken
		n.TxRateMbps = neg.TxRateMbps
		n.RxRateMbps = neg.RxRateMbps
		n.TLS = neg.TLS
	}
	if epoch != 0 {
		n.SessionEpoch = epoch
	}

	// 本机 shaping 状态：配置 + 平台支持 + 每条连接的实际生效结果
	lv := c.live.Load()
	var up uint64
	if lv != nil {
		up = lv.brutalUp
	}
	st := c.connsSummary()
	var down uint64
	if lv != nil {
		down = lv.brutalDown
	}
	// 客户端的 down 是它向服务端申请的每会话下行预算（shaping 由服务端执行），
	// 与配置页的 brutal_down 保持一致，避免两处数字对不上。
	n.Brutal = brutalSummary(lv != nil && lv.brutal, up, down, int64(st.total))
	n.Brutal.AppliedConns = st.applied
	n.Brutal.Errors = st.errs
	if st.total > 0 {
		n.Brutal.MinUpMbps = st.minUp
		n.Brutal.MaxUpMbps = st.maxUp
	}
	// 只在配了 fwmark 或 source_rules 时报状态：没配的时候这一栏不显示，
	// 免得"未生效"被误读成配置错误。
	if lv != nil && (lv.fwmark > 0 || len(lv.sourceRules) > 0) {
		pr, prErr := c.policyRoutingResult()
		n.PolicyRouting = &pr
		n.PolicyRoutingErr = prErr
	}
	return n
}

// connBrutalSummary 客户端各连接 TCP Brutal 生效统计。
type connBrutalSummary struct {
	total, applied int
	minUp, maxUp   uint64
	errs           []string
}

func (c *Client) connsSummary() connBrutalSummary {
	lv := c.live.Load()
	var up uint64
	if lv != nil {
		up = lv.brutalUp
	}
	c.connsMu.Lock()
	defer c.connsMu.Unlock()
	var st connBrutalSummary
	for i := 0; i < int(c.connsCount); i++ {
		ci, ok := c.conns[i]
		if !ok {
			continue
		}
		st.total++
		br := ci.brutal.Load()
		if br != nil && br.Applied {
			st.applied++
		}
		if br != nil && br.Error != "" {
			// 各连接的失败原因通常完全相同（例如"平台不支持"），只保留互不相同的
			dup := false
			for _, e := range st.errs {
				if e == br.Error {
					dup = true
					break
				}
			}
			if !dup && len(st.errs) < 3 {
				st.errs = append(st.errs, br.Error)
			}
		}
		per := splitLegacyBrutalRate(up, int(c.connsCount), i)
		if up > 0 {
			if i == 0 || per < st.minUp {
				st.minUp = per
			}
			if per > st.maxUp {
				st.maxUp = per
			}
		}
	}
	return st
}

// brutalStatus 系统级 TCP Brutal 能力与状态。字段是面板协议的一部分，只有一份
// 定义、放公共代码里：brutalSystemStatus() 在 tap_other.go / net_linux.go 各有一份
// 平台实现，但类型必须两平台共用——定义在任一带 build tag 的文件里，另一侧就编不过。
type brutalStatus struct {
	supported bool
	current   string
	available []string
	err       string
}

// brutalSummary 系统级 + 配置的 brutal 状态摘要（不含逐连接统计，由各模式补）。
func brutalSummary(enabled bool, up, down uint64, conns int64) brutalInfoJSON {
	st := brutalSystemStatus()
	b := brutalInfoJSON{
		Enabled:       enabled,
		UpMbps:        up,
		DownMbps:      down,
		Supported:     st.supported,
		KernelCurrent: st.current,
		KernelAvail:   st.available,
		TotalConns:    int(conns),
	}
	if st.err != "" && !st.supported {
		b.Errors = []string{st.err}
	}
	if enabled && up > 0 && conns > 0 {
		b.MinUpMbps = splitLegacyBrutalRate(up, int(conns), int(conns)-1)
		b.MaxUpMbps = splitLegacyBrutalRate(up, int(conns), 0)
	}
	if enabled && down > 0 && conns > 0 {
		b.MinDownMbps = splitLegacyBrutalRate(down, int(conns), int(conns)-1)
		b.MaxDownMbps = splitLegacyBrutalRate(down, int(conns), 0)
	}
	return b
}

// serverConnsBrutal 汇总各会话的 brutal 生效情况，返回可并入 negotiate.brutal 的部分。
func (s *Server) serverConnsBrutal() brutalInfoJSON {
	out := brutalInfoJSON{}
	s.mu.RLock()
	sessions := make([]*ClientSession, 0, len(s.activeClients))
	for _, sess := range s.activeClients {
		sessions = append(sessions, sess)
	}
	s.mu.RUnlock()
	var applied, total int
	haveRates := false
	for _, sess := range sessions {
		sess.sessionMu.Lock()
		n := len(sess.conns)
		var sessionUp, sessionDown uint64
		for ci := range sess.conns {
			total++
			sessionUp = ci.brutalRx.Load()
			sessionDown = ci.brutalTx.Load()
			if br := ci.brutal.Load(); br != nil && br.Applied {
				applied++
			}
			if br := ci.brutal.Load(); br != nil && br.Error != "" {
				seen := false
				for _, e := range out.Errors {
					if e == br.Error {
						seen = true
						break
					}
				}
				if !seen && len(out.Errors) < 3 {
					out.Errors = append(out.Errors, br.Error)
				}
			}
		}
		sess.sessionMu.Unlock()
		if n > 0 {
			minUp, maxUp := splitLegacyBrutalRate(sessionUp, n, n-1), splitLegacyBrutalRate(sessionUp, n, 0)
			minDown, maxDown := splitLegacyBrutalRate(sessionDown, n, n-1), splitLegacyBrutalRate(sessionDown, n, 0)
			if !haveRates || minUp < out.MinUpMbps {
				out.MinUpMbps = minUp
			}
			if maxUp > out.MaxUpMbps {
				out.MaxUpMbps = maxUp
			}
			if !haveRates || minDown < out.MinDownMbps {
				out.MinDownMbps = minDown
			}
			if maxDown > out.MaxDownMbps {
				out.MaxDownMbps = maxDown
			}
			haveRates = true
		}
	}
	out.AppliedConns, out.TotalConns = applied, total
	return out
}

// curCfg 当前生效配置（server 从 atomic 槽取，client 从热更槽取）。
func (s *Server) curCfg() *Config {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.cfg.Load()
}

// curCfg 当前生效配置（liveConfig 是热更快照）。
func (c *Client) curCfg() *Config {
	return c.cfgSnap.Load()
}

// savedCfg 用户已保存、期望达到的配置（保存目标态）。与 curCfg 分离：
// 仅保存（不热应用）后 savedCfg 是磁盘目标态，curCfg 仍是数据面真实生效值。
// desiredCfg 未初始化（测试替身/早期状态）时回退到数据面生效值，避免空快照。
func (s *Server) savedCfg() *Config {
	if c := s.desiredCfg.Load(); c != nil {
		return c
	}
	return s.cfg.Load()
}
func (s *Server) setSavedCfg(c *Config) { s.desiredCfg.Store(c) }
func (c *Client) savedCfg() *Config {
	if cfg := c.desiredCfg.Load(); cfg != nil {
		return cfg
	}
	return c.cfgSnap.Load()
}
func (c *Client) setSavedCfg(cfg *Config) { c.desiredCfg.Store(cfg) }

// PendingRestart 与启动时配置相比、无法热更因而需要重启的字段。
// 以「保存目标态」为基准：仅保存后即可提示"这些字段需重启才生效"，
// 无需等 save_apply。数据面真实生效值见 curCfg。
func (s *Server) PendingRestart() []string {
	if cfg := s.savedCfg(); cfg != nil {
		return s.NeedsRestart(cfg)
	}
	return nil
}

// PendingRestart 与启动时配置相比、无法热更因而需要重启的字段。
// 以「保存目标态」为基准（同 Server）。
func (c *Client) PendingRestart() []string {
	if cfg := c.savedCfg(); cfg != nil {
		return c.NeedsRestart(cfg)
	}
	return nil
}

func mergeReorderJSON(a *reorderStatsJSON, b reorderStatsJSON) {
	a.GapEvents += b.GapEvents
	a.TimeoutFlushes += b.TimeoutFlushes
	a.SkippedFrames += b.SkippedFrames
	a.DroppedFrames += b.DroppedFrames
}
