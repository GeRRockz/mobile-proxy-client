package main

/*
#include <stdlib.h>
*/
import "C"

import "sync/atomic"

// ipv6BlockTag — тег blackhole-outbound для блокировки IPv6.
const ipv6BlockTag = "kagi-v6-block"

// ipv6BlockFlag — режим «IPv6 выключен»: v6-пакеты продолжают приходить в
// TUN (не утекают мимо VPN), но ядро отправляет их в blackhole — v6-соединения
// быстро фейлятся, и ОС уходит на IPv4.
var ipv6BlockFlag atomic.Bool

// setIPv6Block включает/выключает блокировку IPv6. Нужно вызвать до
// startXray; идемпотентен. 0 — выключена, не-0 — включена.
//
//export setIPv6Block
func setIPv6Block(enabled C.int) {
	defer recoverVoidLog("setIPv6Block")
	ipv6BlockFlag.Store(enabled != 0)
}

// maybeInjectIPv6Block — инъекция блокировки IPv6 в распарсенный cfg
// (только при включённом флаге). Вызывается в startXrayInternal в блоке
// разбора конфига рядом с injectStatsMap/injectFedarishaLogInfo — уже
// ПОСЛЕ prepareXrayConfig (Swift) и normalizeConfig, поэтому байт-в-байт
// passthrough fedarisha в transformXrayConfig не мешает: здесь конфиг
// уже финальный и заново распарсен. Возвращает true, если конфиг изменён.
func maybeInjectIPv6Block(cfg map[string]any) bool {
	if !ipv6BlockFlag.Load() {
		return false
	}
	return injectIPv6BlockRule(cfg)
}

// injectIPv6BlockRule — добавляет в cfg blackhole-outbound kagi-v6-block
// (если тега ещё нет — чужой blackhole и существующий тег не дублируются) и
// правило {"type":"field","ip":["::/0"],"outboundTag":"kagi-v6-block"}
// ПЕРВЫМ в routing.rules (создаёт routing/rules при отсутствии; не-массив
// rules заменяется) — первым, чтобы перекрыть любые другие правила для v6.
// Работает и в авто-режиме: routing.rules общие для всех режимов,
// balancers правил не вырезают. Идемпотентна. Синтаксис "::/0" в ip-правиле
// принимается ядром 26.9.9 (проверено LoadConfig+core.New).
func injectIPv6BlockRule(cfg map[string]any) bool {
	changed := false

	outbounds, _ := cfg["outbounds"].([]any)
	hasTag := false
	for _, obAny := range outbounds {
		if ob, ok := obAny.(map[string]any); ok {
			if tag, _ := ob["tag"].(string); tag == ipv6BlockTag {
				hasTag = true
				break
			}
		}
	}
	if !hasTag {
		cfg["outbounds"] = append(outbounds, map[string]any{
			"tag":      ipv6BlockTag,
			"protocol": "blackhole",
		})
		changed = true
	}

	routing, _ := cfg["routing"].(map[string]any)
	if routing == nil {
		routing = map[string]any{}
		cfg["routing"] = routing
	}
	rules, _ := routing["rules"].([]any)
	if !hasIPv6BlockRule(rules) {
		routing["rules"] = append([]any{ipv6BlockRule()}, rules...)
		changed = true
	}
	return changed
}

// maybeAllowIPv6DNS — DNS-часть режима IPv6: при ВЫКЛЮЧЕННОЙ блокировке
// (v6 разрешён) заменяет queryStrategy "UseIPv4" -> "UseIP" в cfg["dns"] —
// на верхнем уровне dns-секции и в каждом элементе dns.servers[] (только
// значение ровно "UseIPv4"; "UseIPv6"/отсутствие — не трогаем). Без AAAA
// (UseIPv4 фильтрует их) браузер не пытается v6 и транспорт простаивает —
// test-ipv6.com не видел v6 через туннель именно из-за этого. Работает по
// финальному конфигу (после prepareXrayConfig/normalizeConfig): покрывает
// queryStrategy из managedDNS (transformXrayConfig) и dns-секции панелей,
// включая fedarisha-passthrough. При ВКЛЮЧЁННОЙ блокировке — no-op: там
// UseIPv4 как раз желателен, это часть режима «всё в IPv4» (v6 не
// резолвится вовсе, blackhole-правило туннеля не нужно). Вызывается в
// startXrayInternal в changed-цепочке инъекций. Возвращает true, если
// конфиг изменён.
func maybeAllowIPv6DNS(cfg map[string]any) bool {
	if ipv6BlockFlag.Load() {
		return false
	}
	dns, _ := cfg["dns"].(map[string]any)
	if dns == nil {
		return false
	}
	changed := false
	if dns["queryStrategy"] == "UseIPv4" {
		dns["queryStrategy"] = "UseIP"
		changed = true
	}
	if servers, ok := dns["servers"].([]any); ok {
		for _, sAny := range servers {
			if s, ok := sAny.(map[string]any); ok {
				if s["queryStrategy"] == "UseIPv4" {
					s["queryStrategy"] = "UseIP"
					changed = true
				}
			}
		}
	}
	return changed
}

// hasIPv6BlockRule — есть ли уже наше правило (ip ::/0 -> kagi-v6-block).
func hasIPv6BlockRule(rules []any) bool {
	for _, rAny := range rules {
		r, ok := rAny.(map[string]any)
		if !ok {
			continue
		}
		if tag, _ := r["outboundTag"].(string); tag != ipv6BlockTag {
			continue
		}
		ips, _ := r["ip"].([]any)
		for _, ipAny := range ips {
			if ip, ok := ipAny.(string); ok && ip == "::/0" {
				return true
			}
		}
	}
	return false
}

func ipv6BlockRule() map[string]any {
	return map[string]any{
		"type":        "field",
		"ip":          []any{"::/0"},
		"outboundTag": ipv6BlockTag,
	}
}
