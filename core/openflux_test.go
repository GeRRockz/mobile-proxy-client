package main

import (
	"bufio"
	"bytes"
	"compress/flate"
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"runtime/debug"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/p1neappleXpress/OpenFlux/share"
	"github.com/p1neappleXpress/OpenFlux/transport"
	"github.com/p1neappleXpress/OpenFlux/transport/manager"
	"github.com/p1neappleXpress/OpenFlux/transport/registry"
	"github.com/p1neappleXpress/OpenFlux/tunnel"
)

// openfluxTestSecret — фейковый ключ (не секрет), длина ≥ MinSecretChars.
const openfluxTestSecret = "test-secret-0123456789abcdef"

// openfluxRawLink собирает openflux://-ссылку в обход share.Encode (без
// валидации): для конфигов, которые Encode не выпустит (пустые транспорты,
// negotiate без secret) — их должна отвергать валидация Decode.
func openfluxRawLink(t *testing.T, payload any) string {
	t.Helper()
	raw, err := json.Marshal(payload)
	if err != nil {
		t.Fatalf("marshal payload: %v", err)
	}
	var buf bytes.Buffer
	w, err := flate.NewWriter(&buf, flate.BestCompression)
	if err != nil {
		t.Fatalf("flate writer: %v", err)
	}
	if _, err := w.Write(raw); err != nil {
		t.Fatalf("flate write: %v", err)
	}
	if err := w.Close(); err != nil {
		t.Fatalf("flate close: %v", err)
	}
	return share.Prefix + base64.RawURLEncoding.EncodeToString(buf.Bytes())
}

// openfluxTestDirectLink — валидная ссылка с одним direct-транспортом на
// dial (сгенерирована через share.Encode, как настоящий экспорт).
func openfluxTestDirectLink(t *testing.T, dial string) string {
	t.Helper()
	link, err := share.Encode(share.Config{
		Name:      "test-exit",
		Negotiate: true,
		Secret:    openfluxTestSecret,
		Context:   transport.ContextPlaceholder,
		Transports: []share.Transport{{
			Type: "direct",
			Dial: dial,
		}},
	})
	if err != nil {
		t.Fatalf("share.Encode: %v", err)
	}
	return link
}

func TestOpenFluxConfigValidate(t *testing.T) {
	cases := []struct {
		name    string
		cfgJSON string
		wantErr string
	}{
		{"empty url", `{"url":""}`, "url is required"},
		{"missing url", `{}`, "url is required"},
		{"wrong scheme", `{"url":"https://example.com"}`, "scheme must be openflux://"},
		{"mieru link", `{"url":"mieru://xxx"}`, "scheme must be openflux://"},
		{"broken json", `{not json`, "json unmarshal"},
	}
	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			_, err := openfluxStart(tt.cfgJSON)
			if err == nil {
				t.Fatalf("openfluxStart(%s) succeeded, want error", tt.cfgJSON)
			}
			if !strings.Contains(err.Error(), tt.wantErr) {
				t.Errorf("error = %q, want substring %q", err, tt.wantErr)
			}
		})
	}
}

// TestOpenFluxLinkValidation: ошибки разбора ссылки (сам разбор — share.Decode,
// адаптер проверяет stream-режим и транспорт).
func TestOpenFluxLinkValidation(t *testing.T) {
	cases := []struct {
		name    string
		url     string
		wantErr string
	}{
		{"not a link", "openflux://v2/abcdef", "unsupported link version"},
		{"damaged", "openflux://v1/@@@", "bad link"},
		{"not openflux", "https://example.com", "scheme must be openflux://"},
		{"no transports", openfluxRawLink(t, map[string]any{"transports": []any{}}), "no transports"},
		{"negotiate without secret", openfluxRawLink(t, map[string]any{
			"negotiate":  true,
			"transports": []any{map[string]any{"type": "direct", "dial": "example.com:443"}},
		}), "secret"},
		{"stream mode", openfluxRawLink(t, map[string]any{
			"mode":       "stream",
			"transports": []any{map[string]any{"type": "cupsonline", "url": "https://cups.example/rooms"}},
		}), "stream mode не поддерживается"},
	}
	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			_, err := openfluxStart(fmt.Sprintf(`{"url":%q}`, tt.url))
			if err == nil {
				t.Fatalf("openfluxStart accepted %q", tt.url)
			}
			if !strings.Contains(err.Error(), tt.wantErr) {
				t.Errorf("error = %q, want substring %q", err, tt.wantErr)
			}
			// после ошибки адаптер не «занят» — повторный старт не падает
			// с "already running"
			if a := openfluxAdapterState(); a == ofStateConnected || a == ofStateConnecting {
				t.Errorf("adapter left running after failed start (state %s)", a)
			}
		})
	}
}

// TestOpenFluxSpecsOf: построение спеков транспортов — имена (Type,
// суффикс -N для дубликатов, явное Name), direct → dial в params и пустой
// url, приоритеты сохраняются.
func TestOpenFluxSpecsOf(t *testing.T) {
	c := share.Config{
		Negotiate: true,
		Secret:    openfluxTestSecret,
		Transports: []share.Transport{
			{Type: "direct", Dial: "exit.example.com:443", Priority: 100},
			{Type: "yandex", URL: "https://yandex.example/doc1", Priority: 30},
			{Type: "yandex", URL: "https://yandex.example/doc2", Priority: 10},
			{Type: "mailru", Name: "backup", URL: "https://mail.example/doc", Priority: 20},
		},
	}
	specs := openfluxSpecsOf(c)
	if len(specs) != 4 {
		t.Fatalf("len(specs) = %d, want 4", len(specs))
	}
	want := []struct {
		name     string
		typ      string
		url      string
		priority int
		dial     string
	}{
		{"direct", "direct", "", 100, "exit.example.com:443"},
		{"yandex", "yandex", "https://yandex.example/doc1", 30, ""},
		{"yandex-2", "yandex", "https://yandex.example/doc2", 10, ""},
		{"backup", "mailru", "https://mail.example/doc", 20, ""},
	}
	for i, w := range want {
		s := specs[i]
		if s.Name != w.name || s.Type != w.typ || s.URL != w.url || s.Priority != w.priority {
			t.Errorf("specs[%d] = {%s %s %s %d}, want {%s %s %s %d}",
				i, s.Name, s.Type, s.URL, s.Priority, w.name, w.typ, w.url, w.priority)
		}
		if w.dial == "" {
			if s.Params != nil {
				t.Errorf("specs[%d].params = %v, want nil", i, s.Params)
			}
			continue
		}
		if got, _ := s.Params["dial"].(string); got != w.dial {
			t.Errorf("specs[%d].params[dial] = %q, want %q", i, got, w.dial)
		}
	}
}

// TestOpenFluxSpecsContext: контекст шифрования — по правилу KDFContexts
// (URL носителя высшего приоритета, direct URL не называет канал) и
// совпадает с share.ContextOf.
func TestOpenFluxSpecsContext(t *testing.T) {
	c := share.Config{
		Negotiate: true,
		Secret:    openfluxTestSecret,
		Transports: []share.Transport{
			{Type: "direct", Dial: "exit.example.com:443", Priority: 100},
			{Type: "yandex", URL: "https://yandex.example/doc1", Priority: 30},
			{Type: "mailru", URL: "https://mail.example/doc", Priority: 20},
		},
	}
	specs := openfluxSpecsOf(c)
	sources := make([]transport.ContextSource, len(specs))
	for i, s := range specs {
		sources[i] = transport.ContextSource{Type: s.Type, URL: s.URL, Priority: s.Priority}
	}
	context, alternates := transport.KDFContexts(c.Context, "", sources)
	// v0.18.0: primary = URL лучшего по приоритету носителя, именующего
	// канал (direct выше приоритетом, но его URL канал не называет);
	// плейсхолдер — фолбэк, ушёл в альтернативы
	if context != "https://yandex.example/doc1" {
		t.Errorf("context = %q, want best carrier URL %q", context, "https://yandex.example/doc1")
	}
	found := false
	for _, alt := range alternates {
		if alt == transport.ContextPlaceholder {
			found = true
		}
	}
	if !found {
		t.Errorf("placeholder not in alternates: %v", alternates)
	}
	if context != share.ContextOf(c) {
		t.Errorf("context %q != share.ContextOf %q", context, share.ContextOf(c))
	}
}

// openfluxTestExit поднимает изолированную exit-сторону OpenFlux на
// loopback (direct-транспорт listen): сессия отвечает на хендшейк клиента,
// без туннеля (для теста старта/рестарта хватает хендшейка).
func openfluxTestExit(t *testing.T, secret string) (dial string, stop func()) {
	t.Helper()

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("reserve port: %v", err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	_ = ln.Close()
	listen := net.JoinHostPort("127.0.0.1", strconv.Itoa(port))

	sess, err := transport.NewSession(transport.PeerParameters{
		Capabilities: transport.CapabilityIPv4 | transport.CapabilityTCP |
			transport.CapabilityUDP | transport.CapabilityICMPErrors,
		MaxPacketSize: transport.MaxNegotiatedPacket,
	}, true)
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	sources := []transport.ContextSource{{Type: "direct", Priority: 0}}
	context, _ := transport.KDFContexts("", "", sources)
	tr, err := registry.New("direct", "", map[string]any{"listen": listen}, registry.Options{
		Base:      transport.DefaultConfig(),
		IsExit:    true,
		LowMemory: true,
	})
	if err != nil {
		t.Fatalf("registry.New: %v", err)
	}
	if err := sess.AddTransport("direct", tr, secret, context, 0); err != nil {
		t.Fatalf("AddTransport: %v", err)
	}
	if err := sess.Start(); err != nil {
		t.Fatalf("exit session start: %v", err)
	}
	return listen, func() { _ = sess.Stop() }
}

// TestOpenFluxRestart: старт против loopback-exit, повторный старт до
// остановки (ошибка already running), стоп, рестарт после стопа.
// openfluxWaitState ждёт состояние адаптера (опрос openfluxAdapterState).
func openfluxWaitState(t *testing.T, want string, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for {
		if got := openfluxAdapterState(); got == want {
			return
		} else if got == ofStateFailed {
			t.Fatalf("adapter failed while waiting for %q", want)
		}
		if time.Now().After(deadline) {
			t.Fatalf("adapter did not reach %q within %v (state %q)", want, timeout, openfluxAdapterState())
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// TestOpenFluxRestart: старт против loopback-exit (хендшейк в фоне —
// ждём connected), повторный старт до остановки (ошибка already running),
// стоп, рестарт после стопа.
func TestOpenFluxRestart(t *testing.T) {
	dial, stopExit := openfluxTestExit(t, openfluxTestSecret)
	defer stopExit()

	cfgJSON, err := json.Marshal(OpenFluxConfig{URL: openfluxTestDirectLink(t, dial)})
	if err != nil {
		t.Fatalf("marshal config: %v", err)
	}

	addr1, err := openfluxStart(string(cfgJSON))
	if err != nil {
		t.Fatalf("openfluxStart: %v", err)
	}
	t.Logf("socks5: %s", addr1)
	openfluxWaitState(t, ofStateConnected, 15*time.Second)

	if _, err := openfluxStart(string(cfgJSON)); err == nil || !strings.Contains(err.Error(), "already running") {
		t.Fatalf("double start error = %v, want already running", err)
	}

	// SOCKS5 жив: greeting no-auth проходит
	conn, err := net.Dial("tcp", addr1)
	if err != nil {
		t.Fatalf("dial socks: %v", err)
	}
	defer conn.Close()
	if _, err := conn.Write([]byte{0x05, 0x01, 0x00}); err != nil {
		t.Fatalf("greeting write: %v", err)
	}
	resp := make([]byte, 2)
	if _, err := io.ReadFull(conn, resp); err != nil {
		t.Fatalf("greeting read: %v", err)
	}
	if resp[0] != 0x05 || resp[1] != 0x00 {
		t.Fatalf("greeting rejected: %v", resp)
	}

	openfluxStop()
	openfluxStop() // повторный — no-op
	if st := openfluxAdapterState(); st != ofStateStopped {
		t.Fatalf("state after stop = %q, want stopped", st)
	}

	addr2, err := openfluxStart(string(cfgJSON))
	if err != nil {
		t.Fatalf("openfluxStart after stop: %v", err)
	}
	t.Logf("socks5 after restart: %s", addr2)
	openfluxWaitState(t, ofStateConnected, 15*time.Second)
	openfluxStop()
}

// TestOpenFluxStopDuringConnect: стоп ВРЕМЯ фонового хендшейка —
// недостижимый direct (Start зависает в ожидании), стоп до ошибки,
// состояние stopped, никаких паник/«already running», рестарт работает.
func TestOpenFluxStopDuringConnect(t *testing.T) {
	cfgJSON, err := json.Marshal(OpenFluxConfig{URL: openfluxTestDirectLink(t, "127.0.0.1:1")})
	if err != nil {
		t.Fatalf("marshal config: %v", err)
	}
	if _, err := openfluxStart(string(cfgJSON)); err != nil {
		t.Fatalf("openfluxStart: %v", err)
	}
	// хендшейк висит (никто не слушает 127.0.0.1:1)
	if st := openfluxAdapterState(); st != ofStateConnecting && st != ofStateStarting {
		t.Fatalf("state during connect = %q, want connecting", st)
	}
	openfluxStop()
	if st := openfluxAdapterState(); st != ofStateStopped {
		t.Fatalf("state after stop-during-connect = %q, want stopped", st)
	}
	openfluxStop()                     // повторный — no-op
	time.Sleep(100 * time.Millisecond) // фоновая гороутина доходит до выхода
	if st := openfluxAdapterState(); st != ofStateStopped {
		t.Fatalf("state after background goroutine exit = %q, want stopped", st)
	}

	// рестарт после стопа во время коннекта
	dial, stopExit := openfluxTestExit(t, openfluxTestSecret)
	defer stopExit()
	cfgJSON, err = json.Marshal(OpenFluxConfig{URL: openfluxTestDirectLink(t, dial)})
	if err != nil {
		t.Fatalf("marshal config: %v", err)
	}
	if _, err := openfluxStart(string(cfgJSON)); err != nil {
		t.Fatalf("openfluxStart after stop-during-connect: %v", err)
	}
	openfluxWaitState(t, ofStateConnected, 15*time.Second)
	openfluxStop()
}

// TestOpenFluxStateTransitions: connected по IsConnected (время хендшейка
// фиксируется), degraded при смерти exit-сессии, stopped после стопа;
// per-carrier up/ok в статусе; переходы в журнале.
func TestOpenFluxStateTransitions(t *testing.T) {
	dial, stopExit := openfluxTestExit(t, openfluxTestSecret)
	defer stopExit()

	cfgJSON, err := json.Marshal(OpenFluxConfig{URL: openfluxTestDirectLink(t, dial)})
	if err != nil {
		t.Fatalf("marshal config: %v", err)
	}
	if _, err := openfluxStart(string(cfgJSON)); err != nil {
		t.Fatalf("openfluxStart: %v", err)
	}
	defer openfluxStop()
	openfluxWaitState(t, ofStateConnected, 15*time.Second)

	var st struct {
		Schema    int    `json:"schema"`
		State     string `json:"state"`
		Handshake struct {
			OK bool  `json:"ok"`
			MS int64 `json:"ms"`
		} `json:"handshake"`
		Session struct {
			Connected       bool     `json:"connected"`
			Mode            string   `json:"mode"`
			ActiveTransport string   `json:"activeTransport"`
			LiveTransports  []string `json:"liveTransports"`
		} `json:"session"`
		Carriers []struct {
			Type      string `json:"type"`
			Name      string `json:"name"`
			Priority  int    `json:"priority"`
			State     string `json:"state"`
			DocStatus string `json:"docStatus"`
		} `json:"carriers"`
		DocumentStatus struct {
			State string `json:"state"`
		} `json:"documentStatus"`
	}
	if err := json.Unmarshal(openfluxStatusJSON(), &st); err != nil {
		t.Fatalf("status json: %v", err)
	}
	if st.Schema != 1 || st.State != ofStateConnected {
		t.Errorf("schema/state = %d/%q", st.Schema, st.State)
	}
	if !st.Handshake.OK || st.Handshake.MS < 0 {
		t.Errorf("handshake = %+v", st.Handshake)
	}
	if !st.Session.Connected || st.Session.ActiveTransport == "" {
		t.Errorf("session = %+v", st.Session)
	}
	if len(st.Carriers) != 1 || st.Carriers[0].Type != "direct" ||
		st.Carriers[0].State != ofCarrierUp || st.Carriers[0].DocStatus != ofDocOK {
		t.Errorf("carriers = %+v", st.Carriers)
	}
	if st.DocumentStatus.State != ofDocOK {
		t.Errorf("documentStatus = %+v", st.DocumentStatus)
	}

	// журнал: есть переходы состояния
	var lg struct {
		Entries []openfluxLogEntry `json:"entries"`
		Next    int64              `json:"next"`
	}
	if err := json.Unmarshal(openfluxLogJSON(0), &lg); err != nil {
		t.Fatalf("log json: %v", err)
	}
	if lg.Next == 0 || len(lg.Entries) == 0 {
		t.Fatalf("log empty: %+v", lg)
	}
	sawState := false
	for _, e := range lg.Entries {
		if e.Event == "state" && strings.Contains(e.Message, ofStateConnected) {
			sawState = true
		}
	}
	if !sawState {
		t.Errorf("no connected transition in log: %+v", lg.Entries)
	}

	// смерть exit-сессии → degraded (детект тишины до linkTimeout ~30 с,
	// поэтому бюджет с запасом)
	stopExit()
	openfluxWaitState(t, ofStateDegraded, 45*time.Second)
	openfluxStop()
}

// TestOpenFluxRedaction: sanitize вымарывает secret и openflux://-ссылки,
// режет длину; статус и журнал реального адаптера их не содержат.
func TestOpenFluxRedaction(t *testing.T) {
	const secret = "super-secret-value-123"
	// sanitize: таблица
	for _, tt := range []struct{ text, want string }{
		{"ok", "ok"},
		{"has " + secret + " inside", "has «secret» inside"},
		{"link openflux://v1/ABCDEF here", "link openflux://… here"},
	} {
		if got := openfluxSanitize(tt.text, secret); got != tt.want {
			t.Errorf("sanitize(%q) = %q, want %q", tt.text, got, tt.want)
		}
	}
	// длина
	long := strings.Repeat("x", 1000)
	if got := openfluxSanitize(long, ""); len([]rune(got)) != openfluxMaxErrLen+1 {
		t.Errorf("sanitize length = %d, want %d", len([]rune(got)), openfluxMaxErrLen+1)
	}

	// адаптер со своим secret: статус/лог не содержат secret и ссылки
	link, err := share.Encode(share.Config{
		Negotiate:  true,
		Secret:     secret,
		Transports: []share.Transport{{Type: "direct", Dial: "127.0.0.1:1"}},
	})
	if err != nil {
		t.Fatalf("share.Encode: %v", err)
	}
	cfgJSON, err := json.Marshal(OpenFluxConfig{URL: link})
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if _, err := openfluxStart(string(cfgJSON)); err != nil {
		t.Fatalf("openfluxStart: %v", err)
	}
	defer openfluxStop()
	time.Sleep(300 * time.Millisecond) // фоновый старт успевает наошибить

	status := string(openfluxStatusJSON())
	logJSON := string(openfluxLogJSON(0))
	for _, blob := range []string{status, logJSON} {
		if strings.Contains(blob, secret) {
			t.Error("secret leaked into adapter output")
		}
		if strings.Contains(blob, "openflux://v1/") {
			t.Error("link leaked into adapter output")
		}
	}
}

// TestOpenFluxExitIPSocksClient: SOCKS+HTTP-клиент exit-IP против стаба.
func TestOpenFluxExitIPSocksClient(t *testing.T) {
	// фейковый SOCKS5: greeting no-auth, CONNECT (домен), HTTP-ответ
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer ln.Close()
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				_ = c.SetDeadline(time.Now().Add(5 * time.Second))
				head := make([]byte, 3) // VER NMETHODS METHOD
				if _, err := io.ReadFull(c, head); err != nil {
					return
				}
				if _, err := c.Write([]byte{0x05, 0x00}); err != nil {
					return
				}
				hdr := make([]byte, 4) // VER CMD RSV ATYP
				if _, err := io.ReadFull(c, hdr); err != nil || hdr[1] != 0x01 {
					return
				}
				switch hdr[3] {
				case 0x01:
					if _, err := io.ReadFull(c, make([]byte, 6)); err != nil {
						return
					}
				case 0x03:
					lb := make([]byte, 1)
					if _, err := io.ReadFull(c, lb); err != nil {
						return
					}
					rest := make([]byte, int(lb[0])+2)
					if _, err := io.ReadFull(c, rest); err != nil {
						return
					}
				default:
					return
				}
				if _, err := c.Write(socksReply(0x00)); err != nil {
					return
				}
				// HTTP-запрос читаем до \r\n\r\n и отвечаем голым IP
				buf := make([]byte, 4096)
				n, err := c.Read(buf)
				if err != nil || n == 0 {
					return
				}
				_, _ = c.Write([]byte("HTTP/1.1 200 OK\r\nContent-Type: text/plain\r\nConnection: close\r\n\r\n203.0.113.7\n"))
			}(c)
		}
	}()

	ip, err := openfluxSocksGetIP(ln.Addr().String(), "example.com:80", 5*time.Second)
	if err != nil {
		t.Fatalf("openfluxSocksGetIP: %v", err)
	}
	if ip != "203.0.113.7" {
		t.Fatalf("ip = %q, want 203.0.113.7", ip)
	}

	// битый greeting → ошибка
	ln2, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen2: %v", err)
	}
	defer ln2.Close()
	go func() {
		c, err := ln2.Accept()
		if err != nil {
			return
		}
		_, _ = c.Write([]byte{0x05, 0xff}) // no acceptable methods
		c.Close()
	}()
	if _, err := openfluxSocksGetIP(ln2.Addr().String(), "example.com:80", 5*time.Second); err == nil {
		t.Fatal("bad greeting accepted")
	}
}

// TestOpenFluxClassifyError: классификация текстов ошибок носителей.
func TestOpenFluxClassifyError(t *testing.T) {
	for _, tt := range []struct {
		text      string
		errType   string
		docStatus string
	}{
		{"yandex volga: captcha required", "captcha", ofDocCaptcha},
		{"auth: login required", "login", ofDocLogin},
		{"action_url missing (keys: [a b])", "parse", ofDocUnknown},
		{"striped: no lane started: client mode: --url must contain base64 room list", "config", ofDocUnknown},
		{"avito: 403 room is not found in MongoDB", "forbidden", ofDocUnavailable},
		{"cups: GET room status 403", "forbidden", ofDocUnavailable},
		{"cups: no rooms joined: all rooms are gone", "error", ofDocUnknown},
		{"dial tcp: connection refused", "network", ofDocUnavailable},
		{"i/o timeout", "network", ofDocUnavailable},
		{"something odd", "error", ofDocUnknown},
	} {
		errType, doc := openfluxClassifyError(tt.text)
		if errType != tt.errType || doc != tt.docStatus {
			t.Errorf("classify(%q) = (%q, %q), want (%q, %q)", tt.text, errType, doc, tt.errType, tt.docStatus)
		}
	}
}

// TestPingOneOpenFluxWrapperErrors: обёртка {"openflux":{...}} с битой
// ссылкой — ошибка пинга с префиксом openflux; с двумя секциями — ошибка
// обёртки (не пинг).
func TestPingOneOpenFluxWrapperErrors(t *testing.T) {
	_, err := pingOne(`{"openflux":{"url":"openflux://v1/bad"},"remarks":"x"}`, "http://127.0.0.1:1/")
	if err == nil || !strings.HasPrefix(err.Error(), "openflux ping:") {
		t.Fatalf("pingOne openflux error = %v, want openflux ping prefix", err)
	}
	_, err = pingOne(`{"openflux":{"url":"openflux://v1/bad"},"naive":{"server":"x","port":443,"username":"u","password":"p"}}`, "http://127.0.0.1:1/")
	if err == nil {
		t.Fatal("two-section wrapper accepted")
	}
}

// TestOpenFluxAutoAdapter: тип openflux допустим в auto-туннеле (битая
// ссылка даёт ошибку старта адаптера), дубликат и неизвестный тип
// отвергаются валидацией до старта.
func TestOpenFluxAutoAdapter(t *testing.T) {
	var cfg map[string]any
	if err := json.Unmarshal([]byte(`{"log":{"loglevel":"error"}}`), &cfg); err != nil {
		t.Fatalf("xray cfg: %v", err)
	}
	xray, _ := json.Marshal(cfg)

	// битая ссылка: адаптер стартует первым и падает на разборе — без
	// сетевых таймаутов
	payload := fmt.Sprintf(`{"autoTunnel":true,"adapters":[{"type":"openflux","config":{"url":"openflux://v1/bad"}}],"xray":%s}`, xray)
	_, err := assembleAutoConfig(payload)
	if err == nil || !strings.Contains(err.Error(), "openflux adapter") {
		t.Fatalf("assembleAutoConfig openflux error = %v, want openflux adapter failure", err)
	}

	dup := fmt.Sprintf(`{"autoTunnel":true,"adapters":[{"type":"openflux","config":{"url":"x"}},{"type":"openflux","config":{"url":"y"}}],"xray":%s}`, xray)
	if _, err := assembleAutoConfig(dup); err == nil || !strings.Contains(err.Error(), "duplicate") {
		t.Fatalf("duplicate openflux accepted: %v", err)
	}
	unknown := fmt.Sprintf(`{"autoTunnel":true,"adapters":[{"type":"warp","config":{}}],"xray":%s}`, xray)
	if _, err := assembleAutoConfig(unknown); err == nil || !strings.Contains(err.Error(), "unknown adapter type") {
		t.Fatalf("unknown adapter type accepted: %v", err)
	}
}

// TestOpenFluxUDPDatagramHelpers переносит проверку wire-хелперов из зоны
// openflux: заголовок+payload собирается/разбирается симметрично.
// TestSocks5ServerServeAfterStop: serve, получивший управление уже ПОСЛЕ
// stop (гороутина задержалась — например, CPU-тяжёлым хендшейком), не
// должен падать: раньше он читал s.listener, обнулённый stop'ом, и
// валил процесс nil-диалом.
func TestSocks5ServerServeAfterStop(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	srv := &socks5Server{
		backend:     nil,
		listener:    ln,
		conns:       make(map[net.Conn]struct{}),
		udpAssocs:   make(map[*socks5UDPAssoc]struct{}),
		stopSignal:  make(chan struct{}),
		dialTimeout: time.Second,
	}
	srv.stop()

	done := make(chan struct{})
	go func() {
		defer close(done)
		srv.serve(ln) // раньше: nil-panic; теперь: выход по stopSignal
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("serve did not return after stop")
	}
	// stop идемпотентен
	srv.stop()
}

func TestOpenFluxUDPDatagramHelpers(t *testing.T) {
	payload := []byte{0xde, 0xad, 0xbe, 0xef}
	for _, host := range []string{"77.88.8.8", "2001:db8::1", "dns.example.com"} {
		datagram := append(socksUDPHeader(host, 53), payload...)
		h, p, got, ok := parseSocksUDPDatagram(datagram)
		if !ok {
			t.Fatalf("parse %s: not ok", host)
		}
		if h != host || p != 53 {
			t.Errorf("parse %s: dest = %s:%d", host, h, p)
		}
		if len(got) != len(payload) || string(got) != string(payload) {
			t.Errorf("parse %s: payload = %x", host, got)
		}
	}
}

// TestApplyCoreMemLimits: лимиты памяти (GC 50% / soft limit 40 МБ)
// применяются общим хелпером — его вызывает каждый start*Tunnel-путь,
// включая openflux (его build/хендшейк идут до startXrayInternal).
func TestApplyCoreMemLimits(t *testing.T) {
	prevGC := debug.SetGCPercent(200)
	defer debug.SetGCPercent(prevGC)
	prevLimit := debug.SetMemoryLimit(1 << 30)
	defer debug.SetMemoryLimit(prevLimit)

	applyCoreMemLimits()
	if got := debug.SetGCPercent(100); got != 50 {
		t.Errorf("gc percent after apply = %d, want 50", got)
	}
	if got := debug.SetMemoryLimit(1 << 30); got != 40<<20 {
		t.Errorf("memory limit after apply = %d, want %d", got, 40<<20)
	}
}

// TestOpenFluxOnFailGuardGeneration: фоновый fail вызывает onFail (stopXray)
// только для АКТУАЛЬНОГО поколения адаптера — старое не гасит новый туннель.
func TestOpenFluxOnFailGuardGeneration(t *testing.T) {
	dial, stopExit := openfluxTestExit(t, openfluxTestSecret)
	defer stopExit()
	cfgJSON, err := json.Marshal(OpenFluxConfig{URL: openfluxTestDirectLink(t, dial)})
	if err != nil {
		t.Fatalf("marshal config: %v", err)
	}
	killed := 0
	if _, err := openfluxStartEx(string(cfgJSON), func() { killed++ }, nil); err != nil {
		t.Fatalf("openfluxStartEx: %v", err)
	}
	defer openfluxStop()
	openfluxWaitState(t, ofStateConnected, 15*time.Second)

	openfluxMu.Lock()
	cur := openfluxA
	openfluxMu.Unlock()
	if cur == nil {
		t.Fatal("no current adapter")
	}
	// актуальное поколение: onFail вызывается
	if !cur.onFailGuarded() {
		t.Fatal("onFailGuarded = false for current adapter")
	}
	if killed != 1 {
		t.Fatalf("onFail calls = %d, want 1", killed)
	}

	// старое поколение (глобальную точку занял новый адаптер): onFail
	// НЕ вызывается — новый туннель жив
	old := &openfluxAdapter{onFail: func() { killed++ }}
	if old.onFailGuarded() {
		t.Fatal("onFailGuarded = true for stale generation")
	}
	if killed != 1 {
		t.Fatalf("onFail ran for stale generation (calls = %d)", killed)
	}
	// текущий адаптер жив после «чужого» fail
	if st := openfluxAdapterState(); st != ofStateConnected {
		t.Fatalf("current adapter state = %q after stale fail, want connected", st)
	}
}

