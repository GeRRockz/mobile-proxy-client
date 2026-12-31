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
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"runtime/debug"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/p1neappleXpress/OpenFlux/share"
	"github.com/p1neappleXpress/OpenFlux/transport"
	"github.com/p1neappleXpress/OpenFlux/transport/manager"
	"github.com/p1neappleXpress/OpenFlux/transport/registry"
	"github.com/p1neappleXpress/OpenFlux/tunnel"
	"github.com/p1neappleXpress/OpenFlux/utils"
)

// OpenFluxConfig — секция "openflux" обёртки: {"url":"openflux://v1/..."}.
// Саму ссылку разбирает ТОЛЬКО share.Decode (base64/deflate — их код).
type OpenFluxConfig struct {
	URL       string `json:"url"`
	ProfileID string `json:"profileID,omitempty"`
	// Cookies — сидирование cookie-store при старте (Swift подкладывает
	// сохранённые cookies носителей, чтобы капчу можно было пройти ДО
	// подъёма расширения): {"vyandex":"name1=v1; name2=v2"} — формат
	// Cookie-header, тот же ключ store'а, что у /openflux/cookies.
	Cookies map[string]string `json:"cookies,omitempty"`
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
	ofStateParked     = "parked"     // все носители запаркованы, есть оживляемые (captcha/login)
	ofStateFailed     = "failed"     // фоновый старт упал окончательно
	ofStateStopped    = "stopped"
)

// Состояния носителя.
const (
	ofCarrierUp         = "up"
	ofCarrierConnecting = "connecting"
	ofCarrierFailed     = "failed"
	ofCarrierParked     = "parked"  // captcha/login/parse: ретраи прекращены до nextRetryAt
	ofCarrierReserve    = "reserve" // экономный режим: носитель в резерве (активен другой)
)

// Политика рестартов носителей (см. openfluxCarrierWrap):
// captcha/login/parse → парковка; сетевые → экспоненциальный backoff;
// залипшая попытка → таймаут + как сетевая.
const (
	openfluxBackoffStart = 5 * time.Second  // первый сетевой backoff
	openfluxBackoffMax   = 5 * time.Minute  // потолок
	openfluxParkInterval = 15 * time.Minute // повторная попытка после парковки
)

// openfluxAttemptTimeout — потолок одной попытки Start («залипший
// connecting»: avito мог висеть в enterRooms бесконечно). Var — для тестов.
var openfluxAttemptTimeout = 60 * time.Second

// openfluxNotConnectedTimeout — потолок «Start вернул nil, но носитель так
// и не подключился»: striped-транспорты (avito/cups) возвращают успех при
// ОДНОЙ стартовавшей lane, а supervise выходит при успешном Start —
// ретраев больше нет вообще. По истечении — перезапуск носителя через их
// runtime-API (RemoveTransport+AddTransportPostStart), после
// openfluxMaxSwapFails циклов — парковка до ручного retry. Var — для
// тестов.
var openfluxNotConnectedTimeout = 2 * time.Minute

// openfluxMaxSwapFails — число АВТОМАТИЧЕСКИХ перезапусков «стартованного,
// но не подключившегося» носителя: каждый = новый link = новый scrypt
// 32 МиБ (на устройстве циклы рестартов рвали бюджет памяти). 1 = одна
// автопопытка, дальше парковка до ручного retry.
const openfluxMaxSwapFails = 1

// openfluxMaxFailStreak — парковка по счётчику ПОДРЯД неудачных попыток
// (сетевые/forbidden — ретраи с backoff-потолком 5 мин иначе бесконечны).
// Успех или ручной retry сбрасывают; смена сети пересоздаёт адаптер —
// счётчик обнуляется сам.
const openfluxMaxFailStreak = 10

// openfluxFailoverTimeout — сколько активный носитель экономного режима
// может быть не-live, прежде чем будится следующий по приоритету. Var —
// для тестов.
var openfluxFailoverTimeout = 30 * time.Second

// openfluxHandshakeFallbackTimeout — ленивый старт: единственный носитель
// в сессии с самого build (один scrypt вместо N); если за это время
// сессия не connected — bring-up добавляет следующий по приоритету
// (AddTransportPostStart работает, пока их Session.Start ждёт хендшейк:
// started выставляется ДО waitReady, а их таймаут 20с > нашего). Var —
// для тестов.
var openfluxHandshakeFallbackTimeout = 12 * time.Second

// openfluxActivateTimeout — бюджет ручной активации носителя (POST
// /openflux/activate). Var — для тестов.
var openfluxActivateTimeout = 30 * time.Second

// openfluxManualGrace — grace-период ручного пробуждения носителя
// (⟳ retry из резерва / POST /openflux/activate): экономный цикл НЕ
// резервирует его, пока он поднимается (комнаты/документ грузятся
// 10-40 с, раньше эконом-тик возвращал его в резерв). Последний ручной
// выбор побеждает (единственный слот: switch или warm). Var — для тестов.
var openfluxManualGrace = 90 * time.Second

// openfluxNextBackoff — расписание сетевого backoff: 0 → 5s → 10 → 20 →
// 40 → 80 → 160 → 300s → 300s.
func openfluxNextBackoff(prev time.Duration) time.Duration {
	if prev < openfluxBackoffStart {
		return openfluxBackoffStart
	}
	next := prev * 2
	if next > openfluxBackoffMax {
		return openfluxBackoffMax
	}
	return next
}

var (
	// errOpenFluxParked — гейт парковки: ретраи supervise становятся
	// дешёвыми no-op (реальные попытки — только после parkUntil).
	errOpenFluxParked   = errors.New("carrier parked: captcha/login/parse; retry scheduled")
	errOpenFluxBackoff  = errors.New("carrier in backoff; retry scheduled")
	errOpenFluxInFlight = errors.New("carrier start attempt already in flight")
	// errOpenFluxReserved — гейт резерва экономного режима.
	errOpenFluxReserved = errors.New("carrier in reserve: economy mode (another carrier is active)")
	// errOpenFluxAttemptTimeout — залипшая попытка Start.
	errOpenFluxAttemptTimeout = errors.New("carrier: attempt timed out (stuck connecting)")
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
	case strings.Contains(t, "unreachable"), strings.Contains(t, "refused"), strings.Contains(t, "timeout"), strings.Contains(t, "timed out"), strings.Contains(t, "no route"):
		return "network", ofDocUnavailable
	default:
		return "error", ofDocUnknown
	}
}

// ---- обёртка носителя: гейт рестартов, перехват ошибок, пересоздание ----

// openfluxBuildHooks — колбэки построения (nil у изолированных инстансов
// пинга/тестов: без записи в глобальное состояние).
type openfluxBuildHooks struct {
	onCarrierStart func(name string, err error)
	onCaptcha      func(name, url, reason string) // локальная капча
	onRemoteAuth   func(name, url, reason string) // AuthRequired от exit-ноды
	// cookieStore/cookieKey: персистентные cookies носителей — jar
	// применяется ДО старта (UseCookieStore), чтобы рестарт туннеля
	// подхватил сохранённые cookies яндекса без нового визита в WKWebView.
	cookieStore *transport.CookieStore
	cookieKey   func(typ, url string) string
}

// openfluxCarrierWrap оборачивает raw-транспорт и является ГЕЙТОМ
// рестартов: Session.superviseLink ретраит упавшие носители своим
// расписанием (1с → 30с) — на устройстве это цикл captcha-ретраев каждые
// 5-10 с. Политика обёртки:
//   - captcha/login/parse (action_url missing) → ПАРКОВКА: попытки
//     прекращаются до parkUntil (15 мин) — повтор только по сроку;
//   - сетевые ошибки → экспоненциальный backoff 5с →…→ 5 мин (см.
//     openfluxNextBackoff), сброс при успехе;
//   - попытка дольше openfluxAttemptTimeout («залипший connecting»,
//     avito-кейс) → носитель паркуется, следующая попытка =
//     ПЕРЕСОЗДАНИЕ raw-транспорта (свайп внутри обёртки): старый raw
//     завис в Start навсегда, его Stop финален. Конвейер сессии
//     (encrypted/batched, keyStore) над обёрткой не трогаем — scrypt
//     НЕ повторяется (RemoveTransport+re-add через их API создал бы
//     новый keyStore, свайп — нет).
//
// Гейт-блоки возвращают дешёвые ошибки — supervise тикает, но реальных
// попыток (и аллокаций) нет: в установившемся режиме пересозданий нет.
// attemptInFlight + attemptSeq сериализуют попытки: пока Start не
// завершился, новая не начинается; запоздалый результат зависшей попытки
// игнорируется (свайп отбрасывает её raw).
// SetErrorNotifier пробрасывается менеджеру (он подписывается на обёртку)
// и переустанавливается на пересозданный raw, сами репорты идут через
// Manager.NotifyCaptcha → captchaNotifier.
type openfluxCarrierWrap struct {
	transport.Transport
	name     string
	typ      string
	url      string
	params   map[string]any
	priority int
	secret   string // для redaction parkReason
	hooks    *openfluxBuildHooks

	mu              sync.Mutex
	notifier        func(err error, transportName, url, html, reason string)
	recvFn          func([]byte) // receive-колбэк конвейера сессии (живёт на обёртке, не на raw)
	parked          bool
	parkReason      string
	parkUntil       time.Time
	needsSwap       bool // после таймаута: следующая попытка = пересоздание raw
	nextAt          time.Time
	backoff         time.Duration
	attempts        uint64
	attemptInFlight bool
	attemptSeq      uint64 // поколение попытки: запоздалые defer'ы не действуют

	lastStartOK time.Time // последний успешный Start (не-connected-таймаут от него)
	swapFails   uint      // циклы перезапуска «стартован, но не подключился»
	failStreak  uint      // подряд неудачные попытки (парковка с N-й)
	hungStarts  int       // зависшие (позднее таймаута) Start-гороутины

	reserved  bool   // экономный режим: в резерве (линк снят, Start гейтится)
	reserveOf string // имя активного носителя (причина резерва)
}

// raw — текущий внутренний транспорт (свайп меняет поле).
func (w *openfluxCarrierWrap) raw() transport.Transport {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.Transport
}

func (w *openfluxCarrierWrap) Start() error {
	w.mu.Lock()
	now := time.Now()
	switch {
	case w.parked && now.Before(w.parkUntil):
		w.mu.Unlock()
		return errOpenFluxParked
	case w.parked:
		// срок парковки истёк — снимаем, попытка разрешена
		w.parked = false
		w.parkReason = ""
	case w.reserved:
		// экономный режим: линк снят, стартовать не нужно
		w.mu.Unlock()
		return errOpenFluxReserved
	case w.attemptInFlight && !w.needsSwap:
		// попытка ещё не завершилась (медленная, но < таймаута) — не
		// дублируем Start на том же raw
		w.mu.Unlock()
		return errOpenFluxInFlight
	case now.Before(w.nextAt):
		w.mu.Unlock()
		return errOpenFluxBackoff
	}
	// needsSwap: зависшая попытка отбрасывается вместе со своим raw
	w.attempts++
	recreate := w.needsSwap
	w.needsSwap = false
	w.attemptInFlight = true
	w.mu.Unlock()

	var err error
	if recreate {
		if rerr := w.recreate(); rerr != nil {
			err = rerr
		}
	}
	if err == nil {
		err = w.attemptStart()
	}

	w.mu.Lock()
	if err == nil {
		w.backoff = 0
		w.nextAt = time.Time{}
		w.lastStartOK = now
		w.swapFails = 0
		w.failStreak = 0
	} else if errors.Is(err, errOpenFluxAttemptTimeout) {
		w.parked = true
		w.parkReason = "attempt timed out (stuck connecting); transport will be recreated on next retry"
		w.parkUntil = now.Add(openfluxNextBackoff(w.backoff))
		w.backoff = openfluxNextBackoff(w.backoff)
		w.needsSwap = true
	} else if errType, _ := openfluxClassifyError(err.Error()); errType == "captcha" || errType == "login" || errType == "parse" {
		w.parked = true
		w.parkReason = openfluxSanitize(err.Error(), w.secret)
		w.parkUntil = now.Add(openfluxParkInterval)
	} else {
		w.backoff = openfluxNextBackoff(w.backoff)
		w.nextAt = now.Add(w.backoff)
		// парковка по счётчику подряд неудач: ретраи с backoff-потолком
		// не должны долбить вечно (cups 403 на мобильной сети и т.п.)
		w.failStreak++
		if w.failStreak >= openfluxMaxFailStreak {
			w.parked = true
			w.parkReason = fmt.Sprintf(
				"%d неудачных попыток подряд; повторите вручную или после смены сети", openfluxMaxFailStreak)
			w.parkUntil = now.Add(openfluxParkInterval)
		}
	}
	w.mu.Unlock()

	if w.hooks != nil && w.hooks.onCarrierStart != nil {
		w.hooks.onCarrierStart(w.name, err)
	}
	return err
}

// openfluxMaxHungStarts — лимит зависших поколений Start-гороутин на
// носитель: их API не даёт отмены — по таймауту attemptStart
// возвращается, а гороутина с зависшим Start живёт вечно (между
// рестартами адаптера копятся). Сверх лимита носитель паркуется до
// ручного retry событием «зависшие попытки старта».
const openfluxMaxHungStarts = 3

// attemptStart — реальная попытка с таймаутом «залипшего connecting»:
// по таймауту возвращаемся НЕ ДОЖИДАЯСЬ завершения Start (иначе зависли
// бы навсегда вместе с Session.Stop на wg.Wait); запоздалый результат
// игнорируется — buffered-канал получает его без блока, а seq-гвард не
// даёт запоздалому завершению тронуть состояние новой попытки. Позднее
// завершение считается ЗАВИСШИМ поколением: копятся в hungStarts, сверх
// openfluxMaxHungStarts — парковка носителя.
func (w *openfluxCarrierWrap) attemptStart() error {
	w.mu.Lock()
	tr := w.Transport
	w.attemptSeq++
	seq := w.attemptSeq
	w.mu.Unlock()

	late := false // Start не завершился к таймауту (защита w.mu)
	errCh := make(chan error, 1)
	go func() {
		err := tr.Start()
		parkNow := false
		hungCount := 0
		w.mu.Lock()
		if w.attemptSeq == seq {
			w.attemptInFlight = false
			if late {
				w.hungStarts++
			} else {
				w.hungStarts = 0
			}
			hungCount = w.hungStarts
			if w.hungStarts >= openfluxMaxHungStarts && !w.parked {
				parkNow = true
				w.parked = true
				w.parkReason = fmt.Sprintf("зависшие попытки старта: %d подряд; повторите вручную", w.hungStarts)
				w.parkUntil = time.Now().Add(openfluxParkInterval)
			}
		}
		w.mu.Unlock()
		if parkNow && w.hooks != nil && w.hooks.onCarrierStart != nil {
			// событие в лог через канал перехвата Start; статус носителя
			// скорректирует ближайший тик watchLoop (parked + причина)
			w.hooks.onCarrierStart(w.name, fmt.Errorf(
				"зависшие попытки старта: %d подряд — носитель запаркован до ручного retry", hungCount))
		}
		errCh <- err
	}()
	timer := time.NewTimer(openfluxAttemptTimeout)
	defer timer.Stop()
	select {
	case err := <-errCh:
		return err
	case <-timer.C:
		// результат мог прийти одновременно с таймаутом (select между
		// готовыми каналами выбирает случайно) — дренаж до метки late
		select {
		case err := <-errCh:
			return err
		default:
		}
		w.mu.Lock()
		late = true
		w.mu.Unlock()
		return errOpenFluxAttemptTimeout
	}
}

