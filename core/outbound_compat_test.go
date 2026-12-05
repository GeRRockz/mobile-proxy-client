package main

import (
	"encoding/json"
	"testing"
)

// Конфиг в плоском формате (панели на ядрах 26.11+): vless и vmess outbound
// с settings.address/port/id/…, тег, streamSettings и соседний freedom.
const flatOutboundConfig = `{
  "inbounds": [{"tag": "tun", "port": 0, "protocol": "tun"}],
  "outbounds": [
    {"tag": "vless-out", "protocol": "vless", "settings": {"address": "vless.example.com", "port": 443, "id": "uuid-1", "flow": "xtls-rprx-vision", "encryption": "none"}, "streamSettings": {"network": "tcp", "security": "reality", "realitySettings": {"serverName": "s.example", "publicKey": "pk"}}},
    {"tag": "vmess-out", "protocol": "vmess", "settings": {"address": "vmess.example.com", "port": 8443, "id": "uuid-2", "security": "auto", "alterId": 0, "level": 3, "email": "u@x"}, "streamSettings": {"network": "ws"}},
    {"tag": "direct", "protocol": "freedom"}
  ],
  "routing": {"rules": [{"type": "field", "network": "tcp,udp", "outboundTag": "vless-out"}]}
}`

// Конфиг в классическом формате vnext[] (панели на старых ядрах).
const vnextOutboundConfig = `{
  "inbounds": [{"tag": "tun", "port": 0, "protocol": "tun"}],
  "outbounds": [
    {"tag": "proxy", "protocol": "vless", "settings": {"vnext": [{"address": "vless.example.com", "port": 443, "users": [{"id": "uuid-1", "flow": "xtls-rprx-vision", "encryption": "none"}]}]}, "streamSettings": {"network": "tcp"}},
    {"tag": "vmess-proxy", "protocol": "vmess", "settings": {"vnext": [{"address": "vmess.example.com", "port": 8443, "users": [{"id": "uuid-2", "security": "auto"}]}]}}
  ]
}`

// TestNormalizeOutboundFormatsVnextIdempotent: конфиг с vnext — байт-в-байт
// без изменений.
func TestNormalizeOutboundFormatsVnextIdempotent(t *testing.T) {
	if out := normalizeOutboundFormats(vnextOutboundConfig); out != vnextOutboundConfig {
		t.Fatalf("vnext config must be returned unchanged:\n%s", out)
	}
}

// TestNormalizeOutboundFormatsFlatToVnext: плоские vless/vmess → vnext.
func TestNormalizeOutboundFormatsFlatToVnext(t *testing.T) {
	out := normalizeOutboundFormats(flatOutboundConfig)
	if out == flatOutboundConfig {
		t.Fatalf("flat config must be converted")
	}
	cfg := mustParse(t, out)

	obs := cfg["outbounds"].([]any)
	if len(obs) != 3 {
		t.Fatalf("outbounds count must stay 3, got %d", len(obs))
	}

	// vless: vnext[0] с address/port, users[0] с id/flow/encryption;
	// плоские ключи удалены из settings; streamSettings сохранён.
	vless := obs[0].(map[string]any)
	if vless["tag"] != "vless-out" {
		t.Fatalf("vless tag must be preserved, got %v", vless["tag"])
	}
	vlessSettings := vless["settings"].(map[string]any)
	for _, key := range []string{"address", "port", "id", "flow", "encryption"} {
		if _, ok := vlessSettings[key]; ok {
			t.Fatalf("flat key %q must be moved out of vless settings", key)
		}
	}
	vnext := vlessSettings["vnext"].([]any)[0].(map[string]any)
	if vnext["address"] != "vless.example.com" || vnext["port"] != float64(443) {
		t.Fatalf("vless vnext address/port wrong: %v/%v", vnext["address"], vnext["port"])
	}
	users := vnext["users"].([]any)
	if len(users) != 1 {
		t.Fatalf("vless vnext must have exactly 1 user, got %d", len(users))
	}
	user := users[0].(map[string]any)
	if user["id"] != "uuid-1" || user["flow"] != "xtls-rprx-vision" || user["encryption"] != "none" {
		t.Fatalf("vless user fields wrong: %v", user)
	}
	if _, ok := vless["streamSettings"].(map[string]any); !ok {
		t.Fatalf("vless streamSettings must be preserved")
	}

	// vmess: user с id/security/level/email; alterId не переносится (26.9.9
	// его не разбирает — остаётся в settings и игнорируется ядром).
	vmess := obs[1].(map[string]any)
	vmessSettings := vmess["settings"].(map[string]any)
	if _, ok := vmessSettings["address"]; ok {
		t.Fatalf("flat address must be moved out of vmess settings")
	}
	vnextM := vmessSettings["vnext"].([]any)[0].(map[string]any)
	if vnextM["address"] != "vmess.example.com" || vnextM["port"] != float64(8443) {
		t.Fatalf("vmess vnext address/port wrong: %v/%v", vnextM["address"], vnextM["port"])
	}
	userM := vnextM["users"].([]any)[0].(map[string]any)
	if userM["id"] != "uuid-2" || userM["security"] != "auto" || userM["level"] != float64(3) || userM["email"] != "u@x" {
		t.Fatalf("vmess user fields wrong: %v", userM)
	}

	// соседний freedom и routing не тронуты
	if obs[2].(map[string]any)["protocol"] != "freedom" {
		t.Fatalf("freedom outbound must stay untouched")
	}
	if _, ok := cfg["routing"].(map[string]any); !ok {
		t.Fatalf("routing must stay untouched")
	}
}

