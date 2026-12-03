package main

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	_ "embed"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

//go:embed web/index.html
var dashboardHTML string

const (
	appVersion    = "1.0.0"
	maxRequest    = 1 << 20
	defaultPort   = "18088"
	defaultTable  = "100"
	maxLogEntries = 50
	maxWANs       = 32
	githubURL     = "https://github.com/DsTansice/fnOS-WAN-Failover"
)

type ProbeTarget struct {
	Host string `json:"host"`
	Port int    `json:"port"`
}

type WANConfig struct {
	Name          string        `json:"name"`
	Interface     string        `json:"interface"`
	Gateway       string        `json:"gateway"`
	Priority      int           `json:"priority"`
	Enabled       bool          `json:"enabled"`
	ProbeMode     string        `json:"probe_mode"`
	ProbeProtocol string        `json:"probe_protocol"`
	ProbeTargets  []ProbeTarget `json:"probe_targets"`
}

type Config struct {
	WANs               []WANConfig `json:"wans"`
	RoutingEnabled     bool        `json:"routing_enabled"`
	ProbeInterval      int         `json:"probe_interval_seconds"`
	FailureThreshold   int         `json:"failure_threshold"`
	RecoveryThreshold  int         `json:"recovery_threshold"`
	SyncIPv6           bool        `json:"sync_ipv6"`
	PolicyPorts        []int       `json:"policy_ports"`
	PolicyDestinations []string    `json:"policy_destinations"`
	WeComEnabled       bool        `json:"wecom_enabled"`
	WeComWebhook       string      `json:"wecom_webhook"`
	FeishuEnabled      bool        `json:"feishu_enabled"`
	FeishuWebhook      string      `json:"feishu_webhook"`
	FeishuSecret       string      `json:"feishu_secret"`
	AuthToken          string      `json:"auth_token,omitempty"`
}

type WANStatus struct {
	Name         string   `json:"name"`
	Interface    string   `json:"interface"`
	Gateway      string   `json:"gateway"`
	Priority     int      `json:"priority"`
	Enabled      bool     `json:"enabled"`
	Online       bool     `json:"online"`
	Healthy      bool     `json:"healthy"`
	Addresses    []string `json:"addresses"`
	LatencyMS    float64  `json:"latency_ms"`
	FailureCount int      `json:"failure_count"`
	SuccessCount int      `json:"success_count"`
	Error        string   `json:"error,omitempty"`
}

type LogEntry struct {
	Time    time.Time `json:"time"`
	Level   string    `json:"level"`
	Message string    `json:"message"`
}

type State struct {
	CurrentWANName    string      `json:"current_wan_name"`
	DefaultDevice     string      `json:"default_device"`
	DefaultVia        string      `json:"default_gateway"`
	WANs              []WANStatus `json:"wans"`
	ProbeInterval     int         `json:"probe_interval_seconds"`
	FailureThreshold  int         `json:"failure_threshold"`
	RecoveryThreshold int         `json:"recovery_threshold"`
	IPv6SyncEnabled   bool        `json:"ipv6_sync_enabled"`
	IPv6Synced        bool        `json:"ipv6_synced"`
	IPv6Gateway       string      `json:"ipv6_gateway"`
	IPv6SyncError     string      `json:"ipv6_sync_error,omitempty"`
	PublicIPv4        string      `json:"public_ipv4"`
	PublicIPv6        string      `json:"public_ipv6"`
	LastProbe         time.Time   `json:"last_probe"`
	LastSwitchMS      int64       `json:"last_switch_ms"`
	Logs              []LogEntry  `json:"logs"`
}

type App struct {
	mu       sync.RWMutex
	switchMu sync.Mutex
	cfg      Config
	cfgPath  string
	state    State
	logger   *log.Logger
}

type legacyConfig struct {
	PrimaryInterface   string   `json:"primary_interface"`
	PrimaryGateway     string   `json:"primary_gateway"`
	BackupInterface    string   `json:"backup_interface"`
	BackupGateway      string   `json:"backup_gateway"`
	ProbeTargets       []string `json:"probe_targets"`
	ProbeInterval      int      `json:"probe_interval_seconds"`
	FailureThreshold   int      `json:"failure_threshold"`
	RecoveryThreshold  int      `json:"recovery_threshold"`
	PolicyPorts        []int    `json:"policy_ports"`
	PolicyDestinations []string `json:"policy_destinations"`
	WeComEnabled       bool     `json:"wecom_enabled"`
	WeComWebhook       string   `json:"wecom_webhook"`
	FeishuEnabled      bool     `json:"feishu_enabled"`
	FeishuWebhook      string   `json:"feishu_webhook"`
	FeishuSecret       string   `json:"feishu_secret"`
	AuthToken          string   `json:"auth_token"`
}

var interfaceNamePattern = regexp.MustCompile(`^[a-zA-Z0-9_.:-]{1,15}$`)
var pingLatencyPattern = regexp.MustCompile(`time[=<]([0-9.]+)\s*ms`)

