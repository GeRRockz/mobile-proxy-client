package main

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"
)

// fedarishaEndpoint — разобранный storage.endpoint fedarisha-outbound.
type fedarishaEndpoint struct {
	scheme string
	host   string
	port   int
}

// fedarishaEndpointOf — извлекает endpoint из storage первого
// fedarisha-outbound конфига. Endpoint без схемы трактуется как https;
// порт — из endpoint, иначе дефолт схемы (https 443 / http 80). Явно
// указанный невалидный порт — невалидный endpoint (ok=false): предсказуемо
// проще, чем молчаливый fallback.
func fedarishaEndpointOf(cfg map[string]any) (fedarishaEndpoint, bool) {
	outbounds, _ := cfg["outbounds"].([]any)
	for _, obAny := range outbounds {
		ob, _ := obAny.(map[string]any)
		if ob == nil {
			continue
		}
		if proto, _ := ob["protocol"].(string); proto != "fedarisha" {
			continue
		}
		settings, _ := ob["settings"].(map[string]any)
		if settings == nil {
			return fedarishaEndpoint{}, false
		}
		storage, _ := settings["storage"].(map[string]any)
		if storage == nil {
			return fedarishaEndpoint{}, false
		}
		raw, _ := storage["endpoint"].(string)
		return parseFedarishaEndpoint(raw)
	}
	return fedarishaEndpoint{}, false
}

// parseFedarishaEndpoint — разбор строки endpoint: scheme://host[:port][/path].
// Невалидный порт (не число, 0, >=65536 — или url.Parse сам отверг endpoint)
// даёт ok=false: пробник по такому endpoint не запускается.
func parseFedarishaEndpoint(raw string) (fedarishaEndpoint, bool) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return fedarishaEndpoint{}, false
	}
	if !strings.Contains(raw, "://") {
		raw = "https://" + raw
	}
	u, err := url.Parse(raw)
	if err != nil || u.Hostname() == "" {
		return fedarishaEndpoint{}, false
	}
	ep := fedarishaEndpoint{scheme: "https", host: u.Hostname(), port: 443}
	if u.Scheme == "http" {
		ep.scheme, ep.port = "http", 80
	}
	if p := u.Port(); p != "" {
		n, err := strconv.Atoi(p)
		if err != nil || n <= 0 || n >= 65536 {
			return fedarishaEndpoint{}, false
		}
		ep.port = n
	}
	return ep, true
}

// startFedarishaS3Probe — диагностический пробник S3-endpoint'а из самого
// процесса расширения (тот же сетевой путь, что у aws-sdk fedarisha):
// DNS системным резолвером -> TCP -> HTTPS HEAD без авторизации. Каждый
// шаг с таймаутом и логом в stderr (журнал туннеля), итог одной строкой.
// Пробник не знает ключей и не строит подписанных URL — в лог попадает
// только host:port endpoint'а (endpoint и так не секрет). Запускается
// горутиной из startXrayInternal после старта инстанса и завершается сам
// (все шаги ограничены таймаутами); паники гасятся recover'ом с логом.
func startFedarishaS3Probe(cfg map[string]any) {
	go func() {
		defer func() {
			if r := recover(); r != nil {
				logPanic("s3-probe", r)
			}
		}()
		ep, ok := fedarishaEndpointOf(cfg)
		if !ok {
			fmt.Fprintf(os.Stderr, "s3-probe: FAIL: storage.endpoint not found in fedarisha config\n")
			return
		}
		probeS3Endpoint(ep)
	}()
}

// probeS3Endpoint — последовательность шагов пробника (см. startFedarishaS3Probe).
func probeS3Endpoint(ep fedarishaEndpoint) {
	hostport := net.JoinHostPort(ep.host, strconv.Itoa(ep.port))

	// Шаг 1: DNS — системный резолвер (как у aws-sdk: резолвит endpoint ОС-путём).
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	start := time.Now()
	ips, err := (&net.Resolver{}).LookupHost(ctx, ep.host)
	if err != nil {
		fmt.Fprintf(os.Stderr, "s3-probe: FAIL at step 1 (dns %s): %s (%dms)\n", ep.host, shortError(err.Error()), time.Since(start).Milliseconds())
		return
	}
	fmt.Fprintf(os.Stderr, "s3-probe: dns %s -> %v (%dms)\n", ep.host, ips, time.Since(start).Milliseconds())

	// Шаг 2: TCP до host:port.
	start = time.Now()
	conn, err := net.DialTimeout("tcp", hostport, 10*time.Second)
	if err != nil {
		fmt.Fprintf(os.Stderr, "s3-probe: FAIL at step 2 (tcp %s): %s (%dms)\n", hostport, shortError(err.Error()), time.Since(start).Milliseconds())
		return
	}
	local := conn.LocalAddr().String()
	_ = conn.Close()
	fmt.Fprintf(os.Stderr, "s3-probe: tcp %s connected from %s (%dms)\n", hostport, local, time.Since(start).Milliseconds())

	// Шаг 3: HTTPS без авторизации. Любой HTTP-статус (даже 403/400) —
	// DNS+TCP+TLS+HTTP работают, S3 отклонил только неподписанный запрос,
	// что для пробника без ключей ожидаемо.
	target := fmt.Sprintf("%s://%s/", ep.scheme, hostport)
	start = time.Now()
	client := &http.Client{Timeout: 15 * time.Second}
	resp, err := client.Head(target)
	if err != nil {
		fmt.Fprintf(os.Stderr, "s3-probe: FAIL at step 3 (https %s): %s (%dms)\n", target, shortError(err.Error()), time.Since(start).Milliseconds())
		return
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	_ = resp.Body.Close()
	fmt.Fprintf(os.Stderr, "s3-probe: https %s -> HTTP %s (%dms)\n", target, resp.Status, time.Since(start).Milliseconds())
	fmt.Fprintf(os.Stderr, "s3-probe: OK\n")
}
