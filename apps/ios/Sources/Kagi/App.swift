@preconcurrency import Network
@preconcurrency import NetworkExtension
import SwiftUI
import TunnelCore
import UniformTypeIdentifiers
import VisionKit
import CryptoKit

@main struct KagiApp: App {
    var body: some Scene {
        WindowGroup {
            RootView()
        }
    }
}

// MARK: - Модель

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

struct SavedServer: Codable, Identifiable {
    /// Стабильный идентификатор сервера: генерируется при парсинге подписки
    /// (или при миграции старых данных без id), не меняется между перезагрузками.
    var id: UUID
    let name: String
    let json: String
    let desc: String?

    init(id: UUID = UUID(), name: String, json: String, desc: String?) {
        self.id = id
        self.name = name
        self.json = json
        self.desc = desc
    }

    /// Совместимость со старыми данными, где поле id отсутствовало: генерируем новый.
    init(from decoder: Decoder) throws {
        let c = try decoder.container(keyedBy: CodingKeys.self)
        name = try c.decode(String.self, forKey: .name)
        json = try c.decode(String.self, forKey: .json)
        desc = try c.decodeIfPresent(String.self, forKey: .desc)
        id = try c.decodeIfPresent(UUID.self, forKey: .id) ?? UUID()
    }
}

struct Subscription: Identifiable, Codable {
    let id: UUID
    var url: String
    /// profile-title из заголовков ответа
    var title: String
    /// Готовая строка из subscription-userinfo
    var info: String
    /// Заголовок-описание из заголовка announce
    var announce: String
    /// URL проверки из заголовка check-url-via-proxy ("" — не задан)
    var checkURL: String
    /// Когда подписка успешно загрузилась в последний раз (автообновление)
    var lastUpdated: Date?
    /// Интервал автообновления в часах (0 — дефолт 24)
    var updateIntervalHours: Int
    /// Использовано трафика из subscription-userinfo (байты; nil — не задано)
    var trafficUsed: Int64?
    /// Лимит трафика из subscription-userinfo (байты; 0/nil — безлимит)
    var trafficTotal: Int64?
    /// Срок действия из subscription-userinfo (nil — не задано)
    var expireAt: Date?
    var servers: [SavedServer]

    init(
        id: UUID,
        url: String,
        title: String,
        info: String,
        announce: String,
        checkURL: String,
        lastUpdated: Date? = nil,
        updateIntervalHours: Int = 0,
        trafficUsed: Int64? = nil,
        trafficTotal: Int64? = nil,
        expireAt: Date? = nil,
        servers: [SavedServer]
    ) {
        self.id = id
        self.url = url
        self.title = title
        self.info = info
        self.announce = announce
        self.checkURL = checkURL
        self.lastUpdated = lastUpdated
        self.updateIntervalHours = updateIntervalHours
        self.trafficUsed = trafficUsed
        self.trafficTotal = trafficTotal
        self.expireAt = expireAt
        self.servers = servers
    }

    /// Совместимость со старыми данными без checkURL/lastUpdated/updateIntervalHours
    init(from decoder: Decoder) throws {
        let c = try decoder.container(keyedBy: CodingKeys.self)
        id = try c.decode(UUID.self, forKey: .id)
        url = try c.decode(String.self, forKey: .url)
        title = try c.decode(String.self, forKey: .title)
        info = try c.decode(String.self, forKey: .info)
        announce = try c.decode(String.self, forKey: .announce)
        checkURL = try c.decodeIfPresent(String.self, forKey: .checkURL) ?? ""
        lastUpdated = try c.decodeIfPresent(Date.self, forKey: .lastUpdated)
        updateIntervalHours = try c.decodeIfPresent(Int.self, forKey: .updateIntervalHours) ?? 0
        trafficUsed = try c.decodeIfPresent(Int64.self, forKey: .trafficUsed)
        trafficTotal = try c.decodeIfPresent(Int64.self, forKey: .trafficTotal)
        expireAt = try c.decodeIfPresent(Date.self, forKey: .expireAt)
        servers = try c.decode([SavedServer].self, forKey: .servers)
    }
}

struct ServerItem: Identifiable {
    let id: UUID
    let subID: UUID
    let name: String
    let configJSON: String
    let desc: String?

