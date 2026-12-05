package main

import "encoding/json"

// normalizeConfig — полная цепочка нормализации конфига перед ядром:
// normalizeXHTTP (устаревшие ключи XHTTP extra) + normalizeOutboundFormats
// (плоские VLESS/VMess settings -> vnext[]). Вызывается во всех точках, где
// конфиг панели попадает в ядро: startXray и pingOne.
func normalizeConfig(configJSON string) string {
	return normalizeOutboundFormats(normalizeXHTTP(configJSON))
}

// normalizeOutboundFormats — приводит плоские settings (address/port/id/…)
// VLESS/VMess outbound'ов к классическому формату vnext[].
//
// ВАЖНО: направление нормализации привязано к пину ядра. Текущий пин —
// release/v26.9.9-fed.2 (Xray 26.9.9): эта версия принимает оба формата, но
// канонический для неё — vnext[]. main-ветка форка (Xray 26.11.9) наоборот
// понимает только плоский формат и отвергает vnext («"address" is not set»)
// — при апгрейде пина направление нужно инвертировать (vnext -> плоский),
// иначе конфиги старых панелей перестанут парситься.
//
// Правила: только outbounds с protocol vless/vmess; settings без "vnext", но
// с "address" — плоские поля переносятся в vnext[0].users[0] и удаляются из
// settings (иначе ядро 26.9.9 выберет плоскую ветку и vnext проигнорирует);
// vnext уже есть — не трогаем (идемпотентность); inbounds не трогаем —
// сюда приходят только клиентские конфиги. Состав переносимых полей —
// ровно те, что 26.9.9 разбирает в обоих форматах (infra/conf/vless.go,
// vmess.go): address, port, id, flow|security, encryption|experiments,
// level, email. Прочие поля outbound'а (tag, streamSettings, mux…) и
// неизвестные ключи settings остаются как есть. При любой ошибке — исходная
// строка без изменений.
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
		if proto != "vless" && proto != "vmess" {
			continue
		}
		settings, _ := ob["settings"].(map[string]any)
		if settings == nil {
			continue
		}
		if _, hasVnext := settings["vnext"]; hasVnext {
			continue
		}
		if addr, _ := settings["address"].(string); addr == "" {
			continue
		}
		if flatSettingsToVnext(proto, settings) {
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

// flatSettingsToVnext — перенос плоских полей settings в vnext[0] (мутация
// на месте, возвращает true). В vnext-формате address/port живут на уровне
// vnext-элемента, остальные — в users[0] (protocol.User: level, email;
// аккаунт: vless — id/flow/encryption, vmess — id/security/experiments).
// alterId не переносится: VMess этой версии его не разбирает (no Forward
// Secrecy), ключ остаётся в settings и ядром игнорируется.
func flatSettingsToVnext(proto string, settings map[string]any) bool {
	vnext := map[string]any{}
	user := map[string]any{}
	var userFields []string
	if proto == "vless" {
		userFields = []string{"id", "flow", "encryption", "level", "email"}
	} else {
		userFields = []string{"id", "security", "experiments", "level", "email"}
	}
	moved := []string{"address", "port"}
	moved = append(moved, userFields...)
	for _, field := range moved {
		if v, ok := settings[field]; ok {
			if field == "address" || field == "port" {
				vnext[field] = v
			} else {
				user[field] = v
			}
			delete(settings, field)
		}
	}
	vnext["users"] = []any{user}
	settings["vnext"] = []any{vnext}
	return true
}
