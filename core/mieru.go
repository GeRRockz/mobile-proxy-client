package main

/*
#include <stdlib.h>
*/
import "C"

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/enfein/mieru/v3/apis/client"
	apicommon "github.com/enfein/mieru/v3/apis/common"
	"github.com/enfein/mieru/v3/pkg/appctl"
	appctlpb "github.com/enfein/mieru/v3/pkg/appctl/appctlpb"
)

var (
	mieruMu         sync.Mutex
	mieruListener   net.Listener
	mieruConns      = make(map[net.Conn]struct{})
	mieruUDPAssocs  = make(map[*mieruUDPAssoc]struct{})
	mieruStopSignal chan struct{}
	mieruClient     client.Client
)

// MieruConfig — секция "mieru" обёртки: ссылка mieru:// (base64 полного
// ClientConfig) или mierus:// (человекочитаемый профиль).
type MieruConfig struct {
	URL string `json:"url"`
}

func (c *MieruConfig) Validate() error {
	if c.URL == "" {
		return errors.New("url is required")
	}
	// Схему сравниваем в нижнем регистре, но саму ссылку передаём в mieru
	// как есть: base64-часть mieru:// регистрозависима.
	lower := strings.ToLower(c.URL)
	if !strings.HasPrefix(lower, "mieru://") && !strings.HasPrefix(lower, "mierus://") {
		return errors.New("url scheme must be mieru:// or mierus://")
	}
	return nil
}

// mieruProfileFromLink строит ClientProfile из ссылки:
// mierus:// — человекочитаемый профиль (appctl.URLToClientProfile);
// mieru:// — base64 protobuf полного ClientConfig (appctl.URLToClientConfig):
// берём профиль с именем ActiveProfile, если задан, иначе первый из Profiles.
func mieruProfileFromLink(rawURL string) (*appctlpb.ClientProfile, error) {
	if strings.HasPrefix(strings.ToLower(rawURL), "mierus://") {
		return appctl.URLToClientProfile(rawURL)
	}
	cfg, err := appctl.URLToClientConfig(rawURL)
	if err != nil {
		return nil, err
	}
	profiles := cfg.GetProfiles()
	if len(profiles) == 0 {
		return nil, errors.New("client config has no profiles")
	}
	if name := cfg.GetActiveProfile(); name != "" {
		for _, p := range profiles {
			if p.GetProfileName() == name {
				return p, nil
			}
		}
		return nil, fmt.Errorf("active profile %q not found", name)
	}
	return profiles[0], nil
}

// mieruTargetAddr — цель SOCKS CONNECT как net.Addr: домен остаётся FQDN
// (резолвит его mieru-сервер, см. apis/model AddrSpec.From), локально не
// резолвим. IPv4/IPv6 из ATYP проходят через String() без изменений.
type mieruTargetAddr struct {
	host string
	port int
}

func (a mieruTargetAddr) Network() string { return "tcp" }
func (a mieruTargetAddr) String() string  { return net.JoinHostPort(a.host, strconv.Itoa(a.port)) }

// mieruUDPTargetAddr — UDP-цель как net.Addr: домен остаётся FQDN (резолвит
// mieru-сервер), Network "udp" — клиент negotiation-ит UDP ASSOCIATE.
type mieruUDPTargetAddr struct {
	host string
	port int
}

func (a mieruUDPTargetAddr) Network() string { return "udp" }
func (a mieruUDPTargetAddr) String() string  { return net.JoinHostPort(a.host, strconv.Itoa(a.port)) }

