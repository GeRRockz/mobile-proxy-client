package main

import (
	"bufio"
	"crypto/rand"
	"crypto/rsa"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestNaiveConfigValidation(t *testing.T) {
	tests := []struct {
		name    string
		cfg     NaiveConfig
		wantErr bool
	}{
		{"Valid", NaiveConfig{Server: "localhost", Port: 443, Username: "user", Password: "pass"}, false},
		{"EmptyHost", NaiveConfig{Port: 443, Username: "user", Password: "pass"}, true},
		{"InvalidPortLow", NaiveConfig{Server: "localhost", Port: 0, Username: "user", Password: "pass"}, true},
		{"InvalidPortHigh", NaiveConfig{Server: "localhost", Port: 65536, Username: "user", Password: "pass"}, true},
		{"EmptyUser", NaiveConfig{Server: "localhost", Port: 443, Password: "pass"}, true},
		{"EmptyPass", NaiveConfig{Server: "localhost", Port: 443, Username: "user"}, true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := tt.cfg.Validate()
			if (err != nil) != tt.wantErr {
				t.Errorf("Validate() error = %v, wantErr %v", err, tt.wantErr)
			}
		})
	}
}

// TestNaiveConfigExtraFieldsValidation: headers/sni/padding в конфиге —
// валидация пропускает корректные, режет header-splitting (':'/CR/LF);
// текст ошибки НЕ содержит значение заголовка (может быть API-ключ).
func TestNaiveConfigExtraFieldsValidation(t *testing.T) {
	cfg := NaiveConfig{
		Server: "example.com", Port: 443, Username: "u", Password: "p",
		SNI:     "cdn.example.net",
		Headers: []NaiveHeader{{Name: "X-API-Key", Value: "secret-key-123"}, {Name: "X-Extra", Value: "42"}},
		Padding: true,
	}
	if err := cfg.Validate(); err != nil {
		t.Fatalf("valid config rejected: %v", err)
	}

	bad := []struct {
		name string
		h    NaiveHeader
	}{
		{"EmptyName", NaiveHeader{Name: "", Value: "secret-value-123"}},
		{"ColonInName", NaiveHeader{Name: "X-Evil:name", Value: "secret-value-123"}},
		{"CRInName", NaiveHeader{Name: "X-Evil\r\nInjected: 1", Value: "secret-value-123"}},
		{"CRInValue", NaiveHeader{Name: "X-Ok", Value: "secret-value-123\r\nX-Evil: 1"}},
	}
	for _, tt := range bad {
		c := cfg
		c.Headers = []NaiveHeader{tt.h}
		err := c.Validate()
		if err == nil {
			t.Errorf("%s: header accepted: %+v", tt.name, tt.h)
			continue
		}
		if strings.Contains(err.Error(), tt.h.Value) {
			t.Errorf("%s: error leaks header value: %v", tt.name, err)
		}
	}
}

// TestNaiveConfigBackwardCompat: старый JSON без headers/sni/padding —
// разбирается, новые поля нулевые, валидация проходит.
func TestNaiveConfigBackwardCompat(t *testing.T) {
	var cfg NaiveConfig
	if err := json.Unmarshal([]byte(`{"server":"s.example","port":443,"username":"u","password":"p","insecureSkipVerify":true}`), &cfg); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if cfg.SNI != "" || cfg.Headers != nil || cfg.Padding {
		t.Fatalf("old config got new fields: sni=%q headers=%v padding=%v", cfg.SNI, cfg.Headers, cfg.Padding)
	}
	if err := cfg.Validate(); err != nil {
		t.Fatalf("validate: %v", err)
	}
}

