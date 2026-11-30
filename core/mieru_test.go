package main

import (
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
	"time"

	apicommon "github.com/enfein/mieru/v3/apis/common"
	"github.com/enfein/mieru/v3/apis/constant"
	"github.com/enfein/mieru/v3/apis/model"
	"github.com/enfein/mieru/v3/apis/server"
	appctlpb "github.com/enfein/mieru/v3/pkg/appctl/appctlpb"
	"github.com/enfein/mieru/v3/pkg/socks5"
	"google.golang.org/protobuf/proto"
)

func TestMieruConfigValidation(t *testing.T) {
	tests := []struct {
		name    string
		cfg     MieruConfig
		wantErr bool
	}{
		{"ValidMierus", MieruConfig{URL: "mierus://user:pass@example.com?profile=p&port=443&protocol=TCP"}, false},
		{"ValidMieru", MieruConfig{URL: "mieru://YWJjZGVmZ2hpamtsbW5vcA=="}, false},
		{"EmptyURL", MieruConfig{}, true},
		{"WrongScheme", MieruConfig{URL: "https://example.com"}, true},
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

// TestMieruStartErrors: mieruStart должен пробрасывать ошибки валидации и
// парсинга ссылки (appctl.URLToClientProfile), не оставляя состояния.
func TestMieruStartErrors(t *testing.T) {
	tests := []struct {
		name string
		cfg  string
	}{
		{"EmptyURL", `{"url":""}`},
		{"MissingURL", `{}`},
		{"WrongScheme", `{"url":"https://example.com"}`},
		// mierus:// без userinfo — URLToClientProfile вернёт ошибку
		{"MierusNoUserinfo", `{"url":"mierus://example.com?profile=p&port=443&protocol=TCP"}`},
		// mierus:// без пароля — URLToClientProfile вернёт ошибку
		{"MierusNoPassword", `{"url":"mierus://user@example.com?profile=p&port=443&protocol=TCP"}`},
		// mierus:// без host — URLToClientProfile вернёт ошибку
		{"MierusNoHost", `{"url":"mierus://user:pass@?profile=p&port=443&protocol=TCP"}`},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			addr, err := mieruStart(tt.cfg)
			if err == nil {
				t.Errorf("mieruStart(%s) = %q, want error", tt.cfg, addr)
			}
		})
	}

	// состояние не должно протекать: после ошибок адаптер считается остановленным
	mieruMu.Lock()
	leaked := mieruListener != nil || mieruClient != nil
	mieruMu.Unlock()
	if leaked {
		t.Error("mieru state leaked after failed starts")
	}
}

// startMieruTestServer поднимает in-process mieru-сервер (apis/server) на
// свободном порту 127.0.0.1 (один TCP port binding, юзер user/password) и
// возвращает порт. Сервер гасится через t.Cleanup.
func startMieruTestServer(t *testing.T) int {
	t.Helper()

	probe, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("probe listen: %v", err)
	}
	port := probe.Addr().(*net.TCPAddr).Port
	probe.Close()

	s := server.NewServer()
	if err := s.Store(&server.ServerConfig{
		Config: &appctlpb.ServerConfig{
			PortBindings: []*appctlpb.PortBinding{
				{
					Port:     proto.Int32(int32(port)),
					Protocol: appctlpb.TransportProtocol_TCP.Enum(),
				},
			},
			Users: []*appctlpb.User{
				{Name: proto.String("user"), Password: proto.String("password")},
			},
		},
	}); err != nil {
		t.Fatalf("server store: %v", err)
	}
	if err := s.Start(); err != nil {
		t.Fatalf("server start: %v", err)
	}
	t.Cleanup(func() { _ = s.Stop() })
	go func() {
		for {
			proxyConn, req, err := s.Accept()
			if err != nil {
				return
			}
			go mieruTestServeConn(proxyConn, req)
		}
	}()
	return port
}