// readSocksRequestAddr дочитывает после ATYP поле адреса из запроса SOCKS5
// (CONNECT / UDP ASSOCIATE): host (IP-строка или домен) и порт.
func readSocksRequestAddr(r io.Reader, atyp byte) (string, int, error) {
	var host string
	switch atyp {
	case 0x01: // IPv4
		b := make([]byte, 4)
		if _, err := io.ReadFull(r, b); err != nil {
			return "", 0, err
		}
		host = net.IP(b).String()
	case 0x03: // Domain
		lb := make([]byte, 1)
		if _, err := io.ReadFull(r, lb); err != nil {
			return "", 0, err
		}
		b := make([]byte, int(lb[0]))
		if _, err := io.ReadFull(r, b); err != nil {
			return "", 0, err
		}
		host = string(b)
	case 0x04: // IPv6
		b := make([]byte, 16)
		if _, err := io.ReadFull(r, b); err != nil {
			return "", 0, err
		}
		host = net.IP(b).String()
	default:
		return "", 0, errors.New("invalid socks address type")
	}
	pb := make([]byte, 2)
	if _, err := io.ReadFull(r, pb); err != nil {
		return "", 0, err
	}
	return host, int(binary.BigEndian.Uint16(pb)), nil
}

func mieruStart(cfgJSON string) (string, error) {
	var cfg MieruConfig
	if err := json.Unmarshal([]byte(cfgJSON), &cfg); err != nil {
		return "", fmt.Errorf("json unmarshal: %w", err)
	}
	if err := cfg.Validate(); err != nil {
		return "", fmt.Errorf("validation: %w", err)
	}

	profile, err := mieruProfileFromLink(cfg.URL)
	if err != nil {
		return "", fmt.Errorf("profile: %w", err)
	}

	mieruMu.Lock()
	defer mieruMu.Unlock()

	if mieruListener != nil {
		return "", errors.New("mieru already running")
	}

	c := client.NewClient()
	if err := c.Store(&client.ClientConfig{Profile: profile}); err != nil {
		return "", fmt.Errorf("client store: %w", err)
	}
	if err := c.Start(); err != nil {
		return "", fmt.Errorf("client start: %w", err)
	}

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		_ = c.Stop()
		return "", fmt.Errorf("listen: %w", err)
	}

	mieruClient = c
	mieruListener = ln
	mieruStopSignal = make(chan struct{})

	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				select {
				case <-mieruStopSignal:
					return
				default:
					continue
				}
			}
			go handleMieruSocks5(conn)
		}
	}()

	return ln.Addr().(*net.TCPAddr).String(), nil
}

