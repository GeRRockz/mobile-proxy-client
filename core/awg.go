package main

/*
#include <stdlib.h>
*/
import "C"

import (
	"bytes"
	"compress/zlib"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/amnezia-vpn/amneziawg-go/v3/conn"
	"github.com/amnezia-vpn/amneziawg-go/v3/device"
	"github.com/amnezia-vpn/amneziawg-go/v3/tun/netstack"
)

// AWG 3.1 (модуль github.com/amnezia-vpn/amneziawg-go/v3): полная поддержка
// obfuscation-параметров ссылки — s1..s4, h1..h4 (UintRange), i1..i5,
// header_protection_key (hex), random_trailers/disable_cookies (bool) и
// тайминги rekey_after_time/rekey_timeout/reject_after_time/
// keepalive_timeout/max_handshake_attempts (UintRange — «25-35» как есть),
// persistent_keepalive_interval — тоже UintRange.

// Параметры AWG-адаптера.
const (
	awgDefaultMTU     = 1420
	awgDialTimeout    = 15 * time.Second
	awgUDPMaxStreams  = 64
	awgUDPReapPeriod  = 30 * time.Second
	awgUDPIdleTimeout = 3 * time.Minute
)

// AWGLinkConfig — секция "awg" обёртки: {"url":"vpn://..."}.
type AWGLinkConfig struct {
	URL string `json:"url"`
}

func (c *AWGLinkConfig) Validate() error {
	if c.URL == "" {
		return errors.New("url is required")
	}
	if !strings.HasPrefix(strings.ToLower(c.URL), "vpn://") {
		return errors.New("url scheme must be vpn://")
	}
	return nil
}

// AWGConfig — полный конфиг AmneziaWG, собранный из vpn://-ссылки:
// last_config (ключи, endpoint, client_ip, allowed_ips, mtu, keepalive),
// obfuscation-параметры контейнера awg и DNS/description верхнего уровня.
type AWGConfig struct {
	// из верхнего уровня ссылки
	Description string
	DNS1        string
	DNS2        string

	// из last_config
	ClientPrivKey       string // base64
	ClientPubKey        string // base64
	PSKKey              string // base64
	ServerPubKey        string // base64
	HostName            string
	Port                int
	ClientIP            string // "10.8.1.2" или с маской (/32 добавим при запуске)
	AllowedIPs          []string
	MTU                 int    // 0 — не задан, дефолт awgDefaultMTU
	PersistentKeepalive string // «25-35» или число

	// obfuscation (строки как в ссылке, пустые — не заданы);
	// берутся из контейнера awg, при пустом значении — из last_config
	Jc, Jmin, Jmax                                string
	S1, S2, S3, S4                                string
	H1, H2, H3, H4                                string
	I1, I2, I3, I4, I5                            string
	RandomTrailers                                string // "on"/"off" → bool
	DisableCookies                                string // "on"/"off" → bool
	HeaderProtectionKey                           string
	RekeyAfterTime, RekeyTimeout, RejectAfterTime string
	KeepaliveTimeout, MaxHandshakeAttempts        string
}

// awgLinkJSON — верхний уровень vpn://-ссылки Amnezia.
type awgLinkJSON struct {
	Containers       []awgLinkContainer `json:"containers"`
	DefaultContainer string             `json:"defaultContainer"`
	Description      string             `json:"description"`
	DNS1             string             `json:"dns1"`
	DNS2             string             `json:"dns2"`
	HostName         string             `json:"hostName"`
}

// awgLinkContainer — элемент containers[]: контейнер ("amnezia-awg2")
// с секцией параметров под своим ключом.
type awgLinkContainer struct {
	AWG       json.RawMessage `json:"awg"`
	Container string          `json:"container"`
}