// TestOpenFluxLogCursor: next — курсор последней ОТДАННОЙ записи (дочитывание
// без пропусков при >200 накопленных), dropped при since старше буфера.
func TestOpenFluxLogCursor(t *testing.T) {
	dial, stopExit := openfluxTestExit(t, openfluxTestSecret)
	defer stopExit()
	cfgJSON, err := json.Marshal(OpenFluxConfig{URL: openfluxTestDirectLink(t, dial)})
	if err != nil {
		t.Fatalf("marshal config: %v", err)
	}
	if _, err := openfluxStart(string(cfgJSON)); err != nil {
		t.Fatalf("openfluxStart: %v", err)
	}
	defer openfluxStop()
	openfluxWaitState(t, ofStateConnected, 15*time.Second)

	openfluxMu.Lock()
	a := openfluxA
	openfluxMu.Unlock()
	if a == nil {
		t.Fatal("no adapter")
	}

	type logResp struct {
		Entries []openfluxLogEntry `json:"entries"`
		Next    int64              `json:"next"`
		Dropped uint64             `json:"dropped"`
	}

	// >200 записей: первая выдача — ровно лимит, next = курсор последней
	// ОТДАННОЙ (не последней в буфере)
	base := a.logCursor
	for i := 0; i < 250; i++ {
		a.logf("test", "", "entry %d", i)
	}
	var r1 logResp
	if err := json.Unmarshal(openfluxLogJSON(base), &r1); err != nil {
		t.Fatalf("log json: %v", err)
	}
	if len(r1.Entries) != openfluxLogLimit {
		t.Fatalf("entries = %d, want %d", len(r1.Entries), openfluxLogLimit)
	}
	if r1.Next != r1.Entries[len(r1.Entries)-1].Cursor {
		t.Fatalf("next = %d, want cursor of last returned entry %d",
			r1.Next, r1.Entries[len(r1.Entries)-1].Cursor)
	}

	// дочитывание хвоста: всё до конца, без пропусков
	var r2 logResp
	if err := json.Unmarshal(openfluxLogJSON(r1.Next), &r2); err != nil {
		t.Fatalf("log tail json: %v", err)
	}
	if len(r2.Entries) != 50 {
		t.Fatalf("tail entries = %d, want 50", len(r2.Entries))
	}
	if r2.Next != a.logCursor {
		t.Fatalf("tail next = %d, want %d", r2.Next, a.logCursor)
	}
	if r1.Dropped != 0 || r2.Dropped != 0 {
		t.Fatalf("dropped = %d/%d, want 0/0", r1.Dropped, r2.Dropped)
	}

	// актуальный next — пустая выдача, next не двигается
	var r3 logResp
	if err := json.Unmarshal(openfluxLogJSON(r2.Next), &r3); err != nil {
		t.Fatalf("log empty json: %v", err)
	}
	if len(r3.Entries) != 0 || r3.Next != r2.Next {
		t.Fatalf("empty poll: entries=%d next=%d, want 0/%d", len(r3.Entries), r3.Next, r2.Next)
	}

	// переполняем буфер: since=0 старше самой старой записи → dropped > 0
	for i := 0; i < openfluxLogCap+50; i++ {
		a.logf("test", "", "flood %d", i)
	}
	var r4 logResp
	if err := json.Unmarshal(openfluxLogJSON(0), &r4); err != nil {
		t.Fatalf("log flood json: %v", err)
	}
	if r4.Dropped == 0 {
		t.Fatal("dropped = 0, want > 0 for since older than buffer head")
	}
	if len(r4.Entries) != openfluxLogLimit {
		t.Fatalf("flood entries = %d, want %d", len(r4.Entries), openfluxLogLimit)
	}
}

// socks5StubBackend — backend, всегда отказывающий диалом.
type socks5StubBackend struct{}

func (socks5StubBackend) DialContext(ctx context.Context, host string, port int) (net.Conn, error) {
	return nil, errors.New("no backend")
}

func (socks5StubBackend) DialUDP(ctx context.Context, host string, port int) (net.Conn, error) {
	return nil, errors.New("no backend")
}

// TestSocks5StopInterruptsPendingGreeting: клиентский conn регистрируется
// сразу после Accept — stop() прерывает соединение, зависшее в greeting
// (до диала), а не только установленные.
func TestSocks5StopInterruptsPendingGreeting(t *testing.T) {
	srv, err := startSocks5Server(socks5StubBackend{}, time.Second)
	if err != nil {
		t.Fatalf("startSocks5Server: %v", err)
	}
	conn, err := net.Dial("tcp", srv.addr())
	if err != nil {
		t.Fatalf("dial socks: %v", err)
	}
	defer conn.Close()
	time.Sleep(50 * time.Millisecond) // accept+успевает зарегистрироваться

	srv.stop()

	_ = conn.SetReadDeadline(time.Now().Add(200 * time.Millisecond))
	start := time.Now()
	buf := make([]byte, 1)
	_, err = conn.Read(buf)
	if err == nil {
		t.Fatal("read after stop succeeded")
	}
	if errors.Is(err, os.ErrDeadlineExceeded) || time.Since(start) > 150*time.Millisecond {
		t.Fatalf("pending greeting not interrupted by stop: %v after %v", err, time.Since(start))
	}
}

// TestOpenFluxOnConnectedOrder: onConnected (отложенный старт Xray) зовётся
// единожды и ТОЛЬКО после connected; после stop не зовётся.
func TestOpenFluxOnConnectedOrder(t *testing.T) {
	dial, stopExit := openfluxTestExit(t, openfluxTestSecret)
	defer stopExit()
	cfgJSON, err := json.Marshal(OpenFluxConfig{URL: openfluxTestDirectLink(t, dial)})
	if err != nil {
		t.Fatalf("marshal config: %v", err)
	}

	fired := make(chan string, 2)
	addr, err := openfluxStartEx(string(cfgJSON), nil, func(a *openfluxAdapter, socksAddr string) {
		if st := openfluxAdapterState(); st != ofStateConnected {
			t.Errorf("onConnected at state %q, want connected", st)
		}
		fired <- socksAddr
	})
	if err != nil {
		t.Fatalf("openfluxStartEx: %v", err)
	}
	defer openfluxStop()
	openfluxWaitState(t, ofStateConnected, 15*time.Second)

	select {
	case sa := <-fired:
		if sa != addr {
			t.Errorf("onConnected socksAddr = %q, want %q", sa, addr)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("onConnected not fired after connected")
	}
	select {
	case <-fired:
		t.Fatal("onConnected fired twice")
	case <-time.After(400 * time.Millisecond):
	}
	openfluxStop()
}

// TestOpenFluxDeferredXrayStart — шов openfluxXrayStartFn: Xray стартует
// только после connected (конфиг указывает на SOCKS адаптера); ошибка
// старта Xray → состояние failed + cleanup адаптера.
func TestOpenFluxDeferredXrayStart(t *testing.T) {
	prev := openfluxXrayStartFn
	defer func() { openfluxXrayStartFn = prev }()

	var mu sync.Mutex
	var configs, states []string
	openfluxXrayStartFn = func(cfg string) error {
		st := openfluxAdapterState()
		mu.Lock()
		configs = append(configs, cfg)
		states = append(states, st)
		mu.Unlock()
		return nil
	}

	dial, stopExit := openfluxTestExit(t, openfluxTestSecret)
	defer stopExit()
	cfgJSON, err := json.Marshal(OpenFluxConfig{URL: openfluxTestDirectLink(t, dial)})
	if err != nil {
		t.Fatalf("marshal config: %v", err)
	}
	addr, err := openfluxStartEx(string(cfgJSON), nil, openfluxStartXrayWhenConnected)
	if err != nil {
		t.Fatalf("openfluxStartEx: %v", err)
	}

	// Xray стартует после connected и ровно один раз
	deadline := time.Now().Add(15 * time.Second)
	for {
		mu.Lock()
		n := len(configs)
		st := states
		cfgs := configs
		mu.Unlock()
		if n == 1 {
			if st[0] != ofStateConnected {
				t.Fatalf("xray started at state %q, want connected", st[0])
			}
			host, portStr, err := net.SplitHostPort(addr)
			if err != nil {
				t.Fatalf("split addr: %v", err)
			}
			if !strings.Contains(cfgs[0], host) || !strings.Contains(cfgs[0], portStr) {
				t.Errorf("xray config does not point at adapter socks %s", addr)
			}
			break
		}
		if n > 1 {
			t.Fatalf("xray started %d times", n)
		}
		if time.Now().After(deadline) {
			t.Fatal("xray not started after connected")
		}
		time.Sleep(20 * time.Millisecond)
	}
	openfluxStop()

	// ошибка старта Xray → failed, повторного вызова нет
	openfluxXrayStartFn = func(cfg string) error { return errors.New("boom") }
	if _, err := openfluxStartEx(string(cfgJSON), nil, openfluxStartXrayWhenConnected); err != nil {
		t.Fatalf("openfluxStartEx (xray error case): %v", err)
	}
	deadline = time.Now().Add(15 * time.Second)
	for openfluxAdapterState() != ofStateFailed {
		if time.Now().After(deadline) {
			t.Fatalf("state = %q, want failed after xray start error", openfluxAdapterState())
		}
		time.Sleep(20 * time.Millisecond)
	}
	var st struct {
		Error string `json:"error"`
	}
	if err := json.Unmarshal(openfluxStatusJSON(), &st); err != nil {
		t.Fatalf("status json: %v", err)
	}
	if !strings.Contains(st.Error, "xray") {
		t.Errorf("status error = %q, want xray failure", st.Error)
	}
	openfluxStop()
}

func TestOpenFluxRecoveryDistinguishesParkedAndFailed(t *testing.T) {
	if err := startXrayInternal(xrayLoopbackTestConfig(t)); err != nil {
		t.Fatal(err)
	}
	defer stopXrayInstanceOnly()
	openfluxMu.Lock()
	previous := openfluxA
	a := &openfluxAdapter{state: ofStateConnecting, sharedXray: true}
	openfluxA = a
	openfluxMu.Unlock()
	defer func() {
		openfluxMu.Lock()
		openfluxA = previous
		openfluxMu.Unlock()
	}()
	for _, tt := range []struct {
		state string
		auth  bool
		want  int
	}{
		{ofStateConnecting, false, 0},
		{ofStateDegraded, false, 0},
		{ofStateDegraded, true, 1},
		{ofStateParked, true, 1},
		{ofStateFailed, false, -1},
	} {
		a.mu.Lock()
		a.state = tt.state
		a.captcha = nil
		if tt.auth {
			a.captcha = &openfluxCaptchaStatus{Scope: "local"}
		}
		a.mu.Unlock()
		if got := int(openfluxRecoveryState()); got != tt.want {
			t.Errorf("recovery state for %q = %d, want %d", tt.state, got, tt.want)
		}
	}
	if a.restartAdapterEx("test restart") {
		t.Fatal("an Auto adapter restarted independently of the shared Xray")
	}
}

func TestOpenFluxExternalStopInvalidatesAdapterRestart(t *testing.T) {
	previousStop := openfluxXrayStopInstanceFn
	defer func() { openfluxXrayStopInstanceFn = previousStop }()
	openfluxXrayStopInstanceFn = func() { t.Error("the obsolete adapter stopped Xray") }

	a := &openfluxAdapter{state: ofStateParked, cfgJSON: "{}", stopCh: make(chan struct{})}
	openfluxMu.Lock()
	previous := openfluxA
	openfluxA = a
	openfluxMu.Unlock()
	defer func() {
		openfluxMu.Lock()
		openfluxA = previous
		openfluxMu.Unlock()
	}()
	openfluxStop()
	if a.restartAdapterEx("queued restart") || openfluxCurrentAdapter() != nil {
		t.Fatal("the obsolete adapter restarted after stop")
	}
}

// TestOpenFluxOnConnectedNotFiredAfterStop: стоп во время connect-фазы —
// отложенный старт Xray не срабатывает, гороутины поколения завершаются.
func TestOpenFluxOnConnectedNotFiredAfterStop(t *testing.T) {
	cfgJSON, err := json.Marshal(OpenFluxConfig{URL: openfluxTestDirectLink(t, "127.0.0.1:1")})
	if err != nil {
		t.Fatalf("marshal config: %v", err)
	}
	fired := make(chan string, 1)
	if _, err := openfluxStartEx(string(cfgJSON), nil, func(a *openfluxAdapter, socksAddr string) {
		fired <- socksAddr
	}); err != nil {
		t.Fatalf("openfluxStartEx: %v", err)
	}
	openfluxStop()
	time.Sleep(200 * time.Millisecond) // фоновые гороутины доходит до выхода
	select {
	case <-fired:
		t.Fatal("onConnected fired after stop-during-connect")
	default:
	}
	if st := openfluxAdapterState(); st != ofStateStopped {
		t.Fatalf("state = %q, want stopped", st)
	}
}

// stubCarrierTransport — raw-транспорт для тестов гейта обёртки.
type stubCarrierTransport struct {
	mu      sync.Mutex
	starts  int
	stops   int
	err     error
	up      bool          // IsConnected(): контроль live в тестах экономики
	blockCh chan struct{} // если задан: Start висит до закрытия (Stop)
	recvFn  func([]byte)  // последняя Receive-подписка (тест свайпа raw)
}

func newStubCarrier(err error) *stubCarrierTransport {
	return &stubCarrierTransport{err: err}
}

func (s *stubCarrierTransport) setConnected(v bool) {
	s.mu.Lock()
	s.up = v
	s.mu.Unlock()
}

func (s *stubCarrierTransport) Start() error {
	s.mu.Lock()
	block := s.blockCh
	s.starts++
	s.mu.Unlock()
	if block != nil {
		<-block
		return s.err
	}
	return s.err
}

func (s *stubCarrierTransport) Stop() error {
	s.mu.Lock()
	s.stops++
	block := s.blockCh
	s.mu.Unlock()
	if block != nil {
		close(block)
		s.blockCh = nil
	}
	return nil
}

func (s *stubCarrierTransport) Send([]byte) error { return nil }
func (s *stubCarrierTransport) Receive(fn func([]byte)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.recvFn = fn
}

// deliver подставляет записи приёмному пути: так тест эмулирует кадры,
// прилетевшие на raw (nil-колбэк терял бы их молча — см. TestOpenFluxReceiveSurvivesRecreate).
func (s *stubCarrierTransport) deliver(pkt []byte) {
	s.mu.Lock()
	fn := s.recvFn
	s.mu.Unlock()
	if fn != nil {
		fn(pkt)
	}
}
func (s *stubCarrierTransport) IsConnected() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.up
}
func (s *stubCarrierTransport) Stats() transport.TransportStats { return transport.TransportStats{} }

func (s *stubCarrierTransport) counters() (int, int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.starts, s.stops
}

// TestOpenFluxReceiveSurvivesRecreate: receive-колбэк конвейера сессии
// переживает свайп raw (needsSwap → recreate) в обе стороны —
// подписка ДО recreate попадает на свежий raw, подписка ПОСЛЕ остаётся
// на нём же; входящие кадры нового raw доходят до подписчика (v0.18.0
// вешает receive-цепочку ДО старта — колбэк на старом raw терял всё).
func TestOpenFluxReceiveSurvivesRecreate(t *testing.T) {
	old := newStubCarrier(nil)
	w := &openfluxCarrierWrap{Transport: old, name: "vyandex", typ: "vyandex"}

	// 1) подписка ДО recreate — попадает на старый raw
	var got [][]byte
	w.Receive(func(p []byte) { got = append(got, append([]byte(nil), p...)) })
	old.mu.Lock()
	signed := old.recvFn != nil
	old.mu.Unlock()
	if !signed {
		t.Fatal("Receive not wired to the old raw")
	}

	// 2) recreate (needsSwap-путь): фабрика отдаёт свежий raw,
	// recreate должен переподписать его
	fresh := newStubCarrier(nil)
	prevFactory := openfluxRegistryNewFn
	defer func() { openfluxRegistryNewFn = prevFactory }()
	openfluxRegistryNewFn = func(typ, url string, params map[string]any, opts registry.Options) (transport.Transport, error) {
		return fresh, nil
	}
	w.mu.Lock()
	w.needsSwap = true
	w.mu.Unlock()
	if err := w.recreate(); err != nil {
		t.Fatalf("recreate: %v", err)
	}
	if w.raw() != (transport.Transport)(fresh) {
		t.Fatal("recreate kept the old raw")
	}
	fresh.mu.Lock()
	signed = fresh.recvFn != nil
	fresh.mu.Unlock()
	if !signed {
		t.Fatal("fresh raw left without the receive callback (the LazyFallback bug)")
	}
	// входящие на новом raw доходят до подписчика
	fresh.deliver([]byte{1, 2, 3})
	if len(got) != 1 || got[0][0] != 1 {
		t.Fatalf("frames after recreate: %v, want [{1 2 3}]", got)
	}

	// 3) подписка ПОСЛЕ recreate — остаётся на новом raw
	var late [][]byte
	w.Receive(func(p []byte) { late = append(late, append([]byte(nil), p...)) })
	fresh.deliver([]byte{9})
	if len(late) != 1 || late[0][0] != 9 {
		t.Fatalf("late subscriber frames: %v, want [{9}]", late)
	}
}

// TestOpenFluxCarrierPark: captcha-ошибка паркует носитель — немедленный
// повторный Start не доходит до внутреннего транспорта; после истечения
// parkUntil попытка разрешается.
func TestOpenFluxCarrierPark(t *testing.T) {
	stub := newStubCarrier(errors.New("auth: yandex docs: captcha required"))
	w := &openfluxCarrierWrap{Transport: stub, name: "vyandex"}

	if err := w.Start(); err == nil {
		t.Fatal("captcha error swallowed")
	}
	starts, _ := stub.counters()
	if starts != 1 {
		t.Fatalf("real starts = %d, want 1", starts)
	}
	parked, reason, retryAt, attempts := w.parkState()
	if !parked || reason == "" || retryAt.IsZero() || attempts != 1 {
		t.Fatalf("parkState = (%v, %q, %v, %d), want parked with reason", parked, reason, retryAt, attempts)
	}

	// ретраи supervise — дешёвые гейт-блоки: внутренний транспорт не зовётся
	for i := 0; i < 5; i++ {
		if err := w.Start(); err == nil {
			t.Fatal("parked carrier started")
		}
	}
	starts, _ = stub.counters()
	if starts != 1 {
		t.Fatalf("real starts after parked retries = %d, want 1", starts)
	}

	// срок парковки истёк — попытка разрешается (и паркуется снова)
	w.mu.Lock()
	w.parkUntil = time.Now().Add(-time.Second)
	w.mu.Unlock()
	if err := w.Start(); err == nil {
		t.Fatal("captcha error swallowed after unpark")
	}
	starts, _ = stub.counters()
	if starts != 2 {
		t.Fatalf("real starts after park expiry = %d, want 2", starts)
	}
	parked, _, _, _ = w.parkState()
	if !parked {
		t.Fatal("carrier not re-parked after failed retry")
	}
}

// TestOpenFluxCarrierBackoff: сетевая ошибка → немедленный повтор
// гейт-блокируется; после истечения backoff — реальная попытка; успех
// сбрасывает расписание. Плюс таблица openfluxNextBackoff.
func TestOpenFluxCarrierBackoff(t *testing.T) {
	// расписание: 5s → 10 → 20 → 40 → 80 → 160 → 300 → 300
	want := []time.Duration{
		5 * time.Second, 10 * time.Second, 20 * time.Second, 40 * time.Second,
		80 * time.Second, 160 * time.Second, 300 * time.Second, 300 * time.Second,
	}
	prev := time.Duration(0)
	for i, w := range want {
		prev = openfluxNextBackoff(prev)
		if prev != w {
			t.Errorf("backoff step %d = %v, want %v", i, prev, w)
		}
	}

	stub := newStubCarrier(errors.New("dial tcp: connection refused"))
	wrap := &openfluxCarrierWrap{Transport: stub, name: "direct"}
	if err := wrap.Start(); err == nil {
		t.Fatal("network error swallowed")
	}
	// немедленный ретрай — гейт
	for i := 0; i < 3; i++ {
		if err := wrap.Start(); err == nil {
			t.Fatal("backoff gate passed immediately")
		}
	}
	starts, _ := stub.counters()
	if starts != 1 {
		t.Fatalf("real starts during backoff = %d, want 1", starts)
	}
	_, _, retryAt, attempts := wrap.parkState()
	if retryAt.IsZero() || attempts != 1 {
		t.Fatalf("parkState retryAt=%v attempts=%d, want backoff scheduled", retryAt, attempts)
	}

	// backoff истёк — реальная попытка
	wrap.mu.Lock()
	wrap.nextAt = time.Now().Add(-time.Second)
	wrap.mu.Unlock()
	if err := wrap.Start(); err == nil {
		t.Fatal("network error swallowed after backoff")
	}
	starts, _ = stub.counters()
	if starts != 2 {
		t.Fatalf("real starts after backoff expiry = %d, want 2", starts)
	}

	// успех сбрасывает расписание
	stub.mu.Lock()
	stub.err = nil
	stub.mu.Unlock()
	wrap.mu.Lock()
	wrap.nextAt = time.Now().Add(-time.Second)
	wrap.mu.Unlock()
	if err := wrap.Start(); err != nil {
		t.Fatalf("successful start: %v", err)
	}
	if err := wrap.Start(); err != nil {
		t.Fatalf("start after success must be immediate, got: %v", err)
	}
	starts, _ = stub.counters()
	if starts != 4 {
		t.Fatalf("real starts after success reset = %d, want 4", starts)
	}
}

// TestOpenFluxCarrierAttemptTimeout: залипший Start (avito-кейс) —
// wrap.Start возвращается по таймауту БЕЗ ожидания зависшей попытки;
// повтор до завершения предыдущей невозможен; поздний результат
// игнорируется (seq-гвард); следующая попытка = пересоздание raw.
func TestOpenFluxCarrierAttemptTimeout(t *testing.T) {
	prev := openfluxAttemptTimeout
	defer func() { openfluxAttemptTimeout = prev }()
	openfluxAttemptTimeout = 150 * time.Millisecond

	stub := newStubCarrier(nil)
	stub.mu.Lock()
	stub.blockCh = make(chan struct{})
	stub.mu.Unlock()
	w := &openfluxCarrierWrap{
		Transport: stub, name: "avito", typ: "direct",
		params: map[string]any{"dial": "127.0.0.1:1"}, // raw для пересоздания
	}

	// 1. таймаут: быстрый возврат, зависшая попытка продолжает висеть
	err := make(chan error, 1)
	go func() { err <- w.Start() }()
	select {
	case e := <-err:
		if e != errOpenFluxAttemptTimeout {
			t.Fatalf("stuck start error = %v, want attempt timeout", e)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("stuck start did not time out")
	}
	starts, _ := stub.counters()
	if starts != 1 {
		t.Fatalf("real starts = %d, want 1", starts)
	}
	w.mu.Lock()
	parked, needsSwap := w.parked, w.needsSwap
	inFlight := w.attemptInFlight
	w.mu.Unlock()
	if !parked || !needsSwap {
		t.Fatalf("parked=%v needsSwap=%v, want timeout-parked with swap", parked, needsSwap)
	}
	if !inFlight {
		t.Fatal("stuck attempt must stay in flight (not finished)")
	}

	// 2. попытка до истечения парковки — гейт, raw не трогаем
	for i := 0; i < 3; i++ {
		if e := w.Start(); e == nil {
			t.Fatal("parked (timeout) carrier started")
		}
	}
	starts, _ = stub.counters()
	if starts != 1 {
		t.Fatalf("real starts during timeout-park = %d, want 1", starts)
	}

	// 3. поздний результат зависшей попытки игнорируется: она завершается,
	// состояние гейта не меняется
	stub.mu.Lock()
	if stub.blockCh != nil {
		close(stub.blockCh)
		stub.blockCh = nil
	}
	stub.mu.Unlock()
	time.Sleep(100 * time.Millisecond) // гороутина попытки доходит до defer
	w.mu.Lock()
	parked = w.parked
	w.mu.Unlock()
	if !parked {
		t.Fatal("late completion of stuck attempt changed gate state")
	}

	// 4. после истечения парковки — пересоздание: новый raw, старый
	// остановлен (best-effort), scrypt/keyStore над обёрткой — не тронуты.
	// Start нового raw может вернуть nil (direct диалит фоном) — важен сам
	// факт свайпа и сброса needsSwap.
	w.mu.Lock()
	w.parkUntil = time.Now().Add(-time.Second)
	w.mu.Unlock()
	_ = w.Start()
	if w.raw() == transport.Transport(stub) {
		t.Fatal("raw was not recreated after timeout park expiry")
	}
	deadline := time.Now().Add(2 * time.Second)
	for {
		_, stops := stub.counters()
		if stops >= 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("old raw not stopped after recreation")
		}
		time.Sleep(10 * time.Millisecond)
	}
	w.mu.Lock()
	attempts := w.attempts
	needsSwap = w.needsSwap
	w.mu.Unlock()
	if attempts != 2 {
		t.Fatalf("attempts = %d, want 2", attempts)
	}
	if needsSwap {
		t.Fatal("needsSwap not cleared by recreation")
	}
}

// TestOpenFluxExitIPFallback: перебор целей — мусор от первой, IP от
// второй; в ответе — сработавшая цель.
func TestOpenFluxExitIPFallback(t *testing.T) {
	// SOCKS-стаб, отвечающий по домену: bad.example — мусор, good.example — IP
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer ln.Close()
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				_ = c.SetDeadline(time.Now().Add(5 * time.Second))
				head := make([]byte, 3)
				if _, err := io.ReadFull(c, head); err != nil {
					return
				}
				if _, err := c.Write([]byte{0x05, 0x00}); err != nil {
					return
				}
				hdr := make([]byte, 4)
				if _, err := io.ReadFull(c, hdr); err != nil || hdr[1] != 0x01 {
					return
				}
				var host string
				switch hdr[3] {
				case 0x03:
					lb := make([]byte, 1)
					if _, err := io.ReadFull(c, lb); err != nil {
						return
					}
					b := make([]byte, int(lb[0]))
					if _, err := io.ReadFull(c, b); err != nil {
						return
					}
					host = string(b)
					pb := make([]byte, 2)
					if _, err := io.ReadFull(c, pb); err != nil {
						return
					}
				default:
					return
				}
				if _, err := c.Write(socksReply(0x00)); err != nil {
					return
				}
				buf := make([]byte, 4096)
				if _, err := c.Read(buf); err != nil {
					return
				}
				if host == "good.example" {
					_, _ = c.Write([]byte("HTTP/1.1 200 OK\r\nConnection: close\r\n\r\n198.51.100.9\n"))
				} else {
					_, _ = c.Write([]byte("HTTP/1.1 200 OK\r\nConnection: close\r\n\r\ngarbage, no ip here"))
				}
			}(c)
		}
	}()

	prev := openfluxExitIPTargets
	defer func() { openfluxExitIPTargets = prev }()
	openfluxExitIPTargets = []string{"bad.example:80", "good.example:80"}

	ip, target, err := openfluxExitIPFetch(ln.Addr().String())
	if err != nil {
		t.Fatalf("openfluxExitIPFetch: %v", err)
	}
	if ip != "198.51.100.9" {
		t.Fatalf("ip = %q, want 198.51.100.9", ip)
	}
	if target != "good.example:80" {
		t.Fatalf("target = %q, want good.example:80", target)
	}
}

// TestOpenFluxSessionParkedAndWorking: реальная Session с запаркованным
// (captcha) и рабочим (direct → loopback exit) носителем — сессия живёт,
// рабочий носитель не затронут парковкой.
func TestOpenFluxSessionParkedAndWorking(t *testing.T) {
	dial, stopExit := openfluxTestExit(t, openfluxTestSecret)
	defer stopExit()

	caps := transport.CapabilityIPv4 | transport.CapabilityTCP |
		transport.CapabilityUDP | transport.CapabilityICMPErrors
	sess, err := transport.NewSession(transport.PeerParameters{
		Capabilities: caps, MaxPacketSize: transport.MaxNegotiatedPacket,
	}, false)
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	ctx := transport.ContextPlaceholder
	secret := openfluxTestSecret

	badRaw := newStubCarrier(errors.New("auth: yandex docs: captcha required"))
	badWrap := &openfluxCarrierWrap{Transport: badRaw, name: "vyandex", typ: "stub", secret: secret}
	if err := sess.AddTransport("vyandex", badWrap, secret, ctx, 50); err != nil {
		t.Fatalf("AddTransport vyandex: %v", err)
	}

	goodRaw, err := registry.New("direct", "", map[string]any{"dial": dial}, registry.Options{
		Base: transport.DefaultConfig(), LowMemory: true, StrictDirect: true,
	})
	if err != nil {
		t.Fatalf("registry.New direct: %v", err)
	}
	goodWrap := &openfluxCarrierWrap{
		Transport: goodRaw, name: "direct", typ: "direct",
		params: map[string]any{"dial": dial}, secret: secret,
	}
	if err := sess.AddTransport("direct", goodWrap, secret, ctx, 100); err != nil {
		t.Fatalf("AddTransport direct: %v", err)
	}

	if err := sess.Start(); err != nil {
		t.Fatalf("session start (parked + working): %v", err)
	}
	defer sess.Stop()

	if !sess.IsConnected() {
		t.Fatal("session not connected with working carrier")
	}
	live := sess.LiveTransports()
	if len(live) == 0 || live[0] != "direct" {
		t.Fatalf("live transports = %v, want direct", live)
	}
	parked, _, _, _ := badWrap.parkState()
	if !parked {
		t.Fatal("captcha carrier not parked")
	}
	parked, _, _, _ = goodWrap.parkState()
	if parked {
		t.Fatal("working carrier parked")
	}
	if goodWrap.raw() != goodRaw {
		t.Fatal("working carrier raw was touched")
	}
}