    /// Протокол для бейджа: "naive"/"mieru"/"awg"/"openflux" для обёрток, иначе первый outbound != freedom/blackhole.
    var protocolName: String {
        if configJSON.contains("\"naive\"") { return "naive" }
        if configJSON.contains("\"mieru\"") { return "mieru" }
        if configJSON.contains("\"awg\"") { return "awg" }
        if configJSON.contains("\"openflux\"") { return "openflux" }
        guard let data = configJSON.data(using: .utf8),
              let root = try? JSONSerialization.jsonObject(with: data) as? [String: Any],
              let outbounds = root["outbounds"] as? [[String: Any]] else { return "xray" }
        for ob in outbounds {
            let p = (ob["protocol"] as? String) ?? ""
            if p != "freedom" && p != "blackhole" && !p.isEmpty {
                return p == "hysteria" || p == "hysteria2" ? "hy2" : p
            }
        }
        return "xray"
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

/// Заголовки подписки, извлечённые из ответа сервера
struct SubscriptionHeaders {
    let title: String
    let info: String
    let announce: String
    let checkURL: String
    /// profile-update-interval (часы); 0 — не задан (дефолт 24)
    let updateIntervalHours: Int
    /// subscription-userinfo числами: использовано (upload+download, байты),
    /// лимит (байты, 0 — безлимит), срок (unix-секунды, 0 — не задан)
    let trafficUsed: Int64
    let trafficTotal: Int64
    let trafficExpire: Int64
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
    /// Баннер «конфиг изменился при работающем туннеле» (смена сервера на лету)
    @Published var pendingReconnect = false
    /// id сервера, чей конфиг реально работает в туннеле; nil — туннель не поднят/не наш
    @Published private(set) var activeServerID: UUID?
    /// Армер автоперезапуска: ставится только в reconnect(), ждёт .disconnected
    @Published private var restartAfterStop = false
    @Published var subs: [Subscription] = [] {
        didSet { saveSubs() }
    }
    @Published var selectedID: UUID?
    /// Активная подписка (Home / ServerPickerView); nil — все серверы
    @Published var activeSubID: UUID?
    @Published var addingSub = false
    @Published var refreshingSubID: UUID?
    @Published var errorText: String?
    /// Результаты ping-check: serverID -> миллисекунды, -1 = ошибка
    @Published var pings: [UUID: Int] = [:]
    /// Тексты ошибок ping-check для серверов с ms == -1
    @Published var pingErrors: [UUID: String] = [:]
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
    private var pingGeneration = 0
    /// Поколение асинхронного запуска: completion устаревшего старта игнорируется
    private var startGeneration = 0
    /// Идёт асинхронный save/load/start — повторный вход в start запрещён
    private(set) var starting = false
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
            desc: "автовыбор: \(activeServers.count) серверов"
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
        routingDNS = RoutingDNSSettings.load()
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
                    return
                }
                self.manager = box.value
                self.refresh()
            }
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
            let result = await self.fetchSubscriptionData(url: url)
            self.addingSub = false
            switch result {
            case .failure(let error):
                self.errorText = error.message
            case .success(let headers, let data):
                let items = Self.parseSubscriptionData(data)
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
                    updateIntervalHours: headers.updateIntervalHours > 0 ? headers.updateIntervalHours : 24,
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
        // Валидация: у каждого конфига должен быть реальный outbound (не freedom/blackhole)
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
        }
        let index = ensureManualSub()
        for (i, config) in configs.enumerated() {
            guard let server = Self.makeSavedServer(config, fallbackName: "JSON-конфиг \(i + 1)") else { continue }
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
            let interval = sub.updateIntervalHours > 0 ? sub.updateIntervalHours : 24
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
        guard let index = subs.firstIndex(where: { $0.id == id }) else { return }
        let url = subs[index].url
        // Подписки без URL («Вручную») не обновляются
        guard !url.isEmpty else {
            refreshingSubID = nil
            return
        }
        guard Self.normalizedSubURL(url) != nil else {
            errorText = "Некорректный URL подписки"
            refreshingSubID = nil
            return
        }
        errorText = nil
        let result = await fetchSubscriptionData(url: url)
        refreshingSubID = nil
        // Подписка могла быть удалена во время загрузки
        guard let index = subs.firstIndex(where: { $0.id == id }) else { return }
        switch result {
        case .failure(let error):
            errorText = error.message
        case .success(let headers, let data):
            let items = Self.parseSubscriptionData(data)
            guard !items.isEmpty else {
                errorText = "Неизвестный формат подписки"
                return
            }
            var sub = subs[index]
            // Сохраняем id серверов, чтобы выбор и пинги пережили обновление.
            // Проход 1: точное совпадение json; проход 2: по имени. id не переиспользуются.
            var usedOldIDs = Set<UUID>()
            var newItems = items
            // Проход 1: новым серверам с точным совпадением json — с незанятым старым id.
            // Ограничение: при дублирующемся json у старых серверов oldIDByJSON хранит
            // только первый id — допустимо; уникальные конфиги переносятся корректно.
            let oldIDByJSON = Dictionary(
                sub.servers.map { ($0.json, $0.id) },
                uniquingKeysWith: { first, _ in first }
            )
            for i in newItems.indices {
                guard let oldID = oldIDByJSON[newItems[i].json],
                      !usedOldIDs.contains(oldID) else { continue }
                newItems[i].id = oldID
                usedOldIDs.insert(oldID)
            }
            // Проход 2: оставшимся — по имени, тоже без переиспользования id
            let remainingOld = sub.servers.filter { !usedOldIDs.contains($0.id) }
            let oldIDByName = Dictionary(
                remainingOld.map { ($0.name, $0.id) },
                uniquingKeysWith: { first, _ in first }
            )
            for i in newItems.indices where !usedOldIDs.contains(newItems[i].id) {
                guard let oldID = oldIDByName[newItems[i].name],
                      !usedOldIDs.contains(oldID) else { continue }
                newItems[i].id = oldID
                usedOldIDs.insert(oldID)
            }
            sub.title = headers.title
            sub.info = headers.info
            sub.announce = headers.announce
            sub.checkURL = headers.checkURL
            sub.lastUpdated = Date()
            sub.updateIntervalHours = headers.updateIntervalHours > 0 ? headers.updateIntervalHours : 24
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

    /// Запрос подписки (UA "Kagi/1.0" + X-HWID/X-Device-Model/X-Ver-OS/X-Device-Locale) + разбор заголовков
    private func fetchSubscriptionData(url: String) async -> Result<(SubscriptionHeaders, Data), FetchError> {
        guard let url = URL(string: url) else {
            return .failure(FetchError(message: "Некорректный URL подписки"))
        }
        var request = URLRequest(url: url)
        // UA, при котором сервер подписок отдаёт формат XRAY_JSON
        request.setValue("Kagi/1.0", forHTTPHeaderField: "User-Agent")
        request.setValue(Self.hwid(), forHTTPHeaderField: "X-HWID")
        request.setValue(Self.deviceModel(), forHTTPHeaderField: "X-Device-Model")
        request.setValue("\(UIDevice.current.systemName) \(UIDevice.current.systemVersion)",
                         forHTTPHeaderField: "X-Ver-OS")
        request.setValue("iOS", forHTTPHeaderField: "X-Device-OS")
        request.setValue(Locale.current.identifier, forHTTPHeaderField: "X-Device-Locale")
        let (data, response): (Data, URLResponse)
        do {
            (data, response) = try await URLSession.shared.data(for: request)
        } catch {
            return .failure(FetchError(message: "Ошибка загрузки: \(error.localizedDescription)"))
        }
        if let http = response as? HTTPURLResponse, !(200..<300).contains(http.statusCode) {
            return .failure(FetchError(message: "Сервер вернул HTTP \(http.statusCode)"))
        }
        let headers = Self.parseSubscriptionHeaders(response as? HTTPURLResponse)
        return .success((headers, data))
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
        let upload = params["upload"].flatMap { Int64($0) } ?? 0
        let download = params["download"].flatMap { Int64($0) } ?? 0
        let total = params["total"].flatMap { Int64($0) } ?? 0
        let expire = params["expire"].flatMap { Int64($0) } ?? 0
        return (upload + download, total, expire)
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
        guard let raw else { return "" }
        var params: [String: String] = [:]
        for part in raw.split(separator: ";") {
            guard let eq = part.firstIndex(of: "=") else { continue }
            let key = String(part[part.startIndex..<eq]).trimmingCharacters(in: .whitespaces)
            let value = String(part[part.index(after: eq)...]).trimmingCharacters(in: .whitespaces)
            params[key] = value
        }
        guard params["download"] != nil || params["upload"] != nil else { return "" }
        let used = (params["download"].flatMap { Int64($0) } ?? 0)
            + (params["upload"].flatMap { Int64($0) } ?? 0)
        let usedGB = Double(used) / 1_073_741_824
        let total = params["total"].flatMap { Int64($0) } ?? 0
        var line = total > 0
            ? String(format: "%.1f ГБ из %.0f ГБ", usedGB, Double(total) / 1_073_741_824)
            : String(format: "%.1f ГБ использовано · безлимит", usedGB)
        if let expire = params["expire"].flatMap({ Int64($0) }), expire > 0 {
            let df = DateFormatter()
            df.dateFormat = "dd.MM.yyyy"
            line += " · до " + df.string(from: Date(timeIntervalSince1970: Double(expire)))
        }
        return line
    }

    /// base64/base64url -> Data (весь body, допуская whitespace/переносы).
    /// -_ заменяет на +/, паддинг добиваем.
    static func base64Decode(_ data: Data) -> Data? {
        guard let text = String(data: data, encoding: .utf8) else { return nil }
        return ShareLinkParser.base64Decode(text)
    }

    /// Парсинг тела подписки: XRAY_JSON-массив конфигов ИЛИ «классические»
    /// share-ссылки (vless/trojan/ss/vmess/hysteria2/naive/mieru/awg/openflux) в base64/тексте.
    /// Возвращает [] если формат не распознан.
    static func parseSubscriptionData(_ data: Data) -> [SavedServer] {
        // 1) XRAY_JSON: массив конфигов
        if let array = try? JSONSerialization.jsonObject(with: data) as? [[String: Any]] {
            return parseXrayConfigArray(array)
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

    /// Xray-конфиг -> SavedServer: инъекция tun-inbound + сериализация.
    /// Имя — remarks, иначе fallbackName; desc — meta.serverDescription.
    /// nil — конфиг не сериализуется.
    private static func makeSavedServer(_ config: [String: Any], fallbackName: String) -> SavedServer? {
        let name = config["remarks"] as? String ?? fallbackName
        let desc = (config["meta"] as? [String: Any])?["serverDescription"] as? String
        var config = config
        config["inbounds"] = [[
            "tag": "tun",
            "port": 0,
            "protocol": "tun",
            "settings": ["mtu": 1500, "name": "utun9"],
        ]]
        guard let serialized = try? JSONSerialization.data(withJSONObject: config),
              let jsonString = String(data: serialized, encoding: .utf8)
        else { return nil }
        return SavedServer(name: name, json: jsonString, desc: desc)
    }

    /// Share-ссылка -> сервер. vless/trojan/ss/vmess/hysteria2 -> полный
    /// Xray-конфиг с proxy/direct/block + routing + tun-inbound;
    /// naive+https:// / naive:// -> JSON-обёртка {"naive":{...}};
    /// mieru:// / mierus:// -> JSON-обёртка {"mieru":{...}};
    /// vpn:// -> JSON-обёртка {"awg":{...}};
    /// openflux:// -> JSON-обёртка {"openflux":{...}} (Xray-конфиг из них
    /// строит ядро, startNaiveTunnel / startMieruTunnel / startAwgTunnel /
    /// startOpenFluxTunnel). nil — ссылка не распознана.
    private static func makeSavedServerFromShareLink(_ link: String) -> SavedServer? {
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
        return makeSavedServer(config, fallbackName: parsed.name)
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

    /// XRAY_JSON: массив конфигов -> серверы со стабильными id
    private static func parseXrayConfigArray(_ array: [[String: Any]]) -> [SavedServer] {
        var items: [SavedServer] = []
        for config in array {
            if let server = makeSavedServer(config, fallbackName: "Сервер \(items.count + 1)") {
                items.append(server)
            }
        }
        return items
    }

    /// Строки с share-ссылками (xxx://) -> серверы в формате Xray-конфига
    private static func parseShareLinks(_ body: String) -> [SavedServer] {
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

    /// Из каждого конфига берёт первый outbound с protocol != "freedom"/"blackhole"
    /// и перезаписывает tag на "BALANCE-<порядковый номер>".
    /// Outbound'ы адаптеров (naive/mieru/awg/openflux) сюда не попадают — их дописывает
    /// ядро в startAutoTunnel (BALANCE-A*).
    private static func collectBalancerOutbounds(from configs: [[String: Any]]) -> [[String: Any]] {
        var result: [[String: Any]] = []
        for config in configs {
            guard let outbounds = config["outbounds"] as? [[String: Any]] else { continue }
            guard let outbound = outbounds.first(where: {
                let proto = $0["protocol"] as? String ?? ""
                return proto != "freedom" && proto != "blackhole"
            }) else { continue }
            var copy = outbound
            copy["tag"] = "BALANCE-\(result.count + 1)"
            result.append(copy)
        }
        return result
    }

    /// Тип-обёртка конфига сервера: "naive"/"mieru"/"awg"/"openflux" по первому
    /// совпадению ключа, nil — обычный Xray-конфиг.
    private static func wrapperType(of configJSON: String) -> String? {
        if configJSON.contains("\"naive\"") { return "naive" }
        if configJSON.contains("\"mieru\"") { return "mieru" }
        if configJSON.contains("\"awg\"") { return "awg" }
        if configJSON.contains("\"openflux\"") { return "openflux" }
        return nil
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
    /// Любая ошибка парсинга/сборки -> nil; nil и при пустом наборе серверов.
    func buildAutoConfig() -> (xray: String, adapters: [[String: Any]], cookieServerIDs: [UUID])? {
        guard !activeServers.isEmpty else { return nil }

        // Обёртки: первый сервер каждого типа (адаптеры синглтоны), секция
        // config — вложенный объект {"naive":{...}} обёртки сервера;
        // openflux — сюда же вливаются pending-cookies этого сервера
        var adapters: [[String: Any]] = []
        var cookieServerIDs: [UUID] = []
        var seenWrapperTypes: Set<String> = []
        for item in activeServers {
            guard let type = Self.wrapperType(of: item.configJSON),
                  !seenWrapperTypes.contains(type),
                  let data = item.configJSON.data(using: .utf8),
                  let root = (try? JSONSerialization.jsonObject(with: data)) as? [String: Any],
                  var section = root[type] as? [String: Any]
            else { continue }
            seenWrapperTypes.insert(type)
            if type == "openflux", let pending = OpenFluxPendingCookies.load(serverID: item.id) {
                var cookies = section["cookies"] as? [String: String] ?? [:]
                cookies[pending.carrier] = pending.cookie
                section["cookies"] = cookies
                cookieServerIDs.append(item.id)
            }
            adapters.append(["type": type, "config": section])
        }

        // Xray-серверы — конфиги без типа-обёртки
        let xrayServers = activeServers.filter { Self.wrapperType(of: $0.configJSON) == nil }
        let configs: [[String: Any]] = xrayServers.compactMap { item in
            guard let data = item.configJSON.data(using: .utf8) else { return nil }
            return (try? JSONSerialization.jsonObject(with: data)) as? [String: Any]
        }
        let balanceOutbounds = Self.collectBalancerOutbounds(from: configs)
        if balanceOutbounds.isEmpty && adapters.isEmpty { return nil }

        var base: [String: Any]
        if let first = xrayServers.first,
           let baseData = first.configJSON.data(using: .utf8),
           let parsed = (try? JSONSerialization.jsonObject(with: baseData)) as? [String: Any] {
            base = parsed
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
                let proto = outbound["protocol"] as? String ?? ""
                if proto == "freedom" || proto == "blackhole" {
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
            let canonical = (rest[i]["protocol"] as? String) == "blackhole" ? "block" : "direct"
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
        return (json, adapters, cookieServerIDs)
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
    }

    /// Устанавливает выбранный сервер и сохраняет его id в UserDefaults
    private func setSelected(_ id: UUID?) {
        selectedID = id
        if isConnected || isTransitioning {
            // Баннер только если выбор расходится с реально работающим конфигом
            pendingReconnect = id != activeServerID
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
        activeSubID = id
        if let id {
            UserDefaults.standard.set(id.uuidString, forKey: "activeSubID")
        } else {
            UserDefaults.standard.removeObject(forKey: "activeSubID")
        }
        guard let id, let sub = subs.first(where: { $0.id == id }) else { return }
        if selectedID == nil
            || (selectedID != Self.autoServerID
                && !sub.servers.contains(where: { $0.id == selectedID }))
        {
            setSelected(sub.servers.first?.id)
        }
        // Пустая активная подписка: выбор «Авто» сбрасывается (autoServer == nil)
        validateSelection()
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
    func pingAll() {
        guard !pinging, !servers.isEmpty else { return }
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
        let items = servers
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
    func pingServer(_ server: ServerItem) {
        guard !pingingIDs.contains(server.id) else { return }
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
        await withCheckedContinuation { continuation in
            let state = TcpPingState()
            state.continuation = continuation
            let queue = DispatchQueue.global(qos: .userInitiated)
            queue.async {
                let connection = NWConnection(
                    host: NWEndpoint.Host(address),
                    port: NWEndpoint.Port(rawValue: UInt16(port))!,
                    using: .tcp
                )
                // NWConnection non-Sendable: замыкания-обработчики живут на той же очереди
                let box = UnsafeBox(value: connection)
                connection.start(queue: queue)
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
            UserDefaults.standard.removeObject(forKey: "activeServerID")
            stopTunnel()
        } else {
            start()
        }
    }

    /// Переподключение к конфигу выбранного сервера: если туннель работает —
    /// армим автоперезапуск и останавливаем, иначе просто стартуем
    func reconnect() {
        if starting { return }
        if isConnected {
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
        startGeneration += 1
        let gen = startGeneration
        // До успеха активного конфига нет
        activeServerID = nil
        UserDefaults.standard.removeObject(forKey: "activeServerID")
        var config: String
        let name: String
        // payload авто-туннеля с адаптерами: его Xray-часть подготовлена
        // prepareConfig ДО упаковки — внешний guard ниже такой payload
        // не трогает (в adapters есть ключи "naive"/"mieru"/"awg"/"openflux")
        var isAutoPayload = false
        // Серверы, чьи pending-cookies OpenFlux влиты в конфиг: после
        // успешного старта сохранённое удаляем (сид уже в расширении)
        var pendingCookieServerIDs: [UUID] = []
        if isAutoSelected {
            guard let auto = buildAutoConfig() else {
                errorText = "Не удалось собрать авто-конфиг"
                return
            }
            name = "Авто"
            pendingCookieServerIDs = auto.cookieServerIDs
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
            // Pending-cookies OpenFlux: обёртка получает поле "cookies"
            // (собраны в WebView, когда туннель был недоступен)
            if let pending = OpenFluxPendingCookies.load(serverID: server.id) {
                config = Self.injectOpenFluxCookies(config, pending: pending)
                pendingCookieServerIDs = [server.id]
            }
        }
        // Режимы с гео-правилами (RU-режимы, globalProxy+splitDNS) требуют геобаз в App Group
        if routingDNS.needsGeoData,
           geo.appGroupAvailable, !geo.isReady {
            errorText = "Сначала загрузите геобазы в настройках"
            return
        }
        // «Свой сервер» DNS: пустой адрес даст глухую ошибку резолвинга в ядре — ловим до запуска
        if routingDNS.remoteDNSPreset == "custom",
           routingDNS.customDNSAddress.trimmingCharacters(in: .whitespaces).isEmpty {
            errorText = "Укажите адрес DNS-сервера"
            return
        }
        // Маршрутизация/DNS: трансформируем конфиг ядром (prepareXrayConfig).
        // Профили-обёртки ({"naive":{...}} / {"mieru":{...}} / {"awg":{...}} /
        // {"openflux":{...}}) не трогаем: ядро само построит Xray-конфиг из
        // обёртки (startNaiveTunnel / startMieruTunnel / startAwgTunnel /
        // startOpenFluxTunnel внутри туннеля).
        // Payload авто-туннеля тоже не трогаем: его Xray-часть уже
        // подготовлена до упаковки (см. выше).
        if !isAutoPayload && !config.contains("\"naive\"") && !config.contains("\"mieru\"")
            && !config.contains("\"awg\"") && !config.contains("\"openflux\"") {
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
        proto.providerConfiguration = ["config": config, "diagToken": TunnelLogStore.diagToken]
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
                            if let serverID {
                                UserDefaults.standard.set(serverID.uuidString, forKey: "activeServerID")
                            } else {
                                UserDefaults.standard.removeObject(forKey: "activeServerID")
                            }
                            // Cookies засеяны в cookie-store расширения при
                            // старте адаптера — дубли при повторном старте
                            // не страшны, сохранённое убираем
                            for id in cookieServerIDs {
                                OpenFluxPendingCookies.remove(serverID: id)
                            }
                            // Баннер, если за время асинхронного окна выбор сменился
                            self.pendingReconnect = self.selectedID != serverID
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
    private static func injectOpenFluxCookies(
        _ configJSON: String,
        pending: (carrier: String, cookie: String)
    ) -> String {
        guard let data = configJSON.data(using: .utf8),
              var root = (try? JSONSerialization.jsonObject(with: data)) as? [String: Any],
              var openflux = root["openflux"] as? [String: Any]
        else { return configJSON }
        var cookies = openflux["cookies"] as? [String: String] ?? [:]
        cookies[pending.carrier] = pending.cookie
        openflux["cookies"] = cookies
        root["openflux"] = openflux
        guard let out = try? JSONSerialization.data(withJSONObject: root),
              let json = String(data: out, encoding: .utf8)
        else { return configJSON }
        return json
    }

    /// Маршрутизация/DNS: применяет prepareXrayConfig к собранному конфигу.
    /// Возвращает (config, error): при ошибке config — исходный, error — текст.
    private static func prepareConfig(
        _ config: String,
        routingDNS: RoutingDNSSettings,
        isAuto: Bool
    ) -> (config: String, error: String?) {
        guard routingDNS.mode != "panel" else { return (config, nil) }
        var options: [String: Any] = ["mode": routingDNS.mode]
        if isAuto { options["proxyBalancerTag"] = "balance" }
        options["managedDNS"] = ["preset": routingDNS.remoteDNSPreset, "customAddress": routingDNS.customDNSAddress, "split": routingDNS.splitDNS]
        guard let data = try? JSONSerialization.data(withJSONObject: options),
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

// MARK: - Корень

struct RootView: View {
    @StateObject private var vm = VM()
    @StateObject private var theme = ThemeSettings()
    @Environment(\.scenePhase) private var scenePhase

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
        }
        .onChange(of: scenePhase) { _, newPhase in
            // Возврат в .active — обновляем устаревшие подписки
            if newPhase == .active, vm.autoUpdateSubs {
                vm.refreshStaleSubscriptions()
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

/// Счётчики трафика из ядра (coreTrafficStats: {"uplink","downlink"} байтов
/// накопительно с старта туннеля): опрос раз в 1 с, дельта -> скорость.
/// Живёт, пока главный экран видим и VPN connected (start/stop из HomeView);
/// значения нигде не логируются.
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

    /// cgo-вызов — вне main actor; строку освобождаем сразу (freeString)
    nonisolated private static func readCounters() async -> (up: Int, down: Int)? {
        await Task.detached {
            guard let ptr = coreTrafficStats() else { return nil }
            defer { freeString(ptr) }
            guard let data = String(cString: ptr).data(using: .utf8),
                  let obj = try? JSONSerialization.jsonObject(with: data) as? [String: Any],
                  let up = (obj["uplink"] as? NSNumber)?.intValue,
                  let down = (obj["downlink"] as? NSNumber)?.intValue
            else { return nil }
            return (up, down)
        }.value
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
    @StateObject private var traffic = TrafficStatsModel()
    @State private var showServerPicker = false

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
            .sheet(isPresented: $showServerPicker) {
                ServerPickerView()
                    .environmentObject(vm)
                    .environmentObject(theme)
            }
            .onAppear { syncTraffic() }
            .onDisappear { traffic.stop() }
            .onChange(of: vm.vpnStatus) { _, _ in syncTraffic() }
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
                        .font(.title3.weight(.semibold))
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

    private var serverCard: some View {
        Button {
            if hasServers {
                showServerPicker = true
            } else {
                vm.selectedTab = 1
            }
        } label: {
            MetricCard(title: "Сервер", icon: "server.rack") {
                if vm.isAutoSelected, let auto = vm.autoServer {
                    HStack(spacing: 6) {
                        Text("🚀")
                        Text(auto.name)
                            .font(.subheadline.weight(.medium))
                            .lineLimit(1)
                    }
                    Text(auto.desc ?? "")
                        .font(.caption)
                        .foregroundStyle(.secondary)
                        .lineLimit(1)
                } else if let server = vm.selectedServer {
                    HStack(spacing: 6) {
                        ProtocolBadge(name: server.protocolName)
                        Text(server.name)
                            .font(.subheadline.weight(.medium))
                            .lineLimit(1)
                    }
                    PingBadge(
                        ms: vm.pings[server.id],
                        pinging: vm.pingingIDs.contains(server.id)
                            || (vm.pinging && vm.pings[server.id] == nil)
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
        if vm.isConnected, vm.pendingReconnect {
            bannerCard(tint: .orange, icon: "arrow.triangle.2.circlepath") {
                HStack {
                    Text("Выбран другой сервер — туннель работает со старым конфигом")
                        .font(.footnote)
                        .foregroundStyle(.secondary)
                    Spacer()
                    Button("Переподключить") {
                        vm.reconnect()
                    }
                    .font(.footnote)
                }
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

    private func hostOf(_ url: String) -> String {
        URL(string: url)?.host ?? url
    }
}

// MARK: - Выбор сервера

struct ServerPickerView: View {
    @EnvironmentObject private var vm: VM
    @EnvironmentObject private var theme: ThemeSettings
    @Environment(\.dismiss) private var dismiss
    @State private var openFluxDetail: ServerItem?

    private var activeSub: Subscription? {
        vm.subs.first { $0.id == vm.activeSubID }
    }

    private func hostOf(_ url: String) -> String {
        URL(string: url)?.host ?? url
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
                    }
                }
                Section {
                    ForEach(vm.activeServers) { server in
                        Button {
                            vm.select(server)
                            dismiss()
                        } label: {
                            HStack(spacing: 8) {
                                ProtocolBadge(name: server.protocolName)
                                VStack(alignment: .leading, spacing: 2) {
                                    Text(server.name)
                                        .foregroundStyle(.primary)
                                    if let desc = server.desc, !desc.isEmpty {
                                        Text(desc)
                                            .font(.caption)
                                            .foregroundStyle(.secondary)
                                            .lineLimit(1)
                                    }
                                    if let err = vm.pingErrors[server.id] {
                                        Text(err)
                                            .font(.caption2)
                                            .foregroundStyle(.red.opacity(0.8))
                                            .lineLimit(2)
                                    }
                                }
                                Spacer()
                                PingBadge(
                                    ms: vm.pings[server.id],
                                    pinging: vm.pingingIDs.contains(server.id)
                                        || (vm.pinging && vm.pings[server.id] == nil)
                                )
                                if server.id == vm.selectedID {
                                    Image(systemName: "checkmark.circle.fill")
                                        .foregroundStyle(theme.accentColor)
                                }
                            }
                        }
                        .swipeActions(edge: .trailing) {
                            if server.protocolName == "openflux" {
                                Button {
                                    openFluxDetail = server
                                } label: {
                                    Label("Подробно", systemImage: "info.circle")
                                }
                                .tint(.mint)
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
}

// MARK: - Серверы

struct ServersView: View {
    @EnvironmentObject private var vm: VM
    @EnvironmentObject private var theme: ThemeSettings
    @State private var newSubURL = ""
    @State private var showJSONImport = false
    @State private var showQRScan = false
    @State private var openFluxDetail: ServerItem?

    var body: some View {
        NavigationStack {
            List {
                Section("Добавить подписку") {
                    // Строка 1: поле ввода + очистка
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
                    // Строка 2: действия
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
                    if let err = vm.errorText {
                        Text(err).foregroundStyle(.red).font(.footnote)
                    }
                }
                if vm.subs.isEmpty {
                    Section {
                        Text("Подписок пока нет — добавьте URL выше")
                            .font(.subheadline)
                            .foregroundStyle(.secondary)
                    }
                } else {
                    ForEach(vm.subs) { sub in
                        let collapsed = vm.collapsedSubs.contains(sub.id)
                        Section {
                            if collapsed {
                                if sub.servers.isEmpty {
                                    Text("Нет серверов — обновите подписку")
                                        .font(.caption)
                                        .foregroundStyle(.secondary)
                                } else {
                                    Text(serverCountText(sub.servers.count))
                                        .font(.caption)
                                        .foregroundStyle(.secondary)
                                }
                            } else {
                                if !sub.info.isEmpty {
                                    Text(sub.info)
                                        .font(.caption)
                                        .foregroundStyle(.secondary)
                                }
                                if !sub.announce.isEmpty {
                                    Text(sub.announce)
                                        .font(.caption)
                                        .foregroundStyle(.secondary)
                                        .lineLimit(nil)
                                }
                                if sub.servers.isEmpty {
                                    Text("Нет серверов — обновите подписку")
                                        .font(.caption)
                                        .foregroundStyle(.secondary)
                                }
                                ForEach(sub.servers) { saved in
                                    let item = ServerItem(
                                        id: saved.id, subID: sub.id,
                                        name: saved.name, configJSON: saved.json, desc: saved.desc
                                    )
                                    Button {
                                        vm.select(item)
                                    } label: {
                                        HStack(spacing: 8) {
                                            ProtocolBadge(name: item.protocolName)
                                            VStack(alignment: .leading, spacing: 2) {
                                                Text(item.name)
                                                    .foregroundStyle(.primary)
                                                if let desc = item.desc, !desc.isEmpty {
                                                    Text(desc)
                                                        .font(.caption)
                                                        .foregroundStyle(.secondary)
                                                        .lineLimit(1)
                                                }
                                                if let err = vm.pingErrors[item.id] {
                                                    Text(err)
                                                        .font(.caption2)
                                                        .foregroundStyle(.red.opacity(0.8))
                                                        .lineLimit(2)
                                                }
                                            }
                                            Spacer()
                                            PingBadge(
                                                ms: vm.pings[item.id],
                                                pinging: vm.pingingIDs.contains(item.id)
                                                    || (vm.pinging && vm.pings[item.id] == nil)
                                            )
                                            if item.id == vm.selectedID {
                                                Image(systemName: "checkmark.circle.fill")
                                                    .foregroundStyle(theme.accentColor)
                                            }
                                        }
                                    }
                                    .swipeActions(edge: .trailing) {
                                        if item.protocolName == "openflux" {
                                            Button {
                                                openFluxDetail = item
                                            } label: {
                                                Label("Подробно", systemImage: "info.circle")
                                            }
                                            .tint(.mint)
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
                                        if item.subID == VM.manualSubID {
                                            Button(role: .destructive) {
                                                vm.deleteManualServer(item.id)
                                            } label: {
                                                Label("Удалить", systemImage: "trash")
                                            }
                                        }
                                    }
                                }
                            }
                        } header: {
                            HStack {
                                Button {
                                    vm.toggleCollapsed(sub.id)
                                } label: {
                                    HStack(spacing: 4) {
                                        Image(systemName: collapsed ? "chevron.right" : "chevron.down")
                                            .font(.caption)
                                            .foregroundStyle(.secondary)
                                        Text(sub.title.isEmpty ? hostOf(sub.url) : sub.title)
                                            .font(.subheadline.weight(.medium))
                                            .foregroundStyle(.secondary)
                                    }
                                }
                                .buttonStyle(.plain)
                                Spacer()
                                Button {
                                    vm.setActiveSub(sub.id)
                                } label: {
                                    Image(systemName: vm.activeSubID == sub.id
                                        ? "checkmark.circle.fill" : "circle")
                                        .font(.caption)
                                        .foregroundStyle(vm.activeSubID == sub.id
                                            ? theme.accentColor : .secondary)
                                }
                                .buttonStyle(.plain)
                                .accessibilityLabel("Активная подписка")
                                if !sub.url.isEmpty {
                                    Button {
                                        vm.refreshSubscription(sub.id)
                                    } label: {
                                        if vm.refreshingSubID == sub.id {
                                            ProgressView().controlSize(.mini)
                                        } else {
                                            Image(systemName: "arrow.clockwise")
                                        }
                                    }
                                    .disabled(vm.refreshingSubID != nil)
                                }
                                Button {
                                    vm.deleteSubscription(sub.id)
                                } label: {
                                    Image(systemName: "trash")
                                        .foregroundStyle(.red)
                                }
                            }
                        }
                    }
                }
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

    private func hostOf(_ url: String) -> String {
        URL(string: url)?.host ?? url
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
        let shareSchemes = ["vless://", "trojan://", "ss://", "vmess://", "hysteria2://", "hy2://"]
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
        PingPreset(name: "Google (gstatic)", url: "https://www.gstatic.com/generate_204"),
        PingPreset(name: "Cloudflare", url: "https://cp.cloudflare.com/generate_204"),
        PingPreset(name: "Apple", url: "https://captive.apple.com/hotspot-detect.html"),
        PingPreset(name: "Microsoft", url: "http://www.msftconnecttest.com/connecttest.txt"),
        PingPreset(name: "AdGuard", url: "https://adguard.com/generate_204"),
    ]

    /// URL выбранного пресета; nil — «Свой вариант» (произвольный URL)
    @State private var selectedPreset: String?

    /// Журнал туннеля для sheet (nil — sheet закрыт)
    @State private var tunnelLog: TunnelLogPayload?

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
    private var geoSection: some View {        Section("Геобазы") {
            if !geo.appGroupAvailable {
                Text("App Group недоступна при текущей подписи — списки загрузятся автоматически при подключении VPN")
                    .font(.caption)
                    .foregroundStyle(.secondary)
            } else {
                let m = vm.geo.current
                if let m {
                    LabeledContent("Версия", value: m.releaseTag)
                    LabeledContent("Обновлено", value: m.downloadedAt.formatted(date: .abbreviated, time: .shortened))
                    ForEach(m.files.sorted(by: { $0.key < $1.key }), id: \.key) { name, meta in
                        LabeledContent(name, value: "\(meta.size) байт")
                    }
                } else if vm.routingDNS.needsGeoData {
                    Text("Списки не загружены")
                        .foregroundStyle(.red)
                } else {
                    Text("Геобазы не загружены")
                        .foregroundStyle(.secondary)
                }
                if case .downloading = vm.geo.state {
                    ProgressView("Загрузка списков…")
                        .progressViewStyle(.linear)
                } else {
                    Button("Обновить списки") { vm.geo.refresh() }
                }
                if case .error(let msg) = vm.geo.state {
                    Text(msg)
                        .font(.caption)
                        .foregroundStyle(.red)
                }
                Toggle("Автообновление", isOn: $vm.routingDNS.geoAutoUpdate)
                if vm.routingDNS.geoAutoUpdate {
                    Stepper("Интервал: \(vm.routingDNS.geoUpdateIntervalDays) дн.",
                            value: $vm.routingDNS.geoUpdateIntervalDays, in: 1...90)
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
    private var diagnosticsSection: some View {
        Section("Диагностика") {
            Button("Журнал туннеля") {
                showTunnelLog(title: "Журнал туннеля", kind: .current)
            }
            Button("Журнал туннеля (предыдущий запуск)") {
                showTunnelLog(title: "Журнал (предыдущий запуск)", kind: .previous)
            }
            Text("Stderr процесса расширения: паники ядра со стеком и маркеры запуска/перезапуска. Доступен при включённом VPN или из App Group")
                .font(.caption)
                .foregroundStyle(.secondary)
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

    /// Секция «Оформление»: акцент и цвет кольца подключения — пресеты,
    /// RGB-слайдеры, HEX-поле, live-превью и сброс
    private var appearanceSection: some View {
        Section("Оформление") {
            appearancePreview
            ColorEditor(
                title: "Акцентный цвет",
                presets: [
                    ColorPreset(name: "Персиковый", rgb: ThemeSettings.defaultAccent),
                    ColorPreset(name: "Мятный", rgb: ColorRGB(r: 0x63, g: 0xE6, b: 0xC2)),
                    ColorPreset(name: "Лавандовый", rgb: ColorRGB(r: 0xC3, g: 0xA6, b: 0xFF)),
                    ColorPreset(name: "Голубой", rgb: ColorRGB(r: 0x6B, g: 0x8C, b: 0xF5)),
                    ColorPreset(name: "Коралловый", rgb: ColorRGB(r: 0xFF, g: 0x8A, b: 0x80)),
                ],
                isCustom: theme.accentCustom,
                rgb: $theme.accent
            )
            ColorEditor(
                title: "Цвет кольца",
                presets: [
                    ColorPreset(name: "Персиковый", rgb: ThemeSettings.defaultRing),
                    ColorPreset(name: "Зелёный классический", rgb: ColorRGB(r: 0x40, g: 0xD1, b: 0x73)),
                    ColorPreset(name: "Голубой", rgb: ColorRGB(r: 0x6B, g: 0x8C, b: 0xF5)),
                    ColorPreset(name: "Коралловый", rgb: ColorRGB(r: 0xFF, g: 0x8A, b: 0x80)),
                    ColorPreset(name: "Лавандовый", rgb: ColorRGB(r: 0xC3, g: 0xA6, b: 0xFF)),
                ],
                isCustom: theme.ringCustom,
                rgb: $theme.ring
            )
            Button(role: .destructive) {
                theme.reset()
            } label: {
                Label("Сбросить по умолчанию", systemImage: "arrow.counterclockwise")
            }
            Text("Акцент красит кнопки, табы и выделение; кольцо — индикатор подключения. Цвета состояний (подключение, ошибки) не меняются")
                .font(.caption)
                .foregroundStyle(.secondary)
        }
    }

    /// Live-превью: мини-кольцо с тем же градиентом, кнопка, бейдж протокола
    private var appearancePreview: some View {
        HStack(spacing: 20) {
            ZStack {
                Circle()
                    .stroke(theme.ringColor.opacity(0.15), lineWidth: 6)
                    .frame(width: 56, height: 56)
                Circle()
                    .stroke(
                        AngularGradient(
                            colors: [
                                theme.ringColor,
                                theme.ringColor.opacity(0.55),
                                theme.ringColor.opacity(0.12),
                                theme.ringColor,
                            ],
                            center: .center
                        ),
                        lineWidth: 6
                    )
                    .frame(width: 56, height: 56)
                Image(systemName: "power")
                    .font(.system(size: 18, weight: .medium))
                    .foregroundStyle(theme.ringColor)
            }
            .shadow(color: theme.ringColor.opacity(0.45), radius: 8)
            Button("Кнопка") {}
                .buttonStyle(.borderedProminent)
            ProtocolBadge(name: "vless")
            Spacer()
        }
        .padding(.vertical, 2)
    }

    var body: some View {
        NavigationStack {
            List {
                appearanceSection
                Section("Проверка серверов") {
                    Picker("Режим проверки", selection: $vm.pingMode) {
                        Text("Через ядро (точный)").tag("core")
                        Text("TCPing (быстрый)").tag("tcp")
                    }
                    .pickerStyle(.menu)
                    if vm.pingMode == "tcp" {
                        Text("TCPing измеряет только время отклика порта; Hysteria2 всегда проверяется через ядро")
                            .font(.caption)
                            .foregroundStyle(.secondary)
                    }
                    Picker("URL проверки", selection: $selectedPreset) {
                        ForEach(presets) { preset in
                            Text(preset.name).tag(Optional(preset.url))
                        }
                        Text("Свой вариант").tag(String?.none)
                    }
                    .pickerStyle(.menu)
                    .onChange(of: selectedPreset) { _, newValue in
                        if let newValue {
                            vm.pingTestURL = newValue
                        }
                    }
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
                    }
                    Text("Через этот URL измеряется задержка до серверов")
                        .font(.caption)
                        .foregroundStyle(.secondary)
                }
                Section {
                    Toggle("Автопереподключение", isOn: $vm.autoReconnect)
                    Text("Система будет автоматически поднимать VPN при обрыве")
                        .font(.caption)
                        .foregroundStyle(.secondary)
                    Toggle("Обновлять подписки при открытии", isOn: $vm.autoUpdateSubs)
                    Text("Устаревшие подписки (старше интервала из profile-update-interval) обновляются автоматически")
                        .font(.caption)
                        .foregroundStyle(.secondary)
                }
                Section("Маршрутизация") {
                    Picker("Маршрутизация", selection: $vm.routingDNS.mode) {
                        Text("Как в конфиге панели").tag("panel")
                        Text("Всё через VPN").tag("globalProxy")
                        Text("RU напрямую, остальное через VPN").tag("ruDirect")
                        Text("RU через VPN, остальное напрямую").tag("ruProxy")
                    }
                    .pickerStyle(.menu)
                    Text("Применяется при следующем подключении")
                        .font(.caption)
                        .foregroundStyle(.secondary)
                }
                if vm.routingDNS.mode != "panel" {
                    Section("DNS") {
                        Picker("Сервер DNS", selection: $vm.routingDNS.remoteDNSPreset) {
                            ForEach(RoutingDNSPreset.allCases, id: \.rawValue) { preset in
                                Text(preset.displayName).tag(preset.rawValue)
                            }
                        }
                        .pickerStyle(.menu)
                        if vm.routingDNS.remoteDNSPreset == "custom" {
                            TextField("Адрес DNS", text: $vm.routingDNS.customDNSAddress)
                                .keyboardType(.URL)
                                .autocapitalization(.none)
                                .disableAutocorrection(true)
                                .font(.system(.footnote, design: .monospaced))
                            if vm.routingDNS.customDNSAddress.trimmingCharacters(in: .whitespaces).isEmpty {
                                Text("Укажите адрес: IP (9.9.9.9) или DoH/DoT URL")
                                    .font(.caption)
                                    .foregroundStyle(.red)
                            } else {
                                Text("IP (9.9.9.9) или DoH/DoT URL")
                                    .font(.caption)
                                    .foregroundStyle(.secondary)
                            }
                        }
                        Toggle("Раздельный DNS (RU → Яндекс)", isOn: $vm.routingDNS.splitDNS)
                        Text("RU-домены резолвятся через 77.88.8.8, остальные — через выбранный сервер")
                            .font(.caption)
                            .foregroundStyle(.secondary)
                    }
                }
                geoSection
                diagnosticsSection
                Section("О приложении") {
                    LabeledContent("Версия", value: "0.1 (прототип)")
                    LabeledContent("Ядро", value: "Xray-core")
                }
            }
            .navigationTitle("Настройки")
            .sheet(item: $tunnelLog) { payload in
                TunnelLogSheet(payload: payload)
            }
        }
    }
}

/// Пресет цвета для секции «Оформление»
private struct ColorPreset: Identifiable {
    let name: String
    let rgb: ColorRGB
    var id: String { name }
}

/// Редактор одного цвета: кружки-пресеты, HEX-поле с валидацией,
/// раскрываемые RGB-слайдеры (0-255). Изменения применяются мгновенно.
private struct ColorEditor: View {
    let title: String
    let presets: [ColorPreset]
    let isCustom: Bool
    @Binding var rgb: ColorRGB

    @State private var hexText = ""
    @State private var showRGB = false

    private var hexValid: Bool {
        ColorRGB.parse(hex: hexText) != nil
    }

    var body: some View {
        VStack(alignment: .leading, spacing: 8) {
            HStack {
                Text(title)
                    .font(.subheadline.weight(.medium))
                if isCustom {
                    Text("изменён")
                        .font(.caption2)
                        .foregroundStyle(.secondary)
                }
                Spacer()
                Circle()
                    .fill(rgb.color)
                    .frame(width: 22, height: 22)
                    .overlay(Circle().stroke(.secondary.opacity(0.35), lineWidth: 1))
            }
            HStack(spacing: 12) {
                ForEach(presets) { preset in
                    Button {
                        rgb = preset.rgb
                        hexText = preset.rgb.hex
                    } label: {
                        Circle()
                            .fill(preset.rgb.color)
                            .frame(width: 30, height: 30)
                            .overlay(
                                Circle()
                                    .stroke(
                                        rgb == preset.rgb ? Color.primary : Color.clear,
                                        lineWidth: 2
                                    )
                                    .padding(-3)
                            )
                    }
                    .buttonStyle(.plain)
                    .accessibilityLabel(preset.name)
                }
                Spacer()
            }
            HStack(spacing: 8) {
                Text("HEX")
                    .font(.caption)
                    .foregroundStyle(.secondary)
                TextField("#RRGGBB", text: $hexText)
                    .font(.system(.footnote, design: .monospaced))
                    .autocorrectionDisabled(true)
                    .textInputAutocapitalization(.characters)
                    .foregroundStyle(hexValid ? Color.primary : Color.red)
                    .onChange(of: hexText) { _, new in
                        if let parsed = ColorRGB.parse(hex: new) {
                            rgb = parsed
                        }
                    }
                    .onAppear { hexText = rgb.hex }
            }
            DisclosureGroup("RGB-компоненты", isExpanded: $showRGB) {
                VStack(spacing: 6) {
                    rgbSlider("R", value: Binding(
                        get: { Double(rgb.r) },
                        set: { rgb.r = Int($0.rounded()) }
                    ))
                    rgbSlider("G", value: Binding(
                        get: { Double(rgb.g) },
                        set: { rgb.g = Int($0.rounded()) }
                    ))
                    rgbSlider("B", value: Binding(
                        get: { Double(rgb.b) },
                        set: { rgb.b = Int($0.rounded()) }
                    ))
                }
                .padding(.vertical, 2)
            }
        }
        .padding(.vertical, 2)
        .onChange(of: rgb) { _, new in
            if ColorRGB.parse(hex: hexText) != new {
                hexText = new.hex
            }
        }
    }

    private func rgbSlider(_ label: String, value: Binding<Double>) -> some View {
        HStack(spacing: 8) {
            Text(label)
                .font(.caption.monospaced())
                .foregroundStyle(.secondary)
                .frame(width: 14, alignment: .leading)
            Slider(value: value, in: 0...255, step: 1)
            Text("\(Int(value.wrappedValue))")
                .font(.system(.caption, design: .monospaced))
                .monospacedDigit()
                .foregroundStyle(.secondary)
                .frame(width: 34, alignment: .trailing)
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
private struct TunnelLogSheet: View {
    let payload: TunnelLogPayload
    @Environment(\.dismiss) private var dismiss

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
                    ShareLink(item: payload.text)
                }
            }
        }
    }
}
