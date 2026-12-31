import NetworkExtension
import Network
import os.log
import TunnelCore
import GeoDataShared

/// Передача non-Sendable значений в `Task`: доступ только внутри задачи, гонок нет.
private struct UnsafeSendable<T>: @unchecked Sendable {
    let value: T
}

final class PacketTunnelProvider: NEPacketTunnelProvider {
    private let log = OSLog(subsystem: "ru.gerrockz.kagi", category: "tunnel")
    // Состояние туннеля и вызовы запуска/остановки ядра защищены restartQueue.
    private let restartQueue = DispatchQueue(label: "ru.gerrockz.kagi.restart")
    private var startID: UUID?
    private var pathMonitor: NWPathMonitor?
    private var pendingRestartWork: DispatchWorkItem?
    private var lastPath: NWPath?
    private var sessionEvents: [TunnelSessionEvent] = []
    private var recoveryStartedAt: DispatchTime?

    override func startTunnel(
        options: [String: NSObject]?,
        completionHandler: @escaping (Error?) -> Void
    ) {
        os_log("startTunnel called", log: log, type: .default)

        // Редирект stderr в журнал — до любой работы ядра: Go-паники (со
        // стеком) должны попадать в файл, а не теряться вместе с процессом.
        // Ошибки редиректа не роняют startTunnel — просто без журнала.
        redirectStderrToLog()
        let tzName = TimeZone.current.identifier
        tzName.withCString { cstr in
            setLocalTimezone(UnsafeMutablePointer(mutating: cstr))
        }
        let iso = ISO8601DateFormatter().string(from: Date())
        fputs("=== tunnel start \(iso) (tz: \(tzName)) ===\n", stderr)

        // Диагностический HTTP-сервер журнала: приложение забирает журнал с
        // 127.0.0.1, пока VPN активен (App Group при GBox-подписи недоступна,
        // sendProviderMessage тоже не работает). Порт 19777 — константа,
        // общая с приложением. Сервер читает ЛОКАЛЬНЫЙ файл, поэтому работает
        // и с fallback-путём контейнера расширения. Идемпотентен.
        startDiagServerCompat()

        guard let config = (protocolConfiguration as? NETunnelProviderProtocol)?
            .providerConfiguration?["config"] as? String,
            !config.isEmpty
        else {
            os_log("no config in providerConfiguration", log: log, type: .error)
            completionHandler(NSError(
                domain: "ru.gerrockz.kagi", code: 1,
                userInfo: [NSLocalizedDescriptionKey: "Конфиг не задан"]
            ))
            return
        }
        
        let startID = UUID()
        restartQueue.sync { self.startID = startID }

        // Блокировка IPv6 (тумблер в приложении, ключ blockIPv6 = !ipv6Enabled):
        // ставится ДО start-функций ядра (setIPv6Block идемпотентен). При
        // включённой блокировке ядро инжектирует правило ::/0 -> blackhole:
        // v6-пакеты попадают в туннель (не утекают мимо VPN), фейлятся
        // мгновенно, ОС уходит на IPv4. При restartXray в том же процессе
        // флаг в ядре уже стоит; новый процесс выставляет его здесь заново
        // из providerConfiguration.
        let blockIPv6 = (protocolConfiguration as? NETunnelProviderProtocol)?
            .providerConfiguration?["blockIPv6"] as? Bool ?? false
        let geoAutoUpdate = (protocolConfiguration as? NETunnelProviderProtocol)?
            .providerConfiguration?["geoAutoUpdate"] as? Bool ?? true
        let geoUpdateInterval = (protocolConfiguration as? NETunnelProviderProtocol)?
            .providerConfiguration?["geoUpdateIntervalDays"] as? Int ?? 7
        let wrapperNeedsGeoData = (protocolConfiguration as? NETunnelProviderProtocol)?
            .providerConfiguration?["wrapperNeedsGeoData"] as? Bool ?? false
        let needsGeoData = wrapperNeedsGeoData || GeoDataStore.configNeedsGeoData(config)

        let settings = NEPacketTunnelNetworkSettings(tunnelRemoteAddress: "10.0.0.1")
        let ipv4 = NEIPv4Settings(addresses: ["10.0.0.2"], subnetMasks: ["255.255.255.0"])
        ipv4.includedRoutes = [NEIPv4Route.default()]
        settings.ipv4Settings = ipv4
        // IPv6 в туннель: без v6-адреса и ::/0 весь IPv6-трафик телефона идёт
        // МИМО VPN — утечка реального IP, v6-destinations не обходят блокировки.
        // ULA fd00::2/64 (публичный v6 не нужен); ядро (TUN-inbound, gVisor)
        // зарегистрирован и для v4-, и для v6-протокола, ICMPv6 обрабатывает.
        // Если у выходного сервера нет v6 — соединение быстро фейлится,
        // happy eyeballs уходит на v4. DNS не трогаем: AAAA идут через 1.1.1.1.
        let ipv6 = NEIPv6Settings(addresses: ["fd00::2"], networkPrefixLengths: [64])
        ipv6.includedRoutes = [NEIPv6Route.default()]
        settings.ipv6Settings = ipv6
        settings.dnsSettings = NEDNSSettings(servers: ["1.1.1.1"])
        settings.mtu = 1500

        setTunnelNetworkSettings(settings) { error in
            if let error {
                os_log("setTunnelNetworkSettings failed: %{public}@", log: self.log, type: .error, error.localizedDescription)
                completionHandler(error)
                return
            }

            guard let fd = self.findUtunFd() else {
                os_log("utun fd not found", log: self.log, type: .error)
                completionHandler(NSError(
                    domain: "ru.gerrockz.kagi", code: 2,
                    userInfo: [NSLocalizedDescriptionKey: "utun fd не найден"]
                ))
                return
            }
            os_log("utun fd = %d", log: self.log, type: .default, fd)

            let work = UnsafeSendable(value: completionHandler)
            let providerBox = UnsafeSendable(value: self)
            Task {
                let logger = Logger(subsystem: "ru.gerrockz.kagi", category: "tunnel")
                var assetPath: String?
                if let base = GeoDataStore.resolveBase() {
                    do {
                        let dir = try await GeoDataStore.ensure(
                            base, needed: needsGeoData, maxAgeDays: min(90, max(1, geoUpdateInterval)), autoUpdate: geoAutoUpdate
                        )
                        if needsGeoData {
                            assetPath = dir.path
                        }
                    } catch {
                        logger.error("geo data error: \(String(describing: error), privacy: .public)")
                        work.value(NSError(domain:"ru.gerrockz.kagi", code:2, userInfo:[NSLocalizedDescriptionKey:"Не удалось загрузить геобазы: \(error.localizedDescription)"]))
                        return
                    }
                } else if needsGeoData {
                    logger.error("no base available for geo data")
                    work.value(NSError(domain:"ru.gerrockz.kagi", code:2, userInfo:[NSLocalizedDescriptionKey:"Не удалось загрузить геобазы: нет доступного контейнера"]))
                    return
                }

                let provider = providerBox.value
                let startError: Error? = provider.restartQueue.sync {
                    guard provider.startID == startID else { return CancellationError() }
                    setTunFd(fd)
                    setIPv6Block(blockIPv6 ? 1 : 0)
                    if let assetPath {
                        assetPath.withCString { cstr in
                            setXrayAssetPath(UnsafeMutablePointer(mutating: cstr))
                        }
                    }
                    if let errStr = provider.startCore(config: config) {
                        logger.error("startXray failed: \(String(errStr.prefix(200)), privacy: .public)")
                        return NSError(
                            domain: "ru.gerrockz.kagi", code: 3,
                            userInfo: [NSLocalizedDescriptionKey: errStr]
                        )
                    }
                    provider.logCoreStarted()
                    provider.sessionEvents = []
                    provider.recoveryStartedAt = nil
                    provider.recordEvent(TunnelSessionEvent(.started))
                    let monitor = NWPathMonitor()
                    monitor.pathUpdateHandler = { [weak provider] path in
                        guard let provider, provider.startID == startID else { return }
                        provider.handleNetworkPathChange(path, config: config)
                    }
                    provider.pathMonitor = monitor
                    monitor.start(queue: provider.restartQueue)
                    return nil
                }
                work.value(startError)
            }
        }
    }

