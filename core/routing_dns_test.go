package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net"
	"reflect"
	"strings"
	"testing"
	"time"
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

func TestPrepareCustomRoutingRules(t *testing.T) {
	const options = `"customRules":[
		{"target":"direct","value":"Example.COM."},
		{"target":"proxy","value":"203.0.113.42/24"},
		{"target":"direct","value":"https://example.com"},
		{"target":"direct","value":"203.0.113.42/33"}
	]`
	for _, tt := range []struct {
		name        string
		config      string
		mode        string
		firstCustom int
		ruleCount   int
	}{
		{"panel", testConfig, "panel", 0, 3},
		{"RU with DNS and GeoData", testConfig, "ruDirect", 1, 7},
		{"S3 retains DNS bootstrap", fedarishaRoutingTestConfig, "ruDirect", 1, 4},
	} {
		t.Run(tt.name, func(t *testing.T) {
			out, err := transformXrayConfig(tt.config, fmt.Sprintf(`{"mode":%q,%s}`, tt.mode, options))
			if err != nil {
				t.Fatal(err)
			}
			cfg := mustParse(t, out)
			rules := cfg["routing"].(map[string]any)["rules"].([]any)
			if len(rules) != tt.ruleCount {
				t.Fatalf("unexpected rules: %v", rules)
			}
			if tt.firstCustom > 0 && rules[0].(map[string]any)["port"] != "53" {
				t.Fatalf("DNS must remain first: %v", rules[0])
			}
			domain := rules[tt.firstCustom].(map[string]any)
			ip := rules[tt.firstCustom+1].(map[string]any)
			if !reflect.DeepEqual(domain["domain"], []any{"domain:example.com"}) || domain["outboundTag"] != "kagi-direct" {
				t.Fatalf("domain exception was not normalized or routed: %v", domain)
			}
			if !reflect.DeepEqual(ip["ip"], []any{"203.0.113.0/24"}) || ip["outboundTag"] != "proxy" {
				t.Fatalf("CIDR was not normalized or routed: %v", ip)
			}
			firstInbound := cfg["inbounds"].([]any)[0].(map[string]any)
			if sniffing, _ := firstInbound["sniffing"].(map[string]any); sniffing["enabled"] != true {
				t.Fatalf("domain rules require sniffing: %v", firstInbound)
			}
			if tt.name == "RU with DNS and GeoData" {
				if got := rules[tt.firstCustom+2].(map[string]any)["ip"]; !reflect.DeepEqual(got, []any{"geoip:private"}) {
					t.Fatalf("custom rules must precede GeoData: %v", got)
				}
			} else if !reflect.DeepEqual(cfg["dns"], mustParse(t, tt.config)["dns"]) {
				t.Fatalf("panel DNS must be preserved: %v", cfg["dns"])
			}
		})
	}
}

func TestPrepareWrapperKeepsDNSBeforeCustomRules(t *testing.T) {
	options := json.RawMessage(`{"mode":"panel","customRules":[{"target":"direct","value":"0.0.0.0/0"}]}`)
	out, err := wrapperXrayConfig("127.0.0.1", 1080, false, options)
	if err != nil {
		t.Fatal(err)
	}
	rules := mustParse(t, out)["routing"].(map[string]any)["rules"].([]any)
	if len(rules) != 4 {
		t.Fatalf("unexpected wrapper rules: %v", rules)
	}
	dns := rules[0].(map[string]any)
	direct := rules[1].(map[string]any)
	if dns["port"] != "53" || dns["outboundTag"] != "dns-out" {
		t.Fatalf("the DNS rule must precede the direct catch-all: %v", dns)
	}
	if !reflect.DeepEqual(direct["ip"], []any{"0.0.0.0/0"}) || direct["outboundTag"] != "kagi-direct" {
		t.Fatalf("the custom route must follow the DNS rule: %v", direct)
	}
}