func main() {
	logger := log.New(os.Stdout, "wan-failover: ", log.LstdFlags|log.LUTC)
	cfgPath := configPath()
	cfg, err := loadConfig(cfgPath)
	if err != nil {
		logger.Fatalf("load config: %v", err)
	}
	if cfg.AuthToken == "" {
		token, err := randomToken()
		if err != nil {
			logger.Fatalf("create API token: %v", err)
		}
		cfg.AuthToken = token
		if err := saveConfig(cfgPath, cfg); err != nil {
			logger.Fatalf("save initial config: %v", err)
		}
		logger.Printf("Initial API token (save it securely): %s", token)
	}

	app := &App{
		cfg:     cfg,
		cfgPath: cfgPath,
		logger:  logger,
		state: State{
			Logs:              make([]LogEntry, 0, maxLogEntries),
			WANs:              initialWANStatuses(cfg.WANs),
			ProbeInterval:     cfg.ProbeInterval,
			FailureThreshold:  cfg.FailureThreshold,
			RecoveryThreshold: cfg.RecoveryThreshold,
			IPv6SyncEnabled:   cfg.SyncIPv6,
		},
	}
	app.addLog("info", "多出口守护进程启动")
	if cfg.RoutingEnabled {
		if err := app.ensurePolicyRoutes(); err != nil {
			app.addLog("error", "策略路由初始化失败: "+err.Error())
		}
		app.syncCurrentIPv6Route("服务启动时同步")
	} else {
		app.addLog("warn", "只读模式：路由管理未启用；服务不会修改系统路由，请在网页核对线路后明确启用故障转移")
		if len(cfg.WANs) == 0 {
			app.addLog("warn", "未发现带网关的 IPv4 默认出口；请在网页手动添加线路")
		}
	}
	app.refreshDefaultRoute()
	go app.monitor()
	go app.refreshPublicIPs()
	go func() {
		_ = app.notify("系统启动初始化", "服务已启动并完成初始路由检查", 0)
	}()

	mux := http.NewServeMux()
	mux.HandleFunc("/", app.handleDashboard)
	mux.HandleFunc("/api/state", app.auth(app.handleState))
	mux.HandleFunc("/api/config", app.auth(app.handleConfig))
	mux.HandleFunc("/api/discover", app.auth(app.handleDiscover))
	mux.HandleFunc("/api/probe", app.auth(app.handleProbe))
	mux.HandleFunc("/api/switch", app.auth(app.handleSwitch))
	mux.HandleFunc("/api/test-notify", app.auth(app.handleTestNotify))

	port := os.Getenv("WAN_FAILOVER_PORT")
	if port == "" {
		port = defaultPort
	}
	portNumber, err := strconv.Atoi(port)
	if err != nil || portNumber < 1 || portNumber > 65535 {
		logger.Fatalf("invalid WAN_FAILOVER_PORT %q", port)
	}
	addr := os.Getenv("WAN_FAILOVER_LISTEN")
	if addr == "" {
		addr = "0.0.0.0:" + port
	} else if !strings.Contains(addr, ":") {
		addr += ":" + port
	}
	server := &http.Server{
		Addr:              addr,
		Handler:           securityHeaders(mux),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       10 * time.Second,
		WriteTimeout:      30 * time.Second,
		IdleTimeout:       60 * time.Second,
	}
	logger.Printf("Web 管理界面监听于 %s；配置文件: %s", addr, cfgPath)
	if err := server.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		logger.Fatalf("HTTP server: %v", err)
	}
}

func configPath() string {
	if dir := os.Getenv("TRIM_PKGVAR"); dir != "" {
		return filepath.Join(dir, "config.json")
	}
	return filepath.Join(".", "data", "config.json")
}

func defaultProbeTargets() []ProbeTarget {
	return []ProbeTarget{
		{Host: "223.5.5.5", Port: 53},
		{Host: "119.29.29.29", Port: 53},
		{Host: "114.114.114.114", Port: 53},
	}
}

func defaultConfig() Config {
	return Config{
		RoutingEnabled: true,
		WANs: []WANConfig{
			{
				Name: "无线中继联通", Interface: "wlp4s0", Gateway: "192.168.1.1",
				Priority: 1, Enabled: true, ProbeMode: "both", ProbeProtocol: "tcp",
				ProbeTargets: defaultProbeTargets(),
			},
			{
				Name: "主宽带电信", Interface: "enp6s18", Gateway: "10.8.8.1",
				Priority: 2, Enabled: true, ProbeMode: "both", ProbeProtocol: "tcp",
				ProbeTargets: defaultProbeTargets(),
			},
		},
		ProbeInterval:     15,
		FailureThreshold:  2,
		RecoveryThreshold: 2,
		SyncIPv6:          false,
		PolicyPorts:       []int{41641},
	}
}

func loadConfig(path string) (Config, error) {
	cfg := defaultConfig()
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		cfg, err = discoverInitialConfig()
		if err != nil {
			return Config{}, fmt.Errorf("discover initial network configuration: %w", err)
		}
		if err := saveConfig(path, cfg); err != nil {
			return Config{}, err
		}
		return cfg, nil
	}
	if err != nil {
		return Config{}, err
	}

	var fields map[string]json.RawMessage
	if err := json.Unmarshal(data, &fields); err != nil {
		return Config{}, fmt.Errorf("decode %s: %w", path, err)
	}
	if _, hasWANList := fields["wans"]; !hasWANList &&
		(fields["primary_interface"] != nil || fields["backup_interface"] != nil) {
		var legacy legacyConfig
		if err := json.Unmarshal(data, &legacy); err != nil {
			return Config{}, fmt.Errorf("decode legacy config %s: %w", path, err)
		}
		cfg = migrateLegacyConfig(legacy)
		cfg.RoutingEnabled = false
		if err := validateConfig(cfg); err != nil {
			return Config{}, fmt.Errorf("invalid migrated config in %s: %w", path, err)
		}
		if err := saveConfig(path, cfg); err != nil {
			return Config{}, fmt.Errorf("save migrated config: %w", err)
		}
		return cfg, nil
	}
	if err := json.Unmarshal(data, &cfg); err != nil {
		return Config{}, fmt.Errorf("decode %s: %w", path, err)
	}
	_, hasRoutingEnabled := fields["routing_enabled"]
	if !hasRoutingEnabled {
		cfg.RoutingEnabled = false
	}
	if err := validateConfig(cfg); err != nil {
		return Config{}, fmt.Errorf("invalid config in %s: %w", path, err)
	}
	if !hasRoutingEnabled {
		if err := saveConfig(path, cfg); err != nil {
			return Config{}, fmt.Errorf("save read-only routing default: %w", err)
		}
	}
	return cfg, nil
}

type discoveredDefaultRoute struct {
	Device  string `json:"dev"`
	Gateway string `json:"gateway"`
	Metric  int    `json:"metric"`
}

func discoverInitialConfig() (Config, error) {
	wans, err := discoverDefaultWANs()
	if err != nil {
		return Config{}, err
	}
	cfg := defaultConfig()
	cfg.RoutingEnabled = false
	cfg.WANs = wans
	return cfg, nil
}

func discoverDefaultWANs() ([]WANConfig, error) {
	output, err := exec.Command("ip", "-j", "-4", "route", "show", "default").Output()
	if err != nil {
		return nil, fmt.Errorf("read current IPv4 default routes: %w", err)
	}
	routes, err := parseDefaultRoutes(output)
	if err != nil {
		return nil, err
	}
	return discoveredWANConfigs(routes), nil
}

func parseDefaultRoutes(data []byte) ([]discoveredDefaultRoute, error) {
	var routes []discoveredDefaultRoute
	if err := json.Unmarshal(data, &routes); err != nil {
		return nil, fmt.Errorf("parse current IPv4 default routes: %w", err)
	}
	sort.SliceStable(routes, func(i, j int) bool {
		return routes[i].Metric < routes[j].Metric
	})
	seen := make(map[string]bool, len(routes))
	discovered := make([]discoveredDefaultRoute, 0, len(routes))
	for _, route := range routes {
		if !interfaceNamePattern.MatchString(route.Device) || net.ParseIP(route.Gateway) == nil || seen[route.Device] {
			continue
		}
		seen[route.Device] = true
		discovered = append(discovered, route)
		if len(discovered) == maxWANs {
			break
		}
	}
	return discovered, nil
}