// awgContainerJSON — секция "awg" контейнера: obfuscation-параметры
// (строковые) + last_config (строка с вложенным JSON).
type awgContainerJSON struct {
	Jc                   string `json:"Jc"`
	Jmin                 string `json:"Jmin"`
	Jmax                 string `json:"Jmax"`
	S1                   string `json:"S1"`
	S2                   string `json:"S2"`
	S3                   string `json:"S3"`
	S4                   string `json:"S4"`
	H1                   string `json:"H1"`
	H2                   string `json:"H2"`
	H3                   string `json:"H3"`
	H4                   string `json:"H4"`
	I1                   string `json:"I1"`
	I2                   string `json:"I2"`
	I3                   string `json:"I3"`
	I4                   string `json:"I4"`
	I5                   string `json:"I5"`
	RandomTrailers       string `json:"RandomTrailers"`
	DisableCookies       string `json:"DisableCookies"`
	HeaderProtectionKey  string `json:"HeaderProtectionKey"`
	KeepaliveTimeout     string `json:"KeepaliveTimeout"`
	RekeyAfterTime       string `json:"RekeyAfterTime"`
	RekeyTimeout         string `json:"RekeyTimeout"`
	RejectAfterTime      string `json:"RejectAfterTime"`
	MaxHandshakeAttempts string `json:"MaxHandshakeAttempts"`
	LastConfig           string `json:"last_config"`
}

// awgLastConfigJSON — вложенный last_config контейнера.
type awgLastConfigJSON struct {
	ClientPrivKey       string   `json:"client_priv_key"`
	ClientPubKey        string   `json:"client_pub_key"`
	PSKKey              string   `json:"psk_key"`
	ServerPubKey        string   `json:"server_pub_key"`
	HostName            string   `json:"hostName"`
	Port                int      `json:"port"`
	ClientIP            string   `json:"client_ip"`
	AllowedIPs          []string `json:"allowed_ips"`
	MTU                 string   `json:"mtu"`
	PersistentKeepalive string   `json:"persistent_keep_alive"`
	// obfuscation продублирована и здесь — добираем то, чего нет в контейнере
	Jc                   string `json:"Jc"`
	Jmin                 string `json:"Jmin"`
	Jmax                 string `json:"Jmax"`
	S1                   string `json:"S1"`
	S2                   string `json:"S2"`
	S3                   string `json:"S3"`
	S4                   string `json:"S4"`
	H1                   string `json:"H1"`
	H2                   string `json:"H2"`
	H3                   string `json:"H3"`
	H4                   string `json:"H4"`
	RandomTrailers       string `json:"RandomTrailers"`
	DisableCookies       string `json:"DisableCookies"`
	HeaderProtectionKey  string `json:"HeaderProtectionKey"`
	KeepaliveTimeout     string `json:"KeepaliveTimeout"`
	RekeyAfterTime       string `json:"RekeyAfterTime"`
	RekeyTimeout         string `json:"RekeyTimeout"`
	RejectAfterTime      string `json:"RejectAfterTime"`
	MaxHandshakeAttempts string `json:"MaxHandshakeAttempts"`
}