    override func stopTunnel(
        with reason: NEProviderStopReason,
        completionHandler: @escaping () -> Void
    ) {
        os_log("stopTunnel reason=%d", log: log, type: .default, reason.rawValue)
        fputs("=== tunnel stop reason=\(reason.rawValue) ===\n", stderr)
        restartQueue.sync {
            startID = nil
            pathMonitor?.cancel()
            pathMonitor = nil
            lastPath = nil
            pendingRestartWork?.cancel()
            pendingRestartWork = nil
            stopXray()
            reasserting = false
            recoveryStartedAt = nil
            if let last = sessionEvents.last, last.kind != .stopped {
                recordEvent(TunnelSessionEvent(.stopped))
            }
        }
        completionHandler()
    }

    private func handleNetworkPathChange(_ path: NWPath, config: String) {
        dispatchPrecondition(condition: .onQueue(restartQueue))
        let previousPath = lastPath
        lastPath = path
        guard let previousPath else {
            if path.status == .satisfied, usesOpenFlux(config) {
                scheduleRecoveryWork(after: 1) {
                    $0.checkOpenFlux(config: config, retryDelay: 1, deadline: .now() + 60)
                }
            }
            return
        }
        let from = Self.linkType(previousPath)
        let to = Self.linkType(path)
        // shortcut: сети одного типа считаем одним подключением, пока нет надёжного признака смены интерфейса.
        guard from != to else { return }
        recordEvent(TunnelSessionEvent(to == .offline ? .networkLost : .networkChanged, from: from, to: to))
        if recoveryStartedAt == nil { recoveryStartedAt = .now() }

        // Запоминаем и короткие провалы сети, откладываем только сам перезапуск.
        pendingRestartWork?.cancel()
        pendingRestartWork = nil
        if path.status == .satisfied {
            scheduleRestart(config: config, delay: 1)
        } else {
            reasserting = true
        }
    }

