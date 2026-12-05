package main

import (
	"encoding/json"
	"fmt"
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

// TestNormalizeOutboundFormatsNoTarget: без поддерживаемых протоколов (или
// без address в settings) — байт-в-байт; невалидный JSON — как есть.
func TestNormalizeOutboundFormatsNoTarget(t *testing.T) {
	noTarget := `{
  "outbounds": [
    {"tag": "direct", "protocol": "freedom"},
    {"tag": "block", "protocol": "blackhole", "settings": {"address": "127.0.0.1", "port": 80}}
  ]
}`
	if out := normalizeOutboundFormats(noTarget); out != noTarget {
		t.Fatalf("config without supported protocols must be unchanged:\n%s", out)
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

	// vnext-конфиг с устаревшими xhttp-ключами (имена ядер 26.11+):
	// переименование sessionPlacement->sessionIDPlacement работает,
	// outbound не меняется
	inX := `{"outbounds": [{"tag": "p", "protocol": "vless", "settings": {"vnext": [{"address": "a.example", "port": 443, "users": [{"id": "uuid-1"}]}]}, "streamSettings": {"network": "xhttp", "xhttpSettings": {"extra": {"sessionPlacement": "random"}}}}]}`
	outX := normalizeConfig(inX)
	cfgX := mustParse(t, outX)
	xhttp := cfgX["outbounds"].([]any)[0].(map[string]any)["streamSettings"].(map[string]any)["xhttpSettings"].(map[string]any)
	extra := xhttp["extra"].(map[string]any)
	if extra["sessionIDPlacement"] != "random" {
		t.Fatalf("xhttp key rename must be applied:\n%s", outX)
	}
	if _, ok := extra["sessionPlacement"]; ok {
		t.Fatalf("old xhttp key must be removed:\n%s", outX)
	}
}

// TestNormalizeXHTTP: направление переименования привязано к пину 26.9.9 —
// канонические имена sessionIDPlacement/sessionIDKey; устаревшие
// sessionPlacement/sessionKey (ядра 26.11+) переименовываются в
// канонические, канонические не трогаются.
func TestNormalizeXHTTP(t *testing.T) {
	extraCfg := func(extra string) string {
		return fmt.Sprintf(`{"outbounds": [{"tag": "p", "protocol": "vless", "settings": {"vnext": [{"address": "a.example", "port": 443, "users": [{"id": "uuid-1"}]}]}, "streamSettings": {"network": "xhttp", "xhttpSettings": {"extra": %s}}}]}`, extra)
	}

	// канонические ключи (конфиг «Белый интернет»: sessionIDKey и др.) —
	// байт-в-байт
	canonical := extraCfg(`{"sessionIDPlacement": "random", "sessionIDKey": "sid", "seqKey": "q", "xPaddingKey": "p"}`)
	if out := normalizeXHTTP(canonical); out != canonical {
		t.Fatalf("canonical xhttp keys must be unchanged:\n%s", out)
	}

	// устаревшие ключи -> канонические (значение переносится, старое
	// удаляется)
	out := normalizeXHTTP(extraCfg(`{"sessionKey": "sid", "sessionPlacement": "random"}`))
	extra := mustParse(t, out)["outbounds"].([]any)[0].(map[string]any)["streamSettings"].(map[string]any)["xhttpSettings"].(map[string]any)["extra"].(map[string]any)
	if extra["sessionIDKey"] != "sid" || extra["sessionIDPlacement"] != "random" {
		t.Fatalf("old xhttp keys must be renamed to canonical: %v", extra)
	}
	if _, ok := extra["sessionKey"]; ok {
		t.Fatalf("sessionKey must be removed: %v", extra)
	}
	if _, ok := extra["sessionPlacement"]; ok {
		t.Fatalf("sessionPlacement must be removed: %v", extra)
	}

	// оба ключа — остаётся канонический, старый просто удаляется
	out = normalizeXHTTP(extraCfg(`{"sessionKey": "old", "sessionIDKey": "new"}`))
	extra = mustParse(t, out)["outbounds"].([]any)[0].(map[string]any)["streamSettings"].(map[string]any)["xhttpSettings"].(map[string]any)["extra"].(map[string]any)
	if extra["sessionIDKey"] != "new" {
		t.Fatalf("canonical sessionIDKey must win: %v", extra)
	}
	if _, ok := extra["sessionKey"]; ok {
		t.Fatalf("old sessionKey must be dropped: %v", extra)
	}

	// без extra / без xhttpSettings / без streamSettings / невалидный JSON —
	// не тронуты
	for _, in := range []string{
		`{"outbounds": [{"tag": "p", "protocol": "vless", "settings": {"vnext": [{"address": "a.example", "port": 443, "users": [{"id": "u"}]}]}, "streamSettings": {"network": "xhttp", "xhttpSettings": {}}}]}`,
		`{"outbounds": [{"tag": "p", "protocol": "vless", "settings": {"vnext": [{"address": "a.example", "port": 443, "users": [{"id": "u"}]}]}, "streamSettings": {"network": "tcp"}}]}`,
		`{"outbounds": [{"tag": "d", "protocol": "freedom"}]}`,
		"{not json",
	} {
		if out := normalizeXHTTP(in); out != in {
			t.Fatalf("config without xhttp extra must be unchanged:\n%s", out)
		}
	}
}

// Конфиг с плоскими settings для серверных протоколов (панели на новых
// ядрах): socks/trojan/shadowsocks/http.
const flatServerOutboundConfig = `{
  "inbounds": [{"tag": "tun", "port": 0, "protocol": "tun"}],
  "outbounds": [
    {"tag": "socks-out", "protocol": "socks", "settings": {"address": "socks.example.com", "port": 1080, "user": "u1", "pass": "p1", "level": 2, "email": "s@x"}, "streamSettings": {"network": "tcp"}},
    {"tag": "socks-noauth", "protocol": "socks", "settings": {"address": "socks2.example.com", "port": 1080}},
    {"tag": "trojan-out", "protocol": "trojan", "settings": {"address": "trojan.example.com", "port": 443, "password": "pw1", "flow": "", "level": 1, "email": "t@x"}, "streamSettings": {"network": "tcp", "security": "tls"}},
    {"tag": "ss-out", "protocol": "shadowsocks", "settings": {"address": "ss.example.com", "port": 8388, "method": "aes-256-gcm", "password": "sspw", "ivCheck": true, "uot": true}},
    {"tag": "http-out", "protocol": "http", "settings": {"address": "http.example.com", "port": 8080, "user": "hu", "pass": "hp", "headers": {"X-Test": "1"}}}
  ]
}`

// Тот же набор в классическом формате servers[].
const serverOutboundConfig = `{
  "inbounds": [{"tag": "tun", "port": 0, "protocol": "tun"}],
  "outbounds": [
    {"tag": "socks-out", "protocol": "socks", "settings": {"servers": [{"address": "socks.example.com", "port": 1080, "users": [{"user": "u1", "pass": "p1", "level": 2, "email": "s@x"}]}]}},
    {"tag": "trojan-out", "protocol": "trojan", "settings": {"servers": [{"address": "trojan.example.com", "port": 443, "password": "pw1", "level": 1, "email": "t@x"}]}},
    {"tag": "ss-out", "protocol": "shadowsocks", "settings": {"servers": [{"address": "ss.example.com", "port": 8388, "method": "aes-256-gcm", "password": "sspw"}]}}
  ]
}`

// TestNormalizeOutboundFormatsFlatServers: плоские socks/trojan/
// shadowsocks/http -> servers[]; поля на местах (users[0] для socks/http,
// уровень target для trojan/shadowsocks), плоские ключи удалены,
// streamSettings/tag сохранены, неизвестные ключи (ivCheck/uot/headers)
// остаются в settings.
func TestNormalizeOutboundFormatsFlatServers(t *testing.T) {
	out := normalizeOutboundFormats(flatServerOutboundConfig)
	if out == flatServerOutboundConfig {
		t.Fatalf("flat server config must be converted")
	}
	cfg := mustParse(t, out)
	obs := cfg["outbounds"].([]any)
	if len(obs) != 5 {
		t.Fatalf("outbounds count must stay 5, got %d", len(obs))
	}

	// socks с user/pass: users[0] = {user, pass, level, email}
	socks := obs[0].(map[string]any)
	socksSettings := socks["settings"].(map[string]any)
	for _, key := range []string{"address", "port", "user", "pass", "level", "email"} {
		if _, ok := socksSettings[key]; ok {
			t.Fatalf("flat key %q must be moved out of socks settings", key)
		}
	}
	srv := socksSettings["servers"].([]any)[0].(map[string]any)
	if srv["address"] != "socks.example.com" || srv["port"] != float64(1080) {
		t.Fatalf("socks server address/port wrong: %v/%v", srv["address"], srv["port"])
	}
	users := srv["users"].([]any)
	if len(users) != 1 {
		t.Fatalf("socks server must have 1 user, got %d", len(users))
	}
	user := users[0].(map[string]any)
	if user["user"] != "u1" || user["pass"] != "p1" || user["level"] != float64(2) || user["email"] != "s@x" {
		t.Fatalf("socks user fields wrong: %v", user)
	}
	if _, ok := socks["streamSettings"].(map[string]any); !ok {
		t.Fatalf("socks streamSettings must be preserved")
	}

	// socks без user/pass: servers[0] БЕЗ users
	socks2 := obs[1].(map[string]any)["settings"].(map[string]any)
	srv2 := socks2["servers"].([]any)[0].(map[string]any)
	if _, ok := srv2["users"]; ok {
		t.Fatalf("socks without user/pass must have no users array")
	}
	if srv2["address"] != "socks2.example.com" {
		t.Fatalf("socks2 server address wrong: %v", srv2["address"])
	}

	// trojan: все поля на уровне target, users нет
	trojan := obs[2].(map[string]any)
	trojanSettings := trojan["settings"].(map[string]any)
	for _, key := range []string{"address", "port", "password", "flow", "level", "email"} {
		if _, ok := trojanSettings[key]; ok {
			t.Fatalf("flat key %q must be moved out of trojan settings", key)
		}
	}
	srvT := trojanSettings["servers"].([]any)[0].(map[string]any)
	if srvT["address"] != "trojan.example.com" || srvT["port"] != float64(443) {
		t.Fatalf("trojan server address/port wrong: %v/%v", srvT["address"], srvT["port"])
	}
	if srvT["password"] != "pw1" || srvT["level"] != float64(1) || srvT["email"] != "t@x" {
		t.Fatalf("trojan server fields wrong: %v", srvT)
	}
	if _, ok := srvT["users"]; ok {
		t.Fatalf("trojan server must have no users array")
	}

	// shadowsocks: method/password на уровне target; ivCheck/uot в 26.9.9
	// не существуют — остаются в settings
	ss := obs[3].(map[string]any)["settings"].(map[string]any)
	srvS := ss["servers"].([]any)[0].(map[string]any)
	if srvS["address"] != "ss.example.com" || srvS["port"] != float64(8388) {
		t.Fatalf("ss server address/port wrong: %v/%v", srvS["address"], srvS["port"])
	}
	if srvS["method"] != "aes-256-gcm" || srvS["password"] != "sspw" {
		t.Fatalf("ss server method/password wrong: %v", srvS)
	}
	if ss["ivCheck"] != true || ss["uot"] != true {
		t.Fatalf("unknown ss keys must stay in settings: %v", ss)
	}

	// http: users[0] = {user, pass}; headers остаются в settings
	httpOb := obs[4].(map[string]any)["settings"].(map[string]any)
	srvH := httpOb["servers"].([]any)[0].(map[string]any)
	if srvH["address"] != "http.example.com" || srvH["port"] != float64(8080) {
		t.Fatalf("http server address/port wrong: %v/%v", srvH["address"], srvH["port"])
	}
	userH := srvH["users"].([]any)[0].(map[string]any)
	if userH["user"] != "hu" || userH["pass"] != "hp" {
		t.Fatalf("http user fields wrong: %v", userH)
	}
	if hdr, _ := httpOb["headers"].(map[string]any); hdr == nil || hdr["X-Test"] != "1" {
		t.Fatalf("http headers must stay in settings: %v", httpOb["headers"])
	}
}

// TestNormalizeOutboundFormatsServersIdempotent: конфиг с servers[] —
// байт-в-байт без изменений.
func TestNormalizeOutboundFormatsServersIdempotent(t *testing.T) {
	if out := normalizeOutboundFormats(serverOutboundConfig); out != serverOutboundConfig {
		t.Fatalf("servers config must be returned unchanged:\n%s", out)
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