// handleMieruSocks5 — SOCKS5-фронтенд mieru-адаптера: greeting no-auth,
// CONNECT (TCP-путь) и UDP ASSOCIATE (udpAssociate), dial через
// mieruClient.DialContext с сохранением домена как FQDN.
func handleMieruSocks5(conn net.Conn) {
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
	host, port, err := readSocksRequestAddr(conn, hdr[3])
	if err != nil {
		conn.Write(socksReply(0x08))
		return
	}

	mieruMu.Lock()
	c := mieruClient
	mieruMu.Unlock()
	if c == nil {
		conn.Write(socksReply(0x01))
		return
	}

	switch hdr[1] {
	case 0x01: // CONNECT — путь ниже
	case 0x03: // UDP ASSOCIATE: адрес из запроса игнорируем, dest — в заголовках датаграмм
		udpAssociate(conn, c)
		return
	default:
		conn.Write(socksReply(0x07))
		return
	}

	dialCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	upstream, err := c.DialContext(dialCtx, mieruTargetAddr{host: host, port: port})
	if err != nil {
		conn.Write(socksReply(0x01))
		return
	}
	defer upstream.Close()

	mieruMu.Lock()
	mieruConns[upstream] = struct{}{}
	mieruMu.Unlock()
	defer func() {
		mieruMu.Lock()
		delete(mieruConns, upstream)
		mieruMu.Unlock()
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

// Параметры UDP ASSOCIATE: лимит одновременных стримов на associate,
// таймаут диала нового стрима, период idle-репера и порог простоя.
const (
	mieruUDPMaxStreams  = 64
	mieruUDPDialTimeout = 15 * time.Second
	mieruUDPReapPeriod  = 30 * time.Second
	mieruUDPIdleTimeout = 3 * time.Minute
)

// mieruUDPStream — один mieru-стрим на один dest UDP-датаграмм:
// DialContext(udp-addr) + PacketOverStreamTunnel поверх. Границы датаграмм
// сохраняет туннель (своя инкапсуляция 0x00+len+payload+0xff), а СОДЕРЖИМЫМ
// стрима mieru-сервер гоняет ПОЛНЫЕ SOCKS5 UDP-датаграммы (RSV, FRAG, ATYP,
// addr, port, payload — см. pkg/socks5 BidiCopyUDP и RunUDPAssociateLoop):
// dest negotiation-ится при DialContext, но в каждой датаграмме он повторяется
// заголовком, поэтому пишем и читаем датаграммы целиком, не пересобирая.
// lastActivity — unix-время последней датаграммы, его смотрит idle-репер.
type mieruUDPStream struct {
	tunnel       *apicommon.PacketOverStreamTunnel
	lastActivity atomic.Int64
}

// mieruUDPAssoc — состояние одного SOCKS5 UDP ASSOCIATE: локальный UDP-сокет,
// адрес клиента (Xray; фиксируем по первой датаграмме, чужие игнорируем) и
// карта стримов по dest. В mieru ОДИН стрим = ОДИН dest (dest negotiation-ится
// один раз при DialContext, WriteTo туннеля адрес игнорирует), а Xray гоняет
// МНОГО назначений через один associate — поэтому демультиплексируем: на
// каждый уникальный "host:port" из заголовка датаграммы свой ленивый стрим.
type mieruUDPAssoc struct {
	client     client.Client
	pc         *net.UDPConn
	mu         sync.Mutex
	clientAddr net.Addr
	streams    map[string]*mieruUDPStream
}

// socksUDPReply — SOCKS5-ответ с реальным BND-адресом (IPv4): VER, REP, RSV,
// ATYP=IPv4, IP, порт.
func socksUDPReply(code byte, ip net.IP, port int) []byte {
	b := make([]byte, 10)
	b[0], b[1], b[2], b[3] = 0x05, code, 0x00, 0x01
	copy(b[4:8], ip.To4())
	binary.BigEndian.PutUint16(b[8:10], uint16(port))
	return b
}

// socksUDPHeader строит SOCKS5 UDP-заголовок датаграммы (RSV=0, FRAG=0, ATYP
// по виду host: IPv4/IPv6/домен, порт) для указанного dest. В рантайме эти
// заголовки в адаптер приносит Xray (тут они не собираются); используется в
// тестах для крафта клиентских датаграмм.
func socksUDPHeader(host string, port int) []byte {
	if ip := net.ParseIP(host); ip != nil {
		if ip4 := ip.To4(); ip4 != nil {
			b := make([]byte, 10)
			b[3] = 0x01
			copy(b[4:8], ip4)
			binary.BigEndian.PutUint16(b[8:10], uint16(port))
			return b
		}
		b := make([]byte, 22)
		b[3] = 0x04
		copy(b[4:20], ip.To16())
		binary.BigEndian.PutUint16(b[20:22], uint16(port))
		return b
	}
	b := make([]byte, 7+len(host))
	b[3] = 0x03
	b[4] = byte(len(host))
	copy(b[5:], host)
	binary.BigEndian.PutUint16(b[5+len(host):], uint16(port))
	return b
}

// parseSocksUDPDatagram разбирает датаграмму SOCKS5-клиента: RSV(2)=0,
// FRAG=0 (фрагментированные не поддерживаем — Xray не фрагментирует),
// ATYP + addr + port, затем payload. Битые и фрагментированные — ok=false
// (молчаливый дроп в вызывающем коде).
func parseSocksUDPDatagram(b []byte) (host string, port int, payload []byte, ok bool) {
	if len(b) < 4 || b[0] != 0 || b[1] != 0 || b[2] != 0 {
		return "", 0, nil, false
	}
	switch b[3] {
	case 0x01: // IPv4
		if len(b) < 10 {
			return "", 0, nil, false
		}
		host = net.IP(b[4:8]).String()
		port = int(binary.BigEndian.Uint16(b[8:10]))
		return host, port, b[10:], true
	case 0x03: // Domain
		if len(b) < 5 {
			return "", 0, nil, false
		}
		l := int(b[4])
		if len(b) < 7+l {
			return "", 0, nil, false
		}
		host = string(b[5 : 5+l])
		port = int(binary.BigEndian.Uint16(b[5+l : 7+l]))
		return host, port, b[7+l:], true
	case 0x04: // IPv6
		if len(b) < 22 {
			return "", 0, nil, false
		}
		host = net.IP(b[4:20]).String()
		port = int(binary.BigEndian.Uint16(b[20:22]))
		return host, port, b[22:], true
	default:
		return "", 0, nil, false
	}
}

// udpAssociate обслуживает SOCKS5 UDP ASSOCIATE: поднимает локальный UDP-сокет,
// отвечает клиенту его адресом (BND) и гоняет датаграммы между сокетом и
// mieru-стримами (по одному стриму на dest). Control-соединение держим открытым:
// его закрытие клиентом (или закрытие сокета при mieruStop) гасит associate
// вместе со всеми стримами. Регистрируется в mieruUDPAssocs для mieruStop.
func udpAssociate(conn net.Conn, c client.Client) {
	defer conn.Close()

	pc, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IP{127, 0, 0, 1}})
	if err != nil {
		conn.Write(socksReply(0x01))
		return
	}

	assoc := &mieruUDPAssoc{client: c, pc: pc, streams: make(map[string]*mieruUDPStream)}
	mieruMu.Lock()
	mieruUDPAssocs[assoc] = struct{}{}
	mieruMu.Unlock()
	defer func() {
		mieruMu.Lock()
		delete(mieruUDPAssocs, assoc)
		mieruMu.Unlock()
		assoc.close()
	}()

	// REP=0, BND = адрес UDP-сокета (реальные IP/порт)
	local := pc.LocalAddr().(*net.UDPAddr)
	if _, err := conn.Write(socksUDPReply(0x00, local.IP, local.Port)); err != nil {
		return
	}

	// Закрытие control-соединения (клиент погасил туннель) — конец associate.
	ctrlDone := make(chan struct{})
	go func() {
		_, _ = io.Copy(io.Discard, conn)
		close(ctrlDone)
	}()

	// Idle-репер: закрывает стримы, молчащие дольше mieruUDPIdleTimeout.
	reapStop := make(chan struct{})
	go assoc.reaper(reapStop)
	defer close(reapStop)

	done := make(chan struct{})
	go func() {
		defer close(done)
		assoc.serve()
	}()
	select {
	case <-ctrlDone:
	case <-done:
	}
}

