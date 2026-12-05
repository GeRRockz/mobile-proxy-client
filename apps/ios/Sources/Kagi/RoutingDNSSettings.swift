import Foundation

/// Пресеты управляемого DNS.
enum RoutingDNSPreset: String, CaseIterable, Codable {
    case cloudflare
    case google
    case adguard
    case custom

    var displayName: String {
        switch self {
        case .cloudflare: return "Cloudflare"
        case .google: return "Google"
        case .adguard: return "AdGuard"
        case .custom: return "Свой сервер"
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
    /// Раздельный DNS: RU-домены -> Яндекс 77.88.8.8, остальные -> выбранный пресет
    var splitDNS: Bool = false
    /// Адрес DNS-сервера для preset=custom (plain IP или DoH/DoT URL)
    var customDNSAddress: String = ""
    /// IPv6 через туннель (true). false — ядро заворачивает ::/0 в blackhole:
    /// v6-пакеты попадают в туннель (не утекают мимо VPN), фейлятся
    /// мгновенно, весь трафик идёт по IPv4
    var ipv6Enabled: Bool = true

    static let storageKey = "routingDNS.v1"

    /// Режимы, требующие загруженных геобаз (geosite.dat для сплит-DNS и RU-правил)
    var needsGeoData: Bool {
        return mode == "ruDirect" || mode == "ruProxy" || (mode == "globalProxy" && splitDNS)
    }

    init() {}

    enum CodingKeys: String, CodingKey {
        case schemaVersion
        case mode
        case remoteDNSPreset
        case geoAutoUpdate
        case geoUpdateIntervalDays
        case splitDNS
        case customDNSAddress
        case ipv6Enabled
    }

    init(from decoder: Decoder) throws {
        let c = try decoder.container(keyedBy: CodingKeys.self)
        schemaVersion = try c.decodeIfPresent(Int.self, forKey: .schemaVersion) ?? 1
        mode = try c.decodeIfPresent(String.self, forKey: .mode) ?? "panel"
        remoteDNSPreset = try c.decodeIfPresent(String.self, forKey: .remoteDNSPreset) ?? RoutingDNSPreset.cloudflare.rawValue
        geoAutoUpdate = try c.decodeIfPresent(Bool.self, forKey: .geoAutoUpdate) ?? true
        geoUpdateIntervalDays = try c.decodeIfPresent(Int.self, forKey: .geoUpdateIntervalDays) ?? 7
        splitDNS = try c.decodeIfPresent(Bool.self, forKey: .splitDNS) ?? false
        customDNSAddress = try c.decodeIfPresent(String.self, forKey: .customDNSAddress) ?? ""
        ipv6Enabled = try c.decodeIfPresent(Bool.self, forKey: .ipv6Enabled) ?? true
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
