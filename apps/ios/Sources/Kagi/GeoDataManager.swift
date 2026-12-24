import Foundation
import Combine
import GeoDataShared

/// Менеджер геобаз для UI приложения: тонкая обёртка над общим GeoDataStore
/// (единый код скачивания/проверки sha256 и единый формат manifest.json с
/// расширением PacketTunnel). Каталоги: GeoData/current, GeoData/previous.
@MainActor
final class GeoDataManager: ObservableObject {

    typealias Manifest = GeoDataManifest

    enum State: Equatable {
        case idle
        case downloading(progress: Double)
        case done
        case error(String)
    }

    @Published private(set) var state: State = .idle
    @Published private(set) var current: Manifest?

    private var task: Task<Void, Never>?

    private var baseURL: URL? { GeoDataStore.appGroupBase() }

    var appGroupAvailable: Bool { baseURL != nil }
    var isReady: Bool { baseURL.map { GeoDataStore.isReady($0) } ?? false }

    init() {
        if let base = baseURL {
            GeoDataStore.cleanupStaging(base)
            GeoDataStore.restoreFromPreviousIfNeeded(base)
        }
        loadManifest()
    }

    /// Тихое обновление при открытии настроек: обновляет UI с диска (расширение
    /// могло скачать базы при подключении VPN), затем проверяет возраст.
    func fromSettingsAppear(intervalDays: Int, autoUpdate: Bool = true) {
        loadManifest()
        if case .downloading = state { return }
        if !autoUpdate { return }
        guard let base = baseURL, GeoDataStore.isReady(base) else { return }
        guard !GeoDataStore.isStale(base, days: intervalDays) else {
            refresh(silent: true)
            return
        }
    }

    func refresh(silent: Bool = false) {
        if case .downloading = state { return }
        guard let base = baseURL else {
            if !silent { state = .error(GeoError.noAppGroup.localizedDescription) }
            return
        }
        state = .downloading(progress: 0)
        task = Task { @MainActor [weak self] in
            guard let self else { return }
            do {
                try await GeoDataStore.refresh(base: base)
                self.loadManifest()
                self.state = .done
            } catch is CancellationError {
                self.state = silent ? .idle : .error("Обновление отменено")
            } catch {
                self.loadManifest()
                if silent && self.isReady {
                    self.state = .done
                } else if silent {
                    self.state = .idle
                } else {
                    self.state = .error(error.localizedDescription)
                }
            }
        }
    }

    private func loadManifest() {
        guard let base = baseURL else {
            current = nil
            return
        }
        current = GeoDataStore.loadManifest(base)
    }
}
