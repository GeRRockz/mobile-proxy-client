package main

import (
	"encoding/json"
	"reflect"
	"testing"
)

// resetIPv6BlockFlag — восстановление флага после тестов.
func resetIPv6BlockFlag(t *testing.T) {
	t.Helper()
	t.Cleanup(func() { ipv6BlockFlag.Store(false) })
}

// TestInjectIPv6BlockRuleNoRouting: конфиг без routing — создаётся
// routing.rules с единственным правилом ::/0 -> kagi-v6-block, outbound
// добавляется.
func TestInjectIPv6BlockRuleNoRouting(t *testing.T) {
	cfg := mustParse(t, `{"inbounds": [{"tag": "tun", "port": 0, "protocol": "tun"}], "outbounds": [{"tag": "proxy", "protocol": "freedom"}]}`)
	if !injectIPv6BlockRule(cfg) {
		t.Fatalf("injection must change config without routing")
	}
	routing, ok := cfg["routing"].(map[string]any)
	if !ok {
		t.Fatalf("routing must be created")
	}
	rules := routing["rules"].([]any)
	if len(rules) != 1 {
		t.Fatalf("expected 1 rule, got %d", len(rules))
	}
	rule := rules[0].(map[string]any)
	if rule["outboundTag"] != "kagi-v6-block" || rule["type"] != "field" {
		t.Fatalf("rule must be ::/0 -> kagi-v6-block, got %v", rule)
	}
	if ips, _ := rule["ip"].([]any); len(ips) != 1 || ips[0] != "::/0" {
		t.Fatalf("rule ip must be [::/0], got %v", rule["ip"])
	}
	obs := cfg["outbounds"].([]any)
	if len(obs) != 2 || obs[1].(map[string]any)["tag"] != "kagi-v6-block" || obs[1].(map[string]any)["protocol"] != "blackhole" {
		t.Fatalf("blackhole outbound must be appended: %v", obs)
	}
}

// TestInjectIPv6BlockRuleExistingRules: правило встаёт ПЕРВЫМ, остальные
// сохраняются; исходный proxy-outbound не тронут.
func TestInjectIPv6BlockRuleExistingRules(t *testing.T) {
	cfg := mustParse(t, `{
  "outbounds": [{"tag": "proxy", "protocol": "freedom"}],
  "routing": {"rules": [
    {"type": "field", "domain": ["geosite:category-ru"], "outboundTag": "proxy"},
    {"type": "field", "network": "tcp,udp", "outboundTag": "proxy"}
  ], "domainStrategy": "IPIfNonMatch"}
}`)
	if !injectIPv6BlockRule(cfg) {
		t.Fatalf("injection must change config")
	}
	routing := cfg["routing"].(map[string]any)
	if routing["domainStrategy"] != "IPIfNonMatch" {
		t.Fatalf("routing extras must stay")
	}
	rules := routing["rules"].([]any)
	if len(rules) != 3 {
		t.Fatalf("expected 3 rules, got %d", len(rules))
	}
	first := rules[0].(map[string]any)
	if first["outboundTag"] != "kagi-v6-block" {
		t.Fatalf("ipv6 rule must be FIRST, got %v", first)
	}
	if rules[1].(map[string]any)["domain"] == nil {
		t.Fatalf("original rules must be preserved")
	}
	if obs := cfg["outbounds"].([]any); len(obs) != 2 || obs[0].(map[string]any)["tag"] != "proxy" {
		t.Fatalf("original outbound must stay first: %v", obs)
	}
}

// TestInjectIPv6BlockRuleIdempotent: двойная инъекция — один outbound,
// одно правило; вторая не меняет конфиг.
func TestInjectIPv6BlockRuleIdempotent(t *testing.T) {
	cfg := mustParse(t, `{"outbounds": [{"tag": "proxy", "protocol": "freedom"}], "routing": {"rules": [{"type": "field", "network": "tcp,udp", "outboundTag": "proxy"}]}}`)
	if !injectIPv6BlockRule(cfg) {
		t.Fatalf("first injection must change config")
	}
	if injectIPv6BlockRule(cfg) {
		t.Fatalf("second injection must be a no-op")
	}
	if obs := cfg["outbounds"].([]any); len(obs) != 2 {
		t.Fatalf("must stay 2 outbounds, got %d", len(obs))
	}
	rules := cfg["routing"].(map[string]any)["rules"].([]any)
	if len(rules) != 2 {
		t.Fatalf("must stay 2 rules, got %d", len(rules))
	}
}

