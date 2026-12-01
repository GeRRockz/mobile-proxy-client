import Foundation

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
    var id: String { (type ?? "") + "|" + (name ?? "") }
}

struct OpenFluxCaptcha: Codable {
    var carrier: String?
    var url: String?
    var reason: String?
    var time: String?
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

struct OpenFluxExitIPStart: Codable {
    var started: Bool?
}