// recreate — пересоздание raw после таймаута: старый останавливаем
// асинхронно (его Stop может не разблокировать зависший Start — не ждём),
// новый строим тем же registry.New и свайпим; подписка ErrorNotifier и
// cookie-provider идут через обёртку, менеджеру ничего менять не надо.
// scrypt не повторяется: keyStore конвейера сессии живёт над обёрткой.
func (w *openfluxCarrierWrap) recreate() error {
	w.mu.Lock()
	old := w.Transport
	notifier := w.notifier
	w.attemptInFlight = false // зависшая попытка отброшена вместе с raw
	w.mu.Unlock()

	if old != nil {
		go func() { _ = old.Stop() }() // best-effort, не блокируем
	}
	raw, err := openfluxRegistryNewFn(w.typ, w.url, w.params, registry.Options{
		Base:         transport.DefaultConfig(),
		LowMemory:    true,
		StrictDirect: true,
	})
	if err != nil {
		return err
	}
	w.mu.Lock()
	w.Transport = raw
	recvFn := w.recvFn
	if recvFn != nil {
		raw.Receive(recvFn) // свежий raw без подписки терял бы всё принятое
	}
	w.mu.Unlock()
	if notifier != nil {
		if en, ok := raw.(transport.ErrorNotifier); ok {
			en.SetErrorNotifier(notifier)
		}
	}
	return nil
}

// markNotConnected — попытка удалась, но носитель не подключился за
// openfluxNotConnectedTimeout: попытка считается неудачной — выставляем
// needsSwap (следующий Start пересоздаст raw) и backoff. Вызывает
// watchLoop. Возвращает false, если лимит циклов исчерпан — тогда носитель
// паркуется до ручного retry.
func (w *openfluxCarrierWrap) markNotConnected() bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.parked {
		return false
	}
	w.swapFails++
	w.needsSwap = true
	w.backoff = openfluxNextBackoff(w.backoff)
	w.nextAt = time.Now().Add(w.backoff)
	if w.swapFails > openfluxMaxSwapFails {
		w.parked = true
		w.parkReason = "carrier stuck connecting after transport restarts; manual retry needed"
		w.parkUntil = time.Now().Add(openfluxParkInterval)
		return false
	}
	return true
}

// reserve — экономный режим: носитель уходит в резерв (линк снимает
// вызывающий через RemoveTransport; Start гейтится до unreserve).
func (w *openfluxCarrierWrap) reserve(active string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.reserved = true
	w.reserveOf = active
}

// unreserve — вывод из резерва: снимает флаг и backoff-гейт (намеренный
// немедленный старт — иначе AddTransportPostStart получит дешёвую ошибку
// «carrier in backoff»). Raw после Stop одноразов (direct закрывает
// done-канал once; у документных — cancel-контексты), поэтому будим со
// СВЕЖИМ raw: needsSwap → recreate при следующем Start (как их
// TransportManager: ре-добав всегда с новым транспортом). Возвращает,
// был ли носитель в резерве.
func (w *openfluxCarrierWrap) unreserve() bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	was := w.reserved
	w.reserved = false
	w.reserveOf = ""
	w.nextAt = time.Time{}
	w.backoff = 0
	if was {
		w.needsSwap = true
	}
	return was
}

// reserveState — (в резерве, имя активного).
func (w *openfluxCarrierWrap) reserveState() (bool, string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.reserved, w.reserveOf
}

// stuckConnecting — «Start вернул nil, но IsConnected всё ещё false» дольше
// openfluxNotConnectedTimeout (не parked, без запланированного свайпа).
func (w *openfluxCarrierWrap) stuckConnecting() bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return !w.parked && !w.reserved && !w.needsSwap && !w.lastStartOK.IsZero() &&
		time.Since(w.lastStartOK) > openfluxNotConnectedTimeout
}

// unpark — снятие парковки (cookies-submit / ручной retry): гейт
// открывается, счётчики сбрасываются — supervise-цикл делает новую
// попытку по своему расписанию (≤30 с). needsSwap и attemptInFlight НЕ
// трогаем: мёртвый raw пересоздаётся своим путём, зависшая попытка — тоже.
func (w *openfluxCarrierWrap) unpark() {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.parked = false
	w.parkReason = ""
	w.parkUntil = time.Time{}
	w.nextAt = time.Time{}
	w.backoff = 0
	w.attempts = 0
	w.failStreak = 0
}

// parkState — снапшот гейта для статуса: парковка/причина, ближайшая
// реальная попытка, счётчик попыток.
func (w *openfluxCarrierWrap) parkState() (parked bool, reason string, retryAt time.Time, attempts uint64) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.parked {
		return true, w.parkReason, w.parkUntil, w.attempts
	}
	return false, "", w.nextAt, w.attempts
}

func (w *openfluxCarrierWrap) SetErrorNotifier(fn func(err error, transportName, url, html, reason string)) {
	w.mu.Lock()
	w.notifier = fn
	raw := w.Transport
	w.mu.Unlock()
	if en, ok := raw.(transport.ErrorNotifier); ok {
		en.SetErrorNotifier(fn)
	}
}

// Receive хранит колбэк конвейера сессии на обёртке и подписывает текущий
// raw. v0.18.0 вешает receive-цепочку ДО старта носителя — в момент, когда
// линк ещё не в сессии и колбэк ложится на raw, который needsSwap-свайп в
// Start() затем остановит и заменит: свежий raw остаётся без колбэка и
// молча теряет всё принятое (39 ответов exit'а до хендшейка в
// TestOpenFluxLazyFallback). Хранение на обёртке переживает свайп:
// recreate() переподписывает нового raw'а сам. Обновление recvFn и подписка
// — под одним w.mu с его свайпом: параллельная подписка не может
// перезаписаться устаревшим снимком recreate.
func (w *openfluxCarrierWrap) Receive(fn func([]byte)) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.recvFn = fn
	w.Transport.Receive(fn)
}

// FetchCookies/ApplyCookies — cookie-provider на текущем raw (свайп
// меняет транспорт, провайдер всегда актуален; менеджер подписан на
// обёртку).
func (w *openfluxCarrierWrap) FetchCookies() (map[string]string, error) {
	if p, ok := w.raw().(manager.CookieProvider); ok {
		return p.FetchCookies()
	}
	return nil, nil
}

func (w *openfluxCarrierWrap) ApplyCookies(jar map[string]string) error {
	if p, ok := w.raw().(manager.CookieProvider); ok {
		return p.ApplyCookies(jar)
	}
	return nil
}

// ---- проекция optional-интерфейсов v0.17.1 ----
// Сессия/демуксер выясняют возможности носителя type-assertion'ами на
// raw — то есть на нашей обёртке: без проекции обёртка их скрывала
// (direct терял preferred-приоритет и большой MTU). Все дефолты —
// нулевые «нет подсказки», поэтому постоянные методы на обёртке
// корректны; SendWithHeadroom повторяет логику demuxSide.SendWithHeadroom.

// Preferred — PreferredCarrier: носитель идёт к пиру напрямую (direct).
func (w *openfluxCarrierWrap) Preferred() bool {
	if p, ok := w.raw().(transport.PreferredCarrier); ok {
		return p.Preferred()
	}
	return false
}

// PreferredBatchBytes — BatchSizeHinter: предпочтительный размер батча.
func (w *openfluxCarrierWrap) PreferredBatchBytes() int {
	if h, ok := w.raw().(transport.BatchSizeHinter); ok {
		return h.PreferredBatchBytes()
	}
	return 0
}

// CarrierMTU — CarrierMTUer: размер IP-пакета носителя (0 = не заявлен).
func (w *openfluxCarrierWrap) CarrierMTU() int {
	if c, ok := w.raw().(transport.CarrierMTUer); ok {
		return c.CarrierMTU()
	}
	return 0
}

// CheapBytes — CheapBytesCarrier: байты дёшевы (TCP-поток).
func (w *openfluxCarrierWrap) CheapBytes() bool {
	if c, ok := w.raw().(transport.CheapBytesCarrier); ok {
		return c.CheapBytes()
	}
	return false
}

// SendWithHeadroom — HeadroomSender: носитель, сам framing'ующий записи
// (direct: префикс длины в 2 запасных байта), получает буфер с headroom и
// владеет им; без поддержки у raw срезаем headroom и шлём запись как
// обычно — в точности поведение demuxSide.SendWithHeadroom.
func (w *openfluxCarrierWrap) SendWithHeadroom(buf []byte) error {
	if h, ok := w.raw().(transport.HeadroomSender); ok {
		return h.SendWithHeadroom(buf)
	}
	return w.raw().Send(buf[transport.RecordHeadroom:])
}

// openfluxInstance — поднятый туннель OpenFlux: согласованная Session
// (транспорты из ссылки, обёрнутые в openfluxCarrierWrap), Manager
// (cookie-обмен/captcha-репорты) и TCPTunnel (gVisor-стек) поверх сессии.
// Диалы идут через gVisor, домены резолвит сам туннель системным резолвером.
type openfluxInstance struct {
	sess       *transport.Session
	mgr        *manager.Manager
	demux      *transport.PortDemux // remote-auth: split входящих пакетов main|side
	authProxy  *openfluxAuthProxy   // remote-auth: ленивый HTTP-прокси (loopback)
	tun        *tunnel.TCPTunnel
	carriers   []*openfluxCarrierWrap // raw-обёртки для IsConnected/Stats
	secret     string
	kdfContext string // для перезапуска носителей (AddTransportPostStart)
}

// findCarrier — обёртка носителя по имени.
func (o *openfluxInstance) findCarrier(name string) *openfluxCarrierWrap {
	for _, w := range o.carriers {
		if w.name == name {
			return w
		}
	}
	return nil
}

