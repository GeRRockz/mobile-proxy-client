import Foundation

/// Парсер «классических» share-ссылок (vless/trojan/ss/vmess/hysteria2) в
/// outbound-секцию конфига Xray. Чистый Foundation: компилируется без
/// SwiftUI/NetworkExtension (можно юзать в тестах на Linux).
///
/// Форматы:
/// - vless://uuid@host:port?params#name
/// - trojan://password@host:port?params#name
/// - ss://[base64url(method:password)|method:password]@host:port#name
/// - vmess://base64(json v2rayN)
/// - hysteria2://[auth@]host:port?params#name, hy2:// — то же самое
/// - naive+https://user:pass@host[:port], naive://user:pass@host[:port] —
///   профиль naive (parseNaiveLink, обёртка {"naive":{...}} вместо outbound)
/// - mierus://user:pass@host?profile=..&port=..&protocol=.. — простой профиль
///   mieru; mieru://base64 — полный конфиг (parseMieruLink, обёртка
///   {"mieru":{"url":...}} вместо outbound)
/// - vpn:// (Amnezia, base64url(qCompress(JSON))) — профиль AmneziaWG
///   (parseAwgLink, обёртка {"awg":{"url":...}} вместо outbound)
/// - openflux://v1/<payload> (base64url(raw-deflate(JSON))) — профиль
///   OpenFlux (parseOpenFluxLink, обёртка {"openflux":{"url":...}} вместо
///   outbound; payload не декодируется)
///
/// Имя сервера: из #fragment (URL-decoded), иначе host.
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

/// Сохранённый сервер подписки (Codable, хранится в UserDefaults).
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

enum ShareLinkParser {

    static func countryFlag(in name: String) -> String? {
        name.first { character in
            let scalars = character.unicodeScalars
            return scalars.count == 2 && scalars.allSatisfy { (0x1F1E6...0x1F1FF).contains($0.value) }
        }.map(String.init)
    }

    /// proxyOutbound + tag "proxy" (для outbounds-массива готового конфига).
    static func proxyOutboundWithTag(_ outbound: [String: Any]) -> [String: Any] {
        var copy = outbound
        copy["tag"] = "proxy"
        return copy
    }

    /// Результат: имя сервера + готовая outbound-секция (settings/streamSettings).
    /// Информационные заглушки панелей (sni=fake_ip_for_sub_link, битый host)
    /// и неподдерживаемые схемы отфильтровываются — nil.
    static func parse(_ link: String) -> (name: String, proxyOutbound: [String: Any])? {
        let trimmed = link.trimmingCharacters(in: .whitespacesAndNewlines)
        guard trimmed.contains("://") else { return nil }
        // Схема сравниваем в нижнем регистре, но саму ссылку передаём как есть
        // (uuid/пароли/ключи case-sensitive)
        let lower = trimmed.lowercased()
        if queryParams(link)["sni"]?.lowercased() == "fake_ip_for_sub_link" {
            return nil
        }
        if lower.hasPrefix("vless://") {
            return parseVless(trimmed)
        } else if lower.hasPrefix("trojan://") {
            return parseTrojan(trimmed)
        } else if lower.hasPrefix("ss://") {
            return parseSS(trimmed)
        } else if lower.hasPrefix("vmess://") {
            return parseVmess(trimmed)
        } else if lower.hasPrefix("hysteria2://") || lower.hasPrefix("hy2://") {
            return parseHysteria2(trimmed)
        }
        return nil
    }

    // MARK: - Вспомогательные

    /// Разбивает "scheme://rest" на (scheme, rest) по первой "://".
    private static func splitScheme(_ link: String) -> (scheme: String, rest: String)? {
        guard let idx = link.range(of: "://") else { return nil }
        let scheme = String(link[link.startIndex..<idx.lowerBound])
        let rest = String(link[idx.upperBound...])
        return (scheme, rest)
    }

    /// Фрагмент (#...) в конце ссылки, URL-decoded; "" если нет.
    private static func fragment(_ link: String) -> String {
        guard let hash = link.range(of: "#") else { return "" }
        let raw = String(link[hash.upperBound...])
        return raw.removingPercentEncoding ?? raw
    }

    /// Имя сервера: fragment, иначе host.
    private static func nameFromLink(_ link: String, host: String) -> String {
        let frag = fragment(link)
        return frag.isEmpty ? host : frag
    }

    /// base64/base64url -> Data. Паддинг добиваем, -_ заменяем на +/.
    static func base64Decode(_ raw: String) -> Data? {
        var s = raw.trimmingCharacters(in: .whitespacesAndNewlines)
        s = s.replacingOccurrences(of: "-", with: "+")
        s = s.replacingOccurrences(of: "_", with: "/")
        if s.count % 4 != 0 {
            s.append(String(repeating: "=", count: 4 - s.count % 4))
        }
        return Data(base64Encoded: s)
    }

    /// Запросы вида "?a=b&c=d" -> сырые пары (без декода, порядок сохранён;
    /// повторы ключей допустимы). Для параметров с повторениями (extra-headers).
    private static func rawQueryPairs(_ link: String) -> [(key: String, value: String)] {
        guard let q = link.range(of: "?") else { return [] }
        var query = String(link[q.upperBound...])
        if let hash = query.range(of: "#") {
            query = String(query[..<hash.lowerBound])
        }
        var pairs: [(String, String)] = []
        for pair in query.split(separator: "&") {
            if let eq = pair.range(of: "=") {
                pairs.append((String(pair[..<eq.lowerBound]), String(pair[eq.upperBound...])))
            } else if !pair.isEmpty {
                pairs.append((String(pair), ""))
            }
        }
        return pairs
    }

    /// Толерантный bool из query: true/1/yes/on (без учёта регистра)
    private static func naiveQueryBool(_ value: String) -> Bool {
        ["true", "1", "yes", "on"].contains(
            value.trimmingCharacters(in: .whitespaces).lowercased()
        )
    }

