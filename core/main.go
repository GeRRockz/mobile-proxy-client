package main

/*
#include <stdlib.h>
*/
import "C"

import (
	"context"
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
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unsafe"

	"github.com/enfein/mieru/v3/apis/client"
	"github.com/xtls/xray-core/app/stats"
	"github.com/xtls/xray-core/core"
	featurestats "github.com/xtls/xray-core/features/stats"
	_ "github.com/xtls/xray-core/main/distro/all"
)

var (
	mu            sync.Mutex
	instance      *core.Instance
	tunInboundTag string // тег инбаунда TUN текущего инстанса (для trafficTotals)
)

// setTunFd передаёт Xray файловый дескриптор utun-интерфейса.
// Нужно вызвать до startXray.
//
//export setTunFd
func setTunFd(fd C.int) {
	defer recoverVoidLog("setTunFd")
	_ = os.Setenv("xray.tun.fd", fmt.Sprintf("%d", int(fd)))
}

// setXrayAssetPath задаёт каталог с geoip.dat/geosite.dat для geosite/geoip
// правил маршрутизации. Нужно вызвать до startXray.
//
//export setXrayAssetPath
func setXrayAssetPath(path *C.char) {
	defer recoverVoidLog("setXrayAssetPath")
	_ = os.Setenv("xray.location.asset", C.GoString(path))
}

