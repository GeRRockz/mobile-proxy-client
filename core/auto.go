package main

/*
#include <stdlib.h>
*/
import "C"

import (
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"runtime"
	"strconv"
	"strings"

	"github.com/xtls/xray-core/features/routing"
)

// autoAdapterSpec — элемент "adapters" payload авто-туннеля: тип адаптера
// и его конфиг (секция, которую принимают naiveStart/mieruStart/awgStart/
// openfluxStart).
type autoAdapterSpec struct {
	Type   string          `json:"type"`   // "naive" | "mieru" | "awg" | "openflux"
	Config json.RawMessage `json:"config"` // JSON секции адаптера
}

// autoTunnelPayload — payload startAutoTunnel: {"autoTunnel":true,
// "adapters":[...],"xray":{...}} (xray — объект Xray-конфига).
type autoTunnelPayload struct {
	AutoTunnel bool              `json:"autoTunnel"`
	Adapters   []autoAdapterSpec `json:"adapters"`
	Xray       json.RawMessage   `json:"xray"`
}

func autoBalancerFallback(cfg map[string]any) string {
	router, _ := cfg["routing"].(map[string]any)
	balancers, _ := router["balancers"].([]any)
	for _, raw := range balancers {
		balancer, _ := raw.(map[string]any)
		strategy, _ := balancer["strategy"].(map[string]any)
		if balancer["tag"] == "balance" && strategy["type"] == "leastPing" {
			tag, _ := balancer["fallbackTag"].(string)
			return tag
		}
	}
	return ""
}

func activeAutoTarget() string {
	mu.Lock()
	defer mu.Unlock()
	if instance == nil || autoFallbackTag == "" {
		return ""
	}
	router := instance.GetFeature(routing.RouterType())
	if current, ok := router.(routing.BalancerCurrentTarget); ok {
		tag, err := current.GetCurrentTarget("balance")
		if err == nil && tag != "" && containsString(xrayOutboundTags, tag) {
			return tag
		}
		return ""
	}
	var tag string
	if tag == "" {
		if overrides, ok := router.(routing.BalancerOverrider); ok {
			tag, _ = overrides.GetOverrideTarget("balance")
		}
	}
	if tag == "" {
		if selector, ok := router.(routing.BalancerPrincipleTarget); ok {
			if tags, err := selector.GetPrincipleTarget("balance"); err == nil && len(tags) == 1 {
				tag = tags[0]
			}
		}
	}
	if tag == "" {
		tag = autoFallbackTag
	}
	if containsString(xrayOutboundTags, tag) {
		return tag
	}
	return ""
}

// assembleAutoConfig стартует адаптеры payload (naive/mieru/awg/openflux, по
// одному инстансу каждого типа — адаптеры синглтоны в ядре) и дописывает их
// локальные SOCKS5 в Xray-конфиг как outbound'ы BALANCE-A<i> (i с 1, по порядку
// adapters). Xray НЕ запускает — возвращает объединённый конфиг для
// startXrayInternal. При ошибке после старта адаптеров гасит всё через
// stopXray (он гасит и адаптеры, и Xray-инстанс).
// Теги BALANCE-A* попадают под селектор "BALANCE" балансира конфига
// приложения — адаптерные пути участвуют в автовыборе наравне с
// Xray-outbound'ами BALANCE-N.
func assembleAutoConfig(payloadJSON string) (string, error) {
	var payload autoTunnelPayload
	if err := json.Unmarshal([]byte(payloadJSON), &payload); err != nil {
		return "", fmt.Errorf("json: %w", err)
	}
	if len(payload.Xray) == 0 || string(payload.Xray) == "null" {
		return "", errors.New("xray config is required")
	}

	// валидация ДО старта адаптеров: типы известны, дубликатов нет
	seen := make(map[string]bool)
	for _, a := range payload.Adapters {
		switch a.Type {
		case "naive", "mieru", "awg", "openflux":
			if seen[a.Type] {
				return "", fmt.Errorf("duplicate adapter type %q", a.Type)
			}
			seen[a.Type] = true
		default:
			return "", fmt.Errorf("unknown adapter type %q", a.Type)
		}
	}

	var cfg map[string]any
	if err := json.Unmarshal(payload.Xray, &cfg); err != nil {
		return "", fmt.Errorf("xray config: %w", err)
	}
	outbounds, _ := cfg["outbounds"].([]any)
	hasFallback := len(payload.Adapters) > 1
	for _, ob := range outbounds {
		outbound, _ := ob.(map[string]any)
		tag, _ := outbound["tag"].(string)
		if strings.HasPrefix(tag, "BALANCE") {
			hasFallback = true
			break
		}
	}

	for i, a := range payload.Adapters {
		var addr string
		var err error
		switch a.Type {
		case "naive":
			addr, err = naiveStart(string(a.Config))
		case "mieru":
			addr, err = mieruStart(string(a.Config))
		case "awg":
			addr, err = awgStart(string(a.Config))
		case "openflux":
			// Xray здесь общий, его восстанавливает владелец туннеля.
			var onFail func()
			if runtime.GOOS != "ios" && !hasFallback {
				onFail = stopXray
			}
			addr, err = openfluxStartManaged(string(a.Config), onFail, nil, true, hasFallback)
		}
		if err != nil {
			stopXray()
			return "", fmt.Errorf("%s adapter: %w", a.Type, err)
		}
		host, portStr, err := net.SplitHostPort(addr)
		if err != nil {
			stopXray()
			return "", fmt.Errorf("%s adapter addr: %w", a.Type, err)
		}
		port, err := strconv.Atoi(portStr)
		if err != nil {
			stopXray()
			return "", fmt.Errorf("%s adapter port: %w", a.Type, err)
		}
		outbounds = append(outbounds, map[string]any{
			"tag":      fmt.Sprintf("BALANCE-A%d", i+1),
			"protocol": "socks",
			"settings": map[string]any{
				"servers": []any{map[string]any{"address": host, "port": port}},
			},
		})
	}
	cfg["outbounds"] = outbounds

	merged, err := json.Marshal(cfg)
	if err != nil {
		stopXray()
		return "", fmt.Errorf("marshal: %w", err)
	}
	return string(merged), nil
}

// startAutoTunnel — авто-режим с адаптерами протоколов: собирает конфиг
// (assembleAutoConfig) и запускает Xray. payloadJSON — обёртка
// {"autoTunnel":true,"adapters":[{"type":...,"config":{...}}],
// "xray":{...}}; adapters может быть пустым (тогда это просто startXray).
// Возвращает "ok" при успехе; при ошибке — nil и текст в errOut
// (освобождается через freeString). При любой ошибке всё гасится через
// stopXray (адаптеры + Xray).
//
//export startAutoTunnel
func startAutoTunnel(payloadJSON *C.char, errOut **C.char) (ret *C.char) {
	ret = nil
	ret = nil
	applyCoreMemLimits() // лимиты памяти — до build/хендшейка (scrypt) и Xray
	defer func() {
		if r := recover(); r != nil {
			logPanic("startAutoTunnel", r)
			stopXray() // паника обходит штатный cleanup — гасим полу-поднятое
			*errOut = C.CString(panicErr(r))
			ret = nil
		}
	}()
	merged, err := assembleAutoConfig(C.GoString(payloadJSON))
	if err != nil {
		*errOut = C.CString(shortError("startAutoTunnel: " + err.Error()))
		return nil
	}
	if err := startXrayInternal(merged); err != nil {
		stopXray()
		*errOut = C.CString(shortError("startAutoTunnel: " + err.Error()))
		return nil
	}
	*errOut = nil
	return C.CString("ok")
}
