package main

/*
#include <stdlib.h>
*/
import "C"

import (
	"context"
	"crypto/tls"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/net/http2"
)

var (
	naiveMu        sync.Mutex
	naiveListener  net.Listener
	activeConns    = make(map[net.Conn]struct{})
	stopSignalChan chan struct{}
	naiveConfig    *NaiveConfig
	naivePool      *naiveH2Pool
)

// NaiveHeader — дополнительный HTTP-заголовок CONNECT-запроса
// (extra-headers в naive+https-ссылках панелей Bedolaga/hiddify:
// URL-encoded «Key:Value»). Значение может быть API-ключом — в ошибки
// и логи не попадает никогда (только имя заголовка/индекс).
type NaiveHeader struct {
	Name  string `json:"name"`
	Value string `json:"value"`
}

type NaiveConfig struct {
	Server   string `json:"server"`
	Port     int    `json:"port"`
	Username string `json:"username"`
	Password string `json:"password"`
	// InsecureSkipVerify — отключить проверку сертификата (тестовые серверы).
	InsecureSkipVerify bool `json:"insecureSkipVerify,omitempty"`
	// SNI — serverName для TLS-хендшейка, если отличается от Server
	// (?sni=... в naive+https-ссылке: домен за CDN, а коннект по IP).
	SNI string `json:"sni,omitempty"`
	// Headers — дополнительные заголовки HTTP/2 CONNECT-запроса к серверу.
	// Порядок сохраняется; повторяющиеся имена допустимы.
	Headers []NaiveHeader `json:"headers,omitempty"`
	// Padding — признак из ссылок панелей (padding=true у naiveproxy):
	// принимается в конфиг, но транспортом НЕ используется — padding в
	// naive управляется сервером (Caddy forwardproxy pad), клиентской
	// стороны у протокола нет.
	Padding bool `json:"padding,omitempty"`
}

func (c *NaiveConfig) Validate() error {
	if c.Server == "" {
		return errors.New("server is required")
	}
	if c.Port < 1 || c.Port > 65535 {
		return errors.New("port must be between 1 and 65535")
	}
	if c.Username == "" || c.Password == "" {
		return errors.New("username and password are required")
	}
	for i, h := range c.Headers {
		if h.Name == "" {
			return fmt.Errorf("headers[%d]: empty name", i)
		}
		// защита от header-splitting: имя без ':'/CR/LF, значение без CR/LF.
		// Текст ошибки — только индекс: ни имя, ни значение (API-ключ) не
		// утекают в логи.
		if strings.ContainsAny(h.Name, ":\r\n") {
			return fmt.Errorf("headers[%d]: invalid characters in name", i)
		}
		if strings.ContainsAny(h.Value, "\r\n") {
			return fmt.Errorf("headers[%d]: invalid characters in value", i)
		}
	}
	return nil
}

func naiveStart(cfgJSON string) (string, error) {
	var cfg NaiveConfig
	if err := json.Unmarshal([]byte(cfgJSON), &cfg); err != nil {
		return "", fmt.Errorf("json unmarshal: %w", err)
	}
	if err := cfg.Validate(); err != nil {
		return "", fmt.Errorf("validation: %w", err)
	}

	naiveMu.Lock()
	defer naiveMu.Unlock()

	if naiveListener != nil {
		return "", errors.New("naive already running")
	}

	naiveConfig = &cfg
	stopSignal := make(chan struct{})
	stopSignalChan = stopSignal

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return "", fmt.Errorf("listen: %w", err)
	}
	naiveListener = ln

	// listener и stop-канал — параметрами гороутине (как в socks5Server.serve
	// и mieru): она может получить управление уже после naiveStop
	go func(ln net.Listener, stop <-chan struct{}) {
		for {
			conn, err := ln.Accept()
			if err != nil {
				select {
				case <-stop:
					return
				default:
					continue
				}
			}
			// клиентский conn регистрируем сразу после Accept (как в
			// socks5Server.serve): naiveStop прерывает и зависшие в
			// greeting/handshake соединения, снятие — при закрытии handle
			naiveMu.Lock()
			activeConns[conn] = struct{}{}
			naiveMu.Unlock()
			go func() {
				defer func() {
					naiveMu.Lock()
					delete(activeConns, conn)
					naiveMu.Unlock()
				}()
				handleSocks5(conn)
			}()
		}
	}(ln, stopSignal)

	return ln.Addr().(*net.TCPAddr).String(), nil
}

