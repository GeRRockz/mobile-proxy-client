package main

/*
#include <stdlib.h>
*/
import "C"

import (
	"encoding/json"
	"fmt"
	"net/netip"
	"slices"
	"strconv"
	"strings"
)

func dnsPresetAddress(preset string, custom string) (string, error) {
	if preset == "" || preset == "cloudflare" {
		return "https://1.1.1.1/dns-query", nil
	}
	if preset == "google" {
		return "https://dns.google/dns-query", nil
	}
	if preset == "adguard" {
		return "https://dns.adguard-dns.com/dns-query", nil
	}
	if preset == "custom" {
		addr := strings.TrimSpace(custom)
		if addr == "" {
			return "", fmt.Errorf("custom DNS address is empty")
		}
		return addr, nil
	}

	// Неизвестный пресет (например, из более новой версии приложения) —
	// молча падаем на cloudflare, чтобы не ломать подключение.
	return "https://1.1.1.1/dns-query", nil
}

// prepareOptions — опции prepareXrayConfig (optionsJSON).
type prepareOptions struct {
	Mode             string              `json:"mode"`
	ProxyBalancerTag string              `json:"proxyBalancerTag"`
	ManagedDNS       *managedDNSSettings `json:"managedDNS"`
	CustomRules      []customRoutingRule `json:"customRules"`
}

type customRoutingRule struct {
	Value  string `json:"value"`
	Target string `json:"target"`
}

func (r customRoutingRule) matcher() map[string]any {
	if r.Target != "proxy" && r.Target != "direct" {
		return nil
	}
	value := strings.ToLower(strings.TrimSpace(r.Value))
	if address, err := netip.ParseAddr(value); err == nil && address.Zone() == "" {
		return map[string]any{"ip": []any{address.String()}}
	}
	if address, raw, ok := strings.Cut(value, "/"); ok {
		if bits, err := strconv.Atoi(raw); err == nil {
			// Приводим и старые префиксы с ведущими нулями к форме Xray.
			if prefix, err := netip.ParsePrefix(address + "/" + strconv.Itoa(bits)); err == nil {
				return map[string]any{"ip": []any{prefix.Masked().String()}}
			}
		}
		return nil
	}
	value = strings.TrimSuffix(value, ".")
	if len(value) > 253 || !strings.ContainsAny(value, "abcdefghijklmnopqrstuvwxyz") {
		return nil
	}
	for _, label := range strings.Split(value, ".") {
		if len(label) == 0 || len(label) > 63 || label[0] == '-' || label[len(label)-1] == '-' {
			return nil
		}
		for _, c := range label {
			if !(c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '-') {
				return nil
			}
		}
	}
	return map[string]any{"domain": []any{"domain:" + value}}
}

type managedDNSSettings struct {
	Preset        string `json:"preset"`        // cloudflare|google|adguard|custom; пусто/неизвестно-old-default = cloudflare
	CustomAddress string `json:"customAddress"` // адрес для preset=custom
	Split         bool   `json:"split"`         // RU-домены -> Яндекс 77.88.8.8
}

// prepareXrayConfig — чистая трансформация Xray-конфига (маршрутизация/DNS).
// Возвращает итоговый JSON (C.CString, освобождается через freeString) или nil
// при ошибке (текст ошибки в errOut).
//
//export prepareXrayConfig
func prepareXrayConfig(configJSON *C.char, optionsJSON *C.char, errOut **C.char) (ret *C.char) {
	ret = nil
	defer func() {
		if r := recover(); r != nil {
			logPanic("prepareXrayConfig", r)
			*errOut = C.CString(panicErr(r))
			ret = nil
		}
	}()
	out, err := transformXrayConfig(C.GoString(configJSON), C.GoString(optionsJSON))
	if err != nil {
		*errOut = C.CString(shortError(err.Error()))
		return nil
	}
	*errOut = nil
	return C.CString(out)
}