// parseAwgLink разбирает ссылку Amnezia (vpn:// + base64url от
// qCompress(JSON)): qCompress = 4 байта big-endian длины + zlib-поток.
// Возвращает конфиг для запуска туннеля и UAPI.
func parseAwgLink(link string) (*AWGConfig, error) {
	if !strings.HasPrefix(strings.ToLower(link), "vpn://") {
		return nil, errors.New("not a vpn:// link")
	}
	b64 := strings.TrimRight(link[len("vpn://"):], "=")
	// base64url без padding (RawURLEncoding); ссылки с паддингом
	// обрабатывает TrimRight выше — оба варианта, как urlsafe_b64decode
	raw, err := base64.RawURLEncoding.DecodeString(b64)
	if err != nil {
		return nil, fmt.Errorf("base64url: %w", err)
	}
	if len(raw) < 5 {
		return nil, errors.New("link payload too short")
	}
	// префикс — длина распакованных данных; не сверяем жёстко (генераторы
	// ссылок пишут её, но на разбор влияет только zlib-поток)
	zr, err := zlib.NewReader(bytes.NewReader(raw[4:]))
	if err != nil {
		return nil, fmt.Errorf("zlib: %w", err)
	}
	defer zr.Close()
	decompressed, err := io.ReadAll(zr)
	if err != nil {
		return nil, fmt.Errorf("zlib read: %w", err)
	}

	var linkJSON awgLinkJSON
	if err := json.Unmarshal(decompressed, &linkJSON); err != nil {
		return nil, fmt.Errorf("json: %w", err)
	}

	// контейнер по defaultContainer, иначе первый с секцией awg
	var cont *awgContainerJSON
	for i := range linkJSON.Containers {
		c := &linkJSON.Containers[i]
		if len(c.AWG) == 0 || string(c.AWG) == "null" {
			continue
		}
		var parsed awgContainerJSON
		if err := json.Unmarshal(c.AWG, &parsed); err != nil {
			return nil, fmt.Errorf("awg container: %w", err)
		}
		if linkJSON.DefaultContainer != "" && c.Container != "" && c.Container != linkJSON.DefaultContainer {
			continue
		}
		cont = &parsed
		break
	}
	if cont == nil {
		return nil, errors.New("no amnezia-awg container in link")
	}

	var lc awgLastConfigJSON
	if err := json.Unmarshal([]byte(cont.LastConfig), &lc); err != nil {
		return nil, fmt.Errorf("last_config: %w", err)
	}

	cfg := &AWGConfig{
		Description: linkJSON.Description,
		DNS1:        linkJSON.DNS1,
		DNS2:        linkJSON.DNS2,

		ClientPrivKey:       lc.ClientPrivKey,
		ClientPubKey:        lc.ClientPubKey,
		PSKKey:              lc.PSKKey,
		ServerPubKey:        lc.ServerPubKey,
		HostName:            lc.HostName,
		Port:                lc.Port,
		ClientIP:            lc.ClientIP,
		AllowedIPs:          lc.AllowedIPs,
		PersistentKeepalive: lc.PersistentKeepalive,

		Jc:                   firstNonEmpty(cont.Jc, lc.Jc),
		Jmin:                 firstNonEmpty(cont.Jmin, lc.Jmin),
		Jmax:                 firstNonEmpty(cont.Jmax, lc.Jmax),
		S1:                   firstNonEmpty(cont.S1, lc.S1),
		S2:                   firstNonEmpty(cont.S2, lc.S2),
		S3:                   firstNonEmpty(cont.S3, lc.S3),
		S4:                   firstNonEmpty(cont.S4, lc.S4),
		H1:                   firstNonEmpty(cont.H1, lc.H1),
		H2:                   firstNonEmpty(cont.H2, lc.H2),
		H3:                   firstNonEmpty(cont.H3, lc.H3),
		H4:                   firstNonEmpty(cont.H4, lc.H4),
		I1:                   cont.I1,
		I2:                   cont.I2,
		I3:                   cont.I3,
		I4:                   cont.I4,
		I5:                   cont.I5,
		RandomTrailers:       firstNonEmpty(cont.RandomTrailers, lc.RandomTrailers),
		DisableCookies:       firstNonEmpty(cont.DisableCookies, lc.DisableCookies),
		HeaderProtectionKey:  firstNonEmpty(cont.HeaderProtectionKey, lc.HeaderProtectionKey),
		RekeyAfterTime:       firstNonEmpty(cont.RekeyAfterTime, lc.RekeyAfterTime),
		RekeyTimeout:         firstNonEmpty(cont.RekeyTimeout, lc.RekeyTimeout),
		RejectAfterTime:      firstNonEmpty(cont.RejectAfterTime, lc.RejectAfterTime),
		KeepaliveTimeout:     firstNonEmpty(cont.KeepaliveTimeout, lc.KeepaliveTimeout),
		MaxHandshakeAttempts: firstNonEmpty(cont.MaxHandshakeAttempts, lc.MaxHandshakeAttempts),
	}
	if lc.MTU != "" {
		mtu, err := strconv.Atoi(lc.MTU)
		if err != nil {
			return nil, fmt.Errorf("mtu %q: %w", lc.MTU, err)
		}
		cfg.MTU = mtu
	}
	if err := cfg.Validate(); err != nil {
		return nil, fmt.Errorf("validation: %w", err)
	}
	return cfg, nil
}

