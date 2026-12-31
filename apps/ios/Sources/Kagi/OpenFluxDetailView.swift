import SwiftUI

@MainActor
final class OpenFluxDetailModel: ObservableObject {
    @Published var status: OpenFluxStatus?
    @Published var entries: [OpenFluxLogEntry] = []
    @Published var exitIP: OpenFluxExitIP?
    @Published var exitIPError: String?
    @Published var exitIPRefreshing = false
    @Published var unreachable = false
    @Published var retryingCarriers: Set<String> = []
    @Published var retryErrors: [String: String] = [:]
    @Published var activatingCarriers: Set<String> = []
    @Published var activateErrors: [String: String] = [:]

    private var logCursor = 0
    private var runID: String?
    private var pollTask: Task<Void, Never>?
    private var exitIPTask: Task<Void, Never>?
    private let serverID: UUID

    init(serverID: UUID) {
        self.serverID = serverID
    }

    func start() {
        pollTask?.cancel()
        pollTask = Task { [weak self] in
            while !Task.isCancelled {
                await self?.pollOnce()
                try? await Task.sleep(nanoseconds: 2_000_000_000)
            }
        }
    }

    func stop() {
        pollTask?.cancel()
        pollTask = nil
        exitIPTask?.cancel()
        exitIPTask = nil
        status = nil
        exitIP = nil
        entries = []
        runID = nil
        logCursor = 0
    }

    private func pollOnce() async {
        let response = await OpenFluxStatusClient.status(serverID: serverID)
        guard !Task.isCancelled else { return }
        guard let status = response else {
            unreachable = true
            return
        }
        unreachable = false
        self.status = status
        if let ip = status.exitIP {
            exitIP = ip
        }
        // Перезапуск адаптера: журнал начался заново — сбрасываем курсор
        if let run = status.startedAt, run != runID {
            runID = run
            logCursor = 0
            entries = []
        }
        if let response = await OpenFluxStatusClient.log(since: logCursor, serverID: serverID), !Task.isCancelled {
            if let list = response.entries, !list.isEmpty {
                entries.append(contentsOf: list)
                if entries.count > 200 {
                    entries.removeFirst(entries.count - 200)
                }
            }
            if let next = response.next {
                logCursor = max(logCursor, next)
            }
        }
    }

    /// POST /openflux/retry для одного носителя (type) или всех (nil);
    /// состояние — по ключу type, ошибка 400 показывается под строкой
    /// и автоматически убирается через ~15 с
    func retry(carrier type: String?) {
        let key = type ?? ""
        guard !retryingCarriers.contains(key) else { return }
        retryingCarriers.insert(key)
        clearErrors(key)
        Task { [weak self, serverID] in
            let result = await OpenFluxStatusClient.retry(carrier: type, serverID: serverID)
            self?.retryingCarriers.remove(key)
            if let error = result?.error, !error.isEmpty {
                self?.setAutoClearingError(error, key: key, path: \.retryErrors)
            } else if result == nil {
                self?.setAutoClearingError("Расширение не отвечает", key: key, path: \.retryErrors)
            }
        }
    }

    /// POST /openflux/activate — асинхронное переключение на носитель;
    /// успех виден по статусу (session.manualCarrier), ошибка 400 — под
    /// строкой носителя и убирается через ~15 с
    func activate(carrier type: String) {
        guard !activatingCarriers.contains(type), !retryingCarriers.contains(type) else { return }
        activatingCarriers.insert(type)
        clearErrors(type)
        Task { [weak self, serverID] in
            let result = await OpenFluxStatusClient.activate(carrier: type, serverID: serverID)
            self?.activatingCarriers.remove(type)
            if let error = result?.error, !error.isEmpty {
                self?.setAutoClearingError(error, key: type, path: \.activateErrors)
            } else if result == nil {
                self?.setAutoClearingError("Расширение не отвечает", key: type, path: \.activateErrors)
            }
        }
    }

