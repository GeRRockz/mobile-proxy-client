package main

import (
	"encoding/binary"
	"encoding/json"
	"io"
	"net"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/p1neappleXpress/OpenFlux/utils"
)

// TestOpenFluxManual — ручной диагностический тест openflux-адаптера против
// реального exit. Запускается только при установленной OPENFLUX_URL, иначе
// пропускается:
//
//	OPENFLUX_URL='openflux://v1/...' OPENFLUX_TARGET=api.ipify.org:80 \
//		go test -run TestOpenFluxManual -v
//
// OPENFLUX_URL — ссылка openflux:// (как в обёртке startOpenFluxTunnel, но
// без запуска Xray). Секретную ссылку в код и логи не вставлять — только
// в переменную окружения. OPENFLUX_TARGET — цель CONNECT в виде host:port
// (дефолт api.ipify.org:80); через HTTP GET / по телу ответа виден exit-IP.
func TestOpenFluxManual(t *testing.T) {
	link := os.Getenv("OPENFLUX_URL")
	if link == "" {
		t.Skip("OPENFLUX_URL not set")
	}
	// OPENFLUX_DEBUG=2 — их debug-уровень (utils.SetLevel): детальные
	// логи носителей (avito/cups) для диагностики с реальной нодой
	if v := os.Getenv("OPENFLUX_DEBUG"); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			utils.SetLevel(n)
		}
	}

	target := os.Getenv("OPENFLUX_TARGET")
	if target == "" {
		target = "api.ipify.org:80"
	}
	host, portStr, err := net.SplitHostPort(target)
	if err != nil {
		t.Fatalf("OPENFLUX_TARGET %q: %v", target, err)
	}
	port, err := strconv.Atoi(portStr)
	if err != nil || port < 1 || port > 65535 {
		t.Fatalf("OPENFLUX_TARGET %q: invalid port %q", target, portStr)
	}

	cfgJSON, err := json.Marshal(OpenFluxConfig{URL: link})
	if err != nil {
		t.Fatalf("marshal config JSON: %v", err)
	}

	t.Logf("target: %s", target)

	addr, err := openfluxStart(string(cfgJSON))
	if err != nil {
		t.Fatalf("openfluxStart: %v", err)
	}
	defer openfluxStop()
	t.Logf("local socks5: %s", addr)
	// хендшейк в фоне — ждём готовности (адаптер отвечает сразу, состояние
	// отслеживает watcher)
	openfluxWaitState(t, ofStateConnected, 45*time.Second)
	t.Logf("live carriers: %v", openfluxLiveTransports())

	// greeting no-auth + CONNECT (ATYP domain) через хелпер naive-тестов
	conn, err := socks5Connect(t, addr, host, port)
	if err != nil {
		t.Fatalf("socks5Connect: %v", err)
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(30 * time.Second))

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
		t.Logf("live carriers: %v", openfluxLiveTransports())
		t.Fatal("empty http response: TCP через туннель поднялся (CONNECT прошёл, " +
			"нода ответила хендшейком), но нода закрыла соединение без данных — " +
			"скорее всего её L4-форвардер не смог диалить цель (лог ноды " +
			"[EXIT] dial <target> failed); api.ipify.org:80 может быть недоступен " +
			"с ноды — попробуй OPENFLUX_TARGET с досягаемым из ноды host:port")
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

