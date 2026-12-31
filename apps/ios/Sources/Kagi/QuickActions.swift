import NetworkExtension
import UIKit

// MARK: - Quick Actions (меню долгого нажатия на иконку приложения)

/// Типы quick actions из updateShortcutItems.
enum QuickAction: Equatable {
    case connectVPN
    case disconnectVPN
    case reconnect
    case selectServer
    case refreshSubs

    init?(_ item: UIApplicationShortcutItem) {
        switch item.type {
        case "ru.gerrockz.kagi.connectVPN": self = .connectVPN
        case "ru.gerrockz.kagi.disconnectVPN": self = .disconnectVPN
        case "ru.gerrockz.kagi.toggleVPN":
            self = item.localizedTitle == "Отключить VPN" ? .disconnectVPN : .connectVPN
        case "ru.gerrockz.kagi.reconnect": self = .reconnect
        case "ru.gerrockz.kagi.selectServer": self = .selectServer
        case "ru.gerrockz.kagi.refreshSubs": self = .refreshSubs
        default: return nil
        }
    }
}

/// Доставка quick action во вью. Событие может прийти ДО создания
/// VM/RootView (холодный старт из AppDelegate) — делегаты кладут действие
/// в роутер, RootView забирает его, когда готов. consume() очищает
/// накопленное, поэтому повторная подписка (onAppear + onChange) не
/// выполняет действие дважды.
@MainActor
final class QuickActionRouter: ObservableObject {
    static let shared = QuickActionRouter()

    @Published private(set) var pending: QuickAction?

    func dispatch(_ action: QuickAction) {
        pending = action
    }

    /// Забрать и очистить накопленное действие (однократное выполнение)
    func consume() -> QuickAction? {
        defer { pending = nil }
        return pending
    }
}

/// Пересборка UIApplication.shared.shortcutItems: заголовок и иконка
/// первого пункта зависят от статуса VPN.
@MainActor
enum QuickActions {
    /// Туннель включён или подключается/восстанавливается — пункт меню
    /// должен предлагать отключение
    static func isOn(_ status: NEVPNStatus) -> Bool {
        status == .connected || status == .connecting || status == .reasserting
    }

    static func updateShortcutItems(for status: NEVPNStatus) {
        let on = isOn(status)
        UIApplication.shared.shortcutItems = [
            UIApplicationShortcutItem(
                type: on ? "ru.gerrockz.kagi.disconnectVPN" : "ru.gerrockz.kagi.connectVPN",
                localizedTitle: on ? "Отключить VPN" : "Подключить VPN",
                localizedSubtitle: nil,
                icon: UIApplicationShortcutIcon(
                    systemImageName: on ? "stop.fill" : "play.fill"
                ),
                userInfo: nil
            ),
            UIApplicationShortcutItem(
                type: "ru.gerrockz.kagi.reconnect",
                localizedTitle: "Переподключить",
                localizedSubtitle: nil,
                icon: UIApplicationShortcutIcon(systemImageName: "arrow.triangle.2.circlepath"),
                userInfo: nil
            ),
            UIApplicationShortcutItem(
                type: "ru.gerrockz.kagi.selectServer",
                localizedTitle: "Выбрать сервер",
                localizedSubtitle: nil,
                icon: UIApplicationShortcutIcon(systemImageName: "server.rack"),
                userInfo: nil
            ),
            UIApplicationShortcutItem(
                type: "ru.gerrockz.kagi.refreshSubs",
                localizedTitle: "Обновить подписки",
                localizedSubtitle: nil,
                icon: UIApplicationShortcutIcon(systemImageName: "arrow.clockwise"),
                userInfo: nil
            ),
        ]
    }
}

// MARK: - Делегаты приложения и сцены

/// AppDelegate ради quick actions: перехват холодного старта и подключение
/// QuickActionSceneDelegate к сцене (тёплые нажатия). Окно создаёт сам
/// SwiftUI (WindowGroup) — scene(_:willConnectTo:) не реализуем, чтобы не
/// сломать запуск.
final class AppDelegate: NSObject, UIApplicationDelegate {
    func application(
        _ application: UIApplication,
        didFinishLaunchingWithOptions launchOptions: [UIApplication.LaunchOptionsKey: Any]? = nil
    ) -> Bool {
        // Холодный старт по quick action: в scene-приложениях пункт приходит
        // через configurationForConnecting (ниже), этот путь — легаси,
        // при scenes launchOptions пуст
        if let item = launchOptions?[.shortcutItem] as? UIApplicationShortcutItem,
           let action = QuickAction(item) {
            QuickActionRouter.shared.dispatch(action)
        }
        return true
    }

    func application(
        _ application: UIApplication,
        configurationForConnecting connectingSceneSession: UISceneSession,
        options: UIScene.ConnectionOptions
    ) -> UISceneConfiguration {
        // Холодный старт по quick action: пункт доступен в опциях сцены
        if let item = options.shortcutItem, let action = QuickAction(item) {
            QuickActionRouter.shared.dispatch(action)
        }
        let config = UISceneConfiguration(
            name: nil, sessionRole: connectingSceneSession.role
        )
        config.delegateClass = QuickActionSceneDelegate.self
        return config
    }
}

/// SceneDelegate только для quick actions тёплого старта/фона. Окно и
/// контент создаёт SwiftUI — методы создания окна не реализуем.
final class QuickActionSceneDelegate: UIResponder, UIWindowSceneDelegate {
    func windowScene(
        _ windowScene: UIWindowScene,
        performActionFor shortcutItem: UIApplicationShortcutItem,
        completionHandler: @escaping (Bool) -> Void
    ) {
        if let action = QuickAction(shortcutItem) {
            QuickActionRouter.shared.dispatch(action)
        }
        completionHandler(true)
    }
}