    /// Устойчивый ключ носителя: type, иначе name; nil — оба пусты
    static func carrierKey(_ carrier: OpenFluxCarrier) -> String? {
        if let type = carrier.type, !type.isEmpty { return type }
        if let name = carrier.name, !name.isEmpty { return name }
        return nil
    }

    /// POST /openflux/retry — по носителю (type или name; оба пусты —
    /// ошибка под строкой, не молчим)
    func retry(carrier: OpenFluxCarrier) {
        guard let key = Self.carrierKey(carrier) else {
            setAutoClearingError(
                "Не удалось определить носитель", key: carrier.id, path: \.retryErrors
            )
            return
        }
        retry(carrier: key)
    }

    /// POST /openflux/activate — по носителю (type или name; оба пусты —
    /// ошибка под строкой, не молчим)
    func activate(carrier: OpenFluxCarrier) {
        guard let key = Self.carrierKey(carrier) else {
            setAutoClearingError(
                "Не удалось определить носитель", key: carrier.id, path: \.activateErrors
            )
            return
        }
        activate(carrier: key)
    }

    /// Ошибки носителя гаснут при следующем действии по нему
    private func clearErrors(_ key: String) {
        retryErrors[key] = nil
        activateErrors[key] = nil
    }

    /// Записать ошибку с авто-очисткой через ~15 с (если не заменена новой)
    private func setAutoClearingError(
        _ message: String,
        key: String,
        path: ReferenceWritableKeyPath<OpenFluxDetailModel, [String: String]>
    ) {
        self[keyPath: path][key] = message
        Task { [weak self] in
            try? await Task.sleep(nanoseconds: 15_000_000_000)
            guard let self, self[keyPath: path][key] == message else { return }
            self[keyPath: path][key] = nil
        }
    }

    /// POST /openflux/exit-ip + опрос результата до inProgress=false (таймаут ~15с)
    func refreshExitIP() {
        guard !exitIPRefreshing else { return }
        exitIPRefreshing = true
        exitIPError = nil
        exitIPTask = Task { [weak self, serverID] in
            defer { self?.exitIPRefreshing = false }
            let started = await OpenFluxStatusClient.refreshExitIP(serverID: serverID)
            guard started else {
                self?.exitIPError = "Замер не запущен: VPN не подключён или адаптер не отвечает"
                return
            }
            for _ in 0..<10 {
                if Task.isCancelled { return }
                try? await Task.sleep(nanoseconds: 1_500_000_000)
                if Task.isCancelled { return }
                if let result = await OpenFluxStatusClient.exitIP(serverID: serverID) {
                    self?.exitIP = result
                    if result.inProgress != true { return }
                }
            }
            self?.exitIPError = "Замер не завершился (таймаут)"
        }
    }
}

struct OpenFluxDetailView: View {
    @EnvironmentObject private var vm: VM
    @EnvironmentObject private var theme: ThemeSettings
    @Environment(\.dismiss) private var dismiss
    @StateObject private var model: OpenFluxDetailModel
    @State private var authRequest: AuthRequest?
    let server: ServerItem

    init(server: ServerItem) {
        self.server = server
        _model = StateObject(wrappedValue: OpenFluxDetailModel(serverID: server.id))
    }

    private struct AuthRequest: Identifiable {
        let id = UUID()
        let carrier: String
        let startURL: URL
        let captcha: OpenFluxCaptcha?
        var proxy: String?
    }

    private var isActiveProfile: Bool {
        vm.isConnected && vm.activeOpenFluxServerID == server.id
    }