    /// Заголовки из extra-headers (псевдонимы extraheaders/extra_headers,
    /// параметр может повторяться, записи через запятую): каждая запись
    /// percent-декодируется и режется по первому ':'. Пропускаются записи
    /// без ':', с пустым именем, с ':'/CR/LF в имени или CR/LF в значении.
    /// Значения (API-ключи) дальше этих структур не уходят.
    private static func naiveExtraHeaders(_ pairs: [(key: String, value: String)]) -> [[String: String]] {
        var headers: [[String: String]] = []
        let keys = ["extra-headers", "extraheaders", "extra_headers"]
        for pair in pairs where keys.contains(pair.key.lowercased()) {
            for record in pair.value.split(separator: ",") {
                let raw = record.trimmingCharacters(in: .whitespaces)
                let decoded = raw.removingPercentEncoding ?? raw
                guard let colon = decoded.range(of: ":") else { continue }
                let name = String(decoded[..<colon.lowerBound])
                    .trimmingCharacters(in: .whitespaces)
                let value = String(decoded[colon.upperBound...])
                guard !name.isEmpty,
                      !name.contains(":") && !name.contains("\r") && !name.contains("\n"),
                      !value.contains("\r") && !value.contains("\n")
                else { continue }
                headers.append(["name": name, "value": value])
            }
        }
        return headers
    }

    /// Запросы вида "?a=b&c=d" -> словарь (последнее значение побеждает).
    private static func queryParams(_ link: String) -> [String: String] {        guard let q = link.range(of: "?") else { return [:] }
        var query = String(link[q.upperBound...])
        // Фрагмент не часть query
        if let hash = query.range(of: "#") {
            query = String(query[..<hash.lowerBound])
        }
        var params: [String: String] = [:]
        for pair in query.split(separator: "&") {
            guard let eq = pair.range(of: "=") else {
                let key = String(pair)
                if !key.isEmpty { params[key] = "" }
                continue
            }
            let key = String(pair[..<eq.lowerBound])
            let value = String(pair[eq.upperBound...])
            params[key] = value
        }
        return params
    }

    /// Значение query-параметра с percent-decoding (если закодировано).
    private static func param(_ params: [String: String], _ key: String) -> String {
        guard let raw = params[key] else { return "" }
        if raw.contains("%") {
            return raw.removingPercentEncoding ?? raw
        }
        return raw
    }

    /// alpn="a,b" -> ["a","b"]
    private static func alpnList(_ raw: String) -> [String] {
        raw.split(separator: ",").map { $0.trimmingCharacters(in: .whitespaces) }
            .filter { !$0.isEmpty }
    }

    /// Поверхностная валидация host: без пробелов/пустых меток, метки без
    /// ведущих/хвостовых и двойных дефисов (заглушки панелей вида
    /// «14.19--2026.12.02.time»), IPv6-литерал [..] проходит как есть.
    static func isValidHost(_ host: String) -> Bool {
        guard !host.isEmpty, !host.contains(where: { $0.isWhitespace }) else { return false }
        if host.hasPrefix("[") {
            return host.hasSuffix("]") && host.count > 2
        }
        if host.contains(":") { return false }
        for label in host.split(separator: ".", omittingEmptySubsequences: false) {
            guard let first = label.first, let last = label.last,
                  first.isLetter || first.isNumber,
                  last.isLetter || last.isNumber,
                  !label.contains("--")
            else { return false }
        }
        return true
    }

    /// ws/grpc/tcp настройки streamSettings по общим параметрам.
    /// xhttpExtra — downloadSettings из vless-параметра extra (раскодированный
    /// JSON), пробрасывается в xhttpSettings.extra как есть.
    private static func wsGrpcTcpSettings(
        network: String,
        path: String,
        host: String,
        serviceName: String,
        mode: String,
        authority: String,
        xhttpExtra: [String: Any]? = nil
    ) -> [String: Any]? {
        switch network {
        case "ws":
            var ws: [String: Any] = [:]
            if !path.isEmpty { ws["path"] = path }
            if !host.isEmpty { ws["headers"] = ["Host": host] }
            return ws
        case "grpc":
            guard !serviceName.isEmpty else { return nil }
            var grpc: [String: Any] = ["serviceName": serviceName]
            if ["multigun", "multi", "gun"].contains(mode.lowercased()) {
                grpc["multiMode"] = true
            }
            if !authority.isEmpty { grpc["authority"] = authority }
            return grpc
        case "xhttp":
            var x: [String: Any] = [:]
            if !path.isEmpty { x["path"] = path }
            if !host.isEmpty { x["host"] = host }
            if !mode.isEmpty { x["mode"] = mode }
            if !authority.isEmpty { x["authority"] = authority }
            if let xhttpExtra { x["extra"] = xhttpExtra }
            return x
        default:
            return nil
        }
    }

    /// streamSettings целиком (network + security + tls/reality + ws/grpc/xhttp).
    private static func streamSettings(
        network: String,
        security: String,
        sni: String,
        alpn: [String],
        fingerprint: String,
        pbk: String,
        sid: String,
        spx: String,
        path: String,
        host: String,
        serviceName: String,
        mode: String,
        authority: String,
        xhttpExtra: [String: Any]? = nil
    ) -> [String: Any]? {
        var stream: [String: Any] = ["network": network]
        switch security {
        case "tls":
            stream["security"] = "tls"
            var tls: [String: Any] = ["serverName": sni]
            if !alpn.isEmpty { tls["alpn"] = alpn }
            if !fingerprint.isEmpty { tls["fingerprint"] = fingerprint }
            stream["tlsSettings"] = tls
        case "reality":
            stream["security"] = "reality"
            var reality: [String: Any] = ["serverName": sni, "publicKey": pbk]
            if !sid.isEmpty { reality["shortId"] = sid }
            if !spx.isEmpty { reality["spiderX"] = spx }
            if !fingerprint.isEmpty { reality["fingerprint"] = fingerprint }
            stream["realitySettings"] = reality
        default:
            break
        }
        if let extra = wsGrpcTcpSettings(
            network: network, path: path, host: host,
            serviceName: serviceName, mode: mode, authority: authority,
            xhttpExtra: xhttpExtra
        ) {
            let key = network + "Settings"
            stream[key] = extra
        }
        return stream
    }

    // MARK: - XRAY_JSON-подписки