func firstNonEmpty(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

// Validate: ключи непустые и это base64 32-байтных ключей, host/port заданы,
// client_ip парсится (с маской или без).
func (c *AWGConfig) Validate() error {
	for name, key := range map[string]string{
		"client_priv_key": c.ClientPrivKey,
		"psk_key":         c.PSKKey,
		"server_pub_key":  c.ServerPubKey,
	} {
		if key == "" {
			return fmt.Errorf("%s is required", name)
		}
		if _, err := awgKeyB64ToHex(key); err != nil {
			return fmt.Errorf("%s: %w", name, err)
		}
	}
	if c.HostName == "" {
		return errors.New("hostName is required")
	}
	if c.Port < 1 || c.Port > 65535 {
		return errors.New("port must be between 1 and 65535")
	}
	if _, err := awgClientAddr(c.ClientIP); err != nil {
		return fmt.Errorf("client_ip: %w", err)
	}
	return nil
}

// awgKeyB64ToHex: base64 (как в last_config) → hex (как ждёт UAPI).
func awgKeyB64ToHex(b64 string) (string, error) {
	raw, err := base64.StdEncoding.DecodeString(b64)
	if err != nil {
		return "", fmt.Errorf("base64: %w", err)
	}
	if len(raw) != 32 {
		return "", fmt.Errorf("key must be 32 bytes, got %d", len(raw))
	}
	return fmt.Sprintf("%x", raw), nil
}

// awgClientAddr парсит client_ip — «10.8.1.2» или «10.8.1.2/32».
func awgClientAddr(clientIP string) (netip.Addr, error) {
	if prefix, err := netip.ParsePrefix(clientIP); err == nil {
		return prefix.Addr(), nil
	}
	addr, err := netip.ParseAddr(clientIP)
	if err != nil {
		return netip.Addr{}, fmt.Errorf("%q is not an IP address or prefix", clientIP)
	}
	return addr, nil
}

// awgOnOffToBool: "on"/"off" ссылки → "true"/"false" для UAPI
// (стрелки UAPI-значений — strconv.ParseBool).
func awgOnOffToBool(v string) string {
	if strings.EqualFold(v, "on") {
		return "true"
	}
	return "false"
}

// buildAWGUAPI строит UAPI-конфиг устройства (формат «key=value\n», секция
// peer начинается с public_key=...). base64-ключи конвертирует в hex
// (header_protection_key — тоже), пустые параметры пропускает, bool-флаги
// «on»/«off» маппит в «true»/«false», диапазоны UintRange («25-35») —
// как есть, allowed_ip — по строке на префикс.
func buildAWGUAPI(cfg *AWGConfig) string {
	priv, _ := awgKeyB64ToHex(cfg.ClientPrivKey)
	psk, _ := awgKeyB64ToHex(cfg.PSKKey)
	pub, _ := awgKeyB64ToHex(cfg.ServerPubKey)
	hpk, _ := awgKeyB64ToHex(cfg.HeaderProtectionKey)

	var b strings.Builder
	w := func(k, v string) {
		if v != "" {
			fmt.Fprintf(&b, "%s=%s\n", k, v)
		}
	}
	// секция устройства
	fmt.Fprintf(&b, "private_key=%s\n", priv)
	w("jc", cfg.Jc)
	w("jmin", cfg.Jmin)
	w("jmax", cfg.Jmax)
	w("s1", cfg.S1)
	w("s2", cfg.S2)
	w("s3", cfg.S3)
	w("s4", cfg.S4)
	w("h1", cfg.H1)
	w("h2", cfg.H2)
	w("h3", cfg.H3)
	w("h4", cfg.H4)
	w("i1", cfg.I1)
	w("i2", cfg.I2)
	w("i3", cfg.I3)
	w("i4", cfg.I4)
	w("i5", cfg.I5)
	w("header_protection_key", hpk)
	if cfg.RandomTrailers != "" {
		w("random_trailers", awgOnOffToBool(cfg.RandomTrailers))
	}
	if cfg.DisableCookies != "" {
		w("disable_cookies", awgOnOffToBool(cfg.DisableCookies))
	}
	w("rekey_after_time", cfg.RekeyAfterTime)
	w("rekey_timeout", cfg.RekeyTimeout)
	w("reject_after_time", cfg.RejectAfterTime)
	w("keepalive_timeout", cfg.KeepaliveTimeout)
	w("max_handshake_attempts", cfg.MaxHandshakeAttempts)
	w("replace_peers", "true")

	// секция peer
	fmt.Fprintf(&b, "public_key=%s\n", pub)
	w("preshared_key", psk)
	fmt.Fprintf(&b, "endpoint=%s\n", net.JoinHostPort(cfg.HostName, strconv.Itoa(cfg.Port)))
	w("persistent_keepalive_interval", cfg.PersistentKeepalive)
	b.WriteString("replace_allowed_ips=true\n")
	for _, prefix := range cfg.AllowedIPs {
		fmt.Fprintf(&b, "allowed_ip=%s\n", prefix)
	}
	return b.String()
}

// awgInstance — поднятый туннель AWG: netstack (gVisor, TCP/UDP поверх
// устройства amneziawg) + само устройство. Один инстанс — одно подключение.
type awgInstance struct {
	dev  *device.Device
	tnet *netstack.Net
}

// awgUp поднимает туннель из конфига: netstack с client IP и DNS из ссылки
// (DNS через туннель: LookupContextHost гоняет UDP-запросы в netstack),
// устройство с UAPI из buildAWGUAPI, endpoint-домен резолвит bind.
func awgUp(cfg *AWGConfig) (*awgInstance, error) {
	clientIP, err := awgClientAddr(cfg.ClientIP)
	if err != nil {
		return nil, err
	}
	var dns []netip.Addr
	for _, s := range []string{cfg.DNS1, cfg.DNS2} {
		if a, err := netip.ParseAddr(s); err == nil {
			dns = append(dns, a)
		}
	}
	mtu := cfg.MTU
	if mtu == 0 {
		mtu = awgDefaultMTU
	}

	tunDev, tnet, err := netstack.CreateNetTUN([]netip.Addr{clientIP}, dns, mtu)
	if err != nil {
		return nil, fmt.Errorf("netstack: %w", err)
	}
	dev := device.NewDevice(tunDev, conn.NewDefaultBind(), device.NewLogger(device.LogLevelError, "awg: "))
	if err := dev.IpcSet(buildAWGUAPI(cfg)); err != nil {
		dev.Close()
		return nil, fmt.Errorf("uapi: %w", err)
	}
	if err := dev.Up(); err != nil {
		dev.Close()
		return nil, fmt.Errorf("up: %w", err)
	}
	return &awgInstance{dev: dev, tnet: tnet}, nil
}

func (a *awgInstance) Close() {
	a.dev.Close()
}

// DialContext — TCP через netstack; FQDN резолвится DNS-серверами из
// CreateNetTUN (запрос уходит в туннель самим netstack).
func (a *awgInstance) DialContext(ctx context.Context, host string, port int) (net.Conn, error) {
	return a.tnet.DialContext(ctx, "tcp", net.JoinHostPort(host, strconv.Itoa(port)))
}

// DialUDP — датаграммный сокет на dest: Write/Read — голые датаграммы
// (границы сохраняет gonet.UDPConn). Домен резолвим через netstack
// (LookupContextHost — DNS через туннель), локально не резолвим.
func (a *awgInstance) DialUDP(ctx context.Context, host string, port int) (net.Conn, error) {
	var raddr *net.UDPAddr
	if ip := net.ParseIP(host); ip != nil {
		raddr = &net.UDPAddr{IP: ip, Port: port}
	} else {
		addrs, err := a.tnet.LookupContextHost(ctx, host)
		if err != nil {
			return nil, fmt.Errorf("resolve %s: %w", host, err)
		}
		if len(addrs) == 0 {
			return nil, fmt.Errorf("no addresses for %s", host)
		}
		ip := net.ParseIP(addrs[0])
		if ip == nil {
			return nil, fmt.Errorf("invalid address %q", addrs[0])
		}
		raddr = &net.UDPAddr{IP: ip, Port: port}
	}
	return a.tnet.DialUDP(nil, raddr)
}

// ---- глобальный адаптер (SOCKS5-фронтенд, зеркало mieru.go) ----

var (
	awgMu         sync.Mutex
	awgListener   net.Listener
	awgConns      = make(map[net.Conn]struct{})
	awgUDPAssocs  = make(map[*awgUDPAssoc]struct{})
	awgStopSignal chan struct{}
	awgInst       *awgInstance
)

func awgStart(cfgJSON string) (string, error) {
	var cfg AWGLinkConfig
	if err := json.Unmarshal([]byte(cfgJSON), &cfg); err != nil {
		return "", fmt.Errorf("json unmarshal: %w", err)
	}
	if err := cfg.Validate(); err != nil {
		return "", fmt.Errorf("validation: %w", err)
	}

	awgCfg, err := parseAwgLink(cfg.URL)
	if err != nil {
		return "", fmt.Errorf("link: %w", err)
	}

	awgMu.Lock()
	defer awgMu.Unlock()

	if awgListener != nil {
		return "", errors.New("awg already running")
	}

	inst, err := awgUp(awgCfg)
	if err != nil {
		return "", err
	}

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		inst.Close()
		return "", fmt.Errorf("listen: %w", err)
	}

	awgInst = inst
	awgListener = ln
	awgStopSignal = make(chan struct{})

	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				select {
				case <-awgStopSignal:
					return
				default:
					continue
				}
			}
			go handleAwgSocks5(conn)
		}
	}()

	return ln.Addr().(*net.TCPAddr).String(), nil
}