func discoveredWANConfigs(routes []discoveredDefaultRoute) []WANConfig {
	wans := make([]WANConfig, 0, len(routes))
	for i, route := range routes {
		name := "发现出口 " + route.Device
		if i == 0 {
			name = "当前默认出口 " + route.Device
		}
		wans = append(wans, WANConfig{
			Name: name, Interface: route.Device, Gateway: route.Gateway,
			Priority: i + 1, Enabled: true, ProbeMode: "both",
			ProbeProtocol: "tcp", ProbeTargets: defaultProbeTargets(),
		})
	}
	return wans
}

func migrateLegacyConfig(old legacyConfig) Config {
	cfg := defaultConfig()
	if old.ProbeInterval > 0 {
		cfg.ProbeInterval = old.ProbeInterval
	}
	if old.FailureThreshold > 0 {
		cfg.FailureThreshold = old.FailureThreshold
	}
	if old.RecoveryThreshold > 0 {
		cfg.RecoveryThreshold = old.RecoveryThreshold
	}
	if old.PolicyPorts != nil {
		cfg.PolicyPorts = old.PolicyPorts
	}
	if old.PolicyDestinations != nil {
		cfg.PolicyDestinations = old.PolicyDestinations
	}
	cfg.WeComEnabled, cfg.WeComWebhook = old.WeComEnabled, old.WeComWebhook
	cfg.FeishuEnabled, cfg.FeishuWebhook, cfg.FeishuSecret = old.FeishuEnabled, old.FeishuWebhook, old.FeishuSecret
	cfg.AuthToken = old.AuthToken
	targets := defaultProbeTargets()
	if len(old.ProbeTargets) > 0 {
		targets = make([]ProbeTarget, 0, len(old.ProbeTargets))
		for _, host := range old.ProbeTargets {
			targets = append(targets, ProbeTarget{Host: host, Port: 53})
		}
	}
	cfg.WANs = []WANConfig{
		{
			Name: "主出口", Interface: old.PrimaryInterface, Gateway: old.PrimaryGateway,
			Priority: 1, Enabled: true, ProbeMode: "internet", ProbeProtocol: "icmp", ProbeTargets: targets,
		},
		{
			Name: "备用出口", Interface: old.BackupInterface, Gateway: old.BackupGateway,
			Priority: 2, Enabled: true, ProbeMode: "internet", ProbeProtocol: "icmp", ProbeTargets: targets,
		},
	}
	return cfg
}

func saveConfig(path string, cfg Config) error {
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return err
	}
	data, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, append(data, '\n'), 0600); err != nil {
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}

func randomToken() (string, error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}

func validateConfig(c Config) error {
	if len(c.WANs) > maxWANs || (c.RoutingEnabled && len(c.WANs) == 0) {
		return fmt.Errorf("WAN 出口数量须为 1 到 %d", maxWANs)
	}
	interfaces := make(map[string]bool, len(c.WANs))
	priorities := make(map[int]bool, len(c.WANs))
	hasEnabled := false
	for i, wan := range c.WANs {
		if strings.TrimSpace(wan.Name) == "" || len(wan.Name) > 64 {
			return fmt.Errorf("第 %d 条线路名称不能为空且不能超过 64 字节", i+1)
		}
		if !interfaceNamePattern.MatchString(wan.Interface) {
			return fmt.Errorf("第 %d 条线路网卡名称格式无效", i+1)
		}
		if interfaces[wan.Interface] {
			return fmt.Errorf("网卡 %q 被重复配置", wan.Interface)
		}
		interfaces[wan.Interface] = true
		hasEnabled = hasEnabled || wan.Enabled
		if net.ParseIP(wan.Gateway) == nil {
			return fmt.Errorf("线路 %q 的网关必须为 IP 地址", wan.Name)
		}
		if wan.Priority < 1 || wan.Priority > 1000000 {
			return fmt.Errorf("线路 %q 的优先级必须在 1 到 1000000 之间", wan.Name)
		}
		if priorities[wan.Priority] {
			return fmt.Errorf("优先级 %d 重复，请为每条线路设置唯一优先级", wan.Priority)
		}
		priorities[wan.Priority] = true
		if wan.ProbeMode != "gateway" && wan.ProbeMode != "internet" && wan.ProbeMode != "both" {
			return fmt.Errorf("线路 %q 的探测模式无效", wan.Name)
		}
		if wan.ProbeProtocol != "tcp" && wan.ProbeProtocol != "icmp" {
			return fmt.Errorf("线路 %q 的探测协议须为 tcp 或 icmp", wan.Name)
		}
		if wan.ProbeMode != "gateway" && (len(wan.ProbeTargets) == 0 || len(wan.ProbeTargets) > 10) {
			return fmt.Errorf("线路 %q 的外网探测目标须为 1 到 10 个", wan.Name)
		}
		if len(wan.ProbeTargets) > 10 {
			return fmt.Errorf("线路 %q 的探测目标不能超过 10 个", wan.Name)
		}
		for _, target := range wan.ProbeTargets {
			if net.ParseIP(target.Host) == nil {
				return fmt.Errorf("线路 %q 的探测目标必须是 IP 地址: %q", wan.Name, target.Host)
			}
			if target.Port < 1 || target.Port > 65535 {
				return fmt.Errorf("线路 %q 的探测端口无效: %d", wan.Name, target.Port)
			}
		}
	}
	if c.RoutingEnabled && !hasEnabled {
		return errors.New("启用故障转移时至少需要启用一条 WAN 出口")
	}
	if c.ProbeInterval < 3 || c.ProbeInterval > 3600 {
		return errors.New("探测间隔必须在 3 到 3600 秒之间")
	}
	if c.FailureThreshold < 1 || c.FailureThreshold > 10 || c.RecoveryThreshold < 1 || c.RecoveryThreshold > 10 {
		return errors.New("防抖阈值必须在 1 到 10 之间")
	}
	for _, port := range c.PolicyPorts {
		if port < 1 || port > 65535 {
			return fmt.Errorf("无效策略端口: %d", port)
		}
	}
	if len(c.PolicyPorts) > 32 || len(c.PolicyDestinations) > 32 {
		return errors.New("策略规则数量不能超过 32")
	}
	for _, dst := range c.PolicyDestinations {
		if net.ParseIP(dst) == nil {
			if _, _, err := net.ParseCIDR(dst); err != nil {
				return fmt.Errorf("无效策略目标: %q", dst)
			}
		}
	}
	for name, hook := range map[string]string{"企业微信": c.WeComWebhook, "飞书": c.FeishuWebhook} {
		if hook == "" {
			continue
		}
		u, err := url.ParseRequestURI(hook)
		if err != nil || u.Scheme != "https" || u.Host == "" {
			return fmt.Errorf("%s Webhook 必须是有效的 HTTPS URL", name)
		}
	}
	if c.WeComEnabled && c.WeComWebhook == "" {
		return errors.New("已启用企业微信通知，但未填写 Webhook")
	}
	if c.FeishuEnabled && c.FeishuWebhook == "" {
		return errors.New("已启用飞书通知，但未填写 Webhook")
	}
	return nil
}

