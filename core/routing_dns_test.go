package main

import (
	"encoding/json"
	"strings"
	"testing"
)

// Тестовый конфиг: tun-инбаунд, proxy outbound (tag содержит "proxy"),
// direct (freedom), block (blackhole).
const testConfig = `{
  "inbounds": [{"tag": "tun", "port": 0, "protocol": "tun", "settings": {"mtu": 1500, "name": "utun9"}}],
  "outbounds": [
    {"tag": "proxy", "protocol": "vless", "settings": {}},
    {"tag": "direct", "protocol": "freedom"},
    {"tag": "block", "protocol": "blackhole"}
  ],
  "routing": {"rules": [{"type": "field", "network": "tcp,udp", "outboundTag": "proxy"}]},
  "dns": {"servers": ["1.1.1.1"]},
  "observatory": {"subjectSelector": ["proxy"]},
  "burstObservatory": {"subjectSelector": ["proxy"]}
}`

func mustParse(t *testing.T, s string) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal([]byte(s), &m); err != nil {
		t.Fatalf("parse: %v", err)
	}
	return m
}

func TestPreparePanelNoChange(t *testing.T) {
	out, err := transformXrayConfig(testConfig, `{"mode":"panel"}`)
	if err != nil {
		t.Fatalf("panel: %v", err)
	}
	if out != testConfig {
		t.Fatalf("panel must return config unchanged")
	}
	// Пустой optionsJSON — тоже panel.
	out2, err := transformXrayConfig(testConfig, "")
	if err != nil {
		t.Fatalf("empty options: %v", err)
	}
	if out2 != testConfig {
		t.Fatalf("empty options must return config unchanged")
	}
}

func TestPrepareGlobalProxyPlain(t *testing.T) {
	out, err := transformXrayConfig(testConfig, `{"mode":"globalProxy"}`)
	if err != nil {
		t.Fatalf("globalProxy: %v", err)
	}
	cfg := mustParse(t, out)

	outbounds := cfg["outbounds"].([]any)
	var tags []string
	var dnsOutTag, directTag string
	for _, obAny := range outbounds {
		ob := obAny.(map[string]any)
		tag := ob["tag"].(string)
		tags = append(tags, tag)
		if ob["protocol"] == "dns" {
			dnsOutTag = tag
		}
		if ob["protocol"] == "freedom" && tag != "direct" {
			directTag = tag
		}
	}
	if dnsOutTag == "" {
		t.Fatalf("no dns-outbound added")
	}
	if directTag == "" {
		t.Fatalf("no kagi-direct freedom outbound added")
	}
	if !strings.Contains(strings.Join(tags, ","), "proxy") {
		t.Fatalf("proxy outbound must be preserved: %v", tags)
	}
	if !strings.Contains(strings.Join(tags, ","), "block") {
		t.Fatalf("blackhole outbound must be preserved: %v", tags)
	}

	routing := cfg["routing"].(map[string]any)
	if _, ok := routing["script"]; ok {
		t.Fatalf("routing.script must be removed")
	}
	if routing["domainStrategy"] != "AsIs" {
		t.Fatalf("domainStrategy must be AsIs")
	}
	rules := routing["rules"].([]any)
	if len(rules) != 2 {
		t.Fatalf("expected 2 rules, got %d", len(rules))
	}
	dnsRule := rules[0].(map[string]any)
	if dnsRule["outboundTag"] != dnsOutTag {
		t.Fatalf("dns rule must point to %s, got %v", dnsOutTag, dnsRule["outboundTag"])
	}
	if dnsRule["port"] != "53" {
		t.Fatalf("dns rule port must be 53")
	}
	terminal := rules[1].(map[string]any)
	if terminal["outboundTag"] != "proxy" {
		t.Fatalf("terminal rule must point to proxy, got %v", terminal["outboundTag"])
	}

	dns := cfg["dns"].(map[string]any)
	servers := dns["servers"].([]any)
	srv := servers[0].(map[string]any)
	if srv["address"] != "https://1.1.1.1/dns-query" {
		t.Fatalf("dns server must be cloudflare DoH, got %v", srv["address"])
	}

	// TUN-инбаунд: sniffing.
	inbounds := cfg["inbounds"].([]any)
	ib := inbounds[0].(map[string]any)
	sniff, ok := ib["sniffing"].(map[string]any)
	if !ok {
		t.Fatalf("tun inbound sniffing missing")
	}
	if sniff["routeOnly"] != true {
		t.Fatalf("sniffing.routeOnly must be true")
	}

	// Прочие секции сохранены.
	if _, ok := cfg["observatory"]; !ok {
		t.Fatalf("observatory must be preserved")
	}
	if _, ok := cfg["burstObservatory"]; !ok {
		t.Fatalf("burstObservatory must be preserved")
	}
}

