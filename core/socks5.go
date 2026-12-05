package main

// Обобщённый SOCKS5-фронтенд адаптеров: greeting no-auth, CONNECT и
// UDP ASSOCIATE с демультиплексированием датаграмм по dest. Вынесен из
// awg.go (где он дублировал mieru.go); mieru держит собственный вариант —
// его UDP-стримы гоняют ПОЛНЫЕ SOCKS5-датаграммы (заголовок dest внутри
// туннеля, формат ждёт mieru-сервер), а здесь стрим — голые датаграммы
// (как нативный UDP awg и gVisor-стек openflux).

import (
	"context"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"strconv"
	"sync"
	"sync/atomic"
	"time"
)

// socks5Backend — транспорт под обобщённым SOCKS5-фронтендом: TCP-диал
// и датаграммный UDP-диал на dest (Read/Write возвращённого conn —
// датаграммы, границы сохраняются).
type socks5Backend interface {
	DialContext(ctx context.Context, host string, port int) (net.Conn, error)
	DialUDP(ctx context.Context, host string, port int) (net.Conn, error)
}

// Параметры UDP ASSOCIATE: лимит одновременных стримов на associate,
// таймаут диала нового стрима задаётся сервером, период idle-репера и
// порог простоя.
const (
	socks5UDPMaxStreams  = 64
	socks5UDPReapPeriod  = 30 * time.Second
	socks5UDPIdleTimeout = 3 * time.Minute
)

// socks5Server — локальный SOCKS5-сервер адаптера на 127.0.0.1:0.
// Один сервер — один backend; stop гасит listener, все TCP-коннекты и
// все UDP ASSOCIATE.
type socks5Server struct {
	mu          sync.Mutex
	backend     socks5Backend
	listener    net.Listener
	conns       map[net.Conn]struct{}
	udpAssocs   map[*socks5UDPAssoc]struct{}
	stopSignal  chan struct{}
	dialTimeout time.Duration
}

// startSocks5Server поднимает SOCKS5 на 127.0.0.1:0 поверх backend;
// dialTimeout — таймаут диалов (TCP CONNECT и новых UDP-стримов).
// Возвращает адрес "127.0.0.1:port".
func startSocks5Server(b socks5Backend, dialTimeout time.Duration) (*socks5Server, error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}
	srv := &socks5Server{
		backend:     b,
		listener:    ln,
		conns:       make(map[net.Conn]struct{}),
		udpAssocs:   make(map[*socks5UDPAssoc]struct{}),
		stopSignal:  make(chan struct{}),
		dialTimeout: dialTimeout,
	}
	go srv.serve(ln)
	return srv, nil
}

// addr — фактический адрес listener'а.
func (s *socks5Server) addr() string {
	return s.listener.Addr().(*net.TCPAddr).String()
}

// serve — accept-цикл. listener приходит параметром (а не читается из
// s.listener): stop() обнуляет поле под мьютексом, а гороутина может
// получить управление уже после — чтение поля гоняло бы nil и валило
// процесс. Остановленный сервер видит ошибку Accept и выходит по
// закрытому stopSignal.
func (s *socks5Server) serve(ln net.Listener) {
	for {
		conn, err := ln.Accept()
		if err != nil {
			select {
			case <-s.stopSignal:
				return
			default:
				continue
			}
		}
		// клиентский conn регистрируем сразу после Accept (не после
		// установления диала): stop() прерывает и зависшие в
		// greeting/dial соединения, снятие — при закрытии handle
		s.mu.Lock()
		s.conns[conn] = struct{}{}
		s.mu.Unlock()
		go func() {
			defer func() {
				s.mu.Lock()
				delete(s.conns, conn)
				s.mu.Unlock()
			}()
			s.handle(conn)
		}()
	}
}