// TestNaiveConnectExtraHeadersAndSNI: CONNECT уходит с доп. заголовками
// конфига (extra-headers панелей), TLS-хендшейк — с SNI, отличным от
// адреса сервера; эхо-туннель работает как прежде.
func TestNaiveConnectExtraHeadersAndSNI(t *testing.T) {
	cert, err := generateSelfSignedCert("127.0.0.1")
	if err != nil {
		t.Fatalf("cert: %v", err)
	}
	sniCh := make(chan string, 4)
	ts := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "CONNECT" {
			w.WriteHeader(405)
			return
		}
		if r.Header.Get("Proxy-Authorization") != "Basic YWRtaW46cGFzc3dvcmQ=" {
			w.WriteHeader(407)
			return
		}
		if got := r.Header.Get("X-API-Key"); got != "secret-key-123" {
			t.Errorf("X-API-Key = %q, want %q", got, "secret-key-123")
		}
		if got := r.Header.Get("X-Extra"); got != "42" {
			t.Errorf("X-Extra = %q, want %q", got, "42")
		}
		w.WriteHeader(200)
		w.(http.Flusher).Flush()
		_, _ = io.Copy(flushWriter{w}, r.Body)
	}))
	ts.TLS = &tls.Config{
		NextProtos: []string{"h2"},
		GetCertificate: func(chi *tls.ClientHelloInfo) (*tls.Certificate, error) {
			sniCh <- chi.ServerName
			return &cert, nil
		},
	}
	ts.StartTLS()
	defer ts.Close()

	cfg := NaiveConfig{
		Server: "127.0.0.1", Port: mustPort(t, ts), Username: "admin", Password: "password",
		InsecureSkipVerify: true,
		SNI:                "cdn.example.org",
		Headers:            []NaiveHeader{{Name: "X-API-Key", Value: "secret-key-123"}, {Name: "X-Extra", Value: "42"}},
	}
	cfgJSON, _ := json.Marshal(cfg)

	addr, err := naiveStart(string(cfgJSON))
	if err != nil {
		t.Fatalf("naiveStart: %v", err)
	}
	defer naiveStop()

	conn, err := socks5Connect(t, addr, "example.com", 80)
	if err != nil {
		t.Fatalf("socks5Connect: %v", err)
	}
	defer conn.Close()

	payload := []byte("ping-naive-headers")
	if _, err := conn.Write(payload); err != nil {
		t.Fatalf("write: %v", err)
	}
	echo := make([]byte, len(payload))
	if _, err := io.ReadFull(conn, echo); err != nil {
		t.Fatalf("read echo: %v", err)
	}
	if !equal(echo, payload) {
		t.Fatalf("echo mismatch: got %q want %q", echo, payload)
	}

	select {
	case sni := <-sniCh:
		if sni != "cdn.example.org" {
			t.Fatalf("TLS SNI = %q, want %q", sni, "cdn.example.org")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("no TLS handshake observed (SNI not captured)")
	}
}

// TestNaiveConnectProtectedHeaders: Host/Proxy-Authorization/фрейминг-
// заголовки из headers конфига НЕ перебивают служебные — авторизация
// остаётся Basic диала, Host — целью CONNECT, туннель работает.
func TestNaiveConnectProtectedHeaders(t *testing.T) {
	cert, err := generateSelfSignedCert("127.0.0.1")
	if err != nil {
		t.Fatalf("cert: %v", err)
	}
	ts := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "CONNECT" {
			w.WriteHeader(405)
			return
		}
		if r.Header.Get("Proxy-Authorization") != "Basic YWRtaW46cGFzc3dvcmQ=" {
			t.Errorf("Proxy-Authorization overridden by config header: %q", r.Header.Get("Proxy-Authorization"))
			w.WriteHeader(407)
			return
		}
		if r.Host != "example.com:80" {
			t.Errorf("CONNECT host overridden by config header: %q", r.Host)
		}
		w.WriteHeader(200)
		w.(http.Flusher).Flush()
		_, _ = io.Copy(flushWriter{w}, r.Body)
	}))
	ts.TLS = &tls.Config{Certificates: []tls.Certificate{cert}, NextProtos: []string{"h2"}}
	ts.StartTLS()
	defer ts.Close()

	cfg := NaiveConfig{
		Server: "127.0.0.1", Port: mustPort(t, ts), Username: "admin", Password: "password",
		InsecureSkipVerify: true,
		Headers: []NaiveHeader{
			{Name: "Host", Value: "evil.example:1"},
			{Name: "Proxy-Authorization", Value: "Basic Zm9vOmJhcg=="},
			{Name: "Content-Length", Value: "999"},
			{Name: "X-Allowed", Value: "ok"},
		},
	}
	cfgJSON, _ := json.Marshal(cfg)

	addr, err := naiveStart(string(cfgJSON))
	if err != nil {
		t.Fatalf("naiveStart: %v", err)
	}
	defer naiveStop()

	conn, err := socks5Connect(t, addr, "example.com", 80)
	if err != nil {
		t.Fatalf("socks5Connect: %v", err)
	}
	defer conn.Close()

	payload := []byte("ping-protected")
	if _, err := conn.Write(payload); err != nil {
		t.Fatalf("write: %v", err)
	}
	echo := make([]byte, len(payload))
	if _, err := io.ReadFull(conn, echo); err != nil {
		t.Fatalf("read echo: %v", err)
	}
	if !equal(echo, payload) {
		t.Fatalf("echo mismatch: got %q want %q", echo, payload)
	}
}

