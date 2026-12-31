@preconcurrency import Network
@preconcurrency import NetworkExtension
import SwiftUI
import TunnelCore
import UniformTypeIdentifiers
import VisionKit
import CryptoKit
import GeoDataShared

@main struct KagiApp: App {
    /// AppDelegate ради quick actions: перехват холодного старта и
    /// QuickActionSceneDelegate для тёплых (см. QuickActions.swift)
    @UIApplicationDelegateAdaptor(AppDelegate.self) private var appDelegate

    var body: some Scene {
        WindowGroup {
            RootView()
        }
    }
}

// MARK: - Модель

/// Хост подписки для заголовков/карточек
func hostOf(_ url: String) -> String {
    URL(string: url)?.host ?? url
}

func statusText(_ s: NEVPNStatus) -> String {
    switch s {
    case .invalid: return "Недоступно"
    case .disconnected: return "Отключено"
    case .connecting: return "Подключение…"
    case .connected: return "Подключено"
    case .reasserting: return "Восстановление…"
    case .disconnecting: return "Отключение…"
    @unknown default: return "unknown (\(s.rawValue))"
    }
}

struct ServerItem: Identifiable {
    let id: UUID
    let subID: UUID
    let name: String
    let configJSON: String
    let desc: String?

    /// Протокол для бейджа: тип обёртки, S3 или протокол первого прокси.
    var protocolName: String {
        guard let root = (try? JSONSerialization.jsonObject(with: Data(configJSON.utf8))) as? [String: Any]
        else { return "xray" }
        if let type = ShareLinkParser.wrapperType(in: root) { return type }
        if ShareLinkParser.fedarishaOutbound(of: root) != nil { return "s3" }
        guard let outbound = ShareLinkParser.firstProxyOutbound(in: root) else { return "xray" }
        let proto = ShareLinkParser.outboundProtocol(outbound)
        return proto == "hysteria" || proto == "hysteria2" ? "hy2" : proto
    }
}

struct UnsafeBox<T>: @unchecked Sendable {
    let value: T
}

/// Состояние TCPing-замера: однократный resume continuation + точка отсчёта RTT.
/// @unchecked Sendable: все изменения — на одной очереди (queue),
/// continuation resume'ится ровно один раз (guard `resumed`).
private final class TcpPingState: @unchecked Sendable {
    var resumed = false
    let start = Date()
    var continuation: CheckedContinuation<(Int, String?), Never>?
}

/// Ошибка загрузки подписки
struct FetchError: Error {
    let message: String
}

@MainActor final class VM: ObservableObject {
    /// Псевдо-сервер «Авто»: автовыбор сервера балансиром Xray внутри туннеля
    static let autoServerID = UUID(uuidString: "00000000-0000-0000-0000-0000000000A0")!

    /// Специальная подписка «Вручную»: серверы, добавленные вручную (share-ссылки, JSON)
    static let manualSubID = UUID(uuidString: "00000000-0000-0000-0000-0000000000B0")!

    @Published var vpnStatus: NEVPNStatus = .invalid
    /// Момент последнего перехода в .connected (таймер сессии на главной;
    /// при запуске приложения с уже поднятым туннелем — приблизительно)
    @Published private(set) var connectedAt: Date?
    /// Выбранная вкладка TabView (RootView) — свитч из карточек Home
    @Published var selectedTab = 0
    /// Выбор расходится с работающим конфигом (смена сервера на лету):
    /// флаг внутренний — при connected инициирует автоматический реконнект
    @Published var pendingReconnect = false
    /// id сервера, чей конфиг реально работает в туннеле; nil — туннель не поднят/не наш
    @Published private(set) var activeServerID: UUID?
    @Published private(set) var activeOpenFluxServerID: UUID?
    private var activeAutoSubID: UUID?
    @Published private var autoPreferences: [UUID: AutoPreferences] = [:] {
        didSet {
            UserDefaults.standard.set(try? JSONEncoder().encode(autoPreferences), forKey: "autoPreferences")
        }
    }
    /// Армер автоперезапуска: ставится только в reconnect(), ждёт .disconnected
    @Published private var restartAfterStop = false
    @Published var subs: [Subscription] = [] {
        didSet { saveSubs() }
    }
    @Published var selectedID: UUID?
    /// Активная подписка (Home / ServerPickerView); nil — все серверы
    @Published var activeSubID: UUID?
    @Published var addingSub = false
    /// Sheet выбора сервера поверх HomeView: карточка «Сервер» на главной
    /// и quick action «Выбрать сервер». Поднят в VM, потому что quick
    /// action приходит в RootView, а sheet привязан к HomeView
    @Published var showServerPicker = false
    @Published var refreshingSubID: UUID?
    @Published var errorText: String?
    /// Результаты ping-check: serverID -> миллисекунды, -1 = ошибка
    @Published var pings: [UUID: Int] = [:]
    /// Тексты ошибок ping-check для серверов с ms == -1
    @Published var pingErrors: [UUID: String] = [:]
    /// Ошибки обновления подписок: subID -> человекочитаемый текст.
    /// Подписка и её серверы при любой ошибке остаются как были
    @Published var subErrors: [UUID: String] = [:]
    @Published private(set) var subChanges: [UUID: SubscriptionChanges] = [:]
    @Published private var pendingSubUpdates: [UUID: UUID] = [:]
    @Published var pinging = false
    /// Серверы, для которых сейчас идёт одиночный пинг (pingServer)
    @Published var pingingIDs: Set<UUID> = []
    /// Свёрнутые секции подписок (ServersView); по умолчанию все развёрнуты
    @Published var collapsedSubs: Set<UUID> {
        didSet { saveCollapsedSubs() }
    }
    @Published var pingTestURL: String {
        didSet { UserDefaults.standard.set(pingTestURL, forKey: "pingTestURL") }
    }
    /// Режим проверки задержки: "core" (через ядро, точный) | "tcp" (TCPing, быстрый)
    @Published var pingMode: String {
        didSet { UserDefaults.standard.set(pingMode, forKey: "pingMode") }
    }
    /// Автообновление подписок при открытии приложения (сценарий .active)
    @Published var autoUpdateSubs: Bool {
        didSet { UserDefaults.standard.set(autoUpdateSubs, forKey: "autoUpdateSubs") }
    }
    /// Отправлять X-HWID/X-Device-* панелям: нужен для лимита устройств
    /// (Remnawave HWID), но такие панели могут скрывать описания хостов.
    /// Дефолт — выкл
    @Published var sendHWID: Bool {
        didSet { UserDefaults.standard.set(sendHWID, forKey: "sendHWID") }
    }
    /// User-Agent запроса подписки: панели отдают формат по UA (Happ —
    /// полный XRAY_JSON с описаниями). Дефолт «Happ/1.0»
    @Published var subUserAgent: String {
        didSet { UserDefaults.standard.set(subUserAgent, forKey: "subUserAgent") }
    }
    /// Маршрутизация/DNS (panel | globalProxy | ruDirect | ruProxy)
    @Published var routingDNS: RoutingDNSSettings {
        didSet { routingDNS.save() }
    }
    /// Геобазы Xray (geoip.dat / geosite.dat) — App Group
    @Published var geo = GeoDataManager()
    /// Системное автоподнятие туннеля (NEOnDemandRuleConnect)
    @Published var autoReconnect: Bool {
        didSet {
            UserDefaults.standard.set(autoReconnect, forKey: "autoReconnect")
            guard let mgr = manager else { return }
            mgr.isOnDemandEnabled = autoReconnect
            mgr.onDemandRules = autoReconnect ? [NEOnDemandRuleConnect()] : nil
            mgr.saveToPreferences { [weak self] error in
                Task { @MainActor in
                    if let error {
                        self?.errorText = "save error: \(error.localizedDescription)"
                    }
                }
            }
        }
    }

    private var manager: NETunnelProviderManager?
    /// Ожидание первичного loadManager() из init(): quick actions при
    /// холодном старте приходят раньше его асинхронного completion —
    /// без ожидания stopTunnel молча вышел бы по guard let mgr
    private var managerLoadWaiters: [CheckedContinuation<Void, Never>] = []
    private var managerLoadDone = false
    private var pingGeneration = 0
    /// Поколение асинхронного запуска: completion устаревшего старта игнорируется
    private var startGeneration = 0
    /// Идёт асинхронный save/load/start — повторный вход в start запрещён
    private(set) var starting = false
    /// Конфиг выбранного сервера отредактирован (updateS3Server) во время
    /// идущего старта. Старт собран из старого json, а его completion
    /// выставляет pendingReconnect = selectedID != serverID — правка при
    /// неизменном id этой проверкой не видна, поэтому помечается отдельно.
    /// Учитывается в completion старта; снимается в начале следующего start()
    /// (старт, начавшийся после правки, строит конфиг из нового json и
    /// считается свежим — вечного pendingReconnect не возникает).
    private var editedDuringStart = false
    /// Polling капчи OpenFlux для локальных уведомлений (пока приложение живо)
    private var captchaPollTask: Task<Void, Never>?
    private var captchaBGTask = UIBackgroundTaskIdentifier.invalid
    /// captcha.time последнего увиденного события ("" — captcha нет)
    private var lastCaptchaTime = ""

    /// Плоский список серверов из всех подписок (ping, сортировка, валидация выбора)
    var servers: [ServerItem] {
        subs.flatMap { sub in
            sub.servers.map {
                ServerItem(id: $0.id, subID: sub.id, name: $0.name, configJSON: $0.json, desc: $0.desc)
            }
        }
    }

    /// Серверы активной подписки (Home / ServerPickerView);
    /// если активной нет — все серверы (fallback для старых данных)
    var activeServers: [ServerItem] {
        guard let id = activeSubID, let sub = subs.first(where: { $0.id == id }) else {
            return servers
        }
        return sub.servers.map {
            ServerItem(id: $0.id, subID: sub.id, name: $0.name, configJSON: $0.json, desc: $0.desc)
        }
    }

    var selectedServer: ServerItem? {
        servers.first { $0.id == selectedID }
    }

    /// Псевдо-сервер «Авто»: nil, если нет ни одного сервера активной подписки
    var autoServer: ServerItem? {
        guard !activeServers.isEmpty else { return nil }
        let subID = activeSubID ?? subs.first?.id ?? UUID()
        return ServerItem(
            id: Self.autoServerID,
            subID: subID,
            name: "Авто",
            configJSON: "",
            desc: "серверов в подписке: \(activeServers.count)"
        )
    }

    var isAutoSelected: Bool { selectedID == Self.autoServerID }

    var isConnected: Bool { vpnStatus == .connected }
    var isTransitioning: Bool {
        vpnStatus == .connecting || vpnStatus == .disconnecting || vpnStatus == .reasserting
    }

    init() {
        pingTestURL = UserDefaults.standard.string(forKey: "pingTestURL")
            ?? "https://www.gstatic.com/generate_204"
        let savedMode = UserDefaults.standard.string(forKey: "pingMode")
        pingMode = savedMode == "tcp" ? "tcp" : "core"
        autoReconnect = UserDefaults.standard.bool(forKey: "autoReconnect")
        autoUpdateSubs = UserDefaults.standard.object(forKey: "autoUpdateSubs") as? Bool ?? true
        sendHWID = UserDefaults.standard.bool(forKey: "sendHWID")
        subUserAgent = UserDefaults.standard.string(forKey: "subUserAgent") ?? "Happ/1.0"
        routingDNS = RoutingDNSSettings.load()
        if let data = UserDefaults.standard.data(forKey: "autoPreferences"),
           let saved = try? JSONDecoder().decode([UUID: AutoPreferences].self, from: data) {
            autoPreferences = saved
        }
        let legacyKeys = ["servers", "subURL", "subTitle", "subInfo"]
        var legacyMigrated = false
        if let data = UserDefaults.standard.data(forKey: "subscriptions") {
            if let saved = try? JSONDecoder().decode([Subscription].self, from: data) {
                subs = saved
                for key in legacyKeys {
                    UserDefaults.standard.removeObject(forKey: key)
                }
            }
            // Декодирование не удалось: ничего не перезаписываем и не удаляем
        } else {
            // Ключа нет: миграция legacy "servers" -> одна подписка
            if let data = UserDefaults.standard.data(forKey: "servers"),
               let saved = try? JSONDecoder().decode([SavedServer].self, from: data)
            {
                subs = [Subscription(
                    id: UUID(),
                    url: UserDefaults.standard.string(forKey: "subURL") ?? "",
                    title: UserDefaults.standard.string(forKey: "subTitle") ?? "",
                    info: UserDefaults.standard.string(forKey: "subInfo") ?? "",
                    announce: "",
                    checkURL: "",
                    lastUpdated: nil,
                    updateIntervalHours: 0,
                    servers: saved
                )]
                legacyMigrated = true
                for key in legacyKeys {
                    UserDefaults.standard.removeObject(forKey: key)
                }
            }
        }
        collapsedSubs = Set(
            (UserDefaults.standard.array(forKey: "collapsedSubs") as? [String] ?? [])
                .compactMap { UUID(uuidString: $0) }
        )
        if legacyMigrated {
            saveSubs()
        }
        let activeID = UserDefaults.standard.string(forKey: "activeSubID")
            .flatMap { UUID(uuidString: $0) }
        if let id = activeID, subs.contains(where: { $0.id == id }) {
            activeSubID = id
        } else {
            activeSubID = subs.first?.id
        }
        // «Авто» валиден, пока есть серверы; реальный сервер — пока он существует
        let autoValid = !activeServers.isEmpty
        if let selString = UserDefaults.standard.string(forKey: "selectedServerID"),
           let selID = UUID(uuidString: selString),
           (selID == Self.autoServerID && autoValid) || servers.contains(where: { $0.id == selID })
        {
            selectedID = selID
        } else if let savedSel = UserDefaults.standard.string(forKey: "selectedServer"),
                  let item = servers.first(where: { $0.name == savedSel })
        {
            setSelected(item.id)
        } else {
            setSelected(servers.first?.id)
        }
        // id сервера работающего (последнего запущенного) конфига — переживает перезапуск приложения
        activeServerID = UserDefaults.standard.string(forKey: "activeServerID")
            .flatMap { UUID(uuidString: $0) }
        activeAutoSubID = UserDefaults.standard.string(forKey: "activeAutoSubID")
            .flatMap { UUID(uuidString: $0) }
        activeOpenFluxServerID = UserDefaults.standard.string(forKey: "activeOpenFluxServerID")
            .flatMap { UUID(uuidString: $0) }
        NotificationCenter.default.addObserver(
            forName: .NEVPNStatusDidChange, object: nil, queue: .main
        ) { [weak self] _ in
            Task { @MainActor in self?.refresh() }
        }
        loadManager()
    }

    func refresh() {
        if let mgr = manager {
            vpnStatus = mgr.connection.status
        }
        if vpnStatus == .connected {
            if connectedAt == nil { connectedAt = Date() }
            // Конфиг в туннеле отстал от выбора (смена сервера во время
            // старта/переходных состояний) — доводим до выбранного
            if pendingReconnect, !starting {
                reconnect()
            }
        } else if vpnStatus == .invalid || vpnStatus == .disconnected {
            connectedAt = nil
        }
        if vpnStatus == .disconnected, restartAfterStop {
            restartAfterStop = false
            start()
        }
        syncCaptchaPolling()
    }

    // MARK: Уведомления о капче OpenFlux

    /// Polling статуса OpenFlux для детекта captcha-событий. Best-effort:
    /// работает, пока приложение живо (foreground или удерживается
    /// background-task); когда приложение приостановлено/выгружено системой,
    /// polling не идёт и уведомление не придёт.
    private func syncCaptchaPolling() {
        let shouldPoll = isConnected || isTransitioning
        if shouldPoll {
            guard captchaPollTask == nil else { return }
            captchaPollTask = Task { [weak self] in
                await self?.captchaPollLoop()
            }
        } else if let task = captchaPollTask {
            task.cancel()
            captchaPollTask = nil
            endCaptchaBGTask()
            lastCaptchaTime = ""
        }
    }

    private func captchaPollLoop() async {
        beginCaptchaBGTask()
        defer { endCaptchaBGTask() }
        while !Task.isCancelled {
            let captcha = await OpenFluxStatusClient.status()?.captcha
            if let time = captcha?.time, !time.isEmpty, time != lastCaptchaTime {
                lastCaptchaTime = time
                OpenFluxNotifications.notifyCaptcha(time: time)
            } else if captcha == nil {
                lastCaptchaTime = ""
            }
            try? await Task.sleep(nanoseconds: 4_000_000_000)
        }
    }

    /// Удержание polling в фоне несколько секунд (переход в background):
    /// доставить уведомление о капче, если событие случилось прямо сейчас
    private func beginCaptchaBGTask() {
        guard captchaBGTask == .invalid else { return }
        captchaBGTask = UIApplication.shared.beginBackgroundTask { [weak self] in
            self?.endCaptchaBGTask()
        }
    }

    private func endCaptchaBGTask() {
        guard captchaBGTask != .invalid else { return }
        UIApplication.shared.endBackgroundTask(captchaBGTask)
        captchaBGTask = .invalid
    }

    func loadManager() {
        NETunnelProviderManager.loadAllFromPreferences { [weak self] managers, error in
            let box = UnsafeBox(value: managers?.first)
            let errText = error?.localizedDescription
            Task { @MainActor in
                guard let self else { return }
                if let errText {
                    self.errorText = "load error: \(errText)"
                } else {
                    self.manager = box.value
                    self.refresh()
                }
                // Quick actions больше не ждут первичную загрузку — независимо
                // от исхода (после refresh() статус VPN актуален; при ошибке
                // toggle уйдёт в start(), который создаст менеджера сам).
                // Waiters резюмятся только здесь — повторный вызов не нужен
                self.managerLoadDone = true
                let waiters = self.managerLoadWaiters
                self.managerLoadWaiters = []
                waiters.forEach { $0.resume() }
            }
        }
    }

    /// Ждёт завершения первичного loadManager() из init(). Вызывается из
    /// обработки quick actions перед toggle()/reconnect(): на холодном
    /// старте событие приходит до асинхронного completion загрузки, и без
    /// ожидания stopTunnel молча вышел бы по guard let mgr. После
    /// загрузки возвращается сразу.
    func awaitManagerLoaded() async {
        guard !managerLoadDone else { return }
        await withCheckedContinuation { continuation in
            managerLoadWaiters.append(continuation)
        }
    }

    // MARK: Подписки

    private func saveSubs() {
        if let data = try? JSONEncoder().encode(subs) {
            UserDefaults.standard.set(data, forKey: "subscriptions")
        }
    }

    private func saveCollapsedSubs() {
        UserDefaults.standard.set(collapsedSubs.map(\.uuidString), forKey: "collapsedSubs")
    }

    func addSubscription(url rawURL: String) -> Bool {
        guard !addingSub else { return false }
        let url = rawURL.trimmingCharacters(in: .whitespacesAndNewlines)
        guard let normalized = Self.normalizedSubURL(url) else {
            errorText = "Некорректный URL подписки"
            return false
        }
        guard !subs.contains(where: { Self.normalizedSubURL($0.url) == normalized }) else {
            errorText = "Подписка уже добавлена"
            return false
        }
        addingSub = true
        errorText = nil
        Task {
            defer { self.addingSub = false }
            let result = await self.fetchSubscriptionData(url: url)
            switch result {
            case .failure(let error):
                self.errorText = error.message
            case .success(let headers, let data):
                let items = await Self.parseSubscriptionDataAsync(data)
                guard !items.isEmpty else {
                    self.errorText = "Неизвестный формат подписки"
                    return
                }
                let sub = Subscription(
                    id: UUID(),
                    url: url,
                    title: headers.title,
                    info: headers.info,
                    announce: headers.announce,
                    checkURL: headers.checkURL,
                    lastUpdated: Date(),
                    updateIntervalHours: Self.subscriptionIntervalHours(headers.updateIntervalHours),
                    trafficUsed: Self.trafficField(headers.trafficUsed),
                    trafficTotal: Self.trafficField(headers.trafficTotal),
                    expireAt: Self.expireField(headers.trafficExpire),
                    servers: items
                )
                self.subs.append(sub)
                self.clearPings()
                if self.activeSubID == nil {
                    // Первая подписка — сразу активная
                    self.setActiveSub(sub.id)
                }
                // Пользователь явно добавляет свежий набор — сразу выбираем «Авто» поверх новой подписки
                self.setSelected(Self.autoServerID)
            }
        }
        return true
    }

    // MARK: Ручное добавление (подписка «Вручную»)

    /// Подписка «Вручную» — контейнер для серверов, добавленных вручную.
    /// Создаётся при первом обращении; возвращает её индекс в subs.
    func ensureManualSub() -> Int {
        if let index = subs.firstIndex(where: { $0.id == Self.manualSubID }) {
            return index
        }
        let sub = Subscription(
            id: Self.manualSubID,
            url: "",
            title: "Вручную",
            info: "",
            announce: "",
            checkURL: "",
            lastUpdated: nil,
            updateIntervalHours: 0,
            servers: []
        )
        subs.append(sub)
        return subs.count - 1
    }

    /// Одиночная share-ссылка (vless://, trojan://, ss://, vmess://, hysteria2://, hy2://,
    /// naive+https://, naive://, mieru://, mierus://, vpn://, openflux://) -> сервер в подписке
    /// «Вручную». false + errorText — ссылка не распознана.
    func addServerFromLink(_ link: String) -> Bool {
        guard let server = Self.makeSavedServerFromShareLink(link) else {
            errorText = "Не удалось распознать ссылку"
            return false
        }
        let index = ensureManualSub()
        subs[index].servers.append(server)
        validateSelection()
        return true
    }