func handleSocks5(conn net.Conn) {
	defer conn.Close()

	// Greeting: VER, NMETHODS, methods...
	head := make([]byte, 2)
	if _, err := io.ReadFull(conn, head); err != nil || head[0] != 0x05 {
		return
	}
	methods := make([]byte, int(head[1]))
	if _, err := io.ReadFull(conn, methods); err != nil {
		return
	}
	noAuth := false
	for _, m := range methods {
		if m == 0x00 {
			noAuth = true
		}
	}
	if !noAuth {
		conn.Write([]byte{0x05, 0xff})
		return
	}
	if _, err := conn.Write([]byte{0x05, 0x00}); err != nil {
		return
	}

	// Request: VER, CMD, RSV, ATYP, addr..., port...
	hdr := make([]byte, 4)
	if _, err := io.ReadFull(conn, hdr); err != nil || hdr[0] != 0x05 {
		return
	}
	if hdr[1] != 0x01 { // только CONNECT
		conn.Write(socksReply(0x07))
		return
	}
	var host string
	switch hdr[3] {
	case 0x01: // IPv4
		b := make([]byte, 4)
		if _, err := io.ReadFull(conn, b); err != nil {
			return
		}
		host = net.IP(b).String()
	case 0x03: // Domain
		lb := make([]byte, 1)
		if _, err := io.ReadFull(conn, lb); err != nil {
			return
		}
		b := make([]byte, int(lb[0]))
		if _, err := io.ReadFull(conn, b); err != nil {
			return
		}
		host = string(b)
	case 0x04: // IPv6
		b := make([]byte, 16)
		if _, err := io.ReadFull(conn, b); err != nil {
			return
		}
		host = net.IP(b).String()
	default:
		conn.Write(socksReply(0x08))
		return
	}
	pb := make([]byte, 2)
	if _, err := io.ReadFull(conn, pb); err != nil {
		return
	}
	port := int(binary.BigEndian.Uint16(pb))

	naiveMu.Lock()
	cfg := naiveConfig
	naiveMu.Unlock()
	if cfg == nil {
		conn.Write(socksReply(0x01))
		return
	}

	upstream, err := naiveDialFromConfig(cfg, host, port)
	if err != nil {
		conn.Write(socksReply(0x01))
		return
	}
	defer upstream.Close()

	naiveMu.Lock()
	activeConns[upstream] = struct{}{}
	naiveMu.Unlock()
	defer func() {
		naiveMu.Lock()
		delete(activeConns, upstream)
		naiveMu.Unlock()
	}()

	if _, err := conn.Write(socksReply(0x00)); err != nil {
		return
	}
	errChan := make(chan error, 2)
	go func() {
		_, err := io.Copy(upstream, conn)
		errChan <- err
	}()
	go func() {
		_, err := io.Copy(conn, upstream)
		errChan <- err
	}()
	<-errChan
}

// naiveH2Pool — единый долгоживущий HTTP/2-коннект к naive-серверу.
// Все SOCKS CONNECT мультиплексируются стримами одного *http2.ClientConn
// (stdlib TLS, без фингерпринта — как в sing-box naive). При смерти конна
// (GOAWAY/закрытие) пул пересоздаётся при следующем обращении.
type naiveH2Pool struct {
	cfg     *NaiveConfig
	mu      sync.Mutex
	cc      *http2.ClientConn
	tlsConn *tls.Conn
}