func initialWANStatuses(wans []WANConfig) []WANStatus {
	statuses := make([]WANStatus, 0, len(wans))
	for _, wan := range sortedWANs(wans) {
		statuses = append(statuses, WANStatus{
			Name: wan.Name, Interface: wan.Interface, Gateway: wan.Gateway,
			Priority: wan.Priority, Enabled: wan.Enabled,
			Addresses: interfaceAddresses(wan.Interface),
		})
	}
	return statuses
}

func sortedWANs(wans []WANConfig) []WANConfig {
	sorted := append([]WANConfig(nil), wans...)
	sort.SliceStable(sorted, func(i, j int) bool {
		return sorted[i].Priority < sorted[j].Priority
	})
	return sorted
}

func interfaceAddresses(name string) []string {
	ifi, err := net.InterfaceByName(name)
	if err != nil {
		return []string{}
	}
	addrs, err := ifi.Addrs()
	if err != nil {
		return []string{}
	}
	out := make([]string, 0, len(addrs))
	for _, addr := range addrs {
		out = append(out, addr.String())
	}
	return out
}

func (a *App) auth(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		token := strings.TrimSpace(strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "))
		a.mu.RLock()
		want := a.cfg.AuthToken
		a.mu.RUnlock()
		if token == "" || !hmac.Equal([]byte(token), []byte(want)) {
			writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "未授权：请在页面输入服务启动日志中的 API Token"})
			return
		}
		next(w, r)
	}
}

func securityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("X-Frame-Options", "DENY")
		w.Header().Set("Referrer-Policy", "no-referrer")
		w.Header().Set("Content-Security-Policy", "default-src 'self'; style-src 'self' 'unsafe-inline'; script-src 'self' 'unsafe-inline'; connect-src 'self'")
		next.ServeHTTP(w, r)
	})
}

func (a *App) handleDashboard(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/" {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_, _ = io.WriteString(w, dashboardHTML)
}

func (a *App) handleState(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		methodNotAllowed(w)
		return
	}
	a.mu.RLock()
	state := a.state
	state.Logs = append([]LogEntry(nil), a.state.Logs...)
	state.WANs = append([]WANStatus(nil), a.state.WANs...)
	for i := range state.WANs {
		state.WANs[i].Addresses = append([]string(nil), state.WANs[i].Addresses...)
	}
	state.ProbeInterval = a.cfg.ProbeInterval
	state.FailureThreshold = a.cfg.FailureThreshold
	state.RecoveryThreshold = a.cfg.RecoveryThreshold
	state.IPv6SyncEnabled = a.cfg.SyncIPv6
	a.mu.RUnlock()
	writeJSON(w, http.StatusOK, state)
}

func (a *App) handleConfig(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		a.mu.RLock()
		cfg := a.cfg
		a.mu.RUnlock()
		cfg.AuthToken = ""
		writeJSON(w, http.StatusOK, cfg)
	case http.MethodPut:
		var incoming Config
		if err := decodeJSON(w, r, &incoming); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
		a.switchMu.Lock()
		defer a.switchMu.Unlock()
		a.mu.RLock()
		incoming.AuthToken = a.cfg.AuthToken
		a.mu.RUnlock()
		if err := validateConfig(incoming); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
		if err := saveConfig(a.cfgPath, incoming); err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "保存配置失败: " + err.Error()})
			return
		}
		a.mu.Lock()
		a.cfg = incoming
		a.state.WANs = initialWANStatuses(incoming.WANs)
		a.state.ProbeInterval = incoming.ProbeInterval
		a.state.FailureThreshold = incoming.FailureThreshold
		a.state.RecoveryThreshold = incoming.RecoveryThreshold
		a.state.IPv6SyncEnabled = incoming.SyncIPv6
		if !incoming.SyncIPv6 {
			a.state.IPv6Synced = false
			a.state.IPv6Gateway = ""
			a.state.IPv6SyncError = ""
		}
		a.mu.Unlock()
		if incoming.RoutingEnabled && incoming.SyncIPv6 {
			a.syncCurrentIPv6RouteLocked("配置更新时同步")
		}
		if incoming.RoutingEnabled {
			if err := a.ensurePolicyRoutes(); err != nil {
				a.addLog("error", "配置已保存，但更新策略路由失败: "+err.Error())
				writeJSON(w, http.StatusBadGateway, map[string]string{"error": "配置已保存，但更新策略路由失败: " + err.Error()})
				return
			}
		}
		if incoming.RoutingEnabled {
			a.addLog("info", "多出口配置已保存；自动路由管理已启用")
		} else {
			a.addLog("info", "配置已保存；只读探测模式保持启用，未修改系统路由")
		}
		writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
	default:
		methodNotAllowed(w)
	}
}

func (a *App) handleDiscover(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		methodNotAllowed(w)
		return
	}
	a.switchMu.Lock()
	defer a.switchMu.Unlock()

	wans, err := discoverDefaultWANs()
	if err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]string{"error": "只读发现网络失败: " + err.Error()})
		return
	}
	if len(wans) == 0 {
		writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": "未发现带网关的 IPv4 默认出口；现有配置未更改"})
		return
	}
	a.mu.RLock()
	cfg := a.cfg
	a.mu.RUnlock()
	cfg.WANs = wans
	cfg.RoutingEnabled = false
	if err := validateConfig(cfg); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "发现结果无法保存: " + err.Error()})
		return
	}
	if err := saveConfig(a.cfgPath, cfg); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "保存发现结果失败: " + err.Error()})
		return
	}
	a.mu.Lock()
	a.cfg = cfg
	a.state.WANs = initialWANStatuses(cfg.WANs)
	a.mu.Unlock()
	a.addLog("warn", "已只读重新发现 IPv4 默认出口；自动路由管理已关闭，现有系统路由未修改")
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "wans": cfg.WANs, "routing_enabled": false})
}

