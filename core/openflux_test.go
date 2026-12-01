package main

import (
	"bytes"
	"compress/flate"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"runtime/debug"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/p1neappleXpress/OpenFlux/share"
	"github.com/p1neappleXpress/OpenFlux/transport"
	"github.com/p1neappleXpress/OpenFlux/transport/registry"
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
	context, _ := transport.KDFContexts(c.Context, "", sources)
	if context != "https://yandex.example/doc1" {
		t.Errorf("context = %q, want doc1 URL (highest-priority named carrier)", context)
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