func transformXrayConfig(configJSON, optionsJSON string) (string, error) {
	var cfg map[string]any
	if err := json.Unmarshal([]byte(configJSON), &cfg); err != nil {
		return "", fmt.Errorf("invalid config JSON: %w", err)
	}
	var opts prepareOptions
	if optionsJSON != "" {
		if err := json.Unmarshal([]byte(optionsJSON), &opts); err != nil {
			return "", fmt.Errorf("invalid options JSON: %w", err)
		}
	}
	mode := opts.Mode
	if mode == "" {
		mode = "panel"
	}

	// fedarisha-профили исключены из трансформации: их outbound резолвит
	// endpoint S3 через резолвер ОС (aws-sdk), который сам ходит в туннель.
	// Переписывание routing/DNS (kagi-dns-out через proxy) возвращает
	// DNS-петлю — fedarisha не может подняться без DNS. Профиль несёт
	// собственный routing (port 53 -> direct первым, остальное -> proxy),
	// поэтому сохраняем конфиг и DNS, добавляя только пользовательские правила.
	fedarisha := hasFedarishaOutbound(cfg)
	if mode == "panel" || fedarisha {
		if len(opts.CustomRules) == 0 {
			return configJSON, nil
		}
		return applyPanelRules(cfg, opts, fedarisha)
	}

	if mode == "globalProxy" {
		return applyGlobalProxy(cfg, opts)
	}
	if mode == "ruDirect" || mode == "ruProxy" {
		return applyRU(cfg, opts, mode == "ruDirect")
	}
	return "", fmt.Errorf("unknown routing mode: %s", mode)
}

func applyPanelRules(cfg map[string]any, opts prepareOptions, fedarisha bool) (string, error) {
	routing, _ := cfg["routing"].(map[string]any)
	if routing == nil {
		routing = map[string]any{}
		cfg["routing"] = routing
	}
	outbounds, _ := cfg["outbounds"].([]any)
	rules, _ := routing["rules"].([]any)
	var firstRule map[string]any
	if len(rules) > 0 {
		firstRule, _ = rules[0].(map[string]any)
	}
	firstOutbound, _ := firstRule["outboundTag"].(string)
	protectedDNS := fedarisha
	usedTags := map[string]bool{}
	for _, raw := range outbounds {
		if ob, ok := raw.(map[string]any); ok {
			tag, _ := ob["tag"].(string)
			usedTags[tag] = true
			if tag != "" && tag == firstOutbound && routingOutboundProtocol(ob) == "dns" {
				protectedDNS = true
			}
		}
	}
	base := &preparedBase{routing: routing, tunTag: findTunInboundTag(cfg)}
	for _, rule := range opts.CustomRules {
		if rule.matcher() == nil {
			continue
		}
		if rule.Target == "proxy" && base.proxyTarget == nil {
			proxy, err := findProxyTarget(outbounds, routing, opts.ProxyBalancerTag)
			if err != nil {
				// Импортированный профиль может иметь прокси без явного тега.
				for _, raw := range outbounds {
					ob, _ := raw.(map[string]any)
					if !isRoutingProxyOutbound(ob) {
						continue
					}
					tag := uniqueTag("kagi-proxy", usedTags)
					ob["tag"] = tag
					usedTags[tag] = true
					proxy = map[string]any{"outboundTag": tag}
					break
				}
				if proxy == nil {
					return "", err
				}
			}
			base.proxyTarget = proxy
		}
		if rule.Target == "direct" && base.directTag == "" {
			base.directTag = uniqueTag("kagi-direct", usedTags)
			cfg["outbounds"] = append(outbounds, map[string]any{"protocol": "freedom", "tag": base.directTag})
		}
	}
	insert := 0
	if protectedDNS && fmt.Sprint(firstRule["port"]) == "53" {
		insert = 1
	}
	insertCustomRoutingRules(cfg, base, opts.CustomRules, rules, insert)
	return marshalCfg(cfg)
}

