package main

/*
#include <stdlib.h>
*/
import "C"

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"regexp"
	"runtime/debug"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/p1neappleXpress/OpenFlux/share"
	"github.com/p1neappleXpress/OpenFlux/transport"
	"github.com/p1neappleXpress/OpenFlux/transport/manager"
	"github.com/p1neappleXpress/OpenFlux/transport/registry"
	"github.com/p1neappleXpress/OpenFlux/tunnel"
)

// OpenFluxConfig — секция "openflux" обёртки: {"url":"openflux://v1/..."}.
// Саму ссылку разбирает ТОЛЬКО share.Decode (base64/deflate — их код).
type OpenFluxConfig struct {
	URL string `json:"url"`
}

func (c *OpenFluxConfig) Validate() error {
	if c.URL == "" {
		return errors.New("url is required")
	}
	// префикс регистронезависим для быстрой проверки; точную
	// регистрозависимость (openflux:// links are case-sensitive) проверяет
	// share.Decode со своей диагностикой
	if !strings.HasPrefix(strings.ToLower(c.URL), "openflux://") {
		return errors.New("url scheme must be openflux://")
	}
	return nil
}

const openfluxDialTimeout = 15 * time.Second

// Состояния адаптера (см. openfluxAdapter).
const (
	ofStateStarting   = "starting"   // синхронная фаза старта (краткая)
	ofStateConnecting = "connecting" // фоновый Session.Start / хендшейк
	ofStateConnected  = "connected"  // Session.IsConnected() == true
	ofStateDegraded   = "degraded"   // сессия поднята, но живого носителя нет
	ofStateFailed     = "failed"     // фоновый старт упал окончательно
	ofStateStopped    = "stopped"
)

// Состояния носителя.
const (
	ofCarrierUp         = "up"
	ofCarrierConnecting = "connecting"
	ofCarrierFailed     = "failed"
	ofCarrierCaptcha    = "captcha-required"
)

// openfluxLinkConfig декодирует ссылку и проверяет ограничения адаптера:
// stream-режим (phpbox-выходы) не поддерживается, транспортов хотя бы один,
// при negotiate задан secret (сама ссылка это тоже требует — дублируем для
// понятных текстов до запуска сессии). Возвращает конфиг и secret (для
// redaction текстов, попадающих в статус/лог).
func openfluxLinkConfig(rawURL string) (share.Config, string, error) {
	cfg, err := share.Decode(rawURL)
	if err != nil {
		return share.Config{}, "", fmt.Errorf("link: %w", err)
	}
	if cfg.Mode == share.ModeStream {
		return share.Config{}, "", errors.New("link: stream mode не поддерживается")
	}
	if len(cfg.Transports) == 0 {
		return share.Config{}, "", errors.New("link: no transports")
	}
	if cfg.Negotiate && cfg.Secret == "" {
		return share.Config{}, "", errors.New("link: negotiate requires a secret")
	}
	return cfg, cfg.Secret, nil
}

// openfluxSpec — один транспорт сессии OpenFlux: параметры как в
// sessionSpecsOf их mobile-моста (direct → dial в params, url пустой),
// имя — Name или Type (дубликаты типа получают суффикс -N).
type openfluxSpec struct {
	Name     string
	Type     string
	URL      string
	Priority int
	Params   map[string]any
}

func openfluxSpecsOf(c share.Config) []openfluxSpec {
	specs := make([]openfluxSpec, 0, len(c.Transports))
	seen := make(map[string]int)
	for _, t := range c.Transports {
		name := t.Name
		if name == "" {
			seen[t.Type]++
			name = t.Type
			if n := seen[t.Type]; n > 1 {
				name = fmt.Sprintf("%s-%d", t.Type, n)
			}
		}
		spec := openfluxSpec{Name: name, Type: t.Type, URL: t.URL, Priority: t.Priority}
		if t.Type == "direct" {
			spec.URL = ""
			spec.Params = map[string]any{"dial": t.Dial}
		}
		specs = append(specs, spec)
	}
	return specs
}

// ---- redaction / классификация ----

// openfluxMaxErrLen — потолок длины текста ошибки в статусе/логе.
const openfluxMaxErrLen = 300

var openfluxLinkRE = regexp.MustCompile(`openflux://[^\s"']+`)

// openfluxSanitize готовит текст к записи в статус/лог: обрезает длину,
// вымарывает secret и openflux://-ссылки. Куки носителей в тексты ошибок
// не попадают — их никуда не пишем.
func openfluxSanitize(text, secret string) string {
	t := strings.TrimSpace(text)
	if t == "" {
		return ""
	}
	if r := []rune(t); len(r) > openfluxMaxErrLen {
		t = string(r[:openfluxMaxErrLen]) + "…"
	}
	if secret != "" && len(secret) >= 4 {
		t = strings.ReplaceAll(t, secret, "«secret»")
	}
	t = openfluxLinkRE.ReplaceAllString(t, "openflux://…")
	return t
}

// Статусы документа носителя — без жёстких выводов («документ удалён» не
// утверждаем: причина может быть и сетевой, и капчей).
const (
	ofDocUnknown     = "unknown"
	ofDocOK          = "ok"
	ofDocCaptcha     = "captcha"
	ofDocLogin       = "login"
	ofDocUnavailable = "unavailable"
)

// openfluxClassifyError классифицирует текст ошибки носителя:
// errType — технический тип, docStatus — гипотеза о состоянии документа.
func openfluxClassifyError(text string) (errType, docStatus string) {
	t := strings.ToLower(text)
	switch {
	case strings.Contains(t, "captcha"), strings.Contains(t, "smartcaptcha"):
		return "captcha", ofDocCaptcha
	case strings.Contains(t, "login"), strings.Contains(t, "passport"):
		return "login", ofDocLogin
	case strings.Contains(t, "action_url"), strings.Contains(t, "parse"), strings.Contains(t, "json"):
		return "parse", ofDocUnknown
	case strings.Contains(t, "room list"), strings.Contains(t, "no lane started"):
		return "config", ofDocUnknown
	case strings.Contains(t, "403"), strings.Contains(t, "forbidden"), strings.Contains(t, "room is not found"):
		return "forbidden", ofDocUnavailable
	case strings.Contains(t, "404"), strings.Contains(t, "not found"), strings.Contains(t, "deleted"), strings.Contains(t, "removed"):
		return "missing", ofDocUnavailable
	case strings.Contains(t, "unreachable"), strings.Contains(t, "refused"), strings.Contains(t, "timeout"), strings.Contains(t, "no route"):
		return "network", ofDocUnavailable
	default:
		return "error", ofDocUnknown
	}
}