    var body: some View {
        NavigationStack {
            Group {
                if isActiveProfile {
                    liveContent
                } else if vm.isTransitioning {
                    VStack(spacing: 8) {
                        ProgressView()
                        Text("VPN подключается…")
                            .font(.subheadline)
                            .foregroundStyle(.secondary)
                    }
                    .padding(.vertical, 120)
                } else {
                    offContent
                }
            }
            .navigationTitle(server.name)
            .navigationBarTitleDisplayMode(.inline)
            .toolbar {
                ToolbarItem(placement: .topBarLeading) {
                    Button("Готово") { dismiss() }
                }
            }
        }
        .onAppear {
            syncPolling()
            OpenFluxNotifications.requestIfNeeded()
        }
        .onDisappear { model.stop() }
        .onChange(of: isActiveProfile) { _, _ in syncPolling() }
        .onChange(of: vm.activeOpenFluxServerID) { _, activeID in
            if activeID != server.id { authRequest = nil }
        }
        .sheet(item: $authRequest) { request in
            OpenFluxAuthSheet(
                carrier: request.carrier,
                startURL: request.startURL,
                ua: request.captcha?.ua,
                serverID: server.id,
                proxy: request.proxy,
                scope: request.captcha?.scope,
                exitRequest: request.captcha?.time
            )
            .environmentObject(vm)
            .environmentObject(theme)
        }
    }

    /// Открыть проверку: для scope=exit берём captcha.proxy либо лениво
    /// поднимаем прокси через /openflux/auth-proxy; недоступен — sheet
    /// покажет предупреждение и попробует напрямую
    private func openAuth() {
        guard isActiveProfile else { return }
        let captcha = model.status?.captcha
        let request = AuthRequest(
            carrier: authCarrier, startURL: authStartURL, captcha: captcha, proxy: captcha?.proxy
        )
        Task {
            var request = request
            if captcha?.scope == "exit", request.proxy?.isEmpty != false {
                request.proxy = await OpenFluxStatusClient.authProxy(serverID: server.id)
            }
            if isActiveProfile { authRequest = request }
        }
    }

    private func syncPolling() {
        if isActiveProfile {
            model.start()
        } else {
            model.stop()
        }
    }

    private var offContent: some View {
        VStack(spacing: 12) {
            Image(systemName: "wifi.slash")
                .font(.system(size: 40))
                .foregroundStyle(.secondary)
            Text(vm.isConnected ? "Подключён другой профиль" : "VPN выключен")
                .font(.headline)
            Text("Статус носителей, капча и exit IP доступны только при подключённом VPN. Подключитесь к этому серверу на главной вкладке.")
                .font(.subheadline)
                .foregroundStyle(.secondary)
                .multilineTextAlignment(.center)
                .padding(.horizontal, 32)
            Text("OpenFlux — экспериментальный туннель через облачные сервисы (Яндекс и т.п.) для обхода блокировок")
                .font(.caption)
                .foregroundStyle(.secondary)
                .multilineTextAlignment(.center)
                .padding(.horizontal, 32)
            if let url = Self.projectURL {
                Link(destination: url) {
                    Label("Проект OpenFlux", systemImage: "arrow.up.right.square")
                        .font(.caption)
                }
            }
        }
        .padding(.vertical, 120)
    }

    /// Стартовый URL проверки: captcha.url из статуса, иначе паспорт
    /// (сам приведёт на капчу или логин при необходимости)
    private var authStartURL: URL {
        if let url = model.status?.captcha?.url, !url.isEmpty,
           let parsed = URL(string: url)
        {
            return parsed
        }
        return URL(string: "https://passport.yandex.ru/auth")!
    }

    private var authCarrier: String {
        model.status?.captcha?.carrier ?? verificationCarrier?.type ?? "vyandex"
    }

    /// Носитель, требующий проверки Яндекса, — по errorType/docStatus
    /// (парковка с captcha/login бывает и без captcha-поля в статусе)
    private var verificationCarrier: OpenFluxCarrier? {
        model.status?.carriers?.first {
            ($0.errorType == "captcha" || $0.errorType == "login")
                || ($0.docStatus == "captcha" || $0.docStatus == "login")
        }
    }

    private var verificationNeeded: Bool {
        model.status?.captcha != nil || verificationCarrier != nil
    }

