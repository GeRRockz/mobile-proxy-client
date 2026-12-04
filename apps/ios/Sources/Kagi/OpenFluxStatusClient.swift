import Foundation
import UserNotifications

/// Клиент статусного API OpenFlux-адаптера: те же 127.0.0.1:19777 и токен,
/// что у диагностического сервера журнала (TunnelLogStore). Работает, пока
/// VPN активен. Все Codable-поля опциональны — ядро может расширять JSON.
enum OpenFluxStatusClient {
    private static func makeRequest(path: String, query: [URLQueryItem] = [], method: String = "GET") -> URLRequest? {
        var components = URLComponents()
        components.scheme = "http"
        components.host = "127.0.0.1"
        components.port = TunnelLogStore.diagPort
        components.path = path
        components.queryItems = query + [URLQueryItem(name: "token", value: TunnelLogStore.diagToken)]
        guard let url = components.url else { return nil }
        var request = URLRequest(url: url)
        request.timeoutInterval = 3
        request.httpMethod = method
        return request
    }

    private static func get<T: Decodable>(_ path: String, query: [URLQueryItem] = []) async -> T? {
        guard let request = makeRequest(path: path, query: query) else { return nil }
        guard let (data, response) = try? await URLSession.shared.data(for: request),
              let http = response as? HTTPURLResponse, http.statusCode == 200
        else { return nil }
        return try? JSONDecoder().decode(T.self, from: data)
    }

    /// GET /openflux/status
    static func status() async -> OpenFluxStatus? {
        await get("/openflux/status")
    }

    /// GET /openflux/log?since=N
    static func log(since: Int) async -> OpenFluxLogResponse? {
        await get("/openflux/log", query: [URLQueryItem(name: "since", value: String(since))])
    }

    /// GET /openflux/exit-ip
    static func exitIP() async -> OpenFluxExitIP? {
        await get("/openflux/exit-ip")
    }

    /// POST /openflux/exit-ip — запускает асинхронный замер через туннель
    static func refreshExitIP() async -> Bool {
        guard let request = makeRequest(path: "/openflux/exit-ip", method: "POST") else { return false }
        guard let (data, response) = try? await URLSession.shared.data(for: request),
              let http = response as? HTTPURLResponse, http.statusCode == 202
        else { return false }
        return (try? JSONDecoder().decode(OpenFluxExitIPStart.self, from: data))?.started ?? false
    }

    /// GET /openflux/auth-proxy — лениво поднимает remote-auth прокси (для
    /// scope=exit); nil — 404/расширение недоступно
    static func authProxy() async -> String? {
        let response: OpenFluxAuthProxy? = await get("/openflux/auth-proxy")
        guard let addr = response?.addr, !addr.isEmpty else { return nil }
        return addr
    }

    /// POST /openflux/cookies — сырая cookie-строка (как из WKWebView)
    /// в живой носитель; restart=true — адаптер был parked и перезапускается
    static func submitCookies(carrier: String, cookie: String) async -> OpenFluxSubmitResult? {
        await post("/openflux/cookies", body: ["carrier": carrier, "cookie": cookie])
    }

    /// POST /openflux/retry — снять парковку/backoff носителя (nil — все)
    static func retry(carrier: String?) async -> OpenFluxSubmitResult? {
        var body: [String: String] = [:]
        if let carrier {
            body["carrier"] = carrier
        }
        return await post("/openflux/retry", body: body)
    }

    /// POST /openflux/activate — переключиться на носитель (асинхронно, ~30с)
    static func activate(carrier: String) async -> OpenFluxSubmitResult? {
        await post("/openflux/activate", body: ["carrier": carrier])
    }

    private static func post(_ path: String, body: [String: String]) async -> OpenFluxSubmitResult? {
        guard var request = makeRequest(path: path, method: "POST") else { return nil }
        request.setValue("application/json", forHTTPHeaderField: "Content-Type")
        request.httpBody = try? JSONSerialization.data(withJSONObject: body)
        guard let (data, response) = try? await URLSession.shared.data(for: request),
              let http = response as? HTTPURLResponse
        else { return nil }
        guard var result = try? JSONDecoder().decode(OpenFluxSubmitResult.self, from: data) else {
            return OpenFluxSubmitResult(error: "HTTP \(http.statusCode)")
        }
        if !(200..<300).contains(http.statusCode), (result.error ?? "").isEmpty {
            result.error = "HTTP \(http.statusCode)"
        }
        return result
    }
}

// MARK: - Модели

struct OpenFluxStatus: Codable {
    var schema: Int?
    var state: String?
    var error: String?
    var startedAt: String?
    var stateSince: String?
    var handshake: OpenFluxHandshake?
    var session: OpenFluxSession?
    var carriers: [OpenFluxCarrier]?
    var captcha: OpenFluxCaptcha?
    var socksAddr: String?
    var logCursor: Int?
    var logDropped: Int?
    var exitIP: OpenFluxExitIP?
    var documentStatus: OpenFluxDocumentStatus?
    var counters: OpenFluxCounters?
}

