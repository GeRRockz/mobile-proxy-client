package main

import "encoding/json"

// normalizeConfig — полная цепочка нормализации конфига перед ядром:
// normalizeXHTTP (устаревшие ключи XHTTP extra) + normalizeOutboundFormats
// (плоские outbound settings -> классический формат). Вызывается во всех
// точках, где конфиг панели попадает в ядро: startXray и pingOne.
func normalizeConfig(configJSON string) string {
	return normalizeOutboundFormats(normalizeXHTTP(configJSON))
}

// outboundFlatSpec — как плоские settings outbound'а одного протокола
// переносятся в классический формат. oldKey — имя массива классического
// формата ("vnext" для vless/vmess, "servers" для остальных); server —
// поля на уровне элемента массива; user — поля users[0] (объединённый
// пользователь: protocol.User разбирает level/email, аккаунт протокола —
// свои поля); userIf — поля, чьё наличие создаёт users (пусто — users
// создаётся всегда; для socks/http — только при user/pass, как в мостах
// ядра).
type outboundFlatSpec struct {
	oldKey string
	server []string
	user   []string
	userIf []string
}

// outboundFlatSpecs — карта переноса по протоколам. Состав полей сверен со
// структурами разбора нашего пина ядра (release/v26.9.9-fed.2):
//   - vless  (infra/conf/vless.go: VLessOutboundConfig -> VLessOutboundVnext,
//     users[0] = protocol.User + vless.Account);
//   - vmess  (infra/conf/vmess.go: VMessOutboundConfig -> VMessOutboundTarget,
//     users[0] = protocol.User + VMessAccount; alterId в этой версии
//     отсутствует — не переносится);
//   - socks  (infra/conf/socks.go: SocksClientConfig -> SocksRemoteConfig,
//     users[0] = protocol.User + SocksAccount{user,pass});
//   - trojan (infra/conf/trojan.go: TrojanClientConfig -> TrojanServerTarget
//     {address,port,level,email,password,flow} — без users);
//   - shadowsocks (infra/conf/shadowsocks.go: ShadowsocksClientConfig ->
//     ShadowsocksServerTarget {address,port,level,email,method,password};
//     ivCheck/uot в 26.9.9 не существуют — остаются в settings);
//   - http   (infra/conf/http.go: HTTPClientConfig -> HTTPRemoteConfig,
//     users[0] = protocol.User + HTTPAccount{user,pass};
//     headers живут на уровне settings в обоих форматах — не переносится).
var outboundFlatSpecs = map[string]outboundFlatSpec{
	"vless": {oldKey: "vnext", server: []string{"address", "port"},
		user: []string{"id", "flow", "encryption", "level", "email"}},
	"vmess": {oldKey: "vnext", server: []string{"address", "port"},
		user: []string{"id", "security", "experiments", "level", "email"}},
	"socks": {oldKey: "servers", server: []string{"address", "port"},
		user: []string{"user", "pass", "level", "email"}, userIf: []string{"user", "pass"}},
	"http": {oldKey: "servers", server: []string{"address", "port"},
		user: []string{"user", "pass", "level", "email"}, userIf: []string{"user", "pass"}},
	"trojan": {oldKey: "servers",
		server: []string{"address", "port", "level", "email", "password", "flow"}},
	"shadowsocks": {oldKey: "servers",
		server: []string{"address", "port", "level", "email", "method", "password"}},
}

// normalizeOutboundFormats — канонизирует плоские settings (address/port/…)
// outbound'ов к классическому формату: vnext[] для vless/vmess, servers[]
// для socks/trojan/shadowsocks/http.
//
// ВАЖНО: направление нормализации привязано к пину ядра. Текущий пин —
// release/v26.9.9-fed.2 (Xray 26.9.9): эта версия принимает оба формата для
// всех шести протоколов (мосты `if v.Address != nil { v.Servers = … }`), но
// канонический для неё — старый (vnext/servers). main-ветка форка
// (Xray 26.11.9) старый формат полностью вырезала — при апгрейде пина
// направление нужно инвертировать (vnext/servers -> плоский), иначе
// конфиги старых панелей перестанут парситься.
//
// Правила: только outbounds с поддерживаемым protocol; settings без
// старого ключа (vnext/servers), но с "address" — плоские поля
// переносятся и УДАЛЯЮТСЯ из settings (оставленный плоский address
// заставил бы мост ядра перезаписать собранный массив и проигнорировать
// его); старый формат уже есть — не трогаем (идемпотентность); inbounds
// не трогаем — сюда приходят только клиентские конфиги. Прочие поля
// outbound'а (tag, streamSettings, mux…) и неизвестные ключи settings
// остаются как есть. При любой ошибке — исходная строка без изменений.
func normalizeOutboundFormats(configJSON string) string {
	var cfg map[string]any
	if err := json.Unmarshal([]byte(configJSON), &cfg); err != nil {
		return configJSON
	}
	changed := false
	outbounds, _ := cfg["outbounds"].([]any)
	for _, obAny := range outbounds {
		ob, _ := obAny.(map[string]any)
		if ob == nil {
			continue
		}
		proto, _ := ob["protocol"].(string)
		spec, supported := outboundFlatSpecs[proto]
		if !supported {
			continue
		}
		settings, _ := ob["settings"].(map[string]any)
		if settings == nil {
			continue
		}
		if _, hasOld := settings[spec.oldKey]; hasOld {
			continue
		}
		if addr, _ := settings["address"].(string); addr == "" {
			continue
		}
		if flatSettingsToOldFormat(spec, settings) {
			changed = true
		}
	}
	if !changed {
		return configJSON
	}
	b, err := json.Marshal(cfg)
	if err != nil {
		return configJSON
	}
	return string(b)
}

// flatSettingsToOldFormat — перенос плоских полей settings в старый формат
// по spec (мутация на месте, всегда true при вызове после проверок
// normalizeOutboundFormats). address/port — на уровень элемента vnext/
// servers; user-поля — в users[0]. Для socks/http users создаётся только
// при наличии user/pass (зеркалит мосты ядра); level/email без user/pass
// остаются в settings — ядром они в обоих форматах не читаются.
func flatSettingsToOldFormat(spec outboundFlatSpec, settings map[string]any) bool {
	server := map[string]any{}
	for _, field := range spec.server {
		if v, ok := settings[field]; ok {
			server[field] = v
			delete(settings, field)
		}
	}
	if len(spec.user) > 0 {
		createUsers := len(spec.userIf) == 0
		if !createUsers {
			for _, field := range spec.userIf {
				if _, ok := settings[field]; ok {
					createUsers = true
					break
				}
			}
		}
		if createUsers {
			user := map[string]any{}
			for _, field := range spec.user {
				if v, ok := settings[field]; ok {
					user[field] = v
					delete(settings, field)
				}
			}
			server["users"] = []any{user}
		}
	}
	settings[spec.oldKey] = []any{server}
	return true
}