// TestOpenFluxManualUDP — ручной диагностический тест UDP ASSOCIATE
// адаптера против реального exit. Запускается только при установленной
// OPENFLUX_URL, иначе пропускается:
//
//	OPENFLUX_URL='openflux://v1/...' OPENFLUX_DNS=77.88.8.8:53 \
//		go test -run TestOpenFluxManualUDP -v
//
// Сценарий: openfluxStart → TCP control conn к локальному SOCKS5 →
// greeting no-auth → UDP ASSOCIATE → BND → UDP-сокет к BND → DNS-запрос
// A-записи example.com датаграммой с SOCKS5 UDP-заголовком на OPENFLUX_DNS
// (дефолт 77.88.8.8:53, Яндекс.DNS). Проверяется ответ: dest совпал,
// payload — DNS-ответ с нашим id и ANCOUNT > 0.
func TestOpenFluxManualUDP(t *testing.T) {
	link := os.Getenv("OPENFLUX_URL")
	if link == "" {
		t.Skip("OPENFLUX_URL not set")
	}
	if v := os.Getenv("OPENFLUX_DEBUG"); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			utils.SetLevel(n)
		}
	}

	dns := os.Getenv("OPENFLUX_DNS")
	if dns == "" {
		dns = "77.88.8.8:53"
	}
	dnsHost, dnsPortStr, err := net.SplitHostPort(dns)
	if err != nil {
		t.Fatalf("OPENFLUX_DNS %q: %v", dns, err)
	}
	dnsPort, err := strconv.Atoi(dnsPortStr)
	if err != nil || dnsPort < 1 || dnsPort > 65535 {
		t.Fatalf("OPENFLUX_DNS %q: invalid port %q", dns, dnsPortStr)
	}

	cfgJSON, err := json.Marshal(OpenFluxConfig{URL: link})
	if err != nil {
		t.Fatalf("marshal config JSON: %v", err)
	}

	t.Logf("dns: %s", dns)

	addr, err := openfluxStart(string(cfgJSON))
	if err != nil {
		t.Fatalf("openfluxStart: %v", err)
	}
	defer openfluxStop()
	t.Logf("local socks5: %s", addr)
	// хендшейк в фоне — ждём готовности
	openfluxWaitState(t, ofStateConnected, 45*time.Second)

	// TCP control conn → greeting no-auth → UDP ASSOCIATE (ATYP IPv4, 0.0.0.0:0)
	ctrl, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatalf("control dial: %v", err)
	}
	defer ctrl.Close()
	_ = ctrl.SetDeadline(time.Now().Add(30 * time.Second))
	if _, err := ctrl.Write([]byte{0x05, 0x01, 0x00}); err != nil {
		t.Fatalf("greeting write: %v", err)
	}
	resp := make([]byte, 2)
	if _, err := io.ReadFull(ctrl, resp); err != nil {
		t.Fatalf("greeting read: %v", err)
	}
	if resp[0] != 0x05 || resp[1] != 0x00 {
		t.Fatalf("greeting rejected: %v", resp)
	}
	if _, err := ctrl.Write([]byte{0x05, 0x03, 0x00, 0x01, 0, 0, 0, 0, 0, 0}); err != nil {
		t.Fatalf("associate write: %v", err)
	}
	rep := make([]byte, 10)
	if _, err := io.ReadFull(ctrl, rep); err != nil {
		t.Fatalf("associate reply read: %v", err)
	}
	if rep[1] != 0x00 {
		t.Fatalf("udp associate failed, rep=%d", rep[1])
	}
	bnd := &net.UDPAddr{IP: net.IP(rep[4:8]), Port: int(binary.BigEndian.Uint16(rep[8:10]))}
	t.Logf("bnd: %s", bnd)

	uc, err := net.DialUDP("udp", &net.UDPAddr{IP: net.IP{127, 0, 0, 1}}, bnd)
	if err != nil {
		t.Fatalf("udp dial: %v", err)
	}
	defer uc.Close()
	_ = uc.SetDeadline(time.Now().Add(20 * time.Second))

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

	// датаграмма = SOCKS5 UDP-заголовок (dest из OPENFLUX_DNS) + payload
	datagram := append(socksUDPHeader(dnsHost, dnsPort), dnsQuery...)
	if _, err := uc.Write(datagram); err != nil {
		t.Fatalf("write udp: %v", err)
	}

	buf := make([]byte, 65536)
	n, err := uc.Read(buf)
	if err != nil {
		t.Fatalf("read udp: %v", err)
	}
	// ответ приходит полной SOCKS5-датаграммой (заголовок добавляет
	// обобщённый socks5Server), парсим её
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
