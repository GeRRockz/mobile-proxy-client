package main

/*
#include <stdlib.h>
*/
import "C"

import (
	"crypto/subtle"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Параметры диагностического сервера журнала.
const (
	// diagTailLimit — размер хвоста журнала, отдаваемого по HTTP.
	diagTailLimit = 512 * 1024
	// diagEmptyText — маркер пустого/отсутствующего журнала.
	diagEmptyText = "(журнал пуст)"
)

var (
	diagMu      sync.Mutex
	diagPort    int
	diagToken   string
	diagLogPath string
	diagSrv     *http.Server
)

// diagServeHTTP — единственный хендлер диагностического сервера:
// GET /log — хвост журнала, GET /log.old — хвост журнала предыдущего
// запуска (путь с суффиксом ".log", заменённым на ".old.log" — базовый
// путь передаётся один, старый файл выводится производным).
// Endpoints OpenFlux-адаптера (тот же token):
// GET  /openflux/status   — JSON состояния адаптера (состояние, carriers,
//
//	captcha, handshake, счётчики);
//
// GET  /openflux/log?since=N — redacted-журнал адаптера после курсора N;
// POST /openflux/exit-ip  — запустить асинхронный запрос exit-IP через
//
//	адаптер (SOCKS/gVisor путь);
//
// GET  /openflux/exit-ip  — кэшированный результат {ip,time,error};
// GET  /openflux/auth-proxy — remote-auth прокси {addr} (лениво поднимает;
//
//	404, если нет адаптера/сессии).
//
// GET  /traffic — {"uplink":N,"downlink":N,"debug":{instance,tag,counters,
//
//	source}} накопительный трафик Xray работающего инстанса (байты;
//	source — какая ветка дала значения: outbound — основная, proxy/tun не
//	инкрементит inbound-счётчики; инстанс не запущен — нули, source=none).
//
// Приложение опрашивает из своего процесса (cgo-экспорт coreTrafficStats
// видит только память своего процесса).
//
// Прочее — 404.
func diagServeHTTP(w http.ResponseWriter, r *http.Request) {
	if strings.HasPrefix(r.URL.Path, "/openflux/") && r.Method == http.MethodPost {
		diagOpenFluxPost(w, r)
		return
	}
	if r.Method != http.MethodGet {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	diagMu.Lock()
	token, logPath := diagToken, diagLogPath
	diagMu.Unlock()

	if !diagTokenOK(r.URL.Query().Get("token"), token) {
		w.WriteHeader(http.StatusForbidden)
		return
	}

	if strings.HasPrefix(r.URL.Path, "/openflux/") {
		diagOpenFluxGet(w, r)
		return
	}

	var path string
	switch r.URL.Path {
	case "/auto-target":
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		_ = json.NewEncoder(w).Encode(map[string]string{"tag": activeAutoTarget()})
		return
	case "/session-events":
		if logPath == "" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		data, err := diagReadTail(filepath.Join(filepath.Dir(logPath), "kagi-session-events.json"), 8*1024)
		if err != nil {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		_, _ = w.Write(data)
		return
	case "/traffic":
		// та же семантика, что coreTrafficStats: накопительные байты
		// TUN-инбаунда работающего инстанса; хендлер неблокирующий
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(trafficStatsJSON()))
		return
	case "/log":
		path = logPath
	case "/log.old":
		path = strings.TrimSuffix(logPath, ".log") + ".old.log"
	default:
		w.WriteHeader(http.StatusNotFound)
		return
	}

	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	data, err := diagReadTail(path, diagTailLimit)
	if err != nil || len(data) == 0 {
		fmt.Fprint(w, diagEmptyText)
		return
	}
	_, _ = w.Write(data)
}

// diagReadTail — хвост файла ДО tailLimit байт: seek в конец минус лимит
// и чтение ограниченным буфером (os.ReadFile тянул весь журнал ради
// обрезки — журнал бывает мегабайты).
func diagReadTail(path string, tail int) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if st.Size() == 0 {
		return nil, nil
	}
	off := st.Size() - int64(tail)
	if off < 0 {
		off = 0
	}
	if _, err := f.Seek(off, io.SeekStart); err != nil {
		return nil, err
	}
	return io.ReadAll(io.LimitReader(f, int64(tail)))
}

// diagTokenOK — проверка токена запроса: constant-time (subtle) — токен
// диагностического endpoint'а может брутфорситься по таймингу.
func diagTokenOK(got, want string) bool {
	if want == "" {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(got), []byte(want)) == 1
}

// diagOpenFluxPost — POST /openflux/* (токен обязателен): exit-ip,
// cookies, retry, activate.
func diagOpenFluxPost(w http.ResponseWriter, r *http.Request) {
	diagMu.Lock()
	token := diagToken
	diagMu.Unlock()
	if !diagTokenOK(r.URL.Query().Get("token"), token) {
		w.WriteHeader(http.StatusForbidden)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	switch r.URL.Path {
	case "/openflux/exit-ip":
		if a, ok := diagOpenFluxAdapter(w, r); ok {
			a.refreshExitIP()
		} else {
			return
		}
		w.WriteHeader(http.StatusAccepted)
		_, _ = w.Write([]byte(`{"started":true}`))
	case "/openflux/cookies":
		diagOpenFluxCookies(w, r)
	case "/openflux/retry":
		diagOpenFluxRetry(w, r)
	case "/openflux/activate":
		diagOpenFluxActivate(w, r)
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

// diagBodyLimits — лимиты тела POST-запросов (cookie-строка Яндекса
// бывает большой).
const (
	diagBodyLimit    = 64 * 1024
	diagCookiesLimit = 256 * 1024
)

// diagReadBody читает тело с явным лимитом: больше limit — 413
// {"error":"body too large"} (LimitReader молча режет JSON — это хуже).
func diagReadBody(w http.ResponseWriter, r *http.Request, limit int64) ([]byte, bool) {
	body, err := io.ReadAll(io.LimitReader(r.Body, limit+1))
	if err != nil {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write(mustJSON(map[string]string{"error": "read body: " + err.Error()}))
		return nil, false
	}
	if int64(len(body)) > limit {
		w.WriteHeader(http.StatusRequestEntityTooLarge)
		_, _ = w.Write(mustJSON(map[string]string{"error": "body too large"}))
		return nil, false
	}
	return body, true
}

// diagOpenFluxCookies — POST /openflux/cookies:
// {"carrier":"vyandex","cookie":"name1=v1; name2=v2"} → 200
// {"applied":true,"carrier":"vyandex","cookies":N,"restart":bool} или
// 400 {"error":"..."} (адаптер не запущен, носитель не найден, пустой
// cookie). Значения cookies в ответе/логе не отдаются.
func diagOpenFluxCookies(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Carrier     string `json:"carrier"`
		Cookie      string `json:"cookie"`
		ExitRequest string `json:"exitRequest"`
		ProfileID   string `json:"profileID"`
	}
	body, ok := diagReadBody(w, r, diagCookiesLimit)
	if !ok {
		return
	}
	if err := json.Unmarshal(body, &req); err != nil {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write(mustJSON(map[string]string{"error": "json: " + err.Error()}))
		return
	}
	if req.Carrier == "" || req.Cookie == "" {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write(mustJSON(map[string]string{"error": "carrier and cookie are required"}))
		return
	}
	n, restarted, err := openfluxSubmitCookies(req.Carrier, req.Cookie, req.ExitRequest, req.ProfileID)
	if err != nil {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write(mustJSON(map[string]string{"error": err.Error()}))
		return
	}
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(mustJSON(map[string]any{
		"applied": true, "carrier": req.Carrier, "cookies": n, "restart": restarted,
	}))
}

// diagOpenFluxActivate — POST /openflux/activate:
// {"carrier":"boards"} → 202 {"activating":true} (асинхронно: будильник +
// ожидание live до 30с, затем переключение активного) / 400
// {"error":"…"} (адаптер не запущен, носитель не найден/запаркован).
func diagOpenFluxActivate(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Carrier string `json:"carrier"`
	}
	body, ok := diagReadBody(w, r, diagBodyLimit)
	if !ok {
		return
	}
	if err := json.Unmarshal(body, &req); err != nil {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write(mustJSON(map[string]string{"error": "json: " + err.Error()}))
		return
	}
	if req.Carrier == "" {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write(mustJSON(map[string]string{"error": "carrier is required"}))
		return
	}
	a, ok := diagOpenFluxAdapter(w, r)
	if !ok {
		return
	}
	if err := a.activate(req.Carrier); err != nil {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write(mustJSON(map[string]string{"error": err.Error()}))
		return
	}
	w.WriteHeader(http.StatusAccepted)
	_, _ = w.Write(mustJSON(map[string]bool{"activating": true}))
}

// diagOpenFluxRetry — POST /openflux/retry: {"carrier":"avito"} или {} →
// 200 {"ok":true} / 400 {"error":"..."}.
func diagOpenFluxRetry(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Carrier string `json:"carrier"`
	}
	body, ok := diagReadBody(w, r, diagBodyLimit)
	if !ok {
		return
	}
	if len(body) > 0 {
		if err := json.Unmarshal(body, &req); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write(mustJSON(map[string]string{"error": "json: " + err.Error()}))
			return
		}
	}
	a, ok := diagOpenFluxAdapter(w, r)
	if !ok {
		return
	}
	if err := a.retry(req.Carrier); err != nil {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write(mustJSON(map[string]string{"error": err.Error()}))
		return
	}
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(mustJSON(map[string]bool{"ok": true}))
}