// startUDPEcho — UDP-эхо на 127.0.0.1 (возвращает адрес), гасится через t.Cleanup.
func startUDPEcho(t *testing.T) *net.UDPAddr {
	t.Helper()
	conn, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IP{127, 0, 0, 1}})
	if err != nil {
		t.Fatalf("udp echo listen: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	go func() {
		buf := make([]byte, 65536)
		for {
			n, raddr, err := conn.ReadFromUDP(buf)
			if err != nil {
				return
			}
			_, _ = conn.WriteToUDP(buf[:n], raddr)
		}
	}()
	return conn.LocalAddr().(*net.UDPAddr)
}

// TestMieruEndToEnd: mieru-сервер на 127.0.0.1 → mieruStart со ссылкой
// mierus:// → SOCKS5-рукопожатие с адаптером и CONNECT к локальному
// эхо-серверу → проверка эха.
func TestMieruEndToEnd(t *testing.T) {
	mieruPort := startMieruTestServer(t)

	// локальный TCP эхо-сервер (цель CONNECT)
	echoLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("echo listen: %v", err)
	}
	defer echoLn.Close()
	go func() {
		for {
			c, err := echoLn.Accept()
			if err != nil {
				return
			}
			go func() {
				defer c.Close()
				_, _ = io.Copy(c, c)
			}()
		}
	}()
	echoPort := echoLn.Addr().(*net.TCPAddr).Port

	link := "mierus://user:password@127.0.0.1?profile=test&port=" + strconv.Itoa(mieruPort) + "&protocol=TCP"
	cfgJSON, _ := json.Marshal(MieruConfig{URL: link})
	addr, err := mieruStart(string(cfgJSON))
	if err != nil {
		t.Fatalf("mieruStart: %v", err)
	}
	defer mieruStop()

	conn, err := socks5Connect(t, addr, "127.0.0.1", echoPort)
	if err != nil {
		t.Fatalf("socks5Connect: %v", err)
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(15 * time.Second))

	payload := []byte("ping-mieru")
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

// TestMieruEndToEndUDP: TCP control-соединение → SOCKS5 UDP ASSOCIATE →
// датаграммы с SOCKS5 UDP-заголовком на два разных эха ЧЕРЕЗ ОДИН associate —
// проверка демультиплексирования «1 стрим = 1 dest».
func TestMieruEndToEndUDP(t *testing.T) {
	mieruPort := startMieruTestServer(t)
	echo1 := startUDPEcho(t)
	echo2 := startUDPEcho(t)

	link := "mierus://user:password@127.0.0.1?profile=test&port=" + strconv.Itoa(mieruPort) + "&protocol=TCP"
	cfgJSON, _ := json.Marshal(MieruConfig{URL: link})
	addr, err := mieruStart(string(cfgJSON))
	if err != nil {
		t.Fatalf("mieruStart: %v", err)
	}
	defer mieruStop()

	// TCP control conn → greeting → UDP ASSOCIATE (dest 0.0.0.0:0)
	ctrl, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatalf("control dial: %v", err)
	}
	defer ctrl.Close()
	_ = ctrl.SetDeadline(time.Now().Add(15 * time.Second))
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

	uc, err := net.DialUDP("udp", &net.UDPAddr{IP: net.IP{127, 0, 0, 1}}, bnd)
	if err != nil {
		t.Fatalf("udp dial: %v", err)
	}
	defer uc.Close()
	_ = uc.SetDeadline(time.Now().Add(15 * time.Second))

	// первое эхо, затем второе — через тот же associate
	udpPingPong(t, uc, echo1, "ping-mieru-udp-1")
	udpPingPong(t, uc, echo2, "ping-mieru-udp-2")
}