func (a *App) handleProbe(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		methodNotAllowed(w)
		return
	}
	a.refreshDefaultRoute()
	statuses := a.probeAll()
	a.updateHealth(statuses)
	a.scheduleBestWAN("立即探测后自动调度")
	a.mu.RLock()
	statuses = append([]WANStatus(nil), a.state.WANs...)
	a.mu.RUnlock()
	writeJSON(w, http.StatusOK, map[string][]WANStatus{"wans": statuses})
}

func (a *App) handleSwitch(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		methodNotAllowed(w)
		return
	}
	var req struct {
		Interface string `json:"interface"`
	}
	if err := decodeJSON(w, r, &req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "请求需要有效的 interface"})
		return
	}
	a.mu.RLock()
	routingEnabled := a.cfg.RoutingEnabled
	var selected *WANConfig
	for i := range a.cfg.WANs {
		if a.cfg.WANs[i].Interface == req.Interface && a.cfg.WANs[i].Enabled {
			wan := a.cfg.WANs[i]
			selected = &wan
			break
		}
	}
	a.mu.RUnlock()
	if !routingEnabled {
		writeJSON(w, http.StatusConflict, map[string]string{"error": "当前为只读探测模式；请先在配置中明确启用故障转移"})
		return
	}
	if selected == nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "目标线路不存在或已禁用"})
		return
	}
	if err := a.switchWAN(*selected, "管理员手动切换"); err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (a *App) handleTestNotify(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		methodNotAllowed(w)
		return
	}
	a.mu.RLock()
	enabled := a.cfg.WeComEnabled || a.cfg.FeishuEnabled
	a.mu.RUnlock()
	if !enabled {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "请先启用至少一个 Webhook 通知渠道"})
		return
	}
	if err := a.notify("Webhook 测试通知", "这是来自 fnOS-WAN-Failover 的测试消息", 0); err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (a *App) monitor() {
	for {
		started := time.Now()
		a.refreshDefaultRoute()
		a.updateHealth(a.probeAll())
		a.scheduleBestWAN("健康探测与优先级调度")
		a.mu.RLock()
		interval := a.cfg.ProbeInterval
		a.mu.RUnlock()
		if wait := time.Duration(interval)*time.Second - time.Since(started); wait > 0 {
			time.Sleep(wait)
		}
	}
}

func (a *App) probeAll() []WANStatus {
	a.mu.RLock()
	wans := sortedWANs(a.cfg.WANs)
	a.mu.RUnlock()
	results := make([]WANStatus, len(wans))
	var wg sync.WaitGroup
	for i, wan := range wans {
		if !wan.Enabled {
			results[i] = WANStatus{
				Name: wan.Name, Interface: wan.Interface, Gateway: wan.Gateway,
				Priority: wan.Priority, Enabled: false, Addresses: interfaceAddresses(wan.Interface),
				Error: "线路已禁用",
			}
			continue
		}
		wg.Add(1)
		go func(i int, wan WANConfig) {
			defer wg.Done()
			results[i] = probeWAN(wan)
		}(i, wan)
	}
	wg.Wait()
	return results
}

func probeWAN(wan WANConfig) WANStatus {
	status := WANStatus{
		Name: wan.Name, Interface: wan.Interface, Gateway: wan.Gateway,
		Priority: wan.Priority, Enabled: wan.Enabled,
		Addresses: interfaceAddresses(wan.Interface),
	}
	ifi, err := net.InterfaceByName(wan.Interface)
	if err != nil {
		status.Error = "读取网卡失败: " + err.Error()
		return status
	}
	if ifi.Flags&net.FlagUp == 0 {
		status.Error = "网卡未启用"
		return status
	}

	var gatewayLatency float64
	if wan.ProbeMode == "gateway" || wan.ProbeMode == "both" {
		gatewayLatency, err = pingInterface(wan.Interface, wan.Gateway)
		if err != nil {
			status.Error = "网关不可达: " + err.Error()
			return status
		}
		if wan.ProbeMode == "gateway" {
			status.Online, status.LatencyMS = true, gatewayLatency
			return status
		}
	}
	internetLatency, err := probeInternet(wan)
	if err != nil {
		status.Error = "外网探测失败: " + err.Error()
		return status
	}
	status.Online = true
	status.LatencyMS = gatewayLatency + internetLatency
	return status
}

func pingInterface(iface, target string) (float64, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	return pingWithContext(ctx, iface, target)
}

func pingWithContext(ctx context.Context, iface, target string) (float64, error) {
	started := time.Now()
	output, err := exec.CommandContext(ctx, "ping", "-n", "-c", "1", "-W", "2", "-I", iface, target).CombinedOutput()
	if err != nil {
		return 0, fmt.Errorf("%w: %s", err, truncate(strings.TrimSpace(string(output)), 160))
	}
	latency := float64(time.Since(started).Microseconds()) / 1000
	if match := pingLatencyPattern.FindSubmatch(output); len(match) == 2 {
		if parsed, parseErr := strconv.ParseFloat(string(match[1]), 64); parseErr == nil {
			latency = parsed
		}
	}
	return latency, nil
}

func probeInternet(wan WANConfig) (float64, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	type result struct {
		latency float64
		err     error
	}
	results := make(chan result, len(wan.ProbeTargets))
	for _, target := range wan.ProbeTargets {
		target := target
		go func() {
			if wan.ProbeProtocol == "icmp" {
				latency, err := pingWithContext(ctx, wan.Interface, target.Host)
				results <- result{latency: latency, err: err}
				return
			}
			started := time.Now()
			dialer := net.Dialer{
				Timeout: 2500 * time.Millisecond,
				Control: bindDeviceControl(wan.Interface),
			}
			conn, err := dialer.DialContext(ctx, "tcp", net.JoinHostPort(target.Host, strconv.Itoa(target.Port)))
			if err != nil {
				results <- result{err: err}
				return
			}
			_ = conn.Close()
			results <- result{latency: float64(time.Since(started).Microseconds()) / 1000}
		}()
	}
	var firstError error
	for range wan.ProbeTargets {
		result := <-results
		if result.err == nil {
			cancel()
			return result.latency, nil
		}
		if firstError == nil {
			firstError = result.err
		}
	}
	return 0, fmt.Errorf("所有 %d 个目标均不可达: %w", len(wan.ProbeTargets), firstError)
}

