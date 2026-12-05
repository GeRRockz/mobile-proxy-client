package main

import "encoding/json"

// normalizeConfig — полная цепочка нормализации конфига перед ядром:
// normalizeLogLevel (logLevel -> loglevel), normalizeXHTTP (устаревшие
// ключи XHTTP extra) + normalizeOutboundFormats (плоские outbound
// settings -> классический формат). Вызывается во всех точках, где конфиг
// панели попадает в ядро: startXray и pingOne.
func normalizeConfig(configJSON string) string {
	return normalizeOutboundFormats(normalizeXHTTP(normalizeLogLevel(configJSON)))
}

// normalizeLogLevel — переименовывает log.logLevel (имя секции log в
// 26.11.9) в log.loglevel — единственное имя, которое разбирает наш пин
// 26.9.9 (infra/conf/log.go: `json:"loglevel"`); там logLevel молча
// игнорируется и уровень лога теряется. Канонический loglevel не
// затирается; при обоих ключах logLevel просто удаляется. Направление
// привязано к пину — при апгрейде на 26.11+ пересмотреть.
func normalizeLogLevel(configJSON string) string {
	var cfg map[string]any
	if err := json.Unmarshal([]byte(configJSON), &cfg); err != nil {
		return configJSON
	}
	log, _ := cfg["log"].(map[string]any)
	if log == nil {
		return configJSON
	}
	v, has := log["logLevel"]
	if !has {
		return configJSON
	}
	delete(log, "logLevel")
	if _, exists := log["loglevel"]; !exists {
		log["loglevel"] = v
	}
	b, err := json.Marshal(cfg)
	if err != nil {
		return configJSON
	}
	return string(b)
}

// outboundFlatSpec — как плоские settings outbound'а одного протокола
// переносятся в классический формат. oldKey — имя массива классического
// формата ("vnext" для vless/vmess, "servers" для остальных); server —
// поля на уровне элемента массива; user — поля users[0] (объединённый
// пользователь: protocol.User разбирает level/email, аккаунт протокола —
// свои поля); userIf — поля, чьё наличие создаёт users (пусто — users
// создаётся всегда; для socks/http — только при user/pass, как в мостах
// ядра); drop — плоские ключи, удаляемые без переноса.
type outboundFlatSpec struct {
	oldKey string
	server []string
	user   []string
	userIf []string
	drop   []string
}

// outboundFlatSpecs — карта переноса по протоколам. Состав полей сверен со
// структурами разбора нашего пина ядра (release/v26.9.9-fed.2):
//   - vless  (infra/conf/vless.go: VLessOutboundConfig -> VLessOutboundVnext,
//     users[0] = protocol.User + vless.Account: id/flow/encryption/testpre/
//     testseed — json-теги в proxy/vless/account.pb.go; reverse НЕ
//     переносится: vnext-путь 26.9.9 отвергает reverse в пользователе
//     («VLESS users: please use simplified outbound's config style»), —
//     outbound с reverse в плоских settings остаётся в simplified-формате,
//     который 26.9.9 разбирает нативно);
//   - vmess  (infra/conf/vmess.go: VMessOutboundConfig -> VMessOutboundTarget,
//     users[0] = protocol.User + VMessAccount; alterId в этой версии
//     отсутствует — не переносится);
//   - socks  (infra/conf/socks.go: SocksClientConfig -> SocksRemoteConfig,
//     users[0] = protocol.User + SocksAccount{user,pass});
//   - trojan (infra/conf/trojan.go: TrojanClientConfig -> TrojanServerTarget
//     {address,port,level,email,password} — без users; flow НЕ переносится:
//     в 26.9.9 непустой TrojanServerTarget.Flow — ошибка «Flow for Trojan
//     removed» (наследие новых панелей), ключ выкидывается);
//   - shadowsocks (infra/conf/shadowsocks.go: ShadowsocksClientConfig ->
//     ShadowsocksServerTarget {address,port,level,email,method,password};
//     ivCheck/uot в 26.9.9 не существуют — остаются в settings);
//   - http   (infra/conf/http.go: HTTPClientConfig -> HTTPRemoteConfig,
//     users[0] = protocol.User + HTTPAccount{user,pass};
//     headers живут на уровне settings в обоих форматах — не переносится).
var outboundFlatSpecs = map[string]outboundFlatSpec{
	"vless": {oldKey: "vnext", server: []string{"address", "port"},
		user: []string{"id", "flow", "encryption", "level", "email", "testpre", "testseed"}},
	"vmess": {oldKey: "vnext", server: []string{"address", "port"},
		user: []string{"id", "security", "experiments", "level", "email"}},
	"socks": {oldKey: "servers", server: []string{"address", "port"},
		user: []string{"user", "pass", "level", "email"}, userIf: []string{"user", "pass"}},
	"http": {oldKey: "servers", server: []string{"address", "port"},
		user: []string{"user", "pass", "level", "email"}, userIf: []string{"user", "pass"}},
	"trojan": {oldKey: "servers", drop: []string{"flow"},
		server: []string{"address", "port", "level", "email", "password"}},
	"shadowsocks": {oldKey: "servers",
		server: []string{"address", "port", "level", "email", "method", "password"}},
}