// ---- обёртка носителя: перехват ошибок Start и подписки ErrorNotifier ----

// openfluxBuildHooks — колбэки построения (nil у изолированных инстансов
// пинга/тестов: без записи в глобальное состояние).
type openfluxBuildHooks struct {
	onCarrierStart func(name string, err error)
	onCaptcha      func(name, url, reason string)
}

// openfluxCarrierWrap оборачивает raw-транспорт: Session стартует/рестартит
// носители в фоне, и перехват Start-ошибок — единственная точка, где видны
// причины («room list», «captcha required», «action_url missing»).
// SetErrorNotifier пробрасывается менеджеру (он подписывается на обёртку),
// сами репорты идут через Manager.NotifyCaptcha → captchaNotifier.
type openfluxCarrierWrap struct {
	transport.Transport
	name     string
	typ      string
	priority int
	hooks    *openfluxBuildHooks
}

func (w *openfluxCarrierWrap) Start() error {
	err := w.Transport.Start()
	if w.hooks != nil && w.hooks.onCarrierStart != nil {
		w.hooks.onCarrierStart(w.name, err)
	}
	return err
}

func (w *openfluxCarrierWrap) SetErrorNotifier(fn func(err error, transportName, url, html, reason string)) {
	if en, ok := w.Transport.(transport.ErrorNotifier); ok {
		en.SetErrorNotifier(fn)
	}
}

// openfluxInstance — поднятый туннель OpenFlux: согласованная Session
// (транспорты из ссылки, обёрнутые в openfluxCarrierWrap), Manager
// (cookie-обмен/captcha-репорты) и TCPTunnel (gVisor-стек) поверх сессии.
// Диалы идут через gVisor, домены резолвит сам туннель системным резолвером.
type openfluxInstance struct {
	sess     *transport.Session
	mgr      *manager.Manager
	tun      *tunnel.TCPTunnel
	carriers []*openfluxCarrierWrap // raw-обёртки для IsConnected/Stats
	secret   string
}

// close гасит инстанс: gVisor-стек, затем carriers сессии. SOCKS5-фронтенд
// (если поднят) гасится ДО этого вызовом socks5Server.stop(). Идемпотентен.
func (o *openfluxInstance) close() {
	if o.tun != nil {
		o.tun.Close()
	}
	_ = o.sess.Stop()
}

// openfluxBackend — SOCKS5-фронтенд поверх туннеля OpenFlux.
type openfluxBackend struct {
	tun *tunnel.TCPTunnel
}

func (b openfluxBackend) DialContext(ctx context.Context, host string, port int) (net.Conn, error) {
	_ = ctx // у DialTCP свой таймаут
	return b.tun.DialTCP(net.JoinHostPort(host, strconv.Itoa(port)))
}

func (b openfluxBackend) DialUDP(ctx context.Context, host string, port int) (net.Conn, error) {
	_ = ctx // у DialUDP свой таймаут резолва/диала
	return b.tun.DialUDP(net.JoinHostPort(host, strconv.Itoa(port)))
}

// openfluxBuild синхронно строит Session + carriers + Manager + gVisor-
// туннель из конфига ссылки (прямой wiring: transport/registry +
// transport.Session + transport/manager + tunnel, без их mobile):
// transports через registry.New (LowMemory/StrictDirect, direct → dial),
// capability IPv4/TCP/UDP + ICMP-ошибки, контекст шифрования и
// альтернативы — по их правилу transport.KDFContexts. НЕ запускает
// Session.Start. Ошибка любого этапа гасит частично поднятое.
func openfluxBuild(c share.Config, hooks *openfluxBuildHooks) (*openfluxInstance, error) {
	specs := openfluxSpecsOf(c)
	if len(specs) == 0 {
		return nil, errors.New("link has no transports")
	}

	sources := make([]transport.ContextSource, len(specs))
	for i, s := range specs {
		sources[i] = transport.ContextSource{Type: s.Type, URL: s.URL, Priority: s.Priority}
	}
	kdfContext, _ := transport.KDFContexts(c.Context, "", sources)

	caps := transport.CapabilityIPv4 | transport.CapabilityTCP |
		transport.CapabilityUDP | transport.CapabilityICMPErrors
	sess, err := transport.NewSession(transport.PeerParameters{
		Capabilities:  caps,
		MaxPacketSize: transport.MaxNegotiatedPacket,
	}, false)
	if err != nil {
		return nil, fmt.Errorf("new session: %w", err)
	}
	// одиночный носитель — классический фолбэк, пока выход не ответил
	// хендшейком (зеркало их buildSessionWith с опциями по умолчанию)
	if len(specs) == 1 {
		sess.SetClassic(transport.CodecBatched)
	}
	// АЛЬТЕРНАТИВНЫЕ KDF-КОНТЕКСТЫ НЕ ПЕРЕДАЁМ (SetAlternateContexts не
	// зовём): их keyStore деривирует каждый кандидат фоновой
	// crypto.deriveAlternates ПОСЛЕ хендшейка — по 32 МиБ транзитного
	// scrypt-буфера на контекст (до 8), это и убивало расширение jetsam'ом.
	// Наша нода выводит primary по тому же правилу KDFContexts —
	// альтернативы не нужны; при пустом pending их код не деградирует:
	// keys[0]=primary, sendKeys/open/failed корректны, deriveMore — no-op.

	mgr := manager.New(sess, nil, c.Secret, kdfContext)
	sess.SetControlHandler(mgr.DispatchControl)
	mgr.SetCaptchaNotifier(func(name, url, html, reason string) {
		if hooks != nil && hooks.onCaptcha != nil {
			hooks.onCaptcha(name, url, reason)
		}
	})
	// AuthRequired от ноды (проверку надо проходить с адреса ноды) —
	// тем же колбэком
	mgr.SetRemoteAuthNotifier(func(name, url, html, reason string) {
		if hooks != nil && hooks.onCaptcha != nil {
			hooks.onCaptcha(name, url, reason)
		}
	})

	inst := &openfluxInstance{sess: sess, mgr: mgr, secret: c.Secret}
	for _, spec := range specs {
		raw, err := registry.New(spec.Type, spec.URL, spec.Params, registry.Options{
			Base:         transport.DefaultConfig(),
			LowMemory:    true,
			StrictDirect: true,
		})
		if err != nil {
			_ = sess.Stop()
			return nil, fmt.Errorf("transport %s: %w", spec.Name, err)
		}
		wrap := &openfluxCarrierWrap{Transport: raw, name: spec.Name, typ: spec.Type, priority: spec.Priority, hooks: hooks}
		if err := sess.AddTransport(spec.Name, wrap, c.Secret, kdfContext, spec.Priority); err != nil {
			_ = sess.Stop()
			return nil, fmt.Errorf("add transport %s: %w", spec.Name, err)
		}
		// cookie-provider ищем на RAW-транспорте (обёртка их не пробрасывает)
		provider, _ := raw.(manager.CookieProvider)
		if err := mgr.Add(spec.Name, spec.Type, wrap, spec.Priority, provider); err != nil {
			_ = sess.Stop()
			return nil, fmt.Errorf("manager add %s: %w", spec.Name, err)
		}
		if spec.Type != "direct" && spec.Type != "oneme" {
			mgr.SetURL(spec.Name, spec.URL)
		}
		inst.carriers = append(inst.carriers, wrap)
	}

	openfluxTuneBuffers()
	inst.tun = tunnel.NewTCPTunnelMode(sess, false, tunnel.ExitModeL4)
	if err := inst.tun.Err(); err != nil {
		_ = sess.Stop()
		return nil, fmt.Errorf("tunnel: %w", err)
	}
	return inst, nil
}

