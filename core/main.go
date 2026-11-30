package main

/*
#include <stdlib.h>
*/
import "C"

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"runtime"
	"runtime/debug"
	"strings"
	"sync"
	"time"
	"unsafe"

	"github.com/xtls/xray-core/core"
	_ "github.com/xtls/xray-core/main/distro/all"
)

var (
	mu       sync.Mutex
	instance *core.Instance
)

// setTunFd передаёт Xray файловый дескриптор utun-интерфейса.
// Нужно вызвать до startXray.
//
//export setTunFd
func setTunFd(fd C.int) {
	_ = os.Setenv("xray.tun.fd", fmt.Sprintf("%d", int(fd)))
}

// setXrayAssetPath задаёт каталог с geoip.dat/geosite.dat для geosite/geoip
// правил маршрутизации. Нужно вызвать до startXray.
//
//export setXrayAssetPath
func setXrayAssetPath(path *C.char) {
	_ = os.Setenv("xray.location.asset", C.GoString(path))
}

// pingConfig проверяет сервер: поднимает временный инстанс Xray с конфигом
// (inbounds заменяются на локальный socks), выполняет GET testURL через него
// и возвращает задержку в миллисекундах. -1 при ошибке.
//
//export pingConfig
func pingConfig(configJSON *C.char, testURL *C.char) C.longlong {
	ms, err := pingOne(C.GoString(configJSON), C.GoString(testURL))
	if err != nil {
		return -1
	}
	return C.longlong(ms)
}

// pingConfig2 — то же, что pingConfig, но при ошибке дополнительно
// возвращает текст ошибки через errOut (C.CString, освобождается через
// freeString; nil при успехе).
//
//export pingConfig2
func pingConfig2(configJSON *C.char, testURL *C.char, errOut **C.char) C.longlong {
	ms, err := pingOne(C.GoString(configJSON), C.GoString(testURL))
	if err != nil {
		*errOut = C.CString(shortError(err.Error()))
		return -1
	}
	*errOut = nil
	return C.longlong(ms)
}

func shortError(s string) string {
	r := []rune(s)
	if len(r) > 300 {
		return string(r[:300])
	}
	return s
}

func pingOne(configJSON, testURL string) (int64, error) {
	var cfg map[string]any
	if err := json.Unmarshal([]byte(configJSON), &cfg); err != nil {
		return 0, err
	}

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return 0, err
	}
	port := ln.Addr().(*net.TCPAddr).Port
	_ = ln.Close()

	cfg["inbounds"] = []any{map[string]any{
		"tag":      "ping-socks",
		"listen":   "127.0.0.1",
		"port":     port,
		"protocol": "socks",
		"settings": map[string]any{"auth": "noauth", "udp": false},
	}}
	raw, err := json.Marshal(cfg)
	if err != nil {
		return 0, err
	}
	config, err := core.LoadConfig("json", strings.NewReader(normalizeXHTTP(string(raw))))
	if err != nil {
		return 0, err
	}
	server, err := core.New(config)
	if err != nil {
		return 0, err
	}
	if err := server.Start(); err != nil {
		_ = server.Close()
		return 0, err
	}
	defer server.Close()

	proxyURL, _ := url.Parse(fmt.Sprintf("socks5://127.0.0.1:%d", port))
	client := &http.Client{
		Timeout: 6 * time.Second,
		Transport: &http.Transport{
			Proxy:             http.ProxyURL(proxyURL),
			DisableKeepAlives: true,
		},
	}
	start := time.Now()
	resp, err := client.Get(testURL)
	if err != nil {
		return 0, err
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	_ = resp.Body.Close()
	if resp.StatusCode >= 500 {
		return 0, fmt.Errorf("status %d", resp.StatusCode)
	}
	return time.Since(start).Milliseconds(), nil
}