// close гасит инстанс: gVisor-стек, затем carriers сессии. SOCKS5-фронтенд
// (если поднят) гасится ДО этого вызовом socks5Server.stop(). Идемпотентен.
func (o *openfluxInstance) close() {
	if o.authProxy != nil {
		o.authProxy.close()
	}
	if o.tun != nil {
		o.tun.Close()
	}
	if o.sess != nil {
		_ = o.sess.Stop()
	}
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
// capability IPv4/TCP/UDP + ICMP-ошибки, контекст шифрования — по их
// правилу transport.KDFContexts (v0.18.0: primary = явный Context из
// ссылки; при пустом — URL лучшего носителя, именующего канал, или
// плейсхолдер). НЕ запускает Session.Start. Ошибка любого этапа гасит
// частично поднятое.
// openfluxBuild собирает инстанс из share-конфига. firstCarrier — имя
// носителя, который единственный получает линк с build'а (ручной выбор:
// сессия устанавливается ТОЛЬКО на нём; "" — лучший по приоритету).
func openfluxBuild(c share.Config, hooks *openfluxBuildHooks, firstCarrier string) (*openfluxInstance, error) {
	specs := openfluxSpecsOf(c)
	if len(specs) == 0 {
		return nil, errors.New("link has no transports")
	}
	// единственный носитель с линком с build'а: ручной выбор (если задан
	// и существует) — иначе лучший по приоритету
	firstSpec := -1
	if firstCarrier != "" {
		for i, spec := range specs {
			if spec.Name == firstCarrier {
				firstSpec = i
				break
			}
		}
	}
	if firstSpec < 0 {
		for i, spec := range specs {
			if firstSpec < 0 || spec.Priority > specs[firstSpec].Priority {
				firstSpec = i
			}
		}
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
	// v0.18.0: primary = явный Context из ссылки (он же --url ноды, share
	// несёт его как Context; при пустом — URL лучшего носителя или
	// плейсхолдер); при пустом pending их код не деградирует:
	// keys[0]=primary, sendKeys/open/failed корректны, deriveMore — no-op.

	mgr := manager.New(sess, nil, c.Secret, kdfContext)
	sess.SetControlHandler(mgr.DispatchControl)
	// v0.18.0: PromptNotifier → CaptchaNotifier (переименование, сигнатура та же)
	mgr.SetCaptchaNotifier(func(name, url, html, reason string) {
		if hooks != nil && hooks.onCaptcha != nil {
			hooks.onCaptcha(name, url, reason)
		}
	})
	// AuthRequired от ноды: проверку надо проходить С АДРЕСА НОДЫ, cookies
	// нужны exit'у — отдельно от локальных событий (scope "exit")
	mgr.SetRemoteAuthNotifier(func(name, url, html, reason string) {
		if hooks != nil && hooks.onRemoteAuth != nil {
			hooks.onRemoteAuth(name, url, reason)
		}
	})

	inst := &openfluxInstance{sess: sess, mgr: mgr, secret: c.Secret, kdfContext: kdfContext}
	// remote-auth: PortDemux над менеджером (как их main.go: trans =
	// demux) — входящие IPv4 делятся по dst-порту: [12000..12999] →
	// side-стек remote-auth, остальное → главный туннель. С control-каналом
	// не конфликтует: demux занимает только Receive (данные), а
	// SetControlHandler/DispatchControl живут уровнем сессии.
	inst.demux = transport.NewPortDemux(mgr, openfluxAuthProxyPortLo, openfluxAuthProxyPortHi)
	inst.authProxy = &openfluxAuthProxy{demux: inst.demux}
	// ЛЕНИВЫЙ СТАРТ: AddTransport = новый линк = scrypt ~32 МиБ; при
	// рестарте по смене сети пять дериваций поверх базовых ~40 МиБ heapSys
	// убивали процесс. В сессию с build'а идёт ТОЛЬКО лучший по приоритету
	// носитель, остальные — «резерв без линка» (reserved, scrypt не
	// потрачен, статус reserve). Bring-up/failover/retry/activate
	// добавляют лениво — один scrypt на активацию.
	for _, spec := range specs {
		raw, err := openfluxRegistryNewFn(spec.Type, spec.URL, spec.Params, registry.Options{
			Base:         transport.DefaultConfig(),
			LowMemory:    true,
			StrictDirect: true,
		})
		if err != nil {
			_ = sess.Stop()
			return nil, fmt.Errorf("transport %s: %w", spec.Name, err)
		}
		wrap := &openfluxCarrierWrap{
			Transport: raw, name: spec.Name, typ: spec.Type, url: spec.URL,
			params: spec.Params, priority: spec.Priority, secret: c.Secret, hooks: hooks,
		}
		// cookie-provider — сама обёртка (делегирует текущему raw: свайп
		// при пересоздании меняет транспорт, провайдер остаётся актуален)
		if err := mgr.Add(spec.Name, spec.Type, wrap, spec.Priority, wrap); err != nil {
			_ = sess.Stop()
			return nil, fmt.Errorf("manager add %s: %w", spec.Name, err)
		}
		if spec.Type != "direct" && spec.Type != "oneme" {
			mgr.SetURL(spec.Name, spec.URL)
		}
		// персистентные cookies: jar применяется ко ВСЕМ носителям — для
		// ещё не добавленных он ляжет в raw и подхватится при ленивой
		// активации (ошибка UseCookieStore не блокирует старт)
		if hooks != nil && hooks.cookieStore != nil && hooks.cookieKey != nil {
			if key := hooks.cookieKey(spec.Type, spec.URL); key != "" {
				_ = mgr.UseCookieStore(hooks.cookieStore, spec.Name, key)
			}
		}
		inst.carriers = append(inst.carriers, wrap)
		// транзит scrypt-деривации (32 МиБ) — вернуть ОС ДО следующей
		// деривации: пики не пересекаются (restарт по смене сети умирал
		// именно на этом)
		openfluxMemCleanup()
	}
	for i, spec := range specs {
		if i == firstSpec {
			if err := sess.AddTransport(spec.Name, inst.carriers[i], c.Secret, kdfContext, spec.Priority); err != nil {
				_ = sess.Stop()
				return nil, fmt.Errorf("add transport %s: %w", spec.Name, err)
			}
		} else {
			// резерв без линка: гейт Start, статус reserve
			inst.carriers[i].mu.Lock()
			inst.carriers[i].reserved = true
			inst.carriers[i].mu.Unlock()
		}
	}

	openfluxTuneBuffers()
	// главный туннель — НАД demux (их main.go: trans = demux): его Receive
	// ставит main-ветку, Send идёт через менеджер в сессию как раньше
	inst.tun = tunnel.NewTCPTunnelMode(inst.demux, false, tunnel.ExitModeL4)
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

// openfluxMemCleanupFn — освобождение транзитной памяти ОС (GC +
// FreeOSMemory): scrypt-деривация каждого носителя берёт ~32 МиБ
// транзитом; без возврата ОС пики дериваций и мусор старого поколения
// складываются — на устройстве это jetsam. Вызывается перед build (после
// teardown старого поколения) и между AddTransport. Var-шов для тестов.
var openfluxMemCleanupFn = func() {
	runtime.GC()
	debug.FreeOSMemory()
}

func openfluxMemCleanup() { openfluxMemCleanupFn() }

// openfluxLogMem — запись памяти (MiB) в events-лог.
func (a *openfluxAdapter) logMem(phase string) {
	var ms runtime.MemStats
	runtime.ReadMemStats(&ms)
	a.logf("memory", "", "%s: heapAlloc=%d MiB heapSys=%d MiB",
		phase, ms.HeapAlloc/1024/1024, ms.HeapSys/1024/1024)
}

// openfluxTightMemLimit/openfluxRestoreMemLimit — лимит памяти
// connect-фазы (scrypt-деривации KDF, 32 МиБ транзитом каждая) и возврат
// к рабочему (см. константы coreConnectMemLimit/coreMemLimit в main.go).
// Ужимает только startOpenFluxTunnel; восстановление — при первом
// connected (до старта Xray), при fail фонового старта и в openfluxStop.
func openfluxTightMemLimit()   { setCoreMemLimit(coreConnectMemLimit) }
func openfluxRestoreMemLimit() { setCoreMemLimit(coreMemLimit) }

// openfluxAdapterIs — глобальная точка всё ещё этот адаптер (поколение).
func openfluxAdapterIs(a *openfluxAdapter) bool {
	openfluxMu.Lock()
	defer openfluxMu.Unlock()
	return openfluxA == a
}

// failNow — внешняя (не Session) ошибка после старта: failed + локальный
// cleanup адаптера.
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

// openfluxXrayStopInstanceFn — шов остановки ИНСТАНСА Xray для тестов
// (stopXrayInstanceOnly в бою): рестарт-пути openflux гасят Xray перед
// стартом нового поколения адаптера (SOCKS-порт меняется).
var openfluxXrayStopInstanceFn = stopXrayInstanceOnly

// Синхронизирует отложенный запуск Xray с остановкой туннеля и рестартом адаптера.
var openfluxCoreMu sync.Mutex

// openfluxStartXrayWhenConnected — отложенный старт Xray (onConnected
// адаптера): вызывается ИЗ watchLoop после первого connected, но поколение
// и состояние могли смениться в окне между — перепроверяем. TUN-fd
// (setTunFd) живёт, пока живо расширение: отложенный старт валиден.
func openfluxStartXrayWhenConnected(a *openfluxAdapter, socksAddr string) {
	openfluxStartXrayWithRouting(a, socksAddr, nil)
}

func openfluxStartXrayWithRouting(a *openfluxAdapter, socksAddr string, routing json.RawMessage) {
	openfluxCoreMu.Lock()
	defer openfluxCoreMu.Unlock()
	// поколение/состояние могли смениться между connected и вызовом
	if !openfluxAdapterIs(a) || openfluxAdapterState() != ofStateConnected {
		return
	}
	host, portStr, err := net.SplitHostPort(socksAddr)
	if err != nil {
		a.failNow("socks addr: " + err.Error())
		return
	}
	port, err := strconv.Atoi(portStr)
	if err != nil {
		a.failNow("socks port: " + err.Error())
		return
	}
	prepared, err := wrapperXrayConfig(host, port, true, routing)
	if err != nil {
		a.failNow("xray config: " + err.Error())
		return
	}
	if err := openfluxXrayStartFn(prepared); err != nil {
		a.failNow("xray: " + err.Error())
		return
	}
	// гонка: стоп/фейл в окне между проверкой и стартом — не оставляем
	// Xray с мёртвым outbound
	if !openfluxAdapterIs(a) || openfluxAdapterState() == ofStateFailed {
		stopXrayInstanceOnly()
	}
}

// openfluxUp — build + синхронный Session.Start (ждёт хендшейк до 20 с):
// путь пинга и изолированных тестов, где нужен ГОТОВЫЙ туннель.
func openfluxUp(c share.Config) (*openfluxInstance, error) {
	inst, err := openfluxBuild(c, nil, "")
	if err != nil {
		return nil, err
	}
	if err := inst.sess.Start(); err != nil {
		inst.close()
		return nil, fmt.Errorf("session start: %w", err)
	}
	return inst, nil
}

// ---- cookies: приём, персистентность, retry ----

// openfluxCookieStorePathOverride — путь cookie-store для тестов.
var openfluxCookieStorePathOverride string

// openfluxCookieStoreFile — файл персистентных cookies носителей: рядом с
// журналом расширения (каталог diag logPath, доступен расширению; при
// незапущенном diag — временный каталог). Их CookieStore пишет атомарно с
// правами 0600; значения cookies в лог/статус не попадают никогда.
func openfluxCookieStoreFile() string {
	if openfluxCookieStorePathOverride != "" {
		return openfluxCookieStorePathOverride
	}
	diagMu.Lock()
	logPath := diagLogPath
	diagMu.Unlock()
	dir := filepath.Dir(logPath)
	if logPath == "" || dir == "" || dir == "." {
		dir = os.TempDir()
	}
	return filepath.Join(dir, "openflux-cookies.json")
}

// openfluxCarrierKey — ключ jar'а носителя в store (как их mobile:
// тип + URL носителя).
func openfluxCarrierKey(typ, url string) string {
	return strings.TrimSpace(typ + " " + url)
}

// parseCookieHeader разбирает Cookie-header ("a=1; b=2" — формат
// WKWebView/CookieManager) в map имя→значение. Дубликаты имён (разные
// домены/пути) схлопываются: побеждает ПЕРВОЕ вхождение — стандартное
// поведение Cookie-заголовка (более специфичные пути идут первыми);
// Swift-сторона шлёт уже дедуплицированную строку, это страховка.
func parseCookieHeader(header string) map[string]string {
	jar := make(map[string]string)
	for _, part := range strings.Split(header, ";") {
		name, value, ok := strings.Cut(strings.TrimSpace(part), "=")
		if ok && name != "" {
			if _, exists := jar[name]; !exists {
				jar[name] = value
			}
		}
	}
	return jar
}

// openfluxSubmitCookies применяет cookies носителя (POST /openflux/cookies):
// сохраняет в персистентный store, применяет к живому носителю через
// Manager.ApplyCookiesFor и снимает парковку (supervise сделает новую
// попытку). Если адаптер в parked (сессия мертва — все носители были
// запаркованы по captcha/login),cookies сохраняются и адаптер
// рестартует целиком: build подхватит jar ДО старта. Возвращает (applied,
// restarted, err); значения cookies наружу не отдаёт — только счётчик.
func openfluxSubmitCookies(carrier, cookieHeader, exitRequest, profileID string) (int, bool, error) {
	jar := parseCookieHeader(cookieHeader)
	if len(jar) == 0 {
		return 0, false, errors.New("cookies not parsed")
	}
	openfluxMu.Lock()
	a := openfluxA
	openfluxMu.Unlock()
	if a == nil {
		return 0, false, errors.New("adapter not running")
	}
	if a.profileID != profileID {
		return 0, false, errors.New("OpenFlux profile changed")
	}

	a.mu.Lock()
	if exitRequest != "" {
		inst, request := a.inst, a.exitAuth
		a.mu.Unlock()
		if inst == nil || request == nil || request.Carrier != carrier || request.Time.Format(time.RFC3339Nano) != exitRequest {
			return 0, false, errors.New("exit authorization request is no longer active")
		}
		go func() {
			if !openfluxAdapterIs(a) {
				return
			}
			a.mu.Lock()
			current := a.inst == inst && a.exitAuth == request
			a.mu.Unlock()
			if !current {
				return
			}
			if err := inst.mgr.OfferCookies(carrier, jar); err != nil {
				a.logf("cookies", carrier, "exit offer failed: %s", openfluxSanitize(err.Error(), a.secret))
				return
			}
			a.logf("cookies", carrier, "cookies offered to exit")
			a.mu.Lock()
			if a.exitAuth == request {
				a.clearExitAuthLocked(carrier)
			}
			a.mu.Unlock()
		}()
		return len(jar), false, nil
	}
	cs := a.carriers[carrier]
	if cs == nil {
		a.mu.Unlock()
		return 0, false, fmt.Errorf("carrier %q not found", carrier)
	}
	store, key := a.cookieStore, a.carrierKeys[carrier]
	inst := a.inst
	parkedAdapter := a.state == ofStateParked
	a.mu.Unlock()
	if store == nil || key == "" {
		return 0, false, errors.New("cookie store not available")
	}
	if err := store.Save(key, jar); err != nil {
		return 0, false, fmt.Errorf("cookie store: %w", err)
	}
	// применение — в ФОНЕ (хендлер не должен блокироваться: ApplyCookies
	// носителей может ходить в сеть;
	// поколение проверяем — за время применения адаптер может смениться)
	if inst != nil {
		go func(a *openfluxAdapter, inst *openfluxInstance) {
			if !openfluxAdapterIs(a) {
				return // поколение сменилось — применение неактуально
			}
			// применяем ЛОКАЛЬНО и снимаем парковку носителя
			_ = inst.mgr.ApplyCookiesFor(carrier, jar) // обёртка no-op для не-cookie носителей
			var wakeCookie *openfluxCarrierWrap
			for _, w := range inst.carriers {
				if w.name == carrier {
					wasReserved, _ := w.reserveState()
					w.unpark()
					if wasReserved {
						w.unreserve()
						wakeCookie = w // был в резерве: линк снят — вернуть
					}
				}
			}
			if wakeCookie != nil {
				if err := openfluxAddIfAbsent(inst, wakeCookie); err != nil {
					a.logf("carrier", wakeCookie.name, "activate failed (cookies): %s", openfluxSanitize(err.Error(), a.secret))
				}
			}
			a.logf("cookies", carrier, "cookies applied locally")
		}(a, inst)
	}

	// синхронно — только быстрая бухгалтерия (хендлер отвечает сразу);
	// факт применения приходит в лог из гороутины выше
	a.mu.Lock()
	cs.HasCookies = true
	cs.CookiesAt = time.Now()
	if cs.State == ofCarrierParked {
		cs.State = ofCarrierConnecting
		cs.Error, cs.ErrorType = "", ""
	}
	a.clearLocalCaptchaLocked(carrier) // локально применены — локальная captcha снята
	a.openfluxLogLocked("cookies", carrier, fmt.Sprintf("cookies accepted (%d cookies)", len(jar)))
	a.mu.Unlock()

	if parkedAdapter {
		if a.sharedXray {
			return len(jar), true, a.requestSharedRestart()
		}
		// сессия мертва: рестарт целиком (cookies подхватятся из store)
		go a.restartAdapter()
		return len(jar), true, nil
	}
	return len(jar), false, nil
}

// openfluxRetry снимает парковку/backoff носителя (или всех) — supervise
// делает новую попытку (≤30 с по их расписанию). Для parked-адаптера
// (мёртвая сессия) — полный рестарт.
func openfluxRetry(carrier string) error {
	return openfluxCurrentAdapter().retry(carrier)
}

func (a *openfluxAdapter) retry(carrier string) error {
	if a == nil {
		return errors.New("adapter not running")
	}
	a.mu.Lock()
	state := a.state
	inst := a.inst
	a.mu.Unlock()
	if state == ofStateParked || (state == ofStateFailed && a.sharedXray) {
		if a.sharedXray {
			return a.requestSharedRestart()
		}
		go a.restartAdapter()
		return nil
	}
	if inst == nil {
		err := errors.New("adapter not running")
		a.logf("carrier", carrier, "retry rejected: %s", err)
		return err
	}
	n := 0
	var wake []*openfluxCarrierWrap
	a.mu.Lock()
	for _, w := range inst.carriers {
		if carrier != "" && w.name != carrier {
			continue
		}
		// резерв фиксируем ДО unpark (unpark гасит ошибочную парковку и
		// backoff; резерв снимает unreserve — оба = полный сброс)
		wasReserved, _ := w.reserveState()
		w.unpark() // сброс парковки ошибки: parked, backoff/nextAt, attempts, failStreak
		if wasReserved {
			w.unreserve()
		}
		n++
		if cs := a.carriers[w.name]; cs != nil {
			if cs.State == ofCarrierParked || cs.State == ofCarrierFailed || cs.State == ofCarrierReserve {
				cs.State = ofCarrierConnecting
				cs.Error, cs.ErrorType = "", ""
			}
			cs.Updated = time.Now()
		}
		if wasReserved {
			wake = append(wake, w)
		}
	}
	if n == 0 {
		a.mu.Unlock()
		err := fmt.Errorf("carrier %q not found", carrier)
		a.logf("carrier", carrier, "retry rejected: %s", err)
		return err
	}
	who := carrier
	if who == "" {
		who = "all carriers"
	}
	a.openfluxLogLocked("retry", carrier, "manual retry: "+who)
	a.mu.Unlock()

	// зарезервированные носители были сняты из сессии — возвращаем линк
	// (асинхронно: Start может блокировать до attemptTimeout) и даём
	// grace: экономный цикл не зарезервирует их, пока поднимаются
	for _, w := range wake {
		a.mu.Lock()
		a.setManualWarmLocked(w.name) // «в тепло»: разбудить, НЕ переключая активного
		a.mu.Unlock()
		go func(w *openfluxCarrierWrap) {
			if err := openfluxAddIfAbsent(inst, w); err != nil {
				a.logf("carrier", w.name, "activate failed (retry): %s", openfluxSanitize(err.Error(), a.secret))
				return
			}
			a.logf("carrier", w.name, "activated (manual retry)")
		}(w)
	}
	return nil
}

// openfluxRestartMu/openfluxRestartInFlight — рестарты адаптера
// сериализованы: два почти одновременных retry/cookies-submit не должны
// остановить уже НОВОЕ поколение; повторный рестарт во время идущего
// коалесцируется (cookies второго submit'а лежат в store и подхватятся
// текущим рестартом, если он ещё не прошёл build, или следующим retry).
var (
	openfluxRestartMu       sync.Mutex
	openfluxRestartInFlight bool
	// openfluxRestarts — счётчик выполненных рестартов (диагностика/тесты).
	openfluxRestarts uint64
)

// openfluxActivate — ручное переключение носителя (POST
// /openflux/activate): валидация синхронно (не найден/запаркован/
// не запущен — 400 с событием «activate rejected»), цель уже активна —
// no-op. Иначе — КОНТРОЛИРУЕМЫЙ РЕСТАРТ сессии на выбранном носителе:
// их pin не переносит установленную сессию на другую линию надёжно
// (end-to-end трафик по новой линии не течёт), поэтому строим сессию
// заново: build стартует линк ТОЛЬКО цели (остальные — ленивый резерв),
// manualSwitch=цель липко переживает рестарт. Дальше — страховка
// manualSwitchWatchdog: цель не поднялась за openfluxActivateTimeout —
// откат к авто с событием (не молчаливый переезд на резерв); после
// connected состояние degraded дольше openfluxManualNoTrafficTimeout —
// рестарт в авто-режиме с событием «manual switch rolled back».
func openfluxActivate(carrier string) error {
	return openfluxCurrentAdapter().activate(carrier)
}

func (a *openfluxAdapter) activate(carrier string) error {
	if a == nil {
		return errors.New("adapter not running")
	}
	if a.sharedXray {
		return errors.New("manual carrier switching is unavailable in Auto; connect to this OpenFlux profile directly")
	}
	a.mu.Lock()
	cs := a.carriers[carrier]
	inst := a.inst
	active := a.activeCarrier
	a.mu.Unlock()
	if cs == nil {
		err := fmt.Errorf("carrier %q not found", carrier)
		a.logf("carrier", carrier, "activate rejected: %s", err)
		return err
	}
	if inst == nil {
		err := errors.New("adapter not running")
		a.logf("carrier", carrier, "activate rejected: %s", err)
		return err
	}
	// цель уже активна — no-op (200)
	if active == carrier {
		a.logf("carrier", carrier, "manual activate no-op: %s already active", carrier)
		return nil
	}
	// парковку проверяем по ГЕЙТУ обёртки (безопасно без ожидания тика
	// синхронизации статусов)
	if w := inst.findCarrier(carrier); w != nil {
		if parked, reason, _, _ := w.parkState(); parked {
			err := fmt.Errorf("carrier %q is parked (%s); use retry or cookies first", carrier, reason)
			a.logf("carrier", carrier, "activate rejected: %s", err)
			return err
		}
	}
	// липкий выбор + рестарт сессии на цели
	openfluxMu.Lock()
	if openfluxA != a {
		openfluxMu.Unlock()
		return errors.New("OpenFlux profile changed")
	}
	openfluxManualChoice = carrier
	openfluxMu.Unlock()
	a.logf("carrier", carrier, "manual activate: %s (session restart on target)", carrier)
	go a.restartAdapterManual(carrier)
	return nil
}

// openfluxManualChoice — ручной выбор носителя, переживающий рестарт
// адаптера (⇄ /openflux/activate): по имени, применяется в openfluxStartEx
// (build с линком ТОЛЬКО цели + manualSwitch). Чистится: watchdog-откат,
// openfluxStop (стоп пользователем — следующий старт авто). Cookies-restart
// сохраняет выбор (липкость).
var openfluxManualChoice string

// openfluxManualNoTrafficTimeout — страховка «нет интернета» после
// ручного переключения: состояние degraded (no live carrier) дольше
// этого после connected на цели — автоматический откат в авто-режим.
var openfluxManualNoTrafficTimeout = 20 * time.Second

// openfluxManualNoDownloadTimeout — страховка асимметрии up/down после
// ручного переключения: принятые байты сессии (bytesReceived) не растут
// дольше этого с последнего роста при живой цели — откат в авто-режим
// («manual switch rolled back: no download»).
var openfluxManualNoDownloadTimeout = 30 * time.Second

// openfluxManualRollbackNote — текст события отката ручного выбора,
// переносимый через рестарт: событие пишется в лог уходящего адаптера
// (виден до завершения рестарта) И подхватывается новым (openfluxStartEx)
// — иначе после рестарта в events-логе его бы не было.
var openfluxManualRollbackNote string

// restartAdapterManual — рестарт сессии на ручном носителе. Если рестарт
// не удался (цель недоступна уже на build/гонка поколений) — выбор снят и
// ОДИН откат-рестарт в авто: пользователь не остаётся офлайн.
func (a *openfluxAdapter) restartAdapterManual(carrier string) {
	if a.restartAdapterEx("manual switch: restarting session on " + carrier) {
		return
	}
	if !a.clearManualChoice("") {
		return
	}
	a.logf("carrier", carrier, "manual switch failed: target unavailable, rolling back to auto")
	a.restartAdapterEx("manual switch rollback: restarting in auto mode")
}

func (a *openfluxAdapter) clearManualChoice(rollbackNote string) bool {
	openfluxMu.Lock()
	defer openfluxMu.Unlock()
	if openfluxA != a {
		return false
	}
	openfluxManualChoice = ""
	openfluxManualRollbackNote = rollbackNote
	return true
}

// manualSwitchWatchdog — страховка ручного переключения (запускается в
// openfluxStartEx, когда выбор восстановлен):
//   - фаза 1: цель должна подняться (up) за openfluxActivateTimeout —
//     не поднялась → откат к авто БЕЗ рестарта (bring-up мог поднять
//     резерв — интернет жив), событие «manual switch failed» с причиной
//     (свежей, после начала активации);
//   - фаза 2: после поднятия цели состояние degraded дольше
//     openfluxManualNoTrafficTimeout → снять выбор, рестарт в авто-режим
//     («manual switch rolled back: no traffic»).
//
// Гоношенная гороутина поколения: выходит при stopped/смене выбора.
func (a *openfluxAdapter) manualSwitchWatchdog(inst *openfluxInstance, choice string) {
	started := time.Now()
	deadline := started.Add(openfluxActivateTimeout)
	for {
		a.mu.Lock()
		stopped, manual, handshakeOK := a.stopped, a.manualSwitch, a.handshakeOK
		a.mu.Unlock()
		if stopped || manual != choice {
			return
		}
		if w := inst.findCarrier(choice); handshakeOK && w != nil && w.raw().IsConnected() {
			a.logf("carrier", choice, "manual switch established: %s", choice)
			break
		}
		if time.Now().After(deadline) {
			a.mu.Lock()
			if a.manualSwitch == choice {
				a.manualSwitch = ""
				a.manualSwitchWasActive = false
			}
			reason := ""
			if c := a.carriers[choice]; c != nil && c.LastErrorAt.After(started) {
				reason = c.LastError
			}
			a.mu.Unlock()
			a.clearManualChoice("")
			if reason != "" {
				a.logf("carrier", choice, "manual switch failed: %s not up within %s: %s", choice, openfluxActivateTimeout, reason)
			} else {
				a.logf("carrier", choice, "manual switch failed: %s not up within %s", choice, openfluxActivateTimeout)
			}
			return
		}
		time.Sleep(200 * time.Millisecond)
	}
	// фаза 2: страховки ручного режима (пока manualSwitch == choice).
	// degraded (no live carrier) дольше noTrafficTimeout — откат; и
	// «нет скачивания»: bytesReceived сессии не растёт дольше
	// noDownloadTimeout с последнего роста (асимметрия up/down —
	// нода приняла другой линк, а наш думает, что цель live: live-проверка
	// этого не видит). Обе — снять выбор + рестарт в авто + событие.
	// Таймауты фиксируем на входе (гонок с тестовым override'ом нет).
	noTrafficTimeout := openfluxManualNoTrafficTimeout
	noDownloadTimeout := openfluxManualNoDownloadTimeout
	rollback := func(event string) {
		a.logf("carrier", choice, "%s", event)
		a.mu.Lock()
		if a.manualSwitch == choice {
			a.manualSwitch = ""
			a.manualSwitchWasActive = false
		}
		a.mu.Unlock()
		// событие переживёт рестарт (новый адаптер залогирует)
		if a.clearManualChoice(event) {
			go a.restartAdapterEx("manual switch rollback: restarting in auto mode")
		}
	}
	degradedSince := time.Time{}
	st := inst.sess.Stats()
	lastRx, lastRxGrowth := st.BytesReceived, time.Now()
	for {
		a.mu.Lock()
		stopped, manual, state := a.stopped, a.manualSwitch, a.state
		a.mu.Unlock()
		if stopped || manual != choice {
			return
		}
		if state == ofStateDegraded {
			if degradedSince.IsZero() {
				degradedSince = time.Now()
			}
			if time.Since(degradedSince) >= noTrafficTimeout {
				rollback("manual switch rolled back: no traffic")
				return
			}
		} else {
			degradedSince = time.Time{}
		}
		if rx := inst.sess.Stats().BytesReceived; rx > lastRx {
			lastRx, lastRxGrowth = rx, time.Now()
		} else if time.Since(lastRxGrowth) >= noDownloadTimeout {
			rollback("manual switch rolled back: no download")
			return
		}
		time.Sleep(500 * time.Millisecond)
	}
}

// restartAdapter — полный рестарт адаптера с тем же конфигом (cookies
// подхватятся из store при build). Вызывается из cookies/retry-flow на
// parked-адаптере (сессия мертва) и watchdog-откатом ручного выбора.
// Останавливает только СВОЁ поколение.
func (a *openfluxAdapter) restartAdapter() {
	a.restartAdapterEx("restarting adapter (cookies/parked)")
}

func (a *openfluxAdapter) requestSharedRestart() error {
	if runtime.GOOS != "ios" {
		return errors.New("reconnect the VPN to restart the OpenFlux adapter in Auto")
	}
	a.mu.Lock()
	a.sharedRestartRequested = true
	a.mu.Unlock()
	return nil
}

// restartAdapterEx — общий путь рестарта (сериализация openfluxRestartMu,
// поколенческая защита, ужатый лимит памяти на connect-фазу). reason —
// текст события. Возвращает true, если рестарт выполнен (новый адаптер
// поднят); false — коалесцирован/поколение сменилось/не удался.
func (a *openfluxAdapter) restartAdapterEx(reason string) bool {
	if a.sharedXray {
		return false
	}
	openfluxRestartMu.Lock()
	if openfluxRestartInFlight {
		openfluxRestartMu.Unlock()
		a.logf("restart", "", "restart already in flight: coalesced")
		return false
	}
	openfluxRestartInFlight = true
	openfluxRestartMu.Unlock()
	defer func() {
		openfluxRestartMu.Lock()
		openfluxRestartInFlight = false
		openfluxRestartMu.Unlock()
	}()
	openfluxCoreMu.Lock()
	defer openfluxCoreMu.Unlock()

	a.mu.Lock()
	cfg, onFail, onConnectedCB := a.cfgJSON, a.onFail, a.onConnectedCB
	a.mu.Unlock()
	if cfg == "" {
		return false
	}
	a.logf("restart", "", "%s", reason)
	if !openfluxStopIfCurrent(a) {
		// поколение уже сменилось (внешний stop/start) — не трогаем новое
		a.logf("restart", "", "restart skipped: adapter replaced")
		return false
	}
	// Xray работал поверх SOCKS старого адаптера — порт нового другой:
	// гасим ТОЛЬКО инстанс Xray (адаптер уже остановлен), новое поколение
	// стартует его в onConnected. Иначе отложенный старт падает
	// «xray is already running» → failed → VPN остановлен. Окно без
	// трафика до connected — ожидаемое переподключение.
	openfluxXrayStopInstanceFn()
	// рестарт = connect-фаза: ужатый лимит (scrypt-пики build'а)
	openfluxTightMemLimit()
	if _, err := openfluxStartEx(cfg, onFail, onConnectedCB); err != nil {
		openfluxRestoreMemLimit()
		// новый адаптер не создан — логируем в старый (жив как объект статуса)
		a.logf("restart", "", "restart failed: %s", openfluxSanitize(err.Error(), a.secret))
		return false
	}
	atomic.AddUint64(&openfluxRestarts, 1)
	return true
}

// ---- адаптер: состояния, per-carrier, лог, exit-ip ----

// openfluxLogCap — ёмкость ring-буфера журнала адаптера.
const openfluxLogCap = 512

// openfluxLogLimit — максимум записей в одном ответе /openflux/log.
const openfluxLogLimit = 200

// Период опроса состояния (Session.IsConnected + носители).
const openfluxWatchPeriod = 250 * time.Millisecond

// openfluxMemLogPeriod — период записи памяти в events-лог.
const openfluxMemLogPeriod = 60 * time.Second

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
	Type        string    `json:"type"`
	Name        string    `json:"name"`
	Priority    int       `json:"priority"`
	State       string    `json:"state"` // up | connecting | failed | parked
	Error       string    `json:"error"`
	ErrorType   string    `json:"errorType"`
	DocStatus   string    `json:"docStatus"`   // unknown | ok | captcha | login | unavailable
	Attempts    uint64    `json:"attempts"`    // реальные попытки запуска (гейт)
	NextRetryAt time.Time `json:"nextRetryAt"` // следующая реальная попытка (парковка/backoff)
	HasCookies  bool      `json:"hasCookies"`
	CookiesAt   time.Time `json:"cookiesAt"`
	Updated     time.Time `json:"updated"`

	URL string `json:"-"`
	// LastError/LastErrorAt — последняя ошибка запуска (санитизирована) и
	// её время: причина для /activate-таймаута (только СВЕЖАЯ — после
	// начала активации), в UI не показывается. Успешная попытка чистит.
	LastError   string    `json:"-"`
	LastErrorAt time.Time `json:"-"`
}

// openfluxCaptchaStatus — незакрытая капча/логин-требование.
// Scope: "local" — наш носитель просит проверку; "exit" — проверку просит
// носитель ВЫХОДНОЙ ноды (AuthRequired от пира: документ открывает exit,
// cookies нужны ему, передаём через OfferCookies).
type openfluxCaptchaStatus struct {
	Scope   string    `json:"scope"`
	Carrier string    `json:"carrier"`
	URL     string    `json:"url"`
	Reason  string    `json:"reason"`
	UA      string    `json:"ua"`              // UA транспорта: WebView должен открыть капчу с ним
	Proxy   string    `json:"proxy,omitempty"` // scope=exit: HTTP-прокси через туннель (куки с адреса ноды)
	Time    time.Time `json:"time"`
}

// openfluxExitIPResult — кэш exit-IP.
type openfluxExitIPResult struct {
	IP         string    `json:"ip"`
	Target     string    `json:"target"` // какая цель из списка сработала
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
	carrierOrder []string               // по приоритету, как в спеках
	captcha      *openfluxCaptchaStatus // локальная капча (notifier)
	exitAuth     *openfluxCaptchaStatus // AuthRequired от exit-ноды

	inst                   *openfluxInstance
	srv                    *socks5Server
	socksAddr              string
	secret                 string
	profileID              string
	sharedXray             bool
	hasFallback            bool
	sharedRestartRequested bool
	cfgJSON                string                                     // конфиг адаптера (рестарт после cookies на мёртвой сессии)
	onFail                 func()                                     // после окончательной ошибки старта (startOpenFluxTunnel: stopXray)
	onConnected            func()                                     // единожды при первом connected (startOpenFluxTunnel: отложенный старт Xray)
	onConnectedCB          func(a *openfluxAdapter, socksAddr string) // исходный колбэк (для рестарта)
	stopCh                 chan struct{}

	cookieStore *transport.CookieStore
	carrierKeys map[string]string // имя носителя → ключ jar'а в store

	// экономный режим: один живой носитель
	activeCarrier   string
	activeDeadSince time.Time
	// Ручные выборы носителя. manualSwitch («Переключиться»,
	// /openflux/activate) — ЯВНАЯ смена активного: при live цели экономный
	// цикл переключает активность. manualWarm (⟳ retry из резерва) —
	// «разбудить в тепло»: только grace-защита от повторного
	// резервирования, БЕЗ претензии на активность (активный остаётся,
	// пока жив; мёртв — обычный failover может выбрать цель).
	// Единственный слот: последний ручной выбор побеждает.
	manualSwitch          string    // /activate: цель явного переключения (липкая: держится до парковки цели, смены выбора или рестарта)
	manualWarm            string    // ⟳ retry: цель «тёплого» пробуждения
	manualGraceUntil      time.Time // grace: до этого времени цель не резервируется (только manualWarm)
	manualSwitchWasActive bool      // липкий выбор уже был активным (для события «switched back»)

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
	if state == ofStateFailed || state == ofStateParked {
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
// (старт или фоновый рестарт), nil — носитель стартовал. Паркуемые
// классы (captcha/login/parse) — состояние parked: сам гейт обёртки
// прекращает попытки до nextRetryAt.
func (a *openfluxAdapter) recordCarrierStart(name string, err error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.carrierStarts++
	c := a.carrierLocked(name)
	c.Updated = time.Now()
	if err == nil {
		// рестарт после ошибки — ошибка больше не актуальна
		if c.State == ofCarrierFailed || c.State == ofCarrierParked {
			c.State = ofCarrierConnecting
			c.Error, c.ErrorType = "", ""
		}
		// успешная попытка: прошлая причина (для /activate-таймаута)
		// протухла — чистим, чтобы таймаут не подставил «HTTP 404»
		// от давней неудачи
		c.LastError, c.LastErrorAt = "", time.Time{}
		return
	}
	errType, doc := openfluxClassifyError(err.Error())
	c.Error = openfluxSanitize(err.Error(), a.secret)
	c.LastError = c.Error
	c.LastErrorAt = time.Now()
	c.ErrorType = errType
	c.DocStatus = doc
	if errors.Is(err, errOpenFluxAttemptTimeout) || errType == "captcha" || errType == "login" || errType == "parse" {
		// таймаут-парковку гейт обёртки отразит в nextRetryAt/needsSwap
		c.State = ofCarrierParked
	} else {
		c.State = ofCarrierFailed
	}
	a.openfluxLogLocked("carrier", name, "start failed: "+c.Error)
}

// recordCaptcha — локальная капча (Manager.SetCaptchaNotifier): наш
// носитель просит проверку. Капча носителя = парковка (гейт обёртки
// прекратит попытки).
func (a *openfluxAdapter) recordCaptcha(name, url, reason string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	c := a.carrierLocked(name)
	c.State = ofCarrierParked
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
		Scope:   "local",
		Carrier: name,
		URL:     openfluxSanitize(url, a.secret),
		Reason:  reason,
		UA:      openfluxCarrierUA[a.carrierTypeOf(name)],
		Time:    time.Now(),
	}
	a.openfluxLogLocked("captcha", name, "captcha/login required (local): "+reason)
}

// recordExitAuth — AuthRequired ОТ ВЫХОДНОЙ НОДЫ (SetRemoteAuthNotifier):
// документ открывает exit, cookies нужны ЕМУ (передадим через
// OfferCookies при submit). Локальный носитель не паркуем.
func (a *openfluxAdapter) recordExitAuth(name, url, reason string) {
	a.mu.Lock()
	url = openfluxSanitize(url, a.secret)
	if previous := a.exitAuth; previous != nil && previous.Carrier == name && previous.URL == url && previous.Reason == reason {
		a.mu.Unlock()
		return
	}
	inst := a.inst
	a.exitAuth = &openfluxCaptchaStatus{
		Scope:   "exit",
		Carrier: name,
		URL:     url,
		Reason:  reason,
		UA:      openfluxCarrierUA[a.carrierTypeOf(name)],
		Time:    time.Now(),
	}
	a.openfluxLogLocked("captcha", name, "exit's carrier needs a check (login/captcha): "+reason)
	a.mu.Unlock()

	// прогреваем remote-auth прокси (не в колбэке: их документация требует
	// не блокировать; старт лёгкий — side-стек без новой деривации)
	if inst != nil && inst.authProxy != nil {
		go func() {
			if addr, err := inst.authProxy.start(); err == nil {
				a.logf("auth-proxy", name, "remote auth proxy up: %s", addr)
			} else {
				a.logf("auth-proxy", name, "remote auth proxy failed: %s", openfluxSanitize(err.Error(), a.secret))
			}
		}()
	}
}

// startFailureModeLocked — классификация провала Session.Start.
// Parked («ждём cookies, туннель жив-но-мёртв») допустим ТОЛЬКО когда
// КАЖДЫЙ носитель либо запаркован по captcha/login, либо лежит в
// ленивом резерве БЕЗ единой ошибки (не пробовался). Любая иная судьба
// носителя (сеть/handshake/стрик/таймаут/live-но-несогласован) — failed:
// onFail гасит VPN, у пользователя остаётся интернет пройти капчу.
// Возвращает (parked, сводка причин по носителям).
// Вызывающий держит a.mu.
func (a *openfluxAdapter) startFailureModeLocked() (bool, string) {
	allParked := len(a.carrierOrder) > 0
	parts := make([]string, 0, len(a.carrierOrder))
	for _, name := range a.carrierOrder {
		c := a.carriers[name]
		if c == nil {
			continue
		}
		switch {
		case c.State == ofCarrierParked && (c.ErrorType == "captcha" || c.ErrorType == "login"):
			parts = append(parts, name+": "+c.ErrorType)
		case c.State == ofCarrierReserve && c.Error == "":
			// ленивый резерв, не пробовался — не сбой
			parts = append(parts, name+": reserve (not tried)")
		case c.State == ofCarrierUp:
			// live, но сессия не согласована (KDF/контекст не сошёлся)
			allParked = false
			parts = append(parts, name+": live (session not established)")
		default:
			allParked = false
			if c.ErrorType != "" {
				parts = append(parts, name+": "+c.ErrorType)
			} else if c.Error != "" {
				parts = append(parts, name+": "+c.Error)
			} else {
				parts = append(parts, name+": "+c.State)
			}
		}
	}
	return allParked, strings.Join(parts, "; ")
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
		parked, summary := a.startFailureModeLocked()
		// Ручной режим (manualSwitch задан): провал старта сессии на цели
		// — НЕ failed (пользователь в тупике: из меню OpenFlux ничего не
		// переключить), а откат в авто: снять выбор и управляемый рестарт.
		// Луп-защита: откат идёт уже БЕЗ manualSwitch — его провал даст
		// обычный failed. Капча-парковка (parked) — не сюда: это
		// пользовательский флоу cookies.
		if manual := a.manualSwitch; manual != "" && !parked {
			event := "manual switch failed: " + openfluxSanitize(startErr.Error(), a.secret) +
				"; rolling back to auto"
			a.manualSwitch = ""
			a.manualSwitchWasActive = false
			srv, inst0 := a.srv, a.inst
			a.srv, a.inst = nil, nil
			a.mu.Unlock()
			openfluxRestoreMemLimit()
			if srv != nil {
				srv.stop()
			}
			if inst0 != nil {
				inst0.close()
			}
			a.logf("carrier", manual, "%s", event)
			if a.clearManualChoice(event) {
				go a.restartAdapterEx("manual switch rollback: restarting in auto mode")
			}
			return
		}
		// Parked («все капча, ждём cookies») — только если НИ У ОДНОГО
		// носителя нет иной судьбы кроме captcha/login-парковки или
		// нетронутого резерва. Иной сбой (сеть/handshake у direct и т.п.)
		// — failed: onFail=stopXray гасит VPN, у пользователя остаётся
		// интернет пройти капчу (иначе — чёрная дыра: туннель жив, но
		// мёртв). Session.Stop уже вызван их Start'ом — сессия мертва.
		if parked {
			a.setStateLocked(ofStateParked, "all carriers parked (captcha/login): submit cookies and reconnect")
		} else {
			a.setStateLocked(ofStateFailed, openfluxSanitize(startErr.Error(), a.secret)+
				"; carriers: "+openfluxSanitize(summary, a.secret))
		}
		srv, inst0 := a.srv, a.inst
		a.srv, a.inst = nil, nil
		a.mu.Unlock()
		openfluxRestoreMemLimit()
		if srv != nil {
			srv.stop()
		}
		if inst0 != nil {
			inst0.close()
		}
		if !parked {
			a.onFailGuarded()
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

// openfluxAddIfAbsent — вернуть линк носителя в сессию, если его ещё нет:
// будильники идемпотентны, «already added» — норма (линк жив, просто
// unpark), а не ошибка.
func openfluxAddIfAbsent(inst *openfluxInstance, w *openfluxCarrierWrap) error {
	for _, name := range inst.sess.Transports() {
		if name == w.name {
			return nil
		}
	}
	return inst.sess.AddTransportPostStart(w.name, w, inst.secret, inst.kdfContext, w.priority)
}

// bringupLoop — ленивый последовательный подъём ДО первого connected:
// их Session.Start ждёт хендшейк 20с (started выставляется ДО waitReady,
// поэтому AddTransportPostStart работает, пока Start блокирован); наш
// fallback (openfluxHandshakeFallbackTimeout < их таймаута) добавляет
// следующий по приоритету носитель — если и он не поднимется, их Start
// упадёт по своему 20с и connectLoop уйдёт в failed. После connected
// экономный режим держит один линк, bring-up не нужен.
func (a *openfluxAdapter) bringupLoop(inst *openfluxInstance) {
	t := time.NewTicker(openfluxHandshakeFallbackTimeout)
	defer t.Stop()
	for {
		select {
		case <-a.stopCh:
			return
		case <-t.C:
		}
		if inst.sess.IsConnected() {
			return // хендшейк прошёл — экономный режим дальше сам
		}
		if st := openfluxAdapterState(); st == ofStateFailed || st == ofStateStopped || st == ofStateParked {
			return
		}
		// РУЧНОЙ режим (manualSwitch задан): bring-up НЕ добавляет другие
		// носители, пока сессия устанавливается на цели — иначе нода
		// принимает fallback (takeover), а клиент считает активной цель:
		// асимметрия up/down без интернета. Ждём цель до конца (их
		// waitReady ~20с): не поднялась — watchdog-откат снимет выбор и
		// bring-up продолжится (не тихо: событие уже в логе). Авто-режим —
		// как обычно.
		a.mu.Lock()
		manual := a.manualSwitch
		a.mu.Unlock()
		if manual != "" {
			continue
		}
		// следующий по приоритету: не добавлен (резерв), не запаркован
		var next *openfluxCarrierWrap
		for _, w := range inst.carriers {
			if w == nil {
				continue
			}
			parked, _, _, _ := w.parkState()
			reserved, _ := w.reserveState()
			if parked || !reserved {
				continue // добавленные/запаркованные пропускаем
			}
			if next == nil || w.priority > next.priority {
				next = w
			}
		}
		if next == nil {
			return // все добавлены/запаркованы — ждать их Start
		}
		next.unreserve() // снимает backoff-гейт и ставит needsSwap (свежий raw)
		if err := openfluxAddIfAbsent(inst, next); err != nil {
			a.logf("carrier", next.name, "bring-up failed: %s", openfluxSanitize(err.Error(), a.secret))
			continue
		}
		a.logf("carrier", next.name, "bring-up: carrier %s (handshake fallback)", next.name)
	}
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
	memEvery := time.NewTicker(openfluxMemLogPeriod)
	defer memEvery.Stop()
	for {
		select {
		case <-a.stopCh:
			return
		case <-t.C:
		case <-memEvery.C:
			// память в events-лог: на устройстве по «Событиям» видно,
			// приближаемся ли к jetsam-порогу (ReadMemStats — вне a.mu)
			var ms runtime.MemStats
			runtime.ReadMemStats(&ms)
			a.logf("memory", "", "heapAlloc=%d MiB heapSys=%d MiB",
				ms.HeapAlloc/1024/1024, ms.HeapSys/1024/1024)
			continue
		}
		// данные сессии — ВНЕ a.mu (порядок блокировок: sess → adapter)
		connected := inst.sess.IsConnected()
		mode := inst.sess.Mode()
		active := inst.sess.ActiveTransport()
		type carrierLive struct {
			name      string
			up        bool
			parked    bool
			reserved  bool
			reserveOf string
			priority  int
			reason    string
			retryAt   time.Time
			attempts  uint64
			stuck     bool
		}
		cl := make([]carrierLive, 0, len(inst.carriers))
		for _, w := range inst.carriers {
			parked, reason, retryAt, attempts := w.parkState()
			reserved, resOf := w.reserveState()
			cl = append(cl, carrierLive{
				name: w.name, up: w.raw().IsConnected(),
				parked: parked, reserved: reserved, reserveOf: resOf, priority: w.priority,
				reason: reason, retryAt: retryAt, attempts: attempts,
				stuck: w.stuckConnecting(),
			})
		}
		var w0 *openfluxCarrierWrap // носитель текущей итерации ниже

		var fireConnected func()
		var restartCarriers []string
		firstConnected := false
		a.mu.Lock()
		if a.gen != gen || a.stopped || a.inst != inst {
			a.mu.Unlock()
			return
		}
		for _, c := range cl {
			w0 = inst.findCarrier(c.name)
			cs := a.carrierLocked(c.name)
			if w0 == nil {
				continue
			}
			cs.Attempts = c.attempts
			cs.NextRetryAt = c.retryAt
			if c.parked {
				if cs.State != ofCarrierParked {
					cs.State = ofCarrierParked
					cs.Updated = time.Now()
				}
				cs.Error = c.reason
				continue
			}
			if c.reserved {
				// причина резерва: wrap's reserveOf (ленивые резервы
				// получают активного на тике первого connected)
				active := c.reserveOf
				if active == "" {
					active = a.activeCarrier
				}
				reason := openfluxReserveReason(active)
				if cs.State != ofCarrierReserve || cs.Error != reason {
					cs.State = ofCarrierReserve
					cs.Error = reason
					cs.Updated = time.Now()
				}
				continue
			}
			if !c.up && c.stuck {
				// Start вернул nil, но носитель не подключился за таймаут:
				// попытка неудачна — перезапуск носителя (RemoveTransport +
				// AddTransportPostStart; needsSwap уже выставлен)
				restart := w0.markNotConnected()
				stuckParked, reason, retryAt, attempts := w0.parkState()
				cs.Attempts, cs.NextRetryAt = attempts, retryAt
				if stuckParked {
					cs.State = ofCarrierParked
					cs.Error = reason
				} else {
					cs.State = ofCarrierFailed
					cs.Error = fmt.Sprintf("not connected within %s; restarting carrier", openfluxNotConnectedTimeout)
					cs.ErrorType = "network"
				}
				cs.DocStatus = ofDocUnavailable
				cs.Updated = time.Now()
				if restart {
					restartCarriers = append(restartCarriers, c.name)
				}
				continue
			}
			if c.up {
				// носитель ЖИВ: красного в статусе быть не должно — чистим
				// ошибку КАЖДЫЙ тик (не только на переход в up): фоновая
				// неудачная попытка Start уже-подключённого носителя пишет
				// error ПОСЛЕ up и иначе висит рядом с «работает».
				// Причина остаётся в c.LastError (для /activate-таймаута).
				if cs.State != ofCarrierUp || cs.Error != "" || cs.ErrorType != "" {
					cs.State = ofCarrierUp
					cs.DocStatus = ofDocOK
					cs.ErrorType = ""
					cs.Error = ""
					cs.Updated = time.Now()
				}
				a.clearLocalCaptchaLocked(c.name)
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
			// captcha-события НЕ чистим по connected: проверка нужна
			// носителю (нашему или exit-ноде) независимо от состояния
			// сессии — очищаем только при up носителя / submit / stop
		} else if a.state == ofStateConnected {
			a.setStateLocked(ofStateDegraded, "(no live carrier)")
		}

		// ---- экономный режим: один живой носитель ----
		// До первого connected НЕ вмешиваемся (гонка носителей за
		// хендшейк). После: активный = лучший live по приоритету; все
		// прочие не-запаркованные — в резерв (линк снимается, ноль
		// соединений/ретраев). Активный мёртв N секунд или запаркован
		// ошибкой — будим следующий по приоритету.
		var wakeName, wakeReason string
		var reserveNames []string
		if a.handshakeOK {
			cur := a.activeCarrier
			var curLive, curParked bool
			var curPriority int
			for _, c := range cl {
				if c.name == cur {
					curLive, curParked, curPriority = c.up, c.parked, c.priority
				}
			}
			// bestAny — лучший по приоритету не-запаркованный кандидат
			// (liveOnly: только live). Резервные сняты из сессии (up=false),
			// но кандидатом быть могут — их будит wake-действие
			// (unreserve + AddTransportPostStart).
			bestAny := func(exclude string, liveOnly bool) string {
				best := ""
				var bp int = -1 << 30
				for _, c := range cl {
					if c.name == exclude || c.parked {
						continue
					}
					if liveOnly && !c.up {
						continue
					}
					if c.priority > bp {
						best, bp = c.name, c.priority
					}
				}
				return best
			}
			// grace — только для warm (⟳ «разбудить в тепло»): истёк без
			// live — цель резервируется обратно. manualSwitch (/activate) —
			// ЛИПКИЙ: бессрочно, до парковки цели ошибкой / другого
			// ручного выбора / рестарта адаптера; моргнувшая цель не
			// снимает его — как только снова live, возвращаемся на неё.
			if a.manualWarm != "" && a.manualWarm != a.activeCarrier &&
				time.Now().After(a.manualGraceUntil) {
				a.openfluxLogLocked("carrier", a.manualWarm, "manual grace expired")
				a.manualWarm = ""
			}
			switch {
			case a.manualSwitch != "" && a.manualSwitch != cur:
				// ЯВНОЕ ЛИПКОЕ переключение (/activate): цель не запаркована
				// и live — становимся/возвращаемся на неё (моргающая цель:
				// failover временно уводил трафик — вернулись)
				for _, c := range cl {
					if c.name == a.manualSwitch {
						if c.parked {
							// цель запарковалась ошибкой — откат к авто
							a.manualSwitch = ""
							a.manualSwitchWasActive = false
							a.openfluxLogLocked("carrier", c.name, "manual activate aborted: carrier parked")
						} else if c.up {
							wakeName = c.name
							if a.manualSwitchWasActive {
								wakeReason = "switched back to manual choice " + c.name
							} else {
								wakeReason = fmt.Sprintf("switched active: %s -> %s", cur, c.name)
							}
						}
					}
				}
			case cur == "":
				// первый выбор: только live (сессия только что поднялась)
				if best := bestAny("", true); best != "" {
					wakeName, wakeReason = best, "economy: active carrier "+best
				}
			case curParked:
				if cur == a.manualSwitch {
					a.manualSwitch = ""
					a.manualSwitchWasActive = false
				}
				if cur == a.manualWarm {
					a.manualWarm = ""
				}
				// активный запаркован ошибкой (captcha/login/стрик):
				// сначала live-кандидат, иначе будим лучший резерв —
				// резервные up=false, но доступны (не запаркованы)
				if best := bestAny(cur, true); best != "" {
					wakeName, wakeReason = best, fmt.Sprintf("failover: %s parked, activating %s", cur, best)
				} else if best := bestAny(cur, false); best != "" {
					wakeName, wakeReason = best, fmt.Sprintf("failover: %s parked, activating %s", cur, best)
				}
			case !curLive:
				if a.activeDeadSince.IsZero() {
					a.activeDeadSince = time.Now()
				}
				if time.Since(a.activeDeadSince) >= openfluxFailoverTimeout {
					// manualSwitch НЕ снимаем (липкий): моргнувшая цель
					// вернётся как только live; warm — снят
					if cur == a.manualWarm {
						a.manualWarm = ""
					}
					// сначала live-кандидат, иначе лучший резерв
					if best := bestAny(cur, true); best != "" {
						wakeName, wakeReason = best, fmt.Sprintf("failover: %s dead, activating %s", cur, best)
					} else if best := bestAny(cur, false); best != "" {
						wakeName, wakeReason = best, fmt.Sprintf("failover: %s dead, activating %s", cur, best)
					}
				}
			default:
				a.activeDeadSince = time.Time{}
				// апгрейд по эконом-приоритету — только БЕЗ липкого
				// ручного выбора (пользовательская цель неприкосновенна)
				if a.manualSwitch == "" {
					if best := bestAny("", true); best != "" && best != cur {
						for _, c := range cl {
							if c.name == best && c.priority > curPriority {
								wakeName, wakeReason = best, fmt.Sprintf("economy: %s live with higher priority, activating", best)
							}
						}
					}
				}
			}
			if wakeName != "" {
				a.activeCarrier = wakeName
				a.activeDeadSince = time.Time{}
				if wakeName == a.manualSwitch {
					a.manualSwitchWasActive = true
				}
			}
			// в резерв — все не-активные не-запаркованные (live и
			// недоподнятые: ретраи зря не жгутся)
			for _, c := range cl {
				if c.name != a.activeCarrier && c.name != a.manualSwitch &&
					c.name != a.manualWarm && !c.parked && !c.reserved {
					reserveNames = append(reserveNames, c.name)
				}
			}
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
		for _, name := range restartCarriers {
			if err := openfluxRestartCarrierInSession(inst, name); err != nil {
				a.logf("carrier", name, "restart failed: %s", openfluxSanitize(err.Error(), a.secret))
			} else {
				a.logf("carrier", name, "carrier restarted (was stuck connecting)")
			}
		}
		// экономный режим: снятие линов резерва и будим следующий
		for _, name := range reserveNames {
			w := inst.findCarrier(name)
			if w == nil {
				continue
			}
			w.reserve(a.activeCarrier)
			// линк снимаем: носитель в резерве не держит соединений
			_ = inst.sess.RemoveTransport(name)
			a.mu.Lock()
			if cs := a.carriers[name]; cs != nil {
				cs.State = ofCarrierReserve
				cs.Error = openfluxReserveReason(a.activeCarrier)
				cs.Updated = time.Now()
			}
			a.mu.Unlock()
			a.logf("carrier", name, "carrier %s -> reserve (active: %s)", name, a.activeCarrier)
		}
		if wakeName != "" {
			// ленивые резервы (без линка с build'а) получают активного
			// в причину + событие — картина резерва видна с первого тика
			for _, w := range inst.carriers {
				if res, of := w.reserveState(); res && of == "" {
					w.reserve(wakeName)
					a.logf("carrier", w.name, "carrier %s -> reserve (active: %s)", w.name, wakeName)
				}
			}
			if w := inst.findCarrier(wakeName); w != nil {
				wasReserved := w.unreserve()
				if wasReserved {
					// носитель был снят из сессии — возвращаем линк
					// (идемпотентно: «already added» — норма)
					if err := openfluxAddIfAbsent(inst, w); err != nil {
						a.logf("carrier", wakeName, "activate failed: %s", openfluxSanitize(err.Error(), a.secret))
					}
				}
				// не в резерве (connecting/backoff): supervise подхватит —
				// backoff-гейт уже снят unreserve'ом
				a.mu.Lock()
				if cs := a.carriers[wakeName]; cs != nil && cs.State != ofCarrierUp {
					cs.State = ofCarrierConnecting
					cs.Updated = time.Now()
				}
				a.mu.Unlock()
				a.logf("carrier", wakeName, "%s", wakeReason)
			}
		}
	}
}

// openfluxRestartCarrierInSession перезапускает «стартованный, но не
// подключившийся» носитель их runtime-путём: RemoveTransport гасит линк
// (supervise уже вышел при успешном Start — ретраев нет), а
// AddTransportPostStart строит новый линк и стартует его конвейер
// (batched.Start → гейт обёртки: needsSwap → пересоздание raw). Один
// перезапуск = один новый keyStore (scrypt 32 МиБ) — это редкое событие.
// Вызывается ВНЕ a.mu (порядок блокировок: sess.mu без a.mu).
func openfluxRestartCarrierInSession(inst *openfluxInstance, name string) error {
	w := inst.findCarrier(name)
	if w == nil {
		return fmt.Errorf("carrier %q not found", name)
	}
	// намеренный немедленный рестарт: снять backoff-гейт, иначе
	// AddTransportPostStart получает «carrier in backoff» и рестарт падает
	w.unreserve()
	if err := inst.sess.RemoveTransport(name); err != nil {
		return fmt.Errorf("remove: %w", err)
	}
	if err := openfluxAddIfAbsent(inst, w); err != nil {
		return fmt.Errorf("add post-start: %w", err)
	}
	return nil
}

// ---- lifecycle ----

// openfluxStartEx поднимает адаптер: синхронно — разбор ссылки, Session +
// carriers + Manager + gVisor-туннель + SOCKS listener; Session.Start —
// фоновой гороутиной. onFail вызывается при
// окончательной ошибке фонового старта. onConnected (nil, если отложенный
// старт Xray не нужен) вызывается ЕДИНЖДЫ при первом переходе в connected —
// startOpenFluxTunnel стартует Xray только тут, чтобы scrypt-пик хендшейка
// не складывался с памятью Xray.
func openfluxStartEx(cfgJSON string, onFail func(), onConnected func(a *openfluxAdapter, socksAddr string)) (string, error) {
	return openfluxStartManaged(cfgJSON, onFail, onConnected, false, false)
}

func openfluxStartManaged(cfgJSON string, onFail func(), onConnected func(*openfluxAdapter, string), sharedXray, hasFallback bool) (string, error) {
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
	if openfluxA != nil && openfluxA.inst != nil {
		openfluxMu.Unlock()
		return "", errors.New("openflux already running")
	}
	// ручной выбор (⇄ /openflux/activate), переживающий рестарт: build
	// стартует линк ТОЛЬКО цели, manualSwitch восстановлен ниже;
	// rollbackNote — событие отката, которое новый адаптер залогирует
	// (снимается здесь, чтобы не зависло при неудачном build'е)
	manualChoice := openfluxManualChoice
	rollbackNote := openfluxManualRollbackNote
	openfluxManualRollbackNote = ""
	openfluxMu.Unlock()
	// build — ДОЛГО (scrypt + GC-очистки, секунды) и БЕЗ openfluxMu:
	// POST-хендлеры (retry/activate/cookies/status) берут его на входе —
	// удержание на время build'а блокировало их до клиентского таймаута
	// («Расширение не отвечает»). Старты practically сериализованы
	// (startTunnel — Swift, restart — openfluxRestartMu); double-check
	// ниже закрывает остаточную гонку.

	a := &openfluxAdapter{
		state:         ofStateStarting,
		stateAt:       time.Now(),
		startedAt:     time.Now(),
		carriers:      make(map[string]*openfluxCarrierStatus),
		carrierKeys:   make(map[string]string),
		secret:        secret,
		profileID:     cfg.ProfileID,
		sharedXray:    sharedXray,
		hasFallback:   hasFallback,
		cfgJSON:       cfgJSON,
		onFail:        onFail,
		onConnectedCB: onConnected,
		stopCh:        make(chan struct{}),
	}
	// персистентные cookies: store рядом с журналом расширения; ошибка
	// загрузки (битый файл) не блокирует старт — store стартует пустым
	cookieStore, err := transport.NewCookieStore(openfluxCookieStoreFile())
	if err != nil {
		cookieStore = nil
	}
	// сидирование cookies из обёртки ( ДО build: jar применяется к raw
	// носителей через UseCookieStore): тот же ключ и санитайз, что у
	// POST /openflux/cookies — значения в лог/статус не попадают
	if cookieStore != nil && len(cfg.Cookies) > 0 {
		specs := openfluxSpecsOf(link)
		keys := make(map[string]string, len(specs))
		for _, sp := range specs {
			keys[sp.Name] = openfluxCarrierKey(sp.Type, sp.URL)
		}
		a.mu.Lock()
		for name, header := range cfg.Cookies {
			jar := parseCookieHeader(header)
			key := keys[name]
			if len(jar) == 0 || key == "" {
				a.openfluxLogLocked("cookies", name, "seed cookies skipped: not parsed or unknown carrier")
				continue
			}
			if err := cookieStore.Save(key, jar); err != nil {
				a.openfluxLogLocked("cookies", name, "seed cookies save failed: "+openfluxSanitize(err.Error(), a.secret))
				continue
			}
			a.openfluxLogLocked("cookies", name, fmt.Sprintf("seed cookies saved (%d cookies)", len(jar)))
		}
		a.mu.Unlock()
	}
	hooks := &openfluxBuildHooks{
		onCarrierStart: a.recordCarrierStart,
		onCaptcha:      a.recordCaptcha,
		onRemoteAuth:   a.recordExitAuth,
		cookieStore:    cookieStore,
		cookieKey:      openfluxCarrierKey,
	}
	a.cookieStore = cookieStore
	// мусор старого поколения (teardown уже синхронно отработал:
	// Session.Stop ждёт свои гороутины, tunnel/socks закрыты) — вернуть ОС
	// ДО build: иначе его heap ложится под scrypt-пиками нового
	openfluxMemCleanup()
	a.logMem("before build")
	inst, err := openfluxBuild(link, hooks, manualChoice)
	if err != nil {
		return "", err
	}
	a.logMem("after build")
	srv, err := startSocks5Server(openfluxBackend{tun: inst.tun}, openfluxDialTimeout)
	if err != nil {
		inst.close()
		return "", fmt.Errorf("listen: %w", err)
	}

	a.inst = inst
	a.srv = srv
	a.socksAddr = srv.addr()
	a.mu.Lock()
	manualApplied := false
	for _, w := range inst.carriers {
		a.carrierOrder = append(a.carrierOrder, w.name)
		a.carrierKeys[w.name] = openfluxCarrierKey(w.typ, w.url)
		c := a.carrierLocked(w.name)
		c.Type, c.Priority, c.URL = w.typ, w.priority, w.url
		// сохранённые cookies носителя (jar из store применён при build)
		if cookieStore != nil && len(cookieStore.Load(a.carrierKeys[w.name])) > 0 {
			c.HasCookies = true
		}
		// липкий ручной выбор восстановлен (цель существует)
		if w.name == manualChoice {
			a.manualSwitch = manualChoice
			manualApplied = true
		}
	}
	a.mu.Unlock()
	if manualChoice != "" && !manualApplied {
		// выбор протух (носителя нет в конфиге) — чистим
		openfluxMu.Lock()
		openfluxManualChoice = ""
		openfluxMu.Unlock()
	}
	a.logf("start", "", "adapter built: %d carriers, socks %s", len(inst.carriers), a.socksAddr)

	if onConnected != nil {
		a.onConnected = func() { onConnected(a, a.socksAddr) }
	}
	// короткая секция установки: двойная проверка + глобальная точка
	openfluxMu.Lock()
	if openfluxA != nil && openfluxA.inst != nil {
		openfluxMu.Unlock()
		srv.stop()
		inst.close()
		return "", errors.New("openflux already running")
	}
	openfluxA = a
	openfluxMu.Unlock()

	// событие отката ручного выбора, пережившее рестарт (см.
	// manualSwitchWatchdog/connectLoop): логируем в живой лог
	if rollbackNote != "" {
		a.logf("carrier", "", "%s", rollbackNote)
	}

	go a.connectLoop(inst)
	go a.watchLoop(inst)
	go a.bringupLoop(inst)
	if manualApplied {
		// страховка ручного переключения (не поднялся / нет трафика)
		go a.manualSwitchWatchdog(inst, manualChoice)
	}

	return a.socksAddr, nil
}

func openfluxStart(cfgJSON string) (string, error) {
	return openfluxStartEx(cfgJSON, nil, nil)
}

func openfluxStop() {
	openfluxMu.Lock()
	a := openfluxA
	// Внутренний рестарт проверяет принадлежность после получения openfluxCoreMu.
	openfluxA = nil
	// стоп пользователем: ручной выбор (если остался) не тянем в
	// следующий старт — он авто
	openfluxManualChoice = ""
	openfluxManualRollbackNote = ""
	openfluxMu.Unlock()
	if a == nil {
		return
	}
	openfluxStopAdapter(a)
}

// openfluxStopAdapter останавливает адаптер; openfluxMu держит ВЫЗЫВАЮЩИЙ
// (или никто — обычный openfluxStop), внутри только a.mu и cleanup.
func openfluxStopAdapter(a *openfluxAdapter) {
	a.mu.Lock()
	if a.stopped {
		a.mu.Unlock()
		return
	}
	a.stopped = true
	a.gen++ // фоновые гороутины этого поколения больше не действуют
	// failed/parked не затираем stopped'ом: причина смерти VPN живёт в статусе
	if a.state != ofStateFailed && a.state != ofStateParked {
		a.setStateLocked(ofStateStopped, "(stopped)")
	} else {
		a.openfluxLogLocked("stop", "", "cleanup after failure")
	}
	close(a.stopCh)
	srv, inst := a.srv, a.inst
	a.srv, a.inst = nil, nil
	a.onConnected = nil
	a.captcha = nil
	a.exitAuth = nil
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

// openfluxStopIfCurrent останавливает адаптер ТОЛЬКО если глобальная точка
// всё ещё он: проверка и остановка — под одним openfluxMu, поэтому старт
// (openfluxStartEx идёт под openfluxMu) не может вклиниться между ними.
// Возвращает false, если поколение уже сменилось.
func openfluxStopIfCurrent(a *openfluxAdapter) bool {
	openfluxMu.Lock()
	defer openfluxMu.Unlock()
	if openfluxA != a {
		return false
	}
	openfluxStopAdapter(a)
	return true
}

// ---- статус/лог/exit-ip JSON ----

// clearLocalCaptchaLocked — локальный носитель поднялся / cookies
// применены: его ЛОКАЛЬНАЯ captcha снята. exitAuth (запрос exit-ноды) НЕ
// трогаем: up нашего носителя не значит, что exit прошёл проверку.
// Вызывающий держит a.mu.
func (a *openfluxAdapter) clearLocalCaptchaLocked(name string) {
	if a.captcha != nil && a.captcha.Carrier == name {
		a.captcha = nil
	}
}

// clearExitAuthLocked — запрос exit-ноды снят: cookies УСПЕШНО переданы
// (OfferCookies) или адаптер остановлен. Подтверждения применения от
// пира нет (v0.17.1: exit применяет CookiesOffer молча; CookiesResponse
// приходит только по CookiesRequest) — успешный offer достаточен.
// Вызывающий держит a.mu.
func (a *openfluxAdapter) clearExitAuthLocked(name string) {
	if a.exitAuth != nil && a.exitAuth.Carrier == name {
		a.exitAuth = nil
	}
}

// setManualSwitchLocked — явное переключение (/activate): цель становится
// активной при live и держится БЕССРОЧНО (липкая): экономика её не трогает,
// failover при моргании лишь временно уводит трафик. Снимается только
// парковкой цели, новым ручным выбором или рестартом адаптера.
// Вызывающий держит a.mu.
func (a *openfluxAdapter) setManualSwitchLocked(name string) {
	a.manualSwitch = name
	a.manualSwitchWasActive = false
	a.manualWarm = ""
}

// setManualWarmLocked — «разбудить в тепло» (⟳ retry из резерва): grace
// БЕЗ переключения активности. Вызывающий держит a.mu.
func (a *openfluxAdapter) setManualWarmLocked(name string) {
	a.manualWarm = name
	a.manualSwitch = ""
	a.manualSwitchWasActive = false
	a.manualGraceUntil = time.Now().Add(openfluxManualGrace)
}

// openfluxReserveReason — причина резерва для статуса: без активного —
// просто «резерв» (не «резерв: активен » с пустыми скобками).
func openfluxReserveReason(active string) string {
	if active == "" {
		return "резерв"
	}
	return "резерв: активен " + active
}

// carrierTypeOf — тип носителя по имени (для UA в captcha-блоке).
func (a *openfluxAdapter) carrierTypeOf(name string) string {
	if c := a.carriers[name]; c != nil {
		return c.Type
	}
	return ""
}

// captchaStatusLocked — captcha-блок статуса: последний notifier-event
// (Manager.SetCaptchaNotifier) ИЛИ, если его нет, вычисленный из носителей
// с errorType captcha/login (в т.ч. parked): пока такой носитель есть,
// кнопка «Пройти проверку» в приложении должна быть видна. URL — из
// конфига носителя, reason — из классификации, time — последнее событие.
// Очищается, когда носитель ожил (watchLoop чистит errorType) или cookies
// применены (submit чистит).
func (a *openfluxAdapter) captchaStatusLocked(sessConnected bool) *openfluxCaptchaStatus {
	// приоритет: запрос ОТ EXIT (cookies нужны ноде, юзер должен их
	// передать) > локальный notifier-event > вычисленный из носителей
	if a.exitAuth != nil {
		st := *a.exitAuth
		// прокси адрес — только при живой сессии (он работает через
		// туннель); snapshot не поднимает прокси и не блокирует
		if sessConnected && a.inst != nil && a.inst.authProxy != nil {
			if addr := a.inst.authProxy.snapshot(); addr != "" {
				st.Proxy = addr
			}
		}
		return &st
	}
	if a.captcha != nil {
		return a.captcha
	}
	for _, name := range a.carrierOrder {
		c := a.carriers[name]
		if c == nil {
			continue
		}
		if c.ErrorType == "captcha" || c.ErrorType == "login" {
			return &openfluxCaptchaStatus{
				Scope:   "local",
				Carrier: name,
				URL:     openfluxSanitize(c.URL, a.secret),
				Reason:  c.ErrorType,
				UA:      openfluxCarrierUA[c.Type],
				Time:    c.Updated,
			}
		}
	}
	return nil
}

// openfluxStatusJSON собирает JSON статуса (redacted). Порядок блокировок:
// данные сессии собираются ДО a.mu.
// openfluxStatus — типизированный снимок статуса адаптера: собирается
// под a.mu, СЕРИАЛИЗУЕТСЯ после разблокировки (Marshal под мьютексом
// держал бы адаптер — и все POST-хендлеры — на время кодирования).
// Формат JSON совместим с прежним (map-версией): Swift парсит по ключам.
type openfluxStatus struct {
	Schema         int                     `json:"schema"`
	State          string                  `json:"state"`
	Memory         openfluxStatusMemory    `json:"memory"`
	Error          string                  `json:"error"`
	StartedAt      time.Time               `json:"startedAt"`
	StateSince     time.Time               `json:"stateSince"`
	Handshake      openfluxStatusHandshake `json:"handshake"`
	Session        *openfluxStatusSession  `json:"session"` // nil → null (нет инстанса)
	Carriers       []openfluxStatusCarrier `json:"carriers"`
	Captcha        *openfluxCaptchaStatus  `json:"captcha"`
	SocksAddr      string                  `json:"socksAddr"`
	LogCursor      int64                   `json:"logCursor"`
	LogDropped     uint64                  `json:"logDropped"`
	ExitIP         openfluxExitIPResult    `json:"exitIP"`
	DocumentStatus openfluxStatusDoc       `json:"documentStatus"`
	Counters       openfluxStatusCounters  `json:"counters"`
}

type openfluxStatusMemory struct {
	HeapAlloc uint64 `json:"heapAlloc"`
	HeapSys   uint64 `json:"heapSys"`
	NumGC     uint32 `json:"numGC"`
	MemLimit  int64  `json:"memLimit"`
}

type openfluxStatusHandshake struct {
	OK bool      `json:"ok"`
	At time.Time `json:"at"`
	MS int64     `json:"ms"`
}

type openfluxStatusSession struct {
	Connected       bool                    `json:"connected"`
	Mode            string                  `json:"mode"`
	ActiveTransport string                  `json:"activeTransport"`
	LiveTransports  []string                `json:"liveTransports"`
	ManualCarrier   string                  `json:"manualCarrier"` // липкий ручной выбор (пусто — нет)
	Stats           openfluxStatusSessStats `json:"stats"`
}

type openfluxStatusSessStats struct {
	BytesSent     uint64 `json:"bytesSent"`
	BytesReceived uint64 `json:"bytesReceived"`
	PacketsSent   uint64 `json:"packetsSent"`
	PacketsRecv   uint64 `json:"packetsRecv"`
	Reconnects    uint64 `json:"reconnects"`
	Connected     bool   `json:"connected"`
}

type openfluxStatusCarrier struct {
	Type        string    `json:"type"`
	Name        string    `json:"name"`
	Priority    int       `json:"priority"`
	State       string    `json:"state"`
	Error       string    `json:"error"`
	ErrorType   string    `json:"errorType,omitempty"` // непустое только: Swift рендерит «error (errorType)»
	DocStatus   string    `json:"docStatus"`
	Attempts    uint64    `json:"attempts"`
	NextRetryAt time.Time `json:"nextRetryAt"`
	HasCookies  bool      `json:"hasCookies"`
	CookiesAt   time.Time `json:"cookiesAt"`
	Updated     time.Time `json:"updated"`
}

type openfluxStatusDoc struct {
	State   string `json:"state"`
	Reason  string `json:"reason"`
	Carrier string `json:"carrier"`
}

type openfluxStatusCounters struct {
	CarrierStarts uint64 `json:"carrierStarts"`
}

func openfluxCurrentAdapter() *openfluxAdapter {
	openfluxMu.Lock()
	defer openfluxMu.Unlock()
	return openfluxA
}

func openfluxStatusJSON() []byte {
	return openfluxCurrentAdapter().statusJSON()
}

func (a *openfluxAdapter) statusJSON() []byte {
	if a == nil {
		return mustJSON(map[string]any{"schema": 1, "state": ofStateStopped, "error": "adapter not started"})
	}

	// данные сессии — вне a.mu
	var sess *openfluxStatusSession
	inst := a.instSnapshot()
	if inst != nil {
		st := inst.sess.Stats()
		sess = &openfluxStatusSession{
			Connected:       inst.sess.IsConnected(),
			Mode:            inst.sess.Mode(),
			ActiveTransport: inst.sess.ActiveTransport(),
			LiveTransports:  inst.sess.LiveTransports(),
			Stats: openfluxStatusSessStats{
				BytesSent:     st.BytesSent,
				BytesReceived: st.BytesReceived,
				PacketsSent:   st.PacketsSent,
				PacketsRecv:   st.PacketsRecv,
				Reconnects:    st.Reconnects,
				Connected:     st.Connected,
			},
		}
	}
	sessConnected := sess != nil && sess.Connected

	// память — вне a.mu (ReadMemStats останавливает мир)
	var ms runtime.MemStats
	runtime.ReadMemStats(&ms)
	mem := openfluxStatusMemory{
		HeapAlloc: ms.HeapAlloc,
		HeapSys:   ms.HeapSys,
		NumGC:     ms.NumGC,
		MemLimit:  coreMemLimitSnapshot(),
	}

	// снимок адаптера — под a.mu; сериализация — после разблокировки
	a.mu.Lock()
	status := openfluxStatus{
		Schema:     1,
		State:      a.state,
		Memory:     mem,
		StartedAt:  a.startedAt,
		StateSince: a.stateAt,
		Handshake: openfluxStatusHandshake{
			OK: a.handshakeOK,
			At: a.handshakeAt,
			MS: a.handshakeDur.Milliseconds(),
		},
		Session:   sess,
		SocksAddr: a.socksAddr,
		ExitIP:    a.exitIP,
	}
	status.Error = a.startErr
	// липкий ручной выбор (/openflux/activate) — в блок session: бейдж
	// «выбран вручную» в UI (пусто — выбора нет)
	if status.Session != nil {
		status.Session.ManualCarrier = a.manualSwitch
	}
	status.Carriers = make([]openfluxStatusCarrier, 0, len(a.carrierOrder))
	docWorst, docReason, docCarrier := ofDocOK, "", ""
	for _, name := range a.carrierOrder {
		c := a.carriers[name]
		if c == nil {
			continue
		}
		entry := openfluxStatusCarrier{
			Type: c.Type, Name: c.Name, Priority: c.Priority,
			State: c.State, Error: c.Error, ErrorType: c.ErrorType,
			DocStatus: c.DocStatus, Attempts: c.Attempts,
			NextRetryAt: c.NextRetryAt, HasCookies: c.HasCookies,
			CookiesAt: c.CookiesAt, Updated: c.Updated,
		}
		// Носитель с state=up («работает») не показывает ошибку — В ТОМ
		// ЖЕ признаке, которым выставлен state (единый источник, не
		// отдельный liveness-снимок: flappy-носитель — тик видел up —
		// не покажет «работает»+красное). Причина остаётся в c.LastError
		// для /activate-таймаута. Парковка/резерв не маскируются: их
		// причина — часть статуса.
		if entry.State == ofCarrierUp {
			entry.DocStatus, entry.Error, entry.ErrorType = ofDocOK, "", ""
		}
		status.Carriers = append(status.Carriers, entry)
		// worst-статус документа: captcha > login > unavailable > unknown > ok
		if entry.DocStatus != ofDocOK && (docWorst == ofDocOK || docRank(entry.DocStatus) > docRank(docWorst)) {
			docWorst, docReason, docCarrier = entry.DocStatus, entry.Error, entry.Name
		}
	}
	status.Captcha = a.captchaStatusLocked(sessConnected)
	status.LogCursor = a.logCursor
	status.LogDropped = a.logDropped
	status.DocumentStatus = openfluxStatusDoc{State: docWorst, Reason: docReason, Carrier: docCarrier}
	status.Counters = openfluxStatusCounters{CarrierStarts: a.carrierStarts}
	a.mu.Unlock()

	return mustJSON(status)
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
	return openfluxCurrentAdapter().logJSON(since)
}

func (a *openfluxAdapter) logJSON(since int64) []byte {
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

// openfluxExitIPTargets — цели запроса exit-IP с фолбэком: успех = первый
// валидный IP в теле (openfluxExtractIP), ~8 с на цель. Формат
// "host:port[/path]". Первыми — plain-text сервисы (по данным с
// устройства нода достаёт не всё: api.ipify/ifconfig.me/amazonaws —
// i/o timeout, ipecho.net отвечает HTML). Переопределяется в тестах.
var openfluxExitIPTargets = []string{
	"icanhazip.com:80",
	"ifconfig.io:80/ip",
	"api.2ip.io:80",
	"ipecho.net:80/plain",
	"api.ipify.org:80",
	"ifconfig.me:80",
	"checkip.amazonaws.com:80",
}

// openfluxRegistryNewFn — шов фабрики транспортов (registry.New):
// тесты подменяют для проверки аргументов активации ленивых резервов.
var openfluxRegistryNewFn = registry.New

// openfluxCarrierUA — User-Agent, с которым их транспорт ходит в
// docs.yandex.ru / boards (кука SmartCaptcha привязана к UA: WebView
// должен открыть страницу капчи с ТЕМ ЖЕ UA, иначе кука не примется).
// Значения — константы их v0.17.1 (transport/yandex: volgaUserAgent,
// boardsUA).
var openfluxCarrierUA = map[string]string{
	"vyandex": "Mozilla/5.0 (Macintosh; Intel Mac OS X 10.15; rv:153.0) Gecko/20100101 Firefox/153.0",
	"yandex":  "Mozilla/5.0 (Macintosh; Intel Mac OS X 10.15; rv:153.0) Gecko/20100101 Firefox/153.0",
	"boards":  "Mozilla/5.0 (Linux; Android 15; Pixel 9) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/153.0.0.0 Mobile Safari/537.36",
}

// openfluxAuthProxyPortLo/Hi — локальные TCP-порты side-стека remote-auth
// (как их auth_proxy.go: ниже ephemeral-диапазона gVisor 16000+, не
// пересекаются с главным клиентским стеком туннеля).
const (
	openfluxAuthProxyPortLo = 12000
	openfluxAuthProxyPortHi = 12999
)

// openfluxAuthProxy — ленивый HTTP-прокси для remote-auth (как их
// remoteAuthProxy): WebView открывает страницу проверки ЧЕРЕЗ этот прокси
// — соединения идут side-стеком через туннель и выходят с адреса EXIT
// (куки Яндекса привязаны к IP: с IP телефона они не подходят ноде).
// Прокси — plain HTTP (CONNECT + absolute-URI), loopback-only, живёт пока
// жив адаптер.
type openfluxAuthProxy struct {
	demux *transport.PortDemux

	once sync.Once
	mu   sync.Mutex
	addr string
	err  error
	ln   net.Listener
	side *tunnel.TCPTunnel
}

// start — однократный подъём (side-стек на портах [lo,hi] demux'а +
// HTTP-прокси на loopback). Повторные вызовы возвращают тот же адрес.
func (p *openfluxAuthProxy) start() (string, error) {
	p.once.Do(func() {
		side, err := tunnel.NewSideTunnel(p.demux.Side(), openfluxAuthProxyPortLo, openfluxAuthProxyPortHi)
		if err != nil {
			p.err = err
			return
		}
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			side.Close()
			p.err = err
			return
		}
		p.mu.Lock()
		p.side, p.ln = side, ln
		p.addr = ln.Addr().String()
		p.mu.Unlock()
		addr := ln.Addr().String()
		utils.Debugf("[OPENFLUX] remote auth proxy on %s", addr)
		utils.SafeGo("openflux-auth-proxy", func() {
			_ = tunnel.ServeHTTPProxy(ln, side.DialTCP)
		})
	})
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.addr, p.err
}

// snapshot — адрес без подъёма (для статуса: не блокирует).
func (p *openfluxAuthProxy) snapshot() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.addr
}

// close гасит прокси (listener + side-стек). Идемпотентен.
func (p *openfluxAuthProxy) close() {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.ln != nil {
		_ = p.ln.Close()
		p.ln = nil
	}
	if p.side != nil {
		p.side.Close()
		p.side = nil
	}
	p.addr = ""
}

// openfluxIPCandidateRE — кандидаты IP в тексте ответа (IPv4/IPv6:
// цифры, точки, двоеточия, hex); валидация — net.ParseIP.
var openfluxIPCandidateRE = regexp.MustCompile(`[0-9A-Fa-f.:]{2,45}`)

// openfluxExtractIP — первый валидный IP в теле (HTML/текст/мусор):
// ipecho.net отдаёт 2+ КиБ HTML с IP внутри, старый построчный парсер
// его не видел.
func openfluxExtractIP(body string) (string, bool) {
	for _, m := range openfluxIPCandidateRE.FindAllString(body, -1) {
		if net.ParseIP(m) != nil {
			return m, true
		}
	}
	return "", false
}

// splitTarget разбирает "host:port[/path]".
func splitTarget(target string) (host string, port int, path string, err error) {
	path = "/"
	if i := strings.Index(target, "/"); i >= 0 {
		path = target[i:]
		target = target[:i]
	}
	host, portStr, err := net.SplitHostPort(target)
	if err != nil {
		return "", 0, "", err
	}
	port, err = strconv.Atoi(portStr)
	if err != nil || port < 1 || port > 65535 {
		return "", 0, "", fmt.Errorf("bad target %q", target)
	}
	return host, port, path, nil
}

// openfluxExitIPTimeout — бюджет на цель. Var — для тестов.
var openfluxExitIPTimeout = 8 * time.Second

// openfluxExitIPFetch — последовательный перебор целей через SOCKS
// адаптера; возвращает IP и сработавшую цель.
func openfluxExitIPFetch(socksAddr string) (string, string, error) {
	var errs []string
	for _, tgt := range openfluxExitIPTargets {
		ip, err := openfluxSocksGetIP(socksAddr, tgt, openfluxExitIPTimeout) // target вида host:port[/path]
		if err == nil {
			return ip, tgt, nil
		}
		errs = append(errs, tgt+": "+err.Error())
	}
	return "", "", errors.New(strings.Join(errs, "; "))
}

// openfluxExitIPRefresh запускает асинхронный запрос exit-IP ЧЕРЕЗ адаптер
// (SOCKS5-фронтенд → gVisor → сессия), не системным http напрямую.
func openfluxExitIPRefresh() {
	openfluxCurrentAdapter().refreshExitIP()
}

func (a *openfluxAdapter) refreshExitIP() {
	if a == nil {
		return
	}
	a.mu.Lock()
	if a.exitIPBusy || a.stopped || a.inst == nil {
		// после stop новый замер не запускаем
		a.mu.Unlock()
		return
	}
	addr := a.socksAddr
	gen := a.gen
	a.exitIPBusy = true
	a.exitIP.InProgress = true
	a.mu.Unlock()

	go func() {
		ip, target, err := openfluxExitIPFetch(addr)
		a.mu.Lock()
		defer a.mu.Unlock()
		if a.gen != gen || a.stopped {
			// остановлено во время замера: результат неактуален, кэш не
			// трогаем (сокеты замера умрут вместе с SOCKS-листенером
			// адаптера, перебор целей дотухнет по своему бюджету)
			return
		}
		a.exitIPBusy = false
		a.exitIP.InProgress = false
		a.exitIP.Time = time.Now()
		if err != nil {
			a.exitIP.Error = openfluxSanitize(err.Error(), a.secret)
			a.exitIP.IP = ""
			a.exitIP.Target = ""
			a.openfluxLogLocked("exit-ip", "", "refresh failed: "+a.exitIP.Error)
			return
		}
		a.exitIP.IP = ip
		a.exitIP.Target = target
		a.exitIP.Error = ""
		a.openfluxLogLocked("exit-ip", "", "exit ip: "+ip+" ("+target+")")
	}()
}

// openfluxAuthProxyAddr — адрес remote-auth HTTP-прокси (лениво поднимает;
// работает через туннель — имеет смысл при живой сессии). Пустая строка
// и ошибка — когда поднимать нечего.
func openfluxAuthProxyAddr() (string, error) {
	return openfluxCurrentAdapter().authProxyAddr()
}

func (a *openfluxAdapter) authProxyAddr() (string, error) {
	if a == nil {
		return "", errors.New("adapter not running")
	}
	inst := a.instSnapshot()
	if inst == nil || inst.authProxy == nil {
		return "", errors.New("adapter not running")
	}
	a.mu.Lock()
	connected := a.handshakeOK && a.state != ofStateStopped && a.state != ofStateFailed
	a.mu.Unlock()
	if !connected {
		return "", errors.New("session not connected")
	}
	return inst.authProxy.start()
}

// openfluxExitIPJSON — кэшированный результат {ip,time,error,inProgress}.
func openfluxExitIPJSON() []byte {
	return openfluxCurrentAdapter().exitIPJSON()
}

func (a *openfluxAdapter) exitIPJSON() []byte {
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
	host, port, path, err := splitTarget(target)
	if err != nil {
		return "", err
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

	httpReq := "GET " + path + " HTTP/1.1\r\nHost: " + host + "\r\nUser-Agent: curl/8\r\nConnection: close\r\n\r\n"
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
	if ip, ok := openfluxExtractIP(body); ok {
		return ip, nil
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
	Routing  json.RawMessage `json:"kagiRouting"`
	OpenFlux json.RawMessage `json:"openflux"`
	Remarks  string          `json:"remarks"`
}

// startOpenFluxTunnel поднимает openflux-адаптер (локальный SOCKS5) и
// ВОЗВРАЩАЕТ успех сразу после listener'а: Xray с TUN-инбаундом стартует
// ОТЛОЖЕННО, из фоновой гороутины, ПОСЛЕ перехода сессии в connected —
// scrypt-пик хендшейка (32 МиБ транзитно) не должен складываться с памятью
// уже поднятого Xray (jetsam в Network Extension). TUN-fd из setTunFd живёт,
// пока живо расширение, отложенный старт его подхватывает. Состояния — в
// /openflux/status: connecting до фактического старта Xray. На iOS
// PacketTunnel отслеживает готовность и повторяет запуск при ошибке.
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
			*errOut = C.CString(panicErr(r))
			ret = nil
		}
		if ret == nil {
			openfluxRestoreMemLimit()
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

	var onFail func()
	if runtime.GOOS != "ios" {
		onFail = stopXray
	}
	_, err := openfluxStartEx(string(w.OpenFlux), onFail, func(a *openfluxAdapter, socksAddr string) {
		openfluxStartXrayWithRouting(a, socksAddr, w.Routing)
	})
	if err != nil {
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

// openfluxRecoveryState reports failure (-1), handshake in progress (0), or
// a usable/parked tunnel (1). Parked authorization needs the app to stay available.
//
//export openfluxRecoveryState
func openfluxRecoveryState() C.int {
	openfluxRestartMu.Lock()
	restarting := openfluxRestartInFlight
	openfluxRestartMu.Unlock()
	if restarting {
		return 0
	}
	a := openfluxCurrentAdapter()
	if a == nil {
		return -1
	}
	a.mu.Lock()
	state, hasFallback, restart := a.state, a.hasFallback, a.sharedRestartRequested
	inst := a.inst
	needsAuth := a.captcha != nil || a.exitAuth != nil
	a.mu.Unlock()
	if restart {
		return -1
	}
	if state == ofStateParked || (hasFallback && xrayRunning() == 1) {
		return 1
	}
	switch state {
	case ofStateFailed, ofStateStopped:
		return -1
	case ofStateConnected, ofStateDegraded:
		if inst != nil && inst.sess.IsConnected() {
			return xrayRunning()
		}
		if needsAuth {
			return 1
		}
		return 0
	default:
		return 0
	}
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
	openfluxCoreMu.Lock()
	defer openfluxCoreMu.Unlock()
	openfluxStop()
}