// TestOpenFluxStartFailureMode: классификация провала старта — parked
// только при ЧИСТОЙ капче у всех (captcha/login/нетронутый резерв);
// любой иной сбой носителя (сеть/handshake/live-но-несогласован) — failed
// со сводкой причин.
func TestOpenFluxStartFailureMode(t *testing.T) {
	mk := func(carriers map[string]*openfluxCarrierStatus, order []string) *openfluxAdapter {
		return &openfluxAdapter{carriers: carriers, carrierOrder: order}
	}
	// чистая капча (ленивые резервы не пробованы) — parked
	pure := mk(map[string]*openfluxCarrierStatus{
		"vyandex": {State: ofCarrierParked, ErrorType: "captcha"},
		"boards":  {State: ofCarrierParked, ErrorType: "login"},
		"avito":   {State: ofCarrierReserve},
	}, []string{"vyandex", "boards", "avito"})
	parked, summary := pure.startFailureModeLocked()
	if !parked {
		t.Fatalf("pure captcha must park, summary: %s", summary)
	}

	// инцидент: direct по сети/handshake + vyandex капча — failed
	mixed := mk(map[string]*openfluxCarrierStatus{
		"direct":  {State: ofCarrierFailed, ErrorType: "network"},
		"vyandex": {State: ofCarrierParked, ErrorType: "captcha"},
	}, []string{"direct", "vyandex"})
	parked, summary = mixed.startFailureModeLocked()
	if parked {
		t.Fatal("network failure + captcha must FAIL (not park: no black hole)")
	}
	if !strings.Contains(summary, "direct: network") || !strings.Contains(summary, "vyandex: captcha") {
		t.Fatalf("summary = %q, want per-carrier reasons", summary)
	}

	// direct live, но сессия не согласована (KDF) — failed
	live := mk(map[string]*openfluxCarrierStatus{
		"direct":  {State: ofCarrierUp},
		"vyandex": {State: ofCarrierParked, ErrorType: "captcha"},
	}, []string{"direct", "vyandex"})
	if parked, _ = live.startFailureModeLocked(); parked {
		t.Fatal("live-but-unestablished carrier must fail the park")
	}

	// стрик-парковка — не оживляемая
	streak := mk(map[string]*openfluxCarrierStatus{
		"cups": {State: ofCarrierParked, ErrorType: "network", Error: "10 неудачных попыток подряд"},
	}, []string{"cups"})
	if parked, _ = streak.startFailureModeLocked(); parked {
		t.Fatal("streak park must fail")
	}

	// резерв С ошибкой (пробовался и упал) — не нейтральный
	dirtyReserve := mk(map[string]*openfluxCarrierStatus{
		"vyandex": {State: ofCarrierParked, ErrorType: "captcha"},
		"avito":   {State: ofCarrierReserve, Error: "connection refused"},
	}, []string{"vyandex", "avito"})
	if parked, _ = dirtyReserve.startFailureModeLocked(); parked {
		t.Fatal("reserve with an error must fail the park")
	}

	// нет носителей — failed
	if parked, _ = mk(map[string]*openfluxCarrierStatus{}, nil).startFailureModeLocked(); parked {
		t.Fatal("no carriers must fail")
	}
}

// TestOpenFluxParkReasonRedaction: parkReason санитайзится с секретом —
// секрет не утекает в статус.
func TestOpenFluxParkReasonRedaction(t *testing.T) {
	const secret = "leak-secret-123456"
	stub := newStubCarrier(errors.New("yandex docs: captcha required (key " + secret + ")"))
	w := &openfluxCarrierWrap{Transport: stub, name: "vyandex", secret: secret}
	if err := w.Start(); err == nil {
		t.Fatal("captcha error swallowed")
	}
	_, reason, _, _ := w.parkState()
	if reason == "" {
		t.Fatal("empty park reason")
	}
	if strings.Contains(reason, secret) {
		t.Fatalf("secret leaked into parkReason: %q", reason)
	}
	if !strings.Contains(reason, "«secret»") {
		t.Fatalf("secret not masked: %q", reason)
	}
}

// TestOpenFluxExitIPStopDuringFetch: stop во время перебора целей —
// результат замера отбрасывается по поколению, кэш не трогается;
// после stop новый замер не запускается.
func TestOpenFluxExitIPStopDuringFetch(t *testing.T) {
	// SOCKS-стаб: принимает и молчит (greeting никогда)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer ln.Close()
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				buf := make([]byte, 4096)
				for {
					if _, err := c.Read(buf); err != nil {
						return
					}
				}
			}(c)
		}
	}()

	prevTargets := openfluxExitIPTargets
	prevTimeout := openfluxExitIPTimeout
	defer func() {
		openfluxExitIPTargets = prevTargets
		openfluxExitIPTimeout = prevTimeout
	}()
	openfluxExitIPTargets = []string{ln.Addr().String()}
	openfluxExitIPTimeout = 200 * time.Millisecond

	// ручной адаптер (inst != nil — «запущен»)
	openfluxMu.Lock()
	a := &openfluxAdapter{
		socksAddr: ln.Addr().String(),
		inst:      &openfluxInstance{},
		gen:       7,
		stopCh:    make(chan struct{}),
	}
	openfluxA = a
	openfluxMu.Unlock()
	defer func() {
		openfluxMu.Lock()
		openfluxA = nil
		openfluxMu.Unlock()
	}()
	a.mu.Lock()
	a.exitIP.IP = "1.2.3.4" // кэш до замера
	a.mu.Unlock()

	openfluxExitIPRefresh()
	a.mu.Lock()
	busy, inProgress := a.exitIPBusy, a.exitIP.InProgress
	a.mu.Unlock()
	if !busy || !inProgress {
		t.Fatalf("refresh not started: busy=%v inProgress=%v", busy, inProgress)
	}

	// stop: поколение инвалидируется (как openfluxStop, без его cleanup)
	a.mu.Lock()
	a.gen++
	a.stopped = true
	a.exitIPBusy = false
	a.exitIP.InProgress = false
	a.mu.Unlock()

	time.Sleep(500 * time.Millisecond) // замер дотухнет по бюджету
	a.mu.Lock()
	ip, ipErr, inProgress := a.exitIP.IP, a.exitIP.Error, a.exitIP.InProgress
	a.mu.Unlock()
	if ip != "1.2.3.4" || ipErr != "" {
		t.Fatalf("stale fetch result recorded: ip=%q error=%q", ip, ipErr)
	}
	if inProgress {
		t.Fatal("inProgress not reset")
	}

	// после stop новый замер не запускается
	openfluxExitIPRefresh()
	a.mu.Lock()
	busy, inProgress = a.exitIPBusy, a.exitIP.InProgress
	a.mu.Unlock()
	if busy || inProgress {
		t.Fatalf("refresh started after stop: busy=%v inProgress=%v", busy, inProgress)
	}
}

// TestMain изолирует cookie-store тестов от реальных путей расширения.
func TestMain(m *testing.M) {
	dir, err := os.MkdirTemp("", "openflux-cookies-test")
	if err != nil {
		fmt.Fprintln(os.Stderr, "mkdir temp:", err)
		os.Exit(1)
	}
	defer os.RemoveAll(dir)
	openfluxCookieStorePathOverride = filepath.Join(dir, "cookies.json")
	os.Exit(m.Run())
}

// TestOpenFluxParseCookieHeader: разбор Cookie-header (формат WKWebView).
func TestOpenFluxParseCookieHeader(t *testing.T) {
	jar := parseCookieHeader("yandex_gid=221; Session_id=3:abc; empty=; ; bad")
	want := map[string]string{"yandex_gid": "221", "Session_id": "3:abc", "empty": ""}
	if len(jar) != len(want) {
		t.Fatalf("jar = %v, want %v", jar, want)
	}
	for k, v := range want {
		if jar[k] != v {
			t.Errorf("jar[%q] = %q, want %q", k, jar[k], v)
		}
	}
	if parseCookieHeader("") != nil && len(parseCookieHeader("")) != 0 {
		t.Fatal("empty header parsed")
	}
}

// TestOpenFluxSubmitCookies: приём cookies (парсинг, сохранение в store,
// снятие парковки, статус hasCookies/cookiesAt, redaction значений) и
// переживание store'ом рестарта адаптера.
func TestOpenFluxSubmitCookies(t *testing.T) {
	storePath := filepath.Join(t.TempDir(), "cookies.json")
	prev := openfluxCookieStorePathOverride
	openfluxCookieStorePathOverride = storePath
	defer func() { openfluxCookieStorePathOverride = prev }()

	dial, stopExit := openfluxTestExit(t, openfluxTestSecret)
	defer stopExit()
	cfgJSON, err := json.Marshal(OpenFluxConfig{URL: openfluxTestDirectLink(t, dial)})
	if err != nil {
		t.Fatalf("marshal config: %v", err)
	}
	if _, err := openfluxStart(string(cfgJSON)); err != nil {
		t.Fatalf("openfluxStart: %v", err)
	}
	defer openfluxStop() // страховка: любые падения ниже не текут адаптером
	openfluxWaitState(t, ofStateConnected, 15*time.Second)

	// неизвестный носитель → ошибка
	if _, _, err := openfluxSubmitCookies("nope", "a=1", "", ""); err == nil || !strings.Contains(err.Error(), "not found") {
		t.Fatalf("unknown carrier error = %v", err)
	}
	// пустой cookie → ошибка
	if _, _, err := openfluxSubmitCookies("direct", "  ", "", ""); err == nil {
		t.Fatal("empty cookie accepted")
	}

	// приём: значения вида секретов НЕ должны попасть в лог/статус
	const cookieVal = "secret-cookie-value-42"
	n, restarted, err := openfluxSubmitCookies("direct", "Session_id="+cookieVal+"; yandex_gid=221", "", "")
	if err != nil {
		t.Fatalf("openfluxSubmitCookies: %v", err)
	}
	if n != 2 || restarted {
		t.Fatalf("submit = (%d, %v), want (2, false)", n, restarted)
	}

	// статус: hasCookies/cookiesAt
	var st struct {
		Carriers []struct {
			Name       string    `json:"name"`
			HasCookies bool      `json:"hasCookies"`
			CookiesAt  time.Time `json:"cookiesAt"`
		} `json:"carriers"`
	}
	if err := json.Unmarshal(openfluxStatusJSON(), &st); err != nil {
		t.Fatalf("status json: %v", err)
	}
	if len(st.Carriers) != 1 || st.Carriers[0].Name != "direct" || !st.Carriers[0].HasCookies {
		t.Fatalf("carriers = %+v, want direct with hasCookies", st.Carriers)
	}
	if st.Carriers[0].CookiesAt.IsZero() {
		t.Fatal("cookiesAt not set")
	}

	// redaction: значения не в статусе и не в логе
	statusBlob := string(openfluxStatusJSON())

	// формат времени — RFC3339 с зоной (Swift-сторона должна парсить,
	// не показывать строку как есть)
	if m := regexp.MustCompile(`"cookiesAt":"\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}(\.\d+)?(Z|[+-]\d{2}:\d{2})"`).FindString(statusBlob); m == "" {
		t.Fatalf("cookiesAt is not RFC3339 with zone: %s", statusBlob)
	}
	// Локальное применение идёт в фоне, без отправки exit-ноде.
	deadline := time.Now().Add(5 * time.Second)
	logBlob := string(openfluxLogJSON(0))
	for !strings.Contains(logBlob, "cookies applied locally") {
		if time.Now().After(deadline) {
			t.Fatalf("log has no local cookies-applied event: %s", logBlob)
		}
		time.Sleep(50 * time.Millisecond)
		logBlob = string(openfluxLogJSON(0))
	}
	if strings.Contains(logBlob, "cookies offered to exit") || strings.Contains(logBlob, "exit offer failed") {
		t.Fatal("local cookie submission attempted to contact the exit")
	}
	if !strings.Contains(logBlob, "cookies accepted (2 cookies)") {
		t.Fatalf("log has no cookies-accepted event: %s", logBlob)
	}
	// redaction: значения не в статусе и не в логе
	for _, blob := range []string{statusBlob, logBlob} {
		if strings.Contains(blob, cookieVal) {
			t.Fatal("cookie value leaked into adapter output")
		}
	}

	// store-файл пережил рестарт адаптера: hasCookies у нового инстанса
	openfluxStop()
	if _, err := openfluxStart(string(cfgJSON)); err != nil {
		t.Fatalf("openfluxStart (restart): %v", err)
	}
	defer openfluxStop()
	openfluxWaitState(t, ofStateConnected, 15*time.Second)
	st.Carriers = nil
	if err := json.Unmarshal(openfluxStatusJSON(), &st); err != nil {
		t.Fatalf("status json (restart): %v", err)
	}
	if len(st.Carriers) != 1 || !st.Carriers[0].HasCookies {
		t.Fatalf("carriers after restart = %+v, want direct with hasCookies", st.Carriers)
	}
	// файл на диске существует и прав 0600
	fi, err := os.Stat(storePath)
	if err != nil {
		t.Fatalf("store file: %v", err)
	}
	if fi.Mode().Perm() != 0o600 {
		t.Errorf("store file mode = %v, want 0600", fi.Mode().Perm())
	}
}

// TestOpenFluxCookiesParkedRestart: submit cookies на parked-адаптере
// (сессия мертва) — cookies сохраняются и адаптер рестартует; новая
// попытка стартует сессию с тем же конфигом.
func TestOpenFluxCookiesParkedRestart(t *testing.T) {
	openfluxCookieStorePathOverride = filepath.Join(t.TempDir(), "cookies.json")

	dial, stopExit := openfluxTestExit(t, openfluxTestSecret)
	defer stopExit()
	cfgJSON, err := json.Marshal(OpenFluxConfig{URL: openfluxTestDirectLink(t, dial)})
	if err != nil {
		t.Fatalf("marshal config: %v", err)
	}
	if _, err := openfluxStart(string(cfgJSON)); err != nil {
		t.Fatalf("openfluxStart: %v", err)
	}
	defer openfluxStop()
	openfluxWaitState(t, ofStateConnected, 15*time.Second)

	// симулируем parked-адаптер (все носители по captcha): руками, чтобы
	// не ждать 20-секундного падения реальной сессии
	openfluxMu.Lock()
	a := openfluxA
	openfluxMu.Unlock()
	a.mu.Lock()
	a.state = ofStateParked
	a.mu.Unlock()

	n, restarted, err := openfluxSubmitCookies("direct", "Session_id=abc123", "", "")
	if err != nil {
		t.Fatalf("openfluxSubmitCookies (parked): %v", err)
	}
	if n != 1 || !restarted {
		t.Fatalf("submit = (%d, %v), want (1, true) on parked adapter", n, restarted)
	}
	// рестарт асинхронный: ждём поднятия нового поколения
	openfluxWaitState(t, ofStateConnected, 20*time.Second)
}

// TestOpenFluxRetryEndpoint: ручной retry — снятие парковки у живого
// адаптера, ошибка на неизвестном носителе, рестарт на parked-адаптере.
func TestOpenFluxRetryEndpoint(t *testing.T) {
	openfluxCookieStorePathOverride = filepath.Join(t.TempDir(), "cookies.json")

	// без адаптера
	if err := openfluxRetry(""); err == nil {
		t.Fatal("retry without adapter accepted")
	}

	dial, stopExit := openfluxTestExit(t, openfluxTestSecret)
	defer stopExit()
	cfgJSON, err := json.Marshal(OpenFluxConfig{URL: openfluxTestDirectLink(t, dial)})
	if err != nil {
		t.Fatalf("marshal config: %v", err)
	}
	if _, err := openfluxStart(string(cfgJSON)); err != nil {
		t.Fatalf("openfluxStart: %v", err)
	}
	defer openfluxStop()
	openfluxWaitState(t, ofStateConnected, 15*time.Second)

	// неизвестный носитель
	if err := openfluxRetry("nope"); err == nil || !strings.Contains(err.Error(), "not found") {
		t.Fatalf("unknown carrier retry = %v", err)
	}
	// все носители — ок, событие в логе
	if err := openfluxRetry(""); err != nil {
		t.Fatalf("openfluxRetry(all): %v", err)
	}
	if !strings.Contains(string(openfluxLogJSON(0)), "manual retry") {
		t.Fatal("log has no retry event")
	}

	// parked-адаптер: retry рестартует
	openfluxMu.Lock()
	a := openfluxA
	openfluxMu.Unlock()
	a.mu.Lock()
	a.state = ofStateParked
	a.mu.Unlock()
	if err := openfluxRetry(""); err != nil {
		t.Fatalf("openfluxRetry (parked): %v", err)
	}
	openfluxWaitState(t, ofStateConnected, 20*time.Second)
}

// TestOpenFluxParseCookieHeaderFirstWins: дубликаты имён схлопываются —
// побеждает первое вхождение (стандарт Cookie-заголовка: более
// специфичные пути впереди).
func TestOpenFluxParseCookieHeaderFirstWins(t *testing.T) {
	jar := parseCookieHeader("a=first; b=2; a=second; a=")
	if len(jar) != 2 {
		t.Fatalf("jar = %v, want 2 unique names", jar)
	}
	if jar["a"] != "first" {
		t.Errorf("jar[a] = %q, want first occurrence %q", jar["a"], "first")
	}
	if jar["b"] != "2" {
		t.Errorf("jar[b] = %q, want %q", jar["b"], "2")
	}
}

// TestOpenFluxRestartSerialized: два параллельных submit cookies на
// parked-адаптере — рестарт ОДИН (коалесцирование), поколение не
// страдает; запланированный рестарт чужого поколения не останавливает
// новый адаптер.
func TestOpenFluxRestartSerialized(t *testing.T) {
	openfluxCookieStorePathOverride = filepath.Join(t.TempDir(), "cookies.json")

	dial, stopExit := openfluxTestExit(t, openfluxTestSecret)
	defer stopExit()
	cfgJSON, err := json.Marshal(OpenFluxConfig{URL: openfluxTestDirectLink(t, dial)})
	if err != nil {
		t.Fatalf("marshal config: %v", err)
	}
	if _, err := openfluxStart(string(cfgJSON)); err != nil {
		t.Fatalf("openfluxStart: %v", err)
	}
	defer openfluxStop()
	openfluxWaitState(t, ofStateConnected, 15*time.Second)

	openfluxMu.Lock()
	a := openfluxA
	openfluxMu.Unlock()
	a.mu.Lock()
	a.state = ofStateParked
	a.mu.Unlock()

	// параллельные submit'ы: обе гороутины рестарта стартуют, но
	// выполняется один
	prevRestarts := atomic.LoadUint64(&openfluxRestarts)
	var wg sync.WaitGroup
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, _, err := openfluxSubmitCookies("direct", "Session_id=x"+strconv.Itoa(i), "", ""); err != nil {
				t.Errorf("submit: %v", err)
			}
		}()
	}
	wg.Wait()
	// рестарты асинхронны — ждём выполнения и нового поколения
	deadline := time.Now().Add(20 * time.Second)
	for {
		if atomic.LoadUint64(&openfluxRestarts) == prevRestarts+1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("restarts = %d, want %d", atomic.LoadUint64(&openfluxRestarts), prevRestarts+1)
		}
		time.Sleep(20 * time.Millisecond)
	}
	// и только один: небольшая пауза — второй (коалесцированный) не добавит
	time.Sleep(300 * time.Millisecond)
	if got := atomic.LoadUint64(&openfluxRestarts); got != prevRestarts+1 {
		t.Fatalf("restarts = %d, want exactly one", got)
	}
	openfluxWaitState(t, ofStateConnected, 20*time.Second)

	// рестарт чужого поколения: адаптер заменён внешним start'ом —
	// запланированный рестарт старого не должен остановить новый
	openfluxMu.Lock()
	stale := &openfluxAdapter{cfgJSON: string(cfgJSON), stopCh: make(chan struct{})}
	openfluxMu.Unlock()
	stale.restartAdapter() // поколение не совпадает → skipped
	if st := openfluxAdapterState(); st != ofStateConnected {
		t.Fatalf("current adapter state = %q after stale restart, want connected", st)
	}
}

// TestDiagBodyLimit413: тело больше лимита — 413 с внятной ошибкой, а не
// молчаливо обрезанный JSON.
func TestDiagBodyLimit413(t *testing.T) {
	diagMu.Lock()
	diagToken = "t"
	diagMu.Unlock()

	big := strings.Repeat("x", diagCookiesLimit+1)
	r := httptest.NewRequest(http.MethodPost, "/openflux/cookies?token=t", strings.NewReader(big))
	w := httptest.NewRecorder()
	diagOpenFluxCookies(w, r)
	if w.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("cookies status = %d, want 413", w.Code)
	}
	if !strings.Contains(w.Body.String(), "body too large") {
		t.Fatalf("body = %q", w.Body.String())
	}

	// retry — тот же лимит-механизм (64KiB)
	r = httptest.NewRequest(http.MethodPost, "/openflux/retry?token=t", strings.NewReader(strings.Repeat("x", diagBodyLimit+1)))
	w = httptest.NewRecorder()
	diagOpenFluxRetry(w, r)
	if w.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("retry status = %d, want 413", w.Code)
	}

	// в пределах лимита — парсится дальше (404/валидный путь, не 413)
	r = httptest.NewRequest(http.MethodPost, "/openflux/retry?token=t", strings.NewReader(`{"carrier":"x"}`))
	w = httptest.NewRecorder()
	diagOpenFluxRetry(w, r)
	if w.Code == http.StatusRequestEntityTooLarge {
		t.Fatal("small body rejected with 413")
	}
}

// TestOpenFluxExtractIP: извлечение IP из тела — plain text, HTML
// (ipecho.net отдаёт 2+ КиБ HTML), мусор, IPv6.
func TestOpenFluxExtractIP(t *testing.T) {
	cases := []struct {
		name string
		body string
		want string
		ok   bool
	}{
		{"plain", "203.0.113.7\n", "203.0.113.7", true},
		{"html", `<html><head><title>IP</title></head><body>Your IP is 198.51.100.9 - hello</body></html>`, "198.51.100.9", true},
		{"garbage", "no ip here, just text and 123 numbers", "", false},
		{"ipv6", "2001:db8::1\n", "2001:db8::1", true},
		{"leading garbage", "version 1.2 build 203.0.113.7 ok", "203.0.113.7", true},
	}
	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			ip, ok := openfluxExtractIP(tt.body)
			if ok != tt.ok || (ok && ip != tt.want) {
				t.Fatalf("extract = (%q, %v), want (%q, %v)", ip, ok, tt.want, tt.ok)
			}
		})
	}
}

// TestOpenFluxSplitTarget: "host:port[/path]".
func TestOpenFluxSplitTarget(t *testing.T) {
	host, port, path, err := splitTarget("ipecho.net:80/plain")
	if err != nil || host != "ipecho.net" || port != 80 || path != "/plain" {
		t.Fatalf("split = (%q, %d, %q, %v)", host, port, path, err)
	}
	host, port, path, err = splitTarget("icanhazip.com:80")
	if err != nil || host != "icanhazip.com" || port != 80 || path != "/" {
		t.Fatalf("split = (%q, %d, %q, %v)", host, port, path, err)
	}
}

// TestOpenFluxCaptchaFromCarriers: captcha-блок вычисляется из носителей с
// errorType captcha/login (в т.ч. parked) — пока notifier-события нет;
// очищается, когда носитель ожил (errorType сброшен).
func TestOpenFluxCaptchaFromCarriers(t *testing.T) {
	openfluxMu.Lock()
	a := &openfluxAdapter{
		carrierOrder: []string{"vyandex", "direct"},
		carriers: map[string]*openfluxCarrierStatus{
			"vyandex": {Name: "vyandex", State: ofCarrierParked, ErrorType: "captcha",
				URL: "https://doc.example/doc", Updated: time.Now()},
			"direct": {Name: "direct", State: ofCarrierUp, ErrorType: "", Updated: time.Now()},
		},
		secret: openfluxTestSecret,
	}
	openfluxA = a
	openfluxMu.Unlock()
	defer func() {
		openfluxMu.Lock()
		openfluxA = nil
		openfluxMu.Unlock()
	}()

	var st struct {
		Captcha *struct {
			Carrier string `json:"carrier"`
			URL     string `json:"url"`
			Reason  string `json:"reason"`
		} `json:"captcha"`
	}
	if err := json.Unmarshal(openfluxStatusJSON(), &st); err != nil {
		t.Fatalf("status json: %v", err)
	}
	if st.Captcha == nil {
		t.Fatal("captcha is null while a parked captcha carrier exists")
	}
	if st.Captcha.Carrier != "vyandex" || st.Captcha.Reason != "captcha" ||
		!strings.Contains(st.Captcha.URL, "doc.example") {
		t.Fatalf("captcha = %+v", st.Captcha)
	}

	// носитель ожил — captcha очищается
	a.mu.Lock()
	a.carriers["vyandex"].ErrorType = ""
	a.mu.Unlock()
	st.Captcha = nil
	if err := json.Unmarshal(openfluxStatusJSON(), &st); err != nil {
		t.Fatalf("status json: %v", err)
	}
	if st.Captcha != nil {
		t.Fatalf("captcha not cleared after carrier revived: %+v", st.Captcha)
	}
}

// TestOpenFluxCarrierNotConnectedTimeout: «Start вернул nil, но носитель
// не подключился» — по истечении таймаута попытка неудачна (needsSwap +
// backoff, состояние failed), после лимита циклов — парковка; успешный
// старт сбрасывает счётчик. Гейт supervise ретраев не трогаем: перезапуск
// делает openfluxRestartCarrierInSession (следующий тест).
func TestOpenFluxCarrierNotConnectedTimeout(t *testing.T) {
	prev := openfluxNotConnectedTimeout
	defer func() { openfluxNotConnectedTimeout = prev }()
	openfluxNotConnectedTimeout = 150 * time.Millisecond

	// «стартованный, но не подключённый»: Start = nil, IsConnected = false
	stub := newStubCarrier(nil)
	w := &openfluxCarrierWrap{Transport: stub, name: "avito", typ: "stub"}

	if err := w.Start(); err != nil {
		t.Fatalf("start: %v", err)
	}
	if w.stuckConnecting() {
		t.Fatal("carrier stuck immediately after successful start")
	}
	time.Sleep(200 * time.Millisecond)
	if !w.stuckConnecting() {
		t.Fatal("carrier not marked stuck after not-connected timeout")
	}

	// попытка неудачна: needsSwap выставлен, backoff запланирован
	if !w.markNotConnected() {
		t.Fatal("first not-connected cycle must schedule a restart")
	}
	w.mu.Lock()
	needsSwap, backoff, swapFails := w.needsSwap, w.backoff, w.swapFails
	w.mu.Unlock()
	if !needsSwap || backoff == 0 || swapFails != 1 {
		t.Fatalf("gate = (swap=%v backoff=%v fails=%d), want swap+backoff, 1 fail", needsSwap, backoff, swapFails)
	}
	if w.stuckConnecting() {
		t.Fatal("stuckConnecting must be false while swap is scheduled")
	}

	// лимит циклов: ОДНА автопопытка перезапуска (maxSwapFails=1), вторая
	// «не подключилась» — парковка до ручного retry
	w.mu.Lock()
	w.lastStartOK = time.Now().Add(-time.Hour) // снова «не подключился»
	w.needsSwap = false
	w.mu.Unlock()
	if w.markNotConnected() {
		t.Fatal("cycle limit not enforced after one auto-restart")
	}
	parked, reason, _, _ := w.parkState()
	if !parked || !strings.Contains(reason, "manual retry") {
		t.Fatalf("parked = (%v, %q), want parked with manual-retry reason", parked, reason)
	}
}

// TestOpenFluxRestartCarrierInSession: перезапуск «стартованного, но не
// подключившегося» носителя их runtime-путём (RemoveTransport +
// AddTransportPostStart): новый линк стартует конвейер (гейт зовёт Start),
// сессия и рабочий носитель не затронуты.
func TestOpenFluxRestartCarrierInSession(t *testing.T) {
	dial, stopExit := openfluxTestExit(t, openfluxTestSecret)
	defer stopExit()

	caps := transport.CapabilityIPv4 | transport.CapabilityTCP |
		transport.CapabilityUDP | transport.CapabilityICMPErrors
	sess, err := transport.NewSession(transport.PeerParameters{
		Capabilities: caps, MaxPacketSize: transport.MaxNegotiatedPacket,
	}, false)
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	secret, ctx := openfluxTestSecret, transport.ContextPlaceholder

	goodRaw, err := registry.New("direct", "", map[string]any{"dial": dial}, registry.Options{
		Base: transport.DefaultConfig(), LowMemory: true, StrictDirect: true,
	})
	if err != nil {
		t.Fatalf("registry.New direct: %v", err)
	}
	goodWrap := &openfluxCarrierWrap{Transport: goodRaw, name: "direct", typ: "direct", secret: secret}
	if err := sess.AddTransport("direct", goodWrap, secret, ctx, 100); err != nil {
		t.Fatalf("AddTransport direct: %v", err)
	}

	stub := newStubCarrier(nil) // Start = nil, IsConnected = false
	stubWrap := &openfluxCarrierWrap{Transport: stub, name: "avito", typ: "stub", secret: secret}
	if err := sess.AddTransport("avito", stubWrap, secret, ctx, 50); err != nil {
		t.Fatalf("AddTransport avito: %v", err)
	}

	if err := sess.Start(); err != nil {
		t.Fatalf("session start: %v", err)
	}
	defer sess.Stop()
	openfluxWaitStateless(t, sess, true)

	starts, _ := stub.counters()
	if starts < 1 {
		t.Fatalf("stub starts = %d, want >=1", starts)
	}

	// перезапуск «залипшего» avito: RemoveTransport + AddTransportPostStart
	inst := &openfluxInstance{sess: sess, secret: secret, kdfContext: ctx,
		carriers: []*openfluxCarrierWrap{goodWrap, stubWrap}}
	if err := openfluxRestartCarrierInSession(inst, "avito"); err != nil {
		t.Fatalf("openfluxRestartCarrierInSession: %v", err)
	}
	// новый линк стартует конвейер: гейт обёртки снова вызвал Start
	deadline := time.Now().Add(3 * time.Second)
	for {
		starts, _ = stub.counters()
		if starts >= 2 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("carrier not restarted: starts = %d", starts)
		}
		time.Sleep(20 * time.Millisecond)
	}
	// сессия жива, рабочий носитель не тронут
	if !sess.IsConnected() {
		t.Fatal("session broken by carrier restart")
	}
	live := sess.LiveTransports()
	if len(live) == 0 || live[0] != "direct" {
		t.Fatalf("live transports = %v, want direct", live)
	}
	if goodWrap.raw() != goodRaw {
		t.Fatal("working carrier raw was touched")
	}
}