// handleAwgSocks5 — SOCKS5-фронтенд awg-адаптера: greeting no-auth,
// CONNECT (TCP через netstack) и UDP ASSOCIATE (awgUDPAssociate).
func handleAwgSocks5(conn net.Conn) {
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

	awgMu.Lock()
	inst := awgInst
	awgMu.Unlock()
	if inst == nil {
		conn.Write(socksReply(0x01))
		return
	}

	switch hdr[1] {
	case 0x01: // CONNECT — путь ниже
	case 0x03: // UDP ASSOCIATE: адрес из запроса игнорируем, dest — в заголовках датаграмм
		awgUDPAssociate(conn, inst)
		return
	default:
		conn.Write(socksReply(0x07))
		return
	}

	dialCtx, cancel := context.WithTimeout(context.Background(), awgDialTimeout)
	defer cancel()
	upstream, err := inst.DialContext(dialCtx, host, port)
	if err != nil {
		conn.Write(socksReply(0x01))
		return
	}
	defer upstream.Close()

	awgMu.Lock()
	awgConns[upstream] = struct{}{}
	awgMu.Unlock()
	defer func() {
		awgMu.Lock()
		delete(awgConns, upstream)
		awgMu.Unlock()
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

// ---- UDP ASSOCIATE (демультиплексирование как в mieru, но стрим —
// нативный датаграммный сокет AWG: голый payload в обе стороны) ----

// awgUDPStream — один датаграммный сокет на один dest UDP-датаграмм
// (DialUDP по dest из заголовка). lastActivity — unix-время последней
// датаграммы, его смотрит idle-репер.
type awgUDPStream struct {
	conn         net.Conn // *gonet.UDPConn: Read/Write — датаграммы
	lastActivity atomic.Int64
}

// awgUDPAssoc — состояние одного SOCKS5 UDP ASSOCIATE (зеркало mieruUDPAssoc).
type awgUDPAssoc struct {
	inst       *awgInstance
	pc         *net.UDPConn
	mu         sync.Mutex
	clientAddr net.Addr
	streams    map[string]*awgUDPStream
}

// awgUDPAssociate обслуживает SOCKS5 UDP ASSOCIATE (зеркально udpAssociate
// из mieru.go): локальный UDP-сокет, BND-ответ, демультиплексирование
// датаграмм по dest на датаграммные сокеты AWG. Control-соединение держим
// открытым: его закрытие гасит associate со всеми стримами; awgStop гасит
// через реестр awgUDPAssocs.
func awgUDPAssociate(conn net.Conn, inst *awgInstance) {
	defer conn.Close()

	pc, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IP{127, 0, 0, 1}})
	if err != nil {
		conn.Write(socksReply(0x01))
		return
	}

	assoc := &awgUDPAssoc{inst: inst, pc: pc, streams: make(map[string]*awgUDPStream)}
	awgMu.Lock()
	awgUDPAssocs[assoc] = struct{}{}
	awgMu.Unlock()
	defer func() {
		awgMu.Lock()
		delete(awgUDPAssocs, assoc)
		awgMu.Unlock()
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

	// Idle-репер: закрывает стримы, молчащие дольше awgUDPIdleTimeout.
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

// serve — цикл чтения датаграмм из локального сокета (зеркало serve из
// mieru.go): клиента фиксируем по первой датаграмме, чужие игнорируем;
// payload (без SOCKS5-заголовка) пишем в сокет стрима этого dest.
func (a *awgUDPAssoc) serve() {
	buf := make([]byte, 65536)
	for {
		n, raddr, err := a.pc.ReadFrom(buf)
		if err != nil {
			return // сокет закрыт (close / awgStop)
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
		stream := a.streams[key]
		a.mu.Unlock()
		if stream == nil {
			if a.streamCount() >= awgUDPMaxStreams {
				continue // лимит стримов — дроп датаграммы, не ошибка
			}
			stream = a.newStream(key, host, port, clientAddr)
			if stream == nil {
				continue // сокет не поднялся — дроп
			}
		}
		stream.touch()
		if _, err := stream.conn.Write(payload); err != nil {
			a.dropStream(key, stream)
		}
	}
}

func (s *awgUDPStream) touch() {
	s.lastActivity.Store(time.Now().Unix())
}

// streamCount — текущее число живых стримов (под мьютексом).
func (a *awgUDPAssoc) streamCount() int {
	a.mu.Lock()
	defer a.mu.Unlock()
	return len(a.streams)
}

// newStream поднимает датаграммный сокет AWG на dest и гороутину чтения
// ответов: датаграмма → SOCKS5 UDP-заголовок (dest) → клиенту.
func (a *awgUDPAssoc) newStream(key, host string, port int, clientAddr net.Addr) *awgUDPStream {
	ctx, cancel := context.WithTimeout(context.Background(), awgDialTimeout)
	defer cancel()
	conn, err := a.inst.DialUDP(ctx, host, port)
	if err != nil {
		return nil
	}
	stream := &awgUDPStream{conn: conn}
	stream.touch()

	a.mu.Lock()
	a.streams[key] = stream
	a.mu.Unlock()

	go func() {
		buf := make([]byte, 65536)
		for {
			n, err := conn.Read(buf)
			if err != nil {
				a.dropStream(key, stream)
				return
			}
			stream.touch()
			// в AWG UDP нативный: стрим — голые датаграммы, заголовок
			// SOCKS5 добавляем сами (как ждёт Xray socks-outbound)
			datagram := append(socksUDPHeader(host, port), buf[:n]...)
			if _, err := a.pc.WriteTo(datagram, clientAddr); err != nil {
				a.dropStream(key, stream)
				return
			}
		}
	}()
	return stream
}

// dropStream закрывает и удаляет стрим из карты, если в карте ещё лежит
// именно он.
func (a *awgUDPAssoc) dropStream(key string, s *awgUDPStream) {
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

// reaper раз в awgUDPReapPeriod закрывает стримы без активности дольше
// awgUDPIdleTimeout.
func (a *awgUDPAssoc) reaper(stop <-chan struct{}) {
	t := time.NewTicker(awgUDPReapPeriod)
	defer t.Stop()
	idleSec := int64(awgUDPIdleTimeout / time.Second)
	for {
		select {
		case <-stop:
			return
		case now := <-t.C:
			nowUnix := now.Unix()
			a.mu.Lock()
			var stale []*awgUDPStream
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

// close гасит associate: UDP-сокет (будит serve) и все стримы.
func (a *awgUDPAssoc) close() {
	_ = a.pc.Close()
	a.mu.Lock()
	streams := a.streams
	a.streams = make(map[string]*awgUDPStream)
	a.mu.Unlock()
	for _, s := range streams {
		_ = s.conn.Close()
	}
}

func awgStop() {
	awgMu.Lock()
	defer awgMu.Unlock()

	if awgListener != nil {
		_ = awgListener.Close()
	}
	for conn := range awgConns {
		conn.Close()
	}
	awgConns = make(map[net.Conn]struct{})
	for assoc := range awgUDPAssocs {
		assoc.close()
	}
	awgUDPAssocs = make(map[*awgUDPAssoc]struct{})
	if awgInst != nil {
		awgInst.Close()
		awgInst = nil
	}
	awgListener = nil
	awgStopSignal = make(chan struct{})
}

// awgTunnelWrapper — JSON-обёртка профиля awg: {"awg":{...},"remarks":name}.
// Секция awg — AWGLinkConfig (awgStart).
type awgTunnelWrapper struct {
	AWG     json.RawMessage `json:"awg"`
	Remarks string          `json:"remarks"`
}

// startAwgTunnel поднимает awg-адаптер (локальный SOCKS5) и запускает Xray
// с TUN-инбаундом, заворачивая весь трафик в SOCKS5-outbound на адаптер.
// wrapperJSON — обёртка {"awg":{"url":"vpn://..."},"remarks":name}.
// Возвращает "ok" при успехе; при ошибке — nil и текст в errOut
// (освобождается через freeString). При ошибке запуска Xray адаптер гасится.
//
//export startAwgTunnel
func startAwgTunnel(wrapperJSON *C.char, errOut **C.char) (ret *C.char) {
	ret = nil
	defer func() {
		if r := recover(); r != nil {
			logPanic("startAwgTunnel", r)
			stopXray() // паника обходит штатный cleanup — гасим полу-поднятое
			*errOut = C.CString(panicErr(r))
			ret = nil
		}
	}()
	var w awgTunnelWrapper
	if err := json.Unmarshal([]byte(C.GoString(wrapperJSON)), &w); err != nil {
		*errOut = C.CString(shortError("startAwgTunnel: " + err.Error()))
		return nil
	}
	if len(w.AWG) == 0 || string(w.AWG) == "null" {
		*errOut = C.CString("startAwgTunnel: missing awg section")
		return nil
	}

	addr, err := awgStart(string(w.AWG))
	if err != nil {
		*errOut = C.CString(shortError("startAwgTunnel: " + err.Error()))
		return nil
	}
	host, portStr, err := net.SplitHostPort(addr)
	if err != nil {
		awgStop()
		*errOut = C.CString(shortError("startAwgTunnel: " + err.Error()))
		return nil
	}
	port, err := strconv.Atoi(portStr)
	if err != nil {
		awgStop()
		*errOut = C.CString(shortError("startAwgTunnel: " + err.Error()))
		return nil
	}

	raw, err := json.Marshal(tunnelSocksXrayConfig(host, port, true))
	if err != nil {
		awgStop()
		*errOut = C.CString(shortError("startAwgTunnel: " + err.Error()))
		return nil
	}
	if err := startXrayInternal(string(raw)); err != nil {
		awgStop()
		*errOut = C.CString(shortError("startAwgTunnel: " + err.Error()))
		return nil
	}
	*errOut = nil
	return C.CString("ok")
}

//export startAwg
func startAwg(configJSON *C.char, errOut **C.char) (ret *C.char) {
	ret = nil
	defer func() {
		if r := recover(); r != nil {
			logPanic("startAwg", r)
			*errOut = C.CString(panicErr(r))
			ret = nil
		}
	}()
	addr, err := awgStart(C.GoString(configJSON))
	if err != nil {
		*errOut = C.CString("startAwg: " + err.Error())
		return nil
	}
	return C.CString(addr)
}

//export stopAwg
func stopAwg() {
	defer recoverVoidLog("stopAwg")
	awgStop()
}

// awgLinkInfo разбирает vpn://-ссылку без запуска туннеля: для имени
// сервера в приложении и TCPing-цели. Возвращает JSON {"name":...,
// "host":..., "port":...} или {"error":"..."} (C-строка, freeString).
//
//export awgLinkInfo
func awgLinkInfo(linkJSON *C.char) (ret *C.char) {
	ret = nil
	defer func() {
		if r := recover(); r != nil {
			logPanic("awgLinkInfo", r)
			// ответ-JSON с ошибкой — как у обычного пути разбора
			raw, _ := json.Marshal(map[string]string{"error": panicErr(r)})
			ret = C.CString(string(raw))
		}
	}()
	cfg, err := parseAwgLink(C.GoString(linkJSON))
	if err != nil {
		raw, _ := json.Marshal(map[string]string{"error": shortError("awgLinkInfo: " + err.Error())})
		return C.CString(string(raw))
	}
	name := cfg.Description
	if name == "" {
		name = cfg.HostName
	}
	if name == "" {
		name = "AmneziaWG"
	}
	raw, _ := json.Marshal(map[string]any{"name": name, "host": cfg.HostName, "port": cfg.Port})
	return C.CString(string(raw))
}