    /// JSON-конфиг Xray: одиночный объект или массив объектов.
    /// Все конфиги валидируются до добавления (без частичного состояния).
    func addServerFromJSON(_ text: String) -> Bool {
        guard let data = text.data(using: .utf8) else {
            errorText = "Невалидный JSON"
            return false
        }
        let trimmed = text.trimmingCharacters(in: .whitespacesAndNewlines)
        let configs: [[String: Any]]
        if trimmed.hasPrefix("["),
           let array = try? JSONSerialization.jsonObject(with: data) as? [[String: Any]],
           !array.isEmpty
        {
            configs = array
        } else if trimmed.hasPrefix("{"),
                  let object = try? JSONSerialization.jsonObject(with: data) as? [String: Any]
        {
            configs = [object]
        } else {
            errorText = "Невалидный JSON: ожидается объект или массив объектов"
            return false
        }
        // Валидация: у каждого конфига должен быть реальный outbound (не
        // freedom/blackhole); fedarisha-конфиги дополнительно проходят
        // структурную валидацию settings.storage (ключи в ошибку не попадают)
        for config in configs {
            guard let outbounds = config["outbounds"] as? [[String: Any]],
                  outbounds.contains(where: {
                      let proto = $0["protocol"] as? String ?? ""
                      return proto != "freedom" && proto != "blackhole"
                  })
            else {
                errorText = "В конфиге нет outbounds с реальным outbound"
                return false
            }
            if let fedError = ShareLinkParser.validateFedarishaConfig(config) {
                errorText = fedError
                return false
            }
        }
        let index = ensureManualSub()
        for (i, config) in configs.enumerated() {
            guard let server = ShareLinkParser.makeSavedServer(config, fallbackName: "JSON-конфиг \(i + 1)") else { continue }
            subs[index].servers.append(server)
        }
        validateSelection()
        return true
    }

    /// Удаление сервера из подписки «Вручную» + очистка пингов
    func deleteManualServer(_ id: UUID) {
        guard let subIndex = subs.firstIndex(where: { $0.id == Self.manualSubID }),
              let serverIndex = subs[subIndex].servers.firstIndex(where: { $0.id == id })
        else { return }
        subs[subIndex].servers.remove(at: serverIndex)
        pings[id] = nil
        pingErrors[id] = nil
        validateSelection()
    }

    // MARK: Ручное добавление S3-профиля (fedarisha)

    /// S3-профиль из формы: полный Xray-JSON (fedarisha + freedom-direct)
    /// через общий путь (buildConfig -> validateFedarishaConfig ->
    /// makeSavedServer) -> сервер в подписке «Вручную».
    /// Известное ограничение: accessKey/secretKey хранятся в JSON профиля
    /// в UserDefaults (как у всех профилей приложения); перенос в Keychain
    /// осознанно отложен — не усложнять код до отдельного решения.
    func addServerFromS3Fields(_ fields: ShareLinkParser.Fields) -> Bool {
        let config = ShareLinkParser.FedarishaProfile.buildConfig(fields)
        if let error = ShareLinkParser.FedarishaProfile.validate(fields)
            ?? ShareLinkParser.validateFedarishaConfig(config) {
            errorText = error
            return false
        }
        guard let server = ShareLinkParser.makeSavedServer(
            config, fallbackName: fields.name.isEmpty ? "S3" : fields.name
        ) else {
            errorText = "Не удалось собрать S3-профиль"
            return false
        }
        let index = ensureManualSub()
        subs[index].servers.append(server)
        validateSelection()
        return true
    }

    /// Редактирование S3-профиля: замена json/имени с сохранением id сервера
    /// (выбор и активный конфиг привязаны к id). false + errorText — профиль
    /// не собрался или сервер не найден.
    func updateS3Server(serverID: UUID, fields: ShareLinkParser.Fields) -> Bool {
        let config = ShareLinkParser.FedarishaProfile.buildConfig(fields)
        if let error = ShareLinkParser.FedarishaProfile.validate(fields)
            ?? ShareLinkParser.validateFedarishaConfig(config) {
            errorText = error
            return false
        }
        guard let server = ShareLinkParser.makeSavedServer(
            config, fallbackName: fields.name.isEmpty ? "S3" : fields.name
        ) else {
            errorText = "Не удалось собрать S3-профиль"
            return false
        }
        for i in subs.indices {
            guard let j = subs[i].servers.firstIndex(where: { $0.id == serverID }) else { continue }
            // id не трогаем: выбор/пинги переживают правку
            subs[i].servers[j] = SavedServer(
                id: serverID, name: server.name, json: server.json, desc: server.desc
            )
            pings[serverID] = nil
            pingErrors[serverID] = nil
            validateSelection()
            // Отредактирован выбранный сервер: конфиг, работающий в туннеле,
            // устарел, хотя id (и activeServerID) совпадает. Туннель не
            // поднят — ничего не надо (следующий старт возьмёт новый json).
            // Подключено/в переходе — семантика как при смене выбора в
            // setSelected: pendingReconnect + немедленный reconnect, если
            // туннель жив. Во время старта (starting) reconnect выйдет по
            // guard'у, а completion старта не увидит правку сравнением
            // selectedID != serverID (id совпадает) — правка в окне старта
            // помечается флагом editedDuringStart, который completion
            // учитывает
            if selectedID == serverID {
                if starting {
                    editedDuringStart = true
                } else if isConnected || isTransitioning {
                    pendingReconnect = true
                    if isConnected {
                        reconnect()
                    }
                }
            }
            return true
        }
        errorText = "Сервер не найден"
        return false
    }

    func refreshSubscription(_ id: UUID) {
        guard refreshingSubID == nil,
              let sub = subs.first(where: { $0.id == id }),
              !sub.url.isEmpty
        else { return }
        refreshingSubID = id
        Task { await self.refreshSubscriptionAsync(id) }
    }

    func refreshAllSubscriptions() {
        guard refreshingSubID == nil, !subs.isEmpty else { return }
        let ids = subs.filter { !$0.url.isEmpty }.map(\.id)
        Task {
            for id in ids {
                guard self.refreshingSubID == nil else { break }
                self.refreshingSubID = id
                await self.refreshSubscriptionAsync(id)
            }
        }
    }

    /// Автообновление: подписки, у которых lastUpdated == nil или старше
    /// updateIntervalHours (0 — дефолт 24ч). Сериализованно через refreshingSubID.
    func refreshStaleSubscriptions() {
        guard refreshingSubID == nil, !subs.isEmpty else { return }
        let staleIDs = subs.filter { sub in
            guard !sub.url.isEmpty else { return false }
            let interval = Self.subscriptionIntervalHours(sub.updateIntervalHours)
            if let last = sub.lastUpdated {
                return Date().timeIntervalSince(last) > TimeInterval(interval * 3600)
            }
            return true
        }.map(\.id)
        guard !staleIDs.isEmpty else { return }
        Task {
            for id in staleIDs {
                guard self.refreshingSubID == nil else { break }
                self.refreshingSubID = id
                await self.refreshSubscriptionAsync(id)
            }
        }
    }

    private func refreshSubscriptionAsync(_ id: UUID) async {
        // Спиннер снимается на любом пути выхода, включая ошибки и удаление
        // подписки во время загрузки
        defer { if refreshingSubID == id { refreshingSubID = nil } }
        guard let url = subs.first(where: { $0.id == id })?.url else { return }
        // Подписки без URL («Вручную») не обновляются
        guard !url.isEmpty else { return }
        guard Self.normalizedSubURL(url) != nil else {
            subErrors[id] = "Некорректный URL подписки"
            return
        }
        errorText = nil
        subErrors[id] = nil
        let result = await fetchSubscriptionData(url: url)
        // Подписка могла быть удалена во время загрузки
        guard refreshingSubID == id else { return }
        switch result {
        case .failure(let error):
            // Сеть/таймаут/HTTP-ошибка: список серверов не трогаем
            subErrors[id] = error.message
        case .success(let headers, let data):
            let items = await Self.parseSubscriptionDataAsync(data)
            guard refreshingSubID == id,
                  let index = subs.firstIndex(where: { $0.id == id })
            else { return }
            guard !items.isEmpty else {
                // Пустой/битый ответ (HTML вместо подписки и т.п.) не затирает список
                subErrors[id] = "Панель вернула нечитаемый ответ — серверы не изменены"
                return
            }
            var sub = subs[index]
            let oldKeys = sub.servers.map { ShareLinkParser.subscriptionConfigKey($0.json) }
            let newKeys = items.map { ShareLinkParser.subscriptionConfigKey($0.json) }
            let oldConfigs = oldKeys.map { $0.config }
            let newConfigs = newKeys.map { $0.config }
            // Сначала сопоставляем конфиги, затем имена. Не переиспользуем id.
            var usedOldIDs = Set<UUID>()
            var newItems = items
            var oldByJSON = Dictionary(grouping: sub.servers.indices.reversed()) { oldConfigs[$0] }
            for i in newItems.indices {
                let key = newConfigs[i]
                guard var matches = oldByJSON.removeValue(forKey: key), !matches.isEmpty else { continue }
                let match = matches.lastIndex { sub.servers[$0].name == newItems[i].name }
                    ?? matches.index(before: matches.endIndex)
                let oldID = sub.servers[matches.remove(at: match)].id
                oldByJSON[key] = matches
                newItems[i].id = oldID
                usedOldIDs.insert(oldID)
            }
            let remainingOld = sub.servers.reversed().filter { !usedOldIDs.contains($0.id) }
            var oldByName = Dictionary(grouping: remainingOld, by: \.name)
            for i in newItems.indices where !usedOldIDs.contains(newItems[i].id) {
                guard let old = oldByName[newItems[i].name]?.popLast() else { continue }
                newItems[i].id = old.id
                usedOldIDs.insert(old.id)
            }
            let oldIndexByID = Dictionary(zip(sub.servers.map(\.id), sub.servers.indices), uniquingKeysWith: { first, _ in first })
            var changedConfigs: Set<UUID> = []
            var changed = 0
            for (i, item) in newItems.enumerated() {
                guard let j = oldIndexByID[item.id] else { continue }
                let old = sub.servers[j]
                let configChanged = oldConfigs[j] != newConfigs[i]
                if configChanged { changedConfigs.insert(item.id) }
                if configChanged || newKeys[i].presentation != oldKeys[j].presentation
                    || item.name != old.name || item.desc != old.desc { changed += 1 }
            }
            subChanges[id] = SubscriptionChanges(
                added: newItems.count - usedOldIDs.count,
                removed: sub.servers.count - usedOldIDs.count,
                changed: changed
            )
            let runningID = starting ? selectedID : activeServerID
            let runningAutoSub = starting ? activeSubID : activeAutoSubID
            if (isConnected || isTransitioning || starting),
               (runningID == Self.autoServerID && (runningAutoSub == nil || runningAutoSub == id)
                && oldConfigs != newConfigs || runningID.map(changedConfigs.contains) == true) {
                pendingSubUpdates[id] = UUID()
            }
            sub.title = headers.title
            sub.info = headers.info
            sub.announce = headers.announce
            sub.checkURL = headers.checkURL
            sub.lastUpdated = Date()
            sub.updateIntervalHours = Self.subscriptionIntervalHours(headers.updateIntervalHours)
            sub.trafficUsed = Self.trafficField(headers.trafficUsed)
            sub.trafficTotal = Self.trafficField(headers.trafficTotal)
            sub.expireAt = Self.expireField(headers.trafficExpire)
            sub.servers = newItems
            subs[index] = sub
            // Пинги сохранившихся id (reconcile выше) актуальны — чистим только исчезнувшие.
            // Бамп generation инвалидирует раунды, стартованные до обновления (как в deleteSubscription)
            let keptIDs = Set(sub.servers.map(\.id))
            let removedIDs = Set(pings.keys).union(pingErrors.keys).union(pingingIDs)
                .subtracting(keptIDs)
            pingGeneration += 1
            if pinging { pinging = false }
            for sid in removedIDs {
                pings[sid] = nil
                pingErrors[sid] = nil
            }
            pingingIDs.subtract(removedIDs)
            validateSelection()
        }
    }

    func deleteSubscription(_ id: UUID) {
        guard let sub = subs.first(where: { $0.id == id }) else { return }
        let removedIDs = Set(sub.servers.map(\.id))
        subs.removeAll { $0.id == id }
        collapsedSubs.remove(id)
        // Удаление во время обновления: снимаем спиннер, иначе он зависнет
        if refreshingSubID == id {
            refreshingSubID = nil
        }
        subErrors[id] = nil
        subChanges[id] = nil
        pendingSubUpdates[id] = nil
        autoPreferences[id] = nil
        pingGeneration += 1
        for sid in removedIDs {
            pings[sid] = nil
            pingErrors[sid] = nil
        }
        if servers.isEmpty { pinging = false }
        if activeSubID == id {
            // Удалили активную подписку — активной становится первая оставшаяся
            setActiveSub(subs.first?.id)
        }
        validateSelection()
    }

    struct SubscriptionChanges {
        let added: Int
        let removed: Int
        let changed: Int

        var title: String {
            if added + removed + changed == 0 { return "Серверы без изменений" }
            return "Добавлено \(added) · удалено \(removed) · изменено \(changed)"
        }
    }

    func canApplySubscriptionUpdate(_ id: UUID) -> Bool {
        guard isConnected, !starting, selectedID == activeServerID, pendingSubUpdates[id] != nil else { return false }
        if isAutoSelected {
            return (activeAutoSubID == nil || activeAutoSubID == id) && autoCandidates.contains { $0.exclusion == nil }
        }
        return selectedServer?.subID == id
    }

    /// Выбор «Авто» валиден, пока есть серверы; реальный сервер — пока он существует.
    /// Иначе — первый сервер.
    private func validateSelection() {
        guard let sel = selectedID else { return }
        let valid = (sel == Self.autoServerID && !activeServers.isEmpty)
            || servers.contains(where: { $0.id == sel })
        if !valid {
            setSelected(servers.first?.id)
        }
    }

    /// Запрос подписки (UA "Kagi/1.0" + X-HWID/X-Device-Model/X-Ver-OS/X-Device-Locale) + разбор заголовков.
    /// Явные таймауты (запрос 20с, ресурс 30с): зависшая панель не крутит
    /// спиннер бесконечно. Любая ошибка -> .failure, список не меняется.
    private func fetchSubscriptionData(url: String) async -> Result<(SubscriptionHeaders, Data), FetchError> {
        guard let url = URL(string: url) else {
            return .failure(FetchError(message: "Некорректный URL подписки"))
        }
        var request = URLRequest(url: url)
        // UA, при котором панель отдаёт нужный формат подписки (настраивается;
        // Happ обычно даёт полный XRAY_JSON с описаниями хостов)
        let ua = subUserAgent.trimmingCharacters(in: .whitespacesAndNewlines)
        request.setValue(ua.isEmpty ? "Happ/1.0" : ua, forHTTPHeaderField: "User-Agent")
        // X-HWID/X-Device-* — только по настройке: панелям с лимитом устройств
        // нужен HWID, но с ним они могут отдавать конфиги без meta (описания)
        if sendHWID {
            request.setValue(Self.hwid(), forHTTPHeaderField: "X-HWID")
            request.setValue(Self.deviceModel(), forHTTPHeaderField: "X-Device-Model")
            request.setValue("\(UIDevice.current.systemName) \(UIDevice.current.systemVersion)",
                             forHTTPHeaderField: "X-Ver-OS")
            request.setValue("iOS", forHTTPHeaderField: "X-Device-OS")
            request.setValue(Locale.current.identifier, forHTTPHeaderField: "X-Device-Locale")
        }
        // ephemeral: без дискового кэша и cookie-хранилища (приватность)
        let configuration = URLSessionConfiguration.ephemeral
        configuration.timeoutIntervalForRequest = 20
        configuration.timeoutIntervalForResource = 30
        configuration.httpCookieStorage = nil
        configuration.urlCache = nil
        let (data, response): (Data, URLResponse)
        do {
            (data, response) = try await URLSession(configuration: configuration).data(for: request)
        } catch {
            return .failure(FetchError(message: Self.loadErrorText(error)))
        }
        // Лимит размера: гигантский ответ не тащим в парсер
        if data.count > 10 * 1024 * 1024 {
            return .failure(FetchError(message: "Слишком большой ответ подписки (>10 МБ)"))
        }
        if let http = response as? HTTPURLResponse, !(200..<300).contains(http.statusCode) {
            let code = http.statusCode
            if code == 401 || code == 403 {
                return .failure(FetchError(message: "Панель вернула HTTP \(code) — доступ запрещён"))
            }
            return .failure(FetchError(message: "Панель вернула HTTP \(code)"))
        }
        let headers = Self.parseSubscriptionHeaders(response as? HTTPURLResponse)
        return .success((headers, data))
    }

    /// Человекочитаемый текст сетевой ошибки загрузки подписки
    private static func loadErrorText(_ error: Error) -> String {
        let ns = error as NSError
        if ns.domain == NSURLErrorDomain {
            switch ns.code {
            case URLError.timedOut.rawValue: return "Сервер не отвечает (таймаут)"
            case URLError.notConnectedToInternet.rawValue: return "Нет сети"
            case URLError.networkConnectionLost.rawValue: return "Соединение потеряно"
            case URLError.cannotFindHost.rawValue, URLError.cannotConnectToHost.rawValue:
                return "Сервер не отвечает"
            case URLError.dnsLookupFailed.rawValue: return "Не удалось найти сервер (DNS)"
            default: break
            }
        }
        return "Ошибка загрузки: \(error.localizedDescription)"
    }

    private static func subscriptionIntervalHours(_ hours: Int) -> Int {
        hours > 0 ? min(hours, 365 * 24) : 24
    }

    /// Заголовки profile-title / subscription-userinfo / announce /
    /// profile-update-interval из ответа сервера подписок
    private static func parseSubscriptionHeaders(_ response: HTTPURLResponse?) -> SubscriptionHeaders {
        guard let fields = response?.allHeaderFields else {
            return SubscriptionHeaders(
                title: "", info: "", announce: "", checkURL: "", updateIntervalHours: 0,
                trafficUsed: 0, trafficTotal: 0, trafficExpire: 0
            )
        }
        var headers: [String: String] = [:]
        for (k, v) in fields {
            if let key = k as? String, let value = v as? String {
                headers[key.lowercased()] = value
            }
        }
        // profile-update-interval: часы (int); 0/не задан — дефолт 24 при сохранении
        let interval = Int((headers["profile-update-interval"] ?? "").trimmingCharacters(in: .whitespaces)) ?? 0
        let numbers = userInfoNumbers(headers["subscription-userinfo"]) ?? (0, 0, 0)
        return SubscriptionHeaders(
            title: decodeTitle(headers["profile-title"]),
            info: userInfoLine(headers["subscription-userinfo"]),
            announce: decodeTitle(headers["announce"]),
            checkURL: headers["check-url-via-proxy"] ?? "",
            updateIntervalHours: interval,
            trafficUsed: numbers.0,
            trafficTotal: numbers.1,
            trafficExpire: numbers.2
        )
    }

    /// subscription-userinfo -> (used=upload+download, total, expire) в
    /// байтах/unix-секундах; nil — заголовка нет или нет upload/download
    static func userInfoNumbers(_ raw: String?) -> (Int64, Int64, Int64)? {
        guard let raw else { return nil }
        var params: [String: String] = [:]
        for part in raw.split(separator: ";") {
            guard let eq = part.firstIndex(of: "=") else { continue }
            let key = String(part[part.startIndex..<eq]).trimmingCharacters(in: .whitespaces)
            let value = String(part[part.index(after: eq)...]).trimmingCharacters(in: .whitespaces)
            params[key] = value
        }
        guard params["upload"] != nil || params["download"] != nil else { return nil }
        let upload = max(0, params["upload"].flatMap { Int64($0) } ?? 0)
        let download = max(0, params["download"].flatMap { Int64($0) } ?? 0)
        let total = params["total"].flatMap { Int64($0) } ?? 0
        let expire = params["expire"].flatMap { Int64($0) } ?? 0
        let (used, overflow) = upload.addingReportingOverflow(download)
        return (overflow ? Int64.max : used, total, expire)
    }

    /// 0 из заголовка = поле не задано -> nil (omitempty-семантика модели)
    static func trafficField(_ value: Int64) -> Int64? {
        value > 0 ? value : nil
    }

    static func expireField(_ unix: Int64) -> Date? {
        unix > 0 ? Date(timeIntervalSince1970: TimeInterval(unix)) : nil
    }

    static func decodeTitle(_ raw: String?) -> String {
        guard let raw else { return "" }
        if raw.hasPrefix("base64:"),
           let decoded = Data(base64Encoded: String(raw.dropFirst(7))),
           let text = String(data: decoded, encoding: .utf8)
        {
            return text
        }
        return raw
    }

    /// Нормализация URL подписки (scheme/host строчные, порт, полный path без trailing slash, query)
    /// для сравнения дубликатов; nil = некорректный
    static func normalizedSubURL(_ raw: String) -> String? {
        guard let url = URL(string: raw.trimmingCharacters(in: .whitespacesAndNewlines)),
              url.scheme == "http" || url.scheme == "https",
              let host = url.host, !host.isEmpty
        else { return nil }
        var s = url.scheme!.lowercased() + "://" + host.lowercased()
        if let port = url.port { s += ":\(port)" }
        var path = url.path
        if path.hasSuffix("/") { path = String(path.dropLast()) }
        s += path
        if let query = url.query { s += "?" + query }
        return s
    }

    /// Стабильный HWID: SHA256-hex от IDFV; при первом запуске генерируется и кэшируется в UserDefaults
    nonisolated static func hwid() -> String {
        let key = "hwid"
        if let stored = UserDefaults.standard.string(forKey: key), !stored.isEmpty {
            return stored
        }
        let source = UIDevice.current.identifierForVendor?.uuidString ?? UUID().uuidString
        let digest = SHA256.hash(data: Data(source.utf8))
        let hex = digest.map { String(format: "%02x", $0) }.joined()
        UserDefaults.standard.set(hex, forKey: key)
        return hex
    }

    /// Модель устройства (utsname machine, например "iPhone15,2")
    nonisolated static func deviceModel() -> String {
        var sysinfo = utsname()
        uname(&sysinfo)
        return withUnsafeBytes(of: sysinfo.machine) { raw -> String in
            guard let ptr = raw.bindMemory(to: CChar.self).baseAddress else { return "unknown" }
            return String(cString: ptr)
        }
    }

