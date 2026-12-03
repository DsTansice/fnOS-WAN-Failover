package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestValidateConfigDefaultsAndMultipleWANs(t *testing.T) {
	cfg := defaultConfig()
	if cfg.SyncIPv6 {
		t.Fatal("IPv6 route synchronization must be disabled by default")
	}
	if err := validateConfig(cfg); err != nil {
		t.Fatalf("default config should be valid: %v", err)
	}
	cfg.WANs = append(cfg.WANs, WANConfig{
		Name: "手机热点备份", Interface: "usb0", Gateway: "192.168.43.1",
		Priority: 3, Enabled: true, ProbeMode: "internet", ProbeProtocol: "tcp",
		ProbeTargets: defaultProbeTargets(),
	})
	if err := validateConfig(cfg); err != nil {
		t.Fatalf("three independent WANs should be valid: %v", err)
	}
	cfg.WANs[0].ProbeMode = "gateway"
	cfg.WANs[0].ProbeTargets = nil
	if err := validateConfig(cfg); err != nil {
		t.Fatalf("gateway-only mode should not require internet targets: %v", err)
	}
}

func TestFirstRunConfigDiscoversDefaultRoutesWithoutEnablingRouting(t *testing.T) {
	raw := `[
		{"dev":"backup0","gateway":"10.0.0.1","metric":200},
		{"dev":"primary0","gateway":"192.168.1.1","metric":10},
		{"dev":"primary0","gateway":"192.168.1.2","metric":30},
		{"dev":"invalid;name","gateway":"192.168.2.1","metric":5}
	]`
	routes, err := parseDefaultRoutes([]byte(raw))
	if err != nil {
		t.Fatal(err)
	}
	cfg := defaultConfig()
	cfg.RoutingEnabled = false
	cfg.WANs = discoveredWANConfigs(routes)
	if cfg.RoutingEnabled {
		t.Fatal("first-run discovery must not enable route management")
	}
	if len(cfg.WANs) != 2 || cfg.WANs[0].Interface != "primary0" || cfg.WANs[1].Interface != "backup0" {
		t.Fatalf("unexpected discovered WANs: %+v", cfg.WANs)
	}
	if cfg.WANs[0].Name != "当前默认出口 primary0" || cfg.WANs[1].Priority != 2 {
		t.Fatalf("discovered WAN labels or priorities are incorrect: %+v", cfg.WANs)
	}
	if err := validateConfig(cfg); err != nil {
		t.Fatalf("unconfirmed discovery config should be valid: %v", err)
	}
}

func TestEmptyDiscoveredConfigIsValidOnlyInReadOnlyMode(t *testing.T) {
	cfg := defaultConfig()
	cfg.WANs = nil
	cfg.RoutingEnabled = false
	if err := validateConfig(cfg); err != nil {
		t.Fatalf("empty read-only discovery should allow manual setup: %v", err)
	}
	cfg.RoutingEnabled = true
	if err := validateConfig(cfg); err == nil {
		t.Fatal("route management must require at least one configured WAN")
	}
}