// TestInjectIPv6BlockRuleExistingTag: чужой/существующий outbound с тегом
// kagi-v6-block не дублируется (правило при этом добавляется).
func TestInjectIPv6BlockRuleExistingTag(t *testing.T) {
	cfg := mustParse(t, `{"outbounds": [
  {"tag": "proxy", "protocol": "freedom"},
  {"tag": "kagi-v6-block", "protocol": "blackhole"}
], "routing": {"rules": [{"type": "field", "network": "tcp,udp", "outboundTag": "proxy"}]}}`)
	if !injectIPv6BlockRule(cfg) {
		t.Fatalf("rule must still be injected")
	}
	if obs := cfg["outbounds"].([]any); len(obs) != 2 {
		t.Fatalf("outbound must not be duplicated, got %d", len(obs))
	}
	rules := cfg["routing"].(map[string]any)["rules"].([]any)
	if len(rules) != 2 || rules[0].(map[string]any)["outboundTag"] != "kagi-v6-block" {
		t.Fatalf("rule must be added first: %v", rules)
	}
}

// TestInjectIPv6BlockRuleBadRules: не-массив rules заменяется нашим
// правилом (конфиг всё равно невалиден для ядра — не выдумываем).
func TestInjectIPv6BlockRuleBadRules(t *testing.T) {
	cfg := mustParse(t, `{"outbounds": [{"tag": "proxy", "protocol": "freedom"}], "routing": {"rules": "nope"}}`)
	if !injectIPv6BlockRule(cfg) {
		t.Fatalf("injection must replace non-array rules")
	}
	rules := cfg["routing"].(map[string]any)["rules"].([]any)
	if len(rules) != 1 || rules[0].(map[string]any)["outboundTag"] != "kagi-v6-block" {
		t.Fatalf("rules must be replaced with ipv6 rule: %v", rules)
	}
}

// TestMaybeInjectIPv6BlockFlagGate: флаг выключен — конфиг не меняется;
// включён — инъекция идёт. setIPv6Block (экспорт) переключает тот же флаг.
func TestMaybeInjectIPv6BlockFlagGate(t *testing.T) {
	resetIPv6BlockFlag(t)

	cfg := mustParse(t, `{"outbounds": [{"tag": "proxy", "protocol": "freedom"}]}`)
	if maybeInjectIPv6Block(cfg) {
		t.Fatalf("flag off: config must not change")
	}
	if _, ok := cfg["routing"]; ok {
		t.Fatalf("flag off: routing must not appear")
	}

	setIPv6Block(1)
	if !maybeInjectIPv6Block(cfg) {
		t.Fatalf("flag on: injection must run")
	}
	if rules := cfg["routing"].(map[string]any)["rules"].([]any); len(rules) != 1 {
		t.Fatalf("flag on: rule must be injected")
	}
}

// TestMaybeAllowIPv6DNS: флаг блокировки ВЫКЛ (v6 разрешён) — queryStrategy
// "UseIPv4" -> "UseIP" на верхнем уровне dns и в servers[]; другие значения
// и отсутствия не тронуты; dns-секции нет — no-op.
func TestMaybeAllowIPv6DNS(t *testing.T) {
	resetIPv6BlockFlag(t)
	setIPv6Block(0)

	cfg := mustParse(t, `{
  "dns": {"queryStrategy": "UseIPv4", "servers": [
    {"address": "77.88.8.8", "queryStrategy": "UseIPv4", "skipFallback": true},
    {"address": "https://1.1.1.1/dns-query", "queryStrategy": "UseIPv6"},
    {"address": "9.9.9.9"},
    "1.1.1.1"
  ]}
}`)
	if !maybeAllowIPv6DNS(cfg) {
		t.Fatalf("flag off: UseIPv4 must be replaced")
	}
	dns := cfg["dns"].(map[string]any)
	if dns["queryStrategy"] != "UseIP" {
		t.Fatalf("top queryStrategy must be UseIP, got %v", dns["queryStrategy"])
	}
	servers := dns["servers"].([]any)
	if s := servers[0].(map[string]any); s["queryStrategy"] != "UseIP" || s["skipFallback"] != true {
		t.Fatalf("server[0] must be UseIP, skipFallback kept: %v", s)
	}
	if s := servers[1].(map[string]any); s["queryStrategy"] != "UseIPv6" {
		t.Fatalf("server[1] UseIPv6 must stay: %v", s)
	}
	s2 := servers[2].(map[string]any)
	if _, ok := s2["queryStrategy"]; ok {
		t.Fatalf("server[2] without queryStrategy must stay without: %v", s2)
	}
	// идемпотентность
	if maybeAllowIPv6DNS(cfg) {
		t.Fatalf("second call must be a no-op")
	}

	// dns-секции нет — no-op
	noDNS := mustParse(t, `{"outbounds": [{"tag": "proxy", "protocol": "freedom"}]}`)
	if maybeAllowIPv6DNS(noDNS) {
		t.Fatalf("config without dns must not change")
	}
}

