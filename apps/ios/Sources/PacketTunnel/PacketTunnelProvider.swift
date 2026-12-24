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
    // Доступ к состоянию ниже — из системных колбэков NE либо из serial restartQueue
    nonisolated(unsafe) private var savedConfig: String?
    private let pathMonitor = NWPathMonitor()
    private let pathMonitorQueue = DispatchQueue(label: "ru.gerrockz.kagi.path")
    private let restartQueue = DispatchQueue(label: "ru.gerrockz.kagi.restart")
    nonisolated(unsafe) private var pendingRestartWork: DispatchWorkItem?
    /// Отсортированные имена интерфейсов последнего пути; nil — первое событие ещё не пришло
    nonisolated(unsafe) private var lastPathInterfaces: [String]?
    nonisolated(unsafe) private var lastPathSatisfied = false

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
        
        savedConfig = config

        // Блокировка IPv6 (тумблер в приложении, ключ blockIPv6 = !ipv6Enabled):
        // ставится ДО start-функций ядра (setIPv6Block идемпотентен). При
        // включённой блокировке ядро инжектирует правило ::/0 -> blackhole:
        // v6-пакеты попадают в туннель (не утекают мимо VPN), фейлятся
        // мгновенно, ОС уходит на IPv4. При restartXray в том же процессе
        // флаг в ядре уже стоит; новый процесс выставляет его здесь заново
        // из providerConfiguration.
        let blockIPv6 = (protocolConfiguration as? NETunnelProviderProtocol)?
            .providerConfiguration?["blockIPv6"] as? Bool ?? false
        setIPv6Block(blockIPv6 ? 1 : 0)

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

            setTunFd(fd)

            // Start monitoring network path changes (синхронно, до запуска ядра в Task)
            self.pathMonitor.pathUpdateHandler = { [weak self] _ in
                self?.handleNetworkPathChange()
            }
            self.pathMonitor.start(queue: self.pathMonitorQueue)

            // completionHandler не Sendable — упаковываем для передачи в Task
            let work = UnsafeSendable(value: completionHandler)
            Task {
                let handler = work.value
                let logger = Logger(subsystem: "ru.gerrockz.kagi", category: "tunnel")
                // Resolve base and ensure geo data
                if let base = GeoDataStore.resolveBase() {
                    let needed = GeoDataStore.configNeedsGeoData(config)
                    do {
                        let dir = try await GeoDataStore.ensure(base, needed: needed)
                        if needed {
                            dir.path.withCString { cstr in
                                setXrayAssetPath(UnsafeMutablePointer(mutating: cstr))
                            }
                        }
                    } catch {
                        logger.error("geo data error: \(String(describing: error), privacy: .public)")
                        handler(NSError(domain:"ru.gerrockz.kagi", code:2, userInfo:[NSLocalizedDescriptionKey:"Не удалось загрузить геобазы: \(error.localizedDescription)"]))
                        return
                    }
                } else if GeoDataStore.configNeedsGeoData(config) {
                    logger.error("no base available for geo data")
                    handler(NSError(domain:"ru.gerrockz.kagi", code:2, userInfo:[NSLocalizedDescriptionKey:"Не удалось загрузить геобазы: нет доступного контейнера"]))
                    return
                }

                // Конфиг: payload авто-туннеля (проверяем ПЕРВОЙ — payload
                // содержит и ключи "naive"/"mieru"/"awg"/"openflux" секций
                // adapters), обёртка профиля или обычный Xray-конфиг
                let isAutoTunnel = config.contains("\"autoTunnel\"")
                let isNaive = config.contains("\"naive\"")
                let isMieru = config.contains("\"mieru\"")
                let isAwg = config.contains("\"awg\"")
                let isOpenFlux = config.contains("\"openflux\"")

                let errStr: String? = config.withCString { cstr in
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

                if let errStr {
                    logger.error("startXray failed: \(String(errStr.prefix(200)), privacy: .public)")
                    handler(NSError(
                        domain: "ru.gerrockz.kagi", code: 3,
                        userInfo: [NSLocalizedDescriptionKey: errStr]
                    ))
                    return
                }

                let version: String = {
                    guard let v = xrayVersion() else { return "unknown" }
                    defer { freeString(v) }
                    return String(cString: v)
                }()
                logger.notice("xray started, version \(version, privacy: .public)")
                let memStats: String = {
                    guard let s = coreMemStats() else { return "unknown" }
                    defer { freeString(s) }
                    return String(cString: s)
                }()
                logger.notice("core mem stats: \(memStats, privacy: .public)")
                handler(nil)
            }
        }
    }

    override func stopTunnel(
        with reason: NEProviderStopReason,
        completionHandler: @escaping () -> Void
    ) {
        os_log("stopTunnel reason=%d", log: log, type: .default, reason.rawValue)
        fputs("=== tunnel stop reason=\(reason.rawValue) ===\n", stderr)
        stopXray()
        pathMonitor.cancel()
        savedConfig = nil
        pendingRestartWork?.cancel()
        pendingRestartWork = nil
        completionHandler()
    }

    private func handleNetworkPathChange() {
        // Вызывается с очереди pathMonitor: дебаунс через work item на serial restartQueue
        pendingRestartWork?.cancel()
        let item = DispatchWorkItem { [weak self] in
            guard let self else { return }
            guard let config = self.savedConfig else { return }
            // Проверяем, нужно ли перезапускать
            if self.shouldRestartXray(config: config) {
                self.restartXray(config: config)
            }
        }
        pendingRestartWork = item
        restartQueue.asyncAfter(deadline: .now() + 1, execute: item)
    }

    private func shouldRestartXray(config: String) -> Bool {
        let path = pathMonitor.currentPath
        let satisfied = path.status == .satisfied
        // Отсортированные имена интерфейсов — ключ сравнения путей
        let interfaceNames = path.availableInterfaces.map(\.name).sorted()
        // Первое событие (при start монитора) — только запоминаем путь
        let isFirstEvent = lastPathInterfaces == nil
        // Перезапуск при смене набора интерфейсов или при переходе на satisfied-сеть
        let shouldRestart = satisfied
            && !isFirstEvent
            && (interfaceNames != lastPathInterfaces || !lastPathSatisfied)
        lastPathInterfaces = interfaceNames
        lastPathSatisfied = satisfied
        return shouldRestart
    }
    
    private func restartXray(config: String) {
        os_log("restarting xray due to network change", log: log, type: .default)
        fputs("--- restart begin ---\n", stderr)

        // Гасим всё одним stopXray(): он в ядре вызывает naiveStop()/mieruStop()/
        // awgStop()/openfluxStop() перед остановкой Xray, т.е. корректно
        // останавливает и адаптеры обёрток, и сам инстанс. Отдельные профильные
        // stop-вызовы не нужны (и без stopXray Xray оставался бы жив — старт
        // обёртки падал бы с "xray is already running"). Запуск ниже по-прежнему
        // ветвится по типу конфига.
        stopXray()

        // Перезапуск с тем же конфигом; C-API потокобезопасен, Swift-состояние не мутируется
        // Конфиг: payload авто-туннеля (проверяем ПЕРВОЙ — payload содержит и
        // ключи "naive"/"mieru"/"awg"/"openflux" секций adapters), обёртка
        // профиля или обычный Xray-конфиг
        let isAutoTunnel = config.contains("\"autoTunnel\"")
        let isNaive = config.contains("\"naive\"")
        let isMieru = config.contains("\"mieru\"")
        let isAwg = config.contains("\"awg\"")
        let isOpenFlux = config.contains("\"openflux\"")
        let errStr: String? = config.withCString { cstr in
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
        if let errStr {
            let brief = String(errStr.prefix(200))
            os_log("startXray failed: %{public}@", log: log, type: .error, brief)
            fputs("--- restart failed: \(brief) ---\n", stderr)
            return
        }
        fputs("--- restart ok ---\n", stderr)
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
