package main

/*
#include <stdlib.h>
*/
import "C"

import (
	"fmt"
	"net"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
)

// Параметры диагностического сервера журнала.
const (
	// diagTailLimit — размер хвоста журнала, отдаваемого по HTTP.
	diagTailLimit = 64 * 1024
	// diagEmptyText — маркер пустого/отсутствующего журнала.
	diagEmptyText = "(журнал пуст)"
)

var (
	diagMu      sync.Mutex
	diagPort    int
	diagToken   string
	diagLogPath string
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
// GET  /openflux/exit-ip  — кэшированный результат {ip,time,error}.
// Прочее — 404.
func diagServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == "/openflux/exit-ip" && r.Method == http.MethodPost {
		diagOpenFluxExitIPPost(w, r)
		return
	}
	if r.Method != http.MethodGet {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	diagMu.Lock()
	token, logPath := diagToken, diagLogPath
	diagMu.Unlock()

	if r.URL.Query().Get("token") != token || token == "" {
		w.WriteHeader(http.StatusForbidden)
		return
	}

	if strings.HasPrefix(r.URL.Path, "/openflux/") {
		diagOpenFluxGet(w, r)
		return
	}

	var path string
	switch r.URL.Path {
	case "/log":
		path = logPath
	case "/log.old":
		path = strings.TrimSuffix(logPath, ".log") + ".old.log"
	default:
		w.WriteHeader(http.StatusNotFound)
		return
	}

	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	data, err := os.ReadFile(path)
	if err != nil || len(data) == 0 {
		fmt.Fprint(w, diagEmptyText)
		return
	}
	if len(data) > diagTailLimit {
		data = data[len(data)-diagTailLimit:]
	}
	_, _ = w.Write(data)
}

// diagOpenFluxExitIPPost — POST /openflux/exit-ip (токен обязателен):
// запускает асинхронный refresh, ответ 202 {"started":true}.
func diagOpenFluxExitIPPost(w http.ResponseWriter, r *http.Request) {
	diagMu.Lock()
	token := diagToken
	diagMu.Unlock()
	if r.URL.Query().Get("token") != token || token == "" {
		w.WriteHeader(http.StatusForbidden)
		return
	}
	openfluxExitIPRefresh()
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusAccepted)
	_, _ = w.Write([]byte(`{"started":true}`))
}

// diagOpenFluxGet — GET /openflux/* (токен уже проверен вызывающим).
func diagOpenFluxGet(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	switch r.URL.Path {
	case "/openflux/status":
		_, _ = w.Write(openfluxStatusJSON())
	case "/openflux/log":
		since, _ := strconv.ParseInt(r.URL.Query().Get("since"), 10, 64)
		_, _ = w.Write(openfluxLogJSON(since))
	case "/openflux/exit-ip":
		_, _ = w.Write(openfluxExitIPJSON())
	default:
		w.WriteHeader(http.StatusNotFound)
	}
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
	srv := &http.Server{Handler: mux}
	go func() {
		_ = srv.Serve(ln)
	}()

	return diagPort, nil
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
