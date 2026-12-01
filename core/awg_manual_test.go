package main

import (
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"
)

// TestAwgManual — ручной диагностический тест awg-адаптера против реального
// сервера AmneziaWG. Запускается только при установленной AWG_URL, иначе
// пропускается:
//
//	AWG_URL=vpn://... AWG_TARGET=api.ipify.org:80 \
//		go test -run TestAwgManual -v
//
// AWG_URL — ссылка Amnezia (vpn:// + base64url(qCompress(JSON))), как в
// обёртке startAwgTunnel (но без запуска Xray). AWG_TARGET — цель CONNECT
// в виде host:port (дефолт api.ipify.org:80); по телу ответа HTTP GET /
// виден exit-IP сервера.
func TestAwgManual(t *testing.T) {
	link := os.Getenv("AWG_URL")
	if link == "" {
		t.Skip("AWG_URL not set")
	}

	target := os.Getenv("AWG_TARGET")
	if target == "" {
		target = "api.ipify.org:80"
	}
	host, portStr, err := net.SplitHostPort(target)
	if err != nil {
		t.Fatalf("AWG_TARGET %q: %v", target, err)
	}
	port, err := strconv.Atoi(portStr)
	if err != nil || port < 1 || port > 65535 {
		t.Fatalf("AWG_TARGET %q: invalid port %q", target, portStr)
	}

	cfgJSON, err := json.Marshal(AWGLinkConfig{URL: link})
	if err != nil {
		t.Fatalf("marshal config JSON: %v", err)
	}

	t.Logf("target: %s", target)

	addr, err := awgStart(string(cfgJSON))
	if err != nil {
		t.Fatalf("awgStart: %v", err)
	}
	defer awgStop()
	t.Logf("local socks5: %s", addr)

	// greeting no-auth + CONNECT (ATYP domain) через хелпер naive-тестов
	conn, err := socks5Connect(t, addr, host, port)
	if err != nil {
		t.Fatalf("socks5Connect: %v", err)
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(20 * time.Second))

	// HTTP/1.1 GET / — с Host и Connection: close, читаем ответ до EOF
	req := "GET / HTTP/1.1\r\nHost: " + host + "\r\nConnection: close\r\n\r\n"
	if _, err := conn.Write([]byte(req)); err != nil {
		t.Fatalf("write http request: %v", err)
	}
	resp, err := io.ReadAll(conn)
	if err != nil {
		t.Fatalf("read http response: %v", err)
	}
	if len(resp) == 0 {
		t.Fatal("empty http response")
	}
	status := resp
	if idx := strings.Index(string(resp), "\r\n"); idx >= 0 {
		status = resp[:idx]
	}
	body := string(resp)
	if sep := strings.Index(body, "\r\n\r\n"); sep >= 0 {
		body = body[sep+4:]
	}
	t.Logf("status: %s", status)
	t.Logf("body: %s", strings.TrimSpace(body))
}