// serve — цикл чтения датаграмм из локального сокета: клиента фиксируем по
// первой датаграмме (ответы шлём только ему), чужие адреса игнорируем;
// каждую датаграмму разбираем и пишем payload в стрим её dest.
func (a *mieruUDPAssoc) serve() {
	buf := make([]byte, 65536)
	for {
		n, raddr, err := a.pc.ReadFrom(buf)
		if err != nil {
			return // сокет закрыт (close / mieruStop)
		}
		a.mu.Lock()
		if a.clientAddr == nil {
			a.clientAddr = raddr
		}
		clientAddr := a.clientAddr
		mine := clientAddr.String() == raddr.String()
		a.mu.Unlock()
		if !mine {
			continue
		}

		host, port, _, ok := parseSocksUDPDatagram(buf[:n])
		if !ok {
			continue // RSV!=0, фрагмент или битый заголовок — молча дроп
		}

		key := net.JoinHostPort(host, strconv.Itoa(port))
		a.mu.Lock()
		stream := a.streams[key]
		a.mu.Unlock()
		if stream == nil {
			if a.streamCount() >= mieruUDPMaxStreams {
				continue // лимит стримов — дроп датаграммы, не ошибка
			}
			stream = a.newStream(key, host, port, clientAddr)
			if stream == nil {
				continue // диал не прошёл — дроп
			}
		}
		stream.lastActivity.Store(time.Now().Unix())
		// в туннель — датаграмму ЦЕЛИКОМ (заголовок с dest не снимаем:
		// такой формат ждёт mieru-сервер в RunUDPAssociateLoop)
		if _, err := stream.tunnel.Write(buf[:n]); err != nil {
			a.dropStream(key, stream)
		}
	}
}