// openfluxTuneBuffersOnce — буферы TCP gVisor-стека OpenFlux: их дефолты
// (4/16/64 МиБ на соединение) не лезут в бюджет Network Extension (~50 МБ);
// применяем умеренные 128 КиБ / 1 МиБ / 4 МиБ (мин/дефолт/максимум
// авторазмера). Читаются TuneTCP при создании стека, поэтому — до
// NewTCPTunnelMode; Once — пинг-инстансы стартуют параллельно адаптеру.
var openfluxTuneBuffersOnce sync.Once

func openfluxTuneBuffers() {
	openfluxTuneBuffersOnce.Do(func() {
		tunnel.TCPBufMin = 128 * 1024
		tunnel.TCPBufDefault = 1024 * 1024
		tunnel.TCPBufMax = 4 * 1024 * 1024
	})
}

// openfluxTightMemLimit/openfluxRestoreMemLimit — лимит памяти
// connect-фазы (scrypt-деривации KDF, 32 МиБ транзитом каждая) и возврат
// к рабочему (см. константы coreConnectMemLimit/coreMemLimit в main.go).
// Ужимает только startOpenFluxTunnel; восстановление — при первом
// connected (до старта Xray), при fail фонового старта и в openfluxStop.
func openfluxTightMemLimit()   { debug.SetMemoryLimit(coreConnectMemLimit) }
func openfluxRestoreMemLimit() { debug.SetMemoryLimit(coreMemLimit) }

// openfluxAdapterIs — глобальная точка всё ещё этот адаптер (поколение).
func openfluxAdapterIs(a *openfluxAdapter) bool {
	openfluxMu.Lock()
	defer openfluxMu.Unlock()
	return openfluxA == a
}

// failNow — внешняя (не Session) ошибка после старта: failed + локальный
// cleanup адаптера (Xray гасит вызывающий через stopXray).
func (a *openfluxAdapter) failNow(reason string) {
	a.mu.Lock()
	if a.stopped {
		a.mu.Unlock()
		return
	}
	a.setStateLocked(ofStateFailed, openfluxSanitize(reason, a.secret))
	srv, inst := a.srv, a.inst
	a.srv, a.inst = nil, nil
	a.mu.Unlock()
	openfluxRestoreMemLimit()
	if srv != nil {
		srv.stop()
	}
	if inst != nil {
		inst.close()
	}
}

// openfluxXrayStartFn — шов старта Xray для тестов (startXrayInternal в бою).
var openfluxXrayStartFn = startXrayInternal

// openfluxStartXrayWhenConnected — отложенный старт Xray (onConnected
// адаптера): вызывается ИЗ watchLoop после первого connected, но поколение
// и состояние могли смениться в окне между — перепроверяем. TUN-fd
// (setTunFd) живёт, пока живо расширение: отложенный старт валиден.
func openfluxStartXrayWhenConnected(a *openfluxAdapter, socksAddr string) {
	// поколение/состояние могли смениться между connected и вызовом
	if !openfluxAdapterIs(a) || openfluxAdapterState() != ofStateConnected {
		return
	}
	host, portStr, err := net.SplitHostPort(socksAddr)
	if err != nil {
		a.failNow("socks addr: " + err.Error())
		stopXray()
		return
	}
	port, err := strconv.Atoi(portStr)
	if err != nil {
		a.failNow("socks port: " + err.Error())
		stopXray()
		return
	}
	raw, err := json.Marshal(tunnelSocksXrayConfig(host, port, true))
	if err != nil {
		a.failNow("xray config: " + err.Error())
		stopXray()
		return
	}
	if err := openfluxXrayStartFn(string(raw)); err != nil {
		a.failNow("xray: " + err.Error())
		stopXray()
		return
	}
	// гонка: стоп/фейл в окне между проверкой и стартом — не оставляем
	// Xray с мёртвым outbound
	if !openfluxAdapterIs(a) || openfluxAdapterState() == ofStateFailed {
		stopXray()
	}
}