// udpPingPong: датаграмма payload на dest через SOCKS5-UDP-обёртку адаптера,
// ответ должен вернуться с заголовком того же dest и тем же payload.
func udpPingPong(t *testing.T, uc *net.UDPConn, dest *net.UDPAddr, payload string) {
	t.Helper()
	datagram := append(socksUDPHeader(dest.IP.String(), dest.Port), payload...)
	if _, err := uc.Write(datagram); err != nil {
		t.Fatalf("write udp: %v", err)
	}
	buf := make([]byte, 65536)
	n, err := uc.Read(buf)
	if err != nil {
		t.Fatalf("read udp: %v", err)
	}
	host, port, got, ok := parseSocksUDPDatagram(buf[:n])
	if !ok {
		t.Fatalf("reply is not a socks5 udp datagram: %x", buf[:n])
	}
	if net.JoinHostPort(host, strconv.Itoa(port)) != dest.String() {
		t.Fatalf("reply dest = %s:%d, want %s", host, port, dest)
	}
	if string(got) != payload {
		t.Fatalf("echo mismatch: got %q want %q", got, payload)
	}
}

// TestPingOneMieruWrapper: pingOne обёртки {"mieru":{"url":...}} — GET через
// локальный mieru-клиент (свой NewClient, глобальный адаптер не трогается);
// после пинга глобальное состояние не задето — mieruStart поднимается.
func TestPingOneMieruWrapper(t *testing.T) {
	mieruPort := startMieruTestServer(t)

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	defer ts.Close()

	link := "mierus://user:password@127.0.0.1?profile=test&port=" + strconv.Itoa(mieruPort) + "&protocol=TCP"
	wrapper := fmt.Sprintf(`{"mieru":{"url":%q},"remarks":"t"}`, link)
	ms, err := pingOne(wrapper, ts.URL)
	if err != nil {
		t.Fatalf("pingOne: %v", err)
	}
	if ms < 0 {
		t.Fatalf("pingOne ms = %d", ms)
	}

	// глобальное состояние адаптера не задето: ping поднял свой клиент
	mieruMu.Lock()
	leaked := mieruListener != nil || mieruClient != nil
	mieruMu.Unlock()
	if leaked {
		t.Fatal("mieru adapter state leaked after pingOne")
	}

	// адаптер должен подняться с тем же конфигом (не «already running»)
	cfgJSON, _ := json.Marshal(MieruConfig{URL: link})
	addr, err := mieruStart(string(cfgJSON))
	if err != nil {
		t.Fatalf("mieruStart after pingOne: %v", err)
	}
	defer mieruStop()
	t.Logf("adapter after ping: %s", addr)
}

// mieruTestServeConn — серверная сторона e2e: socks5 CONNECT / UDP ASSOCIATE
// от клиента (как в test/cmd/exampleapiserver из исходников mieru).
func mieruTestServeConn(proxyConn net.Conn, req *model.Request) {
	defer proxyConn.Close()
	switch req.Command {
	case constant.Socks5ConnectCmd:
		target, err := net.Dial("tcp", req.DstAddr.String())
		if err != nil {
			return
		}
		defer target.Close()

		local := target.LocalAddr().(*net.TCPAddr)
		resp := &model.Response{
			Reply:    constant.Socks5ReplySuccess,
			BindAddr: model.AddrSpec{IP: local.IP, Port: local.Port},
		}
		if err := resp.WriteToSocks5(proxyConn); err != nil {
			return
		}
		go func() {
			_, _ = io.Copy(target, proxyConn)
		}()
		_, _ = io.Copy(proxyConn, target)
	case constant.Socks5UDPAssociateCmd:
		udpConn, err := net.ListenUDP("udp", nil)
		if err != nil {
			return
		}
		defer udpConn.Close()
		_, portStr, err := net.SplitHostPort(udpConn.LocalAddr().String())
		if err != nil {
			return
		}
		udpPort, err := strconv.Atoi(portStr)
		if err != nil {
			return
		}
		resp := &model.Response{
			Reply:    constant.Socks5ReplySuccess,
			BindAddr: model.AddrSpec{IP: net.IP{0, 0, 0, 0}, Port: udpPort},
		}
		if err := resp.WriteToSocks5(proxyConn); err != nil {
			return
		}
		tunnel := apicommon.NewPacketOverStreamTunnel(proxyConn)
		_ = socks5.RunUDPAssociateLoop(udpConn, tunnel, &net.Resolver{})
	default:
		return
	}
}