// getCC возвращает живой ClientConn, при необходимости диаля новый
// (TCP + TLS handshake + h2 preface) под контекстом с таймаутом.
func (p *naiveH2Pool) getCC() (*http2.ClientConn, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.cc != nil && p.cc.CanTakeNewRequest() {
		return p.cc, nil
	}
	p.closeLocked()

	// serverName для SNI/проверки сертификата: явный SNI (ссылки панелей),
	// иначе адрес сервера
	serverName := p.cfg.Server
	if p.cfg.SNI != "" {
		serverName = p.cfg.SNI
	}

	d := &tls.Dialer{
		NetDialer: &net.Dialer{Timeout: 10 * time.Second},
		Config: &tls.Config{
			ServerName:         serverName,
			NextProtos:         []string{"h2"},
			InsecureSkipVerify: p.cfg.InsecureSkipVerify,
		},
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	tc, err := d.DialContext(ctx, "tcp", net.JoinHostPort(p.cfg.Server, strconv.Itoa(p.cfg.Port)))
	if err != nil {
		return nil, err
	}
	tlsConn := tc.(*tls.Conn)

	tr := &http2.Transport{TLSClientConfig: &tls.Config{InsecureSkipVerify: true}}
	cc, err := tr.NewClientConn(tlsConn)
	if err != nil {
		tlsConn.Close()
		return nil, err
	}
	p.tlsConn, p.cc = tlsConn, cc
	return cc, nil
}

// reset закрывает пул, если в нём ещё лежит переданный cc (иначе закрытие
// пропускаем — cc уже заменён другим гороутином на свежий).
func (p *naiveH2Pool) reset(cc *http2.ClientConn) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.cc == cc {
		p.closeLocked()
	}
}

func (p *naiveH2Pool) close() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.closeLocked()
}

func (p *naiveH2Pool) closeLocked() {
	if p.cc != nil {
		p.cc.Close() // закрывает и нижележащий tls.Conn
		p.cc, p.tlsConn = nil, nil
	}
}

// getNaivePool возвращает пул для конфига, лениво создавая его.
// В рантайме конфиг один на инстанс адаптера; смена конфига (только тесты)
// закрывает старый пул и создаёт новый.
func getNaivePool(cfg *NaiveConfig) *naiveH2Pool {
	naiveMu.Lock()
	defer naiveMu.Unlock()
	if naivePool == nil || naivePool.cfg != cfg {
		if naivePool != nil {
			naivePool.close()
		}
		naivePool = &naiveH2Pool{cfg: cfg}
	}
	return naivePool
}

func naiveDialFromConfig(cfg *NaiveConfig, targetHost string, targetPort int) (net.Conn, error) {
	return naiveDialWithPool(getNaivePool(cfg), targetHost, targetPort)
}

// naiveDialWithPool — диал на ГОТОВОМ пуле (без обращения к глобальному
// naivePool): нужен ping-пути, который поднимает собственный пул и работает
// параллельно с живым туннелем. Поведение идентично диалу через адаптер.
func naiveDialWithPool(pool *naiveH2Pool, targetHost string, targetPort int) (net.Conn, error) {
	cfg := pool.cfg
	cc, err := pool.getCC()
	if err != nil {
		return nil, err
	}

	// Полнодуплексный HTTP/2 CONNECT: тело запроса — пайп без END_STREAM,
	// чтение ответа — resp.Body, запись — pw. Стандартный паттерн для h2 CONNECT.
	pr, pw := io.Pipe()

	auth := base64.StdEncoding.EncodeToString([]byte(cfg.Username + ":" + cfg.Password))
	req, err := http.NewRequest("CONNECT", "https://"+net.JoinHostPort(targetHost, strconv.Itoa(targetPort)), pr)
	if err != nil {
		pw.Close()
		return nil, err
	}
	req.Header.Set("Proxy-Authorization", "Basic "+auth)
	req.Header.Set("Host", net.JoinHostPort(targetHost, strconv.Itoa(targetPort)))
	// доп. заголовки конфига (extra-headers панелей). Защищённые имена
	// молча пропускаем: Host/Proxy-Authorization формируются самим диалом,
	// framing-заголовки транспорта менять не должен.
	for _, h := range cfg.Headers {
		switch strings.ToLower(h.Name) {
		case "host", "proxy-authorization", "content-length", "connection", "transfer-encoding":
			continue
		}
		req.Header.Set(h.Name, h.Value)
	}

	// RoundTrip стримом на общем ClientConn. Если конн умер (GOAWAY/обрыв),
	// закрываем пул и повторяем один раз на свежем конне: тело-пайп ещё
	// не читалось, повтор запроса безопасен.
	var resp *http.Response
	for attempt := 0; attempt < 2; attempt++ {
		resp, err = cc.RoundTrip(req)
		if err == nil {
			break
		}
		if cc.CanTakeNewRequest() {
			break // ошибка стрима, конн жив — ретрай не поможет
		}
		pool.reset(cc)
		cc, err = pool.getCC()
		if err != nil {
			break
		}
	}
	if err != nil {
		pw.Close()
		return nil, err
	}

	if resp.StatusCode != 200 {
		resp.Body.Close()
		pw.Close()
		return nil, fmt.Errorf("upstream proxy returned status %d", resp.StatusCode)
	}

	// Туннель закрывает ТОЛЬКО свой стрим: resp.Body + pw.
	// Общий ClientConn закрывают naiveStop или пересоздание пула.
	return &naiveConn{
		reader: resp.Body,
		writer: pw,
		closer: func() {
			resp.Body.Close()
			pw.Close()
		},
	}, nil
}

