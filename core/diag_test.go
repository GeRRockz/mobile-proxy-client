package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	xraynet "github.com/xtls/xray-core/common/net"
	"github.com/xtls/xray-core/common/session"
	"github.com/xtls/xray-core/features/routing"
	routingSession "github.com/xtls/xray-core/features/routing/session"
)

// TestStartDiagServerImpl: сервер на свободном порту (port 0), GET /log с
// верным токеном — хвост 64 КБ большого файла; неверный токен — 403;
// /log.old — производный путь; прочие пути — 404; пустой файл — маркер;
// повторный вызов — no-op с тем же портом.
func TestStartDiagServerImpl(t *testing.T) {
	dir := t.TempDir()
	logPath := filepath.Join(dir, "kagi-tunnel-stderr.log")
	oldPath := filepath.Join(dir, "kagi-tunnel-stderr.old.log")

	// большой файл: хвост 64 КБ из большего содержимого
	big := bytes.Repeat([]byte("x"), diagTailLimit+1234)
	if err := os.WriteFile(logPath, big, 0o644); err != nil {
		t.Fatalf("write log: %v", err)
	}
	if err := os.WriteFile(oldPath, []byte("old log content"), 0o644); err != nil {
		t.Fatalf("write old log: %v", err)
	}

	port, err := startDiagServerImpl(0, "test-token", logPath)
	if err != nil {
		t.Fatalf("startDiagServerImpl: %v", err)
	}
	if port < 1 || port > 65535 {
		t.Fatalf("port = %d, want в (0, 65535]", port)
	}
	base := "http://127.0.0.1:" + strconv.Itoa(port)

	// /log с верным токеном: ровно хвост 64 КБ
	resp, err := http.Get(base + "/log?token=test-token")
	if err != nil {
		t.Fatalf("get /log: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("/log status = %d", resp.StatusCode)
	}
	if len(body) != diagTailLimit {
		t.Fatalf("/log body len = %d, want %d", len(body), diagTailLimit)
	}
	if !bytes.Equal(body, bytes.Repeat([]byte("x"), diagTailLimit)) {
		t.Fatal("/log body is not the file tail")
	}

	// неверный токен — 403
	resp, err = http.Get(base + "/log?token=wrong")
	if err != nil {
		t.Fatalf("get /log wrong token: %v", err)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != 403 {
		t.Fatalf("wrong token status = %d, want 403", resp.StatusCode)
	}
	// без токена — 403
	resp, err = http.Get(base + "/log")
	if err != nil {
		t.Fatalf("get /log no token: %v", err)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != 403 {
		t.Fatalf("no token status = %d, want 403", resp.StatusCode)
	}

	// /log.old — производный путь
	resp, err = http.Get(base + "/log.old?token=test-token")
	if err != nil {
		t.Fatalf("get /log.old: %v", err)
	}
	body, _ = io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != 200 || string(body) != "old log content" {
		t.Fatalf("/log.old = %d %q", resp.StatusCode, body)
	}

	// прочий путь — 404
	resp, err = http.Get(base + "/other?token=test-token")
	if err != nil {
		t.Fatalf("get /other: %v", err)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != 404 {
		t.Fatalf("/other status = %d, want 404", resp.StatusCode)
	}

	// пустой файл — маркер «(журнал пуст)»
	if err := os.WriteFile(logPath, nil, 0o644); err != nil {
		t.Fatalf("truncate log: %v", err)
	}
	resp, err = http.Get(base + "/log?token=test-token")
	if err != nil {
		t.Fatalf("get /log empty: %v", err)
	}
	body, _ = io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != 200 || string(body) != diagEmptyText {
		t.Fatalf("/log empty = %d %q", resp.StatusCode, body)
	}

	// идемпотентность: повторный вызов — no-op, тот же порт
	port2, err := startDiagServerImpl(0, "test-token", logPath)
	if err != nil {
		t.Fatalf("second startDiagServerImpl: %v", err)
	}
	if port2 != port {
		t.Fatalf("second call port = %d, want %d", port2, port)
	}
}

func TestDiagAutoTargetEndpoint(t *testing.T) {
	stopDiagServerImpl()
	stopXray()
	port, err := startDiagServerImpl(0, "auto-token", "")
	if err != nil {
		t.Fatal(err)
	}
	defer stopDiagServerImpl()
	defer stopXray()
	url := "http://127.0.0.1:" + strconv.Itoa(port) + "/auto-target"
	getTarget := func(token string, wantCode int, wantTag string) {
		t.Helper()
		resp, err := http.Get(url + "?token=" + token)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		if resp.StatusCode != wantCode {
			t.Fatalf("status = %d, want %d", resp.StatusCode, wantCode)
		}
		if wantCode == http.StatusOK {
			var body map[string]string
			if err := json.NewDecoder(resp.Body).Decode(&body); err != nil || body["tag"] != wantTag {
				t.Fatalf("target = %q, want %q (decode: %v)", body["tag"], wantTag, err)
			}
		}
	}
	getTarget("wrong", http.StatusForbidden, "")
	getTarget("auto-token", http.StatusOK, "")

	const config = `{
		"outbounds": [{"tag":"BALANCE-1","protocol":"freedom"},{"tag":"BALANCE-A1","protocol":"freedom"}],
		"observatory": {},
		"routing": {
			"rules": [{"type":"field","network":"tcp,udp","balancerTag":"balance"}],
			"balancers": [{"tag":"balance","selector":["BALANCE"],"strategy":{"type":"leastPing"},"fallbackTag":"BALANCE-A1"}]
		}
	}`
	if err := startXrayInternal(config); err != nil {
		t.Fatal(err)
	}
	getTarget("auto-token", http.StatusOK, "")
	router := instance.GetFeature(routing.RouterType()).(routing.Router)
	overrides := router.(routing.BalancerOverrider)
	ctx := session.ContextWithOutbounds(context.Background(), []*session.Outbound{{
		Target: xraynet.TCPDestination(xraynet.DomainAddress("example.test"), 443),
	}})
	pick := func(wantTag string) {
		t.Helper()
		result, err := router.PickRoute(routingSession.AsRoutingContext(ctx))
		if err != nil {
			t.Fatal(err)
		}
		if got := result.GetOutboundTag(); got != wantTag {
			t.Fatalf("routed to %q, want %q", got, wantTag)
		}
	}
	pick("BALANCE-A1")
	getTarget("auto-token", http.StatusOK, "BALANCE-A1")
	if err := overrides.SetOverrideTarget("balance", "BALANCE-1"); err != nil {
		t.Fatal(err)
	}
	getTarget("auto-token", http.StatusOK, "BALANCE-A1")
	pick("BALANCE-1")
	getTarget("auto-token", http.StatusOK, "BALANCE-1")
	if err := overrides.SetOverrideTarget("balance", ""); err != nil {
		t.Fatal(err)
	}
	getTarget("auto-token", http.StatusOK, "BALANCE-1")
	pick("BALANCE-A1")
	getTarget("auto-token", http.StatusOK, "BALANCE-A1")
	stopXray()
	getTarget("auto-token", http.StatusOK, "")
}

// TestDiagTrafficEndpoint: GET /traffic?token=... — та же семантика, что
// coreTrafficStats, но через diag-сервер (процесс приложения опрашивает
// расширение по HTTP). Без инстанса Xray — нули (200); после трафика
// через реальный инстанс — растущие значения; неверный токен — 403;
// после stopXray — снова нули.
func TestDiagTrafficEndpoint(t *testing.T) {
	// сервер глобальный — гасим возможный чужой инстанс (порядок тестов
	// при -shuffle произвольный) и поднимаем свой
	stopDiagServerImpl()
	port, err := startDiagServerImpl(0, "traffic-token", "")
	if err != nil {
		t.Fatalf("startDiagServerImpl: %v", err)
	}
	defer stopDiagServerImpl()
	base := "http://127.0.0.1:" + strconv.Itoa(port)

	// ответ /traffic: uplink/downlink + debug (instance/tag/counters/source)
	type trafficResp struct {
		Uplink   int64 `json:"uplink"`
		Downlink int64 `json:"downlink"`
		Debug    struct {
			Instance bool   `json:"instance"`
			Tag      string `json:"tag"`
			Counters int    `json:"counters"`
			Source   string `json:"source"`
		} `json:"debug"`
	}

	getTraffic := func() (int, trafficResp) {
		t.Helper()
		resp, err := http.Get(base + "/traffic?token=traffic-token")
		if err != nil {
			t.Fatalf("get /traffic: %v", err)
		}
		defer resp.Body.Close()
		body, _ := io.ReadAll(resp.Body)
		var tr trafficResp
		if err := json.Unmarshal(body, &tr); err != nil {
			t.Fatalf("unmarshal %q: %v", body, err)
		}
		if tr.Uplink < 0 || tr.Downlink < 0 {
			t.Fatalf("negative counters in %q", body)
		}
		return resp.StatusCode, tr
	}

	// неверный токен — 403
	resp, err := http.Get(base + "/traffic?token=wrong")
	if err != nil {
		t.Fatalf("get /traffic wrong token: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("wrong token status = %d, want 403", resp.StatusCode)
	}

	// без инстанса — нули, 200, source=none
	code, tr := getTraffic()
	if code != 200 || tr.Uplink != 0 || tr.Downlink != 0 {
		t.Fatalf("no instance: code=%d up=%d down=%d, want 200 zeros", code, tr.Uplink, tr.Downlink)
	}
	if tr.Debug.Instance || tr.Debug.Source != "none" {
		t.Fatalf("no instance debug: %+v, want instance=false source=none", tr.Debug)
	}

	// реальный инстанс (по образцу TestTrafficStatsEndToEnd): dokodemo-инбаунд
	// с тегом tun + freedom → echo-сервер
	echo, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("echo listen: %v", err)
	}
	defer echo.Close()
	echoPort := echo.Addr().(*net.TCPAddr).Port
	go func() {
		for {
			c, err := echo.Accept()
			if err != nil {
				return
			}
			go func() {
				_, _ = io.Copy(c, c)
				c.Close()
			}()
		}
	}()
	dok, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("dokodemo port probe: %v", err)
	}
	dokPort := dok.Addr().(*net.TCPAddr).Port
	dok.Close()

	cfg := fmt.Sprintf(`{
		"inbounds": [{"tag": "tun", "protocol": "dokodemo-door", "listen": "127.0.0.1", "port": %d, "settings": {"address": "127.0.0.1", "port": %d}}],
		"outbounds": [{"tag": "direct", "protocol": "freedom", "settings": {"domainStrategy": "UseIPv4"}}]
	}`, dokPort, echoPort)
	if err := startXrayInternal(cfg); err != nil {
		t.Fatalf("startXrayInternal: %v", err)
	}
	defer stopXray()

	conn, err := net.Dial("tcp", fmt.Sprintf("127.0.0.1:%d", dokPort))
	if err != nil {
		t.Fatalf("dial inbound: %v", err)
	}
	payload := make([]byte, 2048)
	for i := range payload {
		payload[i] = byte(i % 251)
	}
	if _, err := conn.Write(payload); err != nil {
		t.Fatalf("write: %v", err)
	}
	echoBuf := make([]byte, len(payload))
	if _, err := io.ReadFull(conn, echoBuf); err != nil {
		t.Fatalf("read echo: %v", err)
	}
	conn.Close()

	// endpoint отдаёт растущие значения (обновление может добежать
	// асинхронно — поллим); источник — outbound-счётчики (proxy/tun не
	// инкрементит inbound — приоритет outbound ветки)
	deadline := time.Now().Add(10 * time.Second)
	for {
		code, tr = getTraffic()
		if tr.Uplink > 0 && tr.Downlink > 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("counters not grown via endpoint: code=%d %+v", code, tr)
		}
		time.Sleep(50 * time.Millisecond)
	}
	if tr.Uplink < int64(len(payload)) || tr.Downlink < int64(len(payload)) {
		t.Errorf("endpoint counters less than payload: up=%d down=%d (payload %d)", tr.Uplink, tr.Downlink, len(payload))
	}
	if !tr.Debug.Instance || tr.Debug.Source != "outbound" {
		t.Errorf("debug = %+v, want instance=true source=outbound", tr.Debug)
	}
	if tr.Debug.Tag != "tun" || tr.Debug.Counters <= 0 {
		t.Errorf("debug = %+v, want tag=tun counters>0", tr.Debug)
	}

	// после стопа инстанса — нули, source=none
	stopXray()
	code, tr = getTraffic()
	if code != 200 || tr.Uplink != 0 || tr.Downlink != 0 || tr.Debug.Source != "none" {
		t.Fatalf("after stop: code=%d %+v, want 200 zeros source=none", code, tr)
	}
}

// TestDiagOpenFluxRoutesHTTP: все маршруты /openflux/* отвечают через
// РЕАЛЬНЫЙ HTTP-сервер (не прямой вызов хендлеров — так ловится
// незарегистрированный маршрут, как было с /openflux/activate: POST
// возвращал 404). Без адаптера: GET status/log/exit-ip — 200, POST
// exit-ip — 202, POST cookies/retry/activate — 400 («adapter not
// running»), GET auth-proxy — 404 by design (нет адаптера/сессии).
// Неверный токен — 403 на каждом маршруте.
func TestDiagOpenFluxRoutesHTTP(t *testing.T) {
	stopDiagServerImpl()
	port, err := startDiagServerImpl(0, "routes-token", filepath.Join(t.TempDir(), "kagi-tunnel-stderr.log"))
	if err != nil {
		t.Fatalf("startDiagServerImpl: %v", err)
	}
	defer stopDiagServerImpl()
	base := "http://127.0.0.1:" + strconv.Itoa(port)

	do := func(method, path, body string, token string) (int, string) {
		t.Helper()
		var rd io.Reader
		if body != "" {
			rd = strings.NewReader(body)
		}
		req, err := http.NewRequest(method, base+path+"?token="+token, rd)
		if err != nil {
			t.Fatalf("new request: %v", err)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("%s %s: %v", method, path, err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(b)
	}

	for _, tt := range []struct {
		method, path, body string
		wantCode           int
		note               string
	}{
		{"POST", "/openflux/activate", `{"carrier":"boards"}`, 400, "activate ДОЛЖЕН быть маршрутом (был 404)"},
		{"POST", "/openflux/retry", `{}`, 400, ""},
		{"POST", "/openflux/cookies", `{"carrier":"boards","cookie":"a=1"}`, 400, ""},
		{"POST", "/openflux/exit-ip", "", 202, ""},
		{"GET", "/openflux/status", "", 200, ""},
		{"GET", "/openflux/log", "", 200, ""},
		{"GET", "/openflux/exit-ip", "", 200, ""},
		{"GET", "/openflux/auth-proxy", "", 404, "by design: нет адаптера/сессии"},
	} {
		code, body := do(tt.method, tt.path, tt.body, "routes-token")
		if code != tt.wantCode {
			t.Errorf("%s %s = %d (%s), want %d\nbody: %s", tt.method, tt.path, code, tt.note, tt.wantCode, body)
		}
	}

	// неверный токен — 403 на каждом маршруте (и POST, и GET)
	for _, tt := range []struct{ method, path, body string }{
		{"POST", "/openflux/activate", `{"carrier":"boards"}`},
		{"POST", "/openflux/retry", `{}`},
		{"POST", "/openflux/cookies", `{"carrier":"x","cookie":"y"}`},
		{"POST", "/openflux/exit-ip", ""},
		{"GET", "/openflux/status", ""},
		{"GET", "/openflux/log", ""},
		{"GET", "/openflux/exit-ip", ""},
		{"GET", "/openflux/auth-proxy", ""},
	} {
		code, _ := do(tt.method, tt.path, tt.body, "wrong")
		if code != http.StatusForbidden {
			t.Errorf("%s %s wrong token = %d, want 403", tt.method, tt.path, code)
		}
	}
}

// TestDiagReadTail: хвост файла читается seek'ом (не os.ReadFile всего
// журнала): файл больше лимита — ровно tailLimit байт; меньше — целиком;
// пустой/отсутствующий — ошибка/пусто.
func TestDiagReadTail(t *testing.T) {
	dir := t.TempDir()
	big := filepath.Join(dir, "big.log")
	payload := bytes.Repeat([]byte("x"), diagTailLimit+1234)
	if err := os.WriteFile(big, payload, 0o644); err != nil {
		t.Fatalf("write big: %v", err)
	}
	got, err := diagReadTail(big, diagTailLimit)
	if err != nil {
		t.Fatalf("diagReadTail big: %v", err)
	}
	if !bytes.Equal(got, payload[len(payload)-diagTailLimit:]) {
		t.Fatalf("tail = %d bytes, want ровно последний %d", len(got), diagTailLimit)
	}
	// файл меньше лимита — целиком
	small := filepath.Join(dir, "small.log")
	if err := os.WriteFile(small, []byte("short"), 0o644); err != nil {
		t.Fatalf("write small: %v", err)
	}
	got, err = diagReadTail(small, diagTailLimit)
	if err != nil || string(got) != "short" {
		t.Fatalf("diagReadTail small = %q, %v", got, err)
	}
	// отсутствующий — ошибка
	if _, err := diagReadTail(filepath.Join(dir, "missing"), 10); err == nil {
		t.Fatal("missing file: no error")
	}
}

// TestDiagTokenOK: constant-time-проверка токена: пустой ожидаемый —
// отказ всегда; совпадение — ок; иначе — отказ.
func TestDiagTokenOK(t *testing.T) {
	if diagTokenOK("x", "") {
		t.Fatal("empty want must reject")
	}
	if diagTokenOK("", "secret") {
		t.Fatal("empty got must reject")
	}
	if !diagTokenOK("secret", "secret") {
		t.Fatal("equal tokens must pass")
	}
	if diagTokenOK("secret", "secreu") {
		t.Fatal("different tokens must reject")
	}
	if diagTokenOK("secret2", "secret") {
		t.Fatal("different-length tokens must reject")
	}
}