    static func userInfoLine(_ raw: String?) -> String {
        guard let (used, total, expire) = userInfoNumbers(raw) else { return "" }
        let usedGB = Double(used) / 1_073_741_824
        var line = total > 0
            ? String(format: "%.1f ГБ из %.0f ГБ", usedGB, Double(total) / 1_073_741_824)
            : String(format: "%.1f ГБ использовано · безлимит", usedGB)
        if expire > 0 {
            let df = DateFormatter()
            df.dateFormat = "dd.MM.yyyy"
            line += " · до " + df.string(from: Date(timeIntervalSince1970: Double(expire)))
        }
        return line
    }

    /// Разбор тела подписки вне MainActor: большие ответы не фризят UI
    nonisolated static func parseSubscriptionDataAsync(_ data: Data) async -> [SavedServer] {
        await Task.detached {
            parseSubscriptionData(data)
        }.value
    }

    /// base64/base64url -> Data (весь body, допуская whitespace/переносы).
    /// -_ заменяет на +/, паддинг добиваем.
    nonisolated static func base64Decode(_ data: Data) -> Data? {
        guard let text = String(data: data, encoding: .utf8) else { return nil }
        return ShareLinkParser.base64Decode(text)
    }

    /// Парсинг тела подписки: XRAY_JSON-массив конфигов ИЛИ «классические»
    /// share-ссылки (vless/trojan/ss/vmess/hysteria2/naive/mieru/awg/openflux) в base64/тексте.
    /// Возвращает [] если формат не распознан.
    nonisolated static func parseSubscriptionData(_ data: Data) -> [SavedServer] {
        // 1) XRAY_JSON: массив конфигов
        if let array = try? JSONSerialization.jsonObject(with: data) as? [[String: Any]] {
            return ShareLinkParser.parseXrayConfigArray(array)
        }
        // 2) Классические подписки:
        //    a) тело как текст (строки со ссылками xxx://)
        //    b) тело как base64 (весь body, допуская whitespace/переносы) -> текст со ссылками
        if let text = String(data: data, encoding: .utf8) {
            let items = parseShareLinks(text)
            if !items.isEmpty { return items }
        }
        if let decoded = base64Decode(data),
           let text = String(data: decoded, encoding: .utf8)
        {
            return parseShareLinks(text)
        }
        return []
    }

    /// Share-ссылка -> сервер. vless/trojan/ss/vmess/hysteria2 -> полный
    /// Xray-конфиг с proxy/direct/block + routing + tun-inbound;
    /// naive+https:// / naive:// -> JSON-обёртка {"naive":{...}};
    /// mieru:// / mierus:// -> JSON-обёртка {"mieru":{...}};
    /// vpn:// -> JSON-обёртка {"awg":{...}};
    /// openflux:// -> JSON-обёртка {"openflux":{...}} (Xray-конфиг из них
    /// строит ядро, startNaiveTunnel / startMieruTunnel / startAwgTunnel /
    /// startOpenFluxTunnel). nil — ссылка не распознана.
    nonisolated private static func makeSavedServerFromShareLink(_ link: String) -> SavedServer? {
        // naive-, mieru- и openflux-профили: конфиг остаётся обёрткой,
        // tun-inbound не инъектируем
        let wrapperJSON = ShareLinkParser.parseNaiveLink(link)
            ?? ShareLinkParser.parseMieruLink(link)
            ?? ShareLinkParser.parseOpenFluxLink(link)
        if let wrapperJSON {
            var name = "Naive"
            if let data = wrapperJSON.data(using: .utf8),
               let wrapper = try? JSONSerialization.jsonObject(with: data) as? [String: Any],
               let remarks = wrapper["remarks"] as? String, !remarks.isEmpty
            {
                name = remarks
            }
            return SavedServer(name: name, json: wrapperJSON, desc: nil)
        }
        // awg-профиль: обёртка + имя из ядра (awgLinkInfo: description, иначе
        // hostName) — парсер кладёт только дефолт "AmneziaWG"
        if let awgJSON = ShareLinkParser.parseAwgLink(link) {
            var name = "AmneziaWG"
            if let info = awgLinkInfoJSON(link),
               let infoName = info["name"] as? String, !infoName.isEmpty,
               info["error"] == nil
            {
                name = infoName
            }
            return SavedServer(name: name, json: awgJSON, desc: nil)
        }
        guard let parsed = ShareLinkParser.parse(link) else { return nil }
        let proxy = ShareLinkParser.proxyOutboundWithTag(parsed.proxyOutbound)
        let config: [String: Any] = [
            "remarks": parsed.name,
            "outbounds": [
                proxy,
                ["tag": "direct", "protocol": "freedom", "settings": ["domainStrategy": "UseIPv4"]],
                ["tag": "block", "protocol": "blackhole"],
            ],
            "routing": [
                "rules": [
                    ["type": "field", "network": "tcp,udp", "outboundTag": "proxy"],
                ],
            ],
        ]
        return ShareLinkParser.makeSavedServer(config, fallbackName: parsed.name)
    }

    /// Разбор vpn://-ссылки ядром (awgLinkInfo): {"name","host","port"} либо
    /// {"error"} — в обоих случаях словарь, ошибку проверяет вызывающий.
    /// Живёт здесь (не в ShareLinkParser): требует TunnelCore, а парсер —
    /// чистый Foundation для Linux-тестов.
    nonisolated private static func awgLinkInfoJSON(_ link: String) -> [String: Any]? {
        link.withCString { cstr -> [String: Any]? in
            guard let info = awgLinkInfo(UnsafeMutablePointer(mutating: cstr)) else { return nil }
            defer { freeString(info) }
            guard let data = String(cString: info).data(using: .utf8) else { return nil }
            return try? JSONSerialization.jsonObject(with: data) as? [String: Any]
        }
    }

    /// Строки с share-ссылками (xxx://) -> серверы в формате Xray-конфига
    nonisolated private static func parseShareLinks(_ body: String) -> [SavedServer] {
        var items: [SavedServer] = []
        for line in body.split(whereSeparator: { $0.isNewline }) {
            let trimmed = line.trimmingCharacters(in: .whitespaces)
            guard trimmed.contains("://") else { continue }
            if let server = makeSavedServerFromShareLink(trimmed) {
                items.append(server)
            }
        }
        return items
    }

    private struct AutoPreferences: Codable {
        var excluded: Set<UUID> = []
        var preferredAdapters: [String: UUID] = [:]
    }

    struct AutoCandidate: Identifiable {
        let server: ServerItem
        let kind: Kind
        let exclusion: String?
        var id: UUID { server.id }

        enum Kind {
            case adapter(String, [String: Any])
            case xray([String: Any], [String: Any])
            case unavailable
        }

        var canChangeParticipation: Bool {
            if case .unavailable = kind { return false }
            return true
        }
    }

    var autoCandidates: [AutoCandidate] {
        var selectedAdapters: [String: UUID] = [:]
        var explicitlySelected: Set<String> = []
        let candidates = activeServers.map { server -> AutoCandidate in
            guard let root = (try? JSONSerialization.jsonObject(with: Data(server.configJSON.utf8))) as? [String: Any] else {
                return AutoCandidate(server: server, kind: .unavailable, exclusion: "Некорректный JSON")
            }
            if ShareLinkParser.fedarishaOutbound(of: root) != nil {
                return AutoCandidate(server: server, kind: .unavailable, exclusion: "Проверки S3 могут быть платными")
            }
            let settings = autoPreferences[server.subID]
            let isExcluded = settings?.excluded.contains(server.id) == true
            let exclusion = isExcluded ? "Исключён вами" : nil
            if let type = ShareLinkParser.wrapperType(in: root), let section = root[type] as? [String: Any] {
                if !isExcluded {
                    if settings?.preferredAdapters[type] == server.id, explicitlySelected.insert(type).inserted {
                        selectedAdapters[type] = server.id
                    } else if selectedAdapters[type] == nil {
                        selectedAdapters[type] = server.id
                    }
                }
                return AutoCandidate(server: server, kind: .adapter(type, section), exclusion: exclusion)
            }
            guard let outbound = ShareLinkParser.firstProxyOutbound(in: root) else {
                return AutoCandidate(server: server, kind: .unavailable, exclusion: "Нет прокси в конфиге")
            }
            return AutoCandidate(server: server, kind: .xray(root, outbound), exclusion: exclusion)
        }
        return candidates.map { candidate in
            if candidate.exclusion == nil, case .adapter(let type, _) = candidate.kind,
               selectedAdapters[type] != candidate.id {
                return AutoCandidate(server: candidate.server, kind: candidate.kind,
                                     exclusion: "В «Авто» участвует один сервер этого протокола")
            }
            return candidate
        }
    }

    func setAutoParticipation(_ candidate: AutoCandidate, enabled: Bool) {
        guard candidate.canChangeParticipation else { return }
        let subID = candidate.server.subID
        var settings = autoPreferences[subID, default: AutoPreferences()]
        if enabled {
            settings.excluded.remove(candidate.id)
            if case .adapter(let type, _) = candidate.kind {
                settings.preferredAdapters[type] = candidate.id
            }
        } else {
            settings.excluded.insert(candidate.id)
            if case .adapter(let type, _) = candidate.kind, settings.preferredAdapters[type] == candidate.id {
                settings.preferredAdapters[type] = nil
            }
        }
        autoPreferences[subID] = settings
    }

    private var activeAutoHosts: [String: [String: String]] {
        let proto = manager?.protocolConfiguration as? NETunnelProviderProtocol
        return proto?.providerConfiguration?["autoHosts"] as? [String: [String: String]] ?? [:]
    }

    var isShowingActiveAuto: Bool { isConnected && isAutoSelected && activeServerID == Self.autoServerID }

    func activeAutoFlag(for tag: String?) -> String? {
        guard isShowingActiveAuto, activeAutoSubID == activeSubID, let tag else { return nil }
        return activeAutoHosts[tag]?["flag"]
    }

    func hasPendingAutoComposition(_ included: [AutoCandidate]) -> Bool {
        guard isShowingActiveAuto else { return false }
        if activeAutoSubID != activeSubID { return true }
        let activeIDs = Set(activeAutoHosts.values.compactMap { $0["id"] })
        return activeIDs != Set(included.map { $0.id.uuidString })
    }

    var canApplyAutoComposition: Bool { isShowingActiveAuto && !starting && !restartAfterStop }

    private func checkAutoComposition(_ candidates: [AutoCandidate]) -> Bool {
        if candidates.contains(where: { $0.exclusion == nil }) { return true }
        pendingReconnect = false
        if !activeServers.isEmpty, activeServers.allSatisfy({ ShareLinkParser.isFedarishaConfig($0.configJSON) }) {
            errorText = "«Авто» недоступен: в подписке только S3-серверы (Experimental). Выберите сервер вручную"
        } else {
            errorText = "«Авто» недоступен: включите сервер в составе «Авто» или выберите его вручную"
        }
        return false
    }

    /// Авто-конфиг: база — JSON первого Xray-сервера (если Xray-серверов нет,
    /// но есть обёртки — синтетическая база: tun-inbound + direct/block + DoH,
    /// по образцу инъекции makeSavedServer и tunnelSocksXrayConfig ядра),
    /// outbounds — BALANCE-* всех Xray-серверов + direct/block из базы,
    /// routing с балансиром "balance" (leastPing). Селектор/subjectSelector
    /// "BALANCE" — префикс, он покрывает и адаптерные outbound'ы BALANCE-A*,
    /// которые допишет ядро (startAutoTunnel). Обёртки naive/mieru/awg/openflux —
    /// по одному серверу каждого типа (адаптеры синглтоны в ядре) —
    /// возвращаются списком adapters. cookieServerIDs — серверы, чьи
    /// pending-cookies OpenFlux влиты в адаптерную секцию (удаляются после
    /// успешного старта туннеля).
    /// S3-серверы (fedarisha) не участвуют: observatory балансира пингует
    /// каждый outbound — это платные S3-запросы (см. isFedarishaConfig).
    /// Любая ошибка парсинга/сборки -> nil; nil и при пустом наборе серверов.
    private func buildAutoConfig(_ candidates: [AutoCandidate]) -> (xray: String, adapters: [[String: Any]], cookieServerIDs: [UUID], openFluxServerID: UUID?, hosts: [String: [String: String]])? {

        // Обёртки: первый сервер каждого типа (адаптеры синглтоны), секция
        // config — вложенный объект {"naive":{...}} обёртки сервера;
        // openflux — сюда же вливаются pending-cookies этого сервера
        var adapters: [[String: Any]] = []
        var cookieServerIDs: [UUID] = []
        var openFluxServerID: UUID?
        var xrayBase: [String: Any]?
        var balanceOutbounds: [[String: Any]] = []
        var hosts: [String: [String: String]] = [:]
        for candidate in candidates where candidate.exclusion == nil {
            let item = candidate.server
            var host = ["id": item.id.uuidString]
            host["flag"] = ShareLinkParser.countryFlag(in: item.name)
            if case let .xray(root, originalOutbound) = candidate.kind {
                if xrayBase == nil { xrayBase = root }
                let tag = "BALANCE-\(balanceOutbounds.count + 1)"
                var outbound = originalOutbound
                outbound["tag"] = tag
                balanceOutbounds.append(outbound)
                hosts[tag] = host
                continue
            }
            guard case .adapter(let type, var section) = candidate.kind else { continue }
            if type == "openflux" {
                openFluxServerID = item.id
                section["profileID"] = item.id.uuidString
            }
            if type == "openflux", let pending = OpenFluxPendingCookies.load(serverID: item.id) {
                var cookies = section["cookies"] as? [String: String] ?? [:]
                cookies[pending.carrier] = pending.cookie
                section["cookies"] = cookies
                cookieServerIDs.append(item.id)
            }
            adapters.append(["type": type, "config": section])
            hosts["BALANCE-A\(adapters.count)"] = host
        }

        if balanceOutbounds.isEmpty && adapters.isEmpty { return nil }

        var base: [String: Any]
        if let xrayBase {
            base = xrayBase
        } else {
            // только обёртки: синтетическая база (tun обязателен — prepareConfig
            // привязывает правила маршрутизации к тегу tun-инбаунда)
            base = [
                "log": ["loglevel": "warning"],
                "inbounds": [[
                    "tag": "tun",
                    "port": 0,
                    "protocol": "tun",
                    "settings": ["mtu": 1500, "name": "utun9"],
                ]],
                "outbounds": [
                    ["tag": "direct", "protocol": "freedom", "settings": ["domainStrategy": "UseIPv4"]],
                    ["tag": "block", "protocol": "blackhole"],
                ],
                "routing": ["rules": []],
                "dns": [
                    "servers": [["address": "https://1.1.1.1/dns-query", "queryStrategy": "UseIPv4"]],
                    "queryStrategy": "UseIPv4",
                ],
            ]
        }

        // Теги proxy-outbound'ов, которые будут удалены (их заменят BALANCE-*)
        var removedTags: Set<String> = []
        var rest: [[String: Any]] = []
        if let outbounds = base["outbounds"] as? [[String: Any]] {
            for outbound in outbounds {
                let proto = ShareLinkParser.outboundProtocol(outbound)
                if ["direct", "freedom", "block", "blackhole"].contains(proto) {
                    rest.append(outbound)
                } else if let tag = outbound["tag"] as? String {
                    removedTags.insert(tag)
                }
            }
        }

        // Коллизии: сохранённые outbound'ы с тегом "BALANCE*" переименовываем
        // в канонические direct/block, чтобы ни один не начинался с "BALANCE"
        var tagMap: [String: String] = [:]
        var usedTags: Set<String> = Set(rest.compactMap { $0["tag"] as? String })
        for i in rest.indices {
            guard let tag = rest[i]["tag"] as? String, tag.hasPrefix("BALANCE") else { continue }
            let canonical = ["block", "blackhole"].contains(ShareLinkParser.outboundProtocol(rest[i])) ? "block" : "direct"
            var newName = canonical
            var n = 2
            while usedTags.contains(newName) {
                newName = "\(canonical)-\(n)"
                n += 1
            }
            tagMap[tag] = newName
            rest[i]["tag"] = newName
            usedTags.insert(newName)
        }
        base["outbounds"] = balanceOutbounds + rest

        var routing = base["routing"] as? [String: Any] ?? [:]
        var oldBalancerTags: Set<String> = []
        if let balancers = routing["balancers"] as? [[String: Any]] {
            for balancer in balancers {
                if let tag = balancer["tag"] as? String {
                    oldBalancerTags.insert(tag)
                }
            }
        }
        var rules = (routing["rules"] as? [[String: Any]]) ?? []
        // Ссылки на удалённые outbound'ы и старые балансиры — на "balance";
        // переименованные direct/block — на новые теги
        for i in rules.indices {
            var rule = rules[i]
            var changed = false
            if let tag = rule["outboundTag"] as? String {
                if removedTags.contains(tag) {
                    rule["outboundTag"] = nil
                    rule["balancerTag"] = "balance"
                    changed = true
                } else if let renamed = tagMap[tag] {
                    rule["outboundTag"] = renamed
                    changed = true
                }
            }
            if let tag = rule["balancerTag"] as? String, oldBalancerTags.contains(tag) {
                rule["balancerTag"] = "balance"
                changed = true
            }
            if changed { rules[i] = rule }
        }
        // Терминальное catch-all: type field, network tcp,udp и без других матчеров
        let matcherKeys: Set<String> = [
            "domain", "ip", "port", "sourcePort", "protocol",
            "inboundTag", "user", "attrs", "source",
        ]
        let isCatchAll: ([String: Any]) -> Bool = { rule in
            guard rule["type"] as? String == "field" else { return false }
            let network = rule["network"] as? String ?? ""
            guard network.contains("tcp"), network.contains("udp") else { return false }
            let others = Set(rule.keys).subtracting(["type", "network", "outboundTag", "balancerTag"])
            return others.isDisjoint(with: matcherKeys)
        }
        if let i = rules.lastIndex(where: isCatchAll) {
            var rule = rules[i]
            rule["outboundTag"] = nil
            rule["balancerTag"] = "balance"
            rules[i] = rule
        } else {
            rules.append(["type": "field", "network": "tcp,udp", "balancerTag": "balance"])
        }
        routing["rules"] = rules
        // fallback — первый доступный путь: Xray-outbound BALANCE-1, а при
        // адаптерном авто без Xray-серверов — BALANCE-A1 (допишет ядро)
        let fallbackTag = balanceOutbounds.isEmpty ? "BALANCE-A1" : "BALANCE-1"
        routing["balancers"] = [[
            "tag": "balance",
            "selector": ["BALANCE"],
            "strategy": ["type": "leastPing"],
            "fallbackTag": fallbackTag,
        ]]
        base["routing"] = routing

        // Старый observatory перехватил бы leastPing — оставляем только burstObservatory
        base["observatory"] = nil

        var destination = "https://www.gstatic.com/generate_204"
        if let url = URL(string: pingTestURL.trimmingCharacters(in: .whitespacesAndNewlines)),
           url.scheme?.hasPrefix("http") == true
        {
            destination = url.absoluteString
        }
        base["burstObservatory"] = [
            "pingConfig": [
                "timeout": "5s",
                "interval": "1m",
                "sampling": 2,
                "destination": destination,
            ],
            "subjectSelector": ["BALANCE"],
        ]

        guard let data = try? JSONSerialization.data(withJSONObject: base),
              let json = String(data: data, encoding: .utf8)
        else { return nil }
        return (json, adapters, cookieServerIDs, openFluxServerID, hosts)
    }

    /// Сброс результатов пинга: id серверов после обновления подписки могут смениться
    private func clearPings() {
        pingGeneration += 1
        if pinging { pinging = false }
        pings = [:]
        pingErrors = [:]
    }

    func select(_ server: ServerItem) {
        setSelected(server.id)
        // Выбор сервера из другой группы: делаем его подписку активной —
        // главная и picker показывают серверы выбранной группы (включая
        // «Вручную»). Порядок важен: сначала выбор, затем смена подписки —
        // setActiveSub не сбросит его (сервер принадлежит новой подписке)
        if server.subID != activeSubID {
            setActiveSub(server.subID)
        }
    }

    /// Устанавливает выбранный сервер и сохраняет его id в UserDefaults
    private func setSelected(_ id: UUID?) {
        if id == Self.autoServerID, (isConnected || isTransitioning || starting),
           !checkAutoComposition(autoCandidates) { return }
        selectedID = id
        if isConnected || isTransitioning {
            // Выбор расходится с реально работающим конфигом: при живом
            // туннеле переподключаемся сами (starting-защита внутри reconnect);
            // во время перехода — дождёмся события статуса в refresh()
            pendingReconnect = id != activeServerID || (isAutoSelected && activeSubID != activeAutoSubID)
            if pendingReconnect, isConnected {
                reconnect()
            }
        }
        if let id {
            UserDefaults.standard.set(id.uuidString, forKey: "selectedServerID")
        } else {
            UserDefaults.standard.removeObject(forKey: "selectedServerID")
        }
    }

    /// Сделать подписку активной (Home / ServerPickerView) и сохранить выбор;
    /// если выбранный сервер не принадлежит ей — берём первый сервер этой подписки
    func setActiveSub(_ id: UUID?) {
        let changed = activeSubID != id
        activeSubID = id
        if let id {
            UserDefaults.standard.set(id.uuidString, forKey: "activeSubID")
        } else {
            UserDefaults.standard.removeObject(forKey: "activeSubID")
        }
        guard let id, let sub = subs.first(where: { $0.id == id }) else { return }
        if sub.servers.isEmpty || selectedID == nil
            || (selectedID != Self.autoServerID
                && !sub.servers.contains(where: { $0.id == selectedID }))
        {
            setSelected(sub.servers.first?.id)
        }
        // Пустая активная подписка: выбор «Авто» сбрасывается (autoServer == nil)
        validateSelection()
        if changed, isAutoSelected {
            setSelected(Self.autoServerID)
        }
    }