func (a *App) updateHealth(probes []WANStatus) {
	a.mu.Lock()
	defer a.mu.Unlock()
	previous := make(map[string]WANStatus, len(a.state.WANs))
	for _, status := range a.state.WANs {
		previous[status.Interface] = status
	}
	updated := make([]WANStatus, 0, len(probes))
	for _, probe := range probes {
		if !probe.Enabled {
			updated = append(updated, probe)
			continue
		}
		old := previous[probe.Interface]
		if probe.Online {
			probe.FailureCount = 0
			probe.SuccessCount = old.SuccessCount + 1
			if probe.SuccessCount > a.cfg.RecoveryThreshold {
				probe.SuccessCount = a.cfg.RecoveryThreshold
			}
			probe.Healthy = old.Healthy || probe.SuccessCount >= a.cfg.RecoveryThreshold
		} else {
			probe.SuccessCount = 0
			probe.FailureCount = old.FailureCount + 1
			if probe.FailureCount > a.cfg.FailureThreshold {
				probe.FailureCount = a.cfg.FailureThreshold
			}
			probe.Healthy = old.Healthy && probe.FailureCount < a.cfg.FailureThreshold
		}
		updated = append(updated, probe)
	}
	a.state.WANs = updated
	a.state.LastProbe = time.Now().UTC()
}

func (a *App) scheduleBestWAN(reason string) {
	a.mu.RLock()
	if !a.cfg.RoutingEnabled {
		a.mu.RUnlock()
		return
	}
	wans := sortedWANs(a.cfg.WANs)
	statusByInterface := make(map[string]WANStatus, len(a.state.WANs))
	for _, status := range a.state.WANs {
		statusByInterface[status.Interface] = status
	}
	currentInterface, currentGateway := a.state.DefaultDevice, a.state.DefaultVia
	syncIPv6 := a.cfg.SyncIPv6
	a.mu.RUnlock()
	best, ok := bestHealthyWAN(wans, statusByInterface)
	if !syncIPv6 && (!ok || (best.Interface == currentInterface && best.Gateway == currentGateway)) {
		return
	}
	if !ok {
		a.syncCurrentIPv6Route("保持当前 IPv4 出口")
		return
	}
	if best.Interface == currentInterface && best.Gateway == currentGateway {
		a.syncCurrentIPv6Route("保持当前 IPv4 出口")
		return
	}
	if best.Interface == currentInterface {
		reason = "当前出口配置变更"
	}
	if err := a.switchWAN(best, reason); err != nil {
		a.addLog("error", "自动切换失败: "+err.Error())
	}
}

func bestHealthyWAN(wans []WANConfig, statuses map[string]WANStatus) (WANConfig, bool) {
	for _, wan := range sortedWANs(wans) {
		if status, ok := statuses[wan.Interface]; wan.Enabled && ok && status.Healthy {
			return wan, true
		}
	}
	return WANConfig{}, false
}

type ipv6SyncResult struct {
	synced  bool
	gateway string
	detail  string
}

func (a *App) syncCurrentIPv6Route(reason string) {
	a.mu.RLock()
	enabled := a.cfg.RoutingEnabled && a.cfg.SyncIPv6
	a.mu.RUnlock()
	if !enabled {
		return
	}
	a.switchMu.Lock()
	defer a.switchMu.Unlock()
	a.syncCurrentIPv6RouteLocked(reason)
}

func (a *App) syncCurrentIPv6RouteLocked(reason string) {
	a.mu.RLock()
	if !a.cfg.RoutingEnabled || !a.cfg.SyncIPv6 {
		a.mu.RUnlock()
		return
	}
	currentInterface := a.state.DefaultDevice
	var current *WANConfig
	for i := range a.cfg.WANs {
		if a.cfg.WANs[i].Interface == currentInterface && a.cfg.WANs[i].Enabled {
			wan := a.cfg.WANs[i]
			current = &wan
			break
		}
	}
	a.mu.RUnlock()
	if current == nil {
		a.recordIPv6Sync(ipv6SyncResult{
			detail: fmt.Sprintf("当前 IPv4 出口 %q 未匹配到已启用 WAN；未修改 IPv6 路由", currentInterface),
		}, reason, true)
		return
	}
	a.recordIPv6Sync(syncIPv6DefaultRoute(*current), reason, true)
}

func syncIPv6DefaultRoute(wan WANConfig) ipv6SyncResult {
	output, err := exec.Command("ip", "-6", "route", "show", "default").CombinedOutput()
	if err != nil {
		return ipv6SyncResult{detail: fmt.Sprintf("读取 IPv6 默认路由失败: %v: %s", err, truncate(strings.TrimSpace(string(output)), 160))}
	}
	gateway, metric, ok := ipv6DefaultGatewayForInterface(string(output), wan.Interface)
	if !ok {
		return ipv6SyncResult{
			detail: fmt.Sprintf("接口 %s 未找到带 IPv6 网关的默认路由/RA；跳过同步，未修改现有路由", wan.Interface),
		}
	}
	if metric == 5 {
		return ipv6SyncResult{
			synced: true, gateway: gateway,
			detail: fmt.Sprintf("已同步 via %s dev %s metric 5", gateway, wan.Interface),
		}
	}
	output, err = exec.Command("ip", "-6", "route", "replace", "default", "via", gateway, "dev", wan.Interface, "metric", "5").CombinedOutput()
	if err != nil {
		return ipv6SyncResult{
			gateway: gateway,
			detail:  fmt.Sprintf("IPv6 路由切换失败: %v: %s；原路由保留", err, truncate(strings.TrimSpace(string(output)), 160)),
		}
	}
	return ipv6SyncResult{
		synced: true, gateway: gateway,
		detail: fmt.Sprintf("已同步 via %s dev %s metric 5", gateway, wan.Interface),
	}
}

func ipv6DefaultGatewayForInterface(routes, iface string) (string, int, bool) {
	bestGateway, bestMetric, found := "", 0, false
	for _, line := range strings.Split(routes, "\n") {
		fields := strings.Fields(line)
		if len(fields) == 0 || fields[0] != "default" {
			continue
		}
		var gateway, dev string
		metric := 0
		for i := 1; i < len(fields)-1; i++ {
			switch fields[i] {
			case "via":
				gateway = fields[i+1]
			case "dev":
				dev = fields[i+1]
			case "metric":
				if value, err := strconv.Atoi(fields[i+1]); err == nil {
					metric = value
				}
			}
		}
		ip := net.ParseIP(gateway)
		if dev != iface || ip == nil || ip.To4() != nil {
			continue
		}
		if !found || metric < bestMetric {
			bestGateway, bestMetric, found = gateway, metric, true
		}
	}
	return bestGateway, bestMetric, found
}