// TestMaybeAllowIPv6DNSFlagOn: флаг блокировки ВКЛ (v6 блокируется) —
// конфиг не меняется (UseIPv4 остаётся: часть режима «всё в IPv4»).
func TestMaybeAllowIPv6DNSFlagOn(t *testing.T) {
	resetIPv6BlockFlag(t)
	setIPv6Block(1)

	in := `{"dns": {"queryStrategy": "UseIPv4", "servers": [{"address": "1.1.1.1", "queryStrategy": "UseIPv4"}]}}`
	cfg := mustParse(t, in)
	if maybeAllowIPv6DNS(cfg) {
		t.Fatalf("flag on: config must not change")
	}
	// семантика не изменилась
	again := mustParse(t, in)
	if !reflect.DeepEqual(cfg["dns"], again["dns"]) {
		t.Fatalf("dns must be untouched:\n got %v\nwant %v", cfg["dns"], again["dns"])
	}
}

// TestMaybeAllowIPv6DNSLoadable: конфиг с UseIP (top + servers) принимается
// реальным ядром (LoadConfig + core.New).
func TestMaybeAllowIPv6DNSLoadable(t *testing.T) {
	resetIPv6BlockFlag(t)
	setIPv6Block(0)

	base := `{
  "inbounds": [{"tag": "tun", "port": 0, "protocol": "tun", "settings": {"mtu": 1500}}],
  "outbounds": [{"tag": "proxy", "protocol": "freedom"}, {"tag": "direct", "protocol": "freedom"}],
  "dns": {"queryStrategy": "UseIPv4", "servers": [
    {"address": "77.88.8.8", "queryStrategy": "UseIPv4", "skipFallback": true},
    {"address": "https://1.1.1.1/dns-query"}
  ]},
  "routing": {"rules": [{"type": "field", "network": "tcp,udp", "outboundTag": "proxy"}]}
}`
	cfg := mustParse(t, base)
	if !maybeAllowIPv6DNS(cfg) {
		t.Fatalf("UseIPv4 must be replaced")
	}
	raw, err := json.Marshal(cfg)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if inst, err := loadXrayInstance(string(raw)); err != nil {
		t.Fatalf("config with UseIP must load on 26.9.9: %v", err)
	} else {
		_ = inst.Close()
	}
}

// TestInjectIPv6BlockLoadable: инжектированный конфиг принимается реальным
// ядром (LoadConfig + core.New; ip "::/0" в field-правиле валиден — см.
// injectIPv6BlockRule).
func TestInjectIPv6BlockLoadable(t *testing.T) {
	base := `{
  "inbounds": [{"tag": "tun", "port": 0, "protocol": "tun", "settings": {"mtu": 1500}}],
  "outbounds": [
    {"tag": "proxy", "protocol": "freedom", "settings": {"domainStrategy": "UseIPv4"}},
    {"tag": "direct", "protocol": "freedom"}
  ],
  "routing": {"rules": [{"type": "field", "network": "tcp,udp", "outboundTag": "proxy"}]}
}`
	cfg := mustParse(t, base)
	if !injectIPv6BlockRule(cfg) {
		t.Fatalf("injection must change config")
	}
	raw, err := json.Marshal(cfg)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if inst, err := loadXrayInstance(string(raw)); err != nil {
		t.Fatalf("injected config must load on 26.9.9: %v", err)
	} else {
		_ = inst.Close()
	}
}