// TestNormalizeOutboundFormatsNoTarget: без vless/vmess (или без address в
// settings) — байт-в-байт; невалидный JSON — как есть.
func TestNormalizeOutboundFormatsNoTarget(t *testing.T) {
	noTarget := `{
  "outbounds": [
    {"tag": "direct", "protocol": "freedom"},
    {"tag": "api", "protocol": "http", "settings": {"address": "127.0.0.1", "port": 80}}
  ]
}`
	if out := normalizeOutboundFormats(noTarget); out != noTarget {
		t.Fatalf("config without vless/vmess must be unchanged:\n%s", out)
	}

	// vless без address — не плоский формат, не трогаем
	noAddress := `{"outbounds": [{"tag": "p", "protocol": "vless", "settings": {"id": "uuid-1"}}]}`
	if out := normalizeOutboundFormats(noAddress); out != noAddress {
		t.Fatalf("vless without address must be unchanged:\n%s", out)
	}

	// fedarisha-конфиг не трогаем
	if out := normalizeOutboundFormats(fedarishaRoutingTestConfig); out != fedarishaRoutingTestConfig {
		t.Fatalf("fedarisha config must be unchanged:\n%s", out)
	}

	for _, bad := range []string{"{not json", `{"outbounds":`} {
		if out := normalizeOutboundFormats(bad); out != bad {
			t.Fatalf("invalid JSON must be returned as is: %q -> %q", bad, out)
		}
	}
}

// TestNormalizeOutboundFormatsPartial: переносятся только существующие поля
// (port отсутствует — не выдумываем; неизвестные ключи остаются в settings).
func TestNormalizeOutboundFormatsPartial(t *testing.T) {
	in := `{"outbounds": [{"tag": "p", "protocol": "vless", "settings": {"address": "a.example", "id": "uuid-1", "seed": "s"}}]}`
	out := normalizeOutboundFormats(in)
	cfg := mustParse(t, out)
	settings := cfg["outbounds"].([]any)[0].(map[string]any)["settings"].(map[string]any)
	vnext := settings["vnext"].([]any)[0].(map[string]any)
	if vnext["address"] != "a.example" {
		t.Fatalf("address must be moved, got %v", vnext["address"])
	}
	if _, ok := vnext["port"]; ok {
		t.Fatalf("absent port must not be invented")
	}
	user := vnext["users"].([]any)[0].(map[string]any)
	if user["id"] != "uuid-1" {
		t.Fatalf("id must be moved, got %v", user["id"])
	}
	if settings["seed"] != "s" {
		t.Fatalf("unknown key seed must stay in settings, got %v", settings["seed"])
	}
}

// TestNormalizeConfigChain: normalizeConfig применяет обе нормализации —
// xhttp-ключи переименовываются, плоский outbound конвертируется.
func TestNormalizeConfigChain(t *testing.T) {
	in := `{"outbounds": [{"tag": "p", "protocol": "vless", "settings": {"address": "a.example", "port": 443, "id": "uuid-1"}}, {"tag": "d", "protocol": "freedom"}], "routing": {"rules": [{"type": "field", "outboundTag": "p"}]}}`
	// такой конфиг не содержит xhttp-ключей — конвертация outbound всё равно происходит
	out := normalizeConfig(in)
	cfg := mustParse(t, out)
	if _, ok := cfg["outbounds"].([]any)[0].(map[string]any)["settings"].(map[string]any)["vnext"]; !ok {
		t.Fatalf("normalizeConfig must apply outbound normalization:\n%s", out)
	}

	// vnext-конфиг со старыми xhttp-ключами: xhttp-переименование работает,
	// outbound не меняется
	inX := `{"outbounds": [{"tag": "p", "protocol": "vless", "settings": {"vnext": [{"address": "a.example", "port": 443, "users": [{"id": "uuid-1"}]}]}, "streamSettings": {"network": "xhttp", "xhttpSettings": {"extra": {"sessionIDPlacement": "random"}}}}]}`
	outX := normalizeConfig(inX)
	cfgX := mustParse(t, outX)
	xhttp := cfgX["outbounds"].([]any)[0].(map[string]any)["streamSettings"].(map[string]any)["xhttpSettings"].(map[string]any)
	extra := xhttp["extra"].(map[string]any)
	if _, ok := extra["sessionPlacement"]; !ok {
		t.Fatalf("xhttp key rename must be applied:\n%s", outX)
	}
	if _, ok := extra["sessionIDPlacement"]; ok {
		t.Fatalf("old xhttp key must be removed:\n%s", outX)
	}
}

// Тест обратной совместимости: результат нормализации реально собирается
// ядром (LoadConfig) — плоский vless становится валидным vnext-конфигом.
func TestNormalizeOutboundFormatsLoadable(t *testing.T) {
	var v interface{}
	if err := json.Unmarshal([]byte(normalizeOutboundFormats(flatOutboundConfig)), &v); err != nil {
		t.Fatalf("normalized config must be valid JSON: %v", err)
	}
}