struct OpenFluxHandshake: Codable {
    var ok: Bool?
    var at: String?
    var ms: Int?
}

struct OpenFluxSession: Codable {
    var connected: Bool?
    var mode: String?
    var activeTransport: String?
    var liveTransports: [String]?
    /// Ручной выбор носителя через /openflux/activate (пусто — авто)
    var manualCarrier: String?
    var stats: OpenFluxSessionStats?
}

struct OpenFluxSessionStats: Codable {
    var bytesSent: Int?
    var bytesReceived: Int?
    var packetsSent: Int?
    var packetsRecv: Int?
    var reconnects: Int?
    var connected: Bool?
}

struct OpenFluxCarrier: Codable, Identifiable {
    var type: String?
    var name: String?
    var priority: Int?
    var state: String?
    var error: String?
    var errorType: String?
    var docStatus: String?
    var updated: String?
    var hasCookies: Bool?
    var cookiesAt: String?
    var nextRetryAt: String?
    var id: String { (type ?? "") + "|" + (name ?? "") }
}

struct OpenFluxCaptcha: Codable {
    var carrier: String?
    var url: String?
    var reason: String?
    var time: String?
    var scope: String?
    var ua: String?
    var proxy: String?
}

struct OpenFluxExitIP: Codable {
    var ip: String?
    var time: String?
    var error: String?
    var inProgress: Bool?
}

struct OpenFluxDocumentStatus: Codable {
    var state: String?
    var reason: String?
    var carrier: String?
}

struct OpenFluxCounters: Codable {
    var carrierStarts: Int?
}

struct OpenFluxLogResponse: Codable {
    var entries: [OpenFluxLogEntry]?
    var next: Int?
    var dropped: Int?
}

struct OpenFluxLogEntry: Codable, Identifiable {
    var cursor: Int?
    var time: String?
    var event: String?
    var carrier: String?
    var message: String?
    var id: Int { cursor ?? 0 }
}

struct OpenFluxAuthProxy: Codable {
    var addr: String?
}

struct OpenFluxExitIPStart: Codable {
    var started: Bool?
}

struct OpenFluxSubmitResult: Codable {
    var applied: Bool?
    var carrier: String?
    var cookies: Int?
    var restart: Bool?
    var ok: Bool?
    var activating: Bool?
    var error: String?
}

// MARK: - Pending cookies

/// Cookies, собранные в WebView при недоступном туннеле: хранятся в
/// UserDefaults до следующего старта VPN, затем вливаются в обёртку openflux
/// (поле "cookies": {"<carrier>":"<строка>"}) и удаляются. Значения —
/// сессионные куки Яндекса: хранятся как есть (осознанно, как и в
/// cookie-store расширения) и нигде не логируются.
enum OpenFluxPendingCookies {
    private static func key(_ serverID: UUID) -> String {
        "openfluxPendingCookies.\(serverID.uuidString)"
    }

    static func save(serverID: UUID, carrier: String, cookie: String) {
        guard !cookie.isEmpty else { return }
        UserDefaults.standard.set(["carrier": carrier, "cookie": cookie], forKey: key(serverID))
    }

    static func load(serverID: UUID) -> (carrier: String, cookie: String)? {
        guard let dict = UserDefaults.standard.dictionary(forKey: key(serverID)),
              let carrier = dict["carrier"] as? String,
              let cookie = dict["cookie"] as? String, !cookie.isEmpty
        else { return nil }
        return (carrier, cookie)
    }

    static func remove(serverID: UUID) {
        UserDefaults.standard.removeObject(forKey: key(serverID))
    }
}

// MARK: - Уведомления

/// Локальные уведомления о капче OpenFlux. Best-effort: источник событий —
/// polling статуса из VM, пока приложение живо (foreground или активная
/// background-task); когда приложение приостановлено/выгружено системой,
/// polling не идёт и уведомление не придёт.
@MainActor
enum OpenFluxNotifications {
    private static var authRequested = false

    /// Разовый запрос авторизации (первый показ страницы OpenFlux)
    static func requestIfNeeded() {
        guard !authRequested else { return }
        authRequested = true
        UNUserNotificationCenter.current().requestAuthorization(options: [.alert, .sound]) { _, _ in }
    }

    /// Одно уведомление на одно captcha-событие (идентификатор = captcha.time)
    static func notifyCaptcha(time: String) {
        let center = UNUserNotificationCenter.current()
        center.getNotificationSettings { settings in
            guard settings.authorizationStatus == .authorized || settings.authorizationStatus == .provisional
            else { return }
            let content = UNMutableNotificationContent()
            content.title = "OpenFlux"
            content.body = "Требуется проверка Яндекса"
            content.sound = .default
            let request = UNNotificationRequest(
                identifier: "openflux-captcha-\(time)",
                content: content,
                trigger: nil
            )
            center.add(request)
        }
    }
}