    private func retryCarrier(_ carrier: OpenFluxCarrier) {
        guard isActiveProfile else { return }
        model.retry(carrier: carrier)
    }

    private func retryAll() {
        guard isActiveProfile else { return }
        model.retry(carrier: nil)
    }

    /// Переключение доступно на не-активном носителе без ошибки парковки
    /// (reserve/up/connecting); parked/failed/captcha — сначала retry/cookies
    private func canActivate(_ carrier: OpenFluxCarrier) -> Bool {
        isActiveProfile && vm.activeServerID != VM.autoServerID
            && (carrier.state == "reserve" || carrier.state == "up" || carrier.state == "connecting")
    }

    private func activateCarrier(_ carrier: OpenFluxCarrier) {
        guard canActivate(carrier) else { return }
        model.activate(carrier: carrier)
    }

    private var liveContent: some View {
        List {
            aboutSection
            if model.status?.state == "parked" {
                parkedBanner
            }
            stateSection
            carriersSection
            if verificationNeeded {
                captchaSection
            }
            exitIPSection
            logSection
        }
        .listRowBackground(Theme.cardBackground)
        .listSectionSpacing(8)
    }

    /// Ссылка на проект OpenFlux (репозиторий)
    private static let projectURL = URL(string: "https://github.com/p1neappleXpress/OpenFlux")

    /// Пометка о протоколе: экспериментальный туннель через облачные
    /// сервисы для обхода блокировок + ссылка на проект
    private var aboutSection: some View {
        Section {
            Text("OpenFlux — экспериментальный туннель через облачные сервисы (Яндекс и т.п.) для обхода блокировок")
                .font(.caption)
                .foregroundStyle(.secondary)
            if let url = Self.projectURL {
                Link(destination: url) {
                    Label("Проект OpenFlux", systemImage: "arrow.up.right.square")
                        .font(.caption)
                }
            }
        } header: {
            Text("О протоколе")
        }
    }

    private var parkedBanner: some View {
        Section {
            HStack(spacing: 8) {
                Image(systemName: "exclamationmark.octagon.fill")
                    .foregroundStyle(.orange)
                Text("Туннель остановлен: требуется проверка Яндекса")
                    .font(.subheadline.weight(.medium))
            }
            HStack(spacing: 12) {
                Button {
                    openAuth()
                } label: {
                    Label("Пройти проверку", systemImage: "checkmark.shield")
                }
                .buttonStyle(.borderedProminent)
                Button {
                    retryAll()
                } label: {
                    Label("Повторить", systemImage: "arrow.clockwise")
                }
                .buttonStyle(.bordered)
                Spacer()
            }
            Text("Войдите в аккаунт Яндекса или пройдите капчу — cookies передадутся в туннель, после чего он перезапустится")
                .font(.caption)
                .foregroundStyle(.secondary)
        }
        .listRowBackground(Theme.transitioning.opacity(0.08))
        .listRowSeparator(.hidden)
    }

