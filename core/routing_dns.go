package main

/*
#include <stdlib.h>
*/
import "C"

import (
	"encoding/json"
	"fmt"
)

// prepareOptions — опции prepareXrayConfig (optionsJSON).
type prepareOptions struct {
	Mode             string            `json:"mode"`
	ProxyBalancerTag string            `json:"proxyBalancerTag"`
	ManagedDNS       *managedDNSSettings `json:"managedDNS"`
}

type managedDNSSettings struct {
	Preset string `json:"preset"`
}

// prepareXrayConfig — чистая трансформация Xray-конфига (маршрутизация/DNS).
// Возвращает итоговый JSON (C.CString, освобождается через freeString) или nil
// при ошибке (текст ошибки в errOut).
//
//export prepareXrayConfig
func prepareXrayConfig(configJSON *C.char, optionsJSON *C.char, errOut **C.char) *C.char {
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
	switch mode {
	case "panel":
		// Конфиг панели не трогаем (парсинг уже валиден).
		return configJSON, nil
	case "globalProxy":
		return applyGlobalProxy(cfg, opts)
	default:
		return "", fmt.Errorf("unknown routing mode: %s", mode)
	}
}

func applyGlobalProxy(cfg map[string]any, opts prepareOptions) (string, error) {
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
		return "", err
	}

	dnsOutTag := uniqueTag("kagi-dns-out", usedTags)
	directTag := uniqueTag("kagi-direct", usedTags)

	// Инserter DNS-перехватчика и freedom перед первым freedom/blackhole.
	dnsOut := map[string]any{"tag": dnsOutTag, "protocol": "dns"}
	direct := map[string]any{"tag": directTag, "protocol": "freedom"}
	var newOutbounds []any
	inserted := false
	for _, obAny := range outbounds {
		if !inserted {
			if ob, ok := obAny.(map[string]any); ok {
				if proto, _ := ob["protocol"].(string); proto == "freedom" || proto == "blackhole" {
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

	// Правила: перехват TUN DNS -> kagi-dns-out, затем терминальное -> proxy.
	dnsRule := map[string]any{
		"type":        "field",
		"port":        "53",
		"network":     "tcp,udp",
		"outboundTag": dnsOutTag,
	}
	if tunTag != "" {
		dnsRule["inboundTag"] = []any{tunTag}
	}
	terminal := map[string]any{"type": "field", "network": "tcp,udp"}
	for k, v := range proxyTarget {
		terminal[k] = v
	}
	routing["rules"] = []any{dnsRule, terminal}
	delete(routing, "script")
	routing["domainStrategy"] = "AsIs"
	cfg["routing"] = routing

	// DNS: единый пресет cloudflare (DoH).
	cfg["dns"] = map[string]any{
		"servers": []any{
			map[string]any{"address": "https://1.1.1.1/dns-query", "queryStrategy": "UseIPv4"},
		},
		"queryStrategy": "UseIPv4",
	}

	raw, err := json.Marshal(cfg)
	if err != nil {
		return "", err
	}
	return string(raw), nil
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
		if ob == nil {
			continue
		}
		if proto, _ := ob["protocol"].(string); proto == "freedom" || proto == "blackhole" || proto == "dns" {
			continue
		}
		if tag, _ := ob["tag"].(string); tag != "" {
			return map[string]any{"outboundTag": tag}, nil
		}
	}
	return nil, fmt.Errorf("no proxy outbound found")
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