// streamCount — текущее число живых стримов (под мьютексом).
func (a *mieruUDPAssoc) streamCount() int {
	a.mu.Lock()
	defer a.mu.Unlock()
	return len(a.streams)
}

// newStream лениво поднимает mieru-стрим на dest: UDP-адрес для DialContext
// (IP — *net.UDPAddr, домен — FQDN-addr, резолвит сервер), PacketOverStreamTunnel
// поверх и гороутина чтения ответов (туннель → SOCKS5-UDP-датаграмма → клиенту).
// Ошибка чтения/записи — стрим удаляется из карты и закрывается.
func (a *mieruUDPAssoc) newStream(key, host string, port int, clientAddr net.Addr) *mieruUDPStream {
	var addr net.Addr
	if ip := net.ParseIP(host); ip != nil {
		addr = &net.UDPAddr{IP: ip, Port: port}
	} else {
		addr = mieruUDPTargetAddr{host: host, port: port}
	}
	ctx, cancel := context.WithTimeout(context.Background(), mieruUDPDialTimeout)
	defer cancel()
	conn, err := a.client.DialContext(ctx, addr)
	if err != nil {
		return nil
	}
	stream := &mieruUDPStream{tunnel: apicommon.NewPacketOverStreamTunnel(conn)}
	stream.lastActivity.Store(time.Now().Unix())

	a.mu.Lock()
	a.streams[key] = stream
	a.mu.Unlock()

	go func() {
		buf := make([]byte, 65536)
		for {
			n, err := stream.tunnel.Read(buf)
			if err != nil {
				a.dropStream(key, stream)
				return
			}
			stream.lastActivity.Store(time.Now().Unix())
			// сервер прислал ПОЛНУЮ SOCKS5-датаграмму (с заголовком dest) —
			// пересылаем клиенту как есть, не пересобирая
			if _, err := a.pc.WriteTo(buf[:n], clientAddr); err != nil {
				a.dropStream(key, stream)
				return
			}
		}
	}()
	return stream
}

// dropStream закрывает и удаляет стрим из карты, если в карте ещё лежит
// именно он (мог быть уже удалён репером или заменён).
func (a *mieruUDPAssoc) dropStream(key string, s *mieruUDPStream) {
	a.mu.Lock()
	cur, ok := a.streams[key]
	if ok && cur == s {
		delete(a.streams, key)
	}
	a.mu.Unlock()
	if ok && cur == s {
		_ = s.tunnel.Close()
	}
}

// reaper раз в mieruUDPReapPeriod закрывает стримы без активности дольше
// mieruUDPIdleTimeout (живые сессии держат стримы трафиком/keepalive).
func (a *mieruUDPAssoc) reaper(stop <-chan struct{}) {
	t := time.NewTicker(mieruUDPReapPeriod)
	defer t.Stop()
	idleSec := int64(mieruUDPIdleTimeout / time.Second)
	for {
		select {
		case <-stop:
			return
		case now := <-t.C:
			nowUnix := now.Unix()
			a.mu.Lock()
			var stale []*mieruUDPStream
			for key, s := range a.streams {
				if nowUnix-s.lastActivity.Load() > idleSec {
					delete(a.streams, key)
					stale = append(stale, s)
				}
			}
			a.mu.Unlock()
			for _, s := range stale {
				_ = s.tunnel.Close()
			}
		}
	}
}

// close гасит associate: UDP-сокет (будит serve) и все стримы. Повторный
// вызов безопасен — карта уже пуста.
func (a *mieruUDPAssoc) close() {
	_ = a.pc.Close()
	a.mu.Lock()
	streams := a.streams
	a.streams = make(map[string]*mieruUDPStream)
	a.mu.Unlock()
	for _, s := range streams {
		_ = s.tunnel.Close()
	}
}