// handle обслуживает одно клиентское соединение: greeting no-auth,
// разбор запроса, CONNECT (TCP через backend) или UDP ASSOCIATE.
func (s *socks5Server) handle(conn net.Conn) {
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

	s.mu.Lock()
	backend := s.backend
	s.mu.Unlock()
	if backend == nil {
		conn.Write(socksReply(0x01))
		return
	}

	switch hdr[1] {
	case 0x01: // CONNECT — путь ниже
	case 0x03: // UDP ASSOCIATE: адрес из запроса игнорируем, dest — в заголовках датаграмм
		s.udpAssociate(conn, backend)
		return
	default:
		conn.Write(socksReply(0x07))
		return
	}

	dialCtx, cancel := context.WithTimeout(context.Background(), s.dialTimeout)
	defer cancel()
	upstream, err := backend.DialContext(dialCtx, host, port)
	if err != nil {
		conn.Write(socksReply(0x01))
		return
	}
	defer upstream.Close()

	s.mu.Lock()
	s.conns[upstream] = struct{}{}
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		delete(s.conns, upstream)
		s.mu.Unlock()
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

// ---- UDP ASSOCIATE (демультиплексирование по dest: на каждый уникальный
// "host:port" из заголовка датаграммы свой ленивый стрим-сокет) ----

// socks5UDPStream — один датаграммный сокет backend'а на один dest
// UDP-датаграмм. lastActivity — unix-время последней датаграммы, его
// смотрит idle-репер.
type socks5UDPStream struct {
	conn         net.Conn // Read/Write — датаграммы
	lastActivity atomic.Int64
}

func (s *socks5UDPStream) touch() {
	s.lastActivity.Store(time.Now().Unix())
}

// socks5UDPAssoc — состояние одного SOCKS5 UDP ASSOCIATE: локальный
// UDP-сокет, адрес клиента (фиксируем по первой датаграмме, чужие
// игнорируем), карта стримов по dest и pending-диалы (serve не
// блокируется на dialTimeout). Контекст отменяется в close: зависшие
// dial'ы прибираются вместе с associate.
type socks5UDPAssoc struct {
	backend     socks5Backend
	pc          *net.UDPConn
	mu          sync.Mutex
	clientAddr  net.Addr
	streams     map[string]*socks5UDPStream
	pending     map[string]*socks5UDPPending
	dialTimeout time.Duration
	ctx         context.Context
	cancel      context.CancelFunc
}

// socks5UDPPending — идущий dial стрима и датаграммы, ждущие его
// установления (буфер ограничен: переполнение — дроп, не OOM).
// Вызывающий держит мьютекс associate.
type socks5UDPPending struct {
	pkts  [][]byte
	bytes int
}

// socks5UDPPendingBuf — потолок буфера pending-диалов на dest.
const socks5UDPPendingBuf = 128 * 1024

// udpAssociate обслуживает SOCKS5 UDP ASSOCIATE: поднимает локальный
// UDP-сокет, отвечает клиенту его адресом (BND) и гоняет датаграммы
// между сокетом и стримами backend'а. Control-соединение держим открытым:
// его закрытие клиентом (или stop сервера) гасит associate вместе со
// всеми стримами. Регистрируется в socks5Server.udpAssocs для stop.
func (s *socks5Server) udpAssociate(conn net.Conn, backend socks5Backend) {
	defer conn.Close()

	pc, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IP{127, 0, 0, 1}})
	if err != nil {
		conn.Write(socksReply(0x01))
		return
	}
	// жизненный цикл associate: отмена прибирает зависшие dial'ы
	assocCtx, assocCancel := context.WithCancel(context.Background())

	assoc := &socks5UDPAssoc{
		backend:     backend,
		pc:          pc,
		streams:     make(map[string]*socks5UDPStream),
		pending:     make(map[string]*socks5UDPPending),
		dialTimeout: s.dialTimeout,
		ctx:         assocCtx,
		cancel:      assocCancel,
	}
	s.mu.Lock()
	s.udpAssocs[assoc] = struct{}{}
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		delete(s.udpAssocs, assoc)
		s.mu.Unlock()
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

	// Idle-репер: закрывает стримы, молчащие дольше socks5UDPIdleTimeout.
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