func (a *App) recordIPv6Sync(result ipv6SyncResult, reason string, logChanges bool) {
	a.mu.Lock()
	changed := a.state.IPv6Synced != result.synced ||
		a.state.IPv6Gateway != result.gateway ||
		a.state.IPv6SyncError != result.detail
	a.state.IPv6SyncEnabled = a.cfg.SyncIPv6
	a.state.IPv6Synced = result.synced
	a.state.IPv6Gateway = result.gateway
	a.state.IPv6SyncError = ""
	if !result.synced {
		a.state.IPv6SyncError = result.detail
	}
	a.mu.Unlock()
	if logChanges && changed {
		level := "info"
		if !result.synced {
			level = "warn"
		}
		a.addLog(level, fmt.Sprintf("IPv6 同步（%s）：%s", reason, result.detail))
	}
}

func (a *App) switchWAN(wan WANConfig, reason string) error {
	a.switchMu.Lock()
	defer a.switchMu.Unlock()
	a.mu.RLock()
	if !a.cfg.RoutingEnabled {
		a.mu.RUnlock()
		return errors.New("当前为只读探测模式，未启用路由管理")
	}
	var configured *WANConfig
	for i := range a.cfg.WANs {
		if a.cfg.WANs[i].Interface == wan.Interface && a.cfg.WANs[i].Enabled {
			current := a.cfg.WANs[i]
			configured = &current
			break
		}
	}
	a.mu.RUnlock()
	if configured == nil {
		return errors.New("不能切换到不存在或已禁用的 WAN 线路")
	}
	wan = *configured
	start := time.Now()
	cmd := exec.Command("ip", "route", "replace", "default", "via", wan.Gateway, "dev", wan.Interface)
	if output, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("切换到 %s 失败: %w: %s", wan.Name, err, strings.TrimSpace(string(output)))
	}
	elapsed := time.Since(start).Milliseconds()
	a.mu.Lock()
	a.state.CurrentWANName = wan.Name
	a.state.DefaultDevice, a.state.DefaultVia = wan.Interface, wan.Gateway
	a.state.LastSwitchMS = elapsed
	syncIPv6 := a.cfg.SyncIPv6
	a.mu.Unlock()
	ipv6Note := ""
	if syncIPv6 {
		result := syncIPv6DefaultRoute(wan)
		a.recordIPv6Sync(result, reason, false)
		ipv6Note = "；IPv6同步：" + result.detail
	}
	a.addLog("warn", fmt.Sprintf("已切换至 %s (%s via %s)，耗时 %dms；原因：%s%s", wan.Name, wan.Interface, wan.Gateway, elapsed, reason, ipv6Note))
	if err := a.ensurePolicyRoutes(); err != nil {
		a.addLog("error", "策略路由检查失败: "+err.Error())
	}
	go func() {
		if err := a.notify("出口切换："+wan.Name, reason, elapsed); err != nil {
			a.addLog("error", "Webhook 通知失败: "+err.Error())
		}
	}()
	return nil
}

func (a *App) refreshDefaultRoute() {
	a.switchMu.Lock()
	defer a.switchMu.Unlock()
	output, err := exec.Command("ip", "-j", "route", "show", "default").Output()
	if err != nil {
		a.addLog("error", "读取默认路由失败: "+err.Error())
		return
	}
	var routes []struct {
		Dev string `json:"dev"`
		Via string `json:"gateway"`
	}
	if err := json.Unmarshal(output, &routes); err != nil {
		a.addLog("error", "解析默认路由失败: "+err.Error())
		return
	}
	if len(routes) == 0 {
		a.mu.Lock()
		a.state.CurrentWANName = ""
		a.state.DefaultDevice, a.state.DefaultVia = "", ""
		a.mu.Unlock()
		return
	}
	a.mu.Lock()
	a.state.DefaultDevice, a.state.DefaultVia = routes[0].Dev, routes[0].Via
	a.state.CurrentWANName = ""
	for _, wan := range a.cfg.WANs {
		if wan.Interface == routes[0].Dev {
			a.state.CurrentWANName = wan.Name
			break
		}
	}
	if a.state.CurrentWANName == "" && routes[0].Dev != "" {
		a.state.CurrentWANName = "未配置线路"
	}
	a.mu.Unlock()
}

func (a *App) ensurePolicyRoutes() error {
	a.mu.RLock()
	cfg := a.cfg
	a.mu.RUnlock()
	if !cfg.RoutingEnabled {
		return nil
	}
	fallback, ok := lowestPriorityFallback(cfg.WANs)
	if !ok {
		return errors.New("没有启用的 WAN，无法配置策略路由表 100")
	}
	output, err := exec.Command("ip", "-o", "rule", "show").CombinedOutput()
	if err != nil {
		return fmt.Errorf("读取 ip rule: %w: %s", err, strings.TrimSpace(string(output)))
	}
	existing := string(output)
	var errs []string
	for _, port := range cfg.PolicyPorts {
		rule := fmt.Sprintf("ipproto udp sport %d lookup %s", port, defaultTable)
		if !strings.Contains(existing, rule) {
			out, err := exec.Command("ip", "rule", "add", "ipproto", "udp", "sport", strconv.Itoa(port), "lookup", defaultTable).CombinedOutput()
			if err != nil {
				errs = append(errs, fmt.Sprintf("添加端口 %d 规则: %v: %s", port, err, strings.TrimSpace(string(out))))
			} else {
				existing += "\n" + rule
			}
		}
	}
	for _, dst := range cfg.PolicyDestinations {
		rule := "to " + dst + " lookup " + defaultTable
		if !strings.Contains(existing, rule) {
			output, runErr := exec.Command("ip", "rule", "add", "to", dst, "lookup", defaultTable).CombinedOutput()
			if runErr != nil {
				errs = append(errs, fmt.Sprintf("添加目标 %s 规则: %v: %s", dst, runErr, strings.TrimSpace(string(output))))
			} else {
				existing += "\n" + rule
			}
		}
	}
	if out, err := exec.Command("ip", "route", "replace", "default", "via", fallback.Gateway, "dev", fallback.Interface, "table", defaultTable).CombinedOutput(); err != nil {
		errs = append(errs, fmt.Sprintf("更新路由表 %s: %v: %s", defaultTable, err, strings.TrimSpace(string(out))))
	}
	if len(errs) > 0 {
		return errors.New(strings.Join(errs, "; "))
	}
	return nil
}