    /// Свёрнуть/развернуть секцию подписки (ServersView)
    func toggleCollapsed(_ id: UUID) {
        if collapsedSubs.contains(id) {
            collapsedSubs.remove(id)
        } else {
            collapsedSubs.insert(id)
        }
    }

    /// Пингует все серверы параллельно: до 3 одновременно в core-режиме, до 6 в tcp-режиме.
    /// Таймаут 6 с зашит в Go-части (pingConfig); TCPing — 4 с.
    /// S3-серверы не пингуются: каждая проверка — платные S3-запросы.
    func pingAll() {
        guard !pinging, !servers.isEmpty else { return }
        // S3 исключён из проверки (платные запросы, isFedarishaConfig);
        // список не пуст, но проверять нечего — честное пояснение вместо
        // пустого прогона
        let items = servers.filter { !ShareLinkParser.isFedarishaConfig($0.configJSON) }
        guard !items.isEmpty else {
            errorText = "S3-серверы не проверяются: каждая проверка — платные S3-запросы"
            return
        }
        let useTcp = pingMode == "tcp"
        // Core-путь (hysteria / не распарсился адрес) всегда нужен URL.
        // В tcp-режиме некорректный пользовательский URL не блокирует проверку —
        // молча берём дефолтный, в core-режиме показываем ошибку.
        let testURL: String
        if let url = URL(string: pingTestURL.trimmingCharacters(in: .whitespacesAndNewlines)),
           url.scheme?.hasPrefix("http") == true
        {
            testURL = url.absoluteString
        } else if useTcp {
            testURL = "https://www.gstatic.com/generate_204"
        } else {
            errorText = "Некорректный URL проверки (Настройки)"
            return
        }
        pingGeneration += 1
        let gen = pingGeneration
        pinging = true
        pings = [:]
        pingErrors = [:]
        let maxConcurrent = useTcp ? 6 : 3
        Task.detached { [weak self] in
            await withTaskGroup(of: (UUID, Int, String?).self) { group in
                var queue = items
                var inFlight = 0
                while !queue.isEmpty || inFlight > 0 {
                    while inFlight < maxConcurrent, !queue.isEmpty {
                        let server = queue.removeFirst()
                        inFlight += 1
                        group.addTask { [server, testURL, useTcp] in
                            let (ms, err) = await Self.measure(
                                configJSON: server.configJSON,
                                testURL: testURL,
                                tcp: useTcp
                            )
                            return (server.id, ms, err)
                        }
                    }
                    if let (id, ms, err) = await group.next() {
                        inFlight -= 1
                        await MainActor.run {
                            guard let self, self.pingGeneration == gen else { return }
                            self.pings[id] = ms
                            if ms == -1, let err {
                                self.pingErrors[id] = err
                            }
                        }
                    }
                }
            }
            await MainActor.run {
                guard let self, self.pingGeneration == gen else { return }
                self.sortServersByPing()
                self.pinging = false
            }
        }
    }

    /// Пинг одного сервера (swipe/context menu).
    /// Не отменяет и не отменён общим pingAll — параллельно, записи по id не конфликтуют.
    /// S3-сервер — отказ с пояснением (платные S3-запросы), без замера.
    func pingServer(_ server: ServerItem) {
        guard !pingingIDs.contains(server.id) else { return }
        if ShareLinkParser.isFedarishaConfig(server.configJSON) {
            errorText = "S3-серверы не пингуются: каждая проверка — платные S3-запросы"
            return
        }
        let useTcp = pingMode == "tcp"
        // Core-путь (hysteria / не распарсился адрес) всегда нужен URL:
        // в tcp-режиме некорректный пользовательский URL заменяем дефолтным.
        let testURL: String
        if let url = URL(string: pingTestURL.trimmingCharacters(in: .whitespacesAndNewlines)),
           url.scheme?.hasPrefix("http") == true
        {
            testURL = url.absoluteString
        } else if useTcp {
            testURL = "https://www.gstatic.com/generate_204"
        } else {
            errorText = "Некорректный URL проверки (Настройки)"
            return
        }
        let gen = pingGeneration
        pingingIDs.insert(server.id)
        Task.detached { [weak self] in
            let (ms, err) = await Self.measure(
                configJSON: server.configJSON,
                testURL: testURL,
                tcp: useTcp
            )
            await MainActor.run {
                guard let self else { return }
                self.pingingIDs.remove(server.id)
                guard self.pingGeneration == gen else { return }
                self.pings[server.id] = ms
                if ms == -1, let err {
                    self.pingErrors[server.id] = err
                } else {
                    self.pingErrors[server.id] = nil
                }
            }
        }
    }

    /// Сортировка серверов ВНУТРИ каждой подписки (по пингу, стабильно)
    private func sortServersByPing() {
        let latency: (ServerItem) -> Int = { [pings] server in
            pings[server.id].flatMap { $0 >= 0 ? $0 : nil } ?? .max
        }
        for (index, sub) in subs.enumerated() {
            let items = sub.servers.map {
                ServerItem(id: $0.id, subID: sub.id, name: $0.name, configJSON: $0.json, desc: $0.desc)
            }
            let ordered = items.enumerated()
                .sorted { (a, b) -> Bool in
                    let la = latency(a.element), lb = latency(b.element)
                    return la < lb || (la == lb && a.offset < b.offset)
                }
                .map(\.element)
            guard ordered.map(\.id) != items.map(\.id) else { continue }
            subs[index].servers = ordered.map {
                SavedServer(id: $0.id, name: $0.name, json: $0.configJSON, desc: $0.desc)
            }
        }
    }

    /// Выбрать способ замера: tcp-режим и не UDP-only -> TCPing, иначе ядро.
    /// Обёртки naive/mieru пингуются ядром (pingOne строит профильный диал
    /// локально, без адаптера туннеля); в tcp-режиме TCPing для них доступен
    /// через tcpTarget (mieru:// без порта и диапазоны — fallback в ядро).
    /// Обёртки awg/openflux всегда уходят в ядерный пинг (udpOnly у awg,
    /// зашифрованный payload у openflux).
    nonisolated private static func measure(
        configJSON: String,
        testURL: String,
        tcp: Bool
    ) async -> (Int, String?) {
        if tcp, let target = Self.tcpTarget(from: configJSON), !target.udpOnly {
            return await Self.tcpPing(address: target.address, port: target.port)
        }
        return await Self.ping(configJSON: configJSON, testURL: testURL)
    }

    nonisolated private static func ping(configJSON: String, testURL: String) async -> (Int, String?) {
        await withCheckedContinuation { continuation in
            DispatchQueue.global(qos: .userInitiated).async {
                continuation.resume(returning: pingBlocking(configJSON: configJSON, testURL: testURL))
            }
        }
    }

    /// Адрес и порт для TCPing (только tcp-режим): naive-обёртка
    /// {"naive":{server,port}} (пингуем сам naive-сервер), mieru-обёртка
    /// {"mieru":{url}} — только mierus:// (host + порт из query "port");
    /// для mieru:// (base64) и диапазонов портов TCPing недоступен — замер
    /// уходит в ядерный пинг (pingOne). awg-обёртка — host/port из
    /// awgLinkInfo, но udpOnly=true (AWG UDP-only): замер уходит в ядерный
    /// пинг. openflux-обёртка — host внутри зашифрованного payload,
    /// TCPing недоступен (nil — замер уходит в ядерный пинг). Либо первый
    /// не-freedom/blackhole outbound из конфига Xray.
    /// udpOnly = true (hysteria) — TCPing неприменим, только ядро.
    nonisolated private static func tcpTarget(from configJSON: String) -> (address: String, port: Int, udpOnly: Bool)? {
        if let data = configJSON.data(using: .utf8),
           let root = try? JSONSerialization.jsonObject(with: data, options: []) as? [String: Any],
           let naive = root["naive"] as? [String: Any],
           let server = naive["server"] as? String, !server.isEmpty,
           let port = naive["port"] as? Int, port > 0
        {
            return (server, port, false)
        }
        // Обёртка mieru: TCPing только для mierus:// — host и порт из query "port".
        // Порт не задан или диапазон ("8000-9000") — TCPing недоступен.
        if let data = configJSON.data(using: .utf8),
           let root = try? JSONSerialization.jsonObject(with: data, options: []) as? [String: Any],
           let mieru = root["mieru"] as? [String: Any],
           let urlStr = mieru["url"] as? String, !urlStr.isEmpty
        {
            guard urlStr.lowercased().hasPrefix("mierus://") else { return nil }
            guard let comps = URLComponents(string: urlStr),
                  let host = comps.host, !host.isEmpty,
                  let items = comps.queryItems,
                  let portStr = items.first(where: { $0.name == "port" })?.value,
                  let port = Int(portStr), port > 0, port <= 65535
            else { return nil }
            return (host, port, false)
        }
        // Обёртка openflux: host внутри зашифрованного payload (base64+
        // deflate) — извлечь нельзя, TCPing недоступен, замер уходит
        // в ядерный пинг
        if let data = configJSON.data(using: .utf8),
           let root = try? JSONSerialization.jsonObject(with: data, options: []) as? [String: Any],
           let openflux = root["openflux"] as? [String: Any],
           let urlStr = openflux["url"] as? String, !urlStr.isEmpty
        {
            return nil
        }
        // Обёртка awg: host/port через awgLinkInfo; AWG — UDP-only, TCPing
        // неприменим (udpOnly=true) — замер уйдёт в ядерный пинг
        if let data = configJSON.data(using: .utf8),
           let root = try? JSONSerialization.jsonObject(with: data, options: []) as? [String: Any],
           let awg = root["awg"] as? [String: Any],
           let urlStr = awg["url"] as? String, !urlStr.isEmpty
        {
            guard let info = awgLinkInfoJSON(urlStr), info["error"] == nil,
                  let host = info["host"] as? String, !host.isEmpty,
                  let port = info["port"] as? Int, port > 0, port <= 65535
            else { return nil }
            return (host, port, true)
        }
        guard
            let data = configJSON.data(using: .utf8),
            let root = try? JSONSerialization.jsonObject(with: data, options: []) as? [String: Any],
            let outbounds = root["outbounds"] as? [[String: Any]]
        else { return nil }

        var protocolName = ""
        var address = ""
        var port = 0
        var streamNetwork = ""
        for outbound in outbounds {
            let proto = (outbound["protocol"] as? String) ?? ""
            if proto == "freedom" || proto == "blackhole" { continue }
            protocolName = proto
            if let settings = outbound["settings"] as? [String: Any] {
                if let vnext = settings["vnext"] as? [[String: Any]],
                   let first = vnext.first,
                   let addrs = first["address"] as? [String],
                   let addr = addrs.first
                {
                    address = addr
                    port = Int((first["port"] as? Int) ?? 0)
                } else if let vnext = settings["vnext"] as? [[String: Any]],
                          let first = vnext.first,
                          let addr = first["address"] as? String
                {
                    address = addr
                    port = Int((first["port"] as? Int) ?? 0)
                } else if let servers = settings["servers"] as? [[String: Any]],
                          let first = servers.first
                {
                    address = (first["address"] as? String) ?? ""
                    port = Int((first["port"] as? Int) ?? 0)
                } else if let addr = settings["address"] as? String {
                    address = addr
                    port = Int((settings["port"] as? Int) ?? 0)
                }
            }
            if let stream = outbound["streamSettings"] as? [String: Any],
               let network = stream["network"] as? String
            {
                streamNetwork = network
            }
            break
        }
        guard !address.isEmpty, port > 0 else { return nil }
        let udpOnly = protocolName == "hysteria" || streamNetwork == "hysteria"
        return (address, port, udpOnly)
    }

    /// TCPing: RTT до TCP-порта (мс), без ядра. Таймаут 4 с.
    /// NWConnection живёт на одной очереди; continuation resume'ится один раз.
    nonisolated private static func tcpPing(address: String, port: Int) async -> (Int, String?) {
        guard let rawPort = UInt16(exactly: port), rawPort > 0,
              let endpointPort = NWEndpoint.Port(rawValue: rawPort)
        else { return (-1, "TCPing: некорректный порт") }
        return await withCheckedContinuation { continuation in
            let state = TcpPingState()
            state.continuation = continuation
            let queue = DispatchQueue(label: "ru.gerrockz.kagi.tcpPing", qos: .userInitiated)
            queue.async {
                let connection = NWConnection(
                    host: NWEndpoint.Host(address),
                    port: endpointPort,
                    using: .tcp
                )
                // NWConnection non-Sendable: замыкания-обработчики живут на той же очереди
                let box = UnsafeBox(value: connection)
                connection.stateUpdateHandler = { connState in
                    switch connState {
                    case .ready:
                        Self.finishTcpPing(state: state, ms: Int(Date().timeIntervalSince(state.start) * 1000), connection: box.value)
                    case .failed:
                        Self.finishTcpPing(state: state, ms: -1, connection: box.value)
                    default:
                        break
                    }
                }
                connection.start(queue: queue)
                queue.asyncAfter(deadline: .now() + 4) {
                    Self.finishTcpPing(state: state, ms: -1, connection: box.value)
                }
            }
        }
    }

    private static func finishTcpPing(state: TcpPingState, ms: Int, connection: NWConnection) {
        guard !state.resumed else {
            connection.cancel()
            return
        }
        state.resumed = true
        connection.cancel()
        state.continuation?.resume(returning: (ms, ms == -1 ? "TCPing: таймаут или отказ порта" : nil))
        state.continuation = nil
    }

    private static func pingBlocking(configJSON: String, testURL: String) -> (Int, String?) {
        configJSON.withCString { cfg in
            testURL.withCString { url in
                var err: UnsafeMutablePointer<CChar>?
                let ms = pingConfig2(
                    UnsafeMutablePointer(mutating: cfg),
                    UnsafeMutablePointer(mutating: url),
                    &err
                )
                let errText: String?
                if let err {
                    errText = String(cString: err)
                    freeString(err)
                } else {
                    errText = nil
                }
                return (Int(ms), errText)
            }
        }
    }

    func toggle() {
        if starting { return }
        if isConnected || isTransitioning {
            // Явное отключение не должно переподключаться
            pendingReconnect = false
            restartAfterStop = false
            activeServerID = nil
            activeOpenFluxServerID = nil
            activeAutoSubID = nil
            for key in ["activeServerID", "activeOpenFluxServerID", "activeAutoSubID"] {
                UserDefaults.standard.removeObject(forKey: key)
            }
            stopTunnel()
        } else {
            start()
        }
    }

    /// Все секреты всех серверов всех подписок (пароли/ключи/UUID из JSON
    /// конфигов, включая «Вручную») + diagToken. Для маскировки при шаринге
    /// журнала туннеля (TunnelLogSheet): ошибки ядра/aws-sdk могут содержать
    /// значения из конфигов.
    func collectedSecrets() -> [String] {
        var secrets: [String] = subs.flatMap { sub in
            sub.servers.flatMap { saved in
                ShareLinkParser.collectSecrets(from: saved.json)
            }
        }
        if let token = UserDefaults.standard.string(forKey: "diagToken"), !token.isEmpty {
            secrets.append(token)
        }
        return secrets
    }

    /// Переподключение к конфигу выбранного сервера: если туннель работает —
    /// армим автоперезапуск и останавливаем, иначе просто стартуем
    func reconnect() {
        if starting { return }
        if isConnected || vpnStatus == .reasserting {
            if isAutoSelected, !checkAutoComposition(autoCandidates) { return }
            restartAfterStop = true
            stopTunnel()
        } else {
            start()
        }
    }

    /// Ручное выключение: сначала сохраняем снятие onDemand,
    /// иначе система сразу поднимет туннель обратно
    private func stopTunnel() {
        guard let mgr = manager else { return }
        mgr.isOnDemandEnabled = false
        mgr.onDemandRules = nil
        mgr.saveToPreferences { [weak self] error in
            Task { @MainActor in
                if let error {
                    self?.errorText = "save error: \(error.localizedDescription)"
                }
                // Туннель останавливаем в любом случае
                mgr.connection.stopVPNTunnel()
                self?.refresh()
            }
        }
    }

    func start() {
        let candidates = isAutoSelected ? autoCandidates : []
        if isAutoSelected, !checkAutoComposition(candidates) { return }
        startGeneration += 1
        let gen = startGeneration
        // Этот старт собирает конфиг из актуального json выбранного сервера:
        // правки, случившиеся до этого момента, в нём уже учтены. Правка
        // во время этого старта выставит editedDuringStart заново
        // (см. updateS3Server)
        editedDuringStart = false
        // До успеха активного конфига нет
        activeServerID = nil
        activeOpenFluxServerID = nil
        activeAutoSubID = nil
        for key in ["activeServerID", "activeOpenFluxServerID", "activeAutoSubID"] {
            UserDefaults.standard.removeObject(forKey: key)
        }
        var config: String
        let name: String
        // payload авто-туннеля с адаптерами: его Xray-часть подготовлена
        // prepareConfig ДО упаковки — внешний guard ниже такой payload
        // не трогает (в adapters есть ключи "naive"/"mieru"/"awg"/"openflux")
        var isAutoPayload = false
        // Серверы, чьи pending-cookies OpenFlux влиты в конфиг: после
        // успешного старта сохранённое удаляем (сид уже в расширении)
        var pendingCookieServerIDs: [UUID] = []
        let autoSubID = isAutoSelected ? activeSubID : nil
        let applyingSubID = isAutoSelected ? autoSubID : selectedServer?.subID
        let applyingSubUpdates = pendingSubUpdates.filter { applyingSubID == nil || $0.key == applyingSubID }
        let wrapperType: String?
        let openFluxServerID: UUID?
        var wrapperNeedsGeoData = false
        var autoHosts: [String: [String: String]] = [:]
        if isAutoSelected {
            guard let auto = buildAutoConfig(candidates) else {
                errorText = "Не удалось собрать авто-конфиг"
                return
            }
            name = "Авто"
            wrapperType = nil
            openFluxServerID = auto.openFluxServerID
            pendingCookieServerIDs = auto.cookieServerIDs
            autoHosts = auto.hosts
            if auto.adapters.isEmpty {
                // авто без обёрток — обычная строка Xray-конфига
                config = auto.xray
            } else {
                // prepareConfig — к Xray-части ДО упаковки в payload
                let prepared = Self.prepareConfig(auto.xray, routingDNS: routingDNS, isAuto: true)
                if let err = prepared.error {
                    errorText = err
                    return
                }
                guard let xrayData = prepared.config.data(using: .utf8),
                      let xrayObj = (try? JSONSerialization.jsonObject(with: xrayData)) as? [String: Any],
                      let payloadData = try? JSONSerialization.data(withJSONObject: [
                          "autoTunnel": true,
                          "adapters": auto.adapters,
                          "xray": xrayObj,
                      ]),
                      let payload = String(data: payloadData, encoding: .utf8)
                else {
                    errorText = "Не удалось собрать авто-конфиг"
                    return
                }
                config = payload
                isAutoPayload = true
            }
        } else {
            guard let server = selectedServer else {
                errorText = "Выберите сервер"
                return
            }
            config = server.configJSON
            name = server.name
            let root = (try? JSONSerialization.jsonObject(with: Data(config.utf8))) as? [String: Any]
            wrapperType = root.flatMap { ShareLinkParser.wrapperType(in: $0) }
            openFluxServerID = wrapperType == "openflux" ? server.id : nil
            // Pending-cookies OpenFlux: обёртка получает поле "cookies"
            // (собраны в WebView, когда туннель был недоступен)
            if let openFluxServerID {
                let pending = OpenFluxPendingCookies.load(serverID: openFluxServerID)
                config = Self.bindOpenFluxProfile(config, serverID: openFluxServerID, pending: pending)
                if pending != nil { pendingCookieServerIDs = [server.id] }
            }
        }
        // Режимы с гео-правилами (RU-режимы, globalProxy+splitDNS) требуют геобаз в App Group
        if routingDNS.needsGeoData,
           geo.appGroupAvailable, !geo.isReady {
            errorText = "Сначала загрузите геобазы в настройках"
            return
        }
        // «Свой сервер» DNS: пустой адрес даст глухую ошибку резолвинга в ядре — ловим до запуска
        if routingDNS.mode != "panel", routingDNS.remoteDNSPreset == "custom",
           routingDNS.customDNSAddress.trimmingCharacters(in: .whitespaces).isEmpty {
            errorText = "Укажите адрес DNS-сервера"
            return
        }
        // У обёрток Xray-конфиг строится после запуска локального SOCKS.
        if !isAutoPayload, wrapperType != nil {
            if routingDNS.mode != "panel" || !routingDNS.customRules.isEmpty {
                guard let data = config.data(using: .utf8),
                      var wrapper = (try? JSONSerialization.jsonObject(with: data)) as? [String: Any]
                else {
                    errorText = "Некорректная конфигурация сервера"
                    return
                }
                wrapper["kagiRouting"] = Self.routingOptions(routingDNS, isAuto: false)
                guard let prepared = try? JSONSerialization.data(withJSONObject: wrapper),
                      let json = String(data: prepared, encoding: .utf8)
                else {
                    errorText = "Не удалось подготовить конфиг маршрутизации"
                    return
                }
                config = json
                wrapperNeedsGeoData = routingDNS.needsGeoData
            }
        } else if !isAutoPayload {
            let prepared = Self.prepareConfig(config, routingDNS: routingDNS, isAuto: isAutoSelected)
            if let err = prepared.error {
                errorText = err
                return
            }
            config = prepared.config
        }
        let mgr = manager ?? NETunnelProviderManager()
        let proto = NETunnelProviderProtocol()
        proto.providerBundleIdentifier = "ru.gerrockz.kagi.PacketTunnel"
        proto.serverAddress = name
        // diagToken — токен диагностического HTTP-сервера расширения
        // (TunnelLogStore): приложение кладёт, расширение использует для
        // авторизации GET /log
        // blockIPv6 — !routingDNS.ipv6Enabled: расширение выставляет
        // setIPv6Block ДО запуска ядра (инъекция ::/0 -> blackhole)
        proto.providerConfiguration = [
            "config": config,
            "diagToken": TunnelLogStore.diagToken,
            "blockIPv6": !routingDNS.ipv6Enabled,
            "geoAutoUpdate": routingDNS.geoAutoUpdate,
            "geoUpdateIntervalDays": routingDNS.geoUpdateIntervalDays,
            "wrapperNeedsGeoData": wrapperNeedsGeoData,
            "autoHosts": autoHosts,
        ]
        mgr.protocolConfiguration = proto
        mgr.localizedDescription = "Kagi"
        mgr.isEnabled = true
        mgr.isOnDemandEnabled = autoReconnect
        mgr.onDemandRules = autoReconnect ? [NEOnDemandRuleConnect()] : nil

        starting = true
        // id выбранного сервера на момент сборки конфига — станет activeServerID при успехе
        let serverID = selectedID
        let cookieServerIDs = pendingCookieServerIDs
        let box = UnsafeBox(value: mgr)
        mgr.saveToPreferences { [weak self] error in
            let errText = error?.localizedDescription
            Task { @MainActor in
                guard let self else { return }
                guard gen == self.startGeneration else { return }
                if let errText {
                    // saveToPreferences не удался — цепочка завершается здесь
                    self.starting = false
                    self.errorText = "save error: \(errText)"
                    return
                }
                box.value.loadFromPreferences { _ in
                    Task { @MainActor in
                        guard gen == self.startGeneration else { return }
                        do {
                            try box.value.connection.startVPNTunnel()
                            self.starting = false
                            self.errorText = nil
                            self.restartAfterStop = false
                            self.activeServerID = serverID
                            self.activeOpenFluxServerID = openFluxServerID
                            self.activeAutoSubID = autoSubID
                            for (id, revision) in applyingSubUpdates where self.pendingSubUpdates[id] == revision {
                                self.pendingSubUpdates[id] = nil
                            }
                            UserDefaults.standard.set(serverID?.uuidString, forKey: "activeServerID")
                            UserDefaults.standard.set(openFluxServerID?.uuidString, forKey: "activeOpenFluxServerID")
                            UserDefaults.standard.set(autoSubID?.uuidString, forKey: "activeAutoSubID")
                            // Cookies засеяны в cookie-store расширения при
                            // старте адаптера — дубли при повторном старте
                            // не страшны, сохранённое убираем
                            for id in cookieServerIDs {
                                OpenFluxPendingCookies.remove(serverID: id)
                            }
                            // Конфиг, работающий в туннеле, отстал от выбора:
                            // смена сервера за время асинхронного окна старта
                            // (selectedID != serverID) или правка выбранного
                            // сервера во время старта при неизменном id
                            // (editedDuringStart). refresh() по connected
                            // сам переподключит к актуальному конфигу
                            self.pendingReconnect = self.selectedID != serverID
                                || (self.isAutoSelected && self.activeSubID != autoSubID)
                                || self.editedDuringStart
                            self.manager = box.value
                            self.refresh()
                        } catch {
                            self.starting = false
                            self.errorText = "start error: \(error.localizedDescription)"
                        }
                    }
                }
            }
        }
    }