func TestPrepareCustomProxyDoesNotUseDirectAlias(t *testing.T) {
	const options = `{"mode":"panel","customRules":[{"target":"proxy","value":"example.com"}]}`
	const direct = `{"protocol":"DIRECT","tag":"direct"}`
	for _, tt := range []struct {
		name, outbounds, wantTag string
	}{
		{"tagged proxy", direct + `,{"protocol":"vless","tag":"proxy"}`, "proxy"},
		{"untagged proxy", direct + `,{"protocol":"vless"}`, "kagi-proxy"},
		{"direct only", direct, ""},
		{"infrastructure only", direct + `,{"protocol":"block","tag":"block"},{"protocol":"loopback","tag":"loop"},{"tag":"empty"}`, ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			out, err := transformXrayConfig(`{"outbounds":[`+tt.outbounds+`]}`, options)
			if tt.wantTag == "" {
				if err == nil {
					t.Fatal("proxy rule must fail when only infrastructure outbounds exist")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			rules := mustParse(t, out)["routing"].(map[string]any)["rules"].([]any)
			if got := rules[0].(map[string]any)["outboundTag"]; got != tt.wantTag {
				t.Fatalf("proxy rule points to %v, want %s", got, tt.wantTag)
			}
		})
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

// fedarishaRoutingTestConfig — профиль fedarisha: TUN-инбаунд,
// fedarisha-outbound (tag "proxy"), direct и собственный routing
// (port 53 -> direct первым, остальное -> proxy).
const fedarishaRoutingTestConfig = `{
  "inbounds": [{"tag": "tun", "port": 0, "protocol": "tun", "settings": {"mtu": 1500, "name": "utun9"}}],
  "outbounds": [
    {"tag": "proxy", "protocol": "fedarisha", "settings": {"storage": {"type": "s3", "bucket": "B", "endpoint": "https://s3.example", "accessKey": "AK", "secretKey": "SK"}}},
    {"tag": "direct", "protocol": "freedom"}
  ],
  "routing": {"rules": [
    {"type": "field", "port": "53", "network": "tcp,udp", "outboundTag": "direct"},
    {"type": "field", "network": "tcp,udp", "outboundTag": "proxy"}
  ]},
  "dns": {"servers": ["1.1.1.1"]}
}`

// TestPrepareFedarishaPassthrough: fedarisha-профиль не трансформируется
// ни в одном режиме — kagi-dns-out/kagi-direct не добавляются, routing/DNS
// остаются исходными (собственный bootstrap профиля: port 53 -> direct).
func TestPrepareFedarishaPassthrough(t *testing.T) {
	for _, mode := range []string{"panel", "globalProxy", "ruDirect", "ruProxy"} {
		opts := fmt.Sprintf(`{"mode":"%s","proxyBalancerTag":"balance","managedDNS":{"preset":"google","split":true}}`, mode)
		out, err := transformXrayConfig(fedarishaRoutingTestConfig, opts)
		if err != nil {
			t.Fatalf("%s: fedarisha passthrough: %v", mode, err)
		}
		if out != fedarishaRoutingTestConfig {
			t.Fatalf("%s: fedarisha config must be returned unchanged\n got %s", mode, out)
		}
	}
}

// TestPrepareFedarishaSemanticsUnchanged: структурные проверки на случай,
// если passthrough станет сериализацией (форматирование может измениться).
func TestPrepareFedarishaSemanticsUnchanged(t *testing.T) {
	for _, mode := range []string{"globalProxy", "ruDirect", "ruProxy"} {
		out, err := transformXrayConfig(fedarishaRoutingTestConfig, fmt.Sprintf(`{"mode":"%s"}`, mode))
		if err != nil {
			t.Fatalf("%s: %v", mode, err)
		}
		cfg := mustParse(t, out)

		for _, obAny := range cfg["outbounds"].([]any) {
			ob := obAny.(map[string]any)
			tag, _ := ob["tag"].(string)
			if strings.HasPrefix(tag, "kagi-") {
				t.Fatalf("%s: kagi outbound %q must not be added", mode, tag)
			}
			if proto, _ := ob["protocol"].(string); proto == "dns" {
				t.Fatalf("%s: dns outbound must not be added", mode)
			}
		}
		if tags := len(cfg["outbounds"].([]any)); tags != 2 {
			t.Fatalf("%s: outbounds must stay untouched, got %d", mode, tags)
		}

		routing := cfg["routing"].(map[string]any)
		rules := routing["rules"].([]any)
		if len(rules) != 2 {
			t.Fatalf("%s: routing rules must stay original, got %d", mode, len(rules))
		}
		dnsBypass := rules[0].(map[string]any)
		if dnsBypass["port"] != "53" || dnsBypass["outboundTag"] != "direct" {
			t.Fatalf("%s: first rule must stay port 53 -> direct, got %v", mode, dnsBypass)
		}
		terminal := rules[1].(map[string]any)
		if terminal["network"] != "tcp,udp" || terminal["outboundTag"] != "proxy" {
			t.Fatalf("%s: terminal rule must stay tcp,udp -> proxy, got %v", mode, terminal)
		}
		if routing["domainStrategy"] != nil {
			t.Fatalf("%s: domainStrategy must not be injected", mode)
		}

		dns := cfg["dns"].(map[string]any)
		if _, ok := dns["servers"].([]any); !ok {
			t.Fatalf("%s: dns section must stay original", mode)
		}
		if _, ok := cfg["inbounds"].([]any)[0].(map[string]any)["sniffing"]; ok {
			t.Fatalf("%s: sniffing must not be injected into tun inbound", mode)
		}
	}
}

// TestPrepareFedarishaUnknownMode: fedarisha возвращается как есть даже при
// неизвестном mode — трансформация в принципе не применяется.
func TestPrepareFedarishaUnknownMode(t *testing.T) {
	out, err := transformXrayConfig(fedarishaRoutingTestConfig, `{"mode":"bogus"}`)
	if err != nil {
		t.Fatalf("fedarisha must not fail on unknown mode: %v", err)
	}
	if out != fedarishaRoutingTestConfig {
		t.Fatalf("fedarisha config must be returned unchanged, got %s", out)
	}
}

// TestPrepareNonFedarishaStillTransformed: обычный конфиг трансформируется
// и после появления fedarisha-исключения.
func TestPrepareNonFedarishaStillTransformed(t *testing.T) {
	out, err := transformXrayConfig(testConfig, `{"mode":"globalProxy"}`)
	if err != nil {
		t.Fatalf("globalProxy: %v", err)
	}
	if out == testConfig {
		t.Fatalf("non-fedarisha config must be transformed in globalProxy")
	}
	if !strings.Contains(out, "kagi-dns-out") {
		t.Fatalf("globalProxy must add kagi-dns-out, got %s", out)
	}
	if _, err := transformXrayConfig(testConfig, `{"mode":"bogus"}`); err == nil {
		t.Fatalf("non-fedarisha config with unknown mode must still fail")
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

	// (3) RU-домены (category-ru + .ru/.su/.рф) -> kagi-direct (ruDirect: RU напрямую)
	ruDomain := rules[2].(map[string]any)
	if d, _ := ruDomain["domain"].([]any); len(d) != 4 || d[0] != "geosite:category-ru" || d[2] != "regexp:\\.su$" {
		t.Fatalf("rule3 must be ru domain matchers, got %v", ruDomain["domain"])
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

	// (3) RU-домены -> proxy (ruProxy: RU через VPN)
	ruDomain := rules[2].(map[string]any)
	if d, _ := ruDomain["domain"].([]any); len(d) != 4 || d[0] != "geosite:category-ru" || d[2] != "regexp:\\.su$" {
		t.Fatalf("rule3 must be ru domain matchers, got %v", ruDomain["domain"])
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
	if domains, ok := first["domains"].([]any); !ok || len(domains) != 4 || domains[0] != "geosite:category-ru" {
		t.Fatalf("first server domains expected ru domain matchers, got %v", first["domains"])
	}
	if first["skipFallback"] != true {
		t.Fatalf("first server skipFallback expected true, got %v", first["skipFallback"])
	}
	if first["timeoutMs"] != float64(2000) {
		t.Fatalf("first server timeoutMs expected 2000, got %v", first["timeoutMs"])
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
	// Сплит-DNS и правило RU-маршрутизации используют один и тот же список доменов.
	ruDomainRule := rules[2].(map[string]any)
	routeDomains, _ := ruDomainRule["domain"].([]any)
	dnsDomains, _ := first["domains"].([]any)
	if len(routeDomains) != len(dnsDomains) {
		t.Fatalf("split DNS domains must match RU routing domains, got %v vs %v", dnsDomains, routeDomains)
	}
	for i := range routeDomains {
		if routeDomains[i] != dnsDomains[i] {
			t.Fatalf("split DNS domains[%d]=%v must equal routing domain %v", i, dnsDomains[i], routeDomains[i])
		}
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

// TestInjectStatsConfig: конфиг без stats получает "stats":{} + флаги
// policy.system (счётчики трафика для coreTrafficStats); существующие
// stats/policy пользователя не затираются — только дополняются (явный
// false уважается), не-объектные секции не трогаются, «уже включено»
// возвращает исходный JSON байт-в-байт. Панельные секции
// (balancers/observatory/routing/dns) не меняются.
func TestInjectStatsConfig(t *testing.T) {
	// базовый: stats нет → добавлен, флаги включены
	out := injectStatsConfig(testConfig)
	got := mustParse(t, out)
	if st, ok := got["stats"].(map[string]any); !ok || st == nil {
		t.Fatalf("stats section not injected: %s", out)
	}
	system, _ := got["policy"].(map[string]any)["system"].(map[string]any)
	for _, flag := range statsSystemFlags {
		if v, ok := system[flag].(bool); !ok || !v {
			t.Fatalf("flag %s = %v, want true\n%s", flag, system[flag], out)
		}
	}
	// панельные секции не тронуты (testConfig содержит observatory и пр.)
	orig := mustParse(t, testConfig)
	for _, key := range []string{"inbounds", "outbounds", "routing", "dns", "observatory", "burstObservatory"} {
		if !reflect.DeepEqual(got[key], orig[key]) {
			t.Errorf("section %s modified by stats injection:\n got %v\nwant %v", key, got[key], orig[key])
		}
	}

	// свой policy: явный false уважается, отсутствующие флаги добавлены,
	// levels и прочие ключи сохранены
	panel := `{
		"inbounds": [{"tag": "tun", "port": 0, "protocol": "tun"}],
		"outbounds": [{"tag": "proxy", "protocol": "vless"}, {"tag": "direct", "protocol": "freedom"}],
		"routing": {"balancers": [{"tag": "balance", "selector": ["proxy"]}]},
		"policy": {"levels": {"0": {"handshake": 4}}, "system": {"statsInboundUplink": false, "statsOutboundUplink": true}}
	}`
	out2 := injectStatsConfig(panel)
	got2 := mustParse(t, out2)
	system2, _ := got2["policy"].(map[string]any)["system"].(map[string]any)
	if v, _ := system2["statsInboundUplink"].(bool); v {
		t.Errorf("explicit statsInboundUplink=false overwritten:\n%s", out2)
	}
	if v, _ := system2["statsOutboundUplink"].(bool); !v {
		t.Errorf("user statsOutboundUplink=true lost:\n%s", out2)
	}
	if v, _ := system2["statsInboundDownlink"].(bool); !v {
		t.Errorf("statsInboundDownlink not added:\n%s", out2)
	}
	if v, _ := system2["statsOutboundDownlink"].(bool); !v {
		t.Errorf("statsOutboundDownlink not added:\n%s", out2)
	}
	levels, ok := got2["policy"].(map[string]any)["levels"].(map[string]any)
	if !ok || len(levels) == 0 {
		t.Errorf("policy.levels lost:\n%s", out2)
	}
	if _, ok := mustParse(t, panel)["routing"].(map[string]any)["balancers"]; ok {
		if _, ok2 := got2["routing"].(map[string]any)["balancers"]; !ok2 {
			t.Errorf("routing.balancers lost:\n%s", out2)
		}
	}

	// уже всё включено — байт-в-байт
	done := `{"stats":{},"policy":{"system":{"statsInboundUplink":true,"statsInboundDownlink":true,"statsOutboundUplink":true,"statsOutboundDownlink":true}},"outbounds":[{"tag":"a","protocol":"freedom"}]}`
	if out3 := injectStatsConfig(done); out3 != done {
		t.Errorf("fully-enabled config modified:\n%s", out3)
	}

	// не-объектные stats/policy/system: сами секции не заменяются, флаги
	// не добавляются (допустимо лишь появление "stats":{}); переформат
	// JSON возможен — сравниваем семантику
	for _, tt := range []struct{ name, in string }{
		{"StatsString", `{"stats":"nope","outbounds":[{"tag":"a","protocol":"freedom"}]}`},
		{"PolicyString", `{"policy":"nope","outbounds":[{"tag":"a","protocol":"freedom"}]}`},
		{"SystemString", `{"policy":{"system":"nope"},"outbounds":[{"tag":"a","protocol":"freedom"}]}`},
	} {
		got := mustParse(t, injectStatsConfig(tt.in))
		want := mustParse(t, tt.in)
		if v, present := want["stats"]; present {
			if !reflect.DeepEqual(got["stats"], v) {
				t.Errorf("%s: stats modified: %v", tt.name, got["stats"])
			}
		} else if !reflect.DeepEqual(got["stats"], map[string]any{}) {
			t.Errorf("%s: stats = %v, want injected {}", tt.name, got["stats"])
		}
		if pol, present := want["policy"]; present {
			if !reflect.DeepEqual(got["policy"], pol) {
				t.Errorf("%s: policy modified: %v", tt.name, got["policy"])
			}
		} else if _, present := got["policy"]; present {
			t.Errorf("%s: policy unexpectedly added", tt.name)
		}
		if !reflect.DeepEqual(got["outbounds"], want["outbounds"]) {
			t.Errorf("%s: outbounds modified", tt.name)
		}
	}

	// невалидный JSON — как есть
	bad := `{"outbounds":`
	if out5 := injectStatsConfig(bad); out5 != bad {
		t.Errorf("invalid JSON modified:\n%s", out5)
	}
}

// TestInjectFedarishaLogInfo: fedarisha-профиль без секции log получает
// {"loglevel":"info"} (дефолтный warning скрывает диагностику S3-сессий);
// существующая секция log не затирается; обычный конфиг не трогается.
func TestInjectFedarishaLogInfo(t *testing.T) {
	// fedarisha без log → инжекция info
	cfg := mustParse(t, fedarishaRoutingTestConfig)
	if _, ok := cfg["log"]; ok {
		t.Fatalf("test config must not contain log section")
	}
	if !injectFedarishaLogInfo(cfg) {
		t.Fatalf("fedarisha without log must be injected")
	}
	log, ok := cfg["log"].(map[string]any)
	if !ok || log["loglevel"] != "info" {
		t.Fatalf("log.loglevel must be info, got %v", cfg["log"])
	}
	// инжекция не трогает остальное
	orig := mustParse(t, fedarishaRoutingTestConfig)
	for _, key := range []string{"inbounds", "outbounds", "routing", "dns"} {
		if !reflect.DeepEqual(cfg[key], orig[key]) {
			t.Errorf("section %s modified by log injection:\n got %v\nwant %v", key, cfg[key], orig[key])
		}
	}

	// fedarisha с существующей секцией log (даже warning) — не тронуто
	cfg = mustParse(t, fedarishaRoutingTestConfig)
	cfg["log"] = map[string]any{"loglevel": "warning"}
	if injectFedarishaLogInfo(cfg) {
		t.Fatalf("existing log section must not be touched")
	}
	if log, _ := cfg["log"].(map[string]any); log == nil || log["loglevel"] != "warning" {
		t.Fatalf("log.loglevel must stay warning, got %v", cfg["log"])
	}

	// "log": null — секции фактически нет, инжектируем
	cfg = mustParse(t, fedarishaRoutingTestConfig)
	cfg["log"] = nil
	if !injectFedarishaLogInfo(cfg) {
		t.Fatalf("null log section must be treated as missing")
	}
	if log, _ := cfg["log"].(map[string]any); log == nil || log["loglevel"] != "info" {
		t.Fatalf("log.loglevel must be info, got %v", cfg["log"])
	}

	// обычный конфиг без log — не трогаем
	cfg = mustParse(t, testConfig)
	if injectFedarishaLogInfo(cfg) {
		t.Fatalf("non-fedarisha config must not be injected")
	}
	if _, ok := cfg["log"]; ok {
		t.Fatalf("log section must not be added to non-fedarisha config")
	}
}

// TestTrafficStatsEndToEnd: реальный инстанс Xray (dokodemo-инбаунд с тегом
// tun — findTunInboundTag принимает dokodemo-door) + freedom: старт через
// startXrayInternal инжектит stats; трафик через инбаунд растит счётчики
// uplink/downlink; после стопа — нули.
func TestTrafficStatsEndToEnd(t *testing.T) {
	// echo-сервер — цель freedom-маршрута
	echo, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("echo listen: %v", err)
	}
	defer echo.Close()
	echoPort := echo.Addr().(*net.TCPAddr).Port
	go func() {
		for {
			c, err := echo.Accept()
			if err != nil {
				return
			}
			go func() {
				_, _ = io.Copy(c, c)
				c.Close()
			}()
		}
	}()

	// свободный порт под dokodemo-инбаунд
	dok, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("dokodemo port probe: %v", err)
	}
	dokPort := dok.Addr().(*net.TCPAddr).Port
	dok.Close()

	cfg := fmt.Sprintf(`{
		"inbounds": [{"tag": "tun", "protocol": "dokodemo-door", "listen": "127.0.0.1", "port": %d, "settings": {"address": "127.0.0.1", "port": %d}}],
		"outbounds": [{"tag": "direct", "protocol": "freedom", "settings": {"domainStrategy": "UseIPv4"}}]
	}`, dokPort, echoPort)
	if err := startXrayInternal(cfg); err != nil {
		t.Fatalf("startXrayInternal: %v", err)
	}
	defer stopXray()

	// до трафика — нули (инстанс поднялся, счётчики на нуле)
	if up, down := trafficTotals(); up != 0 || down != 0 {
		t.Fatalf("pre-traffic counters = (%d, %d), want zeros", up, down)
	}

	// трафик через инбаунд: N байт туда и обратно
	conn, err := net.Dial("tcp", fmt.Sprintf("127.0.0.1:%d", dokPort))
	if err != nil {
		t.Fatalf("dial inbound: %v", err)
	}
	payload := make([]byte, 2048)
	for i := range payload {
		payload[i] = byte(i % 251)
	}
	if _, err := conn.Write(payload); err != nil {
		t.Fatalf("write: %v", err)
	}
	echoBuf := make([]byte, len(payload))
	if _, err := io.ReadFull(conn, echoBuf); err != nil {
		t.Fatalf("read echo: %v", err)
	}
	conn.Close()

	// счётчики выросли (обновление может добежать асинхронно — поллим)
	deadline := time.Now().Add(10 * time.Second)
	var up, down int64
	for {
		up, down = trafficTotals()
		if up > 0 && down > 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("counters not grown: up=%d down=%d", up, down)
		}
		time.Sleep(50 * time.Millisecond)
	}
	if up < int64(len(payload)) || down < int64(len(payload)) {
		t.Errorf("counters less than payload: up=%d down=%d (payload %d)", up, down, len(payload))
	}

	// JSON-формат экспорта (+ debug.source — источник значений)
	var stats struct {
		Uplink   int64 `json:"uplink"`
		Downlink int64 `json:"downlink"`
		Debug    struct {
			Source string `json:"source"`
		} `json:"debug"`
	}
	if err := json.Unmarshal([]byte(trafficStatsJSON()), &stats); err != nil {
		t.Fatalf("trafficStatsJSON: %v", err)
	}
	if stats.Uplink != up || stats.Downlink != down {
		t.Errorf("json (%d, %d) != totals (%d, %d)", stats.Uplink, stats.Downlink, up, down)
	}
	if stats.Debug.Source != "outbound" {
		t.Errorf("debug.source = %q, want outbound (proxy/tun не инкрементит inbound)", stats.Debug.Source)
	}

	// после стопа — нули без ошибки
	stopXray()
	if up, down := trafficTotals(); up != 0 || down != 0 {
		t.Fatalf("post-stop counters = (%d, %d), want zeros", up, down)
	}
}