// openfluxUp — build + синхронный Session.Start (ждёт хендшейк до 20 с):
// путь пинга и изолированных тестов, где нужен ГОТОВЫЙ туннель.
func openfluxUp(c share.Config) (*openfluxInstance, error) {
	inst, err := openfluxBuild(c, nil)
	if err != nil {
		return nil, err
	}
	if err := inst.sess.Start(); err != nil {
		inst.close()
		return nil, fmt.Errorf("session start: %w", err)
	}
	return inst, nil
}

// ---- адаптер: состояния, per-carrier, лог, exit-ip ----

// openfluxLogCap — ёмкость ring-буфера журнала адаптера.
const openfluxLogCap = 512

// openfluxLogLimit — максимум записей в одном ответе /openflux/log.
const openfluxLogLimit = 200

// Период опроса состояния (Session.IsConnected + носители).
const openfluxWatchPeriod = 250 * time.Millisecond

// openfluxLogEntry — запись redacted-журнала адаптера.
type openfluxLogEntry struct {
	Cursor  int64     `json:"cursor"`
	Time    time.Time `json:"time"`
	Event   string    `json:"event"` // state | carrier | captcha | exit-ip | start | stop
	Carrier string    `json:"carrier,omitempty"`
	Message string    `json:"message"`
}

// openfluxCarrierStatus — per-carrier состояние (redacted).
type openfluxCarrierStatus struct {
	Type      string    `json:"type"`
	Name      string    `json:"name"`
	Priority  int       `json:"priority"`
	State     string    `json:"state"` // up | connecting | failed | captcha-required
	Error     string    `json:"error"`
	ErrorType string    `json:"errorType"`
	DocStatus string    `json:"docStatus"` // unknown | ok | captcha | login | unavailable
	Updated   time.Time `json:"updated"`
}

// openfluxCaptchaStatus — незакрытая капча/логин-требование.
type openfluxCaptchaStatus struct {
	Carrier string    `json:"carrier"`
	URL     string    `json:"url"`
	Reason  string    `json:"reason"`
	Time    time.Time `json:"time"`
}

// openfluxExitIPResult — кэш exit-IP.
type openfluxExitIPResult struct {
	IP         string    `json:"ip"`
	Time       time.Time `json:"time"`
	Error      string    `json:"error"`
	InProgress bool      `json:"inProgress"`
}

// openfluxAdapter — глобальное состояние адаптера. Session.Start() —
// фоновая гороутина (хендшейк до 20 с): ответ startTunnel уходит сразу
// после подъёма SOCKS+Xray, iOS-watchdog не ждёт.
// Поколение gen инвалидирует фоновые гороутины при stop/рестарте:
// гороутина, завершившаяся ошибкой, не чистит уже остановленное.
// Порядок блокировок: данные Session/носителей читаются ВНЕ a.mu
// (колбэки транспортов берут только a.mu; обратный порядок — дедлок).
type openfluxAdapter struct {
	mu sync.Mutex

	gen          uint64
	stopped      bool // stop/cleanup уже выполнен (защита от повторного close)
	state        string
	stateAt      time.Time
	startErr     string // причина последнего перехода в failed
	startedAt    time.Time
	handshakeOK  bool
	handshakeAt  time.Time
	handshakeDur time.Duration

	carriers     map[string]*openfluxCarrierStatus
	carrierOrder []string // по приоритету, как в спеках
	captcha      *openfluxCaptchaStatus

	inst        *openfluxInstance
	srv         *socks5Server
	socksAddr   string
	secret      string
	onFail      func() // после окончательной ошибки старта (startOpenFluxTunnel: stopXray)
	onConnected func() // единожды при первом connected (startOpenFluxTunnel: отложенный старт Xray)
	stopCh      chan struct{}

	log        []openfluxLogEntry
	logCursor  int64
	logDropped uint64

	exitIP     openfluxExitIPResult
	exitIPBusy bool

	carrierStarts uint64
}

var (
	openfluxMu sync.Mutex
	openfluxA  *openfluxAdapter
)

// openfluxLiveTransports — носители, через которые сессия сейчас гонит
// трафик (диагностика для тестов: какой carrier выбран).
func openfluxLiveTransports() []string {
	openfluxMu.Lock()
	a := openfluxA
	openfluxMu.Unlock()
	if a == nil {
		return nil
	}
	if inst := a.instSnapshot(); inst != nil {
		return inst.sess.LiveTransports()
	}
	return nil
}

// instSnapshot возвращает текущий инстанс (nil после stop).
func (a *openfluxAdapter) instSnapshot() *openfluxInstance {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.inst
}

// openfluxLogLocked пишет запись в буфер (redaction ДО записи — тексты
// приходят уже sanitised). Вызывающий держит a.mu.
func (a *openfluxAdapter) openfluxLogLocked(event, carrier, message string) {
	a.logCursor++
	a.log = append(a.log, openfluxLogEntry{
		Cursor: a.logCursor, Time: time.Now(), Event: event, Carrier: carrier, Message: message,
	})
	if len(a.log) > openfluxLogCap {
		drop := len(a.log) - openfluxLogCap
		a.log = append(a.log[:0], a.log[drop:]...)
		a.logDropped += uint64(drop)
	}
}

func (a *openfluxAdapter) logf(event, carrier, format string, args ...any) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.openfluxLogLocked(event, carrier, openfluxSanitize(fmt.Sprintf(format, args...), a.secret))
}

// setStateLocked переводит состояние и логирует переход.
func (a *openfluxAdapter) setStateLocked(state, reason string) {
	if a.state == state {
		return
	}
	a.state = state
	a.stateAt = time.Now()
	if state == ofStateFailed {
		a.startErr = reason
	}
	a.openfluxLogLocked("state", "", state+" "+reason)
}