    /// Влить pending-cookies в обёртку {"openflux":{…}} как поле
    /// "cookies": {"<carrier>":"<строка>"}; при ошибке — исходный конфиг
    private static func bindOpenFluxProfile(
        _ configJSON: String,
        serverID: UUID,
        pending: (carrier: String, cookie: String)?
    ) -> String {
        guard let data = configJSON.data(using: .utf8),
              var root = (try? JSONSerialization.jsonObject(with: data)) as? [String: Any],
              var openflux = root["openflux"] as? [String: Any]
        else { return configJSON }
        openflux["profileID"] = serverID.uuidString
        if let pending {
            var cookies = openflux["cookies"] as? [String: String] ?? [:]
            cookies[pending.carrier] = pending.cookie
            openflux["cookies"] = cookies
        }
        root["openflux"] = openflux
        guard let out = try? JSONSerialization.data(withJSONObject: root),
              let json = String(data: out, encoding: .utf8)
        else { return configJSON }
        return json
    }

    /// Маршрутизация/DNS: применяет prepareXrayConfig к собранному конфигу.
    /// Возвращает (config, error): при ошибке config — исходный, error — текст.
    private static func routingOptions(_ routingDNS: RoutingDNSSettings, isAuto: Bool) -> [String: Any] {
        var options: [String: Any] = ["mode": routingDNS.mode]
        if isAuto { options["proxyBalancerTag"] = "balance" }
        options["customRules"] = routingDNS.customRules.map(\.config)
        options["managedDNS"] = ["preset": routingDNS.remoteDNSPreset, "customAddress": routingDNS.customDNSAddress, "split": routingDNS.splitDNS]
        return options
    }

    private static func prepareConfig(
        _ config: String,
        routingDNS: RoutingDNSSettings,
        isAuto: Bool
    ) -> (config: String, error: String?) {
        guard routingDNS.mode != "panel" || !routingDNS.customRules.isEmpty else { return (config, nil) }
        guard let data = try? JSONSerialization.data(withJSONObject: routingOptions(routingDNS, isAuto: isAuto)),
              let optionsJSON = String(data: data, encoding: .utf8)
        else { return (config, "Не удалось подготовить конфиг маршрутизации") }

        let (outPtr, errPtr) = config.withCString { cfgPtr in
            optionsJSON.withCString { optsPtr in
                var err: UnsafeMutablePointer<CChar>?
                let out = prepareXrayConfig(
                    UnsafeMutablePointer(mutating: cfgPtr),
                    UnsafeMutablePointer(mutating: optsPtr),
                    &err
                )
                return (out, err)
            }
        }
        var errText: String?
        if let errPtr {
            errText = String(cString: errPtr)
            freeString(errPtr)
        }
        if let outPtr {
            let prepared = String(cString: outPtr)
            freeString(outPtr)
            return (prepared, nil)
        }
        return (config, errText ?? "prepareXrayConfig failed")
    }
}

// MARK: - Дизайн-токены

/// RGB-компоненты 0-255 с Color/hex-конверсией
struct ColorRGB: Equatable {
    var r: Int
    var g: Int
    var b: Int

    var color: Color {
        Color(red: Double(r) / 255, green: Double(g) / 255, blue: Double(b) / 255)
    }

    var hex: String {
        String(format: "#%02X%02X%02X", r, g, b)
    }

    /// "#RRGGBB" или "RRGGBB" (регистр неважен); nil — невалиден
    static func parse(hex raw: String) -> ColorRGB? {
        var text = raw.trimmingCharacters(in: .whitespacesAndNewlines)
        if text.hasPrefix("#") { text = String(text.dropFirst()) }
        guard text.count == 6, text.allSatisfy({ $0.isHexDigit }) else { return nil }
        let value = UInt64(text, radix: 16) ?? 0
        return ColorRGB(
            r: Int((value >> 16) & 0xFF),
            g: Int((value >> 8) & 0xFF),
            b: Int(value & 0xFF)
        )
    }
}

/// Настройки оформления: акцент и цвет кольца подключения в RGB,
/// хранятся в UserDefaults (ключ — наличие = «изменён пользователем»).
/// Семантические цвета состояний (transitioning/disconnected/ошибки) не
/// настраиваются. Инжектится из RootView как environmentObject.
@MainActor
final class ThemeSettings: ObservableObject {
    /// Нежный персиковый #FFBE98: читается и на тёмном, и на светлом
    static let peach = ColorRGB(r: 0xFF, g: 0xBE, b: 0x98)
    static let defaultAccent = ColorRGB(r: 0xFF, g: 0xBE, b: 0x98)
    static let defaultRing = ColorRGB(r: 0xFF, g: 0xBE, b: 0x98)

    private static let accentKey = "theme.accent.rgb"
    private static let ringKey = "theme.ring.rgb"

    @Published var accent: ColorRGB {
        didSet {
            guard oldValue != accent else { return }
            UserDefaults.standard.set("\(accent.r),\(accent.g),\(accent.b)", forKey: Self.accentKey)
        }
    }

    @Published var ring: ColorRGB {
        didSet {
            guard oldValue != ring else { return }
            UserDefaults.standard.set("\(ring.r),\(ring.g),\(ring.b)", forKey: Self.ringKey)
        }
    }

    /// Изменён ли пользователем (есть сохранённое значение)
    var accentCustom: Bool { UserDefaults.standard.string(forKey: Self.accentKey) != nil }
    var ringCustom: Bool { UserDefaults.standard.string(forKey: Self.ringKey) != nil }

    var accentColor: Color { accent.color }
    var ringColor: Color { ring.color }

    init() {
        accent = Self.load(Self.accentKey) ?? Self.defaultAccent
        ring = Self.load(Self.ringKey) ?? Self.defaultRing
    }

    private static func load(_ key: String) -> ColorRGB? {
        guard let raw = UserDefaults.standard.string(forKey: key) else { return nil }
        let parts = raw.split(separator: ",").compactMap { Int($0) }
        guard parts.count == 3,
              parts.allSatisfy({ (0...255).contains($0) })
        else { return nil }
        return ColorRGB(r: parts[0], g: parts[1], b: parts[2])
    }

    func reset() {
        UserDefaults.standard.removeObject(forKey: Self.accentKey)
        UserDefaults.standard.removeObject(forKey: Self.ringKey)
        accent = Self.defaultAccent
        ring = Self.defaultRing
    }
}

enum Theme {
    /// Дефолтный фирменный акцент (персиковый); настраиваемый — ThemeSettings
    static let accent = Color(red: 1.0, green: 190.0 / 255, blue: 152.0 / 255)
    static let connected = Color(red: 0.25, green: 0.82, blue: 0.45)
    static let disconnected = Color.gray
    static let transitioning = Color.orange
    /// Фон карточек-метрик (главный экран)
    static let cardBackground = Color(.secondarySystemBackground)

    /// Длительность сессии: мм:сс / ч:мм:сс
    static func sessionDuration(_ interval: TimeInterval) -> String {
        let total = max(0, Int(interval))
        let hours = total / 3600
        let minutes = total % 3600 / 60
        let seconds = total % 60
        return hours > 0
            ? String(format: "%d:%02d:%02d", hours, minutes, seconds)
            : String(format: "%02d:%02d", minutes, seconds)
    }

    /// Скорость: байты/с -> «КБ/с»/«МБ/с»; nil — «—»
    static func speedText(_ bytesPerSec: Int?) -> String {
        guard let bytes = bytesPerSec, bytes >= 0 else { return "—" }
        if bytes >= 1_048_576 {
            return String(format: "%.1f МБ/с", Double(bytes) / 1_048_576)
        }
        if bytes >= 1024 {
            return String(format: "%.0f КБ/с", Double(bytes) / 1024)
        }
        return "\(bytes) Б/с"
    }

    /// Байты -> «1,2 ГБ» (memory-style: КБ/МБ/ГБ по 1024)
    static func bytesText(_ value: Int64) -> String {
        let formatter = ByteCountFormatter()
        formatter.countStyle = .memory
        return formatter.string(fromByteCount: value)
    }
}

extension View {
    /// Строка-карточка (настройки/OpenFlux): фон карточки, без разделителя
    func cardRow() -> some View {
        listRowBackground(Theme.cardBackground)
            .listRowSeparator(.hidden)
    }
}

// MARK: - Корень

struct RootView: View {
    @StateObject private var vm = VM()
    @StateObject private var theme = ThemeSettings()
    @Environment(\.scenePhase) private var scenePhase
    /// Роутер quick actions: событие может прийти до первого рендера
    /// (холодный старт), поэтому наблюдаем общий синглтон
    @ObservedObject private var quickActions = QuickActionRouter.shared

    var body: some View {
        TabView(selection: $vm.selectedTab) {
            HomeView()
                .tabItem { Label("Главная", systemImage: "power") }
                .tag(0)
            ServersView()
                .tabItem { Label("Серверы", systemImage: "server.rack") }
                .tag(1)
            SettingsView(geo: vm.geo)
                .tabItem { Label("Настройки", systemImage: "gearshape") }
                .tag(2)
        }
        .tint(theme.accentColor)
        .environmentObject(vm)
        .environmentObject(theme)
        .onAppear {
            // Автообновление подписок при первом открытии
            if vm.autoUpdateSubs {
                vm.refreshStaleSubscriptions()
            }
            // Динамические пункты меню иконки: до первого запуска показываются
            // статичные из Info.plist, теперь заголовок toggle отражает статус
            QuickActions.updateShortcutItems(for: vm.vpnStatus)
            // Quick action холодного старта накоплен роутером до onAppear
            handleQuickAction()
        }
        .onChange(of: scenePhase) { _, newPhase in
            // Возврат в .active — обновляем устаревшие подписки
            if newPhase == .active {
                if vm.autoUpdateSubs {
                    vm.refreshStaleSubscriptions()
                }
                // Заголовок/иконка toggle-пункта могли устареть за паузу
                QuickActions.updateShortcutItems(for: vm.vpnStatus)
            }
        }
        .onChange(of: vm.vpnStatus) { _, status in
            // «Подключить VPN» <-> «Отключить VPN» в меню иконки
            QuickActions.updateShortcutItems(for: status)
        }
        .onChange(of: quickActions.pending) { _, _ in
            handleQuickAction()
        }
    }

    /// Выполняет накопленный quick action. consume() забирает действие
    /// ровно один раз — повторный вызов (onChange при очистке pending)
    /// ничего не выполняет.
    private func handleQuickAction() {
        guard let action = quickActions.consume() else { return }
        Task {
            switch action {
            case .connectVPN, .disconnectVPN:
                vm.selectedTab = 0
                // На холодном старте manager ещё nil: ждём первичный
                // loadManager(), иначе stopTunnel молча выйдет по guard
                await vm.awaitManagerLoaded()
                vm.refresh()
                let canStop = vm.isConnected || vm.isTransitioning
                if (action == .disconnectVPN) == canStop { vm.toggle() }
            case .reconnect:
                vm.selectedTab = 0
                await vm.awaitManagerLoaded()
                vm.reconnect()
            case .selectServer:
                if vm.selectedServer != nil || vm.isAutoSelected {
                    vm.selectedTab = 0
                    vm.showServerPicker = true
                } else {
                    // Как в serverCard: без серверов sheet пуст — на вкладку «Серверы»
                    vm.selectedTab = 1
                }
            case .refreshSubs:
                vm.selectedTab = 1
                vm.refreshAllSubscriptions()
            }
        }
    }
}

// MARK: - Главная

struct PingBadge: View {
    let ms: Int?
    let pinging: Bool

    var body: some View {
        if let ms {
            Text(ms >= 0 ? "🚀 \(ms) мс" : "😞")
                .font(.caption)
                .foregroundStyle(ms >= 0 ? .primary : .secondary)
        } else if pinging {
            ProgressView().controlSize(.mini)
        } else {
            Text("—")
                .font(.caption)
                .foregroundStyle(.tertiary)
        }
    }
}

struct ProtocolBadge: View {
    let name: String

    private var color: Color {
        switch name {
        case "naive": return .orange
        case "mieru": return .teal
        case "awg": return .indigo
        case "openflux": return .mint
        case "vless": return .blue
        case "vmess": return .cyan
        case "trojan": return .green
        case "shadowsocks": return .purple
        case "hy2": return .pink
        case "s3": return .brown
        default: return .gray
        }
    }

    var body: some View {
        Text(name.uppercased())
            .font(.caption2)
            .fontWeight(.semibold)
            .padding(.horizontal, 6)
            .padding(.vertical, 2)
            .foregroundStyle(color)
            .background(color.opacity(0.18), in: Capsule())
    }
}

/// Метка «Experimental»: экспериментальные протоколы (S3/fedarisha)
struct ExperimentalBadge: View {
    var body: some View {
        Text("Experimental")
            .font(.caption2)
            .fontWeight(.semibold)
            .padding(.horizontal, 6)
            .padding(.vertical, 2)
            .foregroundStyle(.orange)
            .background(Color.orange.opacity(0.18), in: Capsule())
    }
}

/// Строка сервера (ServersView / ServerPickerView): бейдж протокола, имя +
/// описание хоста (meta.serverDescription панели), пинг и индикатор выбора.
/// Карточный стиль; выбранная строка — фон/обводка акцентом.
/// S3: метка Experimental, вместо пинга — прочерк (проверка = платные
/// S3-запросы).
struct ServerRow: View {
    @EnvironmentObject private var theme: ThemeSettings
    let server: ServerItem
    let isSelected: Bool
    let ping: Int?
    let pingError: String?
    let pinging: Bool

    private var isS3: Bool { server.protocolName == "s3" }

    var body: some View {
        HStack(spacing: 8) {
            HStack(spacing: 4) {
                ProtocolBadge(name: server.protocolName)
                if isS3 { ExperimentalBadge() }
            }
            VStack(alignment: .leading, spacing: 1) {
                Text(server.name)
                    .foregroundStyle(.primary)
                if let desc = server.desc, !desc.isEmpty {
                    Text(desc)
                        .font(.caption)
                        .foregroundStyle(.secondary)
                        .lineLimit(2)
                }
                if isS3 {
                    Text("Экстренный резерв, очень низкая скорость · не пингуется (платные S3-запросы)")
                        .font(.caption2)
                        .foregroundStyle(.tertiary)
                }
                if let pingError {
                    Text(pingError)
                        .font(.caption2)
                        .foregroundStyle(.red.opacity(0.8))
                        .lineLimit(2)
                }
            }
            Spacer()
            PingBadge(ms: isS3 ? nil : ping, pinging: isS3 ? false : pinging)
            if isSelected {
                Image(systemName: "checkmark.circle.fill")
                    .foregroundStyle(theme.accentColor)
            }
        }
        .padding(7)
        .background(
            RoundedRectangle(cornerRadius: 16)
                .fill(isSelected ? theme.accentColor.opacity(0.08) : Theme.cardBackground)
        )
        .overlay(
            RoundedRectangle(cornerRadius: 16)
                .strokeBorder(
                    isSelected ? theme.accentColor.opacity(0.35) : Color.clear,
                    lineWidth: 1
                )
        )
    }
}

/// Счётчики трафика туннеля: GET /traffic диагностического HTTP-сервера
/// расширения (127.0.0.1:19777, тот же токен, что у журнала/OpenFlux) —
/// {"uplink","downlink"} байтов накопительно с старта туннеля (нули, когда
/// туннель не поднят). Опрос раз в 1 с, дельта -> скорость; ошибки сети —
/// молчаливый пропуск тика. Живёт, пока главный экран видим и VPN
/// connected (start/stop из HomeView).
@MainActor
final class TrafficStatsModel: ObservableObject {
    @Published private(set) var uplinkPerSec: Int?
    @Published private(set) var downlinkPerSec: Int?
    @Published private(set) var sessionUplink: Int?
    @Published private(set) var sessionDownlink: Int?

    private var pollTask: Task<Void, Never>?
    private var lastSample: (up: Int, down: Int, at: Date)?

    func start() {
        guard pollTask == nil else { return }
        pollTask = Task { [weak self] in
            while !Task.isCancelled {
                await self?.sample()
                try? await Task.sleep(nanoseconds: 1_000_000_000)
            }
        }
    }

    func stop() {
        pollTask?.cancel()
        pollTask = nil
        lastSample = nil
        uplinkPerSec = nil
        downlinkPerSec = nil
    }

    private func sample() async {
        guard let counters = await Self.readCounters() else { return }
        sessionUplink = counters.up
        sessionDownlink = counters.down
        if let last = lastSample {
            let seconds = max(0.25, Date().timeIntervalSince(last.at))
            uplinkPerSec = Int(Double(counters.up - last.up) / seconds)
            downlinkPerSec = Int(Double(counters.down - last.down) / seconds)
        }
        lastSample = (counters.up, counters.down, Date())
    }

    private static func readCounters() async -> (up: Int, down: Int)? {
        guard let request = DiagHTTP.makeRequest(path: "/traffic") else { return nil }
        guard let (data, response) = try? await URLSession.shared.data(for: request),
              let http = response as? HTTPURLResponse, http.statusCode == 200,
              let obj = try? JSONSerialization.jsonObject(with: data) as? [String: Any],
              let up = (obj["uplink"] as? NSNumber)?.intValue,
              let down = (obj["downlink"] as? NSNumber)?.intValue
        else { return nil }
        return (up, down)
    }
}

/// Карточка-метрика главного экрана: заголовок с иконкой + контент,
/// единый стиль (скругление 16, фон Theme.cardBackground, padding 12)
struct MetricCard<Content: View>: View {
    private let title: String
    private let icon: String
    private let content: Content

    init(title: String, icon: String, @ViewBuilder content: () -> Content) {
        self.title = title
        self.icon = icon
        self.content = content()
    }

    var body: some View {
        VStack(alignment: .leading, spacing: 8) {
            Label(title, systemImage: icon)
                .font(.caption)
                .foregroundStyle(.secondary)
            content
                .frame(maxWidth: .infinity, alignment: .leading)
        }
        .padding(12)
        .background(Theme.cardBackground, in: RoundedRectangle(cornerRadius: 16))
    }
}

struct HomeView: View {
    @EnvironmentObject private var vm: VM
    @EnvironmentObject private var theme: ThemeSettings
    @Environment(\.scenePhase) private var scenePhase
    @StateObject private var traffic = TrafficStatsModel()
    @State private var autoTargetTag: String?
    @State private var sessionEvents: [TunnelSessionEvent] = []

    private var ringColor: Color {
        if vm.isConnected { return theme.ringColor }
        if vm.isTransitioning { return Theme.transitioning }
        return Theme.disconnected
    }

    private var hasServers: Bool {
        vm.selectedServer != nil || vm.isAutoSelected
    }

