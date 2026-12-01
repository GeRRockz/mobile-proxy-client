package main

import (
	"encoding/json"
	"fmt"
	"strconv"
	"testing"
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
