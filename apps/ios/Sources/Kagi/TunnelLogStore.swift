import Foundation
import GeoDataShared

/// Общий HTTP-клиент диагностического сервера расширения
/// (127.0.0.1:diagPort, ?token=, таймаут 3с) — журнал, статус OpenFlux,
/// счётчики трафика.
enum DiagHTTP {
    static func makeRequest(
        path: String,
        query: [URLQueryItem] = [],
        method: String = "GET",
        timeout: TimeInterval = 3
    ) -> URLRequest? {
        var components = URLComponents()
        components.scheme = "http"
        components.host = "127.0.0.1"
        components.port = TunnelLogStore.diagPort
        components.path = path
        components.queryItems = query + [URLQueryItem(name: "token", value: TunnelLogStore.diagToken)]
        guard let url = components.url else { return nil }
        var request = URLRequest(url: url)
        request.timeoutInterval = timeout
        request.httpMethod = method
        return request
    }

    static func get<T: Decodable>(
        _ path: String,
        query: [URLQueryItem] = [],
        timeout: TimeInterval = 3
    ) async -> T? {
        guard let request = makeRequest(path: path, query: query, timeout: timeout) else { return nil }
        guard let (data, response) = try? await URLSession.shared.data(for: request),
              let http = response as? HTTPURLResponse, http.statusCode == 200
        else { return nil }
        return try? JSONDecoder().decode(T.self, from: data)
    }
}

/// Журнал stderr туннеля: расширение PacketTunnelProvider перенаправляет
/// туда stderr процесса (kagi-tunnel-stderr.log в App Group) — туда попадают
/// Go-паники со стеком и маркеры запуска/перезапуска. При старте туннеля
/// журнал ротируется в .old — предыдущий запуск (крах) не затирается.
///
/// Чтение из приложения — двумя путями: файл из App Group (доступна при
/// нормальной подписи), иначе HTTP к диагностическому серверу расширения
/// на 127.0.0.1 (обход для GBox-подписи без App Group; работает, пока VPN
/// активен). sendProviderMessage на GBox не работает — проверено.
enum TunnelLogStore {
    private static let appGroupID = "group.ru.gerrockz.kagi"

    /// Порт диагностического HTTP-сервера расширения — общий с PacketTunnel
    /// (PacketTunnelProvider.diagServerPort). 19777 — редко занятый.
    static let diagPort = 19777

    /// Контейнер App Group (nil — недоступен при текущей подписи, GBox).
    static var appGroupContainer: URL? {
        FileManager.default.containerURL(forSecurityApplicationGroupIdentifier: appGroupID)
    }

    /// Журнал текущего запуска туннеля.
    static var currentURL: URL? {
        appGroupContainer?.appendingPathComponent("kagi-tunnel-stderr.log")
    }

    /// Журнал предыдущего запуска (ротация при старте туннеля).
    static var previousURL: URL? {
        appGroupContainer?.appendingPathComponent("kagi-tunnel-stderr.old.log")
    }

    static func sessionEvents(allowHTTP: Bool) async -> [TunnelSessionEvent]? {
        if let url = appGroupContainer?.appendingPathComponent(TunnelSessionEvent.fileName),
           let data = try? Data(contentsOf: url),
           let result = try? JSONDecoder().decode([TunnelSessionEvent].self, from: data) {
            return result
        }
        guard allowHTTP else { return nil }
        return await DiagHTTP.get("/session-events", timeout: 1)
    }

    /// Токен диагностического сервера: генерируется один раз, хранится в
    /// UserDefaults, при подключении кладётся в providerConfiguration.
    static var diagToken: String {
        if let token = UserDefaults.standard.string(forKey: "diagToken") {
            return token
        }
        let token = UUID().uuidString
        UserDefaults.standard.set(token, forKey: "diagToken")
        return token
    }

    /// Вид журнала: файл в App Group + соответствующий HTTP-путь сервера.
    enum LogKind {
        case current
        case previous

        var url: URL? { self == .current ? currentURL : previousURL }
        var httpPath: String { self == .current ? "/log" : "/log.old" }
    }

    /// Чтение журнала: 1) файл из App Group (если контейнер доступен и файл
    /// есть); 2) HTTP GET к диагностическому серверу расширения (DiagHTTP)
    /// с таймаутом 3с. nil — оба пути не дали данных (VPN не запущен /
    /// журнал пуст по HTTP вернул маркер — заменяем на «Журнал пуст»).
    static func readLog(_ kind: LogKind) async -> String? {
        if let url = kind.url, let text = read(url) {
            return text
        }
        guard let request = DiagHTTP.makeRequest(path: kind.httpPath) else { return nil }
        guard let (data, response) = try? await URLSession.shared.data(for: request),
              let http = response as? HTTPURLResponse, http.statusCode == 200,
              let text = String(data: data, encoding: .utf8)
        else { return nil }
        if text == "(журнал пуст)" {
            return "Журнал пуст"
        }
        return text
    }

    /// Текст файла журнала: последние ~512 КБ (длиннее — обрезаем начало:
    /// важно место падения в хвосте). nil — файл отсутствует или пуст.
    static func read(_ url: URL?) -> String? {
        guard let url, let data = try? Data(contentsOf: url), !data.isEmpty else { return nil }
        let limit = 512 * 1024
        if data.count > limit {
            let tail = data.suffix(limit)
            return "…(начало обрезано)\n" + String(decoding: tail, as: UTF8.self)
        }
        return String(decoding: data, as: UTF8.self)
    }
}