// carrierLocked возвращает (создавая) запись носителя.
func (a *openfluxAdapter) carrierLocked(name string) *openfluxCarrierStatus {
	c, ok := a.carriers[name]
	if !ok {
		c = &openfluxCarrierStatus{Name: name, State: ofCarrierConnecting, DocStatus: ofDocUnknown}
		a.carriers[name] = c
	}
	return c
}

// recordCarrierStart — из перехвата Start обёртки: ошибка носителя
// (старт или фоновый рестарт), nil — носитель стартовал.
func (a *openfluxAdapter) recordCarrierStart(name string, err error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.carrierStarts++
	c := a.carrierLocked(name)
	c.Updated = time.Now()
	if err == nil {
		// рестарт после ошибки — ошибка больше не актуальна
		if c.State == ofCarrierFailed || c.State == ofCarrierCaptcha {
			c.State = ofCarrierConnecting
			c.Error, c.ErrorType = "", ""
		}
		return
	}
	errType, doc := openfluxClassifyError(err.Error())
	c.Error = openfluxSanitize(err.Error(), a.secret)
	c.ErrorType = errType
	c.DocStatus = doc
	if errType == "captcha" || errType == "login" {
		c.State = ofCarrierCaptcha
	} else {
		c.State = ofCarrierFailed
	}
	a.openfluxLogLocked("carrier", name, "start failed: "+c.Error)
}

// recordCaptcha — из Manager.SetCaptchaNotifier / SetRemoteAuthNotifier.
func (a *openfluxAdapter) recordCaptcha(name, url, reason string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	c := a.carrierLocked(name)
	c.State = ofCarrierCaptcha
	switch reason {
	case "login":
		c.DocStatus = ofDocLogin
	case "":
		// причина неизвестна — статус не меняем
	default:
		c.DocStatus = ofDocCaptcha
	}
	c.Updated = time.Now()
	a.captcha = &openfluxCaptchaStatus{
		Carrier: name,
		URL:     openfluxSanitize(url, a.secret),
		Reason:  reason,
		Time:    time.Now(),
	}
	a.openfluxLogLocked("captcha", name, "captcha/login required: "+reason)
}

// connectLoop — фоновый Session.Start: окончательная ошибка → состояние
// failed + cleanup (onFail у startOpenFluxTunnel гасит и Xray; иначе
// адаптер чистит только себя).
func (a *openfluxAdapter) connectLoop(inst *openfluxInstance) {
	a.mu.Lock()
	gen := a.gen
	if a.stopped {
		// остановили до запуска гороутины — cleanup уже сделан
		a.mu.Unlock()
		return
	}
	a.setStateLocked(ofStateConnecting, "(session start)")
	a.mu.Unlock()

	// мусор build-фазы (транзитные scrypt-буферы) — до хендшейка
	debug.FreeOSMemory()

	startErr := inst.sess.Start()

	a.mu.Lock()
	if a.gen != gen || a.stopped {
		// остановили/перезапустили параллельно — cleanup уже сделан
		a.mu.Unlock()
		openfluxRestoreMemLimit()
		return
	}
	if startErr != nil {
		msg := openfluxSanitize(startErr.Error(), a.secret)
		a.setStateLocked(ofStateFailed, msg)
		srv, inst0 := a.srv, a.inst
		a.srv, a.inst = nil, nil
		a.mu.Unlock()
		openfluxRestoreMemLimit()
		if a.onFailGuarded() {
			// stopXray выполнен: гасит Xray и адаптер (идемпотентно)
			return
		}
		if srv != nil {
			srv.stop()
		}
		if inst0 != nil {
			inst0.close()
		}
		return
	}
	a.mu.Unlock()
	// старт ОК: connected/degraded отслеживает watchLoop
}

// onFailGuarded вызывает onFail (stopXray у startOpenFluxTunnel) ТОЛЬКО
// если глобальный адаптер всё ещё этот инстанс: onFail останавливает весь
// туннель, и без проверки гонка поколений — старый фоновый fail гасил бы
// НОВЫЙ туннель (перезапуск по stopXray → startTunnel). Неактуальному
// поколению остаётся локальный cleanup, который делает вызывающий.
func (a *openfluxAdapter) onFailGuarded() bool {
	if a.onFail == nil {
		return false
	}
	openfluxMu.Lock()
	current := openfluxA == a
	openfluxMu.Unlock()
	if !current {
		return false
	}
	a.onFail()
	return true
}

// watchLoop опрашивает Session.IsConnected и носителей: connected при
// первом IsConnected (фиксирует время хендшейка), degraded — сессия
// поднята, но живого носителя нет; per-carrier up по raw.IsConnected().
func (a *openfluxAdapter) watchLoop(inst *openfluxInstance) {
	a.mu.Lock()
	gen := a.gen
	a.mu.Unlock()

	t := time.NewTicker(openfluxWatchPeriod)
	defer t.Stop()
	for {
		select {
		case <-a.stopCh:
			return
		case <-t.C:
		}
		// данные сессии — ВНЕ a.mu (порядок блокировок: sess → adapter)
		connected := inst.sess.IsConnected()
		mode := inst.sess.Mode()
		active := inst.sess.ActiveTransport()
		type carrierLive struct {
			name string
			up   bool
		}
		cl := make([]carrierLive, 0, len(inst.carriers))
		for _, w := range inst.carriers {
			cl = append(cl, carrierLive{name: w.name, up: w.Transport.IsConnected()})
		}

		var fireConnected func()
		firstConnected := false
		a.mu.Lock()
		if a.gen != gen || a.stopped || a.inst != inst {
			a.mu.Unlock()
			return
		}
		for _, c := range cl {
			cs := a.carrierLocked(c.name)
			if c.up {
				if cs.State != ofCarrierUp {
					cs.State = ofCarrierUp
					cs.DocStatus = ofDocOK
					cs.Updated = time.Now()
				}
			} else if cs.State == ofCarrierUp {
				cs.State = ofCarrierConnecting
				cs.Updated = time.Now()
			}
		}
		if connected {
			if !a.handshakeOK {
				a.handshakeOK = true
				a.handshakeAt = time.Now()
				a.handshakeDur = a.handshakeAt.Sub(a.startedAt)
				a.setStateLocked(ofStateConnected, fmt.Sprintf(
					"(handshake %d ms, mode %s, via %s)", a.handshakeDur.Milliseconds(), mode, active))
				firstConnected = true
				fireConnected = a.onConnected
				a.onConnected = nil
			} else if a.state == ofStateDegraded {
				a.setStateLocked(ofStateConnected, "(recovered, mode "+mode+")")
			}
			a.captcha = nil
		} else if a.state == ofStateConnected {
			a.setStateLocked(ofStateDegraded, "(no live carrier)")
		}
		a.mu.Unlock()
		if firstConnected {
			// хендшейк пройден: scrypt-пиков больше не будет — рабочий
			// лимит возвращаем ДО старта Xray (он тоже аллоцирует)
			openfluxRestoreMemLimit()
		}
		if fireConnected != nil {
			fireConnected()
		}
	}
}