func insertCustomRoutingRules(cfg map[string]any, base *preparedBase, custom []customRoutingRule, rules []any, index int) {
	customRules := make([]any, 0, len(custom))
	needsSniffing := false
	for _, item := range custom {
		match := item.matcher()
		if match == nil {
			continue
		}
		needsSniffing = needsSniffing || match["domain"] != nil
		if base.tunTag != "" {
			match["inboundTag"] = []any{base.tunTag}
		}
		target := base.proxyTarget
		if item.Target == "direct" {
			target = map[string]any{"outboundTag": base.directTag}
		}
		customRules = append(customRules, mergeRule(match, target))
	}
	if needsSniffing {
		inbounds, _ := cfg["inbounds"].([]any)
		for _, raw := range inbounds {
			inbound, _ := raw.(map[string]any)
			if base.tunTag == "" || inbound["tag"] != base.tunTag {
				continue
			}
			sniffing, _ := inbound["sniffing"].(map[string]any)
			if sniffing == nil {
				sniffing = map[string]any{"routeOnly": true}
				inbound["sniffing"] = sniffing
			}
			overrides, _ := sniffing["destOverride"].([]any)
			for _, protocol := range []string{"http", "tls", "quic"} {
				if !slices.ContainsFunc(overrides, func(value any) bool {
					name, _ := value.(string)
					return name == protocol
				}) {
					overrides = append(overrides, protocol)
				}
			}
			sniffing["enabled"] = true
			sniffing["destOverride"] = overrides
		}
	}
	result := append(append([]any{}, rules[:index]...), customRules...)
	base.routing["rules"] = append(result, rules[index:]...)
}

// preparedBase — общий результат prepareBase: теги добавленных outbound'ов,
// цель прокси, TUN-инбаунд и routing-мапа (та же, что теперь в cfg["routing"]).
type preparedBase struct {
	dnsOutTag   string
	directTag   string
	tunTag      string
	proxyTarget map[string]any
	routing     map[string]any
}

// prepareBase — общий setup для режимов globalProxy/ruDirect/ruProxy:
// добавляет outbound'ы kagi-dns-out/kagi-direct, sniffing на TUN-инбаунде,
// DNS-секцию по опциям managedDNS (пресет + опциональный split на Яндекс),
// очищает routing.script.
func prepareBase(cfg map[string]any, opts prepareOptions) (*preparedBase, error) {
	outbounds, _ := cfg["outbounds"].([]any)
	if outbounds == nil {
		outbounds = []any{}
	}

	usedTags := map[string]bool{}
	for _, obAny := range outbounds {
		if ob, ok := obAny.(map[string]any); ok {
			if tag, _ := ob["tag"].(string); tag != "" {
				usedTags[tag] = true
			}
		}
	}

	tunTag := findTunInboundTag(cfg)

	routing, _ := cfg["routing"].(map[string]any)
	if routing == nil {
		routing = map[string]any{}
	}

	proxyTarget, err := findProxyTarget(outbounds, routing, opts.ProxyBalancerTag)
	if err != nil {
		return nil, err
	}

	dnsOutTag := uniqueTag("kagi-dns-out", usedTags)
	directTag := uniqueTag("kagi-direct", usedTags)

	// Вставка DNS-перехватчика и freedom перед первым freedom/blackhole.
	dnsOut := map[string]any{"tag": dnsOutTag, "protocol": "dns"}
	direct := map[string]any{"tag": directTag, "protocol": "freedom"}
	var newOutbounds []any
	inserted := false
	for _, obAny := range outbounds {
		if !inserted {
			if ob, ok := obAny.(map[string]any); ok {
				switch routingOutboundProtocol(ob) {
				case "direct", "freedom", "block", "blackhole":
					newOutbounds = append(newOutbounds, dnsOut, direct)
					inserted = true
				}
			}
		}
		newOutbounds = append(newOutbounds, obAny)
	}
	if !inserted {
		newOutbounds = append(newOutbounds, dnsOut, direct)
	}
	cfg["outbounds"] = newOutbounds

	// sniffing на TUN-инбаунде (destOverride для маршрутизации по содержимому).
	if inbounds, ok := cfg["inbounds"].([]any); ok && tunTag != "" {
		for _, ibAny := range inbounds {
			ib, _ := ibAny.(map[string]any)
			if ib == nil {
				continue
			}
			if tag, _ := ib["tag"].(string); tag == tunTag {
				ib["sniffing"] = map[string]any{
					"enabled":      true,
					"destOverride": []any{"http", "tls", "quic"},
					"routeOnly":    true,
				}
			}
		}
	}

	// DNS: строим с учётом managedDNS
	md := opts.ManagedDNS
	preset, custom := "", ""
	split := false
	if md != nil {
		preset, custom, split = md.Preset, md.CustomAddress, md.Split
	}
	addr, err := dnsPresetAddress(preset, custom)
	if err != nil {
		return nil, err
	}
	servers := []any{}
	if split {
		servers = append(servers, map[string]any{
			"address":       "77.88.8.8",
			"domains":       ruDomainMatchers(),
			"skipFallback":  true,
			"queryStrategy": "UseIPv4",
			"timeoutMs":     2000,
		})
	}
	servers = append(servers, map[string]any{"address": addr, "queryStrategy": "UseIPv4"})
	cfg["dns"] = map[string]any{"servers": servers, "queryStrategy": "UseIPv4"}

	delete(routing, "script")
	cfg["routing"] = routing

	return &preparedBase{
		dnsOutTag:   dnsOutTag,
		directTag:   directTag,
		tunTag:      tunTag,
		proxyTarget: proxyTarget,
		routing:     routing,
	}, nil
}

