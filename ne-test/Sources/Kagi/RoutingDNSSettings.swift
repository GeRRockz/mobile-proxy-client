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
    /// | "ruDirect" (RU напрямую, остальное через VPN) | "ruProxy" (RU через VPN, остальное напрямую)
    var mode: String = "panel"
    var remoteDNSPreset: String = RoutingDNSPreset.cloudflare.rawValue
    /// Автообновление геобаз (geoip.dat / geosite.dat)
    var geoAutoUpdate: Bool = true
    /// Интервал автообновления геобаз в днях
    var geoUpdateIntervalDays: Int = 7

    static let storageKey = "routingDNS.v1"

    init() {}

    /// Кастомный декод: старые JSON без полей геобаз должны читаться с дефолтами.
    init(from decoder: Decoder) throws {
        let c = try decoder.container(keyedBy: CodingKeys.self)
        schemaVersion = try c.decodeIfPresent(Int.self, forKey: .schemaVersion) ?? 1
        mode = try c.decodeIfPresent(String.self, forKey: .mode) ?? "panel"
        remoteDNSPreset = try c.decodeIfPresent(String.self, forKey: .remoteDNSPreset)
            ?? RoutingDNSPreset.cloudflare.rawValue
        geoAutoUpdate = try c.decodeIfPresent(Bool.self, forKey: .geoAutoUpdate) ?? true
        geoUpdateIntervalDays = try c.decodeIfPresent(Int.self, forKey: .geoUpdateIntervalDays) ?? 7
    }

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