// TestParseNaiveLink: разбор naive+https-ссылок (формат панелей
// Bedolaga/hiddify) в обёртку {"naive":{...},"remarks":...}: sni/padding/
// extra-headers (URL-encoded «Key:Value», запятая + повтор параметра),
// битые записи пропускаются, creds percent-decoded, порт/имя по
// умолчанию. Некорректные ссылки — ошибка.
func TestParseNaiveLink(t *testing.T) {
	type wrapperOut struct {
		Naive   NaiveConfig `json:"naive"`
		Remarks string      `json:"remarks"`
	}

	valid := []struct {
		name string
		link string
		want NaiveConfig
		rem  string
	}{
		{
			name: "Basic",
			link: "naive+https://user:pass@example.com",
			want: NaiveConfig{Server: "example.com", Port: 443, Username: "user", Password: "pass"},
			rem:  "example.com",
		},
		{
			name: "PortAndAllParams",
			link: "naive+https://user:pass@example.com:8443/?padding=true&sni=cdn.example.net&extra-headers=X-API-Key%3Asecret123",
			want: NaiveConfig{Server: "example.com", Port: 8443, Username: "user", Password: "pass",
				SNI: "cdn.example.net", Padding: true,
				Headers: []NaiveHeader{{Name: "X-API-Key", Value: "secret123"}}},
			rem: "example.com",
		},
		{
			name: "AllowInsecure",
			link: "naive+https://u:p@example.com/?allow-insecure=1",
			want: NaiveConfig{Server: "example.com", Port: 443, Username: "u", Password: "p",
				InsecureSkipVerify: true},
			rem: "example.com",
		},
		{
			name: "HeadersCommaAndRepeated",
			link: "naive+https://u:p@example.com/?extra-headers=A%3A1,B%3A2&extra-headers=C%3A3",
			want: NaiveConfig{Server: "example.com", Port: 443, Username: "u", Password: "p",
				Headers: []NaiveHeader{{Name: "A", Value: "1"}, {Name: "B", Value: "2"}, {Name: "C", Value: "3"}}},
			rem: "example.com",
		},
		{
			name: "TolerantSkipGarbage",
			link: "naive+https://u:p@example.com/?extra-headers=garbage,X-API-Key%3Aok",
			want: NaiveConfig{Server: "example.com", Port: 443, Username: "u", Password: "p",
				Headers: []NaiveHeader{{Name: "X-API-Key", Value: "ok"}}},
			rem: "example.com",
		},
		{
			name: "PercentCreds",
			link: "naive+https://u%40x:p%40ss@example.com",
			want: NaiveConfig{Server: "example.com", Port: 443, Username: "u@x", Password: "p@ss"},
			rem:  "example.com",
		},
		{
			name: "PlainSchemeAndFragment",
			link: "naive://u:p@node.example.io#My%20Node",
			want: NaiveConfig{Server: "node.example.io", Port: 443, Username: "u", Password: "p"},
			rem:  "My Node",
		},
	}
	for _, tt := range valid {
		t.Run(tt.name, func(t *testing.T) {
			wrapperJSON, err := parseNaiveLink(tt.link)
			if err != nil {
				t.Fatalf("parseNaiveLink: %v", err)
			}
			var out wrapperOut
			if err := json.Unmarshal([]byte(wrapperJSON), &out); err != nil {
				t.Fatalf("wrapper unmarshal: %v\n%s", err, wrapperJSON)
			}
			if out.Remarks != tt.rem {
				t.Errorf("remarks = %q, want %q", out.Remarks, tt.rem)
			}
			got, want := out.Naive, tt.want
			if got.Server != want.Server || got.Port != want.Port || got.Username != want.Username ||
				got.Password != want.Password || got.SNI != want.SNI || got.Padding != want.Padding ||
				got.InsecureSkipVerify != want.InsecureSkipVerify {
				t.Errorf("config = %+v, want %+v", got, want)
			}
			if len(got.Headers) != len(want.Headers) {
				t.Fatalf("headers = %+v, want %+v", got.Headers, want.Headers)
			}
			for i := range want.Headers {
				if got.Headers[i] != want.Headers[i] {
					t.Errorf("headers[%d] = %+v, want %+v", i, got.Headers[i], want.Headers[i])
				}
			}
		})
	}

	invalid := []struct {
		name string
		link string
	}{
		{"WrongScheme", "vless://user:pass@example.com"},
		{"NoUserinfo", "naive+https://example.com"},
		{"NoPassword", "naive+https://user@example.com"},
		{"EmptyPassword", "naive+https://user:@example.com"},
		{"BadPort", "naive+https://u:p@example.com:99999"},
		{"NoHost", "naive+https://u:p@:443"},
	}
	for _, tt := range invalid {
		t.Run(tt.name, func(t *testing.T) {
			if _, err := parseNaiveLink(tt.link); err == nil {
				t.Fatalf("parseNaiveLink accepted invalid link %q", tt.link)
			}
		})
	}
}