    private var stateSection: some View {
        Section("Состояние") {
            if let status = model.status {
                HStack {
                    Circle()
                        .fill(Self.stateColor(status.state))
                        .frame(width: 10, height: 10)
                    Text(Self.stateText(status.state))
                    Spacer()
                    if let since = Self.shortTime(status.stateSince) {
                        Text("с \(since)")
                            .font(.caption)
                            .foregroundStyle(.secondary)
                    }
                }
                if let error = status.error, !error.isEmpty {
                    Text(error)
                        .font(.footnote)
                        .foregroundStyle(.red)
                }
                if let session = status.session {
                    if let transport = session.activeTransport, !transport.isEmpty {
                        LabeledContent("Транспорт", value: transport)
                    }
                    if let mode = session.mode, !mode.isEmpty {
                        LabeledContent("Режим", value: mode == "session" ? "сессия" : "классический")
                    }
                    if let live = session.liveTransports, !live.isEmpty {
                        LabeledContent("Доступны", value: live.joined(separator: ", "))
                    }
                } else if status.state != "stopped" {
                    LabeledContent("Сессия", value: "нет")
                }
                if let handshake = status.handshake {
                    LabeledContent("Handshake", value: Self.handshakeText(handshake))
                }
                if let stats = status.session?.stats {
                    let sent = Self.bytesText(stats.bytesSent ?? 0)
                    let received = Self.bytesText(stats.bytesReceived ?? 0)
                    LabeledContent("Трафик", value: "↑ \(sent) · ↓ \(received)")
                    if let reconnects = stats.reconnects, reconnects > 0 {
                        LabeledContent("Реконнекты", value: "\(reconnects)")
                    }
                }
                if let socks = status.socksAddr, !socks.isEmpty {
                    LabeledContent("SOCKS", value: socks)
                        .font(.system(.footnote, design: .monospaced))
                }
            } else if model.unreachable {
                if vm.vpnStatus == .connected || vm.vpnStatus == .connecting {
                    // Система считает VPN включённым, а сервер молчит — аномалия
                    Text("Расширение не отвечает (диагностический сервер 127.0.0.1:19777)")
                        .font(.footnote)
                        .foregroundStyle(.red)
                } else {
                    Text("VPN выключен — подключитесь, чтобы видеть живой статус")
                        .font(.footnote)
                        .foregroundStyle(.secondary)
                }
            } else {
                HStack(spacing: 8) {
                    ProgressView().controlSize(.small)
                    Text("Загрузка статуса…")
                        .font(.subheadline)
                        .foregroundStyle(.secondary)
                }
            }
        }
    }

    private var carriersSection: some View {
        Section {
            Text(vm.activeServerID == VM.autoServerID
                ? "⟳ — разбудить резерв. Выбор носителя доступен при подключении к профилю напрямую."
                : "⇄ — сделать активным · ⟳ — разбудить резерв")
                .font(.caption2)
                .foregroundStyle(.tertiary)
                .listRowBackground(Color.clear)
                .listRowSeparator(.hidden)
                .listRowInsets(EdgeInsets(top: 2, leading: 16, bottom: 0, trailing: 16))
            if let carriers = model.status?.carriers, !carriers.isEmpty {
                ForEach(carriers) { carrier in
                    CarrierRow(
                        model: model, carrier: carrier, canActivate: canActivate(carrier),
                        activate: activateCarrier, retry: retryCarrier
                    )
                        .swipeActions(edge: .trailing) {
                            if canActivate(carrier) {
                                Button {
                                    activateCarrier(carrier)
                                } label: {
                                    Label("Переключиться", systemImage: "arrow.left.arrow.right")
                                }
                                .tint(theme.accentColor)
                            }
                            Button {
                                retryCarrier(carrier)
                            } label: {
                                Label("Повторить", systemImage: "arrow.clockwise")
                            }
                            .tint(.gray)
                        }
                        .contextMenu {
                            if canActivate(carrier) {
                                Button {
                                    activateCarrier(carrier)
                                } label: {
                                    Label("Переключиться на этот носитель", systemImage: "arrow.left.arrow.right")
                                }
                            }
                            Button {
                                retryCarrier(carrier)
                            } label: {
                                Label("Разбудить (не переключая)", systemImage: "arrow.clockwise")
                            }
                        }
                }
            } else if model.status != nil {
                Text("Нет данных о носителях")
                    .font(.subheadline)
                    .foregroundStyle(.secondary)
            } else {
                Text("…")
                    .foregroundStyle(.tertiary)
            }
        } header: {
            Text("Носители")
        }
    }

    private var verificationTitle: String {
        let reason = model.status?.captcha?.reason ?? {
            if verificationCarrier?.errorType == "login" || verificationCarrier?.docStatus == "login" {
                return "login"
            }
            return "captcha"
        }()
        let name = model.status?.captcha?.carrier
            ?? verificationCarrier?.name
            ?? verificationCarrier?.type
            ?? "—"
        return reason == "login"
            ? "Носитель \(name) требует вход в аккаунт"
            : "Носитель \(name) требует капчу"
    }