// serve — цикл чтения датаграмм из локального сокета: клиента фиксируем
// по первой датаграмме (ответы шлём только ему), чужие адреса игнорируем;
// каждую датаграмму разбираем и пишем payload в стрим её dest. Новый
// dest — диал в ГОРОУТИНЕ (serve не блокируется на dialTimeout), датаграммы
// копятся в pending до установления стрима.
func (a *socks5UDPAssoc) serve() {
	buf := make([]byte, 65536)
	for {
		n, raddr, err := a.pc.ReadFrom(buf)
		if err != nil {
			return // сокет закрыт (close / stop)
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

		host, port, payload, ok := parseSocksUDPDatagram(buf[:n])
		if !ok {
			continue // RSV!=0, фрагмент или битый заголовок — молча дроп
		}

		key := net.JoinHostPort(host, strconv.Itoa(port))
		a.mu.Lock()
		if stream := a.streams[key]; stream != nil {
			a.mu.Unlock()
			stream.touch()
			if _, err := stream.conn.Write(payload); err != nil {
				a.dropStream(key, stream)
			}
			continue
		}
		pending := a.pending[key]
		if pending == nil {
			if len(a.streams)+len(a.pending) >= socks5UDPMaxStreams {
				a.mu.Unlock()
				continue // лимит стримов — дроп датаграммы, не ошибка
			}
			pending = &socks5UDPPending{}
			a.pending[key] = pending
			go a.dialStream(key, host, port, clientAddr, pending)
		}
		pending.pushLocked(payload)
		a.mu.Unlock()
	}
}

// pushLocked буферизует датаграмму до установления стрима; сверх
// socks5UDPPendingBuf — дроп (буфер не растёт бесконечно). Вызывающий
// держит мьютекс associate.
func (p *socks5UDPPending) pushLocked(payload []byte) {
	if p.bytes+len(payload) > socks5UDPPendingBuf {
		return
	}
	p.pkts = append(p.pkts, append([]byte(nil), payload...))
	p.bytes += len(payload)
}

// dialStream — асинхронный подъём стрима backend'а на dest: dial с
// таймаутом и контекстом associate (close отменяет зависший dial).
// Успех — стрим регистрируется, накопленные датаграммы сбрасываются в
// него, стартует гороутина чтения ответов; ошибка — pending снят (данные
// дропнуты, serve продолжается).
func (a *socks5UDPAssoc) dialStream(key, host string, port int, clientAddr net.Addr, pending *socks5UDPPending) {
	ctx, cancel := context.WithTimeout(a.ctx, a.dialTimeout)
	defer cancel()
	conn, err := a.backend.DialUDP(ctx, host, port)

	a.mu.Lock()
	delete(a.pending, key)
	if err != nil {
		a.mu.Unlock()
		return
	}
	stream := &socks5UDPStream{conn: conn}
	stream.touch()
	a.streams[key] = stream
	pkts := pending.pkts
	a.mu.Unlock()

	for _, p := range pkts {
		if _, err := conn.Write(p); err != nil {
			a.dropStream(key, stream)
			return
		}
	}
	go func() {
		buf := make([]byte, 65536)
		for {
			n, err := conn.Read(buf)
			if err != nil {
				a.dropStream(key, stream)
				return
			}
			stream.touch()
			// стрим — голые датаграммы, заголовок SOCKS5 добавляем сами
			// (как ждёт клиент UDP ASSOCIATE)
			datagram := append(socksUDPHeader(host, port), buf[:n]...)
			if _, err := a.pc.WriteTo(datagram, clientAddr); err != nil {
				a.dropStream(key, stream)
				return
			}
		}
	}()
}

// newStream удалён: подъём стрима — dialStream (асинхронно из serve).

// dropStream закрывает и удаляет стрим из карты, если в карте ещё лежит
// именно он.
func (a *socks5UDPAssoc) dropStream(key string, s *socks5UDPStream) {
	a.mu.Lock()
	cur, ok := a.streams[key]
	if ok && cur == s {
		delete(a.streams, key)
	}
	a.mu.Unlock()
	if ok && cur == s {
		_ = s.conn.Close()
	}
}

// reaper раз в socks5UDPReapPeriod закрывает стримы без активности дольше
// socks5UDPIdleTimeout.
func (a *socks5UDPAssoc) reaper(stop <-chan struct{}) {
	t := time.NewTicker(socks5UDPReapPeriod)
	defer t.Stop()
	idleSec := int64(socks5UDPIdleTimeout / time.Second)
	for {
		select {
		case <-stop:
			return
		case now := <-t.C:
			nowUnix := now.Unix()
			a.mu.Lock()
			var stale []*socks5UDPStream
			for key, s := range a.streams {
				if nowUnix-s.lastActivity.Load() > idleSec {
					delete(a.streams, key)
					stale = append(stale, s)
				}
			}
			a.mu.Unlock()
			for _, s := range stale {
				_ = s.conn.Close()
			}
		}
	}
}

// close гасит associate: UDP-сокет (будит serve), все стримы и
// pending-диалы (контекст отменяет зависшие dial'ы). Повторный вызов
// безопасен — карта уже пуста.
func (a *socks5UDPAssoc) close() {
	_ = a.pc.Close()
	if a.cancel != nil {
		a.cancel()
	}
	a.mu.Lock()
	streams := a.streams
	a.streams = make(map[string]*socks5UDPStream)
	a.pending = make(map[string]*socks5UDPPending)
	a.mu.Unlock()
	for _, s := range streams {
		_ = s.conn.Close()
	}
}

// stop гасит сервер: listener (будит serve), TCP-коннекты и все UDP
// ASSOCIATE. Повторный вызов — no-op.
func (s *socks5Server) stop() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.listener == nil {
		return
	}
	_ = s.listener.Close()
	close(s.stopSignal)
	for conn := range s.conns {
		conn.Close()
	}
	s.conns = make(map[net.Conn]struct{})
	for assoc := range s.udpAssocs {
		assoc.close()
	}
	s.udpAssocs = make(map[*socks5UDPAssoc]struct{})
	s.backend = nil
	s.listener = nil
}

// ---- общие wire-хелперы SOCKS5 (из mieru.go / naive.go) ----

// socksReply — SOCKS5-ответ CONNECT: VER, REP, RSV, ATYP=IPv4, 0.0.0.0:0.
func socksReply(code byte) []byte {
	return []byte{0x05, code, 0x00, 0x01, 0, 0, 0, 0, 0, 0}
}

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
// по виду host: IPv4/IPv6/домен, порт) для указанного dest.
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