// TestParseNaiveLinkPingOne: обёртка из parseNaiveLink совместима с
// pingOne — пинг обёртки с headers/sni через forward-proxy работает.
func TestParseNaiveLinkPingOne(t *testing.T) {
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	defer target.Close()

	proxy := startNaiveForwardProxy(t)
	defer proxy.Close()

	link := fmt.Sprintf("naive+https://admin:password@127.0.0.1:%d/?insecure-skip-verify=true&extra-headers=X-API-Key%%3Asecret123", mustPort(t, proxy))
	wrapperJSON, err := parseNaiveLink(link)
	if err != nil {
		t.Fatalf("parseNaiveLink: %v", err)
	}
	ms, err := pingOne(wrapperJSON, target.URL)
	if err != nil {
		t.Fatalf("pingOne: %v", err)
	}
	if ms < 0 {
		t.Fatalf("pingOne ms = %d", ms)
	}
}

// socks5Connect: корректное SOCKS5-рукопожатие + CONNECT (domain-форма) к адаптеру.
// Возвращает установленный поток или ошибку (в т.ч. код REP из ответа).
func socks5Connect(t *testing.T, addr, host string, port int) (net.Conn, error) {
	t.Helper()
	conn, err := net.Dial("tcp", addr)
	if err != nil {
		return nil, err
	}
	// greeting: VER=5, NMETHODS=1, NO-AUTH
	if _, err := conn.Write([]byte{0x05, 0x01, 0x00}); err != nil {
		conn.Close()
		return nil, err
	}
	resp := make([]byte, 2)
	if _, err := io.ReadFull(conn, resp); err != nil {
		conn.Close()
		return nil, err
	}
	if resp[0] != 0x05 || resp[1] != 0x00 {
		conn.Close()
		return nil, fmt.Errorf("socks greeting rejected: %v", resp)
	}
	// request: VER, CONNECT, RSV, DOMAIN, len, host, port
	req := []byte{0x05, 0x01, 0x00, 0x03, byte(len(host))}
	req = append(req, host...)
	var pb [2]byte
	binary.BigEndian.PutUint16(pb[:], uint16(port))
	req = append(req, pb[:]...)
	if _, err := conn.Write(req); err != nil {
		conn.Close()
		return nil, err
	}
	rep := make([]byte, 10)
	if _, err := io.ReadFull(conn, rep); err != nil {
		conn.Close()
		return nil, err
	}
	if rep[1] != 0x00 {
		conn.Close()
		return nil, fmt.Errorf("socks CONNECT failed, rep=%d", rep[1])
	}
	return conn, nil
}

// flushWriter: ResponseWriter с флашем после каждой записи (для h2-туннелей).
type flushWriter struct{ w http.ResponseWriter }

func (f flushWriter) Write(p []byte) (int, error) {
	n, err := f.w.Write(p)
	f.w.(http.Flusher).Flush()
	return n, err
}