// pingConfig проверяет сервер: поднимает временный инстанс Xray с конфигом
// (inbounds заменяются на локальный socks), выполняет GET testURL через него
// и возвращает задержку в миллисекундах. -1 при ошибке.
//
//export pingConfig
func pingConfig(configJSON *C.char, testURL *C.char) (ret C.longlong) {
	ret = -1
	defer func() {
		if r := recover(); r != nil {
			logPanic("pingConfig", r)
			ret = -1
		}
	}()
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
func pingConfig2(configJSON *C.char, testURL *C.char, errOut **C.char) (ret C.longlong) {
	ret = -1
	defer func() {
		if r := recover(); r != nil {
			logPanic("pingConfig2", r)
			*errOut = C.CString(panicErr(r))
			ret = -1
		}
	}()
	ms, err := pingOne(C.GoString(configJSON), C.GoString(testURL))
	if err != nil {
		*errOut = C.CString(shortError(err.Error()))
		return -1
	}
	*errOut = nil
	return C.longlong(ms)
}

// Лимиты памяти Go-runtime (мягкие: не heap-only и не RSS-процесса;
// native-память расширения в лимит не входит).
const (
	// coreMemLimit — рабочий лимит.
	coreMemLimit = 40 << 20
	// coreConnectMemLimit — connect-фаза openflux: scrypt-деривации KDF
	// (32 МиБ транзитного буфера каждая) идут ДО старта Xray; ужатый
	// лимит удерживает RSS ниже jetsam-порога Network Extension (~50 МБ).
	coreConnectMemLimit = 24 << 20
)

// coreMemLimitCurrent — применённый в runtime лимит (единый источник для
// статуса: SetMemoryLimit(-1) — документированный геттер, но зависимость от
// неявного состояния runtime нам не нужна). Пишется только в setCoreMemLimit.
var coreMemLimitCurrent int64

// setCoreMemLimit устанавливает лимит и запоминает его.
func setCoreMemLimit(limit int64) {
	atomic.StoreInt64(&coreMemLimitCurrent, limit)
	debug.SetMemoryLimit(limit)
}

// coreMemLimitSnapshot — применённый лимит (для /openflux/status).
func coreMemLimitSnapshot() int64 {
	return atomic.LoadInt64(&coreMemLimitCurrent)
}

// applyCoreMemLimits — рабочий лимит + агрессивный GC. Вызывается в
// начале КАЖДОГО start*-пути (не только startXray): адаптерные пути
// стартуют Xray через startXrayInternal, а их build/хендшейк
// (scrypt-деривации — самые памятьёмкие) идут ДО него.
func applyCoreMemLimits() {
	debug.SetGCPercent(50)
	setCoreMemLimit(coreMemLimit)
}

func shortError(s string) string {
	r := []rune(s)
	if len(r) > 300 {
		return string(r[:300])
	}
	return s
}

// panicErr формирует текст ошибки из пойманной паники. Паника внутри
// cgo-экспорта убивает весь процесс расширения (значок VPN гаснет),
// поэтому каждый экспорт ловит её recover'ом и возвращает как обычную
// ошибку по своей сигнатуре (errOut / -1 / nil), плюс лог в stderr.
func panicErr(r any) string {
	return "internal panic: " + shortError(fmt.Sprint(r))
}

// logPanic — лог пойманной паники экспорта в stderr (диагностика на
// устройстве); вызывается из recover-defer перед формировкой ответа.
func logPanic(export string, r any) {
	fmt.Fprintf(os.Stderr, "cgo %s: %s\n", export, panicErr(r))
}

// recoverVoidLog — recover для void-экспортов: глушит панику с логом в
// stderr (канала ошибки наружу у таких функций нет).
func recoverVoidLog(export string) {
	if r := recover(); r != nil {
		logPanic(export, r)
	}
}

func pingOne(configJSON, testURL string) (int64, error) {
	if w, err := parsePingWrapper(configJSON); err != nil {
		return 0, err
	} else if w != nil {
		return pingWrapper(w, testURL)
	}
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

// pingConfigWrapper — JSON-обёртка профиля naive/mieru/awg/openflux для
// pingOne: {"naive":{...}} / {"mieru":{...}} / {"awg":{...}} /
// {"openflux":{...}} (+ remarks). Обёртка — если ровно одна секция непустая
// и не "null" (больше одной — ошибка, ни одной — это обычный Xray-конфиг,
// идёт путём выше).
type pingConfigWrapper struct {
	Naive    json.RawMessage `json:"naive"`
	Mieru    json.RawMessage `json:"mieru"`
	AWG      json.RawMessage `json:"awg"`
	OpenFlux json.RawMessage `json:"openflux"`
	Remarks  string          `json:"remarks"`
}

// parsePingWrapper разбирает configJSON как обёртку профиля
// naive/mieru/awg/openflux. Возвращает (обёртка, nil), если ровно одна
// секция задана; (nil, nil) — секций нет (путь Xray); ошибку — если задано
// больше одной. Битый JSON — тоже (nil, nil): путь Xray выдаст свою ошибку
// парсинга.
func parsePingWrapper(configJSON string) (*pingConfigWrapper, error) {
	var w pingConfigWrapper
	if err := json.Unmarshal([]byte(configJSON), &w); err != nil {
		return nil, nil
	}
	set := func(raw json.RawMessage) bool { return len(raw) > 0 && string(raw) != "null" }
	sections := 0
	for _, raw := range []json.RawMessage{w.Naive, w.Mieru, w.AWG, w.OpenFlux} {
		if set(raw) {
			sections++
		}
	}
	switch sections {
	case 0:
		return nil, nil
	case 1:
		return &w, nil
	default:
		return nil, errors.New("wrapper must have exactly one of naive, mieru, awg, openflux sections")
	}
}

// pingWrapper пингует обёртку профиля naive/mieru/awg: поднимает для замера
// ЛОКАЛЬНОЕ соединение протокола и делает GET testURL через http.Client
// с этим диалом (замер — зеркально Xray-пути pingOne: от старта GET,
// дренаж до 4096 байт, статус >= 500 — ошибка).
func pingWrapper(w *pingConfigWrapper, testURL string) (int64, error) {
	dial, cleanup, proto, err := pingWrapperDial(w)
	if err != nil {
		return 0, fmt.Errorf("%s ping: %w", proto, err)
	}
	defer cleanup()

	client := &http.Client{
		Timeout: 6 * time.Second,
		Transport: &http.Transport{
			DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
				host, portStr, err := net.SplitHostPort(addr)
				if err != nil {
					return nil, err
				}
				port, err := strconv.Atoi(portStr)
				if err != nil {
					return nil, err
				}
				return dial(ctx, host, port)
			},
			DisableKeepAlives: true,
		},
	}
	start := time.Now()
	resp, err := client.Get(testURL)
	if err != nil {
		return 0, fmt.Errorf("%s ping: %w", proto, err)
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	_ = resp.Body.Close()
	if resp.StatusCode >= 500 {
		return 0, fmt.Errorf("%s ping: status %d", proto, resp.StatusCode)
	}
	return time.Since(start).Milliseconds(), nil
}

// pingWrapperDial строит диал-функцию + cleanup для обёртки. Глобальное
// состояние адаптеров (naivePool, mieruClient, awgInst, openfluxInst и пр.)
// НЕ трогаем: пинг идёт параллельно с работающим туннелем и с пингами
// других серверов. naive — собственный naiveH2Pool (naiveDialWithPool);
// mieru — собственный client.NewClient (после Stop не переиспользуется);
// awg — собственный инстанс туннеля (awgUp/Close); openflux — собственные
// Session+tunnel (openfluxUp/inst.close), глобалы не трогаются.
func pingWrapperDial(w *pingConfigWrapper) (dial func(ctx context.Context, host string, port int) (net.Conn, error), cleanup func(), proto string, err error) {
	if len(w.Naive) > 0 && string(w.Naive) != "null" {
		var cfg NaiveConfig
		if err := json.Unmarshal(w.Naive, &cfg); err != nil {
			return nil, nil, "naive", err
		}
		if err := cfg.Validate(); err != nil {
			return nil, nil, "naive", fmt.Errorf("validation: %w", err)
		}
		pool := &naiveH2Pool{cfg: &cfg}
		return func(ctx context.Context, host string, port int) (net.Conn, error) {
			_ = ctx // naive-диал на пул-конне без контекста (как в адаптере)
			return naiveDialWithPool(pool, host, port)
		}, pool.close, "naive", nil
	}

	if len(w.Mieru) > 0 && string(w.Mieru) != "null" {
		var mc MieruConfig
		if err := json.Unmarshal(w.Mieru, &mc); err != nil {
			return nil, nil, "mieru", err
		}
		if err := mc.Validate(); err != nil {
			return nil, nil, "mieru", fmt.Errorf("validation: %w", err)
		}
		profile, err := mieruProfileFromLink(mc.URL)
		if err != nil {
			return nil, nil, "mieru", fmt.Errorf("profile: %w", err)
		}
		c := client.NewClient()
		if err := c.Store(&client.ClientConfig{Profile: profile}); err != nil {
			return nil, nil, "mieru", fmt.Errorf("client store: %w", err)
		}
		if err := c.Start(); err != nil {
			return nil, nil, "mieru", fmt.Errorf("client start: %w", err)
		}
		return func(ctx context.Context, host string, port int) (net.Conn, error) {
			// addr — как в SOCKS5-обработчике адаптера: IP — *net.TCPAddr,
			// домен — mieruTargetAddr (FQDN резолвит сервер)
			var addr net.Addr
			if ip := net.ParseIP(host); ip != nil {
				addr = &net.TCPAddr{IP: ip, Port: port}
			} else {
				addr = mieruTargetAddr{host: host, port: port}
			}
			return c.DialContext(ctx, addr)
		}, func() { _ = c.Stop() }, "mieru", nil
	}

	if len(w.OpenFlux) > 0 && string(w.OpenFlux) != "null" {
		// openflux: собственные Session/tunnel (openfluxUp), глобальный
		// адаптер не трогаем
		var oc OpenFluxConfig
		if err := json.Unmarshal(w.OpenFlux, &oc); err != nil {
			return nil, nil, "openflux", err
		}
		if err := oc.Validate(); err != nil {
			return nil, nil, "openflux", fmt.Errorf("validation: %w", err)
		}
		link, _, err := openfluxLinkConfig(oc.URL)
		if err != nil {
			return nil, nil, "openflux", err
		}
		inst, err := openfluxUp(link)
		if err != nil {
			return nil, nil, "openflux", err
		}
		return func(ctx context.Context, host string, port int) (net.Conn, error) {
			// домен резолвит сам gVisor-стек туннеля (системный резолвер)
			return openfluxBackend{tun: inst.tun}.DialContext(ctx, host, port)
		}, inst.close, "openflux", nil
	}

	// awg: собственный инстанс туннеля (awgUp), глобальный адаптер не трогаем
	var lc AWGLinkConfig
	if err := json.Unmarshal(w.AWG, &lc); err != nil {
		return nil, nil, "awg", err
	}
	if err := lc.Validate(); err != nil {
		return nil, nil, "awg", fmt.Errorf("validation: %w", err)
	}
	awgCfg, err := parseAwgLink(lc.URL)
	if err != nil {
		return nil, nil, "awg", fmt.Errorf("link: %w", err)
	}
	inst, err := awgUp(awgCfg)
	if err != nil {
		return nil, nil, "awg", err
	}
	return func(ctx context.Context, host string, port int) (net.Conn, error) {
		// FQDN резолвит сам netstack (DNS через туннель AWG)
		return inst.DialContext(ctx, host, port)
	}, inst.Close, "awg", nil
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
func startXray(configJSON *C.char) (ret *C.char) {
	ret = nil
	defer func() {
		if r := recover(); r != nil {
			logPanic("startXray", r)
			// паника обходит штатные cleanup-пути — гасим возможные
			// полу-поднятые адаптеры/инстанс, иначе повторный старт
			// упрётся в "already running"
			stopXray()
			ret = C.CString(panicErr(r))
		}
	}()
	// Мягкий лимит памяти (см. applyCoreMemLimits)
	applyCoreMemLimits()

	if err := startXrayInternal(normalizeXHTTP(C.GoString(configJSON))); err != nil {
		return C.CString(err.Error())
	}
	return nil
}

// startXrayInternal запускает экземпляр Xray из JSON-конфига cfg
// (cfg должен быть уже нормализован через normalizeXHTTP).
// startXray и startNaiveTunnel / startMieruTunnel (naive.go / mieru.go)
// пользуются одной точкой входа. Перед загрузкой включает счётчики
// трафика (injectStatsConfig) для coreTrafficStats — для всех режимов.
func startXrayInternal(cfg string) error {
	mu.Lock()
	defer mu.Unlock()
	if instance != nil {
		return errors.New("xray is already running")
	}
	tunTag := ""
	if parsed := map[string]any{}; json.Unmarshal([]byte(cfg), &parsed) == nil && parsed != nil {
		tunTag = findTunInboundTag(parsed)
		if injectStatsMap(parsed) {
			if raw, err := json.Marshal(parsed); err == nil {
				cfg = string(raw)
			}
		}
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
	tunInboundTag = tunTag
	return nil
}

// stopXray останавливает запущенный экземпляр.
//
//export stopXray
func stopXray() {
	defer recoverVoidLog("stopXray")
	naiveStop()
	mieruStop()
	awgStop()
	openfluxStop()
	mu.Lock()
	defer mu.Unlock()
	if instance != nil {
		_ = instance.Close()
		instance = nil
	}
	tunInboundTag = ""
}

// xrayRunning возвращает 1, если экземпляр запущен.
//
//export xrayRunning
func xrayRunning() (ret C.int) {
	ret = 0
	defer func() {
		if r := recover(); r != nil {
			logPanic("xrayRunning", r)
			ret = 0
		}
	}()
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
func xrayVersion() (ret *C.char) {
	ret = nil // nil -> Swift-сторона показывает "unknown"
	defer func() {
		if r := recover(); r != nil {
			logPanic("xrayVersion", r)
			ret = nil
		}
	}()
	v := core.Version()
	return C.CString(v)
}

// coreMemStats возвращает JSON со статистикой памяти runtime (освобождается через freeString).
//
//export coreMemStats
func coreMemStats() (ret *C.char) {
	ret = nil // nil -> Swift-сторона показывает "unknown"
	defer func() {
		if r := recover(); r != nil {
			logPanic("coreMemStats", r)
			ret = nil
		}
	}()
	return C.CString(memStatsJSON())
}

// coreTrafficStats возвращает JSON {"uplink":N,"downlink":N} — накопительный
// трафик работающего туннеля в БАЙТАХ с момента старта (приложение само
// считает дельту для скорости). Uplink — от устройства в сеть, downlink —
// к устройству: считаем на TUN-инбаунде (единая точка входа всего
// VPN-трафика, не зависит от outbound-структуры: балансиры/observatory/
// direct-правила). Нет tun-инбаунда — сумма по всем inbound-счётчикам,
// нет инбаундов — по outbound'ам. Инстанс не запущен / stats недоступны —
// {"uplink":0,"downlink":0} без ошибки. Освобождается через freeString.
//
//export coreTrafficStats
func coreTrafficStats() (ret *C.char) {
	ret = nil
	defer func() {
		if r := recover(); r != nil {
			logPanic("coreTrafficStats", r)
			ret = nil
		}
	}()
	return C.CString(trafficStatsJSON())
}

// trafficStatsJSON — {"uplink":N,"downlink":N} для coreTrafficStats.
func trafficStatsJSON() string {
	up, down := trafficTotals()
	out, _ := json.Marshal(map[string]int64{"uplink": up, "downlink": down})
	return string(out)
}

// trafficTotals — накопительные байты (uplink, downlink) работающего
// инстанса Xray через stats-менеджер. Приоритет: счётчики TUN-инбаунда →
// все inbound-счётчики → все outbound-счётчики.
func trafficTotals() (uplink, downlink int64) {
	mu.Lock()
	inst, tunTag := instance, tunInboundTag
	mu.Unlock()
	if inst == nil {
		return 0, 0
	}
	sm, ok := inst.GetFeature(featurestats.ManagerType()).(featurestats.Manager)
	if !ok || sm == nil {
		return 0, 0
	}
	if tunTag != "" {
		upC := sm.GetCounter("inbound>>>" + tunTag + ">>>traffic>>>uplink")
		downC := sm.GetCounter("inbound>>>" + tunTag + ">>>traffic>>>downlink")
		if upC != nil || downC != nil {
			// счётчики TUN-инбаунда живут с момента старта (ноль до
			// первого трафика — это честный ноль, не «нет данных»)
			if upC != nil {
				uplink = upC.Value()
			}
			if downC != nil {
				downlink = downC.Value()
			}
			return uplink, downlink
		}
		// счётчиков TUN-инбаунда нет (тег не совпал) — падаем в общий обход
	}
	// VisitCounters есть только у конкретного app/stats.Manager (в
	// features-интерфейсе его нет)
	mgr, ok := sm.(*stats.Manager)
	if !ok {
		return 0, 0
	}
	var inUp, inDown, outUp, outDown int64
	haveInbound := false
	const (
		pfxInbound  = "inbound>>>"
		pfxOutbound = "outbound>>>"
		sfxUplink   = ">>>traffic>>>uplink"
		sfxDownlink = ">>>traffic>>>downlink"
	)
	mgr.VisitCounters(func(name string, c featurestats.Counter) bool {
		switch {
		case strings.HasPrefix(name, pfxInbound):
			if _, dir, ok := splitCounterTag(name[len(pfxInbound):]); ok {
				haveInbound = true
				if dir == "uplink" {
					inUp += c.Value()
				} else {
					inDown += c.Value()
				}
			}
		case strings.HasPrefix(name, pfxOutbound):
			if _, dir, ok := splitCounterTag(name[len(pfxOutbound):]); ok {
				if dir == "uplink" {
					outUp += c.Value()
				} else {
					outDown += c.Value()
				}
			}
		}
		return true
	})
	if haveInbound {
		return inUp, inDown
	}
	return outUp, outDown
}

// splitCounterTag — «tag>>>traffic>>>uplink|downlink» → (tag, направление).
func splitCounterTag(s string) (tag, dir string, ok bool) {
	const mid = ">>>traffic>>>"
	i := strings.LastIndex(s, mid)
	if i <= 0 || i+len(mid) >= len(s) {
		return "", "", false
	}
	return s[:i], s[i+len(mid):], true
}

// freeString освобождает строку, возвращённую из Go.
// recover-обёртки не имеет: C.free не паникует в Go-смысле (сегфолт
// recover и так не ловит), а любое лишнее действие здесь — риск для
// корректности освобождения.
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