// naiveDial удалён (мёртвый код): в ядре и тестах вызовов нет —
// диал всегда идёт через naiveDialFromConfig/naiveDialWithPool.

type naiveConn struct {
	reader io.Reader
	writer io.Writer
	closer func()
}

func (c *naiveConn) Read(b []byte) (n int, err error)  { return c.reader.Read(b) }
func (c *naiveConn) Write(b []byte) (n int, err error) { return c.writer.Write(b) }
func (c *naiveConn) Close() error                      { c.closer(); return nil }
func (c *naiveConn) LocalAddr() net.Addr               { return nil }
func (c *naiveConn) RemoteAddr() net.Addr              { return nil }

// Дедлайны no-op: базовое соединение общее для всех стримов пула,
// SetDeadline на нём сломал бы соседние туннели. От зависаний при
// создании защищает контекст-таймаут в naiveH2Pool.getCC.
func (c *naiveConn) SetDeadline(t time.Time) error      { return nil }
func (c *naiveConn) SetReadDeadline(t time.Time) error  { return nil }
func (c *naiveConn) SetWriteDeadline(t time.Time) error { return nil }

func naiveStop() {
	naiveMu.Lock()
	defer naiveMu.Unlock()

	if naiveListener != nil {
		_ = naiveListener.Close()
	}
	for conn := range activeConns {
		conn.Close()
	}
	activeConns = make(map[net.Conn]struct{})
	if naivePool != nil {
		naivePool.close()
		naivePool = nil
	}
	naiveListener = nil
	if stopSignalChan != nil {
		close(stopSignalChan)
		stopSignalChan = nil
	}
}

// naiveTunnelWrapper — JSON-обёртка профиля naive: {"naive":{...},"remarks":name}.
// Секция naive — NaiveConfig (naiveStart).
type naiveTunnelWrapper struct {
	Routing json.RawMessage `json:"kagiRouting"`
	Naive   json.RawMessage `json:"naive"`
	Remarks string          `json:"remarks"`
}

// startNaiveTunnel поднимает naive-адаптер (локальный SOCKS5) и запускает Xray
// с TUN-инбаундом, заворачивая весь трафик в SOCKS5-outbound на адаптер.
// wrapperJSON — обёртка {"naive":{server,port,username,password},"remarks":name}.
// Возвращает "ok" при успехе; при ошибке — nil и текст в errOut
// (освобождается через freeString). При ошибке запуска Xray адаптер гасится.
//
//export startNaiveTunnel
func startNaiveTunnel(wrapperJSON *C.char, errOut **C.char) (ret *C.char) {
	ret = nil
	ret = nil
	applyCoreMemLimits() // лимиты памяти — до build/хендшейка (scrypt) и Xray
	defer func() {
		if r := recover(); r != nil {
			logPanic("startNaiveTunnel", r)
			stopXray() // паника обходит штатный cleanup — гасим полу-поднятое
			*errOut = C.CString(panicErr(r))
			ret = nil
		}
	}()
	var w naiveTunnelWrapper
	if err := json.Unmarshal([]byte(C.GoString(wrapperJSON)), &w); err != nil {
		*errOut = C.CString(shortError("startNaiveTunnel: " + err.Error()))
		return nil
	}
	if len(w.Naive) == 0 || string(w.Naive) == "null" {
		*errOut = C.CString("startNaiveTunnel: missing naive section")
		return nil
	}

	addr, err := naiveStart(string(w.Naive))
	if err != nil {
		*errOut = C.CString(shortError("startNaiveTunnel: " + err.Error()))
		return nil
	}
	host, portStr, err := net.SplitHostPort(addr)
	if err != nil {
		naiveStop()
		*errOut = C.CString(shortError("startNaiveTunnel: " + err.Error()))
		return nil
	}
	port, err := strconv.Atoi(portStr)
	if err != nil {
		naiveStop()
		*errOut = C.CString(shortError("startNaiveTunnel: " + err.Error()))
		return nil
	}

	prepared, err := wrapperXrayConfig(host, port, false, w.Routing)
	if err != nil {
		naiveStop()
		*errOut = C.CString(shortError("startNaiveTunnel: " + err.Error()))
		return nil
	}
	if err := startXrayInternal(prepared); err != nil {
		naiveStop()
		*errOut = C.CString(shortError("startNaiveTunnel: " + err.Error()))
		return nil
	}
	*errOut = nil
	return C.CString("ok")
}