// vlessReverseSniffingRenames удалён: reverse больше не переносится в
// vnext (см. outboundFlatSpecs) — outbound с reverse остаётся в
// simplified-формате, и sniffing внутри него остаётся конф-формата,
// который infra/conf разбирает штатно (включая domainsExcluded/
// ipsExcluded).

// normalizeOutboundFormats — канонизирует плоские settings (address/port/…)
// outbound'ов к классическому формату: vnext[] для vless/vmess, servers[]
// для socks/trojan/shadowsocks/http; плюс две независимые конвертации
// тезауруса 26.11+: settings.multiplex -> top-level mux (vless/vmess) и
// freedom.settings.firewall -> settings.finalRules.
//
// ВАЖНО: направление нормализации привязано к пину ядра. Текущий пин —
// release/v26.9.9-fed.2 (Xray 26.9.9): эта версия принимает оба формата для
// всех шести протоколов (мосты `if v.Address != nil { v.Servers = … }`), но
// канонический для неё — старый (vnext/servers, top-level mux, finalRules).
// main-ветка форка (Xray 26.11.9) старый формат полностью вырезала — при
// апгрейде пина направление нужно инвертировать, иначе конфиги старых
// панелей перестанут парситься.
//
// Правила: только outbounds; settings без старого ключа (vnext/servers),
// но с "address" — плоские поля переносятся и УДАЛЯЮТСЯ из settings
// (оставленный плоский address заставил бы мост ядра перезаписать
// собранный массив и проигнорировать его); старый формат уже есть — не
// трогаем (идемпотентность, кроме независимых конвертаций multiplex/
// firewall); inbounds не трогаем — сюда приходят только клиентские
// конфиги. Прочие поля outbound'а (tag, streamSettings, mux…) и
// неизвестные ключи settings остаются как есть. При любой ошибке —
// исходная строка без изменений.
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
		settings, _ := ob["settings"].(map[string]any)
		if settings == nil {
			continue
		}
		// Независимые от flat->old конвертации (применяются и к конфигам,
		// уже находящимся в старом формате — 26.9.9 эти ключи не знает).
		if proto == "vless" || proto == "vmess" {
			if moveMultiplexToMux(ob, settings) {
				changed = true
			}
		} else if proto == "freedom" {
			if convertFirewallToFinalRules(settings) {
				changed = true
			}
		}

		// vless с reverse в плоских settings остаётся в simplified-формате:
		// vnext-путь 26.9.9 отвергает reverse в пользователе, а flat-путь
		// (VLessOutboundConfig.Build) сам строит vnext и разбирает reverse
		// конф-структурой (включая sniffing со всеми ключами).
		if proto == "vless" {
			if rev, ok := settings["reverse"].(map[string]any); ok && rev != nil {
				continue
			}
		}

		spec, supported := outboundFlatSpecs[proto]
		if !supported {
			continue
		}

		// trojan: вычистить flow из уже-существующих servers[] (и их users)
		// — непустой flow в TrojanServerTarget на 26.9.9 — ошибка
		// «Flow for Trojan removed»; идемпотентно.
		if proto == "trojan" {
			if cleanTrojanServersFlow(settings) {
				changed = true
			}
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
	for _, field := range spec.drop {
		delete(settings, field)
	}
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

// cleanTrojanServersFlow — удаляет flow из элементов trojan settings.servers
// (и из их users, если встретится): непустой TrojanServerTarget.Flow на
// 26.9.9 — ошибка «Flow for Trojan removed», flow — наследие новых панелей.
// Возвращает true, если что-то удалено.
func cleanTrojanServersFlow(settings map[string]any) bool {
	servers, _ := settings["servers"].([]any)
	changed := false
	for _, sAny := range servers {
		s, ok := sAny.(map[string]any)
		if !ok {
			continue
		}
		if _, has := s["flow"]; has {
			delete(s, "flow")
			changed = true
		}
		if users, ok := s["users"].([]any); ok {
			for _, uAny := range users {
				if u, ok := uAny.(map[string]any); ok {
					if _, has := u["flow"]; has {
						delete(u, "flow")
						changed = true
					}
				}
			}
		}
	}
	return changed
}

// moveMultiplexToMux — переносит settings.multiplex (формат 26.11.9:
// {concurrency, xudpConcurrency, xudpProxyUDP443} внутри settings
// vless/vmess-outbound) в top-level outbound.mux — единственное место,
// которое разбирает 26.9.9 (MuxSettings на OutboundDetourConfig:
// enabled/concurrency/xudpConcurrency/xudpProxyUDP443, infra/conf/
// xray.go:105-110). multiplex в 26.9.9 молча игнорируется, mux при этом
// просто выключен. Если top-level mux уже задан — multiplex только
// удаляется, mux не затирается. Возвращает true, если что-то изменилось.
func moveMultiplexToMux(ob, settings map[string]any) bool {
	mp, ok := settings["multiplex"]
	if !ok {
		return false
	}
	delete(settings, "multiplex")
	if _, hasMux := ob["mux"]; hasMux {
		return true
	}
	if mpMap, ok := mp.(map[string]any); ok {
		mux := map[string]any{"enabled": true}
		for _, field := range []string{"concurrency", "xudpConcurrency", "xudpProxyUDP443"} {
			if v, ok := mpMap[field]; ok {
				mux[field] = v
			}
		}
		ob["mux"] = mux
	}
	return true
}

// convertFirewallToFinalRules — конвертирует freedom.settings.firewall
// (формат 26.11.9, куда мигрировал blackhole) в settings.finalRules —
// единственное, что разбирает 26.9.9 (FreedomFinalRuleConfig, infra/conf/
// freedom.go:46-52); firewall в 26.9.9 молча игнорируется и правила
// блокировки пропадают. Маппинг (26.11.9 FreedomFirewallConfig ->
// 26.9.9 FreedomFinalRuleConfig):
//   - action/network/port/ip — 1:1 (те же json-теги и типы);
//   - delay -> blockDelay: 26.11-шный delay (только для action=block) —
//     это 26.9-шный blockDelay; при обоих ключах приоритет у blockDelay
//     (так же разрешает коллизию сам 26.11.9: blockDelay перезаписывает
//     delay как deprecated);
//   - reply и logLevel аналогов в 26.9.9 не имеют — выкидываются.
//
// firewall отсутствует / не-массив / содержит не-объекты — конфиг не
// трогаем (хуже не будет: 26.9.9 firewall всё равно не читает). Пустой
// массив firewall — ВАЛИДЕН и побеждает: удаляем firewall и заменяем
// finalRules пустым результатом (семантика 26.11.9: firewall, даже пустой,
// приоритетнее finalRules). При одновременно заданных firewall и finalRules
// побеждает firewall — finalRules там deprecated-фолбэк.
func convertFirewallToFinalRules(settings map[string]any) bool {
	fwAny, ok := settings["firewall"]
	if !ok {
		return false
	}
	fw, ok := fwAny.([]any)
	if !ok {
		return false
	}
	rules := make([]any, 0, len(fw))
	for _, rAny := range fw {
		r, ok := rAny.(map[string]any)
		if !ok {
			return false
		}
		rule := map[string]any{}
		for _, field := range []string{"action", "network", "port", "ip"} {
			if v, ok := r[field]; ok {
				rule[field] = v
			}
		}
		if v, ok := r["blockDelay"]; ok {
			rule["blockDelay"] = v
		} else if v, ok := r["delay"]; ok {
			rule["blockDelay"] = v
		}
		rules = append(rules, rule)
	}
	delete(settings, "firewall")
	settings["finalRules"] = rules
	return true
}