func TestPrepareGlobalProxyBalancer(t *testing.T) {
	out, err := transformXrayConfig(testConfig, `{"mode":"globalProxy","proxyBalancerTag":"balance"}`)
	if err != nil {
		t.Fatalf("globalProxy balancer: %v", err)
	}
	cfg := mustParse(t, out)
	routing := cfg["routing"].(map[string]any)
	rules := routing["rules"].([]any)
	terminal := rules[1].(map[string]any)
	// Балансир с таким тегом в routing.balancers отсутствует — fallback на proxy.
	if terminal["outboundTag"] != "proxy" {
		t.Fatalf("missing balancer must fall back to proxy, got %v", terminal)
	}

	// С реальным балансиром — balancerTag.
	cfg2 := mustParse(t, testConfig)
	cfg2["routing"] = map[string]any{
		"rules":    []any{},
		"balancers": []any{map[string]any{"tag": "balance", "selector": []any{"BALANCE"}}},
	}
	cfg2JSON, _ := json.Marshal(cfg2)
	out2, err := transformXrayConfig(string(cfg2JSON), `{"mode":"globalProxy","proxyBalancerTag":"balance"}`)
	if err != nil {
		t.Fatalf("globalProxy balancer present: %v", err)
	}
	cfgParsed := mustParse(t, out2)
	rules2 := cfgParsed["routing"].(map[string]any)["rules"].([]any)
	terminal2 := rules2[1].(map[string]any)
	if terminal2["balancerTag"] != "balance" {
		t.Fatalf("terminal rule must use balancerTag balance, got %v", terminal2)
	}
}

func TestPrepareFirstProxyOutbound(t *testing.T) {
	// Первый proxy-outbound в списке — BALANCE-1, даже если дальше есть
	// outbound с "proxy" в теге (поиск по подстроке не используется).
	cfg := `{
	  "inbounds": [{"tag": "tun", "port": 0, "protocol": "tun"}],
	  "outbounds": [
	    {"tag": "BALANCE-1", "protocol": "vless"},
	    {"tag": "old-proxy", "protocol": "trojan"}
	  ]
	}`
	out, err := transformXrayConfig(cfg, `{"mode":"globalProxy"}`)
	if err != nil {
		t.Fatalf("first proxy outbound: %v", err)
	}
	parsed := mustParse(t, out)
	rules := parsed["routing"].(map[string]any)["rules"].([]any)
	terminal := rules[1].(map[string]any)
	if terminal["outboundTag"] != "BALANCE-1" {
		t.Fatalf("terminal rule must point to first proxy outbound BALANCE-1, got %v", terminal["outboundTag"])
	}
}

func TestPrepareNoProxyOutbound(t *testing.T) {
	noProxy := `{
	  "inbounds": [{"tag": "tun", "port": 0, "protocol": "tun"}],
	  "outbounds": [
	    {"tag": "direct", "protocol": "freedom"},
	    {"tag": "block", "protocol": "blackhole"}
	  ]
	}`
	_, err := transformXrayConfig(noProxy, `{"mode":"globalProxy"}`)
	if err == nil || !strings.Contains(err.Error(), "no proxy outbound found") {
		t.Fatalf("expected 'no proxy outbound found', got %v", err)
	}
}

func TestPrepareTagCollisionSuffix(t *testing.T) {
	// Конфиг уже содержит outbound с тегом kagi-dns-out.
	collide := `{
	  "inbounds": [{"tag": "tun", "port": 0, "protocol": "tun"}],
	  "outbounds": [
	    {"tag": "proxy", "protocol": "vless"},
	    {"tag": "kagi-dns-out", "protocol": "vless"},
	    {"tag": "direct", "protocol": "freedom"}
	  ]
	}`
	out, err := transformXrayConfig(collide, `{"mode":"globalProxy"}`)
	if err != nil {
		t.Fatalf("collision: %v", err)
	}
	cfg := mustParse(t, out)
	var found bool
	for _, obAny := range cfg["outbounds"].([]any) {
		ob := obAny.(map[string]any)
		if ob["protocol"] == "dns" && ob["tag"] == "kagi-dns-out-2" {
			found = true
		}
	}
	if !found {
		t.Fatalf("expected dns outbound renamed to kagi-dns-out-2")
	}
}

func TestPrepareInvalidJSON(t *testing.T) {
	if _, err := transformXrayConfig("{not json", `{"mode":"panel"}`); err == nil {
		t.Fatalf("expected error for invalid config JSON")
	}
	if _, err := transformXrayConfig(testConfig, "{bad"); err == nil {
		t.Fatalf("expected error for invalid options JSON")
	}
}
