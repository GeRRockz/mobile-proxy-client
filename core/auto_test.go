package main

import (
	"encoding/json"
	"fmt"
	"net"
	"os"
	"strconv"
	"testing"
	"time"
)

// TestAssembleAutoConfigMieru: mieru-адаптер + минимальный xray-конфиг →
// merged содержит socks-outbound "BALANCE-A1" с адресом/портом адаптера,
// исходные outbounds на месте. Адаптер поднят assembleAutoConfig — гасим
// через stopXray (он гасит все адаптеры).
func TestAssembleAutoConfigMieru(t *testing.T) {
	mieruPort := startMieruTestServer(t)
	link := "mierus://user:password@127.0.0.1?profile=test&port=" + strconv.Itoa(mieruPort) + "&protocol=TCP"

	payloadObj := map[string]any{
		"autoTunnel": true,
		"adapters": []any{
			map[string]any{"type": "mieru", "config": map[string]any{"url": link}},
		},
		"xray": map[string]any{
			"outbounds": []any{
				map[string]any{"tag": "direct", "protocol": "freedom"},
				map[string]any{"tag": "block", "protocol": "blackhole"},
			},
		},
	}
	payload, err := json.Marshal(payloadObj)
	if err != nil {
		t.Fatalf("marshal payload: %v", err)
	}

	merged, err := assembleAutoConfig(string(payload))
	if err != nil {
		t.Fatalf("assembleAutoConfig: %v", err)
	}
	defer stopXray()

	var cfg map[string]any
	if err := json.Unmarshal([]byte(merged), &cfg); err != nil {
		t.Fatalf("merged json: %v", err)
	}
	outbounds, _ := cfg["outbounds"].([]any)
	if len(outbounds) != 3 {
		t.Fatalf("outbounds len = %d, want 3", len(outbounds))
	}
	// исходные outbounds на месте
	direct, _ := outbounds[0].(map[string]any)
	if tag, _ := direct["tag"].(string); tag != "direct" {
		t.Errorf("outbounds[0].tag = %q, want direct", tag)
	}
	// адаптерный outbound — последний, тег BALANCE-A1, socks на 127.0.0.1:port
	adapted, _ := outbounds[2].(map[string]any)
	if tag, _ := adapted["tag"].(string); tag != "BALANCE-A1" {
		t.Fatalf("outbounds[2].tag = %q, want BALANCE-A1", tag)
	}
	if proto, _ := adapted["protocol"].(string); proto != "socks" {
		t.Fatalf("BALANCE-A1 protocol = %q, want socks", proto)
	}
	settings, _ := adapted["settings"].(map[string]any)
	servers, _ := settings["servers"].([]any)
	if len(servers) != 1 {
		t.Fatalf("BALANCE-A1 servers len = %d, want 1", len(servers))
	}
	server, _ := servers[0].(map[string]any)
	if address, _ := server["address"].(string); address != "127.0.0.1" {
		t.Errorf("BALANCE-A1 address = %q, want 127.0.0.1", address)
	}
	port, ok := server["port"].(float64)
	if !ok || port < 1 || port > 65535 {
		t.Errorf("BALANCE-A1 port = %v, want адаптерный порт в (0, 65535]", server["port"])
	}

	// адаптер реально поднят и гасится stopXray (defer): убедимся, что
	// состояние занято и после stopXray свободно
	mieruMu.Lock()
	running := mieruListener != nil
	mieruMu.Unlock()
	if !running {
		t.Error("mieru adapter not running after assembleAutoConfig")
	}
	stopXray()
	mieruMu.Lock()
	running = mieruListener != nil
	mieruMu.Unlock()
	if running {
		t.Error("mieru adapter still running after stopXray")
	}
}

// TestAssembleAutoConfigErrors: дубликат типа, неизвестный type, пустой xray,
// битый JSON — ошибки до старта адаптеров (состояние не протекает).
func TestAssembleAutoConfigErrors(t *testing.T) {
	tests := []struct {
		name    string
		payload string
	}{
		{"BadJSON", `not json`},
		{"EmptyXray", `{"autoTunnel":true,"adapters":[],"xray":null}`},
		{"UnknownType", `{"autoTunnel":true,"adapters":[{"type":"openvpn","config":{}}],"xray":{"outbounds":[]}}`},
		{"DuplicateType", `{"autoTunnel":true,"adapters":[{"type":"naive","config":{}},{"type":"naive","config":{}}],"xray":{"outbounds":[]}}`},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if _, err := assembleAutoConfig(tt.payload); err == nil {
				t.Errorf("assembleAutoConfig(%s) succeeded, want error", tt.name)
			} else {
				t.Logf("got expected error: %v", err)
			}
		})
	}

	// ошибки валидации возникают ДО старта адаптеров — глобалы чисты
	mieruMu.Lock()
	mieruLeaked := mieruListener != nil || mieruClient != nil
	mieruMu.Unlock()
	naiveMu.Lock()
	naiveLeaked := naiveListener != nil
	naiveMu.Unlock()
	if mieruLeaked || naiveLeaked {
		t.Error("adapter state leaked after assembleAutoConfig errors")
	}
}

