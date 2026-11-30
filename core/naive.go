package main

/*
#include <stdlib.h>
*/
import "C"

import (
	"crypto/tls"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strconv"
	"sync"
	"time"

	utls "github.com/refraction-networking/utls"
	"golang.org/x/net/http2"
)

var (
	naiveMu        sync.Mutex
	naiveListener  net.Listener
	activeConns    = make(map[net.Conn]struct{})
	stopSignalChan chan struct{}
	naiveConfig    *NaiveConfig
)

type NaiveConfig struct {
	Server   string `json:"server"`
	Port     int    `json:"port"`
	Username string `json:"username"`
	Password string `json:"password"`
	// InsecureSkipVerify — отключить проверку сертификата (тестовые серверы).
	InsecureSkipVerify bool `json:"insecureSkipVerify,omitempty"`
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
	stopSignalChan = make(chan struct{})

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return "", fmt.Errorf("listen: %w", err)
	}
	naiveListener = ln

	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				select {
				case <-stopSignalChan:
					return
				default:
					continue
				}
			}
			go handleSocks5(conn)
		}
	}()

	return ln.Addr().(*net.TCPAddr).String(), nil
}

func socksReply(code byte) []byte {
	// VER=5, REP=code, RSV=0, ATYP=IPv4, BND 0.0.0.0:0
	return []byte{0x05, code, 0x00, 0x01, 0, 0, 0, 0, 0, 0}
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

func naiveDialFromConfig(cfg *NaiveConfig, targetHost string, targetPort int) (net.Conn, error) {
	dialer := &net.Dialer{Timeout: 10 * time.Second}
	tcpConn, err := dialer.Dial("tcp", net.JoinHostPort(cfg.Server, strconv.Itoa(cfg.Port)))
	if err != nil {
		return nil, err
	}

	tlsConf := &utls.Config{
		ServerName:         cfg.Server,
		NextProtos:         []string{"h2"},
		InsecureSkipVerify: cfg.InsecureSkipVerify,
	}

	uConn := utls.UClient(tcpConn, tlsConf, utls.HelloChrome_Auto)
	if err := uConn.Handshake(); err != nil {
		tcpConn.Close()
		return nil, err
	}

	tr := &http2.Transport{
		TLSClientConfig: &tls.Config{InsecureSkipVerify: true},
	}

	// Полнодуплексный HTTP/2 CONNECT: тело запроса — пайп без END_STREAM,
	// чтение ответа — resp.Body, запись — pw. Стандартный паттерн для h2 CONNECT.
	pr, pw := io.Pipe()

	auth := base64.StdEncoding.EncodeToString([]byte(cfg.Username + ":" + cfg.Password))
	req, err := http.NewRequest("CONNECT", "https://"+net.JoinHostPort(targetHost, strconv.Itoa(targetPort)), pr)
	if err != nil {
		uConn.Close()
		return nil, err
	}
	req.Header.Set("Proxy-Authorization", "Basic "+auth)
	req.Header.Set("Host", net.JoinHostPort(targetHost, strconv.Itoa(targetPort)))

	cc, err := tr.NewClientConn(uConn)
	if err != nil {
		uConn.Close()
		return nil, err
	}

	resp, err := cc.RoundTrip(req)
	if err != nil {
		uConn.Close()
		pw.Close()
		return nil, err
	}

	if resp.StatusCode != 200 {
		resp.Body.Close()
		uConn.Close()
		pw.Close()
		return nil, fmt.Errorf("upstream proxy returned status %d", resp.StatusCode)
	}

	return &naiveConn{
		reader: resp.Body,
		writer: pw,
		conn:   uConn,
		closer: func() {
			uConn.Close()
			pw.Close()
		},
	}, nil
}

func naiveDial(cfg NaiveConfig, host string, port int) (net.Conn, error) {
	return naiveDialFromConfig(&cfg, host, port)
}

type naiveConn struct {
	reader io.Reader
	writer io.Writer
	closer func()
	conn   net.Conn // нижележащий (для дедлайнов); может быть nil
}

func (c *naiveConn) Read(b []byte) (n int, err error)  { return c.reader.Read(b) }
func (c *naiveConn) Write(b []byte) (n int, err error) { return c.writer.Write(b) }
func (c *naiveConn) Close() error                      { c.closer(); return nil }
func (c *naiveConn) LocalAddr() net.Addr               { return nil }
func (c *naiveConn) RemoteAddr() net.Addr              { return nil }
func (c *naiveConn) SetDeadline(t time.Time) error {
	if c.conn != nil {
		return c.conn.SetDeadline(t)
	}
	return nil
}

func (c *naiveConn) SetReadDeadline(t time.Time) error {
	if c.conn != nil {
		return c.conn.SetReadDeadline(t)
	}
	return nil
}

func (c *naiveConn) SetWriteDeadline(t time.Time) error {
	if c.conn != nil {
		return c.conn.SetWriteDeadline(t)
	}
	return nil
}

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
	naiveListener = nil
	stopSignalChan = make(chan struct{})
}

// naiveTunnelWrapper — JSON-обёртка профиля naive: {"naive":{...},"remarks":name}.
// Секция naive — NaiveConfig (naiveStart).
type naiveTunnelWrapper struct {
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
func startNaiveTunnel(wrapperJSON *C.char, errOut **C.char) *C.char {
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

	raw, err := json.Marshal(naiveXrayConfig(host, port))
	if err != nil {
		naiveStop()
		*errOut = C.CString(shortError("startNaiveTunnel: " + err.Error()))
		return nil
	}
	if err := startXrayInternal(string(raw)); err != nil {
		naiveStop()
		*errOut = C.CString(shortError("startNaiveTunnel: " + err.Error()))
		return nil
	}
	*errOut = nil
	return C.CString("ok")
}

// naiveXrayConfig — Xray-конфиг туннеля naive: TUN-инбаунд (utun9, sniffing
// routeOnly) + SOCKS5-outbound на локальный адаптер (tag "proxy"), freedom
// ("direct"), blackhole ("block") и dns-out, перехват TUN-DNS (:53 tcp,udp)
// в dns-out первым правилом, затем блокировка прочего UDP (QUIC и т.п. —
// naive-путь TCP-only: SOCKS5 без UDP ASSOCIATE, сервер только HTTP/2),
// terminal-правило tcp,udp -> proxy, DNS-over-HTTPS Cloudflare в IPv4.
func naiveXrayConfig(socksHost string, socksPort int) map[string]any {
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
		"routing": map[string]any{
			"rules": []any{
				map[string]any{"type": "field", "inboundTag": []any{"tun"}, "port": "53", "network": "tcp,udp", "outboundTag": "dns-out"},
				map[string]any{"type": "field", "network": "udp", "outboundTag": "block"},
				map[string]any{"type": "field", "network": "tcp,udp", "outboundTag": "proxy"},
			},
		},
		"dns": map[string]any{
			"servers": []any{
				map[string]any{"address": "https://1.1.1.1/dns-query", "queryStrategy": "UseIPv4"},
			},
			"queryStrategy": "UseIPv4",
		},
	}
}

//export startNaive
func startNaive(configJSON *C.char, errOut **C.char) *C.char {
	addr, err := naiveStart(C.GoString(configJSON))
	if err != nil {
		*errOut = C.CString("startNaive: " + err.Error())
		return nil
	}
	return C.CString(addr)
}

//export stopNaive
func stopNaive() {
	naiveStop()
}