// ---- lifecycle ----

// openfluxStartEx поднимает адаптер: синхронно — разбор ссылки, Session +
// carriers + Manager + gVisor-туннель + SOCKS listener; Session.Start —
// фоновой гороутиной. onFail (nil для auto-режима) вызывается при
// окончательной ошибке фонового старта. onConnected (nil, если отложенный
// старт Xray не нужен) вызывается ЕДИНЖДЫ при первом переходе в connected —
// startOpenFluxTunnel стартует Xray только тут, чтобы scrypt-пик хендшейка
// не складывался с памятью Xray.
func openfluxStartEx(cfgJSON string, onFail func(), onConnected func(a *openfluxAdapter, socksAddr string)) (string, error) {
	var cfg OpenFluxConfig
	if err := json.Unmarshal([]byte(cfgJSON), &cfg); err != nil {
		return "", fmt.Errorf("json unmarshal: %w", err)
	}
	if err := cfg.Validate(); err != nil {
		return "", fmt.Errorf("validation: %w", err)
	}
	link, secret, err := openfluxLinkConfig(cfg.URL)
	if err != nil {
		return "", err
	}

	openfluxMu.Lock()
	defer openfluxMu.Unlock()

	if openfluxA != nil && openfluxA.inst != nil {
		return "", errors.New("openflux already running")
	}

	a := &openfluxAdapter{
		state:     ofStateStarting,
		stateAt:   time.Now(),
		startedAt: time.Now(),
		carriers:  make(map[string]*openfluxCarrierStatus),
		secret:    secret,
		onFail:    onFail,
		stopCh:    make(chan struct{}),
	}
	hooks := &openfluxBuildHooks{
		onCarrierStart: a.recordCarrierStart,
		onCaptcha:      a.recordCaptcha,
	}
	inst, err := openfluxBuild(link, hooks)
	if err != nil {
		return "", err
	}
	srv, err := startSocks5Server(openfluxBackend{tun: inst.tun}, openfluxDialTimeout)
	if err != nil {
		inst.close()
		return "", fmt.Errorf("listen: %w", err)
	}

	a.inst = inst
	a.srv = srv
	a.socksAddr = srv.addr()
	a.mu.Lock()
	for _, w := range inst.carriers {
		a.carrierOrder = append(a.carrierOrder, w.name)
		c := a.carrierLocked(w.name)
		c.Type, c.Priority = w.typ, w.priority
	}
	a.mu.Unlock()
	a.logf("start", "", "adapter built: %d carriers, socks %s", len(inst.carriers), a.socksAddr)

	if onConnected != nil {
		a.onConnected = func() { onConnected(a, a.socksAddr) }
	}
	go a.connectLoop(inst)
	go a.watchLoop(inst)

	openfluxA = a
	return a.socksAddr, nil
}

func openfluxStart(cfgJSON string) (string, error) {
	return openfluxStartEx(cfgJSON, nil, nil)
}

func openfluxStop() {
	openfluxMu.Lock()
	a := openfluxA
	openfluxMu.Unlock()
	if a == nil {
		return
	}
	a.mu.Lock()
	if a.stopped {
		a.mu.Unlock()
		return
	}
	a.stopped = true
	a.gen++ // фоновые гороутины этого поколения больше не действуют
	// failed не затираем stopped'ом: причина смерти VPN живёт в статусе
	if a.state != ofStateFailed {
		a.setStateLocked(ofStateStopped, "(stopped)")
	} else {
		a.openfluxLogLocked("stop", "", "cleanup after failure")
	}
	close(a.stopCh)
	srv, inst := a.srv, a.inst
	a.srv, a.inst = nil, nil
	a.onConnected = nil
	a.exitIPBusy = false
	a.exitIP.InProgress = false
	a.mu.Unlock()

	// connect-фаза ужимала лимит — возвращаем рабочий
	openfluxRestoreMemLimit()

	if srv != nil {
		srv.stop()
	}
	if inst != nil {
		inst.close()
	}
}

// ---- статус/лог/exit-ip JSON ----