// TestAutoAdaptersRestartCycle — ручной диагностический тест цикла
// старт/стоп адаптеров авто-туннеля (воспроизводит рестарт при смене
// Wi-Fi<->4G; главный подозреваемый — awg: CreateNetTUN/Close при повторе,
// amneziawg-go/gvisor). Запускается при заданном хотя бы одном из
// MIERU_URL / AWG_URL / NAIVE_URL (NAIVE_URL — JSON секции NaiveConfig),
// иначе пропускается:
//
//	MIERU_URL=mierus://... AWG_URL=vpn://... \
//		go test -run TestAutoAdaptersRestartCycle -v -timeout 5m
//
// 3 цикла: assembleAutoConfig (Xray не запускаем — на Linux нет tun) →
// проверка живости listener'ов (TCP-коннект на адрес каждого адаптера) →
// stopXray. Паника или зависание теста = источник падения расширения.
func TestAutoAdaptersRestartCycle(t *testing.T) {
	var adapters []any
	if link := os.Getenv("MIERU_URL"); link != "" {
		adapters = append(adapters, map[string]any{"type": "mieru", "config": map[string]any{"url": link}})
	}
	if link := os.Getenv("AWG_URL"); link != "" {
		adapters = append(adapters, map[string]any{"type": "awg", "config": map[string]any{"url": link}})
	}
	if raw := os.Getenv("NAIVE_URL"); raw != "" {
		var cfg map[string]any
		if err := json.Unmarshal([]byte(raw), &cfg); err != nil {
			t.Fatalf("NAIVE_URL is not a naive section JSON: %v", err)
		}
		adapters = append(adapters, map[string]any{"type": "naive", "config": cfg})
	}
	if len(adapters) == 0 {
		t.Skip("MIERU_URL / AWG_URL / NAIVE_URL not set")
	}

	xray := map[string]any{"outbounds": []any{
		map[string]any{"tag": "direct", "protocol": "freedom"},
		map[string]any{"tag": "block", "protocol": "blackhole"},
	}}
	payload, err := json.Marshal(map[string]any{
		"autoTunnel": true,
		"adapters":   adapters,
		"xray":       xray,
	})
	if err != nil {
		t.Fatalf("marshal payload: %v", err)
	}

	for cycle := 1; cycle <= 3; cycle++ {
		merged, err := assembleAutoConfig(string(payload))
		if err != nil {
			t.Fatalf("cycle %d: assembleAutoConfig: %v", cycle, err)
		}
		if merged == "" {
			t.Fatalf("cycle %d: empty merged config", cycle)
		}

		// живость: listener каждого адаптера принимает TCP-соединение
		var addrs []string
		naiveMu.Lock()
		if naiveListener != nil {
			addrs = append(addrs, naiveListener.Addr().String())
		}
		naiveMu.Unlock()
		mieruMu.Lock()
		if mieruListener != nil {
			addrs = append(addrs, mieruListener.Addr().String())
		}
		mieruMu.Unlock()
		awgMu.Lock()
		if awgListener != nil {
			addrs = append(addrs, awgListener.Addr().String())
		}
		awgMu.Unlock()
		if len(addrs) != len(adapters) {
			t.Fatalf("cycle %d: поднято %d адаптеров из %d", cycle, len(addrs), len(adapters))
		}
		for _, addr := range addrs {
			conn, err := net.DialTimeout("tcp", addr, 5*time.Second)
			if err != nil {
				t.Fatalf("cycle %d: адаптер %s не принимает TCP: %v", cycle, addr, err)
			}
			conn.Close()
		}

		stopXray()

		// после стопа все listener'ы закрыты
		naiveMu.Lock()
		naiveAlive := naiveListener != nil
		naiveMu.Unlock()
		mieruMu.Lock()
		mieruAlive := mieruListener != nil
		mieruMu.Unlock()
		awgMu.Lock()
		awgAlive := awgListener != nil
		awgMu.Unlock()
		if naiveAlive || mieruAlive || awgAlive {
			t.Fatalf("cycle %d: адаптеры не погашены после stopXray", cycle)
		}
		t.Logf("cycle %d ok: %d adapters, listeners: %v", cycle, len(adapters), addrs)
	}
}

// TestAssembleAutoConfigNoAdapters: payload без адаптеров → merged
// семантически равен исходному xray (балансир адаптеров не дописывается).
func TestAssembleAutoConfigNoAdapters(t *testing.T) {
	xray := `{"outbounds":[{"tag":"direct","protocol":"freedom"}],"routing":{"rules":[]}}`
	payload := fmt.Sprintf(`{"autoTunnel":true,"adapters":[],"xray":%s}`, xray)

	merged, err := assembleAutoConfig(payload)
	if err != nil {
		t.Fatalf("assembleAutoConfig: %v", err)
	}

	var got, want any
	if err := json.Unmarshal([]byte(merged), &got); err != nil {
		t.Fatalf("merged json: %v", err)
	}
	if err := json.Unmarshal([]byte(xray), &want); err != nil {
		t.Fatalf("xray json: %v", err)
	}
	gotJSON, _ := json.Marshal(got)
	wantJSON, _ := json.Marshal(want)
	if string(gotJSON) != string(wantJSON) {
		t.Fatalf("merged != xray:\nmerged: %s\nxray:   %s", gotJSON, wantJSON)
	}
}
