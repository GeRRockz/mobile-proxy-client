package main

import (
	"encoding/json"
	"fmt"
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
		"rules":     []any{},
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

func TestPrepareRUDirect(t *testing.T) {
	out, err := transformXrayConfig(testConfig, `{"mode":"ruDirect"}`)
	if err != nil {
		t.Fatalf("ruDirect: %v", err)
	}
	cfg := mustParse(t, out)

	routing := cfg["routing"].(map[string]any)
	if routing["domainStrategy"] != "IPIfNonMatch" {
		t.Fatalf("domainStrategy must be IPIfNonMatch, got %v", routing["domainStrategy"])
	}
	if _, ok := routing["script"]; ok {
		t.Fatalf("routing.script must be removed")
	}
	rules := routing["rules"].([]any)
	if len(rules) != 5 {
		t.Fatalf("expected 5 rules, got %d", len(rules))
	}

	var dnsOutTag, directTag string
	for _, obAny := range cfg["outbounds"].([]any) {
		ob := obAny.(map[string]any)
		if ob["protocol"] == "dns" {
			dnsOutTag = ob["tag"].(string)
		}
		if ob["protocol"] == "freedom" && ob["tag"] != "direct" {
			directTag = ob["tag"].(string)
		}
	}
	if dnsOutTag == "" {
		t.Fatalf("no dns outbound added")
	}
	if directTag == "" {
		t.Fatalf("no kagi-direct outbound added")
	}

	// (1) TUN-DNS :53 tcp,udp -> kagi-dns-out
	dnsRule := rules[0].(map[string]any)
	if dnsRule["port"] != "53" || dnsRule["network"] != "tcp,udp" {
		t.Fatalf("rule1 must be :53 tcp,udp, got %v", dnsRule)
	}
	if dnsRule["outboundTag"] != dnsOutTag {
		t.Fatalf("rule1 must point to dns outbound, got %v", dnsRule["outboundTag"])
	}
	if inb, _ := dnsRule["inboundTag"].([]any); len(inb) != 1 || inb[0] != "tun" {
		t.Fatalf("rule1 must be scoped to tun inbound, got %v", dnsRule["inboundTag"])
	}

	// (2) geoip:private -> kagi-direct
	privateRule := rules[1].(map[string]any)
	if ip, _ := privateRule["ip"].([]any); len(ip) != 1 || ip[0] != "geoip:private" {
		t.Fatalf("rule2 must be geoip:private, got %v", privateRule["ip"])
	}
	if privateRule["outboundTag"] != directTag {
		t.Fatalf("rule2 must point to kagi-direct, got %v", privateRule["outboundTag"])
	}

	// (3) geosite:category-ru -> kagi-direct (ruDirect: RU напрямую)
	ruDomain := rules[2].(map[string]any)
	if d, _ := ruDomain["domain"].([]any); len(d) != 1 || d[0] != "geosite:category-ru" {
		t.Fatalf("rule3 must be geosite:category-ru, got %v", ruDomain["domain"])
	}
	if ruDomain["outboundTag"] != directTag {
		t.Fatalf("ruDirect rule3 must point to kagi-direct, got %v", ruDomain["outboundTag"])
	}

	// (4) geoip:ru -> kagi-direct
	ruIP := rules[3].(map[string]any)
	if ip, _ := ruIP["ip"].([]any); len(ip) != 1 || ip[0] != "geoip:ru" {
		t.Fatalf("rule4 must be geoip:ru, got %v", ruIP["ip"])
	}
	if ruIP["outboundTag"] != directTag {
		t.Fatalf("ruDirect rule4 must point to kagi-direct, got %v", ruIP["outboundTag"])
	}

	// (5) терминал tcp,udp -> proxy (ruDirect: остальное через VPN)
	terminal := rules[4].(map[string]any)
	if terminal["network"] != "tcp,udp" {
		t.Fatalf("rule5 network must be tcp,udp")
	}
	if terminal["outboundTag"] != "proxy" {
		t.Fatalf("ruDirect terminal must point to proxy, got %v", terminal["outboundTag"])
	}

	// DNS-секция (Cloudflare DoH) и sniffing — как в globalProxy.
	dns := cfg["dns"].(map[string]any)
	servers := dns["servers"].([]any)
	srv := servers[0].(map[string]any)
	if srv["address"] != "https://1.1.1.1/dns-query" {
		t.Fatalf("dns server must be cloudflare DoH, got %v", srv["address"])
	}
	inbounds := cfg["inbounds"].([]any)
	ib := inbounds[0].(map[string]any)
	sniff, ok := ib["sniffing"].(map[string]any)
	if !ok || sniff["routeOnly"] != true {
		t.Fatalf("tun inbound sniffing.routeOnly must be true")
	}
}

func TestPrepareRUProxy(t *testing.T) {
	out, err := transformXrayConfig(testConfig, `{"mode":"ruProxy"}`)
	if err != nil {
		t.Fatalf("ruProxy: %v", err)
	}
	cfg := mustParse(t, out)

	routing := cfg["routing"].(map[string]any)
	if routing["domainStrategy"] != "IPIfNonMatch" {
		t.Fatalf("domainStrategy must be IPIfNonMatch, got %v", routing["domainStrategy"])
	}
	rules := routing["rules"].([]any)
	if len(rules) != 5 {
		t.Fatalf("expected 5 rules, got %d", len(rules))
	}

	var directTag string
	for _, obAny := range cfg["outbounds"].([]any) {
		ob := obAny.(map[string]any)
		if ob["protocol"] == "freedom" && ob["tag"] != "direct" {
			directTag = ob["tag"].(string)
		}
	}
	if directTag == "" {
		t.Fatalf("no kagi-direct outbound added")
	}

	// (2) geoip:private -> kagi-direct
	privateRule := rules[1].(map[string]any)
	if privateRule["outboundTag"] != directTag {
		t.Fatalf("ruProxy rule2 must point to kagi-direct, got %v", privateRule["outboundTag"])
	}

	// (3) geosite:category-ru -> proxy (ruProxy: RU через VPN)
	ruDomain := rules[2].(map[string]any)
	if d, _ := ruDomain["domain"].([]any); len(d) != 1 || d[0] != "geosite:category-ru" {
		t.Fatalf("rule3 must be geosite:category-ru, got %v", ruDomain["domain"])
	}
	if ruDomain["outboundTag"] != "proxy" {
		t.Fatalf("ruProxy rule3 must point to proxy, got %v", ruDomain["outboundTag"])
	}

	// (4) geoip:ru -> proxy
	ruIP := rules[3].(map[string]any)
	if ip, _ := ruIP["ip"].([]any); len(ip) != 1 || ip[0] != "geoip:ru" {
		t.Fatalf("rule4 must be geoip:ru, got %v", ruIP["ip"])
	}
	if ruIP["outboundTag"] != "proxy" {
		t.Fatalf("ruProxy rule4 must point to proxy, got %v", ruIP["outboundTag"])
	}

	// (5) терминал tcp,udp -> kagi-direct (ruProxy: остальное напрямую)
	terminal := rules[4].(map[string]any)
	if terminal["network"] != "tcp,udp" {
		t.Fatalf("rule5 network must be tcp,udp")
	}
	if terminal["outboundTag"] != directTag {
		t.Fatalf("ruProxy terminal must point to kagi-direct, got %v", terminal["outboundTag"])
	}
}

func TestPrepareSplitDNS(t *testing.T) {
	out, err := transformXrayConfig(testConfig, `{"mode":"globalProxy","managedDNS":{"preset":"cloudflare","split":true}}`)
	if err != nil {
		t.Fatalf("globalProxy split: %v", err)
	}
	cfg := mustParse(t, out)
	dns := cfg["dns"].(map[string]any)
	servers := dns["servers"].([]any)
	if len(servers) != 2 {
		t.Fatalf("expected 2 DNS servers, got %d", len(servers))
	}
	first := servers[0].(map[string]any)
	if first["address"] != "77.88.8.8" {
		t.Fatalf("first server address expected 77.88.8.8, got %v", first["address"])
	}
	if domains, ok := first["domains"].([]any); !ok || len(domains) != 1 || domains[0] != "geosite:category-ru" {
		t.Fatalf("first server domains expected geosite:category-ru, got %v", first["domains"])
	}
	if first["skipFallback"] != true {
		t.Fatalf("first server skipFallback expected true, got %v", first["skipFallback"])
	}
	second := servers[1].(map[string]any)
	if second["address"] != "https://1.1.1.1/dns-query" {
		t.Fatalf("second server address expected cloudflare, got %v", second["address"])
	}
}

func TestPrepareDNSPresets(t *testing.T) {
	presets := map[string]string{
		"google":  "https://dns.google/dns-query",
		"adguard": "https://dns.adguard-dns.com/dns-query",
	}
	for preset, addr := range presets {
		out, err := transformXrayConfig(testConfig, fmt.Sprintf(`{"mode":"globalProxy","managedDNS":{"preset":"%s"}}`, preset))
		if err != nil {
			t.Fatalf("preset %s: %v", preset, err)
		}
		cfg := mustParse(t, out)
		dns := cfg["dns"].(map[string]any)
		servers := dns["servers"].([]any)
		if len(servers) != 1 {
			t.Fatalf("preset %s: expected 1 server, got %d", preset, len(servers))
		}
		addrMap := servers[0].(map[string]any)
		if addrMap["address"] != addr {
			t.Fatalf("preset %s: expected %s, got %v", preset, addr, addrMap["address"])
		}
	}
	// custom preset
	out, err := transformXrayConfig(testConfig, `{"mode":"globalProxy","managedDNS":{"preset":"custom","customAddress":"9.9.9.9"}}`)
	if err != nil {
		t.Fatalf("custom preset: %v", err)
	}
	cfg := mustParse(t, out)
	dns := cfg["dns"].(map[string]any)
	servers := dns["servers"].([]any)
	if len(servers) != 1 {
		t.Fatalf("custom preset: expected 1 server, got %d", len(servers))
	}
	addrMap := servers[0].(map[string]any)
	if addrMap["address"] != "9.9.9.9" {
		t.Fatalf("custom preset: expected 9.9.9.9, got %v", addrMap["address"])
	}
}

func TestPrepareDNSCustomEmpty(t *testing.T) {
	_, err := transformXrayConfig(testConfig, `{"mode":"globalProxy","managedDNS":{"preset":"custom","customAddress":""}}`)
	if err == nil || !strings.Contains(err.Error(), "custom DNS address is empty") {
		t.Fatalf("expected error about empty custom DNS, got %v", err)
	}
}

func TestPrepareDNSUnknownPreset(t *testing.T) {
	// Неизвестный пресет — fallback на cloudflare, ошибки нет.
	out, err := transformXrayConfig(testConfig, `{"mode":"globalProxy","managedDNS":{"preset":"bogus"}}`)
	if err != nil {
		t.Fatalf("unknown preset must fall back to cloudflare, got error: %v", err)
	}
	cfg := mustParse(t, out)
	servers := cfg["dns"].(map[string]any)["servers"].([]any)
	srv := servers[0].(map[string]any)
	if srv["address"] != "https://1.1.1.1/dns-query" {
		t.Fatalf("unknown preset must fall back to cloudflare, got %v", srv["address"])
	}
}

func TestPrepareSplitRU(t *testing.T) {
	out, err := transformXrayConfig(testConfig, `{"mode":"ruDirect","managedDNS":{"split":true}}`)
	if err != nil {
		t.Fatalf("ruDirect split: %v", err)
	}
	cfg := mustParse(t, out)
	routing := cfg["routing"].(map[string]any)
	rules := routing["rules"].([]any)
	if len(rules) != 5 {
		t.Fatalf("expected 5 rules, got %d", len(rules))
	}
	// Сплит-DNS применяется и в RU-режимах: Яндекс первым, cloudflare дефолт.
	servers := cfg["dns"].(map[string]any)["servers"].([]any)
	if len(servers) != 2 {
		t.Fatalf("expected 2 DNS servers, got %d", len(servers))
	}
	first := servers[0].(map[string]any)
	if first["address"] != "77.88.8.8" || first["skipFallback"] != true {
		t.Fatalf("ruDirect split: first server must be yandex with skipFallback, got %v", first)
	}
}

func TestPrepareRUBalancer(t *testing.T) {
	cfg2 := mustParse(t, testConfig)
	cfg2["routing"] = map[string]any{
		"rules":     []any{},
		"balancers": []any{map[string]any{"tag": "balance", "selector": []any{"BALANCE"}}},
	}
	cfg2JSON, _ := json.Marshal(cfg2)

	// ruDirect: терминал -> balance
	out, err := transformXrayConfig(string(cfg2JSON), `{"mode":"ruDirect","proxyBalancerTag":"balance"}`)
	if err != nil {
		t.Fatalf("ruDirect balancer: %v", err)
	}
	parsed := mustParse(t, out)
	rules := parsed["routing"].(map[string]any)["rules"].([]any)
	terminal := rules[4].(map[string]any)
	if terminal["balancerTag"] != "balance" {
		t.Fatalf("ruDirect terminal must use balancerTag balance, got %v", terminal)
	}

	// ruProxy: RU-правила -> balance
	out2, err := transformXrayConfig(string(cfg2JSON), `{"mode":"ruProxy","proxyBalancerTag":"balance"}`)
	if err != nil {
		t.Fatalf("ruProxy balancer: %v", err)
	}
	parsed2 := mustParse(t, out2)
	rules2 := parsed2["routing"].(map[string]any)["rules"].([]any)
	ruDomain := rules2[2].(map[string]any)
	if ruDomain["balancerTag"] != "balance" {
		t.Fatalf("ruProxy rule3 must use balancerTag balance, got %v", ruDomain)
	}
	ruIP := rules2[3].(map[string]any)
	if ruIP["balancerTag"] != "balance" {
		t.Fatalf("ruProxy rule4 must use balancerTag balance, got %v", ruIP)
	}
}