    /// Xray-конфиг -> SavedServer: инъекция tun-inbound + сериализация.
    /// Имя: remarks (первая строка), иначе fallbackName. Описание:
    /// meta.serverDescription панели, иначе вторая строка remarks (часть
    /// панелей кладёт туда пометки вроде «⭐», «Gemini»). nil — конфиг
    /// не сериализуется.
    static func makeSavedServer(_ config: [String: Any], fallbackName: String) -> SavedServer? {
        let metaDesc = (config["meta"] as? [String: Any])?["serverDescription"] as? String
        let (remarksName, remarksDesc) = splitRemarks(config["remarks"] as? String)
        let name = remarksName.isEmpty ? fallbackName : remarksName
        let desc = (metaDesc?.isEmpty == false ? metaDesc : nil) ?? remarksDesc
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

    static func subscriptionConfigKey(_ json: String) -> (config: String, presentation: [String?]) {
        guard var root = (try? JSONSerialization.jsonObject(with: Data(json.utf8))) as? [String: Any]
        else { return (json, []) }
        let remarks = root.removeValue(forKey: "remarks") as? String
        var description: String?
        if var meta = root["meta"] as? [String: Any] {
            description = meta.removeValue(forKey: "serverDescription") as? String
            root["meta"] = meta.isEmpty ? nil : meta
        }
        guard let data = try? JSONSerialization.data(withJSONObject: root, options: [.sortedKeys])
        else { return (json, []) }
        return (String(decoding: data, as: UTF8.self), [remarks, description])
    }

    /// remarks панели: первая строка — имя, вторая (и далее) — описание.
    /// Строки триммим, пустые отбрасываем
    private static func splitRemarks(_ remarks: String?) -> (name: String, desc: String?) {
        guard let remarks, !remarks.isEmpty else { return ("", nil) }
        let lines = remarks
            .split(separator: "\n", omittingEmptySubsequences: true)
            .map { $0.trimmingCharacters(in: .whitespaces) }
            .filter { !$0.isEmpty }
        guard let first = lines.first else { return ("", nil) }
        let desc = lines.count > 1 ? lines.dropFirst().joined(separator: " · ") : nil
        return (first, desc)
    }

    /// XRAY_JSON: массив конфигов -> серверы со стабильными id
    static func parseXrayConfigArray(_ array: [[String: Any]]) -> [SavedServer] {
        var items: [SavedServer] = []
        for config in array {
            guard isSubscriptionConfig(config) else { continue }
            if let server = makeSavedServer(config, fallbackName: "Сервер \(items.count + 1)") {
                items.append(server)
            }
        }
        return items
    }

    private static func isSubscriptionConfig(_ config: [String: Any]) -> Bool {
        if let naive = config["naive"] as? [String: Any] {
            guard let port = naive["port"] as? Int, (1...65535).contains(port) else { return false }
            return ["server", "username", "password"].allSatisfy {
                (naive[$0] as? String)?.isEmpty == false
            }
        }
        for (key, schemes) in [("mieru", ["mieru://", "mierus://"]), ("awg", ["vpn://"]), ("openflux", ["openflux://"])] {
            if let wrapper = config[key] as? [String: Any] {
                guard let url = wrapper["url"] as? String else { return false }
                return schemes.contains { url.lowercased().hasPrefix($0) && url.count > $0.count }
            }
        }
        guard let outbounds = config["outbounds"] as? [[String: Any]], !outbounds.isEmpty,
              outbounds.allSatisfy({ ($0["protocol"] as? String)?.isEmpty == false })
        else { return false }
        return validateFedarishaConfig(config) == nil
    }

    // MARK: - vless://

    private static func parseVless(_ link: String) -> (name: String, proxyOutbound: [String: Any])? {
        guard let parts = splitScheme(link) else { return nil }
        guard let atIdx = parts.rest.range(of: "@") else { return nil }
        let uuid = String(parts.rest[..<atIdx.lowerBound])
        var hostPortPart = String(parts.rest[atIdx.upperBound...])
        if let q = hostPortPart.range(of: "?") {
            hostPortPart = String(hostPortPart[..<q.lowerBound])
        }
        guard let url = URL(string: "//" + hostPortPart),
              let host = url.host, !host.isEmpty,
              isValidHost(host)
        else { return nil }
        let port = url.port ?? 443
        let params = queryParams(link)

        let security = param(params, "security").lowercased()
        let sni = param(params, "sni")
        let fingerprint = param(params, "fp")
        let pbk = param(params, "pbk")
        let sid = param(params, "sid")
        let spx = param(params, "spx")
        let flow = param(params, "flow")
        let network = param(params, "type").lowercased()
        let path = param(params, "path")
        let wsHost = param(params, "host")
        let serviceName = param(params, "serviceName")
        let mode = param(params, "mode")
        let authority = param(params, "authority")
        let alpn = alpnList(param(params, "alpn"))
        let encryption = param(params, "encryption").lowercased()
        // vless xhttp: extra={URL-encoded JSON} — раздельные настройки
        // download/upload XHTTP; пробрасываем в xhttpSettings.extra как есть
        var xhttpExtra: [String: Any]?
        if network == "xhttp" {
            let extraRaw = param(params, "extra")
            if !extraRaw.isEmpty,
               let data = extraRaw.data(using: .utf8),
               let obj = try? JSONSerialization.jsonObject(with: data) as? [String: Any]
            {
                xhttpExtra = obj
            }
        }

        var user: [String: Any] = [
            "id": uuid,
            "encryption": encryption.isEmpty ? "none" : encryption,
        ]
        if !flow.isEmpty { user["flow"] = flow }

        let settings: [String: Any] = [
            "vnext": [[
                "address": host,
                "port": port,
                "users": [user],
            ]]
        ]
        // streamSettings — на уровне outbound (Xray игнорирует его внутри settings)
        var outbound: [String: Any] = ["protocol": "vless", "settings": settings]
        if let stream = streamSettings(
            network: network.isEmpty ? "tcp" : network,
            security: security,
            sni: sni, alpn: alpn, fingerprint: fingerprint,
            pbk: pbk, sid: sid, spx: spx,
            path: path, host: wsHost, serviceName: serviceName,
            mode: mode, authority: authority,
            xhttpExtra: xhttpExtra
        ) {
            outbound["streamSettings"] = stream
        }
        return (nameFromLink(link, host: host), outbound)
    }

    // MARK: - trojan://

    private static func parseTrojan(_ link: String) -> (name: String, proxyOutbound: [String: Any])? {
        guard let parts = splitScheme(link) else { return nil }
        guard let atIdx = parts.rest.range(of: "@") else { return nil }
        let password = String(parts.rest[..<atIdx.lowerBound])
        var hostPortPart = String(parts.rest[atIdx.upperBound...])
        if let q = hostPortPart.range(of: "?") {
            hostPortPart = String(hostPortPart[..<q.lowerBound])
        }
        guard let url = URL(string: "//" + hostPortPart),
              let host = url.host, !host.isEmpty,
              isValidHost(host)
        else { return nil }
        let port = url.port ?? 443
        let params = queryParams(link)

        let security = param(params, "security").lowercased()
        let sni = param(params, "sni")
        let fingerprint = param(params, "fp")
        let network = param(params, "type").lowercased()
        let path = param(params, "path")
        let wsHost = param(params, "host")
        let serviceName = param(params, "serviceName")
        let alpn = alpnList(param(params, "alpn"))

        let settings: [String: Any] = [
            "servers": [[
                "address": host,
                "port": port,
                "password": password,
            ]]
        ]
        // streamSettings — на уровне outbound (Xray игнорирует его внутри settings)
        var outbound: [String: Any] = ["protocol": "trojan", "settings": settings]
        if let stream = streamSettings(
            network: network.isEmpty ? "tcp" : network,
            security: security,
            sni: sni, alpn: alpn, fingerprint: fingerprint,
            pbk: "", sid: "", spx: "",
            path: path, host: wsHost, serviceName: serviceName,
            mode: "", authority: ""
        ) {
            outbound["streamSettings"] = stream
        }
        return (nameFromLink(link, host: host), outbound)
    }

    // MARK: - ss:// (SIP002)

    private static func parseSS(_ link: String) -> (name: String, proxyOutbound: [String: Any])? {
        guard let parts = splitScheme(link) else { return nil }
        let rest = parts.rest

        // userinfo до "@", host:port после
        guard let atIdx = rest.range(of: "@") else { return nil }
        let userinfo = String(rest[..<atIdx.lowerBound])
        let hostPort = String(rest[atIdx.upperBound...])

        // method:password — userinfo может быть целиком base64url
        var method = "", password = ""
        if let decoded = base64Decode(userinfo),
           let text = String(data: decoded, encoding: .utf8)
        {
            (method, password) = splitMethodPassword(text)
        } else {
            (method, password) = splitMethodPassword(userinfo)
        }
        guard !method.isEmpty, !password.isEmpty else { return nil }

        // host:port (без "?"/"#")
        var hostPortPart = hostPort
        if let q = hostPortPart.range(of: "?") {
            hostPortPart = String(hostPortPart[..<q.lowerBound])
        }
        guard let url = URL(string: "//" + hostPortPart),
              let host = url.host, !host.isEmpty,
              isValidHost(host)
        else { return nil }
        let port = url.port ?? 8388

        let settings: [String: Any] = [
            "servers": [[
                "address": host,
                "port": port,
                "method": method,
                "password": password,
            ]]
        ]
        let outbound: [String: Any] = ["protocol": "shadowsocks", "settings": settings]
        return (nameFromLink(link, host: host), outbound)
    }

    /// "method:password" -> (method, password); password может содержать ":".
    private static func splitMethodPassword(_ s: String) -> (String, String) {
        guard let colon = s.range(of: ":") else { return ("", "") }
        return (String(s[..<colon.lowerBound]), String(s[colon.upperBound...]))
    }

    // MARK: - vmess://base64(json)

    private static func parseVmess(_ link: String) -> (name: String, proxyOutbound: [String: Any])? {
        guard let parts = splitScheme(link) else { return nil }
        let raw = String(parts.rest.trimmingCharacters(in: .whitespacesAndNewlines))
        guard let data = base64Decode(raw),
              let json = try? JSONSerialization.jsonObject(with: data) as? [String: Any]
        else { return nil }

        guard let add = json["add"] as? String, !add.isEmpty,
              let port = (json["port"] as? String).flatMap({ Int($0) }) ?? (json["port"] as? Int)
        else { return nil }
        let id = json["id"] as? String ?? ""
        guard !id.isEmpty else { return nil }
        let aid = (json["aid"] as? String).flatMap({ Int($0) }) ?? (json["aid"] as? Int) ?? 0
        let net = (json["net"] as? String ?? "tcp").lowercased()
        let host = json["host"] as? String ?? ""
        let path = json["path"] as? String ?? ""
        let tls = (json["tls"] as? String ?? "").lowercased()
        let sni = json["sni"] as? String ?? ""
        let scy = json["scy"] as? String ?? "auto"
        let ps = json["ps"] as? String ?? ""
        let name = ps.isEmpty ? add : ps

        let user: [String: Any] = [
            "id": id,
            "alterId": aid,
            "security": scy.isEmpty ? "auto" : scy,
        ]
        let settings: [String: Any] = [
            "vnext": [[
                "address": add,
                "port": port,
                "users": [user],
            ]]
        ]

        var stream: [String: Any] = ["network": net]
        if tls == "tls" {
            stream["security"] = "tls"
            let tlsSettings: [String: Any] = ["serverName": sni.isEmpty ? host : sni]
            stream["tlsSettings"] = tlsSettings
        }
        if let extra = wsGrpcTcpSettings(
            network: net, path: path, host: host,
            serviceName: "", mode: "", authority: ""
        ) {
            stream[net + "Settings"] = extra
        }
        // streamSettings — на уровне outbound (Xray игнорирует его внутри settings)
        let outbound: [String: Any] = [
            "protocol": "vmess",
            "settings": settings,
            "streamSettings": stream,
        ]
        return (name, outbound)
    }

    // MARK: - hysteria2:// / hy2://

    private static func parseHysteria2(_ link: String) -> (name: String, proxyOutbound: [String: Any])? {
        guard let parts = splitScheme(link) else { return nil }
        let rest = parts.rest

        // [auth@]host:port
        var hostPort = rest
        var auth = ""
        if let atIdx = rest.range(of: "@") {
            auth = String(rest[..<atIdx.lowerBound])
            hostPort = String(rest[atIdx.upperBound...])
        }
        var hostPortPart = hostPort
        if let q = hostPortPart.range(of: "?") {
            hostPortPart = String(hostPortPart[..<q.lowerBound])
        }
        guard let url = URL(string: "//" + hostPortPart),
              let host = url.host, !host.isEmpty,
              isValidHost(host)
        else { return nil }
        let port = url.port ?? 443
        let params = queryParams(link)

        let sni = param(params, "sni")
        let insecure = param(params, "insecure") == "1"
        let obfs = param(params, "obfs").lowercased()
        let obfsPassword = param(params, "obfs-password")
        let alpnRaw = param(params, "alpn")

        var stream: [String: Any] = ["network": "hysteria"]
        var hysteria: [String: Any] = ["version": 2]
        if !auth.isEmpty { hysteria["auth"] = auth }
        stream["hysteriaSettings"] = hysteria
        stream["security"] = "tls"

        var tls: [String: Any] = [
            "serverName": sni.isEmpty ? host : sni,
            "allowInsecure": insecure,
        ]
        let alpn = alpnRaw.isEmpty ? ["h3"] : alpnList(alpnRaw)
        if !alpn.isEmpty {
            tls["alpn"] = alpn
        }
        stream["tlsSettings"] = tls

        if obfs == "salamander" {
            var finalmask: [String: Any] = [:]
            var salamander: [String: Any] = ["type": "salamander"]
            if !obfsPassword.isEmpty {
                salamander["settings"] = ["password": obfsPassword]
            }
            finalmask["udp"] = [salamander]
            stream["finalmask"] = finalmask
        }

        let settings: [String: Any] = [
            "address": host,
            "port": port,
            "version": 2,
        ]
        let outbound: [String: Any] = [
            "protocol": "hysteria",
            "settings": settings,
            "streamSettings": stream,
        ]
        return (nameFromLink(link, host: host), outbound)
    }

    // MARK: - naive+https:// / naive://

    /// naive+https://user:pass@host[:port]/?padding=true&extra-headers=…&sni=…
    /// / naive://… -> JSON-обёртка профиля naive. Порт опционален (дефолт 443).
    /// Имя сервера — #fragment (percent-decoded), иначе host.
    /// Query-параметры (правила — как в core/naive.go parseNaiveLink):
    /// - sni -> "sni";
    /// - padding=true/1/yes/on -> "padding": true (принимается, транспортом
    ///   не используется);
    /// - insecure / allow-insecure / insecure-skip-verify / allowinsecure
    ///   =true/1/yes/on -> "insecureSkipVerify": true;
    /// - extra-headers (псевдонимы extraheaders/extra_headers, может
    ///   повторяться, записи через запятую): URL-encoded «Key:Value» ->
    ///   "headers":[{"name","value"}]; записи без ':', с пустым именем или
    ///   с ':'/CR/LF в имени и CR/LF в значении пропускаются. Значения
    ///   заголовков (API-ключи) в ошибки и логи не попадают.
    /// В отличие от parse(), возвращает не outbound, а готовую обёртку
    /// (Xray-конфиг из неё строит ядро, startNaiveTunnel). nil — не naive-ссылка.
    static func parseNaiveLink(_ link: String) -> String? {
        let trimmed = link.trimmingCharacters(in: .whitespacesAndNewlines)
        let lower = trimmed.lowercased()
        let rest: String
        if lower.hasPrefix("naive+https://") {
            rest = String(trimmed.dropFirst("naive+https://".count))
        } else if lower.hasPrefix("naive://") {
            rest = String(trimmed.dropFirst("naive://".count))
        } else {
            return nil
        }

        // userinfo до "@", host[:port] после (без "?"/"#")
        guard let atIdx = rest.range(of: "@") else { return nil }
        let userinfo = String(rest[..<atIdx.lowerBound])
        var hostPortPart = String(rest[atIdx.upperBound...])
        if let q = hostPortPart.range(of: "?") {
            hostPortPart = String(hostPortPart[..<q.lowerBound])
        }
        if let h = hostPortPart.range(of: "#") {
            hostPortPart = String(hostPortPart[..<h.lowerBound])
        }
        guard let colon = userinfo.range(of: ":") else { return nil }
        let rawUsername = String(userinfo[..<colon.lowerBound])
        let rawPassword = String(userinfo[colon.upperBound...])
        let username = rawUsername.removingPercentEncoding ?? rawUsername
        let password = rawPassword.removingPercentEncoding ?? rawPassword
        guard !username.isEmpty, !password.isEmpty else { return nil }

        guard let url = URL(string: "//" + hostPortPart),
              let host = url.host, !host.isEmpty,
              isValidHost(host)
        else { return nil }
        let port = url.port ?? 443
        // Имя: #fragment (percent-decoded), иначе host
        let frag = fragment(link)
        let name = frag.isEmpty ? host : frag

        // Query-параметры в обёртку (поля с omitempty-семантикой: пишем
        // только заданные)
        let pairs = rawQueryPairs(link)
        func decode(_ raw: String) -> String {
            raw.removingPercentEncoding ?? raw
        }
        func last(_ keys: [String]) -> String? {
            pairs.last { keys.contains($0.key.lowercased()) }.map { decode($0.value) }
        }

        var naive: [String: Any] = [
            "server": host,
            "port": port,
            "username": username,
            "password": password,
        ]
        if let sni = last(["sni"]), !sni.isEmpty {
            naive["sni"] = sni
        }
        if last(["padding"]).map(naiveQueryBool) == true {
            naive["padding"] = true
        }
        if last(["insecure", "insecure-skip-verify", "allow-insecure", "allowinsecure"])
            .map(naiveQueryBool) == true
        {
            naive["insecureSkipVerify"] = true
        }
        let headers = naiveExtraHeaders(pairs)
        if !headers.isEmpty {
            naive["headers"] = headers
        }

        let wrapper: [String: Any] = [
            "naive": naive,
            "remarks": name,
        ]
        guard let data = try? JSONSerialization.data(withJSONObject: wrapper),
              let json = String(data: data, encoding: .utf8)
        else { return nil }
        return json
    }

    // MARK: - mieru:// / mierus://

    /// mierus://user:pass@host?profile=..&port=..&protocol=.. (человекочитаемый
    /// профиль) и mieru://base64 (полный ClientConfig) -> JSON-обёртка профиля
    /// mieru: {"mieru":{"url":...},"remarks":name}. Имя — #fragment
    /// (percent-decoded), иначе "Mieru". Fragment срезается ДО сохранения:
    /// для mieru:// всё после схемы — base64, "#..." в ядре сломал бы декод.
    /// В отличие от parse(), возвращает не outbound, а готовую обёртку
    /// (Xray-конфиг из неё строит ядро, startMieruTunnel). nil — не mieru-ссылка.
    static func parseMieruLink(_ link: String) -> String? {
        let trimmed = link.trimmingCharacters(in: .whitespacesAndNewlines)
        let lower = trimmed.lowercased()
        guard lower.hasPrefix("mierus://") || lower.hasPrefix("mieru://") else { return nil }

        // Fragment "#..." срезаем: он не входит ни в профиль, ни в base64
        var urlPart = trimmed
        var name = "Mieru"
        if let hash = urlPart.range(of: "#") {
            let fragment = String(urlPart[hash.upperBound...])
            urlPart = String(urlPart[..<hash.lowerBound])
            if let decoded = fragment.removingPercentEncoding, !decoded.isEmpty {
                name = decoded
            } else if !fragment.isEmpty {
                name = fragment
            }
        }

        let wrapper: [String: Any] = [
            "mieru": ["url": urlPart],
            "remarks": name,
        ]
        guard let data = try? JSONSerialization.data(withJSONObject: wrapper),
              let json = String(data: data, encoding: .utf8)
        else { return nil }
        return json
    }

    // MARK: - vpn:// (AmneziaWG)

    /// vpn:// (Amnezia: base64url от qCompress(JSON), 4 байта длины + zlib)
    /// -> JSON-обёртка профиля awg: {"awg":{"url":...},"remarks":name}.
    /// Имя дефолтно "AmneziaWG": расшифровка ссылки (описание сервера) —
    /// в ядре (awgLinkInfo), а этот файл чистый Foundation для Linux-тестов,
    /// поэтому имя дополнительно подставляет App при добавлении сервера.
    /// nil — не awg-ссылка.
    static func parseAwgLink(_ link: String) -> String? {
        let trimmed = link.trimmingCharacters(in: .whitespacesAndNewlines)
        guard trimmed.lowercased().hasPrefix("vpn://") else { return nil }

        let wrapper: [String: Any] = [
            "awg": ["url": trimmed],
            "remarks": "AmneziaWG",
        ]
        guard let data = try? JSONSerialization.data(withJSONObject: wrapper),
              let json = String(data: data, encoding: .utf8)
        else { return nil }
        return json
    }

    // MARK: - fedarisha (S3)

    /// fedarisha-outbound в Xray-конфиге (структурно: outbounds[].protocol ==
    /// "fedarisha"). Поиск по подстрокам не используется — "fedarisha" может
    /// встретиться в remarks и других полях. nil — fedarisha нет.
    static func fedarishaOutbound(of config: [String: Any]) -> [String: Any]? {
        guard let outbounds = config["outbounds"] as? [[String: Any]] else { return nil }
        return outbounds.first { outboundProtocol($0) == "fedarisha" }
    }

    /// Бейдж-протокол fedarisha-конфига: "s3", если в outbounds структурно
    /// есть protocol == "fedarisha", иначе nil. Структурная проверка
    /// отсекает совпадения в remarks и других полях.
    static func fedarishaBadgeProtocol(_ configJSON: String) -> String? {
        guard configJSON.range(of: "fedarisha", options: .caseInsensitive) != nil else { return nil }
        guard let data = configJSON.data(using: .utf8),
              let root = (try? JSONSerialization.jsonObject(with: data)) as? [String: Any],
              fedarishaOutbound(of: root) != nil
        else { return nil }
        return "s3"
    }

    static func wrapperType(in config: [String: Any]) -> String? {
        ["naive", "mieru", "awg", "openflux"].first { config[$0] is [String: Any] }
    }

    static func outboundProtocol(_ outbound: [String: Any]) -> String {
        (outbound["protocol"] as? String ?? "").trimmingCharacters(in: .whitespacesAndNewlines).lowercased()
    }

    static func firstProxyOutbound(in config: [String: Any]) -> [String: Any]? {
        (config["outbounds"] as? [[String: Any]])?.first {
            !["", "direct", "freedom", "block", "blackhole", "dns", "loopback"].contains(outboundProtocol($0))
        }
    }

    /// Валидация fedarisha-профиля (структурно, через JSONSerialization).
    /// Применяется только к конфигам с fedarisha-outbound; для остальных —
    /// nil (валидация не применяется). Проверяется settings.storage:
    /// type == "s3" и непустые bucket, endpoint, accessKey, secretKey
    /// (строже ядра: форк Xray проверяет только bucket, ключи уезжают в
    /// AWS SDK и падают в рантайме). Возврат — текст ошибки по-русски с
    /// именем поля; значения accessKey/secretKey в текст не попадают.
    static func validateFedarishaConfig(_ config: [String: Any]) -> String? {
        guard let outbound = fedarishaOutbound(of: config) else { return nil }
        let settings = outbound["settings"] as? [String: Any] ?? [:]
        guard let storage = settings["storage"] as? [String: Any] else {
            return "Конфиг fedarisha: отсутствует секция settings.storage"
        }
        let type = storage["type"] as? String ?? ""
        if type.isEmpty {
            return "Конфиг fedarisha: не задано обязательное поле storage.type"
        }
        guard type == "s3" else {
            return "Конфиг fedarisha: storage.type должен быть \"s3\""
        }
        for field in ["bucket", "endpoint", "accessKey", "secretKey"] {
            let value = (storage[field] as? String)?
                .trimmingCharacters(in: .whitespacesAndNewlines) ?? ""
            if value.isEmpty {
                return "Конфиг fedarisha: не задано обязательное поле storage.\(field)"
            }
        }
        return nil
    }

    /// Строковая обёртка validateFedarishaConfig: парсит JSON и применяет
    /// валидацию. Нераспарсиваемый JSON — nil (валидацию JSON делает
    /// вызыватель).
    static func validateFedarishaConfig(_ configJSON: String) -> String? {
        guard let data = configJSON.data(using: .utf8),
              let root = (try? JSONSerialization.jsonObject(with: data)) as? [String: Any]
        else { return nil }
        return validateFedarishaConfig(root)
    }

    /// Конфиг S3-профиля (fedarisha-outbound, структурно): каждая проверка
    /// (observatory балансира, ping, TCPing) и polling — платные операции
    /// S3-хранилища. Production-пути (автовыбор, ping) исключают такие
    /// конфиги через этот предикат; ручной выбор/подключение разрешены.
    static func isFedarishaConfig(_ configJSON: String) -> Bool {
        fedarishaBadgeProtocol(configJSON) != nil
    }

    // MARK: - fedarisha: поля формы S3-профиля

    /// Поля формы S3-профиля (fedarisha). Чистые данные: сборка/разбор JSON
    /// и валидация — в FedarishaProfile, чтобы тестироваться без SwiftUI
    /// (Linux-харнесс). accessKey/secretKey в тексты ошибок не попадают.
    struct Fields: Equatable {
        var name = ""
        var endpoint = ""
        var region = ""
        var bucket = ""
        /// Дефолт prefix: включает ID клиента из серверного конфига ("4") —
    /// сервер сканирует сессии в "<prefix><clientID>/sessions/", hello-файлы
    /// клиента без него падают мимо и сессия не устанавливается
    /// («server did not ACK»). Серверные конфиги бывают разные — поле
    /// редактируется, это только дефолт
    var prefix = "fedarisha/4/"
        var sessionsDir = "sessions"
        var accessKey = ""
        var secretKey = ""
        var idleTimeoutSec = 300
        var pollIntervalMs = 100
        var writeIntervalMs = 20
        var maxFileSizeBytes = 2_097_152
    }

    /// Сборка/разбор/валидация S3-профиля fedarisha: поля формы ↔ Xray-JSON.
    enum FedarishaProfile {

        /// Валидация полей формы: непустые Endpoint/Bucket/Access Key/
        /// Secret Key, положительные числовые поля тюнинга. Ошибки
        /// по-русски, значения ключей не печатаются. nil — поля корректны.
        static func validate(_ f: Fields) -> String? {
            let required: [(label: String, value: String)] = [
                ("Endpoint", f.endpoint), ("Bucket", f.bucket),
                ("Access Key", f.accessKey), ("Secret Key", f.secretKey),
            ]
            for field in required
            where field.value.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty {
                return "Заполните поле «\(field.label)»"
            }
            let tuning: [(label: String, value: Int)] = [
                ("idleTimeoutSec", f.idleTimeoutSec),
                ("pollIntervalMs", f.pollIntervalMs),
                ("writeIntervalMs", f.writeIntervalMs),
                ("maxFileSizeBytes", f.maxFileSizeBytes),
            ]
            for field in tuning where field.value <= 0 {
                return "Тюнинг: \(field.label) — укажите положительное число"
            }
            return nil
        }

        /// Поля формы -> полный Xray-конфиг (fedarisha-outbound + freedom-
        /// direct + routing); TUN-inbound инъектирует makeSavedServer.
        /// region/prefix/sessionsDir попадают в storage только если непустые
        /// (omitempty-семантика ядра).
        /// DNS-запросы из TUN (port 53) уходят ЧЕРЕЗ fedarisha-туннель
        /// (первое правило роутинга — в proxy): сервер резолвит их сам через
        /// freedom — работает даже когда оператор режет сторонний UDP/53 на
        /// устройстве и когда NE-резолвер нестабилен; проверено end-to-end
        /// через UDP-релей (ответ с answers за ~4 с). DoH через proxy не
        /// годится для bootstrap: fedarisha сам не стартует, пока getaddrinfo
        /// (aws-sdk) не зарезолвит endpoint S3 — сам резолв endpoint идёт
        /// через ОС процесса расширения, мимо туннеля. Отвергнутые варианты:
        /// dns-out с сервером "localhost" — в iOS NE отвечает "empty
        /// response" (физический резолвер расширения работает, но app/dns
        /// с localhost — нет); freedom-форвард port 53 на 1.1.1.1 — операторы
        /// режут UDP к чужим DNS на сотовых сетях. Freedom-direct оставлен:
        /// может пригодиться (например, для тестовых/диагностических правил).
        /// log.loglevel = "info" (диагностика fedarisha): ошибки уровня
        /// Info — например «failed to open stream … PutObject» при висящей
        /// сессии — с дефолтным warning не видны в журнале туннеля.
        static func buildConfig(_ f: Fields) -> [String: Any] {
            func trimmed(_ s: String) -> String {
                s.trimmingCharacters(in: .whitespacesAndNewlines)
            }
            var storage: [String: Any] = [
                "type": "s3",
                "bucket": trimmed(f.bucket),
                "endpoint": trimmed(f.endpoint),
                "accessKey": trimmed(f.accessKey),
                "secretKey": trimmed(f.secretKey),
            ]
            if !trimmed(f.region).isEmpty { storage["region"] = trimmed(f.region) }
            if !trimmed(f.prefix).isEmpty { storage["prefix"] = trimmed(f.prefix) }
            if !trimmed(f.sessionsDir).isEmpty { storage["sessionsDir"] = trimmed(f.sessionsDir) }
            let tuning: [String: Any] = [
                "idleTimeoutSec": f.idleTimeoutSec,
                "pollIntervalMs": f.pollIntervalMs,
                "writeIntervalMs": f.writeIntervalMs,
                "maxFileSizeBytes": f.maxFileSizeBytes,
            ]
            let outbound: [String: Any] = [
                "tag": "proxy",
                "protocol": "fedarisha",
                "settings": ["storage": storage, "tuning": tuning],
            ]
            return [
                "log": ["loglevel": "info"],
                "remarks": trimmed(f.name),
                "outbounds": [
                    outbound,
                    ["tag": "direct", "protocol": "freedom", "settings": ["domainStrategy": "UseIPv4"]],
                ],
                "routing": ["rules": [
                    ["type": "field", "port": "53", "network": "tcp,udp", "outboundTag": "proxy"],
                    ["type": "field", "network": "tcp,udp", "outboundTag": "proxy"],
                ]],
            ]
        }

        /// Сохранённый JSON профиля -> поля формы (редактирование).
        /// Требует структурно корректный fedarisha-outbound: settings.storage
        /// с type == "s3" и непустыми bucket/endpoint/accessKey/secretKey;
        /// tuning/region/prefix/sessionsDir при отсутствии — дефолты формы.
        /// name — из remarks (вызыватель может переопределить именем сервера).
        /// nil — JSON не парсится в форму (редактирование недоступно).
        static func parseFields(_ configJSON: String) -> Fields? {
            guard let data = configJSON.data(using: .utf8),
                  let root = (try? JSONSerialization.jsonObject(with: data)) as? [String: Any],
                  let outbound = ShareLinkParser.fedarishaOutbound(of: root),
                  let settings = outbound["settings"] as? [String: Any],
                  let storage = settings["storage"] as? [String: Any],
                  (storage["type"] as? String) == "s3"
            else { return nil }
            var f = Fields()
            for key in ["bucket", "endpoint", "accessKey", "secretKey"] {
                guard let value = (storage[key] as? String)?
                    .trimmingCharacters(in: .whitespacesAndNewlines), !value.isEmpty
                else { return nil }
                switch key {
                case "bucket": f.bucket = value
                case "endpoint": f.endpoint = value
                case "accessKey": f.accessKey = value
                default: f.secretKey = value
                }
            }
            f.name = (root["remarks"] as? String)?
                .trimmingCharacters(in: .whitespacesAndNewlines) ?? ""
            f.region = storage["region"] as? String ?? ""
            f.prefix = storage["prefix"] as? String ?? f.prefix
            f.sessionsDir = storage["sessionsDir"] as? String ?? f.sessionsDir
            if let tuning = settings["tuning"] as? [String: Any] {
                f.idleTimeoutSec = tuning["idleTimeoutSec"] as? Int ?? f.idleTimeoutSec
                f.pollIntervalMs = tuning["pollIntervalMs"] as? Int ?? f.pollIntervalMs
                f.writeIntervalMs = tuning["writeIntervalMs"] as? Int ?? f.writeIntervalMs
                f.maxFileSizeBytes = tuning["maxFileSizeBytes"] as? Int ?? f.maxFileSizeBytes
            }
            return f
        }
    }

    // MARK: - Маскировка секретов при экспорте журнала

    /// Secret-имена ключей: строковые значения из конфигов серверов
    /// собираются для маскировки (см. collectSecrets)
    static let secretKeyNames: Set<String> = [
        "id", "password", "pass", "secret", "secretKey",
        "accessKey", "privateKey", "token", "uuid",
    ]

    /// Сбор строковых секретов из Xray-конфига сервера (рекурсивно по
    /// вложенным объектам и массивам: vnext[].users[].id,
    /// settings.storage.accessKey, секции awg и т.п.). Нестроковые значения
    /// пропускаются. Чистая функция (Foundation-only) — тестируется на
    /// Linux-harness'е; diagToken (UserDefaults) добавляет вызывающий.
    static func collectSecrets(from config: [String: Any]) -> [String] {
        var result: [String] = []
        func walk(_ value: Any) {
            if let dict = value as? [String: Any] {
                for (key, child) in dict {
                    if secretKeyNames.contains(key),
                       let secret = child as? String, !secret.isEmpty {
                        result.append(secret)
                    }
                    walk(child)
                }
            } else if let array = value as? [Any] {
                for child in array {
                    walk(child)
                }
            }
        }
        walk(config)
        return result
    }

    /// Строковая обёртка collectSecrets: парсит JSON; битый JSON — []
    static func collectSecrets(from configJSON: String) -> [String] {
        guard let data = configJSON.data(using: .utf8),
              let root = (try? JSONSerialization.jsonObject(with: data)) as? [String: Any]
        else { return [] }
        return collectSecrets(from: root)
    }

    /// Маскировка секретов в тексте журнала при шаринге: каждое вхождение
    /// каждого секрета -> "•••" (в т.ч. внутри слов). Секреты короче 6
    /// символов и пустые пропускаются (защита от маскировки "none"/"true"),
    /// дубли не обрабатываются дважды. Литеральная замена без regex —
    /// секреты бывают с +/= и прочими спецсимволами (base64).
    static func sanitizeLogText(_ text: String, secrets: [String]) -> String {
        var result = text
        var seen = Set<String>()
        for secret in secrets {
            guard secret.count >= 6, !seen.contains(secret) else { continue }
            seen.insert(secret)
            result = result.replacingOccurrences(of: secret, with: "•••")
        }
        return result
    }

    // MARK: - openflux://

    /// openflux://v1/<payload> (base64url(raw-deflate(JSON))) ->
    /// JSON-обёртка профиля openflux: {"openflux":{"url":...},"remarks":name}.
    /// Payload НЕ декодируем на Swift (base64+deflate+валидация — ядро,
    /// openfluxLinkConfig), имя из payload не извлечь: дефолт "OpenFlux",
    /// заданный #fragment (percent-decoded) переопределяет. Fragment
    /// срезается ДО сохранения — как у mieru://, "#..." в payload сломал
    /// бы декод в ядре. nil — не openflux-ссылка.
    static func parseOpenFluxLink(_ link: String) -> String? {
        let trimmed = link.trimmingCharacters(in: .whitespacesAndNewlines)
        guard trimmed.lowercased().hasPrefix("openflux://") else { return nil }

        var urlPart = trimmed
        var name = "OpenFlux"
        if let hash = urlPart.range(of: "#") {
            let fragment = String(urlPart[hash.upperBound...])
            urlPart = String(urlPart[..<hash.lowerBound])
            if let decoded = fragment.removingPercentEncoding, !decoded.isEmpty {
                name = decoded
            } else if !fragment.isEmpty {
                name = fragment
            }
        }

        let wrapper: [String: Any] = [
            "openflux": ["url": urlPart],
            "remarks": name,
        ]
        guard let data = try? JSONSerialization.data(withJSONObject: wrapper),
              let json = String(data: data, encoding: .utf8)
        else { return nil }
        return json
    }
}