func wrapperXrayConfig(host string, port int, udp bool, routing json.RawMessage) (string, error) {
	raw, err := json.Marshal(tunnelSocksXrayConfig(host, port, udp))
	if err != nil || len(routing) == 0 {
		return string(raw), err
	}
	return transformXrayConfig(string(raw), string(routing))
}

// tunnelSocksXrayConfig — протокольно-нейтральный Xray-конфиг туннеля для
// локальных SOCKS5-адаптеров (naive и mieru): TUN-инбаунд (utun9, sniffing
// routeOnly) + SOCKS5-outbound на адаптер (tag "proxy"), freedom ("direct"),
// blackhole ("block") и dns-out, перехват TUN-DNS (:53 tcp,udp) в dns-out
// первым правилом, terminal-правило tcp,udp -> proxy, DNS-over-HTTPS
// Cloudflare в IPv4. Параметр udpProxy:
// false (naive — сервер HTTP/2, путь TCP-only): вторым правилом весь
// прочий UDP (QUIC и т.п.) глушится в block;
// true (mieru — адаптер обслуживает UDP ASSOCIATE): правило block для UDP
// не добавляется, UDP уходит в proxy по terminal-правилу.
func tunnelSocksXrayConfig(socksHost string, socksPort int, udpProxy bool) map[string]any {
	rules := []any{
		map[string]any{"type": "field", "inboundTag": []any{"tun"}, "port": "53", "network": "tcp,udp", "outboundTag": "dns-out"},
	}
	if !udpProxy {
		rules = append(rules, map[string]any{"type": "field", "network": "udp", "outboundTag": "block"})
	}
	rules = append(rules, map[string]any{"type": "field", "network": "tcp,udp", "outboundTag": "proxy"})
	return map[string]any{
		"inbounds": []any{
			map[string]any{
				"tag":      "tun",
				"port":     0,
				"protocol": "tun",
				"settings": map[string]any{"mtu": 1500, "name": "utun9"},
				"sniffing": map[string]any{
					"enabled":      true,
					"destOverride": []any{"http", "tls", "quic"},
					"routeOnly":    true,
				},
			},
		},
		"outbounds": []any{
			map[string]any{
				"tag":      "proxy",
				"protocol": "socks",
				"settings": map[string]any{
					"servers": []any{
						map[string]any{"address": socksHost, "port": socksPort},
					},
				},
			},
			map[string]any{"tag": "dns-out", "protocol": "dns"},
			map[string]any{"tag": "direct", "protocol": "freedom", "settings": map[string]any{"domainStrategy": "UseIPv4"}},
			map[string]any{"tag": "block", "protocol": "blackhole"},
		},
		"routing": map[string]any{"rules": rules},
		"dns": map[string]any{
			"servers": []any{
				map[string]any{"address": "https://1.1.1.1/dns-query", "queryStrategy": "UseIPv4"},
			},
			"queryStrategy": "UseIPv4",
		},
	}
}

//export startNaive
func startNaive(configJSON *C.char, errOut **C.char) (ret *C.char) {
	ret = nil
	defer func() {
		if r := recover(); r != nil {
			logPanic("startNaive", r)
			*errOut = C.CString(panicErr(r))
			ret = nil
		}
	}()
	addr, err := naiveStart(C.GoString(configJSON))
	if err != nil {
		*errOut = C.CString("startNaive: " + err.Error())
		return nil
	}
	return C.CString(addr)
}

//export stopNaive
func stopNaive() {
	defer recoverVoidLog("stopNaive")
	naiveStop()
}