func mieruStop() {
	mieruMu.Lock()
	defer mieruMu.Unlock()

	if mieruListener != nil {
		_ = mieruListener.Close()
	}
	for conn := range mieruConns {
		conn.Close()
	}
	mieruConns = make(map[net.Conn]struct{})
	for assoc := range mieruUDPAssocs {
		assoc.close()
	}
	mieruUDPAssocs = make(map[*mieruUDPAssoc]struct{})
	if mieruClient != nil {
		_ = mieruClient.Stop()
		mieruClient = nil
	}
	mieruListener = nil
	mieruStopSignal = make(chan struct{})
}

// mieruTunnelWrapper — JSON-обёртка профиля mieru: {"mieru":{...},"remarks":name}.
// Секция mieru — MieruConfig (mieruStart).
type mieruTunnelWrapper struct {
	Mieru   json.RawMessage `json:"mieru"`
	Remarks string          `json:"remarks"`
}

// startMieruTunnel поднимает mieru-адаптер (локальный SOCKS5) и запускает Xray
// с TUN-инбаундом, заворачивая весь трафик в SOCKS5-outbound на адаптер.
// wrapperJSON — обёртка {"mieru":{url},"remarks":name}.
// Возвращает "ok" при успехе; при ошибке — nil и текст в errOut
// (освобождается через freeString). При ошибке запуска Xray адаптер гасится.
//
//export startMieruTunnel
func startMieruTunnel(wrapperJSON *C.char, errOut **C.char) (ret *C.char) {
	ret = nil
	defer func() {
		if r := recover(); r != nil {
			logPanic("startMieruTunnel", r)
			stopXray() // паника обходит штатный cleanup — гасим полу-поднятое
			*errOut = C.CString(panicErr(r))
			ret = nil
		}
	}()
	var w mieruTunnelWrapper
	if err := json.Unmarshal([]byte(C.GoString(wrapperJSON)), &w); err != nil {
		*errOut = C.CString(shortError("startMieruTunnel: " + err.Error()))
		return nil
	}
	if len(w.Mieru) == 0 || string(w.Mieru) == "null" {
		*errOut = C.CString("startMieruTunnel: missing mieru section")
		return nil
	}

	addr, err := mieruStart(string(w.Mieru))
	if err != nil {
		*errOut = C.CString(shortError("startMieruTunnel: " + err.Error()))
		return nil
	}
	host, portStr, err := net.SplitHostPort(addr)
	if err != nil {
		mieruStop()
		*errOut = C.CString(shortError("startMieruTunnel: " + err.Error()))
		return nil
	}
	port, err := strconv.Atoi(portStr)
	if err != nil {
		mieruStop()
		*errOut = C.CString(shortError("startMieruTunnel: " + err.Error()))
		return nil
	}

	raw, err := json.Marshal(tunnelSocksXrayConfig(host, port, true))
	if err != nil {
		mieruStop()
		*errOut = C.CString(shortError("startMieruTunnel: " + err.Error()))
		return nil
	}
	if err := startXrayInternal(string(raw)); err != nil {
		mieruStop()
		*errOut = C.CString(shortError("startMieruTunnel: " + err.Error()))
		return nil
	}
	*errOut = nil
	return C.CString("ok")
}

//export startMieru
func startMieru(configJSON *C.char, errOut **C.char) (ret *C.char) {
	ret = nil
	defer func() {
		if r := recover(); r != nil {
			logPanic("startMieru", r)
			*errOut = C.CString(panicErr(r))
			ret = nil
		}
	}()
	addr, err := mieruStart(C.GoString(configJSON))
	if err != nil {
		*errOut = C.CString("startMieru: " + err.Error())
		return nil
	}
	return C.CString(addr)
}

//export stopMieru
func stopMieru() {
	defer recoverVoidLog("stopMieru")
	mieruStop()
}