// openfluxWaitStateless ждёт IsConnected сессии (без адаптера).
func openfluxWaitStateless(t *testing.T, sess *transport.Session, want bool) {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for sess.IsConnected() != want {
		if time.Now().After(deadline) {
			t.Fatalf("session IsConnected = %v, want %v", !want, want)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// TestOpenFluxCaptchaScope: captcha-блок размечает источник — exit
// (AuthRequired от ноды, приоритет) или local; вычисленный из носителей —
// local.
func TestOpenFluxCaptchaScope(t *testing.T) {
	openfluxMu.Lock()
	a := &openfluxAdapter{
		carrierOrder: []string{"vyandex"},
		carriers: map[string]*openfluxCarrierStatus{
			"vyandex": {Name: "vyandex", State: ofCarrierParked, ErrorType: "captcha",
				URL: "https://doc.example/doc", Updated: time.Now()},
		},
		secret: openfluxTestSecret,
	}
	openfluxA = a
	openfluxMu.Unlock()
	defer func() {
		openfluxMu.Lock()
		openfluxA = nil
		openfluxMu.Unlock()
	}()

	var st struct {
		Captcha *struct {
			Scope   string `json:"scope"`
			Carrier string `json:"carrier"`
		} `json:"captcha"`
	}

	// только вычисленный из носителей — local
	if err := json.Unmarshal(openfluxStatusJSON(), &st); err != nil {
		t.Fatalf("status json: %v", err)
	}
	if st.Captcha == nil || st.Captcha.Scope != "local" {
		t.Fatalf("captcha = %+v, want computed local", st.Captcha)
	}

	// локальный notifier-event — local
	a.mu.Lock()
	a.captcha = &openfluxCaptchaStatus{Scope: "local", Carrier: "vyandex", Reason: "smartcaptcha", Time: time.Now()}
	a.mu.Unlock()
	st.Captcha = nil
	_ = json.Unmarshal(openfluxStatusJSON(), &st)
	if st.Captcha == nil || st.Captcha.Scope != "local" {
		t.Fatalf("captcha = %+v, want local notifier event", st.Captcha)
	}

	// AuthRequired от exit — приоритет над локальным
	a.mu.Lock()
	a.exitAuth = &openfluxCaptchaStatus{Scope: "exit", Carrier: "vyandex",
		URL: "https://docs.yandex.ru/edit/d/x", Reason: "login", Time: time.Now()}
	a.mu.Unlock()
	st.Captcha = nil
	_ = json.Unmarshal(openfluxStatusJSON(), &st)
	if st.Captcha == nil || st.Captcha.Scope != "exit" || st.Captcha.Carrier != "vyandex" {
		t.Fatalf("captcha = %+v, want exit-scope priority", st.Captcha)
	}
}

// TestOpenFluxCaptchaSurvivesConnected: exitAuth/локальная captcha НЕ
// очищаются по connected (проверка нужна носителю/ноде независимо от
// сессии) — переживают тики watchLoop, пока носитель не поднялся.
func TestOpenFluxCaptchaSurvivesConnected(t *testing.T) {
	openfluxCookieStorePathOverride = filepath.Join(t.TempDir(), "cookies.json")
	dial, stopExit := openfluxTestExit(t, openfluxTestSecret)
	defer stopExit()
	cfgJSON, err := json.Marshal(OpenFluxConfig{URL: openfluxTestDirectLink(t, dial)})
	if err != nil {
		t.Fatalf("marshal config: %v", err)
	}
	if _, err := openfluxStart(string(cfgJSON)); err != nil {
		t.Fatalf("openfluxStart: %v", err)
	}
	defer openfluxStop()
	openfluxWaitState(t, ofStateConnected, 15*time.Second)

	// события для носителя, который НЕ поднят (direct — поднят и чистит
	// свои события легитимно): connected-тики их не трогают
	openfluxMu.Lock()
	a := openfluxA
	openfluxMu.Unlock()
	a.mu.Lock()
	a.captcha = &openfluxCaptchaStatus{Scope: "local", Carrier: "vyandex", Reason: "captcha", Time: time.Now()}
	a.exitAuth = &openfluxCaptchaStatus{Scope: "exit", Carrier: "vyandex", Reason: "login", Time: time.Now()}
	a.mu.Unlock()

	time.Sleep(1200 * time.Millisecond) // ~5 тиков watchLoop в connected
	a.mu.Lock()
	stLocal, stExit := a.captcha, a.exitAuth
	a.mu.Unlock()
	if stExit == nil {
		t.Fatal("exitAuth cleared by connected watchLoop ticks")
	}
	if stLocal == nil {
		t.Fatal("local captcha cleared by connected watchLoop ticks")
	}
}

// TestOpenFluxCaptchaClearing: снятие событий — по поднятию носителя
// (clearCaptchaForLocked), по submit cookies и по stop адаптера.
func TestOpenFluxCaptchaClearing(t *testing.T) {
	storePath := filepath.Join(t.TempDir(), "cookies.json")
	store, err := transport.NewCookieStore(storePath)
	if err != nil {
		t.Fatalf("NewCookieStore: %v", err)
	}
	openfluxMu.Lock()
	a := &openfluxAdapter{
		state:        ofStateConnecting,
		carrierOrder: []string{"vyandex", "direct"},
		carriers: map[string]*openfluxCarrierStatus{
			"vyandex": {Name: "vyandex", Type: "stub"},
			"direct":  {Name: "direct", Type: "direct"},
		},
		cookieStore: store,
		carrierKeys: map[string]string{"vyandex": "stub ", "direct": "direct "},
		secret:      openfluxTestSecret,
		stopCh:      make(chan struct{}),
	}
	openfluxA = a
	openfluxMu.Unlock()
	defer func() {
		openfluxMu.Lock()
		openfluxA = nil
		openfluxMu.Unlock()
	}()

	a.mu.Lock()
	a.captcha = &openfluxCaptchaStatus{Scope: "local", Carrier: "vyandex", Time: time.Now()}
	a.exitAuth = &openfluxCaptchaStatus{Scope: "exit", Carrier: "vyandex", Time: time.Now()}
	a.mu.Unlock()

	// submit cookies (inst=nil: offer невозможен): локальная captcha снята,
	// exitAuth ОСТАЁТСЯ — cookies ноде не переданы, пользователь повторит
	if _, _, err := openfluxSubmitCookies("vyandex", "Session_id=x", "", ""); err != nil {
		t.Fatalf("submit: %v", err)
	}
	a.mu.Lock()
	stLocal, stExit := a.captcha, a.exitAuth
	a.mu.Unlock()
	if stLocal != nil {
		t.Fatalf("local captcha not cleared by submit: %v", stLocal)
	}
	if stExit == nil {
		t.Fatal("exitAuth cleared by submit without a successful offer")
	}

	// поднятие ЛОКАЛЬНОГО носителя: чистит только локальную captcha
	// этого носителя; exitAuth (запрос ноды) НЕ трогает; чужие — не трогает
	a.mu.Lock()
	a.captcha = &openfluxCaptchaStatus{Scope: "local", Carrier: "vyandex", Time: time.Now()}
	a.exitAuth = &openfluxCaptchaStatus{Scope: "exit", Carrier: "vyandex", Time: time.Now()}
	a.clearLocalCaptchaLocked("vyandex")
	stLocal, stExit = a.captcha, a.exitAuth
	a.mu.Unlock()
	if stLocal != nil {
		t.Fatalf("clearLocalCaptchaLocked did not clear local captcha: %v", stLocal)
	}
	if stExit == nil {
		t.Fatal("local carrier up cleared exitAuth — exit's request must survive")
	}
	a.mu.Lock()
	a.captcha = &openfluxCaptchaStatus{Scope: "local", Carrier: "boards", Time: time.Now()}
	a.clearLocalCaptchaLocked("vyandex")
	stLocal = a.captcha
	a.mu.Unlock()
	if stLocal == nil || stLocal.Carrier != "boards" {
		t.Fatalf("clearLocalCaptchaLocked touched another carrier's event: %v", stLocal)
	}

	// stop — снято
	a.mu.Lock()
	a.exitAuth = &openfluxCaptchaStatus{Scope: "exit", Carrier: "vyandex", Time: time.Now()}
	a.mu.Unlock()
	openfluxStop()
	a.mu.Lock()
	stExit = a.exitAuth
	a.mu.Unlock()
	if stExit != nil {
		t.Fatal("exitAuth not cleared by stop")
	}
}

// TestOpenFluxExitAuthSurvivesLocalUp: up ЛОКАЛЬНОГО носителя не снимает
// запрос exit-ноды с тем же именем (локальный vyandex ожил — ноде всё
// ещё нужны cookies); submit с УСПЕШНЫМ offer — снимает.
func TestOpenFluxExitAuthSurvivesLocalUp(t *testing.T) {
	openfluxCookieStorePathOverride = filepath.Join(t.TempDir(), "cookies.json")
	dial, stopExit := openfluxTestExit(t, openfluxTestSecret)
	defer stopExit()
	cfgJSON, err := json.Marshal(OpenFluxConfig{URL: openfluxTestDirectLink(t, dial)})
	if err != nil {
		t.Fatalf("marshal config: %v", err)
	}
	if _, err := openfluxStart(string(cfgJSON)); err != nil {
		t.Fatalf("openfluxStart: %v", err)
	}
	defer openfluxStop()
	openfluxWaitState(t, ofStateConnected, 15*time.Second)

	// direct поднят (up) — ставим события на его имя и ждём тики watchLoop:
	// локальная captcha будет снята поднятым носителем, exitAuth — нет
	openfluxMu.Lock()
	a := openfluxA
	openfluxMu.Unlock()
	a.mu.Lock()
	a.captcha = &openfluxCaptchaStatus{Scope: "local", Carrier: "direct", Reason: "captcha", Time: time.Now()}
	a.exitAuth = &openfluxCaptchaStatus{Scope: "exit", Carrier: "direct", Reason: "login", Time: time.Now()}
	a.mu.Unlock()

	var stLocal, stExit *openfluxCaptchaStatus
	deadline := time.Now().Add(3 * time.Second)
	for {
		a.mu.Lock()
		stLocal, stExit = a.captcha, a.exitAuth
		a.mu.Unlock()
		if stLocal == nil {
			if stExit == nil {
				t.Fatal("local carrier up cleared exitAuth")
			}
			break // локальная снята up'ом, exitAuth жив — как задумано
		}
		if time.Now().After(deadline) {
			t.Fatalf("local captcha not cleared by up carrier: %v", stLocal)
		}
		time.Sleep(50 * time.Millisecond)
	}

	if _, _, err := openfluxSubmitCookies("direct", "Session_id=local", "", "another-profile"); err == nil {
		t.Fatal("accepted cookies for a different profile")
	}
	if _, _, err := openfluxSubmitCookies("direct", "Session_id=local", "old-exit-request", ""); err == nil {
		t.Fatal("accepted expired exit authorization")
	}
	if _, _, err := openfluxSubmitCookies("direct", "Session_id=local", "", ""); err != nil {
		t.Fatalf("local submit: %v", err)
	}
	deadline = time.Now().Add(5 * time.Second)
	for !strings.Contains(string(openfluxLogJSON(0)), "cookies applied locally") {
		if time.Now().After(deadline) {
			t.Fatal("local cookies were not applied")
		}
		time.Sleep(50 * time.Millisecond)
	}
	a.mu.Lock()
	exitStillPending := a.exitAuth == stExit
	a.mu.Unlock()
	if !exitStillPending {
		t.Fatal("local cookies were offered to the exit")
	}

	// submit с УСПЕШНЫМ offer (loopback-сессия жива): exitAuth снят —
	// применение в фоне, ждём
	if _, _, err := openfluxSubmitCookies("direct", "Session_id=ok", stExit.Time.Format(time.RFC3339Nano), ""); err != nil {
		t.Fatalf("submit: %v", err)
	}
	deadline = time.Now().Add(5 * time.Second)
	for {
		a.mu.Lock()
		stExit = a.exitAuth
		a.mu.Unlock()
		if stExit == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("exitAuth not cleared by submit with successful offer")
		}
		time.Sleep(50 * time.Millisecond)
	}
	if !strings.Contains(string(openfluxLogJSON(0)), "cookies offered to exit") {
		t.Fatal("explicit exit authorization did not offer cookies")
	}
}

// TestOpenFluxSubmitOfferFailKeepsExitAuth: падающий OfferCookies (сессия
// без control-канала) — exitAuth и локальная captcha сохраняются,
// ошибка offer в логе.
func TestOpenFluxSubmitOfferFailKeepsExitAuth(t *testing.T) {
	storePath := filepath.Join(t.TempDir(), "cookies.json")
	store, err := transport.NewCookieStore(storePath)
	if err != nil {
		t.Fatalf("NewCookieStore: %v", err)
	}
	// «живой» инстанс с незастартованной сессией: OfferCookies падает
	// (нет live-транспорта для control)
	sess, err := transport.NewSession(transport.PeerParameters{
		Capabilities:  transport.CapabilityIPv4 | transport.CapabilityTCP | transport.CapabilityUDP,
		MaxPacketSize: transport.MaxNegotiatedPacket,
	}, false)
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	mgr := manager.New(sess, nil, openfluxTestSecret, transport.ContextPlaceholder)
	inst := &openfluxInstance{sess: sess, mgr: mgr, secret: openfluxTestSecret}

	openfluxMu.Lock()
	a := &openfluxAdapter{
		state:        ofStateConnecting,
		carrierOrder: []string{"vyandex"},
		carriers: map[string]*openfluxCarrierStatus{
			"vyandex": {Name: "vyandex", Type: "stub"},
		},
		cookieStore: store,
		carrierKeys: map[string]string{"vyandex": "stub "},
		secret:      openfluxTestSecret,
		inst:        inst,
		stopCh:      make(chan struct{}),
	}
	openfluxA = a
	openfluxMu.Unlock()
	defer func() {
		openfluxMu.Lock()
		openfluxA = nil
		openfluxMu.Unlock()
		_ = sess.Stop()
	}()

	a.mu.Lock()
	a.captcha = &openfluxCaptchaStatus{Scope: "local", Carrier: "vyandex", Time: time.Now()}
	a.exitAuth = &openfluxCaptchaStatus{Scope: "exit", Carrier: "vyandex", Time: time.Now()}
	exitRequest := a.exitAuth.Time.Format(time.RFC3339Nano)
	a.mu.Unlock()

	if _, _, err := openfluxSubmitCookies("vyandex", "Session_id=x", exitRequest, ""); err != nil {
		t.Fatalf("submit: %v", err)
	}
	a.mu.Lock()
	stLocal, stExit := a.captcha, a.exitAuth
	a.mu.Unlock()
	if stLocal == nil {
		t.Fatal("remote authorization must not clear local captcha")
	}
	if stExit == nil {
		t.Fatal("exitAuth cleared despite failed offer")
	}
	// offer — в фоне: ждём факт ошибки в логе
	deadline := time.Now().Add(5 * time.Second)
	for {
		if strings.Contains(string(openfluxLogJSON(0)), "exit offer failed") {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("log has no offer-failure fact: %s", openfluxLogJSON(0))
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// stubOptCarrier — raw, реализующий optional-интерфейсы v0.17.1.
type stubOptCarrier struct {
	*stubCarrierTransport
	preferred bool
	mtu       int
}

func (s *stubOptCarrier) Preferred() bool          { return s.preferred }
func (s *stubOptCarrier) CarrierMTU() int          { return s.mtu }
func (s *stubOptCarrier) CheapBytes() bool         { return true }
func (s *stubOptCarrier) PreferredBatchBytes() int { return 4096 }
func (s *stubOptCarrier) SendWithHeadroom(b []byte) error {
	return s.Send(b[2:])
}

// TestOpenFluxWrapOptionalInterfaces: обёртка проецирует optional-интерфейсы
// raw (Preferred/CarrierMTU/CheapBytes/BatchSizeHinter/HeadroomSender) и
// отдаёт нулевые дефолты, когда raw их не поддерживает; direct через
// обёртку остаётся preferred.
func TestOpenFluxWrapOptionalInterfaces(t *testing.T) {
	// raw с поддержкой — значения проецируются
	w := &openfluxCarrierWrap{Transport: &stubOptCarrier{stubCarrierTransport: newStubCarrier(nil), preferred: true, mtu: 9000}, name: "x"}
	if p, ok := interface{}(w).(transport.PreferredCarrier); !ok || !p.Preferred() {
		t.Fatal("PreferredCarrier not projected")
	}
	if m, ok := interface{}(w).(transport.CarrierMTUer); !ok || m.CarrierMTU() != 9000 {
		t.Fatal("CarrierMTUer not projected")
	}
	if c, ok := interface{}(w).(transport.CheapBytesCarrier); !ok || !c.CheapBytes() {
		t.Fatal("CheapBytesCarrier not projected")
	}
	if h, ok := interface{}(w).(transport.BatchSizeHinter); !ok || h.PreferredBatchBytes() != 4096 {
		t.Fatal("BatchSizeHinter not projected")
	}

	// raw без поддержки — нулевые дефолты («нет подсказки»)
	plain := &openfluxCarrierWrap{Transport: newStubCarrier(nil), name: "y"}
	if p, ok := interface{}(plain).(transport.PreferredCarrier); !ok || p.Preferred() {
		t.Fatal("plain wrap must not be preferred")
	}
	if m, ok := interface{}(plain).(transport.CarrierMTUer); !ok || m.CarrierMTU() != 0 {
		t.Fatal("plain wrap must declare no MTU")
	}
	if c, ok := interface{}(plain).(transport.CheapBytesCarrier); !ok || c.CheapBytes() {
		t.Fatal("plain wrap must not be cheap-bytes")
	}

	// SendWithHeadroom: с поддержкой — делегируется; без — headroom срезается
	opt := &stubOptCarrier{stubCarrierTransport: newStubCarrier(nil)}
	wo := &openfluxCarrierWrap{Transport: opt, name: "z"}
	payload := []byte{0, 0, 1, 2, 3, 4}
	if err := wo.SendWithHeadroom(payload); err != nil {
		t.Fatalf("SendWithHeadroom (supported): %v", err)
	}
	if starts, _ := opt.counters(); starts != 0 {
		t.Fatalf("unexpected starts: %d", starts)
	}
	wp := &openfluxCarrierWrap{Transport: newStubCarrier(nil), name: "z2"}
	if err := wp.SendWithHeadroom([]byte{0, 0, 9, 9}); err != nil {
		t.Fatalf("SendWithHeadroom (unsupported): %v", err)
	}

	// direct через обёртку — preferred (v0.17.1 поднимает direct над
	// документ-носителями preferredBoost'ом)
	raw, err := registry.New("direct", "", map[string]any{"dial": "127.0.0.1:1"}, registry.Options{
		Base: transport.DefaultConfig(), LowMemory: true, StrictDirect: true,
	})
	if err != nil {
		t.Fatalf("registry.New direct: %v", err)
	}
	wd := &openfluxCarrierWrap{Transport: raw, name: "direct", typ: "direct"}
	p, ok := interface{}(wd).(transport.PreferredCarrier)
	if !ok || !p.Preferred() {
		t.Fatal("direct through wrap is not preferred")
	}
	if m, ok := interface{}(wd).(transport.CarrierMTUer); !ok || m.CarrierMTU() < 1280 {
		t.Fatal("direct through wrap declares no MTU")
	}
}

// TestOpenFluxMemCleanupBetweenCarriers: старт с N носителями —
// openfluxMemCleanup зовётся перед build и после каждого AddTransport
// (между scrypt-деривациями); порядок teardown→cleanup→build соблюдён
// (в момент cleanup рестарта старое поколение уже остановлено).
// ВАЖНО: хук cleanup вызывается под openfluxMu (из build) — в нём нельзя
// брать openfluxMu; состояние старого адаптера читаем через его a.mu.
func TestOpenFluxMemCleanupBetweenCarriers(t *testing.T) {
	openfluxCookieStorePathOverride = filepath.Join(t.TempDir(), "cookies.json")

	// ссылка с ДВУМЯ direct-носителями: один рабочий (loopback exit),
	// второй мёртвый — build деривирует keyStore для обоих
	dial, stopExit := openfluxTestExit(t, openfluxTestSecret)
	defer stopExit()
	link, err := share.Encode(share.Config{
		Negotiate: true,
		Secret:    openfluxTestSecret,
		Transports: []share.Transport{
			{Type: "direct", Dial: dial, Priority: 100},
			{Type: "direct", Dial: "127.0.0.1:1", Priority: 50},
		},
	})
	if err != nil {
		t.Fatalf("share.Encode: %v", err)
	}
	cfgJSON, err := json.Marshal(OpenFluxConfig{URL: link})
	if err != nil {
		t.Fatalf("marshal config: %v", err)
	}

	var mu sync.Mutex
	var calls int
	prev := openfluxMemCleanupFn
	defer func() { openfluxMemCleanupFn = prev }()
	openfluxMemCleanupFn = func() {
		mu.Lock()
		calls++
		mu.Unlock()
	}

	if _, err := openfluxStart(string(cfgJSON)); err != nil {
		t.Fatalf("openfluxStart: %v", err)
	}
	defer openfluxStop()
	openfluxWaitState(t, ofStateConnected, 15*time.Second)

	// 1 (перед build) + 2 (по носителю) = минимум 3 вызова
	mu.Lock()
	got := calls
	mu.Unlock()
	if got < 3 {
		t.Fatalf("mem cleanup calls = %d, want >=3 (pre-build + per carrier)", got)
	}

	// рестарт: teardown→cleanup→build — в момент первого cleanup рестарта
	// старый адаптер уже stopped (openfluxStopIfCurrent отработал ДО
	// openfluxStartEx)
	mu.Lock()
	calls = 0
	mu.Unlock()
	openfluxMu.Lock()
	old := openfluxA
	openfluxMu.Unlock()
	old.mu.Lock()
	old.state = ofStateParked
	old.mu.Unlock()
	openfluxMemCleanupFn = func() {
		mu.Lock()
		calls++
		n := calls
		mu.Unlock()
		if n == 1 {
			old.mu.Lock()
			st := old.state
			old.mu.Unlock()
			if st != ofStateStopped && st != ofStateParked {
				t.Errorf("restart cleanup ran before the old generation stopped (state %q)", st)
			}
		}
	}
	if err := openfluxRetry(""); err != nil {
		t.Fatalf("openfluxRetry (parked): %v", err)
	}
	openfluxWaitState(t, ofStateConnected, 20*time.Second)
	mu.Lock()
	got = calls
	mu.Unlock()
	if got < 3 {
		t.Fatalf("restart mem cleanup calls = %d, want >=3", got)
	}
}

// TestOpenFluxCarrierFailStreakPark: 9 подряд неудач — backoff, 10-я —
// парковка до ручного retry; успех и unpark сбрасывают счётчик.
func TestOpenFluxCarrierFailStreakPark(t *testing.T) {
	stub := newStubCarrier(errors.New("cups: GET room status 403"))
	w := &openfluxCarrierWrap{Transport: stub, name: "cupsonline", typ: "stub"}

	attempt := func() {
		w.mu.Lock()
		w.nextAt = time.Now().Add(-time.Second) // гейт backoff — реальная попытка
		w.mu.Unlock()
		_ = w.Start()
	}

	// 9 неудач — ещё backoff
	for i := 0; i < openfluxMaxFailStreak-1; i++ {
		attempt()
		parked, _, _, _ := w.parkState()
		if parked {
			t.Fatalf("parked after %d failures, want backoff", i+1)
		}
	}
	// 10-я — парковка
	attempt()
	parked, reason, _, _ := w.parkState()
	if !parked {
		t.Fatal("carrier not parked after 10 consecutive failures")
	}
	if !strings.Contains(reason, "10 неудачных попыток подряд") {
		t.Fatalf("park reason = %q", reason)
	}
	// дальнейшие Start — гейт-парковка, raw не трогаем
	starts, _ := stub.counters()
	for i := 0; i < 3; i++ {
		_ = w.Start()
	}
	if s2, _ := stub.counters(); s2 != starts {
		t.Fatalf("parked streak carrier retried: starts %d -> %d", starts, s2)
	}

	// ручной retry снимает и сбрасывает счётчик
	w.unpark()
	parked, _, _, _ = w.parkState()
	if parked {
		t.Fatal("unpark did not clear streak parking")
	}
	w.mu.Lock()
	streak := w.failStreak
	w.mu.Unlock()
	if streak != 0 {
		t.Fatalf("failStreak after unpark = %d, want 0", streak)
	}

	// успех сбрасывает счётчик: 9 неудач → успех → ещё 9 неудач — не
	// паркуется (счётчик шёл заново)
	stub.mu.Lock()
	stub.err = nil
	stub.mu.Unlock()
	w.mu.Lock()
	w.nextAt = time.Now().Add(-time.Second)
	w.mu.Unlock()
	if err := w.Start(); err != nil {
		t.Fatalf("successful start: %v", err)
	}
	stub.mu.Lock()
	stub.err = errors.New("cups: GET room status 403")
	stub.mu.Unlock()
	for i := 0; i < openfluxMaxFailStreak-1; i++ {
		attempt()
	}
	parked, _, _, _ = w.parkState()
	if parked {
		t.Fatal("parked after success reset the streak — counter not reset")
	}
}

// openfluxEconomyLink — ссылка с двумя direct: живой (loopback exit,
// приоритет 100) и мёртвый (127.0.0.1:1, приоритет 50).
func openfluxEconomyLink(t *testing.T, dial string) string {
	t.Helper()
	link, err := share.Encode(share.Config{
		Negotiate: true,
		Secret:    openfluxTestSecret,
		Transports: []share.Transport{
			{Type: "direct", Dial: dial, Priority: 100},
			{Type: "direct", Dial: "127.0.0.1:1", Priority: 50},
		},
	})
	if err != nil {
		t.Fatalf("share.Encode: %v", err)
	}
	return link
}

// TestOpenFluxEconomyReserve: после connected не-активные носители (в т.ч.
// недоподнятые) уходят в резерв — линк снят, состояние "reserve", причина
// «резерв: активен …»; активный жив, сессия работает.
func TestOpenFluxEconomyReserve(t *testing.T) {
	openfluxCookieStorePathOverride = filepath.Join(t.TempDir(), "cookies.json")
	dial, stopExit := openfluxTestExit(t, openfluxTestSecret)
	defer stopExit()
	cfgJSON, err := json.Marshal(OpenFluxConfig{URL: openfluxEconomyLink(t, dial)})
	if err != nil {
		t.Fatalf("marshal config: %v", err)
	}
	if _, err := openfluxStart(string(cfgJSON)); err != nil {
		t.Fatalf("openfluxStart: %v", err)
	}
	defer openfluxStop()
	openfluxWaitState(t, ofStateConnected, 15*time.Second)

	// мёртвый direct-2 — в резерве: wrap-флаг, статус, линк снят
	// ленивый резерв: состояние с build'а, активный — на тике первого
	// connected (причина дорисовывается следующим тиком)
	deadline := time.Now().Add(5 * time.Second)
	for {
		openfluxMu.Lock()
		a := openfluxA
		openfluxMu.Unlock()
		a.mu.Lock()
		cs := a.carriers["direct-2"]
		st, active, csErr := cs.State, a.activeCarrier, cs.Error
		a.mu.Unlock()
		if st == ofCarrierReserve && active == "direct" && strings.Contains(csErr, "direct") {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("direct-2 state = %q, active = %q, error = %q", st, active, csErr)
		}
		time.Sleep(50 * time.Millisecond)
	}
	openfluxMu.Lock()
	a := openfluxA
	openfluxMu.Unlock()
	inst := a.instSnapshot()
	w2 := inst.findCarrier("direct-2")
	if res, of := w2.reserveState(); !res || of != "direct" {
		t.Fatalf("direct-2 reserveState = (%v, %q)", res, of)
	}
	if got := inst.sess.Transports(); len(got) != 1 || got[0] != "direct" {
		t.Fatalf("session transports = %v, want only [direct] (reserve removed)", got)
	}
	if live := inst.sess.LiveTransports(); len(live) != 1 || live[0] != "direct" {
		t.Fatalf("live = %v, want [direct]", live)
	}

	// статус-поля для Swift: state "reserve" + причина
	var st struct {
		Carriers []struct {
			Name  string `json:"name"`
			State string `json:"state"`
			Error string `json:"error"`
		} `json:"carriers"`
	}
	if err := json.Unmarshal(openfluxStatusJSON(), &st); err != nil {
		t.Fatalf("status json: %v", err)
	}
	found := false
	for _, c := range st.Carriers {
		if c.Name == "direct-2" {
			found = true
			if c.State != "reserve" || !strings.Contains(c.Error, "резерв: активен direct") {
				t.Fatalf("direct-2 status = (%q, %q)", c.State, c.Error)
			}
		}
	}
	if !found {
		t.Fatal("direct-2 not in status")
	}
	// событие в логе
	if !strings.Contains(string(openfluxLogJSON(0)), "reserve (active: direct)") {
		t.Fatalf("log has no reserve event: %s", openfluxLogJSON(0))
	}
}

// TestOpenFluxEconomyFailover: активный умирает (exit погашен) — после
// openfluxFailoverTimeout будится следующий по приоритету: резерв снят,
// линк возвращён в сессию.
func TestOpenFluxEconomyFailover(t *testing.T) {
	prev := openfluxFailoverTimeout
	defer func() { openfluxFailoverTimeout = prev }()
	openfluxFailoverTimeout = 300 * time.Millisecond

	openfluxCookieStorePathOverride = filepath.Join(t.TempDir(), "cookies.json")
	dial, stopExit := openfluxTestExit(t, openfluxTestSecret)
	cfgJSON, err := json.Marshal(OpenFluxConfig{URL: openfluxEconomyLink(t, dial)})
	if err != nil {
		t.Fatalf("marshal config: %v", err)
	}
	var a *openfluxAdapter
	if _, err := openfluxStart(string(cfgJSON)); err != nil {
		t.Fatalf("openfluxStart: %v", err)
	}
	defer openfluxStop()
	openfluxWaitState(t, ofStateConnected, 15*time.Second)

	// ждём резерв direct-2
	deadline := time.Now().Add(5 * time.Second)
	for {
		openfluxMu.Lock()
		a = openfluxA
		openfluxMu.Unlock()
		a.mu.Lock()
		res := a.carriers["direct-2"].State
		a.mu.Unlock()
		if res == ofCarrierReserve {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("direct-2 not reserved: %q", res)
		}
		time.Sleep(50 * time.Millisecond)
	}

	// гасим exit: активный direct умирает
	stopExit()

	// failover: direct-2 разбужен (резерв снят, линк возвращён, активный
	// переключён), в логе событие
	deadline = time.Now().Add(15 * time.Second)
	for {
		openfluxMu.Lock()
		a = openfluxA
		openfluxMu.Unlock()
		a.mu.Lock()
		active := a.activeCarrier
		a.mu.Unlock()
		inst := a.instSnapshot()
		inSession := false
		if inst != nil {
			for _, n := range inst.sess.Transports() {
				if n == "direct-2" {
					inSession = true
				}
			}
		}
		if active == "direct-2" && inSession {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("failover did not happen: active=%q direct-2 in session=%v", active, inSession)
		}
		time.Sleep(50 * time.Millisecond)
	}
	if !strings.Contains(string(openfluxLogJSON(0)), "failover: direct dead, activating direct-2") {
		t.Fatalf("log has no failover event: %s", openfluxLogJSON(0))
	}
}

// TestOpenFluxEconomyRetryFromReserve: ручной retry снимает резерв —
// линк возвращается (носитель мёртвый, ниже приоритетом — цикл вернёт его
// в резерв; важен факт активации).
func TestOpenFluxEconomyRetryFromReserve(t *testing.T) {
	prev := openfluxManualGrace
	defer func() { openfluxManualGrace = prev }()
	openfluxManualGrace = 300 * time.Millisecond // короткий grace: тест ждёт возврат в резерв
	openfluxCookieStorePathOverride = filepath.Join(t.TempDir(), "cookies.json")
	dial, stopExit := openfluxTestExit(t, openfluxTestSecret)
	defer stopExit()
	cfgJSON, err := json.Marshal(OpenFluxConfig{URL: openfluxEconomyLink(t, dial)})
	if err != nil {
		t.Fatalf("marshal config: %v", err)
	}
	var a *openfluxAdapter
	if _, err := openfluxStart(string(cfgJSON)); err != nil {
		t.Fatalf("openfluxStart: %v", err)
	}
	defer openfluxStop()
	openfluxWaitState(t, ofStateConnected, 15*time.Second)

	deadline := time.Now().Add(5 * time.Second)
	for {
		openfluxMu.Lock()
		a = openfluxA
		openfluxMu.Unlock()
		a.mu.Lock()
		res := a.carriers["direct-2"].State
		a.mu.Unlock()
		if res == ofCarrierReserve {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("direct-2 not reserved: %q", res)
		}
		time.Sleep(50 * time.Millisecond)
	}

	if err := openfluxRetry("direct-2"); err != nil {
		t.Fatalf("openfluxRetry (reserve): %v", err)
	}
	// активация асинхронна: ждём событие в логе
	deadline = time.Now().Add(5 * time.Second)
	for {
		if strings.Contains(string(openfluxLogJSON(0)), "activated (manual retry)") {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("no activation event: %s", openfluxLogJSON(0))
		}
		time.Sleep(50 * time.Millisecond)
	}
	// носитель мёртвый и не-активный: экономный цикл вернёт его в резерв
	deadline = time.Now().Add(5 * time.Second)
	for {
		openfluxMu.Lock()
		a = openfluxA
		openfluxMu.Unlock()
		a.mu.Lock()
		res := a.carriers["direct-2"].State
		a.mu.Unlock()
		if res == ofCarrierReserve {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("direct-2 not re-reserved after retry: %q", res)
		}
		time.Sleep(50 * time.Millisecond)
	}
	// сессия жива
	if st := openfluxAdapterState(); st != ofStateConnected {
		t.Fatalf("adapter state = %q after retry cycle, want connected", st)
	}
}

// TestOpenFluxWrapReserveGate: гейт резерва — Start дешевле ошибки,
// raw не трогается; парковка по ошибке сильнее резерва; unpark снимает
// обе.
func TestOpenFluxWrapReserveGate(t *testing.T) {
	stub := newStubCarrier(nil)
	w := &openfluxCarrierWrap{Transport: stub, name: "x"}
	w.reserve("direct")
	for i := 0; i < 3; i++ {
		if err := w.Start(); err != errOpenFluxReserved {
			t.Fatalf("reserved Start = %v, want reserve gate error", err)
		}
	}
	if starts, _ := stub.counters(); starts != 0 {
		t.Fatalf("reserved wrap touched raw: starts=%d", starts)
	}

	// парковка ошибки сильнее резерва
	stub.mu.Lock()
	stub.err = errors.New("auth: yandex docs: captcha required")
	stub.mu.Unlock()
	w.mu.Lock()
	w.parkUntil = time.Now().Add(time.Hour)
	w.parked = true
	w.mu.Unlock()
	if err := w.Start(); err != errOpenFluxParked {
		t.Fatalf("parked+reserved Start = %v, want parked gate", err)
	}

	// полный сброс (как openfluxRetry): unpark (ошибочная парковка +
	// backoff) + unreserve (резерв; needsSwap для свежего raw — тут
	// проверяем гейт, не пересоздание — сбрасываем)
	w.unpark()
	w.unreserve()
	if res, _ := w.reserveState(); res {
		t.Fatal("unreserve did not clear reserve")
	}
	w.mu.Lock()
	w.needsSwap = false
	w.nextAt = time.Now().Add(-time.Second)
	w.mu.Unlock()
	if err := w.Start(); err == nil {
		t.Fatal("captcha error swallowed")
	}
	if starts, _ := stub.counters(); starts != 1 {
		t.Fatalf("starts after unpark = %d, want 1", starts)
	}
}

// TestOpenFluxRetryResetsBackoff (баг «carrier in backoff»): ручной retry
// и рестарт носителя сбрасывают backoff-гейт — следующая попытка реальная,
// AddTransportPostStart не падает дешёвой ошибкой.
func TestOpenFluxRetryResetsBackoff(t *testing.T) {
	// ручной retry: unpark сбрасывает nextAt
	stub := newStubCarrier(errors.New("dial tcp: connection refused"))
	w := &openfluxCarrierWrap{Transport: stub, name: "direct"}
	if err := w.Start(); err == nil {
		t.Fatal("network error swallowed")
	}
	if err := w.Start(); err != errOpenFluxBackoff {
		t.Fatalf("immediate retry = %v, want backoff gate", err)
	}
	w.unpark() // как openfluxRetry
	if err := w.Start(); err == nil {
		t.Fatal("network error swallowed after unpark")
	}
	if starts, _ := stub.counters(); starts != 2 {
		t.Fatalf("starts = %d, want 2 (retry must be a REAL attempt)", starts)
	}

	// рестарт носителя (AddTransportPostStart): гейт сброшен до ре-добавления
	dial, stopExit := openfluxTestExit(t, openfluxTestSecret)
	defer stopExit()
	sess, err := transport.NewSession(transport.PeerParameters{
		Capabilities:  transport.CapabilityIPv4 | transport.CapabilityTCP | transport.CapabilityUDP,
		MaxPacketSize: transport.MaxNegotiatedPacket,
	}, false)
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	good, err := registry.New("direct", "", map[string]any{"dial": dial}, registry.Options{
		Base: transport.DefaultConfig(), LowMemory: true, StrictDirect: true,
	})
	if err != nil {
		t.Fatalf("registry.New: %v", err)
	}
	goodWrap := &openfluxCarrierWrap{Transport: good, name: "direct", typ: "direct", secret: openfluxTestSecret}
	if err := sess.AddTransport("direct", goodWrap, openfluxTestSecret, transport.ContextPlaceholder, 100); err != nil {
		t.Fatalf("AddTransport: %v", err)
	}
	stub2 := newStubCarrier(nil)
	stub2Wrap := &openfluxCarrierWrap{Transport: stub2, name: "avito", typ: "stub", secret: openfluxTestSecret}
	if err := sess.AddTransport("avito", stub2Wrap, openfluxTestSecret, transport.ContextPlaceholder, 50); err != nil {
		t.Fatalf("AddTransport avito: %v", err)
	}
	if err := sess.Start(); err != nil {
		t.Fatalf("session start: %v", err)
	}
	defer sess.Stop()

	// носитель в backoff (nextAt в будущем) — рестарт НЕ должен упереться
	stub2Wrap.mu.Lock()
	stub2Wrap.nextAt = time.Now().Add(time.Hour)
	stub2Wrap.backoff = time.Hour
	stub2Wrap.mu.Unlock()
	inst := &openfluxInstance{sess: sess, secret: openfluxTestSecret,
		kdfContext: transport.ContextPlaceholder,
		carriers:   []*openfluxCarrierWrap{goodWrap, stub2Wrap}}
	if err := openfluxRestartCarrierInSession(inst, "avito"); err != nil {
		t.Fatalf("restartCarrierInSession hit the backoff gate: %v", err)
	}
	deadline := time.Now().Add(3 * time.Second)
	for {
		starts, _ := stub2.counters()
		if starts >= 2 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("carrier not restarted through the gate: starts=%d", starts)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// openfluxParkWrap — ручная парковка wrap (как сделал бы captcha-путь).
func openfluxParkWrap(w *openfluxCarrierWrap, reason string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.parked = true
	w.parkReason = reason
	w.parkUntil = time.Now().Add(time.Hour)
}

// TestOpenFluxEconomyFailoverRecovery: активный запарковался (captcha) —
// резервный НЕ Budится как live (он снят из сессии, up=false), а лучшим
// по приоритету кандидатом с активацией через AddTransportPostStart — и
// РЕАЛЬНО поднимается: live, сессия connected, SOCKS жив.
func TestOpenFluxEconomyFailoverRecovery(t *testing.T) {
	openfluxCookieStorePathOverride = filepath.Join(t.TempDir(), "cookies.json")
	// ОБА direct — на loopback exit: резервный после будильника реально
	// подключается
	dial, stopExit := openfluxTestExit(t, openfluxTestSecret)
	defer stopExit()
	link, err := share.Encode(share.Config{
		Negotiate: true,
		Secret:    openfluxTestSecret,
		Transports: []share.Transport{
			{Type: "direct", Dial: dial, Priority: 100},
			{Type: "direct", Dial: dial, Priority: 50},
		},
	})
	if err != nil {
		t.Fatalf("share.Encode: %v", err)
	}
	cfgJSON, err := json.Marshal(OpenFluxConfig{URL: link})
	if err != nil {
		t.Fatalf("marshal config: %v", err)
	}
	if _, err := openfluxStart(string(cfgJSON)); err != nil {
		t.Fatalf("openfluxStart: %v", err)
	}
	defer openfluxStop()
	openfluxWaitState(t, ofStateConnected, 15*time.Second)

	// direct-2 в резерве
	deadline := time.Now().Add(5 * time.Second)
	var a *openfluxAdapter
	for {
		openfluxMu.Lock()
		a = openfluxA
		openfluxMu.Unlock()
		a.mu.Lock()
		res := a.carriers["direct-2"].State
		a.mu.Unlock()
		if res == ofCarrierReserve {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("direct-2 not reserved: %q", res)
		}
		time.Sleep(50 * time.Millisecond)
	}

	// активный паркуется (captcha-путь) и его соединение закрывается —
	// как в реальном сценарии (носитель умер до парковки; иначе exit
	// держит два коннекта одного клиента и pong'ами отвечает только в
	// старый — новый линк не «слышится»)
	inst := a.instSnapshot()
	wAct := inst.findCarrier("direct")
	openfluxParkWrap(wAct, "auth: yandex docs: captcha required")
	_ = wAct.raw().Stop()

	// failover: direct-2 разбужен, сессия снова подключена через него.
	// Нюанс их API: AddTransportPostStart не пингует новый линк (startLink
	// пингует) — линк «слышится» на ближайшем keepalive-тике (≤10 с), до
	// этого IsConnected держится на fallback'е «connected»-линков.
	deadline = time.Now().Add(25 * time.Second)
	for {
		inst = a.instSnapshot()
		if inst == nil {
			t.Fatal("adapter instance gone")
		}
		a.mu.Lock()
		active := a.activeCarrier
		a.mu.Unlock()
		live := false
		for _, n := range inst.sess.LiveTransports() {
			if n == "direct-2" {
				live = true
			}
		}
		if active == "direct-2" && live && inst.sess.IsConnected() {
			break
		}
		if time.Now().After(deadline) {
			w2 := inst.findCarrier("direct-2")
			rawUp := w2 != nil && w2.raw().IsConnected()
			resv, _ := w2.reserveState()
			t.Fatalf("reserve not recovered: active=%q live=%v connected=%v rawUp=%v reserved=%v transports=%v\nlog: %s",
				active, live, inst.sess.IsConnected(), rawUp, resv, inst.sess.Transports(), openfluxLogJSON(0))
		}
		time.Sleep(50 * time.Millisecond)
	}
	if !strings.Contains(string(openfluxLogJSON(0)), "failover: direct parked, activating direct-2") {
		t.Fatalf("log has no parked-failover event: %s", openfluxLogJSON(0))
	}
	// адаптер вернулся в connected (мог мигнуть degraded на смене линка)
	deadline = time.Now().Add(10 * time.Second)
	for {
		if st := openfluxAdapterState(); st == ofStateConnected {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("adapter state = %q, want connected", openfluxAdapterState())
		}
		time.Sleep(50 * time.Millisecond)
	}
	// SOCKS жив (greeting no-auth)
	openfluxMu.Lock()
	socks := a.socksAddr
	openfluxMu.Unlock()
	conn, err := net.Dial("tcp", socks)
	if err != nil {
		t.Fatalf("dial socks: %v", err)
	}
	defer conn.Close()
	if _, err := conn.Write([]byte{0x05, 0x01, 0x00}); err != nil {
		t.Fatalf("greeting write: %v", err)
	}
	g := make([]byte, 2)
	if _, err := io.ReadFull(conn, g); err != nil || g[0] != 0x05 || g[1] != 0x00 {
		t.Fatalf("greeting: %v %v", err, g)
	}
}

// TestOpenFluxEconomyAllParkedNoWake: активный и резерв запаркованы по
// ошибке — никого не будим (нет не-запаркованных кандидатов).
func TestOpenFluxEconomyAllParkedNoWake(t *testing.T) {
	openfluxCookieStorePathOverride = filepath.Join(t.TempDir(), "cookies.json")
	dial, stopExit := openfluxTestExit(t, openfluxTestSecret)
	defer stopExit()
	link, err := share.Encode(share.Config{
		Negotiate: true,
		Secret:    openfluxTestSecret,
		Transports: []share.Transport{
			{Type: "direct", Dial: dial, Priority: 100},
			{Type: "direct", Dial: dial, Priority: 50},
		},
	})
	if err != nil {
		t.Fatalf("share.Encode: %v", err)
	}
	cfgJSON, err := json.Marshal(OpenFluxConfig{URL: link})
	if err != nil {
		t.Fatalf("marshal config: %v", err)
	}
	if _, err := openfluxStart(string(cfgJSON)); err != nil {
		t.Fatalf("openfluxStart: %v", err)
	}
	defer openfluxStop()
	openfluxWaitState(t, ofStateConnected, 15*time.Second)

	deadline := time.Now().Add(5 * time.Second)
	var a *openfluxAdapter
	for {
		openfluxMu.Lock()
		a = openfluxA
		openfluxMu.Unlock()
		a.mu.Lock()
		res := a.carriers["direct-2"].State
		a.mu.Unlock()
		if res == ofCarrierReserve {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("direct-2 not reserved: %q", res)
		}
		time.Sleep(50 * time.Millisecond)
	}

	// паркуем ОБА по ошибке
	inst := a.instSnapshot()
	openfluxParkWrap(inst.findCarrier("direct"), "captcha")
	openfluxParkWrap(inst.findCarrier("direct-2"), "captcha")

	// несколько тиков — никто не активирован
	time.Sleep(1200 * time.Millisecond)
	a.mu.Lock()
	active := a.activeCarrier
	a.mu.Unlock()
	if active != "direct" {
		t.Fatalf("active changed with all carriers parked: %q", active)
	}
	if strings.Contains(string(openfluxLogJSON(0)), "activating") {
		t.Fatalf("wake happened with all carriers parked: %s", openfluxLogJSON(0))
	}
}

// TestOpenFluxLazyStart: build с N носителями добавляет в сессию ТОЛЬКО
// лучший по приоритету (один scrypt); после connected остальные так и не
// деривированы (линков нет); статус показывает их reserve.
func TestOpenFluxLazyStart(t *testing.T) {
	openfluxCookieStorePathOverride = filepath.Join(t.TempDir(), "cookies.json")
	dial, stopExit := openfluxTestExit(t, openfluxTestSecret)
	defer stopExit()
	// три носителя: рабочий direct (лучший), мёртвые direct-2/direct-3
	link, err := share.Encode(share.Config{
		Negotiate: true,
		Secret:    openfluxTestSecret,
		Transports: []share.Transport{
			{Type: "direct", Dial: dial, Priority: 100},
			{Type: "direct", Dial: "127.0.0.1:1", Priority: 60},
			{Type: "direct", Dial: "127.0.0.1:1", Priority: 50},
		},
	})
	if err != nil {
		t.Fatalf("share.Encode: %v", err)
	}
	cfgJSON, err := json.Marshal(OpenFluxConfig{URL: link})
	if err != nil {
		t.Fatalf("marshal config: %v", err)
	}
	if _, err := openfluxStart(string(cfgJSON)); err != nil {
		t.Fatalf("openfluxStart: %v", err)
	}
	defer openfluxStop()
	openfluxWaitState(t, ofStateConnected, 15*time.Second)

	openfluxMu.Lock()
	a := openfluxA
	openfluxMu.Unlock()
	inst := a.instSnapshot()
	// ОДИН линк в сессии — ровно один scrypt потрачен
	if got := inst.sess.Transports(); len(got) != 1 || got[0] != "direct" {
		t.Fatalf("session transports = %v, want only [direct] (lazy start)", got)
	}
	// мёртвые носители НЕ деривированы: lazy-резерв, линков нет и после
	// connected (bring-up завершился)
	time.Sleep(2 * time.Second) // bringup-тик мог бы добавить, но connected — не должен
	if got := inst.sess.Transports(); len(got) != 1 {
		t.Fatalf("lazy carriers were added after connected: %v", got)
	}
	for _, name := range []string{"direct-2", "direct-3"} {
		w := inst.findCarrier(name)
		if res, _ := w.reserveState(); !res {
			t.Fatalf("%s not in lazy reserve", name)
		}
		a.mu.Lock()
		st := a.carriers[name].State
		a.mu.Unlock()
		if st != ofCarrierReserve {
			t.Fatalf("%s status state = %q, want reserve", name, st)
		}
	}
}

// TestOpenFluxLazyFallback: лучший носитель мёртв — bring-up
// (openfluxHandshakeFallbackTimeout) добавляет следующий ДО таймаута их
// Session.Start (20с) — сессия поднимается на втором.
func TestOpenFluxLazyFallback(t *testing.T) {
	prev := openfluxHandshakeFallbackTimeout
	defer func() { openfluxHandshakeFallbackTimeout = prev }()
	openfluxHandshakeFallbackTimeout = 3 * time.Second

	openfluxCookieStorePathOverride = filepath.Join(t.TempDir(), "cookies.json")
	dial, stopExit := openfluxTestExit(t, openfluxTestSecret)
	defer stopExit()
	// лучший — мёртвый, второй — рабочий
	link, err := share.Encode(share.Config{
		Negotiate: true,
		Secret:    openfluxTestSecret,
		Transports: []share.Transport{
			{Type: "direct", Dial: "127.0.0.1:1", Priority: 100},
			{Type: "direct", Dial: dial, Priority: 50},
		},
	})
	if err != nil {
		t.Fatalf("share.Encode: %v", err)
	}
	cfgJSON, err := json.Marshal(OpenFluxConfig{URL: link})
	if err != nil {
		t.Fatalf("marshal config: %v", err)
	}
	if _, err := openfluxStart(string(cfgJSON)); err != nil {
		t.Fatalf("openfluxStart: %v", err)
	}
	defer openfluxStop()
	openfluxWaitState(t, ofStateConnected, 20*time.Second)

	openfluxMu.Lock()
	a := openfluxA
	openfluxMu.Unlock()
	inst := a.instSnapshot()
	// поднят только direct-2; мёртвый лучший после connected уходит в
	// резерв (экономный режим снимает его линк — ретраи не жгутся)
	if got := inst.sess.Transports(); len(got) != 1 || got[0] != "direct-2" {
		t.Fatalf("session transports = %v, want [direct-2]", got)
	}
	if !strings.Contains(string(openfluxLogJSON(0)), "bring-up: carrier direct-2") {
		t.Fatalf("log has no bring-up event: %s", openfluxLogJSON(0))
	}
}

// TestOpenFluxAddIfAbsent: будильники идемпотентны — повторное добавление
// носителя с живым линком не ошибка («already added» — норма).
func TestOpenFluxAddIfAbsent(t *testing.T) {
	dial, stopExit := openfluxTestExit(t, openfluxTestSecret)
	defer stopExit()
	sess, err := transport.NewSession(transport.PeerParameters{
		Capabilities:  transport.CapabilityIPv4 | transport.CapabilityTCP | transport.CapabilityUDP,
		MaxPacketSize: transport.MaxNegotiatedPacket,
	}, false)
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	raw, err := registry.New("direct", "", map[string]any{"dial": dial}, registry.Options{
		Base: transport.DefaultConfig(), LowMemory: true, StrictDirect: true,
	})
	if err != nil {
		t.Fatalf("registry.New: %v", err)
	}
	w := &openfluxCarrierWrap{Transport: raw, name: "direct", typ: "direct", secret: openfluxTestSecret}
	if err := sess.AddTransport("direct", w, openfluxTestSecret, transport.ContextPlaceholder, 100); err != nil {
		t.Fatalf("AddTransport: %v", err)
	}
	if err := sess.Start(); err != nil {
		t.Fatalf("session start: %v", err)
	}
	defer sess.Stop()

	inst := &openfluxInstance{sess: sess, secret: openfluxTestSecret,
		kdfContext: transport.ContextPlaceholder,
		carriers:   []*openfluxCarrierWrap{w}}
	// линк уже в сессии — не ошибка
	if err := openfluxAddIfAbsent(inst, w); err != nil {
		t.Fatalf("openfluxAddIfAbsent (already added) = %v, want nil", err)
	}
}

// TestOpenFluxActivateEndpoint: успех (переключение на резервного с
// loopback-выходом, прежний — в резерв), таймаут (мёртвая цель — остаёмся),
// запаркованная цель — 400.
// TestOpenFluxActivateEndpoint: успех — активация резервного = ручной
// РЕСТАРТ сессии на цели (build с линком ТОЛЬКО цели, manualSwitch
// сохранён, событие established); запаркованная/неизвестная цель — 400;
// цель уже активна — no-op без рестарта; прежний активный — ленивый
// резерв.
func TestOpenFluxActivateEndpoint(t *testing.T) {
	prev := openfluxActivateTimeout
	defer func() { openfluxActivateTimeout = prev }()
	openfluxActivateTimeout = 15 * time.Second

	openfluxCookieStorePathOverride = filepath.Join(t.TempDir(), "cookies.json")
	// оба direct на живой exit: рестарт на direct-2 реально поднимает его
	dial, stopExit := openfluxTestExit(t, openfluxTestSecret)
	defer stopExit()
	link, err := share.Encode(share.Config{
		Negotiate: true,
		Secret:    openfluxTestSecret,
		Transports: []share.Transport{
			{Type: "direct", Dial: dial, Priority: 100},
			{Type: "direct", Dial: dial, Priority: 50},
		},
	})
	if err != nil {
		t.Fatalf("share.Encode: %v", err)
	}
	cfgJSON, err := json.Marshal(OpenFluxConfig{URL: link})
	if err != nil {
		t.Fatalf("marshal config: %v", err)
	}
	if _, err := openfluxStart(string(cfgJSON)); err != nil {
		t.Fatalf("openfluxStart: %v", err)
	}
	defer openfluxStop()
	openfluxWaitState(t, ofStateConnected, 15*time.Second)

	// запаркованная цель → 400
	openfluxMu.Lock()
	a := openfluxA
	openfluxMu.Unlock()
	inst := a.instSnapshot()
	openfluxParkWrap(inst.findCarrier("direct-2"), "captcha")
	if err := openfluxActivate("direct-2"); err == nil || !strings.Contains(err.Error(), "parked") {
		t.Fatalf("activate parked = %v, want parked error", err)
	}
	inst.findCarrier("direct-2").unpark()

	// несуществующий носитель → ошибка
	if err := openfluxActivate("nope"); err == nil {
		t.Fatal("activate unknown carrier accepted")
	}

	// цель уже активна — no-op: без рестарта (адаптер тот же)
	openfluxMu.Lock()
	aBefore := openfluxA
	openfluxMu.Unlock()
	if err := openfluxActivate("direct"); err != nil {
		t.Fatalf("openfluxActivate no-op: %v", err)
	}
	time.Sleep(300 * time.Millisecond)
	openfluxMu.Lock()
	aAfter := openfluxA
	openfluxMu.Unlock()
	if aBefore != aAfter {
		t.Fatal("no-op activate restarted the adapter")
	}
	if !strings.Contains(string(openfluxLogJSON(0)), "manual activate no-op: direct already active") {
		t.Fatalf("log has no no-op event: %s", openfluxLogJSON(0))
	}

	// успех: активация direct-2 — рестарт сессии НА ЦЕЛИ
	if err := openfluxActivate("direct-2"); err != nil {
		t.Fatalf("openfluxActivate: %v", err)
	}
	deadline := time.Now().Add(30 * time.Second)
	for {
		openfluxMu.Lock()
		a = openfluxA
		openfluxMu.Unlock()
		a.mu.Lock()
		active, manual := a.activeCarrier, a.manualSwitch
		a.mu.Unlock()
		inst = a.instSnapshot()
		onlyTarget := inst != nil && len(inst.sess.Transports()) == 1 && inst.sess.Transports()[0] == "direct-2"
		if active == "direct-2" && manual == "direct-2" && onlyTarget {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("activate did not restart on target: active=%q manual=%q transports=%v\nlog: %s",
				active, manual, inst.sess.Transports(), openfluxLogJSON(0))
		}
		time.Sleep(50 * time.Millisecond)
	}
	// событие established — watchdog-поллом (поля опережают его на тик)
	deadline = time.Now().Add(15 * time.Second)
	for {
		if strings.Contains(string(openfluxLogJSON(0)), "manual switch established: direct-2") {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("log has no manual-switch event: %s", openfluxLogJSON(0))
		}
		time.Sleep(50 * time.Millisecond)
	}
	// прежний активный — ленивый резерв (линк не поднимался)
	deadline = time.Now().Add(5 * time.Second)
	for {
		a.mu.Lock()
		st := a.carriers["direct"].State
		a.mu.Unlock()
		if st == ofCarrierReserve {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("old active not in lazy reserve after restart: %q", st)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// TestOpenFluxActivateTimeout: цель мёртвая — ручной рестарт не строит
// сессию на ней: откат к авто с событием «manual switch failed»
// (с причиной), выбор снят, интернет на резерве (bring-up), НЕ тихий
// переезд.
func TestOpenFluxActivateTimeout(t *testing.T) {
	prev := openfluxActivateTimeout
	defer func() { openfluxActivateTimeout = prev }()
	openfluxActivateTimeout = 2 * time.Second

	openfluxCookieStorePathOverride = filepath.Join(t.TempDir(), "cookies.json")
	dial, stopExit := openfluxTestExit(t, openfluxTestSecret)
	defer stopExit()
	// лучший — живой, direct-2 — мёртвый
	link, err := share.Encode(share.Config{
		Negotiate: true,
		Secret:    openfluxTestSecret,
		Transports: []share.Transport{
			{Type: "direct", Dial: dial, Priority: 100},
			{Type: "direct", Dial: "127.0.0.1:1", Priority: 50},
		},
	})
	if err != nil {
		t.Fatalf("share.Encode: %v", err)
	}
	cfgJSON, err := json.Marshal(OpenFluxConfig{URL: link})
	if err != nil {
		t.Fatalf("marshal config: %v", err)
	}
	if _, err := openfluxStart(string(cfgJSON)); err != nil {
		t.Fatalf("openfluxStart: %v", err)
	}
	defer openfluxStop()
	openfluxWaitState(t, ofStateConnected, 15*time.Second)

	if err := openfluxActivate("direct-2"); err != nil {
		t.Fatalf("openfluxActivate: %v", err)
	}
	// цель мёртвая: событие неудачи РУЧНОГО ПЕРЕКЛЮЧЕНИЯ (цель названа;
	// либо «not up within» с причиной, либо «target unavailable» — путь
	// зависит от того, падает ли build на мёртвом диале)
	deadline := time.Now().Add(15 * time.Second)
	for {
		if strings.Contains(string(openfluxLogJSON(0)), "manual switch failed: direct-2") {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("log has no manual-switch-failure event: %s", openfluxLogJSON(0))
		}
		time.Sleep(50 * time.Millisecond)
	}
	// выбор снят (откат к авто), интернет — на резерве (direct)
	deadline = time.Now().Add(15 * time.Second)
	for {
		openfluxMu.Lock()
		a := openfluxA
		openfluxMu.Unlock()
		a.mu.Lock()
		manual, active := a.manualSwitch, a.activeCarrier
		a.mu.Unlock()
		if manual == "" && active == "direct" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("no rollback to auto: manual=%q active=%q\nlog: %s", manual, active, openfluxLogJSON(0))
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// TestOpenFluxCaptchaUA: captcha-блок несёт UA транспорта (кука
// SmartCaptcha привязана к нему — WebView должен открыть капчу с ним).
func TestOpenFluxCaptchaUA(t *testing.T) {
	openfluxMu.Lock()
	a := &openfluxAdapter{
		carrierOrder: []string{"vyandex"},
		carriers: map[string]*openfluxCarrierStatus{
			"vyandex": {Name: "vyandex", Type: "vyandex", State: ofCarrierParked,
				ErrorType: "captcha", URL: "https://doc.example/doc", Updated: time.Now()},
		},
		secret: openfluxTestSecret,
	}
	openfluxA = a
	openfluxMu.Unlock()
	defer func() {
		openfluxMu.Lock()
		openfluxA = nil
		openfluxMu.Unlock()
	}()

	var st struct {
		Captcha *struct {
			Carrier string `json:"carrier"`
			UA      string `json:"ua"`
		} `json:"captcha"`
	}
	if err := json.Unmarshal(openfluxStatusJSON(), &st); err != nil {
		t.Fatalf("status json: %v", err)
	}
	if st.Captcha == nil || st.Captcha.Carrier != "vyandex" {
		t.Fatalf("captcha = %+v", st.Captcha)
	}
	if !strings.Contains(st.Captcha.UA, "Firefox/153.0") || !strings.Contains(st.Captcha.UA, "Macintosh") {
		t.Fatalf("captcha ua = %q, want volgaUserAgent (Firefox/macOS)", st.Captcha.UA)
	}
}

// TestOpenFluxSeedCookiesFromWrapper: cookies из обёртки профиля
// записываются в cookie-store ДО build — носитель получает jar при
// старте (hasCookies), store-файл переживает рестарт. Формат:
// {"openflux":{"url":"...","cookies":{"vyandex":"a=1; b=2"}}}.
func TestOpenFluxSeedCookiesFromWrapper(t *testing.T) {
	storePath := filepath.Join(t.TempDir(), "cookies.json")
	prev := openfluxCookieStorePathOverride
	openfluxCookieStorePathOverride = storePath
	defer func() { openfluxCookieStorePathOverride = prev }()

	dial, stopExit := openfluxTestExit(t, openfluxTestSecret)
	defer stopExit()
	cfg := OpenFluxConfig{
		URL: openfluxTestDirectLink(t, dial),
		Cookies: map[string]string{
			"direct":  "Session_id=seed-42; yandex_gid=221",
			"nope":    "",        // неизвестный/пустой — скип с логом
			"direct2": "garbage", // имя не из спеков — скип
		},
	}
	cfgJSON, err := json.Marshal(cfg)
	if err != nil {
		t.Fatalf("marshal config: %v", err)
	}
	if _, err := openfluxStart(string(cfgJSON)); err != nil {
		t.Fatalf("openfluxStart: %v", err)
	}
	defer openfluxStop()
	openfluxWaitState(t, ofStateConnected, 15*time.Second)

	// jar в store-файле
	store, err := transport.NewCookieStore(storePath)
	if err != nil {
		t.Fatalf("NewCookieStore: %v", err)
	}
	openfluxMu.Lock()
	a := openfluxA
	openfluxMu.Unlock()
	a.mu.Lock()
	key := a.carrierKeys["direct"]
	a.mu.Unlock()
	jar := store.Load(key)
	if jar == nil || jar["Session_id"] != "seed-42" || jar["yandex_gid"] != "221" {
		t.Fatalf("seed jar = %v (key %q)", jar, key)
	}

	// носитель получил cookies при build'е (hasCookies) + факт в логе
	a.mu.Lock()
	has := a.carriers["direct"].HasCookies
	a.mu.Unlock()
	if !has {
		t.Fatal("seeded carrier has no hasCookies flag")
	}
	logBlob := string(openfluxLogJSON(0))
	if !strings.Contains(logBlob, "seed cookies saved (2 cookies)") {
		t.Fatalf("log has no seed event: %s", logBlob)
	}
	// redaction: значения не в логе/статусе
	if strings.Contains(logBlob, "seed-42") || strings.Contains(string(openfluxStatusJSON()), "seed-42") {
		t.Fatal("seed cookie value leaked")
	}
	// неизвестный — скип с логом
	if !strings.Contains(logBlob, "seed cookies skipped") {
		t.Fatalf("log has no skip event: %s", logBlob)
	}

	// рестарт: seed не задан, но store жив — hasCookies у нового адаптера
	openfluxStop()
	cfg.Cookies = nil
	cfgJSON, _ = json.Marshal(cfg)
	if _, err := openfluxStart(string(cfgJSON)); err != nil {
		t.Fatalf("openfluxStart (restart): %v", err)
	}
	defer openfluxStop()
	openfluxWaitState(t, ofStateConnected, 15*time.Second)
	openfluxMu.Lock()
	a = openfluxA
	openfluxMu.Unlock()
	a.mu.Lock()
	has = a.carriers["direct"].HasCookies
	a.mu.Unlock()
	if !has {
		t.Fatal("hasCookies lost after restart (store must survive)")
	}
}

// TestOpenFluxReserveReasonNoActive: без активного — «резерв» без пустых
// скобок; с активным — «резерв: активен X».
func TestOpenFluxReserveReasonNoActive(t *testing.T) {
	if got := openfluxReserveReason(""); got != "резерв" {
		t.Fatalf("reason(empty) = %q, want %q", got, "резерв")
	}
	if got := openfluxReserveReason("direct"); got != "резерв: активен direct" {
		t.Fatalf("reason(direct) = %q", got)
	}
	// статус с полностью запаркованными носителями (активного нет): в JSON
	// нет «активен » с пустым именем
	openfluxMu.Lock()
	a := &openfluxAdapter{
		carrierOrder: []string{"vyandex"},
		carriers: map[string]*openfluxCarrierStatus{
			"vyandex": {Name: "vyandex", State: ofCarrierReserve, Error: "резерв"},
		},
		secret: openfluxTestSecret,
	}
	openfluxA = a
	openfluxMu.Unlock()
	defer func() {
		openfluxMu.Lock()
		openfluxA = nil
		openfluxMu.Unlock()
	}()
	blob := string(openfluxStatusJSON())
	if strings.Contains(blob, "резерв: активен ") && !strings.Contains(blob, "direct") {
		t.Fatalf("status has dangling active name: %s", blob)
	}
}

// TestOpenFluxLazySpecSurvivesActivation: ленивый резерв при активации
// строит raw с ПОЛНЫМ спеком ссылки (тип/URL/params) — шов фабрики
// registry фиксирует аргументы build'а и recreate.
func TestOpenFluxLazySpecSurvivesActivation(t *testing.T) {
	openfluxCookieStorePathOverride = filepath.Join(t.TempDir(), "cookies.json")
	dial, stopExit := openfluxTestExit(t, openfluxTestSecret)
	defer stopExit()

	const boardsURL = "https://boards.yandex.ru/dash/testdash123"
	link, err := share.Encode(share.Config{
		Negotiate: true,
		Secret:    openfluxTestSecret,
		Context:   transport.ContextPlaceholder,
		Transports: []share.Transport{
			{Type: "direct", Dial: dial, Priority: 100},
			{Type: "boards", URL: boardsURL, Priority: 50},
		},
	})
	if err != nil {
		t.Fatalf("share.Encode: %v", err)
	}
	cfgJSON, err := json.Marshal(OpenFluxConfig{URL: link})
	if err != nil {
		t.Fatalf("marshal config: %v", err)
	}

	type call struct {
		typ, url string
		params   map[string]any
	}
	var mu sync.Mutex
	var calls []call
	prev := openfluxRegistryNewFn
	defer func() { openfluxRegistryNewFn = prev }()
	openfluxRegistryNewFn = func(typ, url string, params map[string]any, opts registry.Options) (transport.Transport, error) {
		// direct оставляем реальным (сессия должна подняться), спек
		// остальных фиксируем; raw — стаб
		if typ == "direct" {
			return registry.New(typ, url, params, opts)
		}
		mu.Lock()
		calls = append(calls, call{typ: typ, url: url, params: params})
		mu.Unlock()
		return newStubCarrier(nil), nil
	}

	if _, err := openfluxStart(string(cfgJSON)); err != nil {
		t.Fatalf("openfluxStart: %v", err)
	}
	defer openfluxStop()
	openfluxWaitState(t, ofStateConnected, 15*time.Second)

	// build: одна деривация спека boards (raw ленивого резерва)
	mu.Lock()
	buildCalls := append([]call(nil), calls...)
	mu.Unlock()
	if len(buildCalls) != 1 || buildCalls[0].typ != "boards" || buildCalls[0].url != boardsURL {
		t.Fatalf("build calls = %+v, want boards with URL", buildCalls)
	}

	// retry будит ленивый резерв: recreate зовёт фабрику с ТЕМ ЖЕ спеком
	if err := openfluxRetry("boards"); err != nil {
		t.Fatalf("openfluxRetry: %v", err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		mu.Lock()
		n := len(calls)
		mu.Unlock()
		if n >= 2 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("activation did not recreate raw: calls = %+v", calls)
		}
		time.Sleep(50 * time.Millisecond)
	}
	mu.Lock()
	got := calls[len(calls)-1]
	mu.Unlock()
	if got.typ != "boards" || got.url != boardsURL || got.params != nil {
		t.Fatalf("recreate call = %+v, want the full spec from the link (boards, %q, nil params)", got, boardsURL)
	}
}

// TestOpenFluxRetryGrace: ручной retry из резерва даёт grace — экономный
// цикл НЕ резервирует носителя, пока он поднимается; по истечении grace
// (не live) — резервирует обычной логикой.
func TestOpenFluxRetryGrace(t *testing.T) {
	prev := openfluxManualGrace
	defer func() { openfluxManualGrace = prev }()
	openfluxManualGrace = 3 * time.Second

	openfluxCookieStorePathOverride = filepath.Join(t.TempDir(), "cookies.json")
	dial, stopExit := openfluxTestExit(t, openfluxTestSecret)
	defer stopExit()
	cfgJSON, err := json.Marshal(OpenFluxConfig{URL: openfluxEconomyLink(t, dial)})
	if err != nil {
		t.Fatalf("marshal config: %v", err)
	}
	if _, err := openfluxStart(string(cfgJSON)); err != nil {
		t.Fatalf("openfluxStart: %v", err)
	}
	defer openfluxStop()
	openfluxWaitState(t, ofStateConnected, 15*time.Second)

	var a *openfluxAdapter
	deadline := time.Now().Add(5 * time.Second)
	for {
		openfluxMu.Lock()
		a = openfluxA
		openfluxMu.Unlock()
		a.mu.Lock()
		res := a.carriers["direct-2"].State
		a.mu.Unlock()
		if res == ofCarrierReserve {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("direct-2 not reserved: %q", res)
		}
		time.Sleep(50 * time.Millisecond)
	}

	// retry из резерва: будит с grace
	if err := openfluxRetry("direct-2"); err != nil {
		t.Fatalf("openfluxRetry: %v", err)
	}
	// grace: direct-2 (мёртвый, не live) НЕ резервируется 3 с
	time.Sleep(1500 * time.Millisecond) // середина grace
	a.mu.Lock()
	res, manual, graceLeft := a.carriers["direct-2"].State, a.manualWarm, a.manualGraceUntil
	a.mu.Unlock()
	if res == ofCarrierReserve {
		t.Fatal("carrier re-reserved DURING grace")
	}
	if manual != "direct-2" || graceLeft.IsZero() {
		t.Fatalf("manualWarm = %q graceUntil zero=%v", manual, graceLeft.IsZero())
	}

	// grace истёк, носитель не live — обычная логика резервит
	deadline = time.Now().Add(10 * time.Second)
	for {
		a.mu.Lock()
		res = a.carriers["direct-2"].State
		a.mu.Unlock()
		if res == ofCarrierReserve {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("carrier not re-reserved after grace: %q", res)
		}
		time.Sleep(50 * time.Millisecond)
	}
	if !strings.Contains(string(openfluxLogJSON(0)), "manual grace expired") {
		t.Fatalf("log has no grace-expired event: %s", openfluxLogJSON(0))
	}
}

// TestOpenFluxManualChoiceOverride: ручные выборы взаимно перебивают друг
// друга (единственный слот). Grace ставит ТОЛЬКО warm (⟳ retry): switch
// (/activate) — липкий, бессрочный, grace не трогает.
func TestOpenFluxManualChoiceOverride(t *testing.T) {
	openfluxMu.Lock()
	a := &openfluxAdapter{
		carrierOrder: []string{"boards", "avito"},
		carriers: map[string]*openfluxCarrierStatus{
			"boards": {Name: "boards", State: ofCarrierReserve},
			"avito":  {Name: "avito", State: ofCarrierReserve},
		},
		secret: openfluxTestSecret,
	}
	openfluxA = a
	openfluxMu.Unlock()
	defer func() {
		openfluxMu.Lock()
		openfluxA = nil
		openfluxMu.Unlock()
	}()

	// switch: цель + сброс «уже был активным»; grace НЕ ставится
	a.mu.Lock()
	a.setManualSwitchLocked("avito")
	switchTo, wasActive, warm, grace := a.manualSwitch, a.manualSwitchWasActive, a.manualWarm, a.manualGraceUntil
	a.mu.Unlock()
	if switchTo != "avito" || wasActive || warm != "" || !grace.IsZero() {
		t.Fatalf("switch: manualSwitch=%q wasActive=%v warm=%q graceZero=%v",
			switchTo, wasActive, warm, grace.IsZero())
	}

	// warm, потом switch: switch побеждает, warm снят; grace от warm НЕ тронут
	time.Sleep(20 * time.Millisecond)
	a.mu.Lock()
	a.setManualWarmLocked("boards")
	first := a.manualGraceUntil
	a.mu.Unlock()
	time.Sleep(20 * time.Millisecond)
	a.mu.Lock()
	a.setManualSwitchLocked("avito")
	warm, switchTo, second, wasActive := a.manualWarm, a.manualSwitch, a.manualGraceUntil, a.manualSwitchWasActive
	a.mu.Unlock()
	if warm != "" {
		t.Fatalf("manualWarm = %q, want cleared (last choice wins)", warm)
	}
	if switchTo != "avito" || wasActive {
		t.Fatalf("manualSwitch = %q wasActive=%v, want avito/не был активным", switchTo, wasActive)
	}
	if second != first {
		t.Fatalf("switch touched grace: %v != %v (грace — только warm)", second, first)
	}

	// switch, потом warm: warm побеждает, switch снят, grace обновлён
	time.Sleep(20 * time.Millisecond)
	a.mu.Lock()
	a.setManualWarmLocked("boards")
	warm, switchTo, third, wasActive := a.manualWarm, a.manualSwitch, a.manualGraceUntil, a.manualSwitchWasActive
	a.mu.Unlock()
	if switchTo != "" {
		t.Fatalf("manualSwitch = %q, want cleared (last choice wins)", switchTo)
	}
	if warm != "boards" || wasActive {
		t.Fatalf("manualWarm = %q wasActive=%v, want boards/не был активным", warm, wasActive)
	}
	if !third.After(first) {
		t.Fatalf("warm grace not refreshed: %v <= %v", third, first)
	}
}

// openfluxStickyEnv — ручной адаптер с РЕАЛЬНОЙ сессией и настоящим
// watchLoop: direct — живой loopback-exit (приоритет 100), boards (80) и
// spare (110, стартует запаркованным) — controllable-стабы: live махается
// setConnected, парковка — openfluxParkWrap. Экономика крутится боевым
// кодом; глобальный openfluxA подменяется (для openfluxActivate/логов).
type openfluxStickyEnv struct {
	a      *openfluxAdapter
	inst   *openfluxInstance
	boards *stubCarrierTransport
	spare  *stubCarrierTransport
	stop   func()
}

func openfluxNewStickyEnv(t *testing.T) *openfluxStickyEnv {
	t.Helper()
	dial, stopExit := openfluxTestExit(t, openfluxTestSecret)
	sess, err := transport.NewSession(transport.PeerParameters{
		Capabilities:  transport.CapabilityIPv4 | transport.CapabilityTCP | transport.CapabilityUDP,
		MaxPacketSize: transport.MaxNegotiatedPacket,
	}, false)
	if err != nil {
		stopExit()
		t.Fatalf("NewSession: %v", err)
	}
	raw, err := registry.New("direct", "", map[string]any{"dial": dial}, registry.Options{
		Base: transport.DefaultConfig(), LowMemory: true, StrictDirect: true,
	})
	if err != nil {
		stopExit()
		sess.Stop()
		t.Fatalf("registry.New: %v", err)
	}
	wDirect := &openfluxCarrierWrap{Transport: raw, name: "direct", typ: "direct",
		params: map[string]any{"dial": dial}, priority: 100, secret: openfluxTestSecret}
	boards := newStubCarrier(nil)
	wBoards := &openfluxCarrierWrap{Transport: boards, name: "boards", typ: "boards",
		priority: 80, secret: openfluxTestSecret}
	spare := newStubCarrier(nil)
	wSpare := &openfluxCarrierWrap{Transport: spare, name: "spare", typ: "spare",
		priority: 110, secret: openfluxTestSecret}
	if err := sess.AddTransport("direct", wDirect, openfluxTestSecret, transport.ContextPlaceholder, 100); err != nil {
		stopExit()
		sess.Stop()
		t.Fatalf("AddTransport: %v", err)
	}
	if err := sess.Start(); err != nil {
		stopExit()
		t.Fatalf("session start: %v", err)
	}

	a := &openfluxAdapter{
		state:         ofStateConnected,
		stateAt:       time.Now(),
		startedAt:     time.Now(),
		handshakeOK:   true,
		activeCarrier: "direct",
		carrierOrder:  []string{"direct", "boards", "spare"},
		carriers: map[string]*openfluxCarrierStatus{
			"direct": {Name: "direct", State: ofCarrierUp, DocStatus: ofDocOK},
			"boards": {Name: "boards", State: ofCarrierReserve},
			"spare":  {Name: "spare", State: ofCarrierReserve},
		},
		secret: openfluxTestSecret,
		stopCh: make(chan struct{}),
	}
	hooks := &openfluxBuildHooks{onCarrierStart: a.recordCarrierStart}
	wDirect.hooks, wBoards.hooks, wSpare.hooks = hooks, hooks, hooks
	inst := &openfluxInstance{sess: sess, secret: openfluxTestSecret,
		kdfContext: transport.ContextPlaceholder,
		carriers:   []*openfluxCarrierWrap{wDirect, wBoards, wSpare}}
	a.inst = inst

	openfluxMu.Lock()
	prev := openfluxA
	openfluxA = a
	openfluxMu.Unlock()

	env := &openfluxStickyEnv{a: a, inst: inst, boards: boards, spare: spare}
	env.stop = func() {
		close(a.stopCh)
		sess.Stop()
		stopExit()
		openfluxMu.Lock()
		openfluxA = prev
		openfluxMu.Unlock()
	}
	return env
}

// startWatch — запуск экономного цикла. Вызывается ПОСЛЕ ручной
// настройки поля (manual-цель до первого тика не резервируется —
// unreserve на зарезервированном wrap свайпнул бы raw, и контроль
// stub.up потерялся бы).
func (e *openfluxStickyEnv) startWatch() {
	go e.a.watchLoop(e.inst)
}

// waitCarrier — ждём условие по полям адаптера под a.mu.
func (e *openfluxStickyEnv) waitCarrier(t *testing.T, timeout time.Duration, check func(a *openfluxAdapter) string) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for {
		e.a.mu.Lock()
		problem := check(e.a)
		e.a.mu.Unlock()
		if problem == "" {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s\nlog: %s", problem, openfluxLogJSON(0))
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// waitLog — ждём подстроку в events-логе.
func (e *openfluxStickyEnv) waitLog(t *testing.T, sub string, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for {
		if strings.Contains(string(openfluxLogJSON(0)), sub) {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("log has no %q: %s", sub, openfluxLogJSON(0))
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// TestOpenFluxManualSticky: липкий ручной выбор (/activate) — держится
// БЕССРОЧНО: моргание цели → failover временно уводит трафик, но выбор
// сохраняется; цель ожила → возврат («switched back to manual choice»).
// Эконом-приоритет цель не трогает. Снимается: парковка цели ошибкой,
// другой ручной выбор, рестарт адаптера.
func TestOpenFluxManualSticky(t *testing.T) {
	prev := openfluxFailoverTimeout
	defer func() { openfluxFailoverTimeout = prev }()
	openfluxFailoverTimeout = 300 * time.Millisecond

	env := openfluxNewStickyEnv(t)
	defer env.stop()
	// spare запаркован до конца сценария: не кандидат failover'а
	// (его приоритет 110 выше direct) — проверяем возврат именно на direct
	spareW := env.inst.findCarrier("spare")
	openfluxParkWrap(spareW, "parked for test")

	// sticky-выбор boards (live) ДО первого тика → переключение на неё
	env.boards.setConnected(true)
	env.a.mu.Lock()
	env.a.setManualSwitchLocked("boards")
	env.a.mu.Unlock()
	env.startWatch()
	env.waitLog(t, "switched active: direct ", 5*time.Second)
	env.waitCarrier(t, 5*time.Second, func(a *openfluxAdapter) string {
		if a.activeCarrier != "boards" {
			return "active = " + a.activeCarrier + ", want boards"
		}
		if a.manualSwitch != "boards" || !a.manualSwitchWasActive {
			return "manual choice lost after switch"
		}
		return ""
	})

	// boards моргнула: dead-таймаут → failover на direct; выбор НЕ снят
	env.boards.setConnected(false)
	env.waitLog(t, "failover: boards dead, activating direct", 10*time.Second)
	env.waitCarrier(t, 5*time.Second, func(a *openfluxAdapter) string {
		if a.activeCarrier != "direct" {
			return "active = " + a.activeCarrier + ", want direct (failover)"
		}
		if a.manualSwitch != "boards" {
			return "sticky manualSwitch cleared by failover: " + a.manualSwitch
		}
		return ""
	})

	// boards ожила → возврат на неё с событием
	env.boards.setConnected(true)
	env.waitLog(t, "switched back to manual choice boards", 5*time.Second)
	env.waitCarrier(t, 5*time.Second, func(a *openfluxAdapter) string {
		if a.activeCarrier != "boards" {
			return "active = " + a.activeCarrier + ", want boards (switched back)"
		}
		return ""
	})

	// эконом-апгрейд подавлен: spare (110 > 80) live, но ручная цель
	// неприкосновенна — активным остаётся boards
	spareW.unpark()
	env.spare.setConnected(true)
	time.Sleep(900 * time.Millisecond) // 3+ тика экономики
	env.a.mu.Lock()
	active, manual := env.a.activeCarrier, env.a.manualSwitch
	env.a.mu.Unlock()
	if active != "boards" || manual != "boards" {
		t.Fatalf("economy upgraded over manual choice: active=%q manual=%q\nlog: %s", active, manual, openfluxLogJSON(0))
	}
	if strings.Contains(string(openfluxLogJSON(0)), "economy: spare live with higher priority") {
		t.Fatalf("economy upgraded live spare over sticky manual choice: %s", openfluxLogJSON(0))
	}

	// парковка цели (она активна) → откат к авто + failover на direct
	env.spare.setConnected(false)
	openfluxParkWrap(spareW, "parked for test")
	openfluxParkWrap(env.inst.findCarrier("boards"), "auth: yandex docs: captcha required")
	env.waitLog(t, "failover: boards parked, activating direct", 5*time.Second)
	env.waitCarrier(t, 5*time.Second, func(a *openfluxAdapter) string {
		if a.activeCarrier != "direct" {
			return "active = " + a.activeCarrier + ", want direct (parked failover)"
		}
		if a.manualSwitch != "" || a.manualSwitchWasActive {
			return "manual choice not rolled back on park"
		}
		return ""
	})

	// откат и по неактивной запаркованной цели: выбор снимается сразу
	env.a.mu.Lock()
	env.a.setManualSwitchLocked("spare")
	env.a.mu.Unlock()
	env.waitLog(t, "manual activate aborted: carrier parked", 5*time.Second)
	env.waitCarrier(t, 5*time.Second, func(a *openfluxAdapter) string {
		if a.manualSwitch != "" {
			return "manualSwitch = " + a.manualSwitch + ", want cleared on parked target"
		}
		return ""
	})
}

// TestOpenFluxUpCarrierErrorCleared: носитель ЖИВ (c.up) — в статусе нет
// ошибки: фоновая неудачная попытка Start уже-подключённого носителя
// пишет error ПОСЛЕ up, watchLoop чистит её КАЖДЫЙ тик. Причина остаётся
// в LastError (json:"-": не для UI) — для /activate-таймаута.
func TestOpenFluxUpCarrierErrorCleared(t *testing.T) {
	env := openfluxNewStickyEnv(t)
	defer env.stop()

	// boards — активный и live (цель до первого тика)
	env.boards.setConnected(true)
	env.a.mu.Lock()
	env.a.setManualSwitchLocked("boards")
	env.a.mu.Unlock()
	env.startWatch()
	env.waitCarrier(t, 5*time.Second, func(a *openfluxAdapter) string {
		if a.activeCarrier != "boards" {
			return "active = " + a.activeCarrier + ", want boards"
		}
		if cs := a.carriers["boards"]; cs.State != ofCarrierUp {
			return "boards state = " + cs.State + ", want up"
		}
		return ""
	})

	// фоновая попытка не удалась (уже-up носитель): ошибка легла в статус
	env.a.recordCarrierStart("boards", errors.New("auth: yandex docs: HTTP 404 board gone"))
	env.a.mu.Lock()
	csErr, csState := env.a.carriers["boards"].Error, env.a.carriers["boards"].State
	env.a.mu.Unlock()
	if csErr == "" || csState != ofCarrierFailed {
		t.Fatalf("after failed start: error=%q state=%q, want записана/failed", csErr, csState)
	}

	// следующий тик watchLoop: up ⇒ ошибка очищена, причина — в LastError
	env.waitCarrier(t, 5*time.Second, func(a *openfluxAdapter) string {
		cs := a.carriers["boards"]
		if cs.State != ofCarrierUp {
			return "boards state = " + cs.State + ", want up"
		}
		if cs.Error != "" || cs.ErrorType != "" {
			return "up carrier keeps error: " + cs.Error
		}
		if !strings.Contains(cs.LastError, "HTTP 404") {
			return "LastError lost: " + cs.LastError
		}
		return ""
	})
	// LastError не утекает в UI-статус
	if bytes.Contains(openfluxStatusJSON(), []byte("LastError")) {
		t.Fatalf("LastError leaked into status json: %s", openfluxStatusJSON())
	}
}

// TestOpenFluxManualSwitchDegradedRollback: страховка «нет интернета» —
// после ручного переключения (рестарт на цели, established) цель умирает
// (гасим exit), состояние degraded держится дольше
// openfluxManualNoTrafficTimeout — автоматический откат: выбор снят,
// рестарт в авто-режиме, событие «manual switch rolled back: no traffic».
func TestOpenFluxManualSwitchDegradedRollback(t *testing.T) {
	prevTimeout := openfluxActivateTimeout
	defer func() { openfluxActivateTimeout = prevTimeout }()
	openfluxActivateTimeout = 15 * time.Second
	prevNoTraffic := openfluxManualNoTrafficTimeout
	defer func() { openfluxManualNoTrafficTimeout = prevNoTraffic }()
	openfluxManualNoTrafficTimeout = 1 * time.Second

	openfluxCookieStorePathOverride = filepath.Join(t.TempDir(), "cookies.json")
	dial, stopExit := openfluxTestExit(t, openfluxTestSecret)
	link, err := share.Encode(share.Config{
		Negotiate: true,
		Secret:    openfluxTestSecret,
		Transports: []share.Transport{
			{Type: "direct", Dial: dial, Priority: 100},
			{Type: "direct", Dial: dial, Priority: 50},
		},
	})
	if err != nil {
		t.Fatalf("share.Encode: %v", err)
	}
	cfgJSON, err := json.Marshal(OpenFluxConfig{URL: link})
	if err != nil {
		t.Fatalf("marshal config: %v", err)
	}
	if _, err := openfluxStart(string(cfgJSON)); err != nil {
		t.Fatalf("openfluxStart: %v", err)
	}
	defer openfluxStop()
	openfluxWaitState(t, ofStateConnected, 15*time.Second)

	// ручное переключение на direct-2 — сессия поднята на цели
	if err := openfluxActivate("direct-2"); err != nil {
		t.Fatalf("openfluxActivate: %v", err)
	}
	deadline := time.Now().Add(30 * time.Second)
	for {
		openfluxMu.Lock()
		a := openfluxA
		openfluxMu.Unlock()
		a.mu.Lock()
		manual, handshakeOK := a.manualSwitch, a.handshakeOK
		a.mu.Unlock()
		if manual == "direct-2" && handshakeOK {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("manual switch not established: manual=%q\nlog: %s", manual, openfluxLogJSON(0))
		}
		time.Sleep(50 * time.Millisecond)
	}

	// гасим exit: цель умирает, сессия без live → degraded → откат
	// (после established — фаза 2 watchdog'а активна)
	deadline = time.Now().Add(15 * time.Second)
	for {
		if strings.Contains(string(openfluxLogJSON(0)), "manual switch established: direct-2") {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("manual switch not established (log): %s", openfluxLogJSON(0))
		}
		time.Sleep(50 * time.Millisecond)
	}
	stopExit()
	deadline = time.Now().Add(30 * time.Second)
	for {
		if strings.Contains(string(openfluxLogJSON(0)), "manual switch rolled back: no traffic") {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("no rollback event: %s", openfluxLogJSON(0))
		}
		time.Sleep(50 * time.Millisecond)
	}
	// выбор снят (в текущем или откатном адаптере — глобально)
	deadline = time.Now().Add(30 * time.Second)
	for {
		openfluxMu.Lock()
		a := openfluxA
		openfluxMu.Unlock()
		a.mu.Lock()
		manual := a.manualSwitch
		a.mu.Unlock()
		if manual == "" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("manualSwitch not rolled back: %q\nlog: %s", manual, openfluxLogJSON(0))
		}
		time.Sleep(50 * time.Millisecond)
	}

	// дренаж отката-рестарта (exit мёртв: откатный адаптер строится/
	// падает асинхронно — не должен дособраться после стопа теста и
	// утечь «already running»): дождаться завершения рестарта
	// (openfluxRestartInFlight держится гороутиной весь build), погасить
	// всё и убедиться, что сессии нет
	time.Sleep(300 * time.Millisecond)
	deadline = time.Now().Add(30 * time.Second)
	for {
		openfluxRestartMu.Lock()
		inFlight := openfluxRestartInFlight
		openfluxRestartMu.Unlock()
		if !inFlight {
			break
		}
		if time.Now().After(deadline) {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	openfluxStop()
	openfluxMu.Lock()
	a := openfluxA
	openfluxMu.Unlock()
	if a != nil {
		a.mu.Lock()
		inst := a.inst
		a.mu.Unlock()
		if inst != nil {
			t.Fatalf("session still up after rollback drain: state=%s", openfluxAdapterState())
		}
	}
}

// statusCarrierEntry — запись носителя из openfluxStatusJSON.
func statusCarrierEntry(t *testing.T, name string) map[string]any {
	t.Helper()
	var st struct {
		Carriers []map[string]any `json:"carriers"`
	}
	if err := json.Unmarshal(openfluxStatusJSON(), &st); err != nil {
		t.Fatalf("status json: %v", err)
	}
	for _, c := range st.Carriers {
		if c["name"] == name {
			return c
		}
	}
	t.Fatalf("carrier %q not in status: %s", name, openfluxStatusJSON())
	return nil
}

// TestOpenFluxStatusUpMasksError: носитель с state=up («работает») не
// показывает ошибку — маска по ТОМУ ЖЕ признаку, что и отображаемый
// state (c.State==up, единый источник): flappy-носитель структурно не
// даст «работает»+красное. Внутренние поля не мутируются; не-up —
// ошибка видна.
func TestOpenFluxStatusUpMasksError(t *testing.T) {
	openfluxMu.Lock()
	a := &openfluxAdapter{
		carrierOrder: []string{"boards", "avito"},
		carriers: map[string]*openfluxCarrierStatus{
			// «работает» + грязная ошибка (гонка: ошибка легла после тика)
			"boards": {Name: "boards", State: ofCarrierUp, DocStatus: ofDocUnavailable,
				Error: "auth: yandex docs: HTTP 404 board gone", ErrorType: "missing"},
			// не-up — ошибка показывается
			"avito": {Name: "avito", State: ofCarrierFailed, DocStatus: ofDocUnavailable,
				Error: "auth: yandex docs: HTTP 404 board gone", ErrorType: "missing"},
		},
		secret: openfluxTestSecret,
	}
	openfluxA = a
	openfluxMu.Unlock()
	defer func() {
		openfluxMu.Lock()
		openfluxA = nil
		openfluxMu.Unlock()
	}()

	boards := statusCarrierEntry(t, "boards")
	if boards["error"] != "" {
		t.Errorf("up carrier shows error %q, want empty", boards["error"])
	}
	if _, present := boards["errorType"]; present {
		t.Errorf("up carrier shows errorType %v, want absent", boards["errorType"])
	}
	if boards["state"] != ofCarrierUp {
		t.Errorf("up carrier state = %v, want up", boards["state"])
	}
	if boards["docStatus"] != ofDocOK {
		t.Errorf("up carrier docStatus = %v, want ok", boards["docStatus"])
	}
	// внутренние поля не мутированы (watchLoop/LastError видят правду)
	a.mu.Lock()
	errAfter, errTypeAfter := a.carriers["boards"].Error, a.carriers["boards"].ErrorType
	a.mu.Unlock()
	if errAfter == "" || errTypeAfter == "" {
		t.Errorf("status build mutated internal state: error=%q errorType=%q", errAfter, errTypeAfter)
	}

	// не-up носитель — ошибка как была
	avito := statusCarrierEntry(t, "avito")
	if !strings.Contains(fmt.Sprint(avito["error"]), "HTTP 404") {
		t.Errorf("down carrier error = %v, want с причиной", avito["error"])
	}
	if avito["state"] != ofCarrierFailed {
		t.Errorf("down carrier state = %v, want failed", avito["state"])
	}
}

// TestOpenFluxStatusManualCarrier: session.manualCarrier — липкий ручной
// выбор (/openflux/activate = рестарт сессии на цели): пусто до выбора,
// имя после рестарта, снова пусто после отката (парковка цели).
func TestOpenFluxStatusManualCarrier(t *testing.T) {
	prev := openfluxActivateTimeout
	defer func() { openfluxActivateTimeout = prev }()
	openfluxActivateTimeout = 15 * time.Second

	openfluxCookieStorePathOverride = filepath.Join(t.TempDir(), "cookies.json")
	dial, stopExit := openfluxTestExit(t, openfluxTestSecret)
	defer stopExit()
	link, err := share.Encode(share.Config{
		Negotiate: true,
		Secret:    openfluxTestSecret,
		Transports: []share.Transport{
			{Type: "direct", Dial: dial, Priority: 100},
			{Type: "direct", Dial: dial, Priority: 50},
		},
	})
	if err != nil {
		t.Fatalf("share.Encode: %v", err)
	}
	cfgJSON, err := json.Marshal(OpenFluxConfig{URL: link})
	if err != nil {
		t.Fatalf("marshal config: %v", err)
	}
	if _, err := openfluxStart(string(cfgJSON)); err != nil {
		t.Fatalf("openfluxStart: %v", err)
	}
	defer openfluxStop()
	openfluxWaitState(t, ofStateConnected, 15*time.Second)

	statusManual := func() string {
		t.Helper()
		var st struct {
			Session struct {
				ManualCarrier string `json:"manualCarrier"`
			} `json:"session"`
		}
		if err := json.Unmarshal(openfluxStatusJSON(), &st); err != nil {
			t.Fatalf("status json: %v", err)
		}
		return st.Session.ManualCarrier
	}

	// до выбора — пусто (поле есть)
	if got := statusManual(); got != "" {
		t.Fatalf("manualCarrier before activate = %q, want empty", got)
	}

	// /openflux/activate — рестарт на цели, выбор восстановлен в новом
	// адаптере и виден в статусе
	if err := openfluxActivate("direct-2"); err != nil {
		t.Fatalf("openfluxActivate: %v", err)
	}
	deadline := time.Now().Add(30 * time.Second)
	for {
		if got := statusManual(); got == "direct-2" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("manualCarrier after activate = %q, want direct-2\nlog: %s", statusManual(), openfluxLogJSON(0))
		}
		time.Sleep(50 * time.Millisecond)
	}

	// парковка цели (она активна) → откат к авто (failover на direct),
	// manualCarrier снова пуст
	openfluxMu.Lock()
	a := openfluxA
	openfluxMu.Unlock()
	openfluxParkWrap(a.instSnapshot().findCarrier("direct-2"), "auth: yandex docs: captcha required")
	deadline = time.Now().Add(10 * time.Second)
	for {
		if got := statusManual(); got == "" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("manualCarrier not cleared after abort: %q\nlog: %s", statusManual(), openfluxLogJSON(0))
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// TestOpenFluxActivateRetryRejectedLog: отказы POST /openflux/activate и
// /openflux/retry (400: не найден/запаркован/не запущен) оставляют след в
// events-логе — «activate rejected: …» / «retry rejected: …».
func TestOpenFluxActivateRetryRejectedLog(t *testing.T) {
	env := openfluxNewStickyEnv(t)
	defer env.stop()

	// activate: неизвестный носитель
	if err := openfluxActivate("nope"); err == nil {
		t.Fatal("activate unknown carrier accepted")
	}
	env.waitLog(t, `activate rejected: carrier \"nope\" not found`, 5*time.Second)

	// activate: запаркованная цель (причина в событии)
	openfluxParkWrap(env.inst.findCarrier("spare"), "auth: yandex docs: captcha required")
	if err := openfluxActivate("spare"); err == nil {
		t.Fatal("activate parked carrier accepted")
	}
	env.waitLog(t, "activate rejected: carrier ", 5*time.Second)
	env.waitLog(t, "is parked", 5*time.Second)

	// retry: неизвестный носитель
	if err := openfluxRetry("nope"); err == nil {
		t.Fatal("retry unknown carrier accepted")
	}
	env.waitLog(t, `retry rejected: carrier \"nope\" not found`, 5*time.Second)
}

// TestOpenFluxRetryHandlerFastUnderHeavyBuild: POST-хендлеры не блокируются
// рестартом — build (тяжёлая фабрика, scrypt+GC ~секунды) больше не держит
// openfluxMu, retry отвечает мгновенно.
func TestOpenFluxRetryHandlerFastUnderHeavyBuild(t *testing.T) {
	prevGrace := openfluxManualGrace
	defer func() { openfluxManualGrace = prevGrace }()
	openfluxManualGrace = 10 * time.Second
	openfluxCookieStorePathOverride = filepath.Join(t.TempDir(), "cookies.json")

	// тяжёлая фабрика: каждый raw строится 300 мс (как scrypt+GC)
	prev := openfluxRegistryNewFn
	defer func() { openfluxRegistryNewFn = prev }()
	openfluxRegistryNewFn = func(typ, url string, params map[string]any, opts registry.Options) (transport.Transport, error) {
		if typ == "direct" {
			time.Sleep(300 * time.Millisecond)
			return registry.New(typ, url, params, opts)
		}
		time.Sleep(300 * time.Millisecond)
		return newStubCarrier(nil), nil
	}

	dial, stopExit := openfluxTestExit(t, openfluxTestSecret)
	defer stopExit()
	link, err := share.Encode(share.Config{
		Negotiate: true,
		Secret:    openfluxTestSecret,
		Transports: []share.Transport{
			{Type: "direct", Dial: dial, Priority: 100},
			{Type: "direct", Dial: "127.0.0.1:1", Priority: 50},
		},
	})
	if err != nil {
		t.Fatalf("share.Encode: %v", err)
	}
	cfgJSON, err := json.Marshal(OpenFluxConfig{URL: link})
	if err != nil {
		t.Fatalf("marshal config: %v", err)
	}

	// первый старт
	if _, err := openfluxStart(string(cfgJSON)); err != nil {
		t.Fatalf("openfluxStart: %v", err)
	}
	openfluxWaitState(t, ofStateConnected, 15*time.Second)

	// рестарт в фоне (build ~секунда с тяжёлой фабрикой): во время него
	// retry обязан ответить быстро (< 500 мс; раньше openfluxMu держался
	// весь build — хендлер ждал секунды)
	openfluxMu.Lock()
	a := openfluxA
	openfluxMu.Unlock()
	a.mu.Lock()
	a.state = ofStateParked
	a.mu.Unlock()
	go a.restartAdapter()

	time.Sleep(50 * time.Millisecond) // рестарт вошёл в build
	start := time.Now()
	err = openfluxRetry("")
	elapsed := time.Since(start)
	if err != nil && !strings.Contains(err.Error(), "not running") {
		// допустимо: рестарт уже снёс адаптер — но БЫСТРО, без блокировки
		t.Fatalf("openfluxRetry error: %v", err)
	}
	if elapsed > 500*time.Millisecond {
		t.Fatalf("openfluxRetry blocked for %v (want < 500ms) during heavy build", elapsed)
	}
	// ждём завершения рестарта, чистим
	openfluxWaitState(t, ofStateConnected, 25*time.Second)
	openfluxStop()
}

// TestOpenFluxBackgroundActivationCompletes: хендлер вернулся мгновенно,
// фоновая активация реально происходит (тяжёлая фабрика — событие
// activated приходит позже).
func TestOpenFluxBackgroundActivationCompletes(t *testing.T) {
	prevGrace := openfluxManualGrace
	defer func() { openfluxManualGrace = prevGrace }()
	openfluxManualGrace = 10 * time.Second
	openfluxCookieStorePathOverride = filepath.Join(t.TempDir(), "cookies.json")

	prev := openfluxRegistryNewFn
	defer func() { openfluxRegistryNewFn = prev }()
	var mu sync.Mutex
	var boardsCalls int
	openfluxRegistryNewFn = func(typ, url string, params map[string]any, opts registry.Options) (transport.Transport, error) {
		if typ == "direct" {
			return registry.New(typ, url, params, opts)
		}
		time.Sleep(200 * time.Millisecond) // тяжёлая деривация raw
		mu.Lock()
		boardsCalls++
		mu.Unlock()
		return newStubCarrier(nil), nil
	}

	dial, stopExit := openfluxTestExit(t, openfluxTestSecret)
	defer stopExit()
	link, err := share.Encode(share.Config{
		Negotiate: true,
		Secret:    openfluxTestSecret,
		Context:   transport.ContextPlaceholder,
		Transports: []share.Transport{
			{Type: "direct", Dial: dial, Priority: 100},
			{Type: "boards", URL: "https://boards.example/d", Priority: 50},
		},
	})
	if err != nil {
		t.Fatalf("share.Encode: %v", err)
	}
	cfgJSON, err := json.Marshal(OpenFluxConfig{URL: link})
	if err != nil {
		t.Fatalf("marshal config: %v", err)
	}
	if _, err := openfluxStart(string(cfgJSON)); err != nil {
		t.Fatalf("openfluxStart: %v", err)
	}
	defer openfluxStop()
	openfluxWaitState(t, ofStateConnected, 15*time.Second)

	// retry: хендлер мгновенно, активация — в фоне
	start := time.Now()
	if err := openfluxRetry("boards"); err != nil {
		t.Fatalf("openfluxRetry: %v", err)
	}
	if el := time.Since(start); el > 100*time.Millisecond {
		t.Fatalf("retry handler took %v (want < 100ms)", el)
	}
	// фоновая активация завершилась: событие + второй вызов фабрики
	deadline := time.Now().Add(10 * time.Second)
	for {
		if strings.Contains(string(openfluxLogJSON(0)), "activated (manual retry)") {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("background activation did not complete: %s", openfluxLogJSON(0))
		}
		time.Sleep(50 * time.Millisecond)
	}
	mu.Lock()
	calls := boardsCalls
	mu.Unlock()
	if calls < 2 {
		t.Fatalf("factory calls = %d, want >=2 (build + activation)", calls)
	}
}

// TestOpenFluxReserveNoEmptyParens: у резервного носителя errorType не
// эмитится пустым — Swift не рисует «резерв: активен direct ()».
func TestOpenFluxReserveNoEmptyParens(t *testing.T) {
	openfluxCookieStorePathOverride = filepath.Join(t.TempDir(), "cookies.json")
	dial, stopExit := openfluxTestExit(t, openfluxTestSecret)
	defer stopExit()
	cfgJSON, err := json.Marshal(OpenFluxConfig{URL: openfluxEconomyLink(t, dial)})
	if err != nil {
		t.Fatalf("marshal config: %v", err)
	}
	if _, err := openfluxStart(string(cfgJSON)); err != nil {
		t.Fatalf("openfluxStart: %v", err)
	}
	defer openfluxStop()
	openfluxWaitState(t, ofStateConnected, 15*time.Second)

	deadline := time.Now().Add(5 * time.Second)
	for {
		blob := string(openfluxStatusJSON())
		if strings.Contains(blob, `"state":"reserve"`) {
			// ключа errorType у резервного (пустого) быть не должно —
			// Swift декодирует отсутствующее поле как nil и не рисует «()»
			if strings.Contains(blob, `"errorType":""`) {
				t.Fatalf("status emits empty errorType (Swift renders «()»): %s", blob)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("no reserve carrier in status: %s", blob)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// TestOpenFluxRetryWarmNoSwitch: ⟳ retry из резерва = «разбудить в тепло»:
// носитель поднялся (raw подключён — тот самый сигнал c.up, на котором
// работает переключение), но активный остался прежним: warm НЕ
// переключает (переключает только /activate через manualSwitch); в grace
// цель не резервируется; по истечении grace — обычная экономика (резерв).
// Нюанс exit-дизайна: второй direct-коннект одного клиента exit держит в
// adopt-ожидании (takeover только после 25с тишины первого) — raw
// подключён, но сессией не «слышится»; для семантики warm это неважно
// (переключение смотрит на c.up, не на heard).
func TestOpenFluxRetryWarmNoSwitch(t *testing.T) {
	prev := openfluxManualGrace
	defer func() { openfluxManualGrace = prev }()
	openfluxManualGrace = 8 * time.Second

	openfluxCookieStorePathOverride = filepath.Join(t.TempDir(), "cookies.json")
	// ОБА direct на живой exit: разбуженный direct-2 реально подключается
	dial, stopExit := openfluxTestExit(t, openfluxTestSecret)
	defer stopExit()
	link, err := share.Encode(share.Config{
		Negotiate: true,
		Secret:    openfluxTestSecret,
		Transports: []share.Transport{
			{Type: "direct", Dial: dial, Priority: 100},
			{Type: "direct", Dial: dial, Priority: 50},
		},
	})
	if err != nil {
		t.Fatalf("share.Encode: %v", err)
	}
	cfgJSON, err := json.Marshal(OpenFluxConfig{URL: link})
	if err != nil {
		t.Fatalf("marshal config: %v", err)
	}
	if _, err := openfluxStart(string(cfgJSON)); err != nil {
		t.Fatalf("openfluxStart: %v", err)
	}
	defer openfluxStop()
	openfluxWaitState(t, ofStateConnected, 15*time.Second)

	var a *openfluxAdapter
	deadline := time.Now().Add(5 * time.Second)
	for {
		openfluxMu.Lock()
		a = openfluxA
		openfluxMu.Unlock()
		a.mu.Lock()
		res := a.carriers["direct-2"].State
		a.mu.Unlock()
		if res == ofCarrierReserve {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("direct-2 not reserved: %q", res)
		}
		time.Sleep(50 * time.Millisecond)
	}

	// ⟳ retry по резервному — «в тепло»
	if err := openfluxRetry("direct-2"); err != nil {
		t.Fatalf("openfluxRetry: %v", err)
	}

	// носитель поднялся (raw подключён, c.up=true — ровно то условие, на
	// котором manualSwitch переключает) — но активный прежний: warm не
	// претендует на активность
	deadline = time.Now().Add(10 * time.Second)
	var rawUpSeen bool
	for {
		inst := a.instSnapshot()
		if inst == nil {
			t.Fatal("adapter instance gone")
		}
		w2 := inst.findCarrier("direct-2")
		rawUp := w2 != nil && w2.raw().IsConnected()
		a.mu.Lock()
		active, warm, switchTo := a.activeCarrier, a.manualWarm, a.manualSwitch
		a.mu.Unlock()
		if rawUp {
			rawUpSeen = true
			if active != "direct" {
				t.Fatalf("warm retry switched active: %q (want direct — no traffic shift)", active)
			}
			if switchTo != "" {
				t.Fatalf("manualSwitch set by warm retry: %q", switchTo)
			}
			if warm != "direct-2" {
				t.Fatalf("manualWarm = %q, want direct-2", warm)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("woken carrier raw not up: active=%q\nlog: %s", active, openfluxLogJSON(0))
		}
		time.Sleep(50 * time.Millisecond)
	}
	if !rawUpSeen {
		t.Fatal("woken carrier never connected")
	}
	// события переключения нет; c.up=true держится несколько тиков
	// экономики — переключение так и не произошло
	time.Sleep(1500 * time.Millisecond)
	a.mu.Lock()
	active := a.activeCarrier
	a.mu.Unlock()
	if active != "direct" {
		t.Fatalf("economy switched on warm carrier: %q", active)
	}
	if strings.Contains(string(openfluxLogJSON(0)), "switched active") {
		t.Fatalf("warm retry produced a switch event: %s", openfluxLogJSON(0))
	}

	// в grace носитель НЕ резервируется
	a.mu.Lock()
	st := a.carriers["direct-2"].State
	a.mu.Unlock()
	if st == ofCarrierReserve {
		t.Fatal("woken carrier re-reserved DURING grace")
	}

	// grace истёк (8с) — обычная экономика: не-активный → резерв
	deadline = time.Now().Add(10 * time.Second)
	for {
		a.mu.Lock()
		st = a.carriers["direct-2"].State
		a.mu.Unlock()
		if st == ofCarrierReserve {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("carrier not re-reserved after grace: %q", st)
		}
		time.Sleep(50 * time.Millisecond)
	}
	if !strings.Contains(string(openfluxLogJSON(0)), "manual grace expired") {
		t.Fatalf("log has no grace-expired event: %s", openfluxLogJSON(0))
	}

	// activate — ручное переключение = рестарт сессии на цели: выбор
	// восстановлен, цель активна
	if err := openfluxActivate("direct-2"); err != nil {
		t.Fatalf("openfluxActivate: %v", err)
	}
	deadline = time.Now().Add(30 * time.Second)
	for {
		openfluxMu.Lock()
		na := openfluxA
		openfluxMu.Unlock()
		na.mu.Lock()
		active, manual := na.activeCarrier, na.manualSwitch
		na.mu.Unlock()
		if active == "direct-2" && manual == "direct-2" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("activate did not restart on target: active=%q manual=%q\nlog: %s", active, manual, openfluxLogJSON(0))
		}
		time.Sleep(50 * time.Millisecond)
	}
	deadline = time.Now().Add(15 * time.Second)
	for {
		if strings.Contains(string(openfluxLogJSON(0)), "manual switch established: direct-2") {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("log has no manual-switch event after activate: %s", openfluxLogJSON(0))
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// openfluxTestExitFull — loopback-exit с L4-туннелем (как реальная нода):
// session (exit) + direct (listen) + TCPTunnel exit-mode — форвардит TCP
// из туннеля в интернет (в тестах — в локальный стаб).
func openfluxTestExitFull(t *testing.T, secret string) (dial string, stop func()) {
	t.Helper()

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("reserve port: %v", err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	_ = ln.Close()
	listen := net.JoinHostPort("127.0.0.1", strconv.Itoa(port))

	sess, err := transport.NewSession(transport.PeerParameters{
		Capabilities: transport.CapabilityIPv4 | transport.CapabilityTCP |
			transport.CapabilityUDP | transport.CapabilityICMPErrors,
		MaxPacketSize: transport.MaxNegotiatedPacket,
	}, true)
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	raw, err := registry.New("direct", "", map[string]any{"listen": listen}, registry.Options{
		Base:      transport.DefaultConfig(),
		IsExit:    true,
		LowMemory: true,
	})
	if err != nil {
		t.Fatalf("registry.New direct: %v", err)
	}
	if err := sess.AddTransport("direct", raw, secret, transport.ContextPlaceholder, 0); err != nil {
		t.Fatalf("AddTransport: %v", err)
	}
	if err := sess.Start(); err != nil {
		t.Fatalf("exit session start: %v", err)
	}
	// L4-выход: gVisor-стек поверх exit-сессии, TCP-форвардер диалит цели
	etun := tunnel.NewTCPTunnelMode(sess, true, tunnel.ExitModeL4)
	return listen, func() {
		etun.Close()
		_ = sess.Stop()
	}
}

// TestOpenFluxAuthProxy: remote-auth прокси поднимается при exitAuth,
// проксирует HTTP ЧЕРЕЗ туннель (запрос через прокси доходит до
// локального стаба через exit-ноду), статус captcha.proxy при
// scope=exit+connected, закрытие при stop.
func TestOpenFluxAuthProxy(t *testing.T) {
	openfluxCookieStorePathOverride = filepath.Join(t.TempDir(), "cookies.json")

	// HTTP-стаб «интернета» с адреса ноды. КлючИК: клиентский side-стек
	// диалит ЦЕЛЬ как обычный адрес — 127.0.0.1 gVisor считает loopback'ом
	// и заворачивает обратно (см. их сеттинг: реальные адреса), поэтому
	// стаб слушает на LAN-IP машины (exit диалит dst буквально).
	lanIP := openfluxTestLANIP(t)
	ln, err := net.Listen("tcp", net.JoinHostPort(lanIP, "0"))
	if err != nil {
		t.Fatalf("listen lan: %v", err)
	}
	target := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, "remote-auth-ok")
	}))
	target.Listener = ln
	target.Start()
	defer target.Close()

	dial, stopExit := openfluxTestExitFull(t, openfluxTestSecret)
	defer stopExit()
	cfgJSON, err := json.Marshal(OpenFluxConfig{URL: openfluxTestDirectLink(t, dial)})
	if err != nil {
		t.Fatalf("marshal config: %v", err)
	}
	if _, err := openfluxStart(string(cfgJSON)); err != nil {
		t.Fatalf("openfluxStart: %v", err)
	}
	defer openfluxStop()
	openfluxWaitState(t, ofStateConnected, 15*time.Second)

	openfluxMu.Lock()
	a := openfluxA
	openfluxMu.Unlock()

	// ДО события: status.captcha пуст, прокси не поднят
	if a.captchaStatusLocked(true) != nil {
		t.Fatal("captcha present without a remote auth event")
	}
	inst := a.instSnapshot()
	if got := inst.authProxy.snapshot(); got != "" {
		t.Fatalf("proxy warmed before exitAuth: %q", got)
	}

	// exitAuth (как пришёл бы от Manager.SetRemoteAuthNotifier)
	a.recordExitAuth("vyandex", "https://docs.yandex.ru/edit/d/x", "login")

	// прокси поднялся + статус captcha.proxy (scope=exit + connected)
	deadline := time.Now().Add(10 * time.Second)
	var proxyAddr string
	for {
		if st := a.captchaStatusLocked(true); st != nil && st.Proxy != "" {
			proxyAddr = st.Proxy
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("captcha.proxy not set: %+v", a.captchaStatusLocked(true))
		}
		time.Sleep(50 * time.Millisecond)
	}
	if !strings.HasPrefix(proxyAddr, "127.0.0.1:") {
		t.Fatalf("proxy addr = %q, want loopback", proxyAddr)
	}
	if !strings.Contains(string(openfluxStatusJSON()), `"proxy":"127.0.0.1:`) {
		t.Fatal("status JSON has no proxy field")
	}

	// HTTP GET через прокси: absolute-URI запрос идёт side-стеком через
	// туннель и выходит с ноды (стаб видит соединение)
	proxyURL, _ := url.Parse("http://" + proxyAddr)
	client := &http.Client{
		Timeout: 15 * time.Second,
		Transport: &http.Transport{
			Proxy: http.ProxyURL(proxyURL),
		},
	}
	resp, err := client.Get(target.URL)
	if err != nil {
		t.Fatalf("GET through auth proxy: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if string(body) != "remote-auth-ok" {
		t.Fatalf("proxy body = %q", body)
	}

	// CONNECT-путь (WebView использует CONNECT для https)
	conn, err := net.Dial("tcp", proxyAddr)
	if err != nil {
		t.Fatalf("dial proxy: %v", err)
	}
	_ = conn.SetDeadline(time.Now().Add(15 * time.Second))
	targetAddr := strings.TrimPrefix(target.URL, "http://")
	fmt.Fprintf(conn, "CONNECT %s HTTP/1.1\r\nHost: %s\r\n\r\n", targetAddr, targetAddr)
	br := bufio.NewReader(conn)
	reply, err := br.ReadString('\n')
	if err != nil {
		t.Fatalf("CONNECT reply: %v", err)
	}
	if !strings.Contains(reply, "200") {
		t.Fatalf("CONNECT reply = %q", reply)
	}
	_ = conn.Close()

	// stop: прокси погашен
	openfluxStop()
	if got := inst.authProxy.snapshot(); got != "" {
		t.Fatalf("proxy not closed on stop: %q", got)
	}
	if _, err := net.DialTimeout("tcp", proxyAddr, time.Second); err == nil {
		t.Fatal("proxy listener still accepting after stop")
	}
}

// openfluxTestLANIP — первый non-loopback IPv4 машины (UDP-трюк: пакет
// не шлётся, ядро лишь выбирает интерфейс/адрес).
func openfluxTestLANIP(t *testing.T) string {
	t.Helper()
	c, err := net.Dial("udp", "8.8.8.8:80")
	if err != nil {
		t.Fatalf("dial udp: %v", err)
	}
	defer c.Close()
	return c.LocalAddr().(*net.UDPAddr).IP.String()
}

// TestOpenFluxAuthProxyNotReady: без адаптера/сессии endpoint-хелпер
// возвращает ошибку (404 на HTTP).
func TestOpenFluxAuthProxyNotReady(t *testing.T) {
	if _, err := openfluxAuthProxyAddr(); err == nil {
		t.Fatal("auth proxy addr without adapter")
	}

	openfluxMu.Lock()
	a := &openfluxAdapter{
		state:    ofStateConnecting,
		stopCh:   make(chan struct{}),
		carriers: map[string]*openfluxCarrierStatus{},
	}
	openfluxA = a
	openfluxMu.Unlock()
	defer func() {
		openfluxMu.Lock()
		openfluxA = nil
		openfluxMu.Unlock()
	}()
	// инстанса нет → «adapter not running»
	if _, err := openfluxAuthProxyAddr(); err == nil {
		t.Fatal("auth proxy addr without instance")
	}

	// инстанс есть, сессия не connected → «session not connected»
	a.inst = &openfluxInstance{authProxy: &openfluxAuthProxy{}}
	if _, err := openfluxAuthProxyAddr(); err == nil || !strings.Contains(err.Error(), "not connected") {
		t.Fatalf("auth proxy addr without session: %v", err)
	}
}

// TestOpenFluxRestartRestartsXray: рестарт openflux-адаптера при
// РАБОТАЮЩЕМ Xray гасит инстанс ДО старта нового (SOCKS-порт адаптера
// меняется) — иначе отложенный старт падает «xray is already running» и
// VPN останавливается. Швы openfluxXrayStartFn/openfluxXrayStopInstanceFn
// пишут порядок вызовов; инстанс — настоящий (xrayRunning). Покрыто и
// ручное переключение, и откат-рестарт degraded-страховки.
func TestOpenFluxRestartRestartsXray(t *testing.T) {
	prevTimeout := openfluxActivateTimeout
	defer func() { openfluxActivateTimeout = prevTimeout }()
	openfluxActivateTimeout = 15 * time.Second
	prevStart, prevStop := openfluxXrayStartFn, openfluxXrayStopInstanceFn
	defer func() { openfluxXrayStartFn, openfluxXrayStopInstanceFn = prevStart, prevStop }()

	var mu sync.Mutex
	var order []string // stop-instance | start-xray — хронология
	openfluxXrayStartFn = func(cfg string) error {
		mu.Lock()
		order = append(order, "start-xray")
		n := len(order)
		mu.Unlock()
		// настоящий старт не делаем (tun-инбаунд недоступен в тесте) —
		// вместо него симулируем живой инстанс при ПЕРВОМ старте
		if n == 1 {
			return startXrayInternal(xrayLoopbackTestConfig(t))
		}
		return nil
	}
	openfluxXrayStopInstanceFn = func() {
		mu.Lock()
		order = append(order, "stop-instance")
		mu.Unlock()
		stopXrayInstanceOnly()
	}

	openfluxCookieStorePathOverride = filepath.Join(t.TempDir(), "cookies.json")
	dial, stopExit := openfluxTestExit(t, openfluxTestSecret)
	defer stopExit()
	link, err := share.Encode(share.Config{
		Negotiate: true,
		Secret:    openfluxTestSecret,
		Transports: []share.Transport{
			{Type: "direct", Dial: dial, Priority: 100},
			{Type: "direct", Dial: dial, Priority: 50},
		},
	})
	if err != nil {
		t.Fatalf("share.Encode: %v", err)
	}
	cfgJSON, err := json.Marshal(OpenFluxConfig{URL: link})
	if err != nil {
		t.Fatalf("marshal config: %v", err)
	}
	if _, err := openfluxStartEx(string(cfgJSON), nil, openfluxStartXrayWhenConnected); err != nil {
		t.Fatalf("openfluxStartEx: %v", err)
	}
	defer openfluxStop()
	defer stopXray()

	// первый старт Xray: настоящий инстанс работает (как на устройстве)
	deadline := time.Now().Add(15 * time.Second)
	for {
		mu.Lock()
		starts := countCalls(order, "start-xray")
		mu.Unlock()
		if starts == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("first xray start not observed: %v", order)
		}
		time.Sleep(20 * time.Millisecond)
	}
	if xrayRunning() != 1 {
		t.Fatalf("xrayRunning = %d, want 1 (инстанс должен реально работать)", xrayRunning())
	}

	// ручное переключение: рестарт адаптера при работающем Xray.
	// Таймаут degraded-страховки — ДО рестарта (watchdog нового адаптера
	// фиксирует его на входе)
	prevNoTraffic := openfluxManualNoTrafficTimeout
	defer func() { openfluxManualNoTrafficTimeout = prevNoTraffic }()
	openfluxManualNoTrafficTimeout = 500 * time.Millisecond
	if err := openfluxActivate("direct-2"); err != nil {
		t.Fatalf("openfluxActivate: %v", err)
	}
	deadline = time.Now().Add(30 * time.Second)
	for {
		openfluxMu.Lock()
		a := openfluxA
		openfluxMu.Unlock()
		a.mu.Lock()
		manual, state := a.manualSwitch, a.state
		a.mu.Unlock()
		if manual == "direct-2" && state == ofStateConnected {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("manual restart failed: manual=%q state=%s\nlog: %s", manual, openfluxAdapterState(), openfluxLogJSON(0))
		}
		time.Sleep(50 * time.Millisecond)
	}

	// порядок: stop-instance ПОСЛЕ activate и ДО второго start-xray;
	// двойного старта нет
	deadline = time.Now().Add(15 * time.Second)
	for {
		mu.Lock()
		starts := countCalls(order, "start-xray")
		mu.Unlock()
		if starts == 2 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("second xray start not observed: %v", order)
		}
		time.Sleep(20 * time.Millisecond)
	}
	mu.Lock()
	snapshot := append([]string(nil), order...)
	mu.Unlock()
	stopIdx := indexCall(snapshot, "stop-instance")
	if stopIdx < 0 {
		t.Fatalf("xray instance not stopped on adapter restart: %v", snapshot)
	}
	if stopIdx < 1 || snapshot[stopIdx-1] != "start-xray" || stopIdx+1 >= len(snapshot) || snapshot[stopIdx+1] != "start-xray" {
		t.Fatalf("call order wrong (want start,stop,start): %v", snapshot)
	}
	if st := openfluxAdapterState(); st != ofStateConnected {
		t.Fatalf("adapter state = %q, want connected (без «already running»)", st)
	}
	if n := countCalls(snapshot, "stop-instance"); n != 1 {
		t.Fatalf("stop-instance calls = %d, want 1: %v", n, snapshot)
	}

	// откат-рестарт degraded-страховки: тот же порядок — гасим инстанс
	// ДО возможного старта нового. Цель умирает (гасим exit) → degraded →
	// watchdog откатывает с рестартом в авто. Сначала established
	// (фаза 2 активна только после него)
	deadline = time.Now().Add(15 * time.Second)
	for {
		if strings.Contains(string(openfluxLogJSON(0)), "manual switch established: direct-2") {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("manual switch not established: %s", openfluxLogJSON(0))
		}
		time.Sleep(50 * time.Millisecond)
	}
	stopExit()
	deadline = time.Now().Add(30 * time.Second)
	for {
		mu.Lock()
		stops := countCalls(order, "stop-instance")
		mu.Unlock()
		if stops == 2 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("rollback restart did not stop xray: %v\nlog: %s", order, openfluxLogJSON(0))
		}
		time.Sleep(50 * time.Millisecond)
	}
	// откатный рестарт (exit мёртв — адаптер не поднимется, Xray не
	// стартует): ключевой инвариант — стоп был, двойного инстанса нет
	if xrayRunning() != 0 {
		t.Fatalf("xrayRunning = %d, want 0 (двойной инстанс недопустим)", xrayRunning())
	}

	// дренаж откат-рестарта (строится асинхронно на мёртвом exit — не
	// должен дособраться после стопа теста): ждать завершения, погасить
	time.Sleep(300 * time.Millisecond)
	deadline = time.Now().Add(30 * time.Second)
	for {
		openfluxRestartMu.Lock()
		inFlight := openfluxRestartInFlight
		openfluxRestartMu.Unlock()
		if !inFlight {
			break
		}
		if time.Now().After(deadline) {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	openfluxStop()
	stopXrayInstanceOnly()
}

// xrayLoopbackTestConfig — конфиг реального инстанса Xray для тестов
// рестарта (loopback-эхо; без tun-инбаунда).
func xrayLoopbackTestConfig(t *testing.T) string {
	t.Helper()
	echo, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("echo listen: %v", err)
	}
	go func() {
		for {
			c, err := echo.Accept()
			if err != nil {
				return
			}
			go func() { _, _ = io.Copy(c, c); c.Close() }()
		}
	}()
	dok, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("dokodemo port probe: %v", err)
	}
	dokPort := dok.Addr().(*net.TCPAddr).Port
	dok.Close()
	return fmt.Sprintf(`{
		"inbounds": [{"tag": "loop", "protocol": "dokodemo-door", "listen": "127.0.0.1", "port": %d, "settings": {"address": "127.0.0.1", "port": %d}}],
		"outbounds": [{"tag": "direct", "protocol": "freedom", "settings": {"domainStrategy": "UseIPv4"}}]
	}`, dokPort, echo.Addr().(*net.TCPAddr).Port)
}

func countCalls(order []string, kind string) int {
	n := 0
	for _, s := range order {
		if s == kind {
			n++
		}
	}
	return n
}

func indexCall(order []string, kind string) int {
	for i, s := range order {
		if s == kind {
			return i
		}
	}
	return -1
}

// TestOpenFluxManualBringupNoFallback: при ручном выборе bring-up НЕ
// добавляет другие носители, пока сессия устанавливается на цели — иначе
// нода принимает fallback (takeover), а клиент считает активной цель:
// асимметрия up/down. Цель мертва → watchdog-откат снимает выбор
// (событие), и ТОЛЬКО тогда bring-up поднимает резерв.
func TestOpenFluxManualBringupNoFallback(t *testing.T) {
	prevTimeout := openfluxActivateTimeout
	defer func() { openfluxActivateTimeout = prevTimeout }()
	openfluxActivateTimeout = 2 * time.Second
	prevFallback := openfluxHandshakeFallbackTimeout
	defer func() { openfluxHandshakeFallbackTimeout = prevFallback }()
	openfluxHandshakeFallbackTimeout = 300 * time.Millisecond

	openfluxCookieStorePathOverride = filepath.Join(t.TempDir(), "cookies.json")
	dial, stopExit := openfluxTestExit(t, openfluxTestSecret)
	defer stopExit()
	// цель — мёртвый dial, резерв — живой
	link, err := share.Encode(share.Config{
		Negotiate: true,
		Secret:    openfluxTestSecret,
		Transports: []share.Transport{
			{Type: "direct", Dial: dial, Priority: 100},
			{Type: "direct", Dial: "127.0.0.1:1", Priority: 50},
		},
	})
	if err != nil {
		t.Fatalf("share.Encode: %v", err)
	}
	cfgJSON, err := json.Marshal(OpenFluxConfig{URL: link})
	if err != nil {
		t.Fatalf("marshal config: %v", err)
	}
	if _, err := openfluxStart(string(cfgJSON)); err != nil {
		t.Fatalf("openfluxStart: %v", err)
	}
	defer openfluxStop()
	openfluxWaitState(t, ofStateConnected, 15*time.Second)

	if err := openfluxActivate("direct-2"); err != nil {
		t.Fatalf("openfluxActivate: %v", err)
	}
	// рестарт на цели: в окне ручного выбора (цель мертва, fallback-тик
	// ужат до 300мс) bring-up НЕ добавляет резерв — сессия только на цели
	deadline := time.Now().Add(30 * time.Second)
	for {
		openfluxMu.Lock()
		a := openfluxA
		openfluxMu.Unlock()
		a.mu.Lock()
		manual := a.manualSwitch
		a.mu.Unlock()
		inst := a.instSnapshot()
		transports := inst.sess.Transports()
		if manual == "direct-2" {
			if len(transports) != 1 || transports[0] != "direct-2" {
				t.Fatalf("bring-up added fallback during manual choice: %v", transports)
			}
			break
		}
		if strings.Contains(string(openfluxLogJSON(0)), "manual switch failed: direct-2") {
			// watchdog уже откатил — окно прошло; проверка окна выше
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("manual restart not observed: manual=%q transports=%v\nlog: %s", manual, transports, openfluxLogJSON(0))
		}
		time.Sleep(50 * time.Millisecond)
	}
	// ждать fallback-тик с запасом: резерв всё ещё не добавлен, пока
	// выбор жив
	time.Sleep(600 * time.Millisecond)
	openfluxMu.Lock()
	a := openfluxA
	openfluxMu.Unlock()
	a.mu.Lock()
	manual := a.manualSwitch
	a.mu.Unlock()
	if manual == "direct-2" {
		inst := a.instSnapshot()
		if transports := inst.sess.Transports(); len(transports) != 1 || transports[0] != "direct-2" {
			t.Fatalf("fallback added while manual choice alive: %v", transports)
		}
	}
	// watchdog-откат (не тихий): событие, выбор снят, bring-up поднял
	// резерв → connected
	deadline = time.Now().Add(20 * time.Second)
	for {
		if strings.Contains(string(openfluxLogJSON(0)), "manual switch failed: direct-2") {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("no manual-switch-failed event: %s", openfluxLogJSON(0))
		}
		time.Sleep(50 * time.Millisecond)
	}
	deadline = time.Now().Add(20 * time.Second)
	for {
		openfluxMu.Lock()
		a = openfluxA
		openfluxMu.Unlock()
		a.mu.Lock()
		manual, active := a.manualSwitch, a.activeCarrier
		a.mu.Unlock()
		if manual == "" && active == "direct" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("no recovery on reserve after rollback: manual=%q active=%q\nlog: %s", manual, active, openfluxLogJSON(0))
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// TestOpenFluxManualNoDownloadRollback: страховка асимметрии up/down —
// после established при ручном выборе принятые байты сессии не растут
// дольше openfluxManualNoDownloadTimeout → снять выбор + рестарт в авто
// («manual switch rolled back: no download»).
func TestOpenFluxManualNoDownloadRollback(t *testing.T) {
	prevTimeout := openfluxActivateTimeout
	defer func() { openfluxActivateTimeout = prevTimeout }()
	openfluxActivateTimeout = 15 * time.Second
	prevNoDL := openfluxManualNoDownloadTimeout
	defer func() { openfluxManualNoDownloadTimeout = prevNoDL }()
	openfluxManualNoDownloadTimeout = 1 * time.Second

	openfluxCookieStorePathOverride = filepath.Join(t.TempDir(), "cookies.json")
	dial, stopExit := openfluxTestExit(t, openfluxTestSecret)
	defer stopExit()
	link, err := share.Encode(share.Config{
		Negotiate: true,
		Secret:    openfluxTestSecret,
		Transports: []share.Transport{
			{Type: "direct", Dial: dial, Priority: 100},
			{Type: "direct", Dial: dial, Priority: 50},
		},
	})
	if err != nil {
		t.Fatalf("share.Encode: %v", err)
	}
	cfgJSON, err := json.Marshal(OpenFluxConfig{URL: link})
	if err != nil {
		t.Fatalf("marshal config: %v", err)
	}
	if _, err := openfluxStart(string(cfgJSON)); err != nil {
		t.Fatalf("openfluxStart: %v", err)
	}
	defer openfluxStop()
	openfluxWaitState(t, ofStateConnected, 15*time.Second)

	if err := openfluxActivate("direct-2"); err != nil {
		t.Fatalf("openfluxActivate: %v", err)
	}
	// established (без пользовательского трафика — только keepalive,
	// между пингами окно > таймаута)
	deadline := time.Now().Add(30 * time.Second)
	for {
		if strings.Contains(string(openfluxLogJSON(0)), "manual switch established: direct-2") {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("manual switch not established: %s", openfluxLogJSON(0))
		}
		time.Sleep(50 * time.Millisecond)
	}
	// откат: нет скачивания (событие переживает рестарт — логируется
	// и уходящим, и новым адаптером)
	deadline = time.Now().Add(20 * time.Second)
	for {
		if strings.Contains(string(openfluxLogJSON(0)), "manual switch rolled back: no download") {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("no no-download rollback event: %s", openfluxLogJSON(0))
		}
		time.Sleep(50 * time.Millisecond)
	}
	// выбор снят, рестарт в авто
	deadline = time.Now().Add(30 * time.Second)
	for {
		openfluxMu.Lock()
		a := openfluxA
		openfluxMu.Unlock()
		a.mu.Lock()
		manual := a.manualSwitch
		a.mu.Unlock()
		if manual == "" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("manualSwitch not cleared by no-download rollback: %q", manual)
		}
		time.Sleep(50 * time.Millisecond)
	}
	// дренаж откат-рестарта
	time.Sleep(300 * time.Millisecond)
	deadline = time.Now().Add(30 * time.Second)
	for {
		openfluxRestartMu.Lock()
		inFlight := openfluxRestartInFlight
		openfluxRestartMu.Unlock()
		if !inFlight {
			break
		}
		if time.Now().After(deadline) {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	openfluxStop()
}

// TestOpenFluxManualNoDownloadKeptAlive: скачивание идёт (непрерывный
// поток через туннель) — no-download-страховка НЕ откатывает ручной выбор.
func TestOpenFluxManualNoDownloadKeptAlive(t *testing.T) {
	prevTimeout := openfluxActivateTimeout
	defer func() { openfluxActivateTimeout = prevTimeout }()
	openfluxActivateTimeout = 15 * time.Second
	prevNoDL := openfluxManualNoDownloadTimeout
	defer func() { openfluxManualNoDownloadTimeout = prevNoDL }()
	openfluxManualNoDownloadTimeout = 1 * time.Second

	openfluxCookieStorePathOverride = filepath.Join(t.TempDir(), "cookies.json")
	// тикер-сервер на LAN-IP (gVisor side-стек: 127.0.0.1 — loopback,
	// exit диалит dst буквально): пишет 64 байта каждые 150 мс
	lanIP := openfluxTestLANIP(t)
	tickLn, err := net.Listen("tcp", net.JoinHostPort(lanIP, "0"))
	if err != nil {
		t.Fatalf("ticker listen: %v", err)
	}
	defer tickLn.Close()
	go func() {
		for {
			c, err := tickLn.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				t := time.NewTicker(150 * time.Millisecond)
				defer t.Stop()
				for range t.C {
					if _, err := c.Write(make([]byte, 64)); err != nil {
						return
					}
				}
			}(c)
		}
	}()

	dial, stopExit := openfluxTestExitFull(t, openfluxTestSecret)
	defer stopExit()
	link, err := share.Encode(share.Config{
		Negotiate: true,
		Secret:    openfluxTestSecret,
		Transports: []share.Transport{
			{Type: "direct", Dial: dial, Priority: 100},
			{Type: "direct", Dial: dial, Priority: 50},
		},
	})
	if err != nil {
		t.Fatalf("share.Encode: %v", err)
	}
	cfgJSON, err := json.Marshal(OpenFluxConfig{URL: link})
	if err != nil {
		t.Fatalf("marshal config: %v", err)
	}
	if _, err := openfluxStart(string(cfgJSON)); err != nil {
		t.Fatalf("openfluxStart: %v", err)
	}
	defer openfluxStop()
	openfluxWaitState(t, ofStateConnected, 15*time.Second)

	if err := openfluxActivate("direct-2"); err != nil {
		t.Fatalf("openfluxActivate: %v", err)
	}
	deadline := time.Now().Add(30 * time.Second)
	for {
		if strings.Contains(string(openfluxLogJSON(0)), "manual switch established: direct-2") {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("manual switch not established: %s", openfluxLogJSON(0))
		}
		time.Sleep(50 * time.Millisecond)
	}

	// непрерывное скачивание через туннель: SOCKS CONNECT к тикеру
	// (SOCKS-порт нового поколения — после рестарта)
	openfluxMu.Lock()
	a := openfluxA
	openfluxMu.Unlock()
	a.mu.Lock()
	socks := a.socksAddr
	a.mu.Unlock()
	conn, err := net.Dial("tcp", socks)
	if err != nil {
		t.Fatalf("dial socks: %v", err)
	}
	defer conn.Close()
	targetPort := tickLn.Addr().(*net.TCPAddr).Port
	// цель — LAN-IP: gVisor side-стек считает 127.0.0.1 loopback'ом,
	// exit диалит dst буквально
	if err := socks5ConnectThrough(t, conn, lanIP, targetPort); err != nil {
		t.Fatalf("socks connect: %v", err)
	}
	// дренаж скачивания (после рукопожатия: конкурентное чтение
	// конкурировало бы с socks5ConnectThrough)
	go func() {
		buf := make([]byte, 4096)
		for {
			if _, err := conn.Read(buf); err != nil {
				return
			}
		}
	}()

	// 3 окна таймаута без отката: выбор жив, событие нет
	time.Sleep(3 * time.Second)
	if strings.Contains(string(openfluxLogJSON(0)), "no download") {
		t.Fatalf("no-download rollback fired with live download: %s", openfluxLogJSON(0))
	}
	openfluxMu.Lock()
	a = openfluxA
	openfluxMu.Unlock()
	a.mu.Lock()
	manual, state := a.manualSwitch, a.state
	a.mu.Unlock()
	if manual != "direct-2" {
		t.Fatalf("manualSwitch = %q, want direct-2 (живой скачивание держит выбор)", manual)
	}
	if state != ofStateConnected {
		t.Fatalf("state = %q, want connected", state)
	}
}

// socks5ConnectThrough — SOCKS5-рукопожатие + CONNECT (IPv4) через conn.
func socks5ConnectThrough(t *testing.T, conn net.Conn, host string, port int) error {
	t.Helper()
	if _, err := conn.Write([]byte{0x05, 0x01, 0x00}); err != nil {
		return err
	}
	resp := make([]byte, 2)
	if _, err := io.ReadFull(conn, resp); err != nil || resp[0] != 0x05 || resp[1] != 0x00 {
		return fmt.Errorf("greeting: %v %v", err, resp)
	}
	ip := net.ParseIP(host).To4()
	if ip == nil {
		return fmt.Errorf("host %q is not IPv4", host)
	}
	req := []byte{0x05, 0x01, 0x00, 0x01}
	req = append(req, ip...)
	var pb [2]byte
	binary.BigEndian.PutUint16(pb[:], uint16(port))
	req = append(req, pb[:]...)
	if _, err := conn.Write(req); err != nil {
		return err
	}
	rep := make([]byte, 10)
	if _, err := io.ReadFull(conn, rep); err != nil {
		return fmt.Errorf("connect reply: %v", err)
	}
	if rep[1] != 0x00 {
		return fmt.Errorf("socks CONNECT failed, rep=%d", rep[1])
	}
	return nil
}

// openfluxBlackHoleExit — TCP-слушатель, который принимает и молчит:
// raw live (коннект установлен), но exit не отвечает на hello —
// Session.Start падает по хендшейк-таймауту (~20с).
func openfluxBlackHoleExit(t *testing.T) (dial string) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("blackhole listen: %v", err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				_, _ = io.Copy(io.Discard, c)
				_ = c.Close()
			}()
		}
	}()
	return ln.Addr().String()
}

// TestOpenFluxManualHandshakeFailRollback: провал СТАРТА сессии на
// ручной цели (цель live локально, handshake не проходит) — НЕ failed
// (иначе пользователь в тупике: из меню OpenFlux ничего не переключить),
// а откат в авто: событие «manual switch failed: …; rolling back to
// auto» (переживает рестарт), выбор снят, адаптер поднялся в авто на
// резерве, VPN жив.
func TestOpenFluxManualHandshakeFailRollback(t *testing.T) {
	openfluxCookieStorePathOverride = filepath.Join(t.TempDir(), "cookies.json")
	blackDial := openfluxBlackHoleExit(t)
	liveDial, stopLiveExit := openfluxTestExit(t, openfluxTestSecret)
	defer stopLiveExit()
	link, err := share.Encode(share.Config{
		Negotiate: true,
		Secret:    openfluxTestSecret,
		Transports: []share.Transport{
			{Type: "direct", Dial: liveDial, Priority: 100},
			{Type: "direct", Dial: blackDial, Priority: 50},
		},
	})
	if err != nil {
		t.Fatalf("share.Encode: %v", err)
	}
	cfgJSON, err := json.Marshal(OpenFluxConfig{URL: link})
	if err != nil {
		t.Fatalf("marshal config: %v", err)
	}
	if _, err := openfluxStart(string(cfgJSON)); err != nil {
		t.Fatalf("openfluxStart: %v", err)
	}
	defer openfluxStop()
	openfluxWaitState(t, ofStateConnected, 15*time.Second)

	// ручное переключение на «чёрную дыру»: хендшейк на цели не
	// пройдёт (~20с их таймаут), connectLoop получает ошибку ДО
	// watchdog'а (30с) — откат в авто, НЕ failed
	openfluxMu.Lock()
	aBefore := openfluxA
	openfluxMu.Unlock()
	if err := openfluxActivate("direct-2"); err != nil {
		t.Fatalf("openfluxActivate: %v", err)
	}
	// рестарт на цели: новый адаптер с восстановленным выбором
	deadline := time.Now().Add(15 * time.Second)
	for {
		openfluxMu.Lock()
		a := openfluxA
		openfluxMu.Unlock()
		a.mu.Lock()
		manual := a.manualSwitch
		a.mu.Unlock()
		if a != aBefore && manual == "direct-2" {
			break
		}
		if openfluxAdapterState() == ofStateFailed {
			t.Fatalf("manual adapter failed instead of rollback (регрессия)")
		}
		if time.Now().After(deadline) {
			t.Fatalf("manual restart not observed: manual=%q state=%s", manual, openfluxAdapterState())
		}
		time.Sleep(50 * time.Millisecond)
	}
	// хендшейк на цели падает (~20с) → откат в авто → connected на
	// резерве; failed в любой момент — регрессия
	deadline = time.Now().Add(45 * time.Second)
	for {
		if openfluxAdapterState() == ofStateFailed {
			t.Fatalf("state failed during manual handshake rollback (регрессия)")
		}
		openfluxMu.Lock()
		a := openfluxA
		openfluxMu.Unlock()
		a.mu.Lock()
		manual, active, state := a.manualSwitch, a.activeCarrier, a.state
		a.mu.Unlock()
		if manual == "" && active == "direct" && state == ofStateConnected {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("no auto recovery: manual=%q active=%q state=%s\nlog: %s", manual, active, openfluxAdapterState(), openfluxLogJSON(0))
		}
		time.Sleep(100 * time.Millisecond)
	}

	// событие отката (пережило рестарт — залогировано откатным адаптером)
	if b := string(openfluxLogJSON(0)); !strings.Contains(b, "manual switch failed: ") ||
		!strings.Contains(b, "rolling back to auto") {
		t.Fatalf("log has no manual-switch rollback event: %s", b)
	}
}

// TestOpenFluxHandshakeFailAuto: тот же мёртвый-на-handshake exit в
// АВТО-режиме (без ручного выбора) — обычный failed (регрессии нет).
func TestOpenFluxHandshakeFailAuto(t *testing.T) {
	openfluxCookieStorePathOverride = filepath.Join(t.TempDir(), "cookies.json")
	blackDial := openfluxBlackHoleExit(t)
	// ДВА носителя: одиночный включил бы classic-fallback (Start не
	// падает — «sending in classic mode»), а нам нужен именно провал
	// хендшейка сессии
	link, err := share.Encode(share.Config{
		Negotiate: true,
		Secret:    openfluxTestSecret,
		Transports: []share.Transport{
			{Type: "direct", Dial: blackDial, Priority: 100},
			{Type: "direct", Dial: blackDial, Priority: 50},
		},
	})
	if err != nil {
		t.Fatalf("share.Encode: %v", err)
	}
	cfgJSON, err := json.Marshal(OpenFluxConfig{URL: link})
	if err != nil {
		t.Fatalf("marshal config: %v", err)
	}
	if _, err := openfluxStart(string(cfgJSON)); err != nil {
		t.Fatalf("openfluxStart: %v", err)
	}
	defer openfluxStop()

	// хендшейк не проходит (~20с) → failed
	deadline := time.Now().Add(45 * time.Second)
	for {
		if st := openfluxAdapterState(); st == ofStateFailed {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("state = %q, want failed after handshake timeout", openfluxAdapterState())
		}
		time.Sleep(100 * time.Millisecond)
	}
	// причина — в статусе
	var st struct {
		Error string `json:"error"`
	}
	if err := json.Unmarshal(openfluxStatusJSON(), &st); err != nil {
		t.Fatalf("status json: %v", err)
	}
	if !strings.Contains(st.Error, "handshake") {
		t.Fatalf("status error = %q, want handshake failure", st.Error)
	}
}

// udpHangBackend — socks5Backend, чей DialUDP висит до отмены контекста
// (записывает даты и отмены): проверяет, что serve НЕ блокируется на
// dial и что close associate отменяет зависшие dial'ы.
type udpHangBackend struct {
	mu        sync.Mutex
	dials     []string
	cancelled []string
}

func (b *udpHangBackend) DialContext(ctx context.Context, host string, port int) (net.Conn, error) {
	return nil, errors.New("not used")
}

func (b *udpHangBackend) DialUDP(ctx context.Context, host string, port int) (net.Conn, error) {
	b.mu.Lock()
	b.dials = append(b.dials, host)
	b.mu.Unlock()
	<-ctx.Done()
	b.mu.Lock()
	b.cancelled = append(b.cancelled, host)
	b.mu.Unlock()
	return nil, ctx.Err()
}

// TestSocks5UDPDialNonBlocking: диал стрима backend'а — в гороутине:
// цикл чтения датаграмм не блокируется на dialTimeout (второй dest
// инициирует свой диал, пока первый висит), закрытие associate (control
// conn) отменяет зависшие диалы контекстом.
func TestSocks5UDPDialNonBlocking(t *testing.T) {
	backend := &udpHangBackend{}
	srv, err := startSocks5Server(backend, 10*time.Second)
	if err != nil {
		t.Fatalf("startSocks5Server: %v", err)
	}
	defer srv.stop()
	addr := srv.addr()

	// UDP ASSOCIATE: greeting + запрос CMD=3 → BND (адрес UDP-сокета)
	conn, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer conn.Close()
	if _, err := conn.Write([]byte{0x05, 0x01, 0x00}); err != nil {
		t.Fatalf("greeting: %v", err)
	}
	if _, err := io.ReadFull(conn, make([]byte, 2)); err != nil {
		t.Fatalf("greeting reply: %v", err)
	}
	if _, err := conn.Write([]byte{0x05, 0x03, 0x00, 0x01, 0, 0, 0, 0, 0, 0}); err != nil {
		t.Fatalf("associate: %v", err)
	}
	reply := make([]byte, 10)
	if _, err := io.ReadFull(conn, reply); err != nil || reply[1] != 0x00 {
		t.Fatalf("associate reply: %v %v", err, reply)
	}
	udpPort := int(binary.BigEndian.Uint16(reply[8:10]))

	udpConn, err := net.DialUDP("udp", nil, &net.UDPAddr{IP: net.IP{127, 0, 0, 1}, Port: udpPort})
	if err != nil {
		t.Fatalf("dial udp: %v", err)
	}
	defer udpConn.Close()

	// два разных dest: первый НЕ блокирует обработку второго
	for _, ip := range []net.IP{{8, 8, 8, 8}, {1, 1, 1, 1}} {
		dg := socksUDPHeader(ip.String(), 53)
		dg = append(dg, 'q')
		if _, err := udpConn.Write(dg); err != nil {
			t.Fatalf("write datagram: %v", err)
		}
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		backend.mu.Lock()
		dials := len(backend.dials)
		backend.mu.Unlock()
		if dials >= 2 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("serve blocked by hanging dial: dials=%d", dials)
		}
		time.Sleep(20 * time.Millisecond)
	}

	// закрытие control-соединения гасит associate: зависшие диалы
	// отменены контекстом
	conn.Close()
	deadline = time.Now().Add(5 * time.Second)
	for {
		backend.mu.Lock()
		cancelled := len(backend.cancelled)
		backend.mu.Unlock()
		if cancelled >= 2 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("hanging dials not cancelled on associate close: %d", cancelled)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// TestAttemptStartHungParks: Start, завершившийся ПОЗЖЕ таймаута —
// «зависшее поколение»: копятся в hungStarts; после 3 подряд носитель
// паркуется до ручного retry событием «зависшие попытки старта».
func TestAttemptStartHungParks(t *testing.T) {
	prev := openfluxAttemptTimeout
	defer func() { openfluxAttemptTimeout = prev }()
	openfluxAttemptTimeout = 100 * time.Millisecond

	// Start «зависает» на 250 мс — дольше таймаута попытки; события
	// перехвата Start пишутся в слайс
	var events []string
	var evMu sync.Mutex
	slow := &slowStartTransport{delay: 250 * time.Millisecond}
	w := &openfluxCarrierWrap{Transport: slow, name: "vyandex", typ: "stub",
		secret: openfluxTestSecret,
		hooks: &openfluxBuildHooks{onCarrierStart: func(name string, err error) {
			evMu.Lock()
			events = append(events, name+": "+err.Error())
			evMu.Unlock()
		}},
	}

	for i := 0; i < openfluxMaxHungStarts; i++ {
		if err := w.attemptStart(); !errors.Is(err, errOpenFluxAttemptTimeout) {
			t.Fatalf("attempt %d: err = %v, want attempt timeout", i, err)
		}
		// ждём позднего завершения (гороутина инкрементит hungStarts)
		deadline := time.Now().Add(3 * time.Second)
		for {
			w.mu.Lock()
			hung := w.hungStarts
			w.mu.Unlock()
			if hung == i+1 {
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("attempt %d: hungStarts = %d, want %d", i, hung, i+1)
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
	// носитель запаркован до ручного retry, событие ушло в канал перехвата
	parked, reason, _, _ := w.parkState()
	if !parked || !strings.Contains(reason, "зависшие попытки старта") {
		t.Fatalf("parkState = (%v, %q), want parked «зависшие попытки старта»", parked, reason)
	}
	evMu.Lock()
	defer evMu.Unlock()
	found := false
	for _, e := range events {
		if strings.Contains(e, "зависшие попытки старта") {
			found = true
		}
	}
	if !found {
		t.Fatalf("no hang-park event, got %v", events)
	}
}

// slowStartTransport — транспорт, чей Start спит delay и завершается
// успешно (после таймаута attemptStart — «зависшее поколение»).
type slowStartTransport struct{ delay time.Duration }

func (s *slowStartTransport) Start() error                    { time.Sleep(s.delay); return nil }
func (s *slowStartTransport) Stop() error                     { return nil }
func (s *slowStartTransport) Send([]byte) error               { return nil }
func (s *slowStartTransport) Receive(func([]byte))            {}
func (s *slowStartTransport) IsConnected() bool               { return false }
func (s *slowStartTransport) Stats() transport.TransportStats { return transport.TransportStats{} }