// TestAwgManualUDP — ручной диагностический тест UDP ASSOCIATE awg-адаптера
// против реального сервера. Запускается только при установленной AWG_URL:
//
//	AWG_URL=vpn://... AWG_DNS=77.88.8.8:53 go test -run TestAwgManualUDP -v
//
// Сценарий: awgStart → TCP control conn → greeting no-auth → UDP ASSOCIATE
// → BND → UDP-сокет к BND → DNS-запрос A-записи example.com датаграммой с
// SOCKS5 UDP-заголовком на AWG_DNS (дефолт 77.88.8.8:53, Яндекс.DNS).
func TestAwgManualUDP(t *testing.T) {
	link := os.Getenv("AWG_URL")
	if link == "" {
		t.Skip("AWG_URL not set")
	}

	dns := os.Getenv("AWG_DNS")
	if dns == "" {
		dns = "77.88.8.8:53"
	}
	dnsHost, dnsPortStr, err := net.SplitHostPort(dns)
	if err != nil {
		t.Fatalf("AWG_DNS %q: %v", dns, err)
	}
	dnsPort, err := strconv.Atoi(dnsPortStr)
	if err != nil || dnsPort < 1 || dnsPort > 65535 {
		t.Fatalf("AWG_DNS %q: invalid port %q", dns, dnsPortStr)
	}

	cfgJSON, err := json.Marshal(AWGLinkConfig{URL: link})
	if err != nil {
		t.Fatalf("marshal config JSON: %v", err)
	}

	t.Logf("dns: %s", dns)

	addr, err := awgStart(string(cfgJSON))
	if err != nil {
		t.Fatalf("awgStart: %v", err)
	}
	defer awgStop()
	t.Logf("local socks5: %s", addr)

	// TCP control conn → greeting → UDP ASSOCIATE → BND
	uc, ctrl, err := socksUDPAssociate(t, addr)
	if err != nil {
		t.Fatalf("udp associate: %v", err)
	}
	defer uc.Close()
	defer ctrl.Close()

	// минимальный DNS query: A-запись example.com
	// id=0x1234, flags=0x0100 (RD), qdcount=1, QNAME, QTYPE=A, QCLASS=IN
	dnsQuery := []byte{
		0x12, 0x34, // id
		0x01, 0x00, // flags: RD
		0x00, 0x01, // qdcount
		0x00, 0x00, // ancount
		0x00, 0x00, // nscount
		0x00, 0x00, // arcount
		0x07, 'e', 'x', 'a', 'm', 'p', 'l', 'e', // QNAME label "example"
		0x03, 'c', 'o', 'm', // QNAME label "com"
		0x00,       // QNAME root
		0x00, 0x01, // QTYPE A
		0x00, 0x01, // QCLASS IN
	}

	// датаграмма = SOCKS5 UDP-заголовок (dest из AWG_DNS) + payload
	datagram := append(socksUDPHeader(dnsHost, dnsPort), dnsQuery...)
	if _, err := uc.Write(datagram); err != nil {
		t.Fatalf("write udp: %v", err)
	}

	buf := make([]byte, 65536)
	n, err := uc.Read(buf)
	if err != nil {
		t.Fatalf("read udp: %v", err)
	}
	// ответ приходит полной SOCKS5-датаграммой (как в mieru — адаптер
	// оборачивает датаграмму заголовком dest), парсим её
	host, port, payload, ok := parseSocksUDPDatagram(buf[:n])
	if !ok {
		t.Fatalf("reply is not a socks5 udp datagram: %x", buf[:n])
	}
	if net.JoinHostPort(host, strconv.Itoa(port)) != dns {
		t.Fatalf("reply dest = %s:%d, want %s", host, port, dns)
	}
	if len(payload) < 12 || payload[0] != 0x12 || payload[1] != 0x34 {
		t.Fatalf("payload is not a reply to our dns query (id): %x", payload[:min(12, len(payload))])
	}
	ancount := binary.BigEndian.Uint16(payload[6:8])
	t.Logf("ancount: %d", ancount)
	if ancount == 0 {
		t.Fatalf("no dns answers in reply: %x", payload)
	}
}

// socksUDPAssociate: greeting no-auth → UDP ASSOCIATE (ATYP IPv4, 0.0.0.0:0)
// к локальному SOCKS5 адаптера. Возвращает UDP-сокет к BND и control-конн
// (оба закрывает вызывающий).
func socksUDPAssociate(t *testing.T, addr string) (*net.UDPConn, net.Conn, error) {
	t.Helper()

	ctrl, err := net.Dial("tcp", addr)
	if err != nil {
		return nil, nil, err
	}
	_ = ctrl.SetDeadline(time.Now().Add(20 * time.Second))
	if _, err := ctrl.Write([]byte{0x05, 0x01, 0x00}); err != nil {
		ctrl.Close()
		return nil, nil, err
	}
	resp := make([]byte, 2)
	if _, err := io.ReadFull(ctrl, resp); err != nil {
		ctrl.Close()
		return nil, nil, err
	}
	if resp[0] != 0x05 || resp[1] != 0x00 {
		ctrl.Close()
		return nil, nil, fmt.Errorf("greeting rejected: %v", resp)
	}
	if _, err := ctrl.Write([]byte{0x05, 0x03, 0x00, 0x01, 0, 0, 0, 0, 0, 0}); err != nil {
		ctrl.Close()
		return nil, nil, err
	}
	rep := make([]byte, 10)
	if _, err := io.ReadFull(ctrl, rep); err != nil {
		ctrl.Close()
		return nil, nil, err
	}
	if rep[1] != 0x00 {
		ctrl.Close()
		return nil, nil, fmt.Errorf("udp associate failed, rep=%d", rep[1])
	}
	bnd := &net.UDPAddr{IP: net.IP(rep[4:8]), Port: int(binary.BigEndian.Uint16(rep[8:10]))}
	t.Logf("bnd: %s", bnd)

	uc, err := net.DialUDP("udp", &net.UDPAddr{IP: net.IP{127, 0, 0, 1}}, bnd)
	if err != nil {
		ctrl.Close()
		return nil, nil, err
	}
	_ = uc.SetDeadline(time.Now().Add(15 * time.Second))
	return uc, ctrl, nil
}