func TestNaiveEndToEnd(t *testing.T) {
	cert, err := generateSelfSignedCert("127.0.0.1")
	if err != nil {
		t.Fatalf("cert: %v", err)
	}
	tlsConfig := &tls.Config{
		Certificates:       []tls.Certificate{cert},
		InsecureSkipVerify: true,
		NextProtos:         []string{"h2"},
	}

	ts := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "CONNECT" {
			w.WriteHeader(405)
			return
		}
		if r.Header.Get("Proxy-Authorization") != "Basic YWRtaW46cGFzc3dvcmQ=" {
			w.WriteHeader(407)
			return
		}
		w.WriteHeader(200)
		w.(http.Flusher).Flush()
		// эхо-туннель: h2 не флашит тело автоматически — флашим после каждой записи
		_, _ = io.Copy(flushWriter{w}, r.Body)
	}))
	ts.TLS = tlsConfig
	ts.StartTLS()
	defer ts.Close()

	cfg := NaiveConfig{Server: "127.0.0.1", Port: mustPort(t, ts), Username: "admin", Password: "password", InsecureSkipVerify: true}
	cfgJSON, _ := json.Marshal(cfg)

	addr, err := naiveStart(string(cfgJSON))
	if err != nil {
		t.Fatalf("naiveStart: %v", err)
	}
	defer naiveStop()

	conn, err := socks5Connect(t, addr, "example.com", 80)
	if err != nil {
		t.Fatalf("socks5Connect: %v", err)
	}
	defer conn.Close()

	payload := []byte("ping-naive")
	if _, err := conn.Write(payload); err != nil {
		t.Fatalf("write: %v", err)
	}
	echo := make([]byte, len(payload))
	if _, err := io.ReadFull(conn, echo); err != nil {
		t.Fatalf("read echo: %v", err)
	}
	if !equal(echo, payload) {
		t.Fatalf("echo mismatch: got %q want %q", echo, payload)
	}
}

func TestNaiveAuthRejected(t *testing.T) {
	cert, err := generateSelfSignedCert("127.0.0.1")
	if err != nil {
		t.Fatalf("cert: %v", err)
	}
	tlsConfig := &tls.Config{
		Certificates:       []tls.Certificate{cert},
		InsecureSkipVerify: true,
		NextProtos:         []string{"h2"},
	}

	ts := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(407) // любая авторизация отклонена
	}))
	ts.TLS = tlsConfig
	ts.StartTLS()
	defer ts.Close()

	cfg := NaiveConfig{Server: "127.0.0.1", Port: mustPort(t, ts), Username: "admin", Password: "wrong", InsecureSkipVerify: true}
	cfgJSON, _ := json.Marshal(cfg)

	addr, err := naiveStart(string(cfgJSON))
	if err != nil {
		t.Fatalf("naiveStart: %v", err)
	}
	defer naiveStop()

	_, err = socks5Connect(t, addr, "example.com", 80)
	if err == nil {
		t.Fatal("expected CONNECT failure on 407, got success")
	}
	t.Logf("got expected failure: %v", err)
}

