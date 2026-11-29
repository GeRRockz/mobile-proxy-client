package main

import (
	"encoding/json"
	"os"
	"strconv"
	"sync"
	"testing"
)

// TestPingOneManual — ручной диагностический тест pingOne.
// Запускается только при установленной PING_CONFIG_FILE, иначе пропускается:
//
//	PING_CONFIG_FILE=/path/to/config.json PING_TEST_URL=https://... \
//		PING_PARALLEL=4 go test -run TestPingOneManual -v
//
// PING_PARALLEL — число параллельных вызовов pingOne (дефолт 1), как
// приложение пингует несколько серверов одновременно в одном процессе.
func TestPingOneManual(t *testing.T) {
	path := os.Getenv("PING_CONFIG_FILE")
	if path == "" {
		t.Skip("PING_CONFIG_FILE not set")
	}

	testURL := os.Getenv("PING_TEST_URL")
	if testURL == "" {
		testURL = "https://www.gstatic.com/generate_204"
	}

	n := 1
	if s := os.Getenv("PING_PARALLEL"); s != "" {
		if v, err := strconv.Atoi(s); err == nil && v > 0 {
			n = v
		}
	}

	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read config file: %v", err)
	}

	// Включаем debug-логирование Xray (stderr), чтобы видеть внутренние
	// ошибки ядра — как в pingOne, через map.
	var cfg map[string]any
	if err := json.Unmarshal(raw, &cfg); err != nil {
		t.Fatalf("parse config JSON: %v", err)
	}
	cfg["log"] = map[string]any{"loglevel": "debug"}
	pretty, err := json.Marshal(cfg)
	if err != nil {
		t.Fatalf("marshal config JSON: %v", err)
	}

	t.Logf("config: %s, testURL: %s, parallel: %d", path, testURL, n)

	var (
		wg       sync.WaitGroup
		failed   int
		failMu   sync.Mutex
	)
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			ms, err := pingOne(string(pretty), testURL)
			if err != nil {
				failMu.Lock()
				failed++
				failMu.Unlock()
				t.Logf("goroutine %d: pingOne error: %s", id, err.Error())
			} else {
				t.Logf("goroutine %d: pingOne ok: %d ms", id, ms)
			}
		}(i)
	}
	wg.Wait()
	if failed > 0 {
		t.Fail()
	}
}