    private func scheduleRestart(config: String, delay: TimeInterval) {
        scheduleRecoveryWork(after: delay) { provider in
            provider.reasserting = true
            let retryDelay = min(delay * 2, 30)
            if !provider.restartXray(config: config) {
                provider.scheduleRestart(config: config, delay: retryDelay)
            } else if provider.usesOpenFlux(config) {
                provider.checkOpenFlux(config: config, retryDelay: retryDelay, deadline: .now() + 60)
            } else {
                provider.finishRecovery()
            }
        }
    }

    private func checkOpenFlux(config: String, retryDelay: TimeInterval, deadline: DispatchTime) {
        switch openfluxRecoveryState() {
        case 1:
            finishRecovery()
            scheduleRecoveryWork(after: 5) {
                $0.checkOpenFlux(config: config, retryDelay: 1, deadline: .now() + 60)
            }
        case 0 where DispatchTime.now() < deadline:
            reasserting = true
            scheduleRecoveryWork(after: 1) {
                $0.checkOpenFlux(config: config, retryDelay: retryDelay, deadline: deadline)
            }
        default:
            reasserting = true
            scheduleRestart(config: config, delay: retryDelay)
        }
    }

    private func finishRecovery() {
        reasserting = false
        guard let started = recoveryStartedAt else { return }
        recoveryStartedAt = nil
        let seconds = (DispatchTime.now().uptimeNanoseconds - started.uptimeNanoseconds) / 1_000_000_000
        recordEvent(TunnelSessionEvent(.recovered, seconds: Int(seconds)))
    }

    private static func linkType(_ path: NWPath) -> TunnelSessionEvent.Link {
        guard path.status == .satisfied else { return .offline }
        if path.usesInterfaceType(.wifi) { return .wifi }
        if path.usesInterfaceType(.cellular) { return .cellular }
        if path.usesInterfaceType(.wiredEthernet) { return .ethernet }
        return .other
    }