// TestNaiveXrayConfigDNSTrap: общий конфиг SOCKS5-туннелей при udpProxy=false
// (naive — путь TCP-only) должен перехватывать TUN-DNS (:53 tcp,udp) в dns-out
// первым правилом, вторым правилом глушить прочий UDP (QUIC и т.п.) в block,
// terminal-правило tcp,udp -> proxy.
func TestNaiveXrayConfigDNSTrap(t *testing.T) {
	cfg := tunnelSocksXrayConfig("127.0.0.1", 1080, false)

	outbounds, _ := cfg["outbounds"].([]any)
	foundDNSOut := false
	for _, obAny := range outbounds {
		ob, _ := obAny.(map[string]any)
		if ob == nil {
			continue
		}
		if tag, _ := ob["tag"].(string); tag == "dns-out" {
			proto, _ := ob["protocol"].(string)
			if proto != "dns" {
				t.Errorf("outbound dns-out protocol = %q, want %q", proto, "dns")
			}
			foundDNSOut = true
		}
	}
	if !foundDNSOut {
		t.Error("outbounds: no dns-out outbound found")
	}

	routing, _ := cfg["routing"].(map[string]any)
	rules, _ := routing["rules"].([]any)
	if len(rules) != 3 {
		t.Fatalf("routing.rules: len = %d, want 3", len(rules))
	}

	first, _ := rules[0].(map[string]any)
	if first == nil {
		t.Fatalf("routing.rules[0] is not an object: %v", rules[0])
	}
	if rtype, _ := first["type"].(string); rtype != "field" {
		t.Errorf("routing.rules[0].type = %v, want %q", first["type"], "field")
	}
	if port, _ := first["port"].(string); port != "53" {
		t.Errorf("routing.rules[0].port = %v, want %q", first["port"], "53")
	}
	if network, _ := first["network"].(string); network != "tcp,udp" {
		t.Errorf("routing.rules[0].network = %v, want %q", first["network"], "tcp,udp")
	}
	if outTag, _ := first["outboundTag"].(string); outTag != "dns-out" {
		t.Errorf("routing.rules[0].outboundTag = %v, want %q", first["outboundTag"], "dns-out")
	}
	if inTags, _ := first["inboundTag"].([]any); len(inTags) != 1 || inTags[0] != "tun" {
		t.Errorf("routing.rules[0].inboundTag = %v, want [tun]", first["inboundTag"])
	}

	second, _ := rules[1].(map[string]any)
	if second == nil {
		t.Fatalf("routing.rules[1] is not an object: %v", rules[1])
	}
	if rtype, _ := second["type"].(string); rtype != "field" {
		t.Errorf("routing.rules[1].type = %v, want %q", second["type"], "field")
	}
	if network, _ := second["network"].(string); network != "udp" {
		t.Errorf("routing.rules[1].network = %v, want %q", second["network"], "udp")
	}
	if outTag, _ := second["outboundTag"].(string); outTag != "block" {
		t.Errorf("routing.rules[1].outboundTag = %v, want %q", second["outboundTag"], "block")
	}
	if port, ok := second["port"]; ok {
		t.Errorf("routing.rules[1].port = %v, want absent (all UDP, not just :53)", port)
	}

	terminal, _ := rules[2].(map[string]any)
	if terminal == nil {
		t.Fatalf("routing.rules[2] is not an object: %v", rules[2])
	}
	if rtype, _ := terminal["type"].(string); rtype != "field" {
		t.Errorf("routing.rules[2].type = %v, want %q", terminal["type"], "field")
	}
	if outTag, _ := terminal["outboundTag"].(string); outTag != "proxy" {
		t.Errorf("routing.rules[2].outboundTag = %v, want %q", terminal["outboundTag"], "proxy")
	}
	if network, _ := terminal["network"].(string); network != "tcp,udp" {
		t.Errorf("routing.rules[2].network = %v, want %q", terminal["network"], "tcp,udp")
	}

	if _, ok := cfg["dns"]; !ok {
		t.Error("dns section missing")
	}
}

// TestTunnelSocksXrayConfigUDPProxy: при udpProxy=true (mieru) правило
// block для UDP не добавляется — 2 правила (DNS-перехват + terminal
// tcp,udp -> proxy), UDP уходит в proxy; при false — 3 правила с block.
func TestTunnelSocksXrayConfigUDPProxy(t *testing.T) {
	for _, tt := range []struct {
		udpProxy     bool
		wantRules    int
		wantUDPBlock bool
	}{
		{udpProxy: false, wantRules: 3, wantUDPBlock: true},
		{udpProxy: true, wantRules: 2, wantUDPBlock: false},
	} {
		cfg := tunnelSocksXrayConfig("127.0.0.1", 1080, tt.udpProxy)
		routing, _ := cfg["routing"].(map[string]any)
		rules, _ := routing["rules"].([]any)
		if len(rules) != tt.wantRules {
			t.Errorf("udpProxy=%v: routing.rules len = %d, want %d", tt.udpProxy, len(rules), tt.wantRules)
		}
		hasUDPBlock := false
		for _, rAny := range rules {
			r, _ := rAny.(map[string]any)
			if network, _ := r["network"].(string); network == "udp" {
				if outTag, _ := r["outboundTag"].(string); outTag == "block" {
					hasUDPBlock = true
				}
			}
		}
		if hasUDPBlock != tt.wantUDPBlock {
			t.Errorf("udpProxy=%v: udp->block rule present = %v, want %v", tt.udpProxy, hasUDPBlock, tt.wantUDPBlock)
		}
		// terminal-правило на месте в обоих режимах
		terminal, _ := rules[len(rules)-1].(map[string]any)
		if outTag, _ := terminal["outboundTag"].(string); outTag != "proxy" {
			t.Errorf("udpProxy=%v: terminal rule outboundTag = %q, want %q", tt.udpProxy, outTag, "proxy")
		}
	}
}