func TestConfigWithoutRoutingFlagDefaultsToReadOnly(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.json")
	data, err := json.Marshal(defaultConfig())
	if err != nil {
		t.Fatal(err)
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(data, &fields); err != nil {
		t.Fatal(err)
	}
	delete(fields, "routing_enabled")
	data, err = json.Marshal(fields)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
	cfg, err := loadConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.RoutingEnabled {
		t.Fatal("configs without routing_enabled must default to read-only mode")
	}
}

func TestReadOnlyModeBlocksRouteChanges(t *testing.T) {
	cfg := defaultConfig()
	cfg.RoutingEnabled = false
	app := &App{
		cfg: cfg,
		state: State{
			DefaultDevice: cfg.WANs[1].Interface,
			DefaultVia:    cfg.WANs[1].Gateway,
			WANs: []WANStatus{
				{Interface: cfg.WANs[0].Interface, Healthy: true},
			},
		},
	}
	app.scheduleBestWAN("test")
	if app.state.DefaultDevice != cfg.WANs[1].Interface || len(app.state.Logs) != 0 {
		t.Fatalf("read-only scheduling changed route state or logged a switch: %+v", app.state)
	}
	if err := app.ensurePolicyRoutes(); err != nil {
		t.Fatalf("read-only mode should skip policy route changes: %v", err)
	}

	req := httptest.NewRequest(http.MethodPost, "/api/switch", strings.NewReader(`{"interface":"wlp4s0"}`))
	response := httptest.NewRecorder()
	app.handleSwitch(response, req)
	if response.Code != http.StatusConflict {
		t.Fatalf("manual route switch should be rejected in read-only mode, got %d", response.Code)
	}
}

func TestIPv6DefaultGatewayForInterface(t *testing.T) {
	routes := `default via fe80::1 dev wlp4s0 proto ra metric 10 pref medium
default via fe80::be24:11ff:fe6f:8417 dev enp6s18 proto ra metric 100 pref medium
default via fe80::2 dev enp6s18 metric 5`
	gateway, metric, ok := ipv6DefaultGatewayForInterface(routes, "enp6s18")
	if !ok || gateway != "fe80::2" || metric != 5 {
		t.Fatalf("expected lowest-metric gateway for target interface, got %q metric %d (ok=%t)", gateway, metric, ok)
	}
	if _, _, ok := ipv6DefaultGatewayForInterface(routes, "missing0"); ok {
		t.Fatal("route lookup should not select a gateway from another interface")
	}
	if _, _, ok := ipv6DefaultGatewayForInterface("default dev enp6s18 metric 5", "enp6s18"); ok {
		t.Fatal("route lookup must require a dynamically discovered IPv6 gateway")
	}
}

func TestValidateConfigRejectsInvalidWANs(t *testing.T) {
	tests := []struct {
		name string
		edit func(*Config)
	}{
		{"shell-like interface", func(c *Config) { c.WANs[0].Interface = "eth0;reboot" }},
		{"non-IP gateway", func(c *Config) { c.WANs[0].Gateway = "router.local" }},
		{"duplicate interface", func(c *Config) { c.WANs[1].Interface = c.WANs[0].Interface }},
		{"duplicate priority", func(c *Config) { c.WANs[1].Priority = c.WANs[0].Priority }},
		{"invalid probe mode", func(c *Config) { c.WANs[0].ProbeMode = "dns" }},
		{"invalid probe protocol", func(c *Config) { c.WANs[0].ProbeProtocol = "udp" }},
		{"invalid probe port", func(c *Config) { c.WANs[0].ProbeTargets[0].Port = 65536 }},
		{"no enabled WAN", func(c *Config) {
			for i := range c.WANs {
				c.WANs[i].Enabled = false
			}
		}},
		{"non-HTTPS webhook", func(c *Config) { c.WeComWebhook = "http://example.test/hook" }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := defaultConfig()
			tt.edit(&cfg)
			if err := validateConfig(cfg); err == nil {
				t.Fatal("expected invalid config to be rejected")
			}
		})
	}
}

func TestBestHealthyWANUsesLowestPriorityNumber(t *testing.T) {
	wans := defaultConfig().WANs
	wans = append(wans, WANConfig{
		Name: "hotspot", Interface: "usb0", Gateway: "192.168.43.1",
		Priority: 3, Enabled: true,
	})
	statuses := map[string]WANStatus{
		"wlp4s0":  {Interface: "wlp4s0", Healthy: false},
		"enp6s18": {Interface: "enp6s18", Healthy: true},
		"usb0":    {Interface: "usb0", Healthy: true},
	}
	best, ok := bestHealthyWAN(wans, statuses)
	if !ok || best.Interface != "enp6s18" {
		t.Fatalf("expected priority 2 WAN, got %+v (ok=%t)", best, ok)
	}
	wans[1].Enabled = false
	best, ok = bestHealthyWAN(wans, statuses)
	if !ok || best.Interface != "usb0" {
		t.Fatalf("expected remaining enabled healthy WAN, got %+v (ok=%t)", best, ok)
	}
}

func TestHealthDebouncePerWAN(t *testing.T) {
	cfg := defaultConfig()
	app := &App{cfg: cfg, state: State{WANs: initialWANStatuses(cfg.WANs)}}
	probes := []WANStatus{
		{Name: cfg.WANs[0].Name, Interface: cfg.WANs[0].Interface, Enabled: true, Online: true},
		{Name: cfg.WANs[1].Name, Interface: cfg.WANs[1].Interface, Enabled: true, Online: true},
	}
	app.updateHealth(probes)
	if app.state.WANs[0].Healthy {
		t.Fatal("WAN should wait for the recovery threshold")
	}
	app.updateHealth(probes)
	if !app.state.WANs[0].Healthy {
		t.Fatal("WAN should become healthy after consecutive successes")
	}
	probes[0].Online = false
	app.updateHealth(probes)
	if !app.state.WANs[0].Healthy {
		t.Fatal("single failure should not flap a healthy WAN")
	}
	app.updateHealth(probes)
	if app.state.WANs[0].Healthy {
		t.Fatal("WAN should become unhealthy at the failure threshold")
	}
}

