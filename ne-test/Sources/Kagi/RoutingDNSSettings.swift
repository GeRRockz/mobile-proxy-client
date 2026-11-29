import Foundation

/// Пресеты управляемого DNS (пока один; задел на будущее).
enum RoutingDNSPreset: String, CaseIterable, Codable {
    case cloudflare

    var displayName: String {
        switch self {
        case .cloudflare: return "Cloudflare (1.1.1.1)"
        }
    }
}

/// Настройки маршрутизации/DNS. Хранятся в UserDefaults под ключом "routingDNS.v1".
struct RoutingDNSSettings: Codable {
    var schemaVersion: Int = 1
    /// "panel" (как в конфиге панели) | "globalProxy" (всё через VPN)
    var mode: String = "panel"
    var remoteDNSPreset: String = RoutingDNSPreset.cloudflare.rawValue

    static let storageKey = "routingDNS.v1"

    static func load() -> RoutingDNSSettings {
        guard
            let data = UserDefaults.standard.data(forKey: storageKey),
            let decoded = try? JSONDecoder().decode(RoutingDNSSettings.self, from: data)
        else {
            return RoutingDNSSettings()
        }
        return decoded
    }

    func save() {
        guard let data = try? JSONEncoder().encode(self) else { return }
        UserDefaults.standard.set(data, forKey: Self.storageKey)
    }
}