    private var captchaSection: some View {
        Section {
            HStack(spacing: 8) {
                Image(systemName: "exclamationmark.shield.fill")
                    .foregroundStyle(.orange)
                Text(verificationTitle)
                    .font(.subheadline.weight(.medium))
            }
            if model.status?.captcha?.scope == "exit" {
                Text("Проверка нужна серверу (exit)")
                    .font(.caption)
                    .foregroundStyle(.secondary)
                Text("После входа cookies будут переданы ноде, через которую работает туннель")
                    .font(.caption)
                    .foregroundStyle(.secondary)
            }
            if let url = model.status?.captcha?.url, !url.isEmpty {
                Text(url)
                    .font(.system(.caption, design: .monospaced))
                    .foregroundStyle(.secondary)
                    .lineLimit(2)
                    .textSelection(.enabled)
                Button {
                    UIPasteboard.general.string = url
                } label: {
                    Label("Копировать URL", systemImage: "doc.on.doc")
                }
                .buttonStyle(.bordered)
            }
            Button {
                openAuth()
            } label: {
                Label("Пройти проверку", systemImage: "checkmark.shield")
            }
            .buttonStyle(.borderedProminent)
            Text("Проверка откроется во встроенном окне: пройдите капчу или войдите в аккаунт — cookies Яндекса передадутся в туннель автоматически")
                .font(.caption)
                .foregroundStyle(.secondary)
        } header: {
            Text("Требуется проверка")
        }
        .listRowBackground(Color.orange.opacity(0.08))
        .listRowSeparator(.hidden)
    }

    private var exitIPValue: String {
        guard let ip = model.exitIP?.ip, !ip.isEmpty else { return "—" }
        return ip
    }

    private var exitIPSection: some View {
        Section("Exit IP") {
            LabeledContent("IP", value: exitIPValue)
                .font(.system(.footnote, design: .monospaced))
            if let ip = model.exitIP, exitIPValue != "—", let time = Self.shortTime(ip.time) {
                LabeledContent("Замер", value: time)
            }
            if let error = model.exitIP?.error, !error.isEmpty {
                Text(error)
                    .font(.footnote)
                    .foregroundStyle(.red)
            }
            Button {
                if isActiveProfile { model.refreshExitIP() }
            } label: {
                if model.exitIPRefreshing {
                    HStack(spacing: 8) {
                        ProgressView().controlSize(.small)
                        Text("Измерение…")
                    }
                } else {
                    Label("Обновить", systemImage: "arrow.clockwise")
                }
            }
            .disabled(model.exitIPRefreshing)
            if let error = model.exitIPError {
                Text(error)
                    .font(.footnote)
                    .foregroundStyle(.red)
            }
            Text("Запрос идёт через туннель OpenFlux и может занять несколько секунд")
                .font(.caption)
                .foregroundStyle(.secondary)
        }
    }

    private var logSection: some View {
        Section("События") {
            if model.entries.isEmpty {
                Text(model.status == nil ? "…" : "Пока нет записей")
                    .font(.subheadline)
                    .foregroundStyle(.secondary)
            } else {
                ForEach(model.entries) { entry in
                    VStack(alignment: .leading, spacing: 2) {
                        HStack(spacing: 6) {
                            if let time = Self.shortTime(entry.time) {
                                Text(time)
                            }
                            Text(entry.event ?? "")
                            if let carrier = entry.carrier, !carrier.isEmpty {
                                Text("· \(carrier)")
                            }
                            Spacer()
                        }
                        .font(.system(.caption, design: .monospaced))
                        .foregroundStyle(.secondary)
                        Text(entry.message ?? "")
                            .font(.system(.caption, design: .monospaced))
                            .textSelection(.enabled)
                    }
                    .padding(.vertical, 1)
                }
            }
        }
    }