    var body: some View {
        NavigationStack {
            ScrollView {
                VStack(spacing: 16) {
                    heroRing
                    Text(statusText(vm.vpnStatus))
                        .font(.title3.weight(.semibold))
                        .foregroundStyle(ringColor)
                    LazyVGrid(columns: [GridItem(.flexible()), GridItem(.flexible())], spacing: 12) {
                        speedCard
                        sessionCard
                        serverCard
                        subscriptionCard
                    }
                    banners
                }
                .padding(.horizontal)
                .padding(.top, 8)
                .padding(.bottom, 24)
            }
            .navigationTitle("Kagi")
            .sheet(isPresented: $vm.showServerPicker) {
                ServerPickerView()
                    .environmentObject(vm)
                    .environmentObject(theme)
            }
            .onAppear { syncTraffic() }
            .onDisappear { traffic.stop() }
            .onChange(of: vm.vpnStatus) { _, _ in syncTraffic() }
            .task(id: vm.isShowingActiveAuto && scenePhase == .active) {
                autoTargetTag = nil
                guard vm.isShowingActiveAuto, scenePhase == .active else { return }
                while !Task.isCancelled {
                    let target: [String: String]? = await DiagHTTP.get("/auto-target", timeout: 1)
                    guard !Task.isCancelled else { return }
                    autoTargetTag = target?["tag"]
                    try? await Task.sleep(for: .seconds(4))
                }
            }
            .task(id: scenePhase == .active ? vm.vpnStatus : nil) {
                guard scenePhase == .active else { return }
                while !Task.isCancelled {
                    if let events = await TunnelLogStore.sessionEvents(allowHTTP: vm.isConnected), !Task.isCancelled {
                        sessionEvents = Array(events.suffix(TunnelSessionEvent.limit))
                    }
                    guard vm.isConnected || vm.isTransitioning else { break }
                    try? await Task.sleep(for: .seconds(4))
                }
            }
        }
    }

    private func syncTraffic() {
        if vm.isConnected {
            traffic.start()
        } else {
            traffic.stop()
        }
    }

    // MARK: Hero-кольцо (toggle)

    private var heroRing: some View {
        Button { vm.toggle() } label: {
            ZStack {
                Circle()
                    .stroke(ringColor.opacity(0.15), lineWidth: 14)
                    .frame(width: 210, height: 210)
                Circle()
                    .stroke(
                        AngularGradient(
                            colors: [
                                ringColor,
                                ringColor.opacity(0.55),
                                ringColor.opacity(0.12),
                                ringColor,
                            ],
                            center: .center
                        ),
                        lineWidth: 14
                    )
                    .frame(width: 210, height: 210)
                    .scaleEffect(vm.isTransitioning ? 1.04 : 1.0)
                    .animation(
                        vm.isTransitioning
                            ? .easeInOut(duration: 0.8).repeatForever(autoreverses: true)
                            : .default,
                        value: vm.isTransitioning
                    )
                if vm.isConnected || vm.isTransitioning {
                    ForEach(sessionEvents.indices, id: \.self) { index in
                        let event = sessionEvents[index]
                        Circle()
                            .fill(event.kind == .networkLost ? Color.orange : ringColor)
                            .frame(width: 5, height: 5)
                            .offset(y: -104)
                            .rotationEffect(.degrees(Double(index) * 8 + 4))
                            .accessibilityHidden(true)
                    }
                }
                VStack(spacing: 6) {
                    Image(systemName: "power")
                        .font(.system(size: 44, weight: .medium))
                        .foregroundStyle(ringColor)
                    if vm.isConnected, let since = vm.connectedAt {
                        TimelineView(.periodic(from: .now, by: 1)) { context in
                            Text(Theme.sessionDuration(context.date.timeIntervalSince(since)))
                                .font(.system(.footnote, design: .monospaced))
                                .monospacedDigit()
                                .foregroundStyle(.secondary)
                        }
                    }
                }
            }
            .shadow(color: vm.isConnected ? theme.ringColor.opacity(0.45) : .clear, radius: 18)
        }
        .buttonStyle(.plain)
        .disabled((vm.selectedServer == nil && !vm.isAutoSelected) && !vm.isConnected)
    }

    // MARK: Карточки-метрики

    private var speedCard: some View {
        MetricCard(title: "Скорость", icon: "arrow.up.arrow.down") {
            VStack(alignment: .leading, spacing: 2) {
                Text("↑ \(Theme.speedText(traffic.uplinkPerSec))")
                Text("↓ \(Theme.speedText(traffic.downlinkPerSec))")
            }
            .font(.system(.title3, design: .monospaced).weight(.semibold))
            .monospacedDigit()
            .foregroundStyle(vm.isConnected ? .primary : .secondary)
        }
    }

    private var sessionCard: some View {
        NavigationLink {
            List {
                if sessionEvents.isEmpty {
                    Text("Событий пока нет")
                        .foregroundStyle(.secondary)
                }
                ForEach(sessionEvents.reversed()) { event in
                    LabeledContent(event.sessionTitle) {
                        Text(event.time, style: .time)
                    }
                }
            }
            .navigationTitle("История сессии")
        } label: {
            MetricCard(title: "Сессия", icon: "clock") {
                VStack(alignment: .leading, spacing: 4) {
                    if vm.isConnected, let since = vm.connectedAt {
                        TimelineView(.periodic(from: .now, by: 1)) { context in
                            Text(Theme.sessionDuration(context.date.timeIntervalSince(since)))
                                .font(.system(.title3, design: .monospaced).weight(.semibold))
                                .monospacedDigit()
                        }
                    } else {
                        Text("—")
                            .font(.system(.title3, design: .monospaced).weight(.semibold))
                            .foregroundStyle(.secondary)
                    }
                    if let up = traffic.sessionUplink, let down = traffic.sessionDownlink {
                        Text("↑ \(Theme.bytesText(Int64(up))) · ↓ \(Theme.bytesText(Int64(down)))")
                            .font(.caption)
                            .foregroundStyle(.secondary)
                    } else {
                        Text("Трафик считается при подключении")
                            .font(.caption)
                            .foregroundStyle(.tertiary)
                    }
                }
            }
        }
        .buttonStyle(.plain)
        .accessibilityHint("Открывает историю сессии")
    }

    private var serverCard: some View {
        Button {
            if hasServers {
                vm.showServerPicker = true
            } else {
                vm.selectedTab = 1
            }
        } label: {
            MetricCard(title: "Сервер", icon: "server.rack") {
                if vm.isAutoSelected, let auto = vm.autoServer {
                    HStack(spacing: 6) {
                        Text(vm.activeAutoFlag(for: autoTargetTag) ?? "🚀")
                        Text(auto.name)
                            .font(.subheadline.weight(.medium))
                            .lineLimit(1)
                    }
                    Text(auto.desc ?? "")
                        .font(.caption)
                        .foregroundStyle(.secondary)
                        .lineLimit(1)
                } else if let server = vm.selectedServer {
                    let flag = ShareLinkParser.countryFlag(in: server.name)
                    let name = flag.flatMap { flag in
                        server.name.range(of: flag).map {
                            server.name.replacingCharacters(in: $0, with: "").trimmingCharacters(in: .whitespaces)
                        }
                    } ?? server.name
                    HStack(spacing: 6) {
                        if let flag { Text(flag) }
                        ProtocolBadge(name: server.protocolName)
                        if server.protocolName == "s3" { ExperimentalBadge() }
                        Text(name)
                            .font(.subheadline.weight(.medium))
                            .lineLimit(1)
                    }
                    if let desc = server.desc, !desc.isEmpty {
                        Text(desc)
                            .font(.caption)
                            .foregroundStyle(.secondary)
                            .lineLimit(1)
                    }
                    // S3 не пингуется (платные запросы) — прочерк без спиннера
                    PingBadge(
                        ms: server.protocolName == "s3" ? nil : vm.pings[server.id],
                        pinging: server.protocolName != "s3"
                            && (vm.pingingIDs.contains(server.id)
                                || (vm.pinging && vm.pings[server.id] == nil))
                    )
                } else {
                    Label("Добавьте подписку", systemImage: "plus.circle")
                        .font(.subheadline.weight(.medium))
                        .foregroundStyle(theme.accentColor)
                    Text("Или одиночную ссылку на вкладке «Серверы»")
                        .font(.caption)
                        .foregroundStyle(.secondary)
                        .lineLimit(1)
                }
            }
        }
        .buttonStyle(.plain)
    }

    @ViewBuilder
    private var subscriptionCard: some View {
        if let sub = vm.subs.first(where: { $0.id == vm.activeSubID }) {
            MetricCard(title: "Подписка", icon: "tray.full") {
                VStack(alignment: .leading, spacing: 6) {
                    Text(sub.title.isEmpty ? hostOf(sub.url) : sub.title)
                        .font(.subheadline.weight(.medium))
                        .lineLimit(1)
                    if let total = sub.trafficTotal, total > 0, let used = sub.trafficUsed {
                        ProgressView(value: Double(used), total: Double(total))
                            .tint(theme.accentColor)
                        Text("\(Theme.bytesText(used)) из \(Theme.bytesText(total))")
                            .font(.caption)
                            .foregroundStyle(.secondary)
                    } else if !sub.info.isEmpty {
                        Text(sub.info)
                            .font(.caption)
                            .foregroundStyle(.secondary)
                            .lineLimit(2)
                    }
                    if let expire = sub.expireAt {
                        let days = max(0, Int(ceil(expire.timeIntervalSinceNow / 86400)))
                        Text(days > 0 ? "до \(days) дн." : "истекла")
                            .font(.caption)
                            .foregroundStyle(days > 0 ? Color.secondary : Color.red)
                    }
                }
            }
        } else {
            MetricCard(title: "Режим", icon: "route") {
                VStack(alignment: .leading, spacing: 4) {
                    Text(routingModeName)
                        .font(.subheadline.weight(.medium))
                    Text("DNS: \(dnsPresetName)")
                        .font(.caption)
                        .foregroundStyle(.secondary)
                        .lineLimit(1)
                }
            }
        }
    }

    private var routingModeName: String {
        switch vm.routingDNS.mode {
        case "globalProxy": return "Всё через VPN"
        case "ruDirect": return "RU напрямую, остальное через VPN"
        case "ruProxy": return "RU через VPN, остальное напрямую"
        default: return "Как в конфиге панели"
        }
    }

    private var dnsPresetName: String {
        RoutingDNSPreset(rawValue: vm.routingDNS.remoteDNSPreset)?.displayName ?? vm.routingDNS.remoteDNSPreset
    }

    // MARK: Баннеры

    @ViewBuilder
    private var banners: some View {
        if let err = vm.errorText {
            bannerCard(tint: .red, icon: "exclamationmark.triangle.fill") {
                Text(err)
                    .font(.footnote)
                    .foregroundStyle(.red)
                    .multilineTextAlignment(.leading)
            }
        }
    }

    private func bannerCard<Content: View>(
        tint: Color,
        icon: String,
        @ViewBuilder content: () -> Content
    ) -> some View {
        HStack(alignment: .top, spacing: 10) {
            Image(systemName: icon)
                .foregroundStyle(tint)
            content()
        }
        .padding(12)
        .background(tint.opacity(0.1), in: RoundedRectangle(cornerRadius: 16))
    }

}

private extension TunnelSessionEvent {
    var sessionTitle: String {
        switch kind {
        case .started: return "Туннель запущен"
        case .stopped: return "Туннель остановлен"
        case .networkLost: return "Сеть недоступна"
        case .networkChanged:
            guard let from, let to, from != to else { return "Сеть изменилась" }
            return "\(from.title) → \(to.title)"
        case .recovered:
            return seconds.map { "Туннель восстановлен за \($0) с" } ?? "Туннель восстановлен"
        }
    }
}

private extension TunnelSessionEvent.Link {
    var title: String {
        switch self {
        case .wifi: return "Wi-Fi"
        case .cellular: return "Сотовая сеть"
        case .ethernet: return "Ethernet"
        case .other: return "Другая сеть"
        case .offline: return "Нет сети"
        }
    }
}

// MARK: - Выбор сервера

struct ServerPickerView: View {
    @EnvironmentObject private var vm: VM
    @EnvironmentObject private var theme: ThemeSettings
    @Environment(\.dismiss) private var dismiss
    @State private var openFluxDetail: ServerItem?
    /// S3-профиль, открытый на редактирование (nil — форма закрыта)
    @State private var s3Edit: S3EditTarget?

    private var activeSub: Subscription? {
        vm.subs.first { $0.id == vm.activeSubID }
    }

    var body: some View {
        NavigationStack {
            List {
                if let auto = vm.autoServer {
                    Section {
                        Button {
                            vm.select(auto)
                            dismiss()
                        } label: {
                            HStack {
                                Text("🚀")
                                VStack(alignment: .leading, spacing: 2) {
                                    Text(auto.name)
                                        .foregroundStyle(.primary)
                                    if let desc = auto.desc, !desc.isEmpty {
                                        Text(desc)
                                            .font(.caption)
                                            .foregroundStyle(.secondary)
                                            .lineLimit(1)
                                    }
                                }
                                Spacer()
                                if vm.isAutoSelected {
                                    Image(systemName: "checkmark.circle.fill")
                                        .foregroundStyle(theme.accentColor)
                                }
                            }
                        }
                        NavigationLink("Кто в «Авто»?") {
                            AutoCompositionView()
                        }
                    }
                }
                Section {
                    ForEach(vm.activeServers) { server in
                        Button {
                            vm.select(server)
                            dismiss()
                        } label: {
                            ServerRow(
                                server: server,
                                isSelected: server.id == vm.selectedID,
                                ping: vm.pings[server.id],
                                pingError: vm.pingErrors[server.id],
                                pinging: vm.pingingIDs.contains(server.id)
                                    || (vm.pinging && vm.pings[server.id] == nil)
                            )
                        }
                        .buttonStyle(.plain)
                        .listRowBackground(Color.clear)
                        .listRowSeparator(.hidden)
                        .listRowInsets(EdgeInsets(top: 2, leading: 16, bottom: 2, trailing: 16))
                        .swipeActions(edge: .trailing) {
                            if server.protocolName == "openflux" {
                                Button {
                                    openFluxDetail = server
                                } label: {
                                    Label("Подробно", systemImage: "info.circle")
                                }
                                .tint(.mint)
                            }
                            if server.protocolName == "s3" {
                                Button {
                                    editS3(server)
                                } label: {
                                    Label("Изменить", systemImage: "pencil")
                                }
                                .tint(.brown)
                            }
                            Button {
                                vm.pingServer(server)
                            } label: {
                                Label("Пинг", systemImage: "antenna.radiowaves.left.and.right")
                            }
                            .tint(.blue)
                        }
                        .contextMenu {
                            Button {
                                vm.pingServer(server)
                            } label: {
                                Label("Проверить пинг", systemImage: "antenna.radiowaves.left.and.right")
                            }
                            if server.protocolName == "openflux" {
                                Button {
                                    openFluxDetail = server
                                } label: {
                                    Label("Подробно", systemImage: "info.circle")
                                }
                            }
                            if server.protocolName == "s3" {
                                Button {
                                    editS3(server)
                                } label: {
                                    Label("Изменить", systemImage: "pencil")
                                }
                            }
                            if server.subID == VM.manualSubID {
                                Button(role: .destructive) {
                                    vm.deleteManualServer(server.id)
                                } label: {
                                    Label("Удалить", systemImage: "trash")
                                }
                            }
                        }
                    }
                } header: {
                    if let sub = activeSub {
                        Text(sub.title.isEmpty ? hostOf(sub.url) : sub.title)
                            .font(.caption)
                            .foregroundStyle(.secondary)
                    }
                }
            }
            .navigationTitle("Выбор сервера")
            .navigationBarTitleDisplayMode(.inline)
            .sheet(item: $openFluxDetail) { server in
                OpenFluxDetailView(server: server)
                    .environmentObject(vm)
                    .environmentObject(theme)
            }
            .sheet(item: $s3Edit) { target in
                S3ProfileFormSheet(editServerID: target.server.id, fields: target.fields)
                    .environmentObject(vm)
            }
            .toolbar {
                ToolbarItem(placement: .topBarTrailing) {
                    Button("Готово") { dismiss() }
                }
                ToolbarItem(placement: .topBarLeading) {
                    Button {
                        vm.pingAll()
                    } label: {
                        if vm.pinging {
                            ProgressView().controlSize(.small)
                        } else {
                            Label("Проверить все", systemImage: "antenna.radiowaves.left.and.right")
                        }
                    }
                    .disabled(vm.pinging)
                }
            }
        }
    }

    /// Открыть форму редактирования S3-профиля (предзаполненную из JSON);
    /// если JSON не парсится в поля — отказ с ошибкой, без редактирования
    private func editS3(_ item: ServerItem) {
        guard var fields = ShareLinkParser.FedarishaProfile.parseFields(item.configJSON) else {
            vm.errorText = "S3-профиль не редактируется: не удалось разобрать JSON профиля"
            return
        }
        fields.name = item.name
        s3Edit = S3EditTarget(server: item, fields: fields)
    }
}

private struct AutoCompositionView: View {
    @EnvironmentObject private var vm: VM

    var body: some View {
        let candidates = vm.autoCandidates
        let included = candidates.filter { $0.exclusion == nil }
        let excluded = candidates.filter { $0.exclusion != nil }
        List {
            if vm.hasPendingAutoComposition(included) {
                Section {
                    Button("Применить сейчас") { vm.reconnect() }
                        .disabled(included.isEmpty || !vm.canApplyAutoComposition)
                } footer: {
                    Text(included.isEmpty
                         ? "Включите хотя бы один сервер, чтобы подключиться в «Авто»."
                         : "Кнопка переподключит VPN с новым составом.")
                }
            }
            Section {
                if included.isEmpty {
                    Text("Нет включённых серверов")
                        .foregroundStyle(.secondary)
                }
                ForEach(included) { candidate in
                    row(candidate)
                }
            } header: {
                Text("Участвуют · \(included.count)")
            } footer: {
                Text("Изменения вступят в силу при следующем подключении.")
            }
            if !excluded.isEmpty {
                Section("Исключены · \(excluded.count)") {
                    ForEach(excluded) { candidate in
                        row(candidate)
                    }
                }
            }
        }
        .navigationTitle("Состав «Авто»")
    }

    @ViewBuilder private func row(_ candidate: VM.AutoCandidate) -> some View {
        if candidate.canChangeParticipation {
            Toggle(isOn: Binding(
                get: { candidate.exclusion == nil },
                set: { vm.setAutoParticipation(candidate, enabled: $0) }
            )) {
                title(candidate)
            }
        } else {
            title(candidate)
        }
    }

    private func title(_ candidate: VM.AutoCandidate) -> some View {
        VStack(alignment: .leading, spacing: 4) {
            Text(candidate.server.name)
            if let reason = candidate.exclusion {
                Text(reason)
                    .font(.caption)
                    .foregroundStyle(.secondary)
            }
        }
    }
}

// MARK: - Серверы

struct ServersView: View {
    @EnvironmentObject private var vm: VM
    @EnvironmentObject private var theme: ThemeSettings
    @State private var newSubURL = ""
    @State private var showJSONImport = false
    @State private var showS3Form = false
    @State private var showQRScan = false
    @State private var openFluxDetail: ServerItem?
    /// S3-профиль, открытый на редактирование (nil — форма закрыта)
    @State private var s3Edit: S3EditTarget?
    /// Подписка, ожидающая подтверждения удаления
    @State private var pendingDeleteSub: Subscription?

    var body: some View {
        NavigationStack {
            List {
                Section {
                    addSubscriptionCard
                }
                if vm.subs.isEmpty {
                    Section {
                        Text("Подписок пока нет — добавьте URL выше")
                            .font(.subheadline)
                            .foregroundStyle(.secondary)
                            .listRowBackground(Color.clear)
                    }
                } else {
                    ForEach(vm.subs) { sub in
                        let collapsed = vm.collapsedSubs.contains(sub.id)
                        Section {
                            subscriptionHeaderCard(sub, collapsed: collapsed)
                            if !collapsed {
                                ForEach(sub.servers) { saved in
                                    let item = ServerItem(
                                        id: saved.id, subID: sub.id,
                                        name: saved.name, configJSON: saved.json, desc: saved.desc
                                    )
                                    serverRow(item)
                                }
                            }
                        }
                    }
                }
            }
            .listSectionSpacing(8)
            .confirmationDialog(
                "Удалить подписку?",
                isPresented: Binding(
                    get: { pendingDeleteSub != nil },
                    set: { if !$0 { pendingDeleteSub = nil } }
                ),
                titleVisibility: .visible,
                presenting: pendingDeleteSub
            ) { sub in
                Button("Удалить", role: .destructive) {
                    vm.deleteSubscription(sub.id)
                }
                Button("Отмена", role: .cancel) {}
            } message: { sub in
                Text("Подписка «\(sub.title.isEmpty ? hostOf(sub.url) : sub.title)» и её серверы будут удалены")
            }
            .scrollDismissesKeyboard(.interactively)
            .navigationTitle("Серверы")
            .toolbar {
                ToolbarItemGroup(placement: .topBarTrailing) {
                    Button {
                        vm.pingAll()
                    } label: {
                        if vm.pinging {
                            ProgressView().controlSize(.small)
                        } else {
                            Image(systemName: "antenna.radiowaves.left.and.right")
                        }
                    }
                    .disabled(vm.pinging)
                    Button {
                        vm.refreshAllSubscriptions()
                    } label: {
                        if vm.refreshingSubID != nil {
                            ProgressView().controlSize(.small)
                        } else {
                            Image(systemName: "arrow.clockwise")
                        }
                    }
                    .disabled(vm.refreshingSubID != nil || vm.subs.isEmpty)
                }
                ToolbarItemGroup(placement: .keyboard) {
                    Spacer()
                    Button("Готово") {
                        UIApplication.shared.sendAction(
                            #selector(UIResponder.resignFirstResponder),
                            to: nil, from: nil, for: nil
                        )
                    }
                }
            }
            .sheet(isPresented: $showJSONImport) {
                JSONImportSheet { text in
                    if vm.addServerFromJSON(text) {
                        showJSONImport = false
                    }
                }
            }
            .sheet(isPresented: $showS3Form) {
                S3ProfileFormSheet(editServerID: nil, fields: ShareLinkParser.Fields())
                    .environmentObject(vm)
            }
            .sheet(item: $s3Edit) { target in
                S3ProfileFormSheet(editServerID: target.server.id, fields: target.fields)
                    .environmentObject(vm)
            }
            .sheet(isPresented: $showQRScan) {
                QRScannerSheet { text in
                    newSubURL = text
                    showQRScan = false
                }
            }
            .sheet(item: $openFluxDetail) { server in
                OpenFluxDetailView(server: server)
                    .environmentObject(vm)
                    .environmentObject(theme)
            }
        }
    }