// dnsRule — правило перехвата TUN-DNS (:53 tcp,udp) в kagi-dns-out.
func dnsRule(base *preparedBase) map[string]any {
	rule := map[string]any{
		"type":        "field",
		"port":        "53",
		"network":     "tcp,udp",
		"outboundTag": base.dnsOutTag,
	}
	if base.tunTag != "" {
		rule["inboundTag"] = []any{base.tunTag}
	}
	return rule
}

// mergeRule — базовое правило (type=field) + поля match + поля цели
// (outboundTag или balancerTag).
func mergeRule(match map[string]any, target map[string]any) map[string]any {
	rule := map[string]any{"type": "field"}
	for k, v := range match {
		rule[k] = v
	}
	for k, v := range target {
		rule[k] = v
	}
	return rule
}

func applyGlobalProxy(cfg map[string]any, opts prepareOptions) (string, error) {
	base, err := prepareBase(cfg, opts)
	if err != nil {
		return "", err
	}
	terminal := mergeRule(
		map[string]any{"network": "tcp,udp"},
		base.proxyTarget,
	)
	insertCustomRoutingRules(cfg, base, opts.CustomRules, []any{dnsRule(base), terminal}, 1)
	base.routing["domainStrategy"] = "AsIs"
	return marshalCfg(cfg)
}

// ruDomainMatchers — общий список RU-доменов для правил маршрутизации и
// сплит-DNS: category-ru + явные зоны .ru/.su/.рф (на случай, если в базе
// поменяется TLD-запись, и для зон вне category-ru).
func ruDomainMatchers() []any {
	return []any{"geosite:category-ru", "regexp:\\.ru$", "regexp:\\.su$", "regexp:\\.xn--p1ai$"}
}

