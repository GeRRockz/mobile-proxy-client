import NetworkExtension
import os.log
import TunnelCore

/// Передача non-Sendable значений в `Task`: доступ только внутри задачи, гонок нет.
private struct UnsafeSendable<T>: @unchecked Sendable {
    let value: T
}

final class PacketTunnelProvider: NEPacketTunnelProvider {
    private let log = OSLog(subsystem: "ru.gerrockz.kagi", category: "tunnel")

    override func startTunnel(
        options: [String: NSObject]?,
        completionHandler: @escaping (Error?) -> Void
    ) {
        os_log("startTunnel called", log: log, type: .info)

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

        let settings = NEPacketTunnelNetworkSettings(tunnelRemoteAddress: "10.0.0.1")
        let ipv4 = NEIPv4Settings(addresses: ["10.0.0.2"], subnetMasks: ["255.255.255.0"])
        ipv4.includedRoutes = [NEIPv4Route.default()]
        settings.ipv4Settings = ipv4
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
            os_log("utun fd = %d", log: self.log, type: .info, fd)

            setTunFd(fd)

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

                let errStr: String? = config.withCString { cstr in
                    guard let err = startXray(UnsafeMutablePointer(mutating: cstr)) else { return nil }
                    defer { freeString(err) }
                    return String(cString: err)
                }

                if let errStr {
                    logger.error("startXray failed: \(errStr, privacy: .public)")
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
                logger.info("xray started, version \(version, privacy: .public)")
                let memStats: String = {
                    guard let s = coreMemStats() else { return "unknown" }
                    defer { freeString(s) }
                    return String(cString: s)
                }()
                logger.info("core mem stats: \(memStats, privacy: .public)")
                handler(nil)
            }
        }
    }

    override func stopTunnel(
        with reason: NEProviderStopReason,
        completionHandler: @escaping () -> Void
    ) {
        os_log("stopTunnel reason=%d", log: log, type: .info, reason.rawValue)
        stopXray()
        completionHandler()
    }

    private func coreVersion() -> String {
        guard let v = xrayVersion() else { return "unknown" }
        defer { freeString(v) }
        return String(cString: v)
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
}