// normalizeXHTTP переименовывает устаревшие ключи XHTTP extra
// (sessionIDPlacement -> sessionPlacement, sessionIDKey -> sessionKey),
// чтобы конфиги от панелей со старым именованием собирались в новом ядре.
// При любой ошибке парсинга возвращает исходную строку без изменений.
func normalizeXHTTP(configJSON string) string {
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
		stream, _ := ob["streamSettings"].(map[string]any)
		if stream == nil {
			continue
		}
		xhttp, _ := stream["xhttpSettings"].(map[string]any)
		if xhttp == nil {
			continue
		}
		extra, _ := xhttp["extra"].(map[string]any)
		if extra == nil {
			continue
		}
		for old, new := range map[string]string{
			"sessionIDPlacement": "sessionPlacement",
			"sessionIDKey":       "sessionKey",
		} {
			if v, ok := extra[old]; ok {
				if _, exists := extra[new]; !exists {
					extra[new] = v
				}
				delete(extra, old)
				changed = true
			}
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

// startXray запускает Xray с переданным JSON-конфигом.
// Возвращает nil при успехе или строку с ошибкой (освобождается через freeString).
//
//export startXray
func startXray(configJSON *C.char) *C.char {
	// Мягкий лимит памяти Go-runtime (не heap-only и не RSS-процесса):
	// 40 МБ + агрессивный GC. Native-память расширения в лимит не входит.
	debug.SetGCPercent(50)
	debug.SetMemoryLimit(40 << 20)

	if err := startXrayInternal(normalizeXHTTP(C.GoString(configJSON))); err != nil {
		return C.CString(err.Error())
	}
	return nil
}

// startXrayInternal запускает экземпляр Xray из JSON-конфига cfg
// (cfg должен быть уже нормализован через normalizeXHTTP).
// startXray и startNaiveTunnel / startMieruTunnel (naive.go / mieru.go)
// пользуются одной точкой входа.
func startXrayInternal(cfg string) error {
	mu.Lock()
	defer mu.Unlock()
	if instance != nil {
		return errors.New("xray is already running")
	}
	config, err := core.LoadConfig("json", strings.NewReader(cfg))
	if err != nil {
		return fmt.Errorf("load config: %w", err)
	}
	server, err := core.New(config)
	if err != nil {
		return fmt.Errorf("new instance: %w", err)
	}
	if err := server.Start(); err != nil {
		_ = server.Close()
		return fmt.Errorf("start: %w", err)
	}
	instance = server
	return nil
}

// stopXray останавливает запущенный экземпляр.
//
//export stopXray
func stopXray() {
	naiveStop()
	mieruStop()
	mu.Lock()
	defer mu.Unlock()
	if instance != nil {
		_ = instance.Close()
		instance = nil
	}
}

// xrayRunning возвращает 1, если экземпляр запущен.
//
//export xrayRunning
func xrayRunning() C.int {
	mu.Lock()
	defer mu.Unlock()
	if instance != nil {
		return 1
	}
	return 0
}

// xrayVersion возвращает версию ядра (строка, освобождается через freeString).
//
//export xrayVersion
func xrayVersion() *C.char {
	v := core.Version()
	return C.CString(v)
}

// coreMemStats возвращает JSON со статистикой памяти runtime (освобождается через freeString).
//
//export coreMemStats
func coreMemStats() *C.char {
	return C.CString(memStatsJSON())
}

// freeString освобождает строку, возвращённую из Go.
//
//export freeString
func freeString(s *C.char) {
	C.free(unsafe.Pointer(s))
}

func main() {}

// memStatsJSON — runtime.MemStats + число горутин, JSON.
func memStatsJSON() string {
	var m runtime.MemStats
	runtime.ReadMemStats(&m)
	out, _ := json.Marshal(map[string]any{
		"heapAlloc":    m.HeapAlloc,
		"heapSys":      m.HeapSys,
		"heapIdle":     m.HeapIdle,
		"stackSys":     m.StackSys,
		"sys":          m.Sys,
		"numGC":        m.NumGC,
		"pauseTotalNs": m.PauseTotalNs,
		"goroutines":   runtime.NumGoroutine(),
	})
	return string(out)
}