// startNaiveForwardProxy — httptest h2-сервер, туннелирующий CONNECT
// (Basic admin/password) к запрошенной цели — как Caddy forwardproxy
// (эхо-вариант для тестов адаптера — в TestNaiveEndToEnd).
func startNaiveForwardProxy(t *testing.T) *httptest.Server {
	t.Helper()
	cert, err := generateSelfSignedCert("127.0.0.1")
	if err != nil {
		t.Fatalf("cert: %v", err)
	}
	ts := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodConnect {
			w.WriteHeader(405)
			return
		}
		if r.Header.Get("Proxy-Authorization") != "Basic YWRtaW46cGFzc3dvcmQ=" {
			w.WriteHeader(407)
			return
		}
		target, err := net.Dial("tcp", r.Host)
		if err != nil {
			w.WriteHeader(502)
			return
		}
		defer target.Close()
		w.WriteHeader(200)
		w.(http.Flusher).Flush()
		go func() {
			_, _ = io.Copy(target, r.Body)
		}()
		_, _ = io.Copy(flushWriter{w}, target)
	}))
	ts.TLS = &tls.Config{Certificates: []tls.Certificate{cert}, NextProtos: []string{"h2"}}
	ts.StartTLS()
	return ts
}

// TestPingOneNaiveWrapper: pingOne обёртки {"naive":{...}} — GET через
// локальный naive-диал (собственный пул, глобальный адаптер не трогается).
func TestPingOneNaiveWrapper(t *testing.T) {
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	defer target.Close()

	proxy := startNaiveForwardProxy(t)
	defer proxy.Close()

	wrapper := fmt.Sprintf(`{"naive":{"server":"127.0.0.1","port":%d,"username":"admin","password":"password","insecureSkipVerify":true},"remarks":"t"}`, mustPort(t, proxy))
	ms, err := pingOne(wrapper, target.URL)
	if err != nil {
		t.Fatalf("pingOne: %v", err)
	}
	if ms < 0 {
		t.Fatalf("pingOne ms = %d", ms)
	}

	// глобальный пул адаптера не задет: getNaivePool не вызывался
	naiveMu.Lock()
	poolLeaked := naivePool != nil
	naiveMu.Unlock()
	if poolLeaked {
		t.Error("naive pool leaked after pingOne")
	}
}

// TestNaiveRealHandshakeLoop: 5 последовательных диалов через реальный
// сервер (Caddy forwardproxy). Ловит дедлок резюмирования utls-сессий и
// зависание handshake. Пропускается без NAIVE_SERVER, NAIVE_USER и NAIVE_PASS в окружении.
func TestNaiveRealHandshakeLoop(t *testing.T) {
	pass := os.Getenv("NAIVE_PASS")
	if pass == "" {
		t.Skip("NAIVE_PASS not set")
	}

	server, username := os.Getenv("NAIVE_SERVER"), os.Getenv("NAIVE_USER")
	if server == "" || username == "" {
		t.Skip("NAIVE_SERVER and NAIVE_USER must be set")
	}
	cfg := NaiveConfig{Server: server, Port: 443, Username: username, Password: pass}

	for i := 0; i < 5; i++ {
		iter := i + 1
		done := make(chan struct{})
		var conn net.Conn
		var dialErr error
		go func() {
			conn, dialErr = naiveDialFromConfig(&cfg, "example.com", 80)
			close(done)
		}()

		select {
		case <-done:
		case <-time.After(15 * time.Second):
			t.Fatalf("iteration %d: dial timeout (15s)", iter)
		}
		if dialErr != nil {
			t.Fatalf("iteration %d: naiveDialFromConfig: %v", iter, dialErr)
		}

		err := func() error {
			_ = conn.SetDeadline(time.Now().Add(15 * time.Second))
			defer conn.SetDeadline(time.Time{})

			req, err := http.NewRequest("GET", "http://example.com/", nil)
			if err != nil {
				return err
			}
			if err := req.Write(conn); err != nil {
				return fmt.Errorf("write req: %w", err)
			}
			resp, err := http.ReadResponse(bufio.NewReader(conn), req)
			if err != nil {
				return fmt.Errorf("read response: %w", err)
			}
			defer resp.Body.Close()
			io.Copy(io.Discard, resp.Body)
			if resp.StatusCode < 200 || resp.StatusCode >= 300 {
				return fmt.Errorf("status %d", resp.StatusCode)
			}
			return nil
		}()
		conn.Close()
		if err != nil {
			t.Fatalf("iteration %d: %v", iter, err)
		}
	}
}