    static func handshakeText(_ handshake: OpenFluxHandshake) -> String {
        guard handshake.ok == true else { return "не завершён" }
        var text = handshake.ms.map { "\($0) мс" } ?? "ок"
        if let at = shortTime(handshake.at) {
            text += " · \(at)"
        }
        return text
    }

    static func stateText(_ state: String?) -> String {
        switch state {
        case "connected": return "Подключено"
        case "connecting": return "Подключение…"
        case "degraded": return "Туннель работает, носители не отвечают"
        case "failed": return "Ошибка: VPN остановлен"
        case "parked": return "Остановлен: требуется проверка Яндекса"
        case "stopped": return "Остановлен"
        default: return state ?? "—"
        }
    }

    static func stateColor(_ state: String?) -> Color {
        switch state {
        case "connected": return Theme.connected
        case "connecting": return Theme.transitioning
        case "degraded": return .orange
        case "failed": return .red
        case "parked": return .orange
        default: return Theme.disconnected
        }
    }

    static func carrierStateColor(_ state: String?) -> Color {
        switch state {
        case "up": return Theme.connected
        case "connecting": return Theme.transitioning
        case "failed": return .red
        case "captcha-required": return .purple
        case "parked": return .orange
        case "reserve": return Theme.disconnected
        default: return Theme.disconnected
        }
    }

    static func carrierStateText(_ state: String?) -> String {
        switch state {
        case "up": return "работает"
        case "connecting": return "подключение…"
        case "failed": return "ошибка"
        case "captcha-required": return "требует капчу"
        case "parked": return "припаркован"
        case "reserve": return "резерв"
        default: return state ?? "—"
        }
    }

    static func docStatusText(_ doc: String?) -> String? {
        switch doc {
        case nil: return nil
        case "ok": return "документ: ok"
        case "captcha": return "документ: captcha"
        case "unavailable": return "документ: недоступен"
        case "login": return "документ: требует входа"
        default: return "документ: \(doc!)"
        }
    }

    static func bytesText(_ value: Int) -> String {
        let formatter = ByteCountFormatter()
        formatter.countStyle = .memory
        return formatter.string(fromByteCount: Int64(value))
    }

    private static let iso = ISO8601DateFormatter()
    private static let isoFractional: ISO8601DateFormatter = {
        let formatter = ISO8601DateFormatter()
        formatter.formatOptions = [.withInternetDateTime, .withFractionalSeconds]
        return formatter
    }()
    private static let timeFormatter: DateFormatter = {
        let formatter = DateFormatter()
        formatter.dateFormat = "HH:mm:ss"
        formatter.locale = Locale(identifier: "en_US_POSIX")
        formatter.timeZone = TimeZone.current
        return formatter
    }()

    static func shortTime(_ raw: String?) -> String? {
        guard let raw, !raw.isEmpty else { return nil }
        let date = iso.date(from: raw) ?? isoFractional.date(from: raw)
        guard let date else { return nil }
        return timeFormatter.string(from: date)
    }
}

private struct CarrierRow: View {
    @ObservedObject var model: OpenFluxDetailModel
    @EnvironmentObject private var theme: ThemeSettings
    let carrier: OpenFluxCarrier
    let canActivate: Bool
    let activate: @MainActor (OpenFluxCarrier) -> Void
    let retry: @MainActor (OpenFluxCarrier) -> Void

    private var retryKey: String {
        OpenFluxDetailModel.carrierKey(carrier) ?? carrier.id
    }

    /// «выбран вручную»: session.manualCarrier ядра совпал с носителем
    private var manuallyChosen: Bool {
        guard let manual = model.status?.session?.manualCarrier, !manual.isEmpty else {
            return false
        }
        return manual == carrier.name || manual == carrier.type
    }