func TestLoadConfigMigratesLegacyDualWANJSON(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.json")
	legacy := `{
	  "primary_interface":"wlan0","primary_gateway":"192.168.1.1",
	  "backup_interface":"eth1","backup_gateway":"10.0.0.1",
	  "probe_targets":["1.1.1.1"],"probe_interval_seconds":20,
	  "failure_threshold":3,"recovery_threshold":2,"policy_ports":[41641],
	  "wecom_enabled":false,"feishu_enabled":false,"auth_token":"legacy-token"
	}`
	if err := os.WriteFile(path, []byte(legacy), 0600); err != nil {
		t.Fatal(err)
	}
	cfg, err := loadConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.WANs) != 2 || cfg.WANs[0].Interface != "wlan0" || cfg.WANs[1].Interface != "eth1" {
		t.Fatalf("legacy WANs were not migrated: %+v", cfg.WANs)
	}
	if cfg.WANs[0].ProbeTargets[0] != (ProbeTarget{Host: "1.1.1.1", Port: 53}) ||
		cfg.WANs[0].ProbeMode != "internet" || cfg.WANs[0].ProbeProtocol != "icmp" ||
		cfg.AuthToken != "legacy-token" || cfg.RoutingEnabled {
		t.Fatalf("legacy settings were not safely migrated: %+v", cfg)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var persisted map[string]json.RawMessage
	if err := json.Unmarshal(data, &persisted); err != nil {
		t.Fatal(err)
	}
	if _, ok := persisted["wans"]; !ok {
		t.Fatal("migrated config was not persisted in the new schema")
	}
}

func TestConfigEndpointRequiresTokenAndRedactsIt(t *testing.T) {
	app := &App{cfg: defaultConfig(), cfgPath: filepath.Join(t.TempDir(), "config.json")}
	app.cfg.AuthToken = "test-token"
	handler := app.auth(app.handleConfig)

	unauthorized := httptest.NewRecorder()
	handler(unauthorized, httptest.NewRequest(http.MethodGet, "/api/config", nil))
	if unauthorized.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401, got %d", unauthorized.Code)
	}

	req := httptest.NewRequest(http.MethodGet, "/api/config", nil)
	req.Header.Set("Authorization", "Bearer test-token")
	response := httptest.NewRecorder()
	handler(response, req)
	if response.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", response.Code, response.Body)
	}
	var body map[string]any
	if err := json.Unmarshal(response.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if _, exists := body["auth_token"]; exists {
		t.Fatal("API token must not be returned by config endpoint")
	}
	if enabled, ok := body["sync_ipv6"].(bool); !ok || enabled {
		t.Fatalf("config API should expose sync_ipv6 as false by default, got %#v", body["sync_ipv6"])
	}
}

func TestWebhookIncludesIPv6SyncStatus(t *testing.T) {
	var body string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var payload map[string]any
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
			t.Errorf("decode webhook payload: %v", err)
			return
		}
		markdown, ok := payload["markdown"].(map[string]any)
		if !ok {
			t.Errorf("missing markdown payload: %#v", payload)
			return
		}
		body, _ = markdown["content"].(string)
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()

	cfg := defaultConfig()
	cfg.WeComEnabled = true
	cfg.WeComWebhook = server.URL
	app := &App{
		cfg: cfg,
		state: State{
			IPv6SyncEnabled: true,
			IPv6Synced:      true,
			IPv6Gateway:     "fe80::1",
			DefaultDevice:   "wlp4s0",
			DefaultVia:      "192.168.1.1",
		},
	}
	if err := app.notify("测试事件", "测试原因", 0); err != nil {
		t.Fatalf("send test notification: %v", err)
	}
	if !strings.Contains(body, "IPv6 默认路由同步：已同步 via fe80::1") {
		t.Fatalf("notification omitted IPv6 sync status and gateway: %s", body)
	}
}

func TestTestNotificationRejectsWhenNoChannelIsEnabled(t *testing.T) {
	app := &App{cfg: defaultConfig()}
	app.cfg.AuthToken = "test-token"
	handler := app.auth(app.handleTestNotify)
	req := httptest.NewRequest(http.MethodPost, "/api/test-notify", nil)
	req.Header.Set("Authorization", "Bearer test-token")
	response := httptest.NewRecorder()
	handler(response, req)
	if response.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 when no notification channel is enabled, got %d", response.Code)
	}
}