// applyRU — режимы ruDirect (RU напрямую, остальное через VPN) и
// ruProxy (RU через VPN, остальное напрямую). Правила строго по порядку:
// (1) TUN-DNS :53 tcp,udp -> kagi-dns-out,
// (2) geoip:private -> kagi-direct,
// (3) RU-домены (ruDomainMatchers) -> сторона RU,
// (4) geoip:ru -> сторона RU,
// (5) терминальное tcp,udp -> противоположная сторона.
// Сторона RU: ruDirect -> kagi-direct, ruProxy -> proxy (балансир/первый
// proxy-outbound); терминал — зеркально.
func applyRU(cfg map[string]any, opts prepareOptions, ruToDirect bool) (string, error) {
	base, err := prepareBase(cfg, opts)
	if err != nil {
		return "", err
	}

	var ruSide, terminalSide map[string]any
	if ruToDirect {
		ruSide = map[string]any{"outboundTag": base.directTag}
		terminalSide = base.proxyTarget
	} else {
		ruSide = base.proxyTarget
		terminalSide = map[string]any{"outboundTag": base.directTag}
	}

	rules := []any{
		dnsRule(base),
		mergeRule(map[string]any{"ip": []any{"geoip:private"}},
			map[string]any{"outboundTag": base.directTag}),
		mergeRule(map[string]any{"domain": ruDomainMatchers()}, ruSide),
		mergeRule(map[string]any{"ip": []any{"geoip:ru"}}, ruSide),
		mergeRule(map[string]any{"network": "tcp,udp"}, terminalSide),
	}
	insertCustomRoutingRules(cfg, base, opts.CustomRules, rules, 1)
	base.routing["domainStrategy"] = "IPIfNonMatch"
	return marshalCfg(cfg)
}

func marshalCfg(cfg map[string]any) (string, error) {
	raw, err := json.Marshal(cfg)
	if err != nil {
		return "", err
	}
	return string(raw), nil
}

// statsSystemFlags — флаги policy.system, включающие счётчики трафика
// (infra/conf: SystemPolicy → app/policy SystemPolicy_Stats).
var statsSystemFlags = []string{
	"statsInboundUplink",
	"statsInboundDownlink",
	"statsOutboundUplink",
	"statsOutboundDownlink",
}

// injectStatsConfig — включает счётчики трафика Xray в конфиге (JSON):
// "stats": {} + флаги policy.system. Мердж аккуратный: существующие
// stats/policy пользователя НЕ затираются — добавляется только
// отсутствующее (явный false — осознанный выбор пользователя, уважаем);
// не-объектные stats/policy/system не трогаем вовсе. Если менять нечего —
// исходный JSON возвращается байт-в-байт. Невалидный JSON — как есть
// (внятную ошибку даст LoadConfig). Вызывается startXrayInternal для ВСЕХ
// режимов (панель, сгенерированные, обёртки naive/mieru/awg/openflux, auto).
func injectStatsConfig(cfgJSON string) string {
	var cfg map[string]any
	if err := json.Unmarshal([]byte(cfgJSON), &cfg); err != nil || cfg == nil {
		return cfgJSON
	}
	if injectStatsMap(cfg) {
		if out, err := json.Marshal(cfg); err == nil {
			return string(out)
		}
	}
	return cfgJSON
}

// injectStatsMap — map-вариант injectStatsConfig (мутация на месте);
// возвращает true, если конфиг изменён. Вызывающий определяет тег
// TUN-инбаунда ДО вызова (порядок ключей не важен, разбор один).
func injectStatsMap(cfg map[string]any) bool {
	changed := false
	// "stats": {} — сам факт секции создаёт stats-менеджер (app/stats)
	if v, present := cfg["stats"]; !present || v == nil {
		cfg["stats"] = map[string]any{}
		changed = true
	} else if _, ok := v.(map[string]any); !ok {
		return false // не объект — чужой конфиг, не трогаем
	}
	policy, _ := cfg["policy"].(map[string]any)
	if v, present := cfg["policy"]; present && v != nil && policy == nil {
		return changed // policy есть, но не объект — дополнить нельзя
	}
	if policy == nil {
		policy = map[string]any{}
		cfg["policy"] = policy
		changed = true
	}
	system, _ := policy["system"].(map[string]any)
	if v, present := policy["system"]; present && v != nil && system == nil {
		return changed // system есть, но не объект — дополнить нельзя
	}
	if system == nil {
		system = map[string]any{}
		policy["system"] = system
		changed = true
	}
	for _, flag := range statsSystemFlags {
		if v, present := system[flag]; !present || v == nil {
			system[flag] = true
			changed = true
		}
	}
	return changed
}

