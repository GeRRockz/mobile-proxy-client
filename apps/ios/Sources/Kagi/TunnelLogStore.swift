import Foundation

/// Журнал stderr туннеля: расширение PacketTunnelProvider перенаправляет
/// туда stderr процесса (kagi-tunnel-stderr.log в App Group) — туда попадают
/// Go-паники со стеком и маркеры запуска/перезапуска. Приложение читает
/// журнал для диагностики падений Network Extension (os_log с GBox-подписью
/// недоступен). При старте туннеля журнал ротируется в .old — предыдущий
/// запуск (крах) не затирается.
enum TunnelLogStore {
    private static let appGroupID = "group.ru.gerrockz.kagi"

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

    /// Текст журнала: последние ~64 КБ (длиннее — обрезаем начало: важно
    /// место падения в хвосте). nil — файл отсутствует или пуст.
    static func read(_ url: URL?) -> String? {
        guard let url, let data = try? Data(contentsOf: url), !data.isEmpty else { return nil }
        let limit = 64 * 1024
        if data.count > limit {
            let tail = data.suffix(limit)
            return "…(начало обрезано)\n" + String(decoding: tail, as: UTF8.self)
        }
        return String(decoding: data, as: UTF8.self)
    }
}