    var body: some View {
        VStack(alignment: .leading, spacing: 3) {
            HStack(spacing: 10) {
                Circle()
                    .fill(OpenFluxDetailView.carrierStateColor(carrier.state))
                    .frame(width: 8, height: 8)
                Text(carrier.name ?? carrier.type ?? "—")
                    .font(.subheadline.weight(.medium))
                Text("p\(carrier.priority ?? 0)")
                    .font(.caption)
                    .foregroundStyle(.secondary)
                Spacer()
                Text(OpenFluxDetailView.carrierStateText(carrier.state))
                    .font(.caption)
                    .foregroundStyle(OpenFluxDetailView.carrierStateColor(carrier.state))
                if manuallyChosen {
                    Text("выбран вручную")
                        .font(.caption2)
                        .foregroundStyle(theme.accentColor)
                }
                Text(OpenFluxDetailView.shortTime(carrier.updated) ?? "")
                    .font(.caption2)
                    .foregroundStyle(.tertiary)
                if canActivate {
                    switchButton
                }
                retryButton
            }
            if let error = carrier.error, !error.isEmpty {
                Text("\(error)\(carrier.errorType.map { " (\($0))" } ?? "")")
                    .font(.caption)
                    .foregroundStyle(.red.opacity(0.8))
                    .lineLimit(2)
            }
            if let retryError = model.retryErrors[retryKey] {
                Text(retryError)
                    .font(.caption)
                    .foregroundStyle(.red)
            }
            if let activateError = model.activateErrors[retryKey] {
                Text(activateError)
                    .font(.caption)
                    .foregroundStyle(.red)
            }
            if carrier.state == "parked",
               let next = OpenFluxDetailView.shortTime(carrier.nextRetryAt)
            {
                Text("повтор после \(next)")
                    .font(.caption)
                    .foregroundStyle(.secondary)
            }
            if let doc = OpenFluxDetailView.docStatusText(carrier.docStatus) {
                Text(doc)
                    .font(.caption)
                    .foregroundStyle(.secondary)
            }
            if let hasCookies = carrier.hasCookies {
                Text(hasCookies
                     ? "cookies: переданы\(OpenFluxDetailView.shortTime(carrier.cookiesAt).map { " · \($0)" } ?? "")"
                     : "cookies: нет")
                    .font(.caption)
                    .foregroundStyle(.secondary)
            }
        }
        .padding(.vertical, 2)
    }

    /// Видимое ручное переключение (первое действие строки): ⇄ акцентом.
    /// Хит-зона 32×32 с contentShape: без неё тап по ⇄ попадает в соседний ⟳
    private var switchButton: some View {
        Button {
            activate(carrier)
        } label: {
            if model.activatingCarriers.contains(retryKey) {
                ProgressView()
                    .controlSize(.mini)
                    .frame(width: 32, height: 32)
            } else {
                Image(systemName: "arrow.left.arrow.right")
                    .font(.caption)
                    .foregroundStyle(theme.accentColor)
                    .frame(width: 32, height: 32)
                    .contentShape(Rectangle())
            }
        }
        .buttonStyle(.borderless)
        .disabled(model.activatingCarriers.contains(retryKey) || model.retryingCarriers.contains(retryKey))
        .accessibilityLabel("Переключиться на этот носитель")
    }

    private var retryButton: some View {
        Button {
            retry(carrier)
        } label: {
            if model.retryingCarriers.contains(retryKey) {
                ProgressView()
                    .controlSize(.mini)
                    .frame(width: 32, height: 32)
            } else {
                Image(systemName: "arrow.clockwise")
                    .font(.caption)
                    .foregroundStyle(.secondary)
                    .frame(width: 32, height: 32)
                    .contentShape(Rectangle())
            }
        }
        .buttonStyle(.borderless)
        .disabled(model.retryingCarriers.contains(retryKey) || model.activatingCarriers.contains(retryKey))
        .accessibilityLabel("Разбудить (не переключая)")
    }
}