// diagOpenFluxGet — GET /openflux/* (токен уже проверен вызывающим).
func diagOpenFluxGet(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	a, ok := diagOpenFluxAdapter(w, r)
	if !ok {
		return
	}
	switch r.URL.Path {
	case "/openflux/status":
		_, _ = w.Write(a.statusJSON())
	case "/openflux/auth-proxy":
		addr, err := a.authProxyAddr()
		if err != nil {
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write(mustJSON(map[string]string{"error": err.Error()}))
			return
		}
		_, _ = w.Write(mustJSON(map[string]string{"addr": addr}))
	case "/openflux/log":
		since, _ := strconv.ParseInt(r.URL.Query().Get("since"), 10, 64)
		_, _ = w.Write(a.logJSON(since))
	case "/openflux/exit-ip":
		_, _ = w.Write(a.exitIPJSON())
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

func diagOpenFluxAdapter(w http.ResponseWriter, r *http.Request) (*openfluxAdapter, bool) {
	a := openfluxCurrentAdapter()
	profile := r.URL.Query().Get("profile")
	if profile != "" && (a == nil || a.profileID != profile) {
		w.WriteHeader(http.StatusConflict)
		_, _ = w.Write(mustJSON(map[string]string{"error": "OpenFlux profile changed"}))
		return nil, false
	}
	return a, true
}

// startDiagServerImpl — логика диагностического сервера без cgo (тестируемая
// напрямую): идемпотентный запуск HTTP-сервера на 127.0.0.1:port.
// port 0 — выбрать свободный порт; возвращается фактический.
// Возвращает слушающий порт; при ошибке — 0 и ошибка.
func startDiagServerImpl(port int, token, logPath string) (int, error) {
	diagMu.Lock()
	defer diagMu.Unlock()
	if diagPort != 0 {
		// уже слушаем — повторный вызов no-op
		return diagPort, nil
	}

	ln, err := net.Listen("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)))
	if err != nil {
		return 0, err
	}
	diagPort = ln.Addr().(*net.TCPAddr).Port
	diagToken = token
	diagLogPath = logPath

	mux := http.NewServeMux()
	mux.HandleFunc("/", diagServeHTTP)
	// таймауты: медленный/зависший клиент не держит гороутину сервера
	// (diag живёт в расширении — каждая гороутина в счёт бюджета памяти)
	srv := &http.Server{
		Handler:           mux,
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       30 * time.Second,
		IdleTimeout:       60 * time.Second,
	}
	diagSrv = srv
	go func() {
		_ = srv.Serve(ln)
	}()

	return diagPort, nil
}

// stopDiagServerImpl — гасит диагностический сервер и сбрасывает его
// параметры. В бою не вызывается (сервер живёт с процессом расширения);
// нужен тестам — сервер глобальный, чужие токен/пути не должны протекать
// между тестами. Идемпотентен.
func stopDiagServerImpl() {
	diagMu.Lock()
	defer diagMu.Unlock()
	if diagSrv == nil {
		return
	}
	_ = diagSrv.Close()
	diagSrv = nil
	diagPort = 0
	diagToken = ""
	diagLogPath = ""
}

// startDiagServer поднимает диагностический HTTP-сервер на 127.0.0.1:port —
// обход для чтения журнала stderr расширения, когда App Group недоступна
// (GBox-подпись) и sendProviderMessage не работает: приложение забирает
// журнал по GET http://127.0.0.1:<port>/log[.old]?token=..., пока VPN активен.
// Идемпотентен: повторный вызов — no-op, возвращает уже слушающий порт.
// port 0 — выбрать свободный порт (возвращается фактический).
// logPath — базовый путь kagi-tunnel-stderr.log (расширение пишет туда же,
// куда редиректит stderr; работает и с fallback-путём контейнера расширения).
// Возвращает порт строкой (freeString); при ошибке — nil и текст в errOut.
// Остановка не нужна: сервер живёт с процессом расширения.
//
//export startDiagServer
func startDiagServer(port C.int, token *C.char, logPath *C.char, errOut **C.char) (ret *C.char) {
	ret = nil
	*errOut = nil
	defer func() {
		if r := recover(); r != nil {
			logPanic("startDiagServer", r)
			*errOut = C.CString(panicErr(r))
			ret = nil
		}
	}()

	actualPort, err := startDiagServerImpl(int(port), C.GoString(token), C.GoString(logPath))
	if err != nil {
		*errOut = C.CString("startDiagServer: " + err.Error())
		return nil
	}
	return C.CString(strconv.Itoa(actualPort))
}