    private func recordEvent(_ event: TunnelSessionEvent) {
        dispatchPrecondition(condition: .onQueue(restartQueue))
        sessionEvents.append(event)
        if sessionEvents.count > TunnelSessionEvent.limit { sessionEvents.removeFirst() }
        guard let directory = Self.tunnelStderrURL()?.deletingLastPathComponent(),
              let data = try? JSONEncoder().encode(sessionEvents)
        else { return }
        var url = directory.appendingPathComponent(TunnelSessionEvent.fileName)
        try? data.write(to: url, options: [.atomic, .completeFileProtectionUntilFirstUserAuthentication])
        var attributes = URLResourceValues()
        attributes.isExcludedFromBackup = true
        try? url.setResourceValues(attributes)
    }

    private func scheduleRecoveryWork(after delay: TimeInterval, _ action: @escaping (PacketTunnelProvider) -> Void) {
        assert(pendingRestartWork == nil)
        let item = DispatchWorkItem { [weak self] in
            guard let self else { return }
            self.pendingRestartWork = nil
            guard self.lastPath?.status == .satisfied else { return }
            action(self)
        }
        pendingRestartWork = item
        restartQueue.asyncAfter(deadline: .now() + delay, execute: item)
    }

    private func usesOpenFlux(_ config: String) -> Bool {
        guard let root = (try? JSONSerialization.jsonObject(with: Data(config.utf8))) as? [String: Any]
        else { return false }
        if root["autoTunnel"] as? Bool == true {
            let adapters = root["adapters"] as? [[String: Any]]
            return adapters?.contains { $0["type"] as? String == "openflux" } == true
        }
        return root["openflux"] is [String: Any]
    }

    private func restartXray(config: String) -> Bool {
        os_log("restarting xray due to network change", log: log, type: .default)
        fputs("--- restart begin ---\n", stderr)

        // stopXray также останавливает адаптеры перед повторным запуском.
        stopXray()
        if let errStr = startCore(config: config) {
            let brief = String(errStr.prefix(200))
            os_log("startXray failed: %{public}@", log: log, type: .error, brief)
            fputs("--- restart failed: \(brief) ---\n", stderr)
            return false
        }
        fputs("--- restart accepted ---\n", stderr)
        logCoreStarted()
        return true
    }

    private func startCore(config: String) -> String? {
        // Auto-профиль проверяем первым: он может содержать обёртки в adapters.
        let root = (try? JSONSerialization.jsonObject(with: Data(config.utf8))) as? [String: Any]
        let isAutoTunnel = root?["autoTunnel"] as? Bool == true
        let isNaive = root?["naive"] is [String: Any]
        let isMieru = root?["mieru"] is [String: Any]
        let isAwg = root?["awg"] is [String: Any]
        let isOpenFlux = root?["openflux"] is [String: Any]
        return config.withCString { cstr in
            let err: UnsafeMutablePointer<CChar>?
            if isAutoTunnel {
                var errOut: UnsafeMutablePointer<CChar>? = nil
                let res = startAutoTunnel(UnsafeMutablePointer(mutating: cstr), &errOut)
                if let res { freeString(res) }
                err = errOut
            } else if isNaive || isMieru || isAwg || isOpenFlux {
                var errOut: UnsafeMutablePointer<CChar>? = nil
                let res: UnsafeMutablePointer<CChar>?
                if isMieru {
                    res = startMieruTunnel(UnsafeMutablePointer(mutating: cstr), &errOut)
                } else if isAwg {
                    res = startAwgTunnel(UnsafeMutablePointer(mutating: cstr), &errOut)
                } else if isOpenFlux {
                    res = startOpenFluxTunnel(UnsafeMutablePointer(mutating: cstr), &errOut)
                } else {
                    res = startNaiveTunnel(UnsafeMutablePointer(mutating: cstr), &errOut)
                }
                if let res { freeString(res) }
                err = errOut
            } else {
                err = startXray(UnsafeMutablePointer(mutating: cstr))
            }
            guard let err else { return nil }
            defer { freeString(err) }
            return String(cString: err)
        }
    }

    private func logCoreStarted() {
        let version: String = {
            guard let v = xrayVersion() else { return "unknown" }
            defer { freeString(v) }
            return String(cString: v)
        }()
        os_log("xray started, version %{public}@", log: log, type: .default, version)
        let memStats: String = {
            guard let s = coreMemStats() else { return "unknown" }
            defer { freeString(s) }
            return String(cString: s)
        }()
        os_log("core mem stats: %{public}@", log: log, type: .default, memStats)
    }