// openfluxStatusJSON собирает JSON статуса (redacted). Порядок блокировок:
// данные сессии собираются ДО a.mu.
func openfluxStatusJSON() []byte {
	openfluxMu.Lock()
	a := openfluxA
	openfluxMu.Unlock()
	if a == nil {
		return mustJSON(map[string]any{"schema": 1, "state": ofStateStopped, "error": "adapter not started"})
	}

	// данные сессии — вне a.mu
	var sessData any
	if inst := a.instSnapshot(); inst != nil {
		st := inst.sess.Stats()
		sessData = map[string]any{
			"connected":       inst.sess.IsConnected(),
			"mode":            inst.sess.Mode(),
			"activeTransport": inst.sess.ActiveTransport(),
			"liveTransports":  inst.sess.LiveTransports(),
			"stats": map[string]any{
				"bytesSent":     st.BytesSent,
				"bytesReceived": st.BytesReceived,
				"packetsSent":   st.PacketsSent,
				"packetsRecv":   st.PacketsRecv,
				"reconnects":    st.Reconnects,
				"connected":     st.Connected,
			},
		}
	}

	a.mu.Lock()
	defer a.mu.Unlock()
	carriers := make([]map[string]any, 0, len(a.carrierOrder))
	docWorst, docReason, docCarrier := ofDocOK, "", ""
	for _, name := range a.carrierOrder {
		c := a.carriers[name]
		if c == nil {
			continue
		}
		carriers = append(carriers, map[string]any{
			"type": c.Type, "name": c.Name, "priority": c.Priority,
			"state": c.State, "error": c.Error, "errorType": c.ErrorType,
			"docStatus": c.DocStatus, "updated": c.Updated,
		})
		// worst-статус документа: captcha > login > unavailable > unknown > ok
		if c.DocStatus != ofDocOK && (docWorst == ofDocOK || docRank(c.DocStatus) > docRank(docWorst)) {
			docWorst, docReason, docCarrier = c.DocStatus, c.Error, c.Name
		}
	}
	return mustJSON(map[string]any{
		"schema":     1,
		"state":      a.state,
		"error":      a.startErr,
		"startedAt":  a.startedAt,
		"stateSince": a.stateAt,
		"handshake": map[string]any{
			"ok": a.handshakeOK,
			"at": a.handshakeAt,
			"ms": a.handshakeDur.Milliseconds(),
		},
		"session":    sessData,
		"carriers":   carriers,
		"captcha":    a.captcha,
		"socksAddr":  a.socksAddr,
		"logCursor":  a.logCursor,
		"logDropped": a.logDropped,
		"exitIP":     a.exitIP,
		"documentStatus": map[string]any{
			"state": docWorst, "reason": docReason, "carrier": docCarrier,
		},
		"counters": map[string]any{
			"carrierStarts": a.carrierStarts,
		},
	})
}

// docRank ранжирует статусы документа для worst-выбора.
func docRank(s string) int {
	switch s {
	case ofDocCaptcha:
		return 4
	case ofDocLogin:
		return 3
	case ofDocUnavailable:
		return 2
	case ofDocUnknown:
		return 1
	}
	return 0
}