func lowestPriorityFallback(wans []WANConfig) (WANConfig, bool) {
	var fallback WANConfig
	found := false
	for _, wan := range wans {
		if wan.Enabled && (!found || wan.Priority > fallback.Priority) {
			fallback, found = wan, true
		}
	}
	return fallback, found
}

func (a *App) refreshPublicIPs() {
	for {
		v4 := fetchPublicIP("https://api.ipify.org", false)
		v6 := fetchPublicIP("https://api6.ipify.org", true)
		a.mu.Lock()
		a.state.PublicIPv4 = v4
		a.state.PublicIPv6 = v6
		a.mu.Unlock()
		time.Sleep(5 * time.Minute)
	}
}

func fetchPublicIP(endpoint string, ipv6 bool) string {
	client := &http.Client{Timeout: 4 * time.Second}
	resp, err := client.Get(endpoint)
	if err != nil {
		return ""
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return ""
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 128))
	if err != nil {
		return ""
	}
	ip := net.ParseIP(strings.TrimSpace(string(body)))
	if ip == nil || (ipv6 && ip.To4() != nil) || (!ipv6 && ip.To4() == nil) {
		return ""
	}
	return ip.String()
}

func (a *App) notify(title, reason string, elapsed int64) error {
	a.mu.RLock()
	cfg, state := a.cfg, a.state
	a.mu.RUnlock()
	if !cfg.WeComEnabled && !cfg.FeishuEnabled {
		return nil
	}
	currentName := state.CurrentWANName
	if currentName == "" {
		currentName = state.DefaultDevice
	}
	now := time.Now().Format(time.RFC3339)
	ipv6RouteStatus := "未启用"
	if state.IPv6SyncEnabled {
		if state.IPv6Synced {
			ipv6RouteStatus = "已同步 via " + state.IPv6Gateway
		} else {
			ipv6RouteStatus = "未同步：" + nonEmpty(state.IPv6SyncError)
		}
	}
	text := fmt.Sprintf("事件：%s\n当前出口：%s (%s via %s)\nIPv6 默认路由同步：%s\n原因：%s\n切换耗时：%dms\n公网 IPv4：%s\n公网 IPv6：%s\n时间：%s",
		title, currentName, state.DefaultDevice, state.DefaultVia, ipv6RouteStatus, reason, elapsed,
		nonEmpty(state.PublicIPv4), nonEmpty(state.PublicIPv6), now)
	var errs []string
	if cfg.WeComEnabled {
		content := fmt.Sprintf("### fnOS-WAN-Failover：%s\n%s\n> fnOS-WAN-Failover · [GitHub](%s)",
			title, strings.ReplaceAll(text, "\n", "\n> "), githubURL)
		payload := map[string]any{
			"msgtype":  "markdown",
			"markdown": map[string]string{"content": content},
		}
		if err := postJSON(cfg.WeComWebhook, payload, nil); err != nil {
			errs = append(errs, "企业微信: "+err.Error())
		}
	}
	if cfg.FeishuEnabled {
		payload := map[string]any{
			"msg_type": "interactive",
			"card": map[string]any{
				"header": map[string]any{
					"title":    map[string]string{"tag": "plain_text", "content": "fnOS-WAN-Failover：" + title},
					"template": "blue",
				},
				"elements": []any{
					map[string]any{"tag": "div", "text": map[string]string{"tag": "lark_md", "content": strings.ReplaceAll(text, "\n", "\n\n")}},
					map[string]any{"tag": "note", "elements": []any{
						map[string]string{"tag": "plain_text", "content": "fnOS-WAN-Failover · "},
						map[string]any{"tag": "a", "text": map[string]string{"tag": "plain_text", "content": "GitHub"}, "href": githubURL},
					}},
				},
			},
		}
		headers := map[string]string{}
		if cfg.FeishuSecret != "" {
			ts := strconv.FormatInt(time.Now().Unix(), 10)
			mac := hmac.New(sha256.New, []byte(ts+"\n"+cfg.FeishuSecret))
			_, _ = mac.Write(nil)
			headers["timestamp"] = ts
			headers["sign"] = base64.StdEncoding.EncodeToString(mac.Sum(nil))
		}
		if err := postJSON(cfg.FeishuWebhook, payload, headers); err != nil {
			errs = append(errs, "飞书: "+err.Error())
		}
	}
	if len(errs) > 0 {
		return errors.New(strings.Join(errs, "; "))
	}
	return nil
}

func postJSON(endpoint string, payload any, headers map[string]string) error {
	body, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	for key, value := range headers {
		req.Header.Set(key, value)
	}
	client := &http.Client{Timeout: 8 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	response, _ := io.ReadAll(io.LimitReader(resp.Body, 2048))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("HTTP %s: %s", resp.Status, strings.TrimSpace(string(response)))
	}
	var result map[string]any
	if json.Unmarshal(response, &result) == nil {
		for _, key := range []string{"errcode", "code"} {
			if code, exists := result[key]; exists && code != float64(0) && code != "0" {
				return fmt.Errorf("Webhook 返回错误 %s: %v", key, result[key])
			}
		}
		if code, exists := result["StatusCode"]; exists && code != float64(0) {
			return fmt.Errorf("Webhook 返回错误 StatusCode: %v", code)
		}
	}
	return nil
}

func (a *App) addLog(level, message string) {
	entry := LogEntry{Time: time.Now().UTC(), Level: level, Message: message}
	a.mu.Lock()
	a.state.Logs = append(a.state.Logs, entry)
	if len(a.state.Logs) > maxLogEntries {
		a.state.Logs = append([]LogEntry(nil), a.state.Logs[len(a.state.Logs)-maxLogEntries:]...)
	}
	a.mu.Unlock()
	if a.logger != nil {
		a.logger.Printf("[%s] %s", level, message)
	}
}

func decodeJSON(w http.ResponseWriter, r *http.Request, dst any) error {
	r.Body = http.MaxBytesReader(w, r.Body, maxRequest)
	decoder := json.NewDecoder(r.Body)
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(dst); err != nil {
		return err
	}
	if decoder.Decode(&struct{}{}) != io.EOF {
		return errors.New("请求中存在多余数据")
	}
	return nil
}

func writeJSON(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(value)
}

func methodNotAllowed(w http.ResponseWriter) {
	writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "HTTP method not allowed"})
}

func nonEmpty(value string) string {
	if value == "" {
		return "未获取"
	}
	return value
}

func truncate(value string, limit int) string {
	if len(value) > limit {
		return value[:limit] + "..."
	}
	return value
}