    /// Ищет fd utun-интерфейса, созданного системой для этого туннеля.
    /// Способ из документации Xray-core proxy/tun (iOS SUPPORT).
    private func findUtunFd() -> Int32? {
        var buf = [CChar](repeating: 0, count: Int(IFNAMSIZ))
        let utunPrefix = "utun".utf8CString.dropLast()
        return (0...1024).first { fd -> Bool in
            var len = socklen_t(buf.count)
            let ok = getsockopt(fd, 2, 2, &buf, &len) == 0
            return ok && buf.starts(with: Array(utunPrefix))
        }
    }

    /// Порт диагностического HTTP-сервера журнала — общий с приложением
    /// (TunnelLogStore.diagPort). 19777 выбран как редко занятый.
    private static let diagServerPort: CInt = 19777

    /// Поднимает диагностический HTTP-сервер ядра (startDiagServer): токен —
    /// из providerConfiguration["diagToken"] (кладёт приложение), при
    /// отсутствии генерируем сами и пишем в журнал маркером (приложение его
    /// не узнает, но след в журнале есть). Ошибку старта — в stderr, не
    /// роняя startTunnel.
    private func startDiagServerCompat() {
        var token = (protocolConfiguration as? NETunnelProviderProtocol)?
            .providerConfiguration?["diagToken"] as? String
        if token == nil {
            token = UUID().uuidString
            // значение токена не логируем — только факт генерации
            fputs("diag token generated (app не передал)\n", stderr)
        }
        guard let token, let logPath = Self.tunnelStderrURL()?.path else { return }
        token.withCString { tokenCStr in
            logPath.withCString { pathCStr in
                var errOut: UnsafeMutablePointer<CChar>? = nil
                let res = startDiagServer(
                    Self.diagServerPort,
                    UnsafeMutablePointer(mutating: tokenCStr),
                    UnsafeMutablePointer(mutating: pathCStr),
                    &errOut
                )
                if let res { freeString(res) } // выбранный порт — фиксированный
                if let errOut {
                    fputs("diag server error: \(String(cString: errOut))\n", stderr)
                    freeString(errOut)
                }
            }
        }
    }

    /// Перенаправляет stderr процесса расширения в файл журнала: контейнер
    /// App Group (тогда приложение может его прочитать), при недоступности —
    /// Application Support контейнера расширения (приложение файл не увидит).
    /// Ротация: текущий kagi-tunnel-stderr.log → kagi-tunnel-stderr.old.log
    /// (заменяя прежний .old) — после краха следующий старт не затирает улики.
    /// Ошибки freopen/ротации игнорируем: журнал — диагностика, не функция.
    /// Go-паники пишут в fd 2 системным write — freopen подменяет его, поэтому
    /// стек паники попадает в журнал.
    private func redirectStderrToLog() {
        guard let logURL = Self.tunnelStderrURL() else { return }
        let fm = FileManager.default
        let dir = logURL.deletingLastPathComponent()
        try? fm.createDirectory(at: dir, withIntermediateDirectories: true)
        let oldURL = dir.appendingPathComponent("kagi-tunnel-stderr.old.log")
        if fm.fileExists(atPath: oldURL.path) {
            try? fm.removeItem(at: oldURL)
        }
        if fm.fileExists(atPath: logURL.path) {
            try? fm.moveItem(at: logURL, to: oldURL)
        }
        _ = freopen(logURL.path, "a", stderr)
    }

    /// Путь файла журнала stderr: App Group (доступен приложению), fallback —
    /// Application Support контейнера расширения.
    private static func tunnelStderrURL() -> URL? {
        if let container = FileManager.default.containerURL(
            forSecurityApplicationGroupIdentifier: "group.ru.gerrockz.kagi")
        {
            return container.appendingPathComponent("kagi-tunnel-stderr.log")
        }
        if let appSupport = FileManager.default.urls(for: .applicationSupportDirectory, in: .userDomainMask).first {
            return appSupport
                .appendingPathComponent("Kagi", isDirectory: true)
                .appendingPathComponent("kagi-tunnel-stderr.log")
        }
        return nil
    }
}
