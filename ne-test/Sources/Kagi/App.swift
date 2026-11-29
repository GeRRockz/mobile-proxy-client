@preconcurrency import NetworkExtension
import SwiftUI
import TunnelCore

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
    var servers: [SavedServer]
}

struct ServerItem: Identifiable {
    let id: UUID
    let subID: UUID
    let name: String
    let configJSON: String
    let desc: String?
}

struct UnsafeBox<T>: @unchecked Sendable {
    let value: T
}

/// Заголовки подписки, извлечённые из ответа сервера
struct SubscriptionHeaders {
    let title: String
    let info: String
    let announce: String
}

/// Ошибка загрузки подписки
struct FetchError: Error {
    let message: String
}

@MainActor final class VM: ObservableObject {
    @Published var vpnStatus: NEVPNStatus = .invalid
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

    private var manager: NETunnelProviderManager?
    private var pingGeneration = 0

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

    var isConnected: Bool { vpnStatus == .connected }
    var isTransitioning: Bool {
        vpnStatus == .connecting || vpnStatus == .disconnecting || vpnStatus == .reasserting
    }

    init() {
        pingTestURL = UserDefaults.standard.string(forKey: "pingTestURL")
            ?? "https://www.gstatic.com/generate_204"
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
        if let selString = UserDefaults.standard.string(forKey: "selectedServerID"),
           let selID = UUID(uuidString: selString),
           servers.contains(where: { $0.id == selID })
        {
            selectedID = selID
        } else if let savedSel = UserDefaults.standard.string(forKey: "selectedServer"),
                  let item = servers.first(where: { $0.name == savedSel })
        {
            setSelected(item.id)
        } else {
            setSelected(servers.first?.id)
        }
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
                let items = Self.parseXrayJSON(data)
                guard !items.isEmpty else {
                    self.errorText = "В подписке нет конфигов"
                    return
                }
                let sub = Subscription(
                    id: UUID(),
                    url: url,
                    title: headers.title,
                    info: headers.info,
                    announce: headers.announce,
                    servers: items
                )
                self.subs.append(sub)
                self.clearPings()
                if self.activeSubID == nil {
                    // Первая подписка — сразу активная
                    self.setActiveSub(sub.id)
                }
            }
        }
        return true
    }

    func refreshSubscription(_ id: UUID) {
        guard refreshingSubID == nil, subs.contains(where: { $0.id == id }) else { return }
        refreshingSubID = id
        Task { await self.refreshSubscriptionAsync(id) }
    }

    func refreshAllSubscriptions() {
        guard refreshingSubID == nil, !subs.isEmpty else { return }
        let ids = subs.map(\.id)
        Task {
            for id in ids {
                guard self.refreshingSubID == nil else { break }
                self.refreshingSubID = id
                await self.refreshSubscriptionAsync(id)
            }
        }
    }

    private func refreshSubscriptionAsync(_ id: UUID) async {
        guard let index = subs.firstIndex(where: { $0.id == id }) else { return }
        let url = subs[index].url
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
            let items = Self.parseXrayJSON(data)
            guard !items.isEmpty else {
                errorText = "В подписке нет конфигов"
                return
            }
            var sub = subs[index]
            // Сохраняем id серверов по имени, чтобы выбор и пинги пережили обновление
            let oldIDByName = Dictionary(
                sub.servers.map { ($0.name, $0.id) },
                uniquingKeysWith: { first, _ in first }
            )
            var newItems = items
            for i in newItems.indices {
                if let oldID = oldIDByName[newItems[i].name] {
                    newItems[i].id = oldID
                }
            }
            sub.title = headers.title
            sub.info = headers.info
            sub.announce = headers.announce
            sub.servers = newItems
            subs[index] = sub
            clearPings()
            let newIDs = Set(newItems.map(\.id))
            if let sel = selectedID, !newIDs.contains(sel), !servers.contains(where: { $0.id == sel }) {
                // Текущий выбор пропал при обновлении — берём первый сервер этой подписки
                setSelected(newItems.first?.id)
            }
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
        } else if let sel = selectedID, !servers.contains(where: { $0.id == sel }) {
            setSelected(servers.first?.id)
        }
    }

    /// Запрос подписки (UA "Happ/1.0" -> формат XRAY_JSON) + разбор заголовков
    private func fetchSubscriptionData(url: String) async -> Result<(SubscriptionHeaders, Data), FetchError> {
        guard let url = URL(string: url) else {
            return .failure(FetchError(message: "Некорректный URL подписки"))
        }
        var request = URLRequest(url: url)
        // UA, при котором сервер подписок отдаёт формат XRAY_JSON
        request.setValue("Happ/1.0", forHTTPHeaderField: "User-Agent")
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

    /// Заголовки profile-title / subscription-userinfo / announce из ответа сервера подписок
    private static func parseSubscriptionHeaders(_ response: HTTPURLResponse?) -> SubscriptionHeaders {
        guard let fields = response?.allHeaderFields else {
            return SubscriptionHeaders(title: "", info: "", announce: "")
        }
        var headers: [String: String] = [:]
        for (k, v) in fields {
            if let key = k as? String, let value = v as? String {
                headers[key.lowercased()] = value
            }
        }
        return SubscriptionHeaders(
            title: decodeTitle(headers["profile-title"]),
            info: userInfoLine(headers["subscription-userinfo"]),
            announce: decodeTitle(headers["announce"])
        )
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

    /// Нормализация URL подписки (scheme://host, строчные) для сравнения дубликатов; nil = некорректный
    static func normalizedSubURL(_ raw: String) -> String? {
        guard let url = URL(string: raw.trimmingCharacters(in: .whitespacesAndNewlines)),
              url.scheme == "http" || url.scheme == "https",
              let host = url.host, !host.isEmpty
        else { return nil }
        return url.scheme!.lowercased() + "://" + host.lowercased()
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

    /// Парсинг XRAY_JSON: массив конфигов -> серверы со стабильными id
    static func parseXrayJSON(_ data: Data) -> [SavedServer] {
        guard let array = try? JSONSerialization.jsonObject(with: data) as? [[String: Any]] else {
            return []
        }
        var items: [SavedServer] = []
        for var config in array {
            let name = config["remarks"] as? String ?? "Сервер \(items.count + 1)"
            let desc = (config["meta"] as? [String: Any])?["serverDescription"] as? String
            config["inbounds"] = [[
                "tag": "tun",
                "port": 0,
                "protocol": "tun",
                "settings": ["mtu": 1500, "name": "utun9"],
            ]]
            guard let serialized = try? JSONSerialization.data(withJSONObject: config),
                  let jsonString = String(data: serialized, encoding: .utf8)
            else { continue }
            items.append(SavedServer(name: name, json: jsonString, desc: desc))
        }
        return items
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
        if selectedID == nil || !sub.servers.contains(where: { $0.id == selectedID }) {
            setSelected(sub.servers.first?.id)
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

    /// Пингует все серверы параллельно (не более 3 одновременно).
    /// Таймаут 6 с зашит в Go-части (pingConfig).
    func pingAll() {
        guard !pinging, !servers.isEmpty else { return }
        guard let url = URL(string: pingTestURL.trimmingCharacters(in: .whitespacesAndNewlines)),
              url.scheme?.hasPrefix("http") == true
        else {
            errorText = "Некорректный URL проверки (Настройки)"
            return
        }
        pingGeneration += 1
        let gen = pingGeneration
        pinging = true
        pings = [:]
        pingErrors = [:]
        let items = servers
        let testURL = url.absoluteString
        Task.detached { [weak self] in
            await withTaskGroup(of: (UUID, Int, String?).self) { group in
                var queue = items
                var inFlight = 0
                let maxConcurrent = 3
                while !queue.isEmpty || inFlight > 0 {
                    while inFlight < maxConcurrent, !queue.isEmpty {
                        let server = queue.removeFirst()
                        inFlight += 1
                        group.addTask {
                            let (ms, err) = await Self.ping(configJSON: server.configJSON, testURL: testURL)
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
        guard let url = URL(string: pingTestURL.trimmingCharacters(in: .whitespacesAndNewlines)),
              url.scheme?.hasPrefix("http") == true
        else {
            errorText = "Некорректный URL проверки (Настройки)"
            return
        }
        let gen = pingGeneration
        pingingIDs.insert(server.id)
        let testURL = url.absoluteString
        Task.detached { [weak self] in
            let (ms, err) = await Self.ping(configJSON: server.configJSON, testURL: testURL)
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

    nonisolated private static func ping(configJSON: String, testURL: String) async -> (Int, String?) {
        await withCheckedContinuation { continuation in
            DispatchQueue.global(qos: .userInitiated).async {
                continuation.resume(returning: pingBlocking(configJSON: configJSON, testURL: testURL))
            }
        }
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
        if isConnected || isTransitioning {
            manager?.connection.stopVPNTunnel()
            refresh()
        } else {
            start()
        }
    }

    func start() {
        guard let server = selectedServer else {
            errorText = "Выберите сервер"
            return
        }
        let mgr = manager ?? NETunnelProviderManager()
        let proto = NETunnelProviderProtocol()
        proto.providerBundleIdentifier = "ru.gerrockz.kagi.PacketTunnel"
        proto.serverAddress = server.name
        proto.providerConfiguration = ["config": server.configJSON]
        mgr.protocolConfiguration = proto
        mgr.localizedDescription = "Kagi"
        mgr.isEnabled = true

        let box = UnsafeBox(value: mgr)
        mgr.saveToPreferences { [weak self] error in
            let errText = error?.localizedDescription
            Task { @MainActor in
                guard let self else { return }
                if let errText {
                    self.errorText = "save error: \(errText)"
                    return
                }
                box.value.loadFromPreferences { _ in
                    Task { @MainActor in
                        do {
                            try box.value.connection.startVPNTunnel()
                            self.manager = box.value
                            self.refresh()
                        } catch {
                            self.errorText = "start error: \(error.localizedDescription)"
                        }
                    }
                }
            }
        }
    }
}

// MARK: - Дизайн-токены

enum Theme {
    static let accent = Color(red: 0.42, green: 0.55, blue: 0.96)
    static let connected = Color(red: 0.25, green: 0.82, blue: 0.45)
    static let disconnected = Color.gray
    static let transitioning = Color.orange
}

// MARK: - Корень

struct RootView: View {
    @StateObject private var vm = VM()

    var body: some View {
        TabView {
            HomeView()
                .tabItem { Label("Главная", systemImage: "power") }
            ServersView()
                .tabItem { Label("Серверы", systemImage: "server.rack") }
            SettingsView()
                .tabItem { Label("Настройки", systemImage: "gearshape") }
        }
        .tint(Theme.accent)
        .environmentObject(vm)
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

struct HomeView: View {
    @EnvironmentObject private var vm: VM
    @State private var showServerPicker = false

    private var ringColor: Color {
        if vm.isConnected { return Theme.connected }
        if vm.isTransitioning { return Theme.transitioning }
        return Theme.disconnected
    }

    var body: some View {
        NavigationStack {
            VStack(spacing: 32) {
                Spacer()

                Button { vm.toggle() } label: {
                    ZStack {
                        Circle()
                            .stroke(ringColor.opacity(0.25), lineWidth: 14)
                            .frame(width: 210, height: 210)
                        Circle()
                            .stroke(ringColor, lineWidth: 14)
                            .frame(width: 210, height: 210)
                            .scaleEffect(vm.isTransitioning ? 1.04 : 1.0)
                            .animation(
                                vm.isTransitioning
                                ? .easeInOut(duration: 0.8).repeatForever(autoreverses: true)
                                : .default,
                                value: vm.isTransitioning
                            )
                        Image(systemName: "power")
                            .font(.system(size: 64, weight: .medium))
                            .foregroundStyle(ringColor)
                    }
                }
                .buttonStyle(.plain)
                .disabled(vm.selectedServer == nil && !vm.isConnected)

                Text(statusText(vm.vpnStatus))
                    .font(.title3.weight(.semibold))
                    .foregroundStyle(ringColor)

                if let server = vm.selectedServer, !vm.activeServers.isEmpty {
                    Button {
                        showServerPicker = true
                    } label: {
                        HStack(spacing: 8) {
                            Image(systemName: "server.rack")
                            Text(server.name)
                            Image(systemName: "chevron.up.chevron.down")
                                .font(.caption2)
                        }
                        .font(.subheadline)
                        .foregroundStyle(.secondary)
                        .padding(.horizontal, 16)
                        .padding(.vertical, 8)
                        .background(.quaternary, in: Capsule())
                    }
                    .buttonStyle(.plain)
                } else {
                    Text("Добавьте подписку на вкладке «Серверы»")
                        .font(.subheadline)
                        .foregroundStyle(.secondary)
                }

                if let err = vm.errorText {
                    Text(err)
                        .font(.footnote)
                        .foregroundStyle(.red)
                        .multilineTextAlignment(.center)
                        .padding(.horizontal)
                }

                Spacer()
                Spacer()
            }
            .navigationTitle("Kagi")
            .sheet(isPresented: $showServerPicker) {
                ServerPickerView()
                    .environmentObject(vm)
            }
        }
    }
}

// MARK: - Выбор сервера

struct ServerPickerView: View {
    @EnvironmentObject private var vm: VM
    @Environment(\.dismiss) private var dismiss

    private var activeSub: Subscription? {
        vm.subs.first { $0.id == vm.activeSubID }
    }

    private func hostOf(_ url: String) -> String {
        URL(string: url)?.host ?? url
    }

    var body: some View {
        NavigationStack {
            List {
                Section {
                    ForEach(vm.activeServers) { server in
                        Button {
                            vm.select(server)
                            dismiss()
                        } label: {
                            HStack {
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
                                        .foregroundStyle(Theme.accent)
                                }
                            }
                        }
                        .swipeActions(edge: .trailing) {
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
    @State private var newSubURL = ""

    var body: some View {
        NavigationStack {
            List {
                Section("Добавить подписку") {
                    HStack(spacing: 8) {
                        TextField("https://…", text: $newSubURL)
                            .keyboardType(.URL)
                            .autocapitalization(.none)
                            .disableAutocorrection(true)
                            .font(.system(.footnote, design: .monospaced))
                            .submitLabel(.done)
                            .onSubmit { addSubscriptionFromField() }
                        Button {
                            pasteFromClipboard()
                        } label: {
                            Image(systemName: "doc.on.clipboard")
                        }
                        if vm.addingSub {
                            ProgressView().controlSize(.mini)
                        } else {
                            Button("Добавить") {
                                addSubscriptionFromField()
                            }
                            .disabled(newSubURL.trimmingCharacters(in: .whitespaces).isEmpty)
                        }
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
                                        HStack {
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
                                                    .foregroundStyle(Theme.accent)
                                            }
                                        }
                                    }
                                    .swipeActions(edge: .trailing) {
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
                                            ? Theme.accent : .secondary)
                                }
                                .buttonStyle(.plain)
                                .accessibilityLabel("Активная подписка")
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
        }
    }

    private func addSubscriptionFromField() {
        if vm.addSubscription(url: newSubURL) {
            newSubURL = ""
        }
    }

    private func pasteFromClipboard() {
        guard let text = UIPasteboard.general.string,
              let url = URL(string: text.trimmingCharacters(in: .whitespacesAndNewlines)),
              url.scheme?.hasPrefix("http") == true
        else {
            vm.errorText = "В буфере нет URL подписки"
            return
        }
        newSubURL = text.trimmingCharacters(in: .whitespacesAndNewlines)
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

// MARK: - Настройки

struct SettingsView: View {
    @EnvironmentObject private var vm: VM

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

    init() {
        let url = UserDefaults.standard.string(forKey: "pingTestURL")
            ?? "https://www.gstatic.com/generate_204"
        _selectedPreset = State(initialValue: Self.pingPresets.first { $0.url == url }?.url)
    }

    var body: some View {
        NavigationStack {
            List {
                Section("Проверка серверов") {
                    Picker("URL проверки", selection: $selectedPreset) {
                        ForEach(Self.pingPresets) { preset in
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
                Section("О приложении") {
                    LabeledContent("Версия", value: "0.1 (прототип)")
                    LabeledContent("Ядро", value: "Xray-core")
                }
                Section("Скоро") {
                    Text("Правила маршрутизации")
                        .foregroundStyle(.secondary)
                    Text("Автовыбор сервера")
                        .foregroundStyle(.secondary)
                    Text("Настройки DNS")
                        .foregroundStyle(.secondary)
                }
            }
            .navigationTitle("Настройки")
        }
    }
}