// hasFedarishaOutbound — есть ли в конфиге outbound с protocol "fedarisha".
func hasFedarishaOutbound(cfg map[string]any) bool {
	outbounds, _ := cfg["outbounds"].([]any)
	for _, obAny := range outbounds {
		ob, _ := obAny.(map[string]any)
		if ob == nil {
			continue
		}
		if routingOutboundProtocol(ob) == "fedarisha" {
			return true
		}
	}
	return false
}

// injectFedarishaLogInfo — для fedarisha-профиля без секции "log" ставит
// {"loglevel":"info"} (возвращает true, если конфиг изменён). Дефолтный
// уровень warning скрывает info-логи dial'а S3-сессий, а диагностика
// fedarisha на устройстве идёт по журналу туннеля. Существующая секция
// log не затирается — это осознанный выбор автора профиля ("log": null
// считается отсутствием секции). Свежие профили уже несут log/info из
// buildConfig — инжекция только для старых. Не-fedarisha-конфиги не
// трогаются вовсе. Вызывается startXrayInternal для всех конфигов.
func injectFedarishaLogInfo(cfg map[string]any) bool {
	if !hasFedarishaOutbound(cfg) {
		return false
	}
	if v, present := cfg["log"]; present && v != nil {
		return false
	}
	cfg["log"] = map[string]any{"loglevel": "info"}
	return true
}

// findTunInboundTag — тег TUN-инбаунда (protocol "tun"/"dokodemo-door").
// Если неоднозначно/не найдено — первый inbound, добавленный приложением.
func findTunInboundTag(cfg map[string]any) string {
	inbounds, _ := cfg["inbounds"].([]any)
	for _, ibAny := range inbounds {
		ib, _ := ibAny.(map[string]any)
		if ib == nil {
			continue
		}
		if proto, _ := ib["protocol"].(string); proto == "tun" || proto == "dokodemo-door" {
			if tag, _ := ib["tag"].(string); tag != "" {
				return tag
			}
		}
	}
	for _, ibAny := range inbounds {
		if ib, ok := ibAny.(map[string]any); ok {
			if tag, _ := ib["tag"].(string); tag != "" {
				return tag
			}
		}
	}
	return ""
}

// findProxyTarget — фрагмент терминального правила: balancerTag (если задан и
// балансир существует) либо outboundTag (первый proxy-outbound, предпочтительно
// с "proxy" в теге). Ошибка, если proxy-outbound не найден.
func findProxyTarget(outbounds []any, routing map[string]any, balancerTag string) (map[string]any, error) {
	if balancerTag != "" {
		if balancers, ok := routing["balancers"].([]any); ok {
			for _, bAny := range balancers {
				if b, ok := bAny.(map[string]any); ok {
					if tag, _ := b["tag"].(string); tag == balancerTag {
						return map[string]any{"balancerTag": balancerTag}, nil
					}
				}
			}
		}
	}
	for _, obAny := range outbounds {
		ob, _ := obAny.(map[string]any)
		if !isRoutingProxyOutbound(ob) {
			continue
		}
		if tag, _ := ob["tag"].(string); tag != "" {
			return map[string]any{"outboundTag": tag}, nil
		}
	}
	return nil, fmt.Errorf("no proxy outbound found")
}

func routingOutboundProtocol(outbound map[string]any) string {
	proto, _ := outbound["protocol"].(string)
	return strings.ToLower(strings.TrimSpace(proto))
}

func isRoutingProxyOutbound(outbound map[string]any) bool {
	switch routingOutboundProtocol(outbound) {
	case "", "direct", "freedom", "block", "blackhole", "dns", "loopback":
		return false
	default:
		return true
	}
}

func uniqueTag(base string, used map[string]bool) string {
	if !used[base] {
		return base
	}
	n := 2
	for {
		candidate := fmt.Sprintf("%s-%d", base, n)
		if !used[candidate] {
			return candidate
		}
		n++
	}
}