    // MARK: Карточки экрана

    /// Поле добавления подписки/ссылки + кнопки — единая карточка
    private var addSubscriptionCard: some View {
        VStack(spacing: 8) {
            HStack(spacing: 8) {
                TextField("https://… или vless://…", text: $newSubURL)
                    .keyboardType(.URL)
                    .autocapitalization(.none)
                    .disableAutocorrection(true)
                    .font(.system(.footnote, design: .monospaced))
                    .submitLabel(.done)
                    .layoutPriority(1)
                    .onSubmit { addSubscriptionFromField() }
                if !newSubURL.isEmpty {
                    Button {
                        newSubURL = ""
                    } label: {
                        Image(systemName: "xmark.circle.fill")
                            .foregroundStyle(.secondary)
                            .frame(width: 32, height: 32)
                            .contentShape(Rectangle())
                    }
                    .buttonStyle(.borderless)
                    .accessibilityLabel("Очистить")
                }
            }
            HStack(spacing: 10) {
                if vm.addingSub {
                    ProgressView()
                        .frame(maxWidth: .infinity)
                } else {
                    Button("Добавить") {
                        addSubscriptionFromField()
                    }
                    .buttonStyle(.borderedProminent)
                    .frame(maxWidth: .infinity)
                    .frame(height: 38)
                    .disabled(newSubURL.trimmingCharacters(in: .whitespaces).isEmpty)
                }
                Button {
                    pasteFromClipboard()
                } label: {
                    Image(systemName: "doc.on.clipboard")
                        .frame(width: 40, height: 40)
                        .contentShape(Rectangle())
                }
                .buttonStyle(.bordered)
                .accessibilityLabel("Вставить из буфера")
                Button {
                    showJSONImport = true
                } label: {
                    ZStack(alignment: .bottom) {
                        Image(systemName: "doc.text")
                            .offset(y: -3)
                        Text("JSON")
                            .font(.system(size: 7, weight: .bold))
                            .offset(y: 4)
                    }
                    .frame(width: 40, height: 40)
                    .contentShape(Rectangle())
                }
                .buttonStyle(.bordered)
                .accessibilityLabel("Импорт JSON-конфига")
                Button {
                    showQRScan = true
                } label: {
                    Image(systemName: "qrcode.viewfinder")
                        .frame(width: 40, height: 40)
                        .contentShape(Rectangle())
                }
                .buttonStyle(.bordered)
                .accessibilityLabel("Сканировать QR")
            }
            // S3 (Experimental) — отдельной строкой: ряд поля/плашек занят,
            // на узком экране пятая кнопка не помещается
            Button {
                showS3Form = true
            } label: {
                Label("S3 (Experimental)", systemImage: "externaldrive")
                    .frame(maxWidth: .infinity)
                    .frame(height: 38)
            }
            .buttonStyle(.bordered)
            .tint(.brown)
            .accessibilityLabel("Добавить S3-профиль (Experimental)")
            if let err = vm.errorText {
                Text(err).foregroundStyle(.red).font(.footnote)
            }
        }
        .padding(10)
        .background(Theme.cardBackground, in: RoundedRectangle(cornerRadius: 16))
        .listRowBackground(Color.clear)
        .listRowSeparator(.hidden)
        .listRowInsets(EdgeInsets(top: 2, leading: 16, bottom: 2, trailing: 16))
    }

    /// Заголовок подписки-карточка: название + счётчик, сворачивание,
    /// галочка активной, обновление, удаление; info/announce, трафик и срок.
    /// Все кнопки — borderless с отдельной хит-зоной: без явного buttonStyle
    /// List-строка активирует сразу все кнопки при тапе в любое место.
    private func subscriptionHeaderCard(_ sub: Subscription, collapsed: Bool) -> some View {
        VStack(alignment: .leading, spacing: 4) {
            Button {
                vm.toggleCollapsed(sub.id)
            } label: {
                HStack(alignment: .firstTextBaseline, spacing: 4) {
                    Image(systemName: collapsed ? "chevron.right" : "chevron.down")
                        .font(.caption)
                        .foregroundStyle(.secondary)
                        .accessibilityHidden(true)
                    Text(sub.title.isEmpty ? hostOf(sub.url) : sub.title)
                        .font(.subheadline.weight(.medium))
                        .foregroundStyle(.primary)
                        .multilineTextAlignment(.leading)
                        .fixedSize(horizontal: false, vertical: true)
                }
                .frame(maxWidth: .infinity, minHeight: 44, alignment: .leading)
                .contentShape(Rectangle())
            }
            .buttonStyle(.borderless)
            .accessibilityAddTraits(.isHeader)
            .accessibilityValue(collapsed ? Text("Свёрнута") : Text("Развёрнута"))

            HStack(spacing: 10) {
                // Диагностика описаний: N = серверы с непустым desc
                Text("\(sub.servers.isEmpty ? "" : serverCountText(sub.servers.count)) · ⓘ \(sub.servers.filter { !($0.desc ?? "").isEmpty }.count)")
                    .font(.caption2)
                    .foregroundStyle(.tertiary)
                    .fixedSize(horizontal: false, vertical: true)
                Spacer(minLength: 0)
                Button {
                    vm.setActiveSub(sub.id)
                } label: {
                    Image(systemName: vm.activeSubID == sub.id
                        ? "checkmark.circle.fill" : "circle")
                        .font(.caption)
                        .foregroundStyle(vm.activeSubID == sub.id
                            ? theme.accentColor : .secondary)
                        .frame(width: 44, height: 44)
                        .contentShape(Rectangle())
                }
                .buttonStyle(.borderless)
                .accessibilityLabel("Активная подписка")
                .accessibilityAddTraits(vm.activeSubID == sub.id ? .isSelected : [])
                if !sub.url.isEmpty {
                    Button {
                        vm.refreshSubscription(sub.id)
                    } label: {
                        Group {
                            if vm.refreshingSubID == sub.id {
                                ProgressView()
                                    .controlSize(.mini)
                            } else {
                                Image(systemName: "arrow.clockwise")
                            }
                        }
                        .frame(width: 44, height: 44)
                        .contentShape(Rectangle())
                    }
                    .buttonStyle(.borderless)
                    .disabled(vm.refreshingSubID != nil)
                    .accessibilityLabel("Обновить подписку")
                }
                Button {
                    pendingDeleteSub = sub
                } label: {
                    Image(systemName: "trash")
                        .foregroundStyle(.red)
                        .frame(width: 44, height: 44)
                        .contentShape(Rectangle())
                }
                .buttonStyle(.borderless)
                .accessibilityLabel("Удалить подписку")
            }
            if sub.servers.isEmpty {
                Text("Нет серверов — обновите подписку")
                    .font(.caption)
                    .foregroundStyle(.secondary)
            } else if collapsed {
                EmptyView()
            } else if !sub.announce.isEmpty {
                Text(sub.announce)
                    .font(.caption)
                    .foregroundStyle(.secondary)
                    .lineLimit(2)
            }
            if let total = sub.trafficTotal, total > 0, let used = sub.trafficUsed {
                ProgressView(value: Double(used), total: Double(total))
                    .tint(theme.accentColor)
                Text(trafficText(sub))
                    .font(.caption2)
                    .foregroundStyle(.secondary)
            } else if !sub.info.isEmpty {
                Text(sub.info)
                    .font(.caption)
                    .foregroundStyle(.secondary)
                    .lineLimit(1)
            }
            if let error = vm.subErrors[sub.id] {
                Text(error)
                    .font(.caption)
                    .foregroundStyle(.red)
                    .lineLimit(2)
            } else if let changes = vm.subChanges[sub.id] {
                Text(changes.title)
                    .font(.caption)
                    .foregroundStyle(.secondary)
            }
            if vm.canApplySubscriptionUpdate(sub.id) {
                Text("Новые настройки вступят в силу при следующем подключении")
                    .font(.caption)
                    .foregroundStyle(.secondary)
                Button("Переподключить сейчас") {
                    vm.reconnect()
                }
                .buttonStyle(.borderless)
            }
        }
        .padding(8)
        .background(Theme.cardBackground, in: RoundedRectangle(cornerRadius: 16))
        .listRowBackground(Color.clear)
        .listRowSeparator(.hidden)
        .listRowInsets(EdgeInsets(top: 2, leading: 16, bottom: 2, trailing: 16))
    }

    /// «N ГБ из M · до N дн.» для карточки подписки
    private func trafficText(_ sub: Subscription) -> String {
        var text = ""
        if let used = sub.trafficUsed, let total = sub.trafficTotal, total > 0 {
            text = "\(Theme.bytesText(used)) из \(Theme.bytesText(total))"
        }
        if let expire = sub.expireAt {
            let days = max(0, Int(ceil(expire.timeIntervalSinceNow / 86400)))
            let suffix = days > 0 ? "до \(days) дн." : "истекла"
            text += text.isEmpty ? suffix : " · \(suffix)"
        }
        return text
    }

    /// Строка сервера (переиспользуемая ServerRow) + свайпы и контекстное меню
    private func serverRow(_ item: ServerItem) -> some View {
        Button {
            vm.select(item)
        } label: {
            ServerRow(
                server: item,
                isSelected: item.id == vm.selectedID,
                ping: vm.pings[item.id],
                pingError: vm.pingErrors[item.id],
                pinging: vm.pingingIDs.contains(item.id)
                    || (vm.pinging && vm.pings[item.id] == nil)
            )
        }
        .buttonStyle(.plain)
        .swipeActions(edge: .trailing) {
            if item.protocolName == "openflux" {
                Button {
                    openFluxDetail = item
                } label: {
                    Label("Подробно", systemImage: "info.circle")
                }
                .tint(.mint)
            }
            if item.protocolName == "s3" {
                Button {
                    editS3(item)
                } label: {
                    Label("Изменить", systemImage: "pencil")
                }
                .tint(.brown)
            }
            Button {
                vm.pingServer(item)
            } label: {
                Label("Пинг", systemImage: "antenna.radiowaves.left.and.right")
            }
            .tint(.blue)
        }
        .contextMenu {
            Button {
                vm.pingServer(item)
            } label: {
                Label("Проверить пинг", systemImage: "antenna.radiowaves.left.and.right")
            }
            if item.protocolName == "openflux" {
                Button {
                    openFluxDetail = item
                } label: {
                    Label("Подробно", systemImage: "info.circle")
                }
            }
            if item.protocolName == "s3" {
                Button {
                    editS3(item)
                } label: {
                    Label("Изменить", systemImage: "pencil")
                }
            }
            if item.subID == VM.manualSubID {
                Button(role: .destructive) {
                    vm.deleteManualServer(item.id)
                } label: {
                    Label("Удалить", systemImage: "trash")
                }
            }
        }
        .listRowBackground(Color.clear)
        .listRowSeparator(.hidden)
        .listRowInsets(EdgeInsets(top: 2, leading: 16, bottom: 2, trailing: 16))
    }

    /// Открыть форму редактирования S3-профиля (предзаполненную из JSON);
    /// если JSON не парсится в поля — отказ с ошибкой, без редактирования
    private func editS3(_ item: ServerItem) {
        guard var fields = ShareLinkParser.FedarishaProfile.parseFields(item.configJSON) else {
            vm.errorText = "S3-профиль не редактируется: не удалось разобрать JSON профиля"
            return
        }
        fields.name = item.name
        s3Edit = S3EditTarget(server: item, fields: fields)
    }

    /// Схемы share-ссылок для поля ввода и вставки из буфера (единый список,
    /// чтобы диспетчеризация и paste не расходились).
    private static let shareSchemes = ["vless://", "trojan://", "ss://", "vmess://", "hysteria2://", "hy2://", "naive://", "naive+https://", "mieru://", "mierus://", "vpn://", "openflux://"]

    /// Диспетчеризация поля ввода: share-ссылка -> «Вручную», http(s) -> подписка
    private func addSubscriptionFromField() {
        let text = newSubURL.trimmingCharacters(in: .whitespacesAndNewlines)
        guard !text.isEmpty else { return }
        let lower = text.lowercased()
        if Self.shareSchemes.contains(where: { lower.hasPrefix($0) }) {
            if vm.addServerFromLink(text) {
                newSubURL = ""
            }
        } else if text.hasPrefix("http://") || text.hasPrefix("https://") {
            if vm.addSubscription(url: text) {
                newSubURL = ""
            }
        } else {
            vm.errorText = "Введите URL подписки или ссылку сервера (vless://, naive+https://, mierus://, vpn://, openflux://…)"
        }
    }

    private func pasteFromClipboard() {
        let trimmed = UIPasteboard.general.string?.trimmingCharacters(in: .whitespacesAndNewlines) ?? ""
        guard !trimmed.isEmpty else {
            vm.errorText = "Буфер обмена пуст"
            return
        }
        let lower = trimmed.lowercased()
        let isSubscription = trimmed.hasPrefix("http://") || trimmed.hasPrefix("https://")
        let isShareLink = Self.shareSchemes.contains(where: { lower.hasPrefix($0) })
        guard isSubscription || isShareLink else {
            vm.errorText = "В буфере нет URL подписки или ссылки сервера"
            return
        }
        newSubURL = trimmed
        vm.errorText = nil
    }

    private func serverCountText(_ count: Int) -> String {
        let mod10 = count % 10
        let mod100 = count % 100
        let word: String
        switch mod10 {
        case 1 where mod100 != 11: word = "сервер"
        case 2...4 where mod100 < 10 || mod100 >= 20: word = "сервера"
        default: word = "серверов"
        }
        return "\(count) \(word)"
    }
}

/// Импорт JSON-конфига Xray: вставка из буфера, выбор файла или ручной ввод
private struct JSONImportSheet: View {
    @EnvironmentObject private var vm: VM
    @Environment(\.dismiss) private var dismiss
    @State private var text = ""
    @State private var showFileImporter = false
    /// Вызывается с текстом JSON; если вернул успех — sheet закрывается
    let onAdd: (String) -> Void

    var body: some View {
        NavigationStack {
            VStack(spacing: 8) {
                TextEditor(text: $text)
                    .font(.system(.caption, design: .monospaced))
                    .autocorrectionDisabled(true)
                    .frame(minHeight: 200)
                    .overlay(
                        RoundedRectangle(cornerRadius: 6)
                            .stroke(Color.secondary.opacity(0.3))
                    )
                HStack(spacing: 8) {
                    Button("Вставить из буфера") {
                        if let pasteboard = UIPasteboard.general.string {
                            text = pasteboard
                        }
                    }
                    .disabled(UIPasteboard.general.string?.isEmpty ?? true)
                    Button("Выбрать файл") {
                        showFileImporter = true
                    }
                    Spacer()
                }
                if let err = vm.errorText {
                    Text(err).foregroundStyle(.red).font(.footnote)
                }
            }
            .padding()
            .navigationTitle("JSON-конфиг")
            .navigationBarTitleDisplayMode(.inline)
            .toolbar {
                ToolbarItem(placement: .cancellationAction) {
                    Button("Отмена") { dismiss() }
                }
                ToolbarItem(placement: .confirmationAction) {
                    Button("Добавить") {
                        onAdd(text)
                    }
                    .disabled(text.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty)
                }
            }
            .fileImporter(
                isPresented: $showFileImporter,
                allowedContentTypes: [UTType.json],
                allowsMultipleSelection: false
            ) { result in
                guard case .success(let urls) = result, let url = urls.first else { return }
                // security-scoped доступ к файлу из Documents
                let accessed = url.startAccessingSecurityScopedResource()
                defer {
                    if accessed { url.stopAccessingSecurityScopedResource() }
                }
                if let data = try? Data(contentsOf: url),
                   let string = String(data: data, encoding: .utf8)
                {
                    text = string
                }
            }
        }
    }
}

/// Цель редактирования S3-профиля для sheet(item:): сервер + поля из его JSON
private struct S3EditTarget: Identifiable {
    let server: ServerItem
    let fields: ShareLinkParser.Fields
    var id: UUID { server.id }
}

/// Форма S3-профиля (fedarisha, Experimental): создание (editServerID == nil)
/// и редактирование (json заменяется, id сервера сохраняется). Сборка JSON —
/// FedarishaProfile.buildConfig (чистая функция, тестируется на Linux);
/// сохранение — через общий путь валидации/makeSavedServer
/// (addServerFromS3Fields / updateS3Server). Access/Secret Key — только
/// SecureField, значения в ошибки не попадают.
private struct S3ProfileFormSheet: View {
    @EnvironmentObject private var vm: VM
    @Environment(\.dismiss) private var dismiss

    let editServerID: UUID?

    @State private var name: String
    @State private var endpoint: String
    @State private var region: String
    @State private var bucket: String
    @State private var prefix: String
    @State private var sessionsDir: String
    @State private var accessKey: String
    @State private var secretKey: String
    @State private var idleTimeoutSec: String
    @State private var pollIntervalMs: String
    @State private var writeIntervalMs: String
    @State private var maxFileSizeBytes: String
    @State private var error: String?

    init(editServerID: UUID?, fields: ShareLinkParser.Fields) {
        self.editServerID = editServerID
        _name = State(initialValue: fields.name)
        _endpoint = State(initialValue: fields.endpoint)
        _region = State(initialValue: fields.region)
        _bucket = State(initialValue: fields.bucket)
        _prefix = State(initialValue: fields.prefix)
        _sessionsDir = State(initialValue: fields.sessionsDir)
        _accessKey = State(initialValue: fields.accessKey)
        _secretKey = State(initialValue: fields.secretKey)
        _idleTimeoutSec = State(initialValue: String(fields.idleTimeoutSec))
        _pollIntervalMs = State(initialValue: String(fields.pollIntervalMs))
        _writeIntervalMs = State(initialValue: String(fields.writeIntervalMs))
        _maxFileSizeBytes = State(initialValue: String(fields.maxFileSizeBytes))
    }

    var body: some View {
        NavigationStack {
            Form {
                Section {
                    VStack(alignment: .leading, spacing: 8) {
                        ExperimentalBadge()
                        Text("Экстренный резерв на случай блокировок по «белым спискам»: трафик идёт через S3-хранилище, скорость очень низкая (страницы открываются десятки секунд), для обычного использования не предназначен. Запросы и хранение объектов тарифицируются провайдером; частый polling увеличивает стоимость.")
                            .font(.caption)
                            .foregroundStyle(.secondary)
                        if let url = URL(string: "https://github.com/SpaceNeuroX/s3-bypass") {
                            Link(destination: url) {
                                Label("Как развернуть свой сервер", systemImage: "arrow.up.right.square")
                                    .font(.caption)
                            }
                        }
                    }
                } header: {
                    Text("S3 (Experimental)")
                }
                Section("Подключение") {
                    TextField("Название", text: $name)
                    TextField("Endpoint (https://…)", text: $endpoint)
                        .keyboardType(.URL)
                        .autocapitalization(.none)
                        .disableAutocorrection(true)
                        .font(.system(.footnote, design: .monospaced))
                    TextField("Region", text: $region)
                        .autocapitalization(.none)
                        .disableAutocorrection(true)
                        .font(.system(.footnote, design: .monospaced))
                    TextField("Bucket", text: $bucket)
                        .autocapitalization(.none)
                        .disableAutocorrection(true)
                        .font(.system(.footnote, design: .monospaced))
                    TextField("Prefix (fedarisha/4/)", text: $prefix)
                        .autocapitalization(.none)
                        .disableAutocorrection(true)
                        .font(.system(.footnote, design: .monospaced))
                    Text("Должен включать ID клиента из серверного конфига, например fedarisha/4/ — без него сервер не увидит сессию")
                        .font(.caption2)
                        .foregroundStyle(.secondary)
                    TextField("Sessions dir (sessions)", text: $sessionsDir)
                        .autocapitalization(.none)
                        .disableAutocorrection(true)
                        .font(.system(.footnote, design: .monospaced))
                }
                Section("Ключи S3") {
                    SecureField("Access Key", text: $accessKey)
                        .autocapitalization(.none)
                        .disableAutocorrection(true)
                        .font(.system(.footnote, design: .monospaced))
                    SecureField("Secret Key", text: $secretKey)
                        .autocapitalization(.none)
                        .disableAutocorrection(true)
                        .font(.system(.footnote, design: .monospaced))
                }
                Section("Тюнинг") {
                    TextField("Idle timeout, сек (300)", text: $idleTimeoutSec)
                        .keyboardType(.numberPad)
                    TextField("Poll interval, мс (100)", text: $pollIntervalMs)
                        .keyboardType(.numberPad)
                    TextField("Write interval, мс (20)", text: $writeIntervalMs)
                        .keyboardType(.numberPad)
                    TextField("Max file size, байт (2097152)", text: $maxFileSizeBytes)
                        .keyboardType(.numberPad)
                }
                if let error {
                    Section {
                        Text(error)
                            .font(.footnote)
                            .foregroundStyle(.red)
                    }
                }
            }
            .navigationTitle(editServerID == nil ? "S3-профиль" : "Изменение S3-профиля")
            .navigationBarTitleDisplayMode(.inline)
            .toolbar {
                ToolbarItem(placement: .cancellationAction) {
                    Button("Отмена") { dismiss() }
                }
                ToolbarItem(placement: .confirmationAction) {
                    Button(editServerID == nil ? "Добавить" : "Сохранить") { save() }
                }
            }
        }
    }

    /// Поля формы -> Fields: числовые поля парсятся, нечисловой ввод -> 0
    /// (отлавливается валидацией)
    private var fields: ShareLinkParser.Fields {
        var f = ShareLinkParser.Fields()
        f.name = name
        f.endpoint = endpoint
        f.region = region
        f.bucket = bucket
        f.prefix = prefix
        f.sessionsDir = sessionsDir
        f.accessKey = accessKey
        f.secretKey = secretKey
        func number(_ raw: String) -> Int {
            Int(raw.trimmingCharacters(in: .whitespaces)) ?? 0
        }
        f.idleTimeoutSec = number(idleTimeoutSec)
        f.pollIntervalMs = number(pollIntervalMs)
        f.writeIntervalMs = number(writeIntervalMs)
        f.maxFileSizeBytes = number(maxFileSizeBytes)
        return f
    }