// parseNaiveLink — разбор naive-ссылки (формат панелей Bedolaga/hiddify):
//
//	naive+https://user:pass@host[:port]/?padding=true&extra-headers=X-API-Key%3Avalue&sni=name
//
// Параметры query:
//   - sni — serverName TLS (кладётся в NaiveConfig.SNI);
//   - padding — true/1/yes/on → NaiveConfig.Padding (принимается, транспортом
//     не используется — padding в naive управляется сервером);
//   - insecure/allow-insecure — пропуск проверки сертификата (self-signed);
//   - extra-headers — URL-encoded «Key:Value»; несколько заголовков через
//     запятую в одном параметре или повторением параметра. Битые записи
//     (без ':'/пустое имя) пропускаются толерантно.
//
// Имя профиля — #fragment (percent-decoded), иначе host. Порт по умолчанию
// 443. Возвращает JSON-обёртку {"naive":{...},"remarks":name} — тот же
// формат, что принимает startNaiveTunnel/pingOne. Ссылки без пароля или
// без userinfo — ошибка. Reference-реализация для парсера приложения
// (Swift-сторона строит ту же обёртку).
func parseNaiveLink(link string) (string, error) {
	u, err := url.Parse(strings.TrimSpace(link))
	if err != nil {
		return "", fmt.Errorf("parse link: %w", err)
	}
	switch strings.ToLower(u.Scheme) {
	case "naive+https", "naive":
	default:
		return "", fmt.Errorf("unsupported scheme %q", u.Scheme)
	}
	if u.User == nil {
		return "", errors.New("userinfo (user:pass@) required")
	}
	username := u.User.Username()
	password, hasPassword := u.User.Password()
	if username == "" || !hasPassword || password == "" {
		return "", errors.New("username and password required")
	}
	host := u.Hostname()
	if host == "" {
		return "", errors.New("host required")
	}
	port := 443
	if p := u.Port(); p != "" {
		v, err := strconv.Atoi(p)
		if err != nil || v < 1 || v > 65535 {
			return "", errors.New("invalid port")
		}
		port = v
	}

	cfg := NaiveConfig{Server: host, Port: port, Username: username, Password: password}
	for key, vals := range u.Query() {
		switch strings.ToLower(key) {
		case "sni":
			for _, v := range vals {
				if v != "" {
					cfg.SNI = v
				}
			}
		case "padding":
			cfg.Padding = len(vals) > 0 && naiveParseBool(vals[len(vals)-1])
		case "insecure", "insecure-skip-verify", "allow-insecure", "allowinsecure":
			cfg.InsecureSkipVerify = len(vals) > 0 && naiveParseBool(vals[len(vals)-1])
		case "extra-headers", "extraheaders", "extra_headers":
			for _, v := range vals {
				cfg.Headers = append(cfg.Headers, naiveParseExtraHeaders(v)...)
			}
		}
	}
	if err := cfg.Validate(); err != nil {
		return "", fmt.Errorf("validation: %w", err)
	}

	name := u.Fragment
	if name == "" {
		name = host
	}
	raw, err := json.Marshal(cfg)
	if err != nil {
		return "", err
	}
	out, err := json.Marshal(naiveTunnelWrapper{Naive: raw, Remarks: name})
	if err != nil {
		return "", err
	}
	return string(out), nil
}

// naiveParseExtraHeaders — заголовки одного значения extra-headers:
// запятая разделяет записи (панели кодируют каждую как Key%3AValue),
// каждая запись URL-декодируется и режется по первому ':'. Записи без ':'
// или с пустым именем пропускаются.
func naiveParseExtraHeaders(raw string) []NaiveHeader {
	var out []NaiveHeader
	for _, part := range strings.Split(raw, ",") {
		if dec, err := url.QueryUnescape(strings.TrimSpace(part)); err == nil {
			part = dec
		}
		name, val, ok := strings.Cut(part, ":")
		name = strings.TrimSpace(name)
		if !ok || name == "" {
			continue
		}
		out = append(out, NaiveHeader{Name: name, Value: val})
	}
	return out
}

// naiveParseBool — толерантный парсинг padding: true/1/yes/on (без учёта
// регистра); всё прочее — false.
func naiveParseBool(v string) bool {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "true", "1", "yes", "on":
		return true
	}
	return false
}