func generateSelfSignedCert(hosts ...string) (tls.Certificate, error) {
	priv, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		return tls.Certificate{}, err
	}

	notBefore := time.Now()
	notAfter := notBefore.Add(time.Hour * 24)
	serialNumber := big.NewInt(1)

	template := x509.Certificate{
		SerialNumber:          serialNumber,
		Subject:               pkix.Name{Organization: []string{"Test"}},
		NotBefore:             notBefore,
		NotAfter:              notAfter,
		KeyUsage:              x509.KeyUsageKeyEncipherment | x509.KeyUsageDigitalSignature,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true,
		DNSNames:              hosts,
	}

	if len(hosts) > 0 {
		template.IPAddresses = append(template.IPAddresses, net.ParseIP("127.0.0.1"))
	}

	derBytes, err := x509.CreateCertificate(rand.Reader, &template, &template, &priv.PublicKey, priv)
	if err != nil {
		return tls.Certificate{}, err
	}
	return tls.Certificate{Certificate: [][]byte{derBytes}, PrivateKey: priv}, nil
}

func assertSocksHandshakeSuccess(t *testing.T, resp []byte) {
	if resp[0] != 0x05 || resp[1] != 0x00 {
		t.Errorf("socks5 handshake failed: %v", resp)
	}
}

func equal(a, b []byte) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// mustPort выдёргивает порт из URL тест-сервера (httptest.Server не имеет поля Port).
func mustPort(t *testing.T, ts *httptest.Server) int {
	t.Helper()
	u, err := url.Parse(ts.URL)
	if err != nil {
		t.Fatalf("parse test server URL: %v", err)
	}
	_, portStr, err := net.SplitHostPort(u.Host)
	if err != nil {
		t.Fatalf("split host port %q: %v", u.Host, err)
	}
	port, err := strconv.Atoi(portStr)
	if err != nil {
		t.Fatalf("atoi port: %v", err)
	}
	return port
}

// TestNaiveStopClosesClientConns: принятые клиентские соединения
// регистрируются сразу после Accept — naiveStop прерывает и зависшие в
// greeting (без upstream): conn закрывается, гороутина не висит.
func TestNaiveStopClosesClientConns(t *testing.T) {
	cert, err := generateSelfSignedCert("127.0.0.1")
	if err != nil {
		t.Fatalf("cert: %v", err)
	}
	ts := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(200)
	}))
	ts.TLS = &tls.Config{Certificates: []tls.Certificate{cert}, NextProtos: []string{"h2"}}
	ts.StartTLS()
	defer ts.Close()

	cfg := NaiveConfig{Server: "127.0.0.1", Port: mustPort(t, ts), Username: "admin", Password: "password", InsecureSkipVerify: true}
	cfgJSON, _ := json.Marshal(cfg)
	addr, err := naiveStart(string(cfgJSON))
	if err != nil {
		t.Fatalf("naiveStart: %v", err)
	}

	// клиент, застрявший в greeting: подключён, ничего не пишет
	conn, err := net.Dial("tcp", addr)
	if err != nil {
		naiveStop()
		t.Fatalf("dial: %v", err)
	}
	defer conn.Close()

	// стоп закрывает и его (upstream нет — раньше бы завис навсегда)
	naiveStop()
	conn.SetReadDeadline(time.Now().Add(3 * time.Second))
	if _, err := conn.Read(make([]byte, 1)); err == nil {
		t.Fatal("client conn still alive after naiveStop")
	}
}
