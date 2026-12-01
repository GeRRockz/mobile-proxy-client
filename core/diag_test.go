package main

import (
	"bytes"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"testing"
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
