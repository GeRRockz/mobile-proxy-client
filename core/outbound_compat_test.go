package main

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/xtls/xray-core/core"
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

	// splithttpSettings — алиас xhttpSettings (оба json-тега на StreamConfig
	// в 26.9.9), extra в нём нормализуется той же логикой
	inS := `{"outbounds": [{"tag": "p", "protocol": "vless", "settings": {"vnext": [{"address": "a.example", "port": 443, "users": [{"id": "uuid-1"}]}]}, "streamSettings": {"network": "splithttp", "splithttpSettings": {"extra": {"sessionKey": "sid"}}}}]}`
	outS := normalizeXHTTP(inS)
	extraS := mustParse(t, outS)["outbounds"].([]any)[0].(map[string]any)["streamSettings"].(map[string]any)["splithttpSettings"].(map[string]any)["extra"].(map[string]any)
	if extraS["sessionIDKey"] != "sid" {
		t.Fatalf("splithttpSettings extra must be normalized: %v", extraS)
	}
	if _, ok := extraS["sessionKey"]; ok {
		t.Fatalf("splithttpSettings sessionKey must be removed: %v", extraS)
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
    {"tag": "trojan-out", "protocol": "trojan", "settings": {"address": "trojan.example.com", "port": 443, "password": "pw1", "flow": "xtls-rprx-vision", "level": 1, "email": "t@x"}, "streamSettings": {"network": "tcp", "security": "tls"}},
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
	// flow выкинут: непустой TrojanServerTarget.Flow в 26.9.9 — ошибка
	// «Flow for Trojan removed»
	if _, ok := srvT["flow"]; ok {
		t.Fatalf("trojan flow must be dropped from server target")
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

// TestNormalizeOutboundFormatsVlessAccountExtras:
//   - flat vless с reverse остаётся в simplified-формате (байт-в-байт):
//     vnext-путь 26.9.9 отвергает reverse в пользователе, flat-путь
//     разбирает его нативно — проверяем реальной загрузкой (LoadConfig +
//     core.New, как TestNormalizeTrojanFlowDropped);
//   - flat vless без reverse, но с testpre/testseed → vnext, поля в
//     users[0] (json-теги vless.Account) — тоже грузится.
func TestNormalizeOutboundFormatsVlessAccountExtras(t *testing.T) {
	// vless с reverse: simplified-формат остаётся как есть (sniffing
	// внутри reverse — конф-формат, infra/conf разбирает сам)
	withReverse := `{"outbounds": [{"tag": "p", "protocol": "vless", "settings": {
  "address": "a.example", "port": 443, "id": "12345678-1234-1234-1234-123456789abc", "encryption": "none",
  "reverse": {"tag": "rev", "sniffing": {"enabled": true, "destOverride": ["http"], "metadataOnly": true, "routeOnly": true, "domainsExcluded": ["a.com"]}}
}}]}`
	if out := normalizeOutboundFormats(withReverse); out != withReverse {
		t.Fatalf("vless with reverse must stay in simplified format:\n%s", out)
	}
	if inst, err := loadXrayInstance(withReverse); err != nil {
		t.Fatalf("simplified vless with reverse must load on 26.9.9: %v", err)
	} else {
		_ = inst.Close()
	}

	// vless без reverse, с testpre/testseed → vnext; грузится
	withExtras := `{"outbounds": [{"tag": "p", "protocol": "vless", "settings": {
  "address": "a.example", "port": 443, "id": "12345678-1234-1234-1234-123456789abc", "encryption": "none",
  "testpre": 3, "testseed": [1, 2, 3]
}}]}`
	out := normalizeOutboundFormats(withExtras)
	if out == withExtras {
		t.Fatalf("vless without reverse must be converted to vnext")
	}
	cfg := mustParse(t, out)
	settings := cfg["outbounds"].([]any)[0].(map[string]any)["settings"].(map[string]any)
	for _, key := range []string{"address", "port", "id", "testpre", "testseed"} {
		if _, ok := settings[key]; ok {
			t.Fatalf("flat key %q must be moved out of settings", key)
		}
	}
	user := settings["vnext"].([]any)[0].(map[string]any)["users"].([]any)[0].(map[string]any)
	if user["id"] != "12345678-1234-1234-1234-123456789abc" {
		t.Fatalf("id must be moved to user, got %v", user["id"])
	}
	if user["encryption"] != "none" {
		t.Fatalf("encryption must be moved to user, got %v", user["encryption"])
	}
	if user["testpre"] != float64(3) {
		t.Fatalf("testpre must be moved to user, got %v", user["testpre"])
	}
	if seed, _ := user["testseed"].([]any); len(seed) != 3 || seed[0] != float64(1) {
		t.Fatalf("testseed must be moved to user, got %v", user["testseed"])
	}
	if inst, err := loadXrayInstance(out); err != nil {
		t.Fatalf("vnext vless with testpre/testseed must load on 26.9.9: %v", err)
	} else {
		_ = inst.Close()
	}
}

// loadXrayInstance — загрузка конфига через LoadConfig + core.New (сеть не
// трогается: сборка vless/trojan outbound офлайн). Хелпер тестов
// нормализатора — ловит ошибки формата на реальном ядре пина.
func loadXrayInstance(configJSON string) (*core.Instance, error) {
	config, err := core.LoadConfig("json", strings.NewReader(configJSON))
	if err != nil {
		return nil, fmt.Errorf("load config: %w", err)
	}
	server, err := core.New(config)
	if err != nil {
		return nil, fmt.Errorf("new instance: %w", err)
	}
	return server, nil
}

// TestNormalizeOutboundFormatsMultiplex: settings.multiplex (формат
// 26.11.9) -> top-level mux {enabled:true, concurrency,
// xudpConcurrency, xudpProxyUDP443}; применяется и к уже-старому формату;
// существующий top-level mux не затирается (multiplex просто удаляется).
func TestNormalizeOutboundFormatsMultiplex(t *testing.T) {
	// плоский vless с multiplex
	in := `{"outbounds": [{"tag": "p", "protocol": "vless", "settings": {"address": "a.example", "port": 443, "id": "u", "multiplex": {"concurrency": 8, "xudpConcurrency": 4, "xudpProxyUDP443": "allow"}}}]}`
	out := normalizeOutboundFormats(in)
	cfg := mustParse(t, out)
	ob := cfg["outbounds"].([]any)[0].(map[string]any)
	mux, _ := ob["mux"].(map[string]any)
	if mux == nil || mux["enabled"] != true || mux["concurrency"] != float64(8) || mux["xudpConcurrency"] != float64(4) || mux["xudpProxyUDP443"] != "allow" {
		t.Fatalf("mux must be created from multiplex: %v", mux)
	}
	if _, ok := ob["settings"].(map[string]any)["multiplex"]; ok {
		t.Fatalf("multiplex must be removed from settings")
	}

	// vnext-формат (старый) с multiplex — тоже конвертируется
	inV := `{"outbounds": [{"tag": "p", "protocol": "vmess", "settings": {"vnext": [{"address": "a.example", "port": 443, "users": [{"id": "u"}]}], "multiplex": {"concurrency": -1}}}]}`
	outV := normalizeOutboundFormats(inV)
	cfgV := mustParse(t, outV)
	obV := cfgV["outbounds"].([]any)[0].(map[string]any)
	muxV, _ := obV["mux"].(map[string]any)
	if muxV == nil || muxV["concurrency"] != float64(-1) {
		t.Fatalf("vmess mux must be created from multiplex: %v", muxV)
	}
	// vnext сохранён
	if _, ok := obV["settings"].(map[string]any)["vnext"].([]any)[0].(map[string]any)["address"]; !ok {
		t.Fatalf("vnext must stay after mux conversion")
	}

	// существующий top-level mux не затирается
	inM := `{"outbounds": [{"tag": "p", "protocol": "vless", "mux": {"enabled": true, "concurrency": 2}, "settings": {"vnext": [{"address": "a.example", "port": 443, "users": [{"id": "u"}]}], "multiplex": {"concurrency": 8}}}]}`
	outM := normalizeOutboundFormats(inM)
	cfgM := mustParse(t, outM)
	obM := cfgM["outbounds"].([]any)[0].(map[string]any)
	muxM, _ := obM["mux"].(map[string]any)
	if muxM["concurrency"] != float64(2) {
		t.Fatalf("existing top-level mux must win: %v", muxM)
	}
	if _, ok := obM["settings"].(map[string]any)["multiplex"]; ok {
		t.Fatalf("multiplex must be dropped when top-level mux exists")
	}

	// без multiplex — байт-в-байт (идемпотентность старых кейсов)
	if outN := normalizeOutboundFormats(vnextOutboundConfig); outN != vnextOutboundConfig {
		t.Fatalf("config without multiplex must be unchanged")
	}
}

// TestNormalizeTrojanFlowDropped: сырой плоский trojan с flow не грузится
// на 26.9.9 (ошибка «Flow for Trojan removed»), после нормализации —
// грузится (flow выкинут).
func TestNormalizeTrojanFlowDropped(t *testing.T) {
	flat := `{
  "inbounds": [{"tag": "tun", "port": 0, "protocol": "tun", "settings": {"mtu": 1500}}],
  "outbounds": [
    {"tag": "proxy", "protocol": "trojan", "settings": {"address": "t.example", "port": 443, "password": "pw", "flow": "xtls-rprx-vision"}},
    {"tag": "direct", "protocol": "freedom"}
  ]
}`
	// без нормализации — ошибка removed-фичи
	if inst, err := loadXrayInstance(flat); err == nil {
		_ = inst.Close()
		t.Fatalf("raw flat trojan with flow must fail on 26.9.9 (removed feature)")
	} else {
		t.Logf("raw flat trojan error (expected): %v", err)
	}

	// после нормализации — грузится
	normalized := normalizeOutboundFormats(flat)
	if inst, err := loadXrayInstance(normalized); err != nil {
		t.Fatalf("normalized trojan must load: %v", err)
	} else {
		_ = inst.Close()
	}
}

// TestNormalizeTrojanServersFlow: flow вычищается и из уже-существующего
// формата servers[] (конфиг старой панели с legacy-полем) — идемпотентно,
// остальное не трогается. Чистку в нескольких серверах проверяем
// структурно (ядро 26.9.9 многосерверный servers[] отвергает само);
// LoadConfig-прогон — на односерверном конфиге (с flow — ошибка,
// вычищенный — грузится).
func TestNormalizeTrojanServersFlow(t *testing.T) {
	withFlow := `{"outbounds": [{"tag": "p", "protocol": "trojan", "settings": {"servers": [
  {"address": "t.example", "port": 443, "password": "pw", "flow": "xtls-rprx-vision", "users": [{"id": "u", "flow": "legacy"}]},
  {"address": "t2.example", "port": 443, "password": "pw2"}
]}}]}`
	out := normalizeOutboundFormats(withFlow)
	cfg := mustParse(t, out)
	servers := cfg["outbounds"].([]any)[0].(map[string]any)["settings"].(map[string]any)["servers"].([]any)
	if len(servers) != 2 {
		t.Fatalf("servers count must stay 2, got %d", len(servers))
	}
	s1 := servers[0].(map[string]any)
	if _, ok := s1["flow"]; ok {
		t.Fatalf("flow must be cleaned from server entry")
	}
	users, _ := s1["users"].([]any)
	if u, ok := users[0].(map[string]any); ok {
		if _, has := u["flow"]; has {
			t.Fatalf("flow must be cleaned from server user")
		}
		if u["id"] != "u" {
			t.Fatalf("user id must stay: %v", u)
		}
	}
	s2 := servers[1].(map[string]any)
	if _, ok := s2["flow"]; ok {
		t.Fatalf("second server must stay without flow")
	}
	if s2["address"] != "t2.example" || s2["password"] != "pw2" {
		t.Fatalf("second server fields must stay: %v", s2)
	}

	// идемпотентность
	out2 := normalizeOutboundFormats(out)
	if out2 != out {
		t.Fatalf("flow cleaning must be idempotent:\n%s", out2)
	}

	// Многосерверный servers[] ядро 26.9.9 отвергает само («should have one
	// and only one member») — чистку в нескольких серверах проверяем только
	// структурно (выше); LoadConfig-прогон — на ОДНОСЕРВЕРНОМ конфиге.
	singleFlow := `{"outbounds": [{"tag": "p", "protocol": "trojan", "settings": {"servers": [{"address": "t.example", "port": 443, "password": "pw", "flow": "xtls-rprx-vision"}]}}]}`
	if inst, err := loadXrayInstance(singleFlow); err == nil {
		_ = inst.Close()
		t.Fatalf("raw single-server trojan with flow must fail on 26.9.9")
	}
	singleCleaned := normalizeOutboundFormats(singleFlow)
	if inst, err := loadXrayInstance(singleCleaned); err != nil {
		t.Fatalf("cleaned single-server trojan must load: %v", err)
	} else {
		_ = inst.Close()
	}

	// servers[] без flow — байт-в-байт
	noFlow := `{"outbounds": [{"tag": "p", "protocol": "trojan", "settings": {"servers": [{"address": "t.example", "port": 443, "password": "pw"}]}}]}`
	if outN := normalizeOutboundFormats(noFlow); outN != noFlow {
		t.Fatalf("trojan servers without flow must be unchanged:\n%s", outN)
	}
}

// TestNormalizeLogLevel: logLevel (имя 26.11.9) -> loglevel (каноническое
// для 26.9.9); оба ключа — loglevel побеждает; loglevel уже есть / log
// отсутствует / не-объект — байт-в-байт.
func TestNormalizeLogLevel(t *testing.T) {
	// logLevel -> loglevel
	in := `{"log": {"logLevel": "warning"}, "outbounds": [{"tag": "d", "protocol": "freedom"}]}`
	out := normalizeLogLevel(in)
	cfg := mustParse(t, out)
	log := cfg["log"].(map[string]any)
	if log["loglevel"] != "warning" {
		t.Fatalf("logLevel must be renamed to loglevel: %v", log)
	}
	if _, ok := log["logLevel"]; ok {
		t.Fatalf("logLevel must be removed: %v", log)
	}

	// оба ключа — loglevel побеждает, logLevel удаляется
	in2 := `{"log": {"logLevel": "debug", "loglevel": "warning"}}`
	out2 := normalizeLogLevel(in2)
	log2 := mustParse(t, out2)["log"].(map[string]any)
	if log2["loglevel"] != "warning" {
		t.Fatalf("loglevel must win: %v", log2)
	}

	// канонический loglevel / нет секции log / log не объект / битый JSON —
	// байт-в-байт
	for _, in := range []string{
		`{"log": {"loglevel": "info"}, "outbounds": [{"tag": "d", "protocol": "freedom"}]}`,
		`{"outbounds": [{"tag": "d", "protocol": "freedom"}]}`,
		`{"log": "nope"}`,
		`{"log": null}`,
		"{not json",
	} {
		if out := normalizeLogLevel(in); out != in {
			t.Fatalf("config must be unchanged:\n%s", out)
		}
	}
}

// TestNormalizeOutboundFormatsFirewall: freedom.settings.firewall (формат
// 26.11.9) -> settings.finalRules (26.9.9); маппится action/network/port/
// ip + delay|blockDelay -> blockDelay; reply/logLevel выкидываются;
// firewall приоритетнее существующего finalRules (в т.ч. пустой firewall);
// firewall не-массив / не-объекты в правилах / отсутствие firewall — не
// трогаем.
func TestNormalizeOutboundFormatsFirewall(t *testing.T) {
	in := `{"outbounds": [{"tag": "d", "protocol": "freedom", "settings": {"domainStrategy": "UseIP", "firewall": [
  {"action": "block", "network": "tcp,udp", "port": "80-90", "ip": ["geoip:cn"], "delay": {"min": 10, "max": 20}, "logLevel": "info", "reply": {"type": "http"}},
  {"action": "allow", "network": "udp", "blockDelay": {"min": 1, "max": 2}}
]}}]}`
	out := normalizeOutboundFormats(in)
	cfg := mustParse(t, out)
	settings := cfg["outbounds"].([]any)[0].(map[string]any)["settings"].(map[string]any)
	if _, ok := settings["firewall"]; ok {
		t.Fatalf("firewall must be removed from settings")
	}
	if settings["domainStrategy"] != "UseIP" {
		t.Fatalf("domainStrategy must stay")
	}
	rules, _ := settings["finalRules"].([]any)
	if len(rules) != 2 {
		t.Fatalf("expected 2 finalRules, got %d", len(rules))
	}
	r1 := rules[0].(map[string]any)
	if r1["action"] != "block" || r1["network"] != "tcp,udp" || r1["port"] != "80-90" {
		t.Fatalf("rule1 fields must be mapped 1:1: %v", r1)
	}
	if ip, _ := r1["ip"].([]any); len(ip) != 1 || ip[0] != "geoip:cn" {
		t.Fatalf("rule1 ip must be mapped: %v", r1["ip"])
	}
	// delay -> blockDelay
	if bd, _ := r1["blockDelay"].(map[string]any); bd == nil || bd["min"] != float64(10) {
		t.Fatalf("delay must be mapped to blockDelay: %v", r1["blockDelay"])
	}
	// reply/logLevel выкинуты
	if _, ok := r1["reply"]; ok {
		t.Fatalf("reply must be dropped: %v", r1)
	}
	if _, ok := r1["logLevel"]; ok {
		t.Fatalf("logLevel must be dropped: %v", r1)
	}
	r2 := rules[1].(map[string]any)
	if bd, _ := r2["blockDelay"].(map[string]any); bd == nil || bd["min"] != float64(1) {
		t.Fatalf("blockDelay must be kept: %v", r2["blockDelay"])
	}

	// firewall побеждает над существующим finalRules (семантика 26.11.9)
	inBoth := `{"outbounds": [{"tag": "d", "protocol": "freedom", "settings": {"finalRules": [{"action": "allow"}], "firewall": [{"action": "block", "network": "tcp"}]}}]}`
	outBoth := normalizeOutboundFormats(inBoth)
	rulesBoth := mustParse(t, outBoth)["outbounds"].([]any)[0].(map[string]any)["settings"].(map[string]any)["finalRules"].([]any)
	if len(rulesBoth) != 1 || rulesBoth[0].(map[string]any)["action"] != "block" {
		t.Fatalf("firewall must win over finalRules: %v", rulesBoth)
	}

	// ПУСТОЙ firewall побеждает (семантика 26.11.9): firewall удаляется,
	// finalRules заменяется пустым массивом — даже если finalRules был
	inEmpty := `{"outbounds": [{"tag": "d", "protocol": "freedom", "settings": {"finalRules": [{"action": "allow"}], "firewall": []}}]}`
	outEmpty := normalizeOutboundFormats(inEmpty)
	settingsEmpty := mustParse(t, outEmpty)["outbounds"].([]any)[0].(map[string]any)["settings"].(map[string]any)
	if _, ok := settingsEmpty["firewall"]; ok {
		t.Fatalf("empty firewall must be removed")
	}
	if rules, _ := settingsEmpty["finalRules"].([]any); len(rules) != 0 {
		t.Fatalf("empty firewall must replace finalRules with [], got %v", settingsEmpty["finalRules"])
	}
	inEmpty2 := `{"outbounds": [{"tag": "d", "protocol": "freedom", "settings": {"firewall": []}}]}`
	outEmpty2 := normalizeOutboundFormats(inEmpty2)
	if rules, _ := mustParse(t, outEmpty2)["outbounds"].([]any)[0].(map[string]any)["settings"].(map[string]any)["finalRules"].([]any); len(rules) != 0 {
		t.Fatalf("standalone empty firewall must become finalRules: []")
	}

	// firewall не-массив / не-объекты в правилах / без firewall — не тронуты
	for _, in := range []string{
		`{"outbounds": [{"tag": "d", "protocol": "freedom", "settings": {"firewall": "nope"}}]}`,
		`{"outbounds": [{"tag": "d", "protocol": "freedom", "settings": {"firewall": ["nope"]}}]}`,
		`{"outbounds": [{"tag": "d", "protocol": "freedom", "settings": {"domainStrategy": "AsIs"}}]}`,
	} {
		if out := normalizeOutboundFormats(in); out != in {
			t.Fatalf("config must be unchanged:\n%s", out)
		}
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