// openfluxLogJSON отдаёт записи журнала после курсора since (монотонный
// cursor, лимит openfluxLogLimit на ответ). next — курсор последней
// ОТДАННОЙ записи (не последней в буфере): при накоплении > лимита клиент
// дочитывает остаток следующим запросом, ничего не пропуская. dropped —
// вытесненные из буфера записи плюс пропущенные запросом (since старше
// самой старой записи буфера).
func openfluxLogJSON(since int64) []byte {
	openfluxMu.Lock()
	a := openfluxA
	openfluxMu.Unlock()
	if a == nil {
		return mustJSON(map[string]any{"entries": []openfluxLogEntry{}, "next": 0})
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	entries := make([]openfluxLogEntry, 0, openfluxLogLimit)
	next := since
	for _, e := range a.log {
		if e.Cursor <= since {
			continue
		}
		if len(entries) >= openfluxLogLimit {
			break
		}
		entries = append(entries, e)
		next = e.Cursor
	}
	dropped := a.logDropped
	// cursor монотонный без пропусков: всё между since и самой старой
	// записью буфера вытеснено — считаем пропущенное
	if len(a.log) > 0 && since < a.log[0].Cursor-1 {
		dropped += uint64(a.log[0].Cursor - 1 - since)
	}
	return mustJSON(map[string]any{"entries": entries, "next": next, "dropped": dropped})
}

// openfluxExitIPTarget — цель запроса exit-IP (переопределяется в тестах).
var openfluxExitIPTarget = "api.ipify.org:80"

// openfluxExitIPRefresh запускает асинхронный запрос exit-IP ЧЕРЕЗ адаптер
// (SOCKS5-фронтенд → gVisor → сессия), не системным http напрямую.
func openfluxExitIPRefresh() {
	openfluxMu.Lock()
	a := openfluxA
	openfluxMu.Unlock()
	if a == nil {
		return
	}
	a.mu.Lock()
	if a.exitIPBusy {
		a.mu.Unlock()
		return
	}
	addr := a.socksAddr
	a.exitIPBusy = true
	a.exitIP.InProgress = true
	a.mu.Unlock()

	go func() {
		ip, err := openfluxSocksGetIP(addr, openfluxExitIPTarget, 15*time.Second)
		a.mu.Lock()
		defer a.mu.Unlock()
		a.exitIPBusy = false
		a.exitIP.InProgress = false
		a.exitIP.Time = time.Now()
		if err != nil {
			a.exitIP.Error = openfluxSanitize(err.Error(), a.secret)
			a.exitIP.IP = ""
			a.openfluxLogLocked("exit-ip", "", "refresh failed: "+a.exitIP.Error)
			return
		}
		a.exitIP.IP = ip
		a.exitIP.Error = ""
		a.openfluxLogLocked("exit-ip", "", "exit ip: "+ip)
	}()
}

// openfluxExitIPJSON — кэшированный результат {ip,time,error,inProgress}.
func openfluxExitIPJSON() []byte {
	openfluxMu.Lock()
	a := openfluxA
	openfluxMu.Unlock()
	if a == nil {
		return mustJSON(map[string]any{"ip": "", "time": time.Time{}, "error": "adapter not started", "inProgress": false})
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	return mustJSON(a.exitIP)
}

// openfluxSocksGetIP — HTTP GET через локальный SOCKS5 адаптера (полный
// пользовательский путь), ответ — голый IP.
func openfluxSocksGetIP(socksAddr, target string, timeout time.Duration) (string, error) {
	host, portStr, err := net.SplitHostPort(target)
	if err != nil {
		return "", err
	}
	port, err := strconv.Atoi(portStr)
	if err != nil || port < 1 || port > 65535 {
		return "", fmt.Errorf("bad target %q", target)
	}

	conn, err := net.DialTimeout("tcp", socksAddr, timeout)
	if err != nil {
		return "", fmt.Errorf("dial socks: %w", err)
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(timeout))

	// greeting no-auth
	if _, err := conn.Write([]byte{0x05, 0x01, 0x00}); err != nil {
		return "", fmt.Errorf("greeting: %w", err)
	}
	g := make([]byte, 2)
	if _, err := io.ReadFull(conn, g); err != nil {
		return "", fmt.Errorf("greeting read: %w", err)
	}
	if g[0] != 0x05 || g[1] != 0x00 {
		return "", fmt.Errorf("greeting rejected: %v", g)
	}

	// CONNECT (ATYP domain)
	req := []byte{0x05, 0x01, 0x00, 0x03, byte(len(host))}
	req = append(req, host...)
	req = append(req, byte(port>>8), byte(port))
	if _, err := conn.Write(req); err != nil {
		return "", fmt.Errorf("connect write: %w", err)
	}
	rep := make([]byte, 10)
	if _, err := io.ReadFull(conn, rep); err != nil {
		return "", fmt.Errorf("connect read: %w", err)
	}
	if rep[1] != 0x00 {
		return "", fmt.Errorf("socks CONNECT failed, rep=%d", rep[1])
	}

	httpReq := "GET / HTTP/1.1\r\nHost: " + host + "\r\nUser-Agent: curl/8\r\nConnection: close\r\n\r\n"
	if _, err := conn.Write([]byte(httpReq)); err != nil {
		return "", fmt.Errorf("http write: %w", err)
	}
	resp, err := io.ReadAll(conn)
	if err != nil {
		return "", fmt.Errorf("http read: %w", err)
	}
	body := string(resp)
	if sep := strings.Index(body, "\r\n\r\n"); sep >= 0 {
		body = body[sep+4:]
	}
	// ipify отвечает голым IP; допускаем мусор вокруг
	for _, line := range strings.Split(body, "\n") {
		if v := strings.TrimSpace(line); net.ParseIP(v) != nil {
			return v, nil
		}
	}
	return "", fmt.Errorf("no ip in response (%d bytes)", len(resp))
}

func mustJSON(v any) []byte {
	b, err := json.Marshal(v)
	if err != nil {
		return []byte(`{"error":"json marshal"}`)
	}
	return b
}

// ---- обёртка startTunnel ----

// openfluxTunnelWrapper — JSON-обёртка профиля openflux:
// {"openflux":{...},"remarks":name}. Секция openflux — OpenFluxConfig.
type openfluxTunnelWrapper struct {
	OpenFlux json.RawMessage `json:"openflux"`
	Remarks  string          `json:"remarks"`
}

// startOpenFluxTunnel поднимает openflux-адаптер (локальный SOCKS5) и
// ВОЗВРАЩАЕТ успех сразу после listener'а: Xray с TUN-инбаундом стартует
// ОТЛОЖЕННО, из фоновой гороутины, ПОСЛЕ перехода сессии в connected —
// scrypt-пик хендшейка (32 МиБ транзитно) не должен складываться с памятью
// уже поднятого Xray (jetsam в Network Extension). TUN-fd из setTunFd живёт,
// пока живо расширение, отложенный старт его подхватывает. Состояния — в
// /openflux/status: connecting до фактического старта Xray. Окончательная
// ошибка фонового старта (или старта Xray) гасит весь туннель через
// stopXray (живой VPN с мёртвым outbound не оставляем).
// wrapperJSON — обёртка {"openflux":{"url":"openflux://v1/..."},"remarks":name}.
// Возвращает "ok" при успехе; при ошибке — nil и текст в errOut
// (освобождается через freeString).
//
//export startOpenFluxTunnel
func startOpenFluxTunnel(wrapperJSON *C.char, errOut **C.char) (ret *C.char) {
	ret = nil
	applyCoreMemLimits()    // рабочий лимит (GC 50%) — до build/хендшейка
	openfluxTightMemLimit() // connect-фаза: ужатый (см. coreConnectMemLimit)
	defer func() {
		if r := recover(); r != nil {
			logPanic("startOpenFluxTunnel", r)
			stopXray() // паника обходит штатный cleanup — гасим полу-поднятое
			openfluxRestoreMemLimit()
			*errOut = C.CString(panicErr(r))
			ret = nil
		}
	}()
	var w openfluxTunnelWrapper
	if err := json.Unmarshal([]byte(C.GoString(wrapperJSON)), &w); err != nil {
		*errOut = C.CString(shortError("startOpenFluxTunnel: " + err.Error()))
		return nil
	}
	if len(w.OpenFlux) == 0 || string(w.OpenFlux) == "null" {
		*errOut = C.CString("startOpenFluxTunnel: missing openflux section")
		return nil
	}

	// onFail = stopXray: фоновая ошибка старта гасит всё (Xray ещё не
	// поднят — stopXray чистит адаптер); onConnected — отложенный старт Xray
	_, err := openfluxStartEx(string(w.OpenFlux), stopXray, openfluxStartXrayWhenConnected)
	if err != nil {
		openfluxRestoreMemLimit()
		*errOut = C.CString(shortError("startOpenFluxTunnel: " + err.Error()))
		return nil
	}
	*errOut = nil
	return C.CString("ok")
}

// openfluxAdapterState — текущее состояние адаптера (для
// startOpenFluxTunnel и тестов).
func openfluxAdapterState() string {
	openfluxMu.Lock()
	a := openfluxA
	openfluxMu.Unlock()
	if a == nil {
		return ofStateStopped
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.state
}

//export startOpenFlux
func startOpenFlux(configJSON *C.char, errOut **C.char) (ret *C.char) {
	ret = nil
	defer func() {
		if r := recover(); r != nil {
			logPanic("startOpenFlux", r)
			*errOut = C.CString(panicErr(r))
			ret = nil
		}
	}()
	addr, err := openfluxStart(C.GoString(configJSON))
	if err != nil {
		*errOut = C.CString("startOpenFlux: " + err.Error())
		return nil
	}
	return C.CString(addr)
}

//export stopOpenFlux
func stopOpenFlux() {
	defer recoverVoidLog("stopOpenFlux")
	openfluxStop()
}