    private func save() {
        let f = fields
        if let validation = ShareLinkParser.FedarishaProfile.validate(f) {
            error = validation
            return
        }
        error = nil
        let ok = editServerID == nil
            ? vm.addServerFromS3Fields(f)
            : vm.updateS3Server(serverID: editServerID!, fields: f)
        if ok {
            dismiss()
        } else {
            error = vm.errorText ?? "Не удалось сохранить S3-профиль"
        }
    }
}

/// Обёртка VisionKit DataScannerViewController (iOS 16+) — живой сканер QR через камеру
private struct QRScannerView: UIViewControllerRepresentable {
    let onRecognize: (String) -> Void

    func makeCoordinator() -> Coordinator {
        Coordinator(onRecognize: onRecognize)
    }

    func makeUIViewController(context: Context) -> DataScannerViewController {
        let scanner = DataScannerViewController(
            recognizedDataTypes: [.barcode(symbologies: [.qr])],
            qualityLevel: .fast
        )
        scanner.delegate = context.coordinator
        return scanner
    }

    func updateUIViewController(_ uiViewController: DataScannerViewController, context: Context) {
        if !uiViewController.isScanning {
            try? uiViewController.startScanning()
        }
    }

    final class Coordinator: NSObject, DataScannerViewControllerDelegate {
        let onRecognize: (String) -> Void

        init(onRecognize: @escaping (String) -> Void) {
            self.onRecognize = onRecognize
        }

        func dataScanner(
            _ dataScanner: DataScannerViewController,
            didAdd addedItems: [RecognizedItem],
            allItems: [RecognizedItem]
        ) {
            for item in addedItems {
                if case .barcode(let barcode) = item, let payload = barcode.payloadStringValue {
                    onRecognize(payload)
                }
            }
        }
    }
}

/// Sheet со сканером QR: ссылка http(s) или share-схема подставляется в поле ввода,
/// прочее содержимое — подсказка внизу, сканирование продолжается
private struct QRScannerSheet: View {
    @Environment(\.dismiss) private var dismiss
    @State private var message: String?
    /// Вызывается с распознанной строкой; после вызова sheet закрывается
    let onResult: (String) -> Void

    var body: some View {
        NavigationStack {
            ZStack {
                if DataScannerViewController.isAvailable {
                    QRScannerView { text in
                        handle(text)
                    }
                    .ignoresSafeArea()
                    RoundedRectangle(cornerRadius: 12)
                        .stroke(Color.white.opacity(0.9), lineWidth: 2)
                        .frame(width: 220, height: 220)
                        .allowsHitTesting(false)
                } else {
                    Text("Сканирование недоступно: нет камеры или сканер отключён")
                        .font(.footnote)
                        .foregroundStyle(.secondary)
                        .padding()
                }
            }
            .overlay(alignment: .bottom) {
                if let message {
                    Text(message)
                        .font(.footnote)
                        .foregroundStyle(.red)
                        .padding(.bottom, 8)
                }
            }
            .navigationTitle("QR-код")
            .navigationBarTitleDisplayMode(.inline)
            .toolbar {
                ToolbarItem(placement: .cancellationAction) {
                    Button("Отмена") { dismiss() }
                }
            }
        }
    }

    private func handle(_ text: String) {
        let trimmed = text.trimmingCharacters(in: .whitespacesAndNewlines)
        let lower = trimmed.lowercased()
        let shareSchemes = ["vless://", "trojan://", "ss://", "vmess://", "hysteria2://", "hy2://", "naive://", "naive+https://", "mieru://", "mierus://", "vpn://", "openflux://"]
        if trimmed.hasPrefix("http://") || trimmed.hasPrefix("https://")
            || shareSchemes.contains(where: { lower.hasPrefix($0) })
        {
            onResult(trimmed)
        } else {
            message = "QR не содержит ссылки подписки/сервера"
        }
    }
}

// MARK: - Настройки

struct SettingsView: View {
    @EnvironmentObject private var vm: VM
    @EnvironmentObject private var theme: ThemeSettings
    @ObservedObject var geo: GeoDataManager
    
    private struct PingPreset: Identifiable {
        let name: String
        let url: String
        var id: String { url }
    }

    private static let pingPresets: [PingPreset] = [
        PingPreset(name: "Google", url: "https://www.gstatic.com/generate_204"),
        PingPreset(name: "Cloudflare", url: "https://cp.cloudflare.com/generate_204"),
        PingPreset(name: "Apple", url: "https://captive.apple.com/hotspot-detect.html"),
        PingPreset(name: "Microsoft", url: "http://www.msftconnecttest.com/connecttest.txt"),
        PingPreset(name: "AdGuard", url: "https://adguard.com/generate_204"),
    ]

    /// Пресеты User-Agent запроса подписок
    private static let subUAPresets = ["Happ/1.0", "v2rayNG/1.8.5", "Streisand", "Kagi/1.0"]

    /// Пресет UA подписок; nil — «Свой вариант»
    @State private var subUAPreset: String?

    /// URL выбранного пресета; nil — «Свой вариант» (произвольный URL)
    @State private var selectedPreset: String?

    /// Журнал туннеля для sheet (nil — sheet закрыт)
    @State private var tunnelLog: TunnelLogPayload?

    /// Показ отладочной секции «Диагностика» (журналы туннеля): скрыта по
    /// умолчанию для обычных пользователей, переключается долгим нажатием
    /// (~1,2 с) на строку «Версия» в «О приложении»; сохраняется в
    /// UserDefaults (@AppStorage) — не слетает между запусками,
    /// повторное зажатие скрывает обратно
    @AppStorage("settings.showDiag")
    private var showDiag = false

    /// Строка «Версия» зажата (визуальный отклик на жест): подсветка+
    /// лёгкое сжатие, сбрасывается при активации, уходе пальца или
    /// отмене жеста (onPressingChanged false)
    @State private var versionPressed = false

    /// «0.1 (прототип) · 2612060252»: версия и номер билда из Info.plist
    /// (CFBundleShortVersionString / CFBundleVersion — билд пишет
    /// patch-ipa.sh, нужен для отладки); фолбэк — захардкоженный текст,
    /// если ключей нет
    private var versionText: String {
        let info = Bundle.main.infoDictionary ?? [:]
        let version = (info["CFBundleShortVersionString"] as? String)?
            .trimmingCharacters(in: .whitespaces) ?? ""
        let build = (info["CFBundleVersion"] as? String)?
            .trimmingCharacters(in: .whitespaces) ?? ""
        guard !version.isEmpty else { return "0.1 (прототип)" }
        var text = "\(version) (прототип)"
        if !build.isEmpty {
            text += " · \(build)"
        }
        return text
    }

    /// Первый непустой check-url-via-proxy из подписок (пресет «Из подписки»)
    private var subCheckURL: String? {
        vm.subs.first { !$0.checkURL.isEmpty }?.checkURL
    }

    private var presets: [PingPreset] {
        var list = Self.pingPresets
        if let url = subCheckURL {
            list.append(PingPreset(name: "Из подписки", url: url))
        }
        return list
    }

    init(geo: GeoDataManager) {
        self.geo = geo
        let url = UserDefaults.standard.string(forKey: "pingTestURL")
            ?? "https://www.gstatic.com/generate_204"
        _selectedPreset = State(initialValue: Self.pingPresets.first { $0.url == url }?.url)
    }

    /// Секция «Геобазы»: версия/дата/размеры, обновление, автообновление
    @ViewBuilder
    private var geoSection: some View {
        Section("Геобазы") {
            if !geo.appGroupAvailable {
                hint("App Group недоступна при текущей подписи — списки загрузятся автоматически при подключении VPN")
                    .cardRow()
            } else {
                let m = vm.geo.current
                if let m {
                    LabeledContent("Версия", value: m.releaseTag)
                        .cardRow()
                    LabeledContent("Обновлено", value: m.downloadedAt.formatted(date: .abbreviated, time: .shortened))
                        .cardRow()
                    ForEach(m.files.sorted(by: { $0.key < $1.key }), id: \.key) { name, meta in
                        LabeledContent(name, value: "\(meta.size) байт")
                            .cardRow()
                    }
                } else if vm.routingDNS.needsGeoData {
                    Text("Списки не загружены")
                        .foregroundStyle(.red)
                        .cardRow()
                } else {
                    Text("Геобазы не загружены")
                        .foregroundStyle(.secondary)
                        .cardRow()
                }
                if case .downloading = vm.geo.state {
                    ProgressView("Загрузка списков…")
                        .progressViewStyle(.linear)
                        .cardRow()
                } else {
                    Button("Обновить списки") { vm.geo.refresh() }
                        .cardRow()
                }
                if case .error(let msg) = vm.geo.state {
                    Text(msg)
                        .font(.caption)
                        .foregroundStyle(.red)
                        .cardRow()
                }
                settingRow("globe.desk") {
                    Toggle("Автообновление", isOn: $vm.routingDNS.geoAutoUpdate)
                }
                .cardRow()
                if vm.routingDNS.geoAutoUpdate {
                    Stepper("Интервал: \(vm.routingDNS.geoUpdateIntervalDays) дн.",
                            value: $vm.routingDNS.geoUpdateIntervalDays, in: 1...90)
                        .cardRow()
                }
            }
        }
        .onAppear {
            vm.geo.fromSettingsAppear(intervalDays: vm.routingDNS.geoUpdateIntervalDays, autoUpdate: vm.routingDNS.geoAutoUpdate)
        }
    }

    /// Секция «Диагностика»: журналы stderr туннеля (текущий и предыдущий
    /// запуск) — там видны Go-паники со стеком и маркеры запуска/перезапуска.
    /// Чтение — из App Group либо по HTTP от диагностического сервера
    /// расширения (обход без App Group; VPN должен быть активен).
    /// Отладочная: скрыта по умолчанию, доступ — долгое нажатие на строку
    /// «Версия» (showDiag).
    private var diagnosticsSection: some View {
        Section("Диагностика") {
            settingRow("doc.text") {
                Button("Журнал туннеля") {
                    showTunnelLog(title: "Журнал туннеля", kind: .current)
                }
            }
            .cardRow()
            settingRow("clock.arrow.circlepath") {
                Button("Журнал (предыдущий запуск)") {
                    showTunnelLog(title: "Журнал (предыдущий запуск)", kind: .previous)
                }
            }
            .cardRow()
            hint("Stderr процесса расширения: паники ядра со стеком и маркеры запуска/перезапуска. Доступен при включённом VPN или из App Group")
                .cardRow()
        }
    }

    /// Открыть журнал в sheet: сначала прогресс, затем текст журнала или
    /// «Журнал недоступен» (и файл, и HTTP не дали данных — VPN не запущен).
    private func showTunnelLog(title: String, kind: TunnelLogStore.LogKind) {
        tunnelLog = TunnelLogPayload(title: title, text: "", loading: true)
        Task {
            let text = await TunnelLogStore.readLog(kind)
            tunnelLog = TunnelLogPayload(
                title: title,
                text: text ?? "Журнал недоступен: VPN не запущен"
            )
        }
    }

    /// Строка-карточка настроек: иконка в акценте + контент
    private func settingRow<Content: View>(
        _ icon: String,
        @ViewBuilder _ content: () -> Content
    ) -> some View {
        HStack(spacing: 10) {
            Image(systemName: icon)
                .font(.caption)
                .foregroundStyle(theme.accentColor)
                .frame(width: 24)
            content()
        }
    }

    /// Серые пояснения внутри карточек
    private func hint(_ text: String) -> some View {
        Text(text)
            .font(.caption)
            .foregroundStyle(.secondary)
    }

    var body: some View {
        NavigationStack {
            List {
                Section {
                    NavigationLink {
                        AppearanceSettingsView()
                    } label: {
                        HStack {
                            Label("Оформление", systemImage: "paintpalette")
                            Spacer()
                            // Мини-превью: акцент + кольцо
                            HStack(spacing: 6) {
                                Circle()
                                    .fill(theme.accentColor)
                                    .frame(width: 14, height: 14)
                                Circle()
                                    .fill(theme.ringColor)
                                    .frame(width: 14, height: 14)
                            }
                        }
                    }
                    .cardRow()
                }
                Section("Подписки") {
                    settingRow("arrow.clockwise") {
                        Toggle("Обновлять подписки при открытии", isOn: $vm.autoUpdateSubs)
                    }
                    .cardRow()
                    hint("Устаревшие подписки (старше интервала из profile-update-interval) обновляются автоматически")
                        .cardRow()
                    settingRow("iphone.and.arrow.forward") {
                        Toggle("Отправлять HWID панели", isOn: $vm.sendHWID)
                    }
                    .cardRow()
                    hint("Идентификатор устройства нужен для лимита устройств на некоторых панелях; может скрывать описания хостов. Обновите подписку после изменения")
                        .cardRow()
                    settingRow("globe") {
                        Picker("User-Agent подписок", selection: $subUAPreset) {
                            ForEach(Self.subUAPresets, id: \.self) { preset in
                                Text(preset).tag(Optional(preset))
                            }
                            Text("Свой вариант").tag(String?.none)
                        }
                        .pickerStyle(.menu)
                        .lineLimit(1)
                        .minimumScaleFactor(0.75)
                        .onChange(of: subUAPreset) { _, newValue in
                            if let newValue {
                                vm.subUserAgent = newValue
                            }
                        }
                    }
                    .cardRow()
                    .onAppear {
                        if subUAPreset == nil, Self.subUAPresets.contains(vm.subUserAgent) {
                            subUAPreset = vm.subUserAgent
                        }
                    }
                    if subUAPreset == nil {
                        TextField("User-Agent", text: $vm.subUserAgent)
                            .autocapitalization(.none)
                            .disableAutocorrection(true)
                            .font(.system(.footnote, design: .monospaced))
                            .cardRow()
                    }
                    hint("Панели отдают формат подписки по UA; Happ обычно даёт полный формат с описаниями. Обновите подписку после изменения")
                        .cardRow()
                }
                Section("Подключение") {
                    settingRow("arrow.triangle.2.circlepath") {
                        Toggle("Автопереподключение", isOn: $vm.autoReconnect)
                    }
                    .cardRow()
                    hint("Система будет автоматически поднимать VPN при обрыве")
                        .cardRow()
                }
                Section("Проверка серверов") {
                    settingRow("antenna.radiowaves.left.and.right") {
                        Picker("Режим проверки", selection: $vm.pingMode) {
                            Text("Через ядро").tag("core")
                            Text("TCPing").tag("tcp")
                        }
                        .pickerStyle(.menu)
                        .lineLimit(1)
                        .minimumScaleFactor(0.75)
                    }
                    .cardRow()
                    hint("Через ядро — точный замер; TCPing — только отклик TCP-порта (Hysteria2 всегда через ядро)")
                        .cardRow()
                    settingRow("link") {
                        Picker("URL проверки", selection: $selectedPreset) {
                            ForEach(presets) { preset in
                                Text(preset.name).tag(Optional(preset.url))
                            }
                            Text("Свой вариант").tag(String?.none)
                        }
                        .pickerStyle(.menu)
                        .lineLimit(1)
                        .minimumScaleFactor(0.75)
                        .onChange(of: selectedPreset) { _, newValue in
                            if let newValue {
                                vm.pingTestURL = newValue
                            }
                        }
                    }
                    .cardRow()
                    .onAppear {
                        // Пресет «Из подписки» недоступен в init() (нет vm) —
                        // синхронизируем выбор, если сохранённый URL совпал с ним
                        if selectedPreset == nil, let url = subCheckURL, vm.pingTestURL == url {
                            selectedPreset = url
                        }
                    }
                    if selectedPreset == nil {
                        TextField("URL проверки", text: $vm.pingTestURL)
                            .keyboardType(.URL)
                            .autocapitalization(.none)
                            .disableAutocorrection(true)
                            .font(.system(.footnote, design: .monospaced))
                            .cardRow()
                    }
                    hint("Через этот URL измеряется задержка до серверов")
                        .cardRow()
                }
                Section("Маршрутизация") {
                    settingRow("route") {
                        Picker("Маршрутизация", selection: $vm.routingDNS.mode) {
                            Text("Как в конфиге панели").tag("panel")
                            Text("Всё через VPN").tag("globalProxy")
                            Text("RU напрямую").tag("ruDirect")
                            Text("RU через VPN").tag("ruProxy")
                        }
                        .pickerStyle(.menu)
                        .lineLimit(1)
                        .minimumScaleFactor(0.75)
                    }
                    .cardRow()
                    hint("«RU напрямую» — российские ресурсы без VPN, остальное через VPN; «RU через VPN» — наоборот")
                        .cardRow()
                    hint("Применяется при следующем подключении")
                        .cardRow()
                    NavigationLink {
                        CustomRoutingRulesView()
                    } label: {
                        Label("Свои правила (\(vm.routingDNS.customRules.count))", systemImage: "list.bullet")
                    }
                    .cardRow()
                    settingRow("network") {
                        Toggle("IPv6", isOn: $vm.routingDNS.ipv6Enabled)
                    }
                    .cardRow()
                    hint("Включён — IPv6 работает через туннель; выключен — IPv6 блокируется внутри туннеля, весь трафик идёт по IPv4")
                        .cardRow()
                }
                if vm.routingDNS.mode != "panel" {
                    Section("DNS") {
                        settingRow("dot.radiowaves.left.and.right") {
                            Picker("Сервер DNS", selection: $vm.routingDNS.remoteDNSPreset) {
                                ForEach(RoutingDNSPreset.allCases, id: \.rawValue) { preset in
                                    Text(preset.displayName).tag(preset.rawValue)
                                }
                            }
                            .pickerStyle(.menu)
                            .lineLimit(1)
                            .minimumScaleFactor(0.75)
                        }
                        .cardRow()
                        if vm.routingDNS.remoteDNSPreset == "custom" {
                            TextField("Адрес DNS", text: $vm.routingDNS.customDNSAddress)
                                .keyboardType(.URL)
                                .autocapitalization(.none)
                                .disableAutocorrection(true)
                                .font(.system(.footnote, design: .monospaced))
                                .cardRow()
                            if vm.routingDNS.customDNSAddress.trimmingCharacters(in: .whitespaces).isEmpty {
                                Text("Укажите адрес: IP (9.9.9.9) или DoH/DoT URL")
                                    .font(.caption)
                                    .foregroundStyle(.red)
                                    .cardRow()
                            } else {
                                hint("IP (9.9.9.9) или DoH/DoT URL")
                                    .cardRow()
                            }
                        }
                        settingRow("arrow.l.r") {
                            Toggle("Раздельный DNS (RU → Яндекс)", isOn: $vm.routingDNS.splitDNS)
                        }
                        .cardRow()
                        hint("RU-домены резолвятся через 77.88.8.8, остальные — через выбранный сервер")
                            .cardRow()
                    }
                }
                geoSection
                if showDiag {
                    diagnosticsSection
                }
                Section("О приложении") {
                    LabeledContent("Версия", value: versionText)
                        .scaleEffect(versionPressed ? 0.97 : 1)
                        .background(
                            theme.accentColor.opacity(versionPressed ? 0.1 : 0),
                            in: RoundedRectangle(cornerRadius: 10)
                        )
                        .animation(.easeOut(duration: 0.1), value: versionPressed)
                        .cardRow()
                        .contentShape(Rectangle())
                        // maximumDistance (дефолт 10): сдвиг пальца дальше —
                        // жест отменяется, пан List забирает скролл, подсветка
                        // сбрасывается onPressingChanged(false)
                        .onLongPressGesture(minimumDuration: 1.2) {
                            versionPressed = false
                            showDiag.toggle()
                            UIImpactFeedbackGenerator(style: .medium).impactOccurred()
                        } onPressingChanged: { pressing in
                            versionPressed = pressing
                        }
                    LabeledContent("Ядро", value: "Xray-core")
                        .cardRow()
                }
            }
            .listSectionSpacing(8)
            .navigationTitle("Настройки")
            .sheet(item: $tunnelLog) { payload in
                TunnelLogSheet(payload: payload)
                    .environmentObject(vm)
            }
        }
    }
}

/// Payload журнала туннеля для sheet (Identifiable для sheet(item:)).
/// loading = true — журнал ещё читается (файл/HTTP), sheet показывает прогресс.
private struct TunnelLogPayload: Identifiable {
    let title: String
    var text: String
    var loading = false
    var id: String { title }
}

/// Sheet журнала туннеля: прогресс при чтении, затем текст моноширинно
/// (прокрутка, выделение копированием) и «Поделиться» (шарит текст целиком).
/// Шаринг — с маскировкой секретов (sanitizeLogText): в журнале бывают
/// ключи/пароли из конфигов и diagToken; отображение в sheet — сырое,
/// это локальная отладка.
private struct TunnelLogSheet: View {
    @EnvironmentObject private var vm: VM
    let payload: TunnelLogPayload
    @Environment(\.dismiss) private var dismiss

    private var sharedText: String {
        ShareLinkParser.sanitizeLogText(payload.text, secrets: vm.collectedSecrets())
    }

    var body: some View {
        NavigationStack {
            ScrollView {
                if payload.loading {
                    ProgressView("Чтение журнала…")
                        .padding(.vertical, 120)
                } else {
                    Text(payload.text)
                        .font(.system(.caption2, design: .monospaced))
                        .frame(maxWidth: .infinity, alignment: .leading)
                        .textSelection(.enabled)
                        .padding(.horizontal)
                        .padding(.vertical, 8)
                }
            }
            .navigationTitle(payload.title)
            .navigationBarTitleDisplayMode(.inline)
            .toolbar {
                ToolbarItem(placement: .topBarLeading) {
                    Button("Готово") { dismiss() }
                }
                ToolbarItem(placement: .topBarTrailing) {
                    ShareLink(item: sharedText)
                }
            }
        }
    }
}
