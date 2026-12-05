import Foundation
import Combine
import CryptoKit

/// Менеджер геобаз Xray (geoip.dat / geosite.dat).
/// Скачивает актуальные файлы из релизов Loyalsoldier/v2ray-rules-dat,
/// хранит их в App Group (доступно и PacketTunnel-провайдеру).
/// Каталоги: GeoData/current (актуальные), GeoData/staging-<UUID> (скачивание),
/// GeoData/previous (предыдущие current — для отката).
@MainActor
final class GeoDataManager: ObservableObject {

    enum State: Equatable {
        case idle
        case downloading(progress: Double)
        case done
        case error(String)
    }

    /// Метаданные текущего набора (manifest.json в current-каталоге).
    struct Manifest: Codable, Equatable {
        var releaseTag: String
        var publishedAt: String?
        var downloadedAt: Date
        var files: [String: FileMeta]

        struct FileMeta: Codable, Equatable {
            var sha256: String
            var size: Int
        }
    }

    @Published private(set) var state: State = .idle
    /// Метаданные current-каталога (nil — геобазы не загружены)
    @Published private(set) var current: Manifest?

    private let appGroupID = "group.ru.gerrockz.kagi"
    private let releaseAPI = URL(string: "https://api.github.com/repos/Loyalsoldier/v2ray-rules-dat/releases/latest")!
    private let maxFileSize = 30 * 1024 * 1024
    private var task: Task<Void, Never>?

    private var containerURL: URL? {
        FileManager.default.containerURL(forSecurityApplicationGroupIdentifier: appGroupID)
    }
    var appGroupAvailable: Bool { containerURL != nil }
    private var currentURL: URL? {
        containerURL?.appendingPathComponent("GeoData/current")
    }
    private var previousURL: URL? {
        containerURL?.appendingPathComponent("GeoData/previous")
    }
    private func stagingURL() -> URL? {
        containerURL?.appendingPathComponent("GeoData/staging-\(UUID().uuidString)")
    }

    /// Существует ли файл геобазы в current
    func hasCurrent(_ name: String) -> Bool {
        guard let url = currentURL?.appendingPathComponent(name) else { return false }
        return FileManager.default.fileExists(atPath: url.path)
    }

    /// Оба обязательных файла в current
    var isReady: Bool { hasCurrent("geoip.dat") && hasCurrent("geosite.dat") }

    init() {
        // Удаляем все staging-каталоги при инициализации
        cleanupStagingDirectories()
        
        // Восстановление после краха: если current отсутствует или в нём нет обоих .dat,
        // а previous существует и содержит оба .dat — переместить previous в current
        restoreFromPreviousIfNeeded()
        
        loadManifest()
    }

    /// Тихое обновление при открытии настроек: если current старше интервала — refresh.
    func fromSettingsAppear(intervalDays: Int, autoUpdate: Bool = true) {
        if case .downloading = state { return }
        // Если автообновление отключено - не запускаем
        if !autoUpdate { return }
        guard let current,
              let age = Calendar.current.dateComponents([.day], from: current.downloadedAt, to: .now).day,
              age >= intervalDays
        else { return }
        refresh()
    }

    /// Скачивает geoip.dat + geosite.dat (+ .sha256sum) из latest-релиза,
    /// проверяет sha256, атомарно устанавливает в current.
    func refresh(silent: Bool = false) {
        if case .downloading = state { return }
        state = .downloading(progress: 0)
        task = Task {
            do {
                try await downloadAndInstall()
                loadManifest()
                state = .done
            } catch is CancellationError {
                // Для silent режима не меняем состояние на error
                if !silent {
                    state = .error("Обновление отменено")
                } else {
                    state = .idle
                }
            } catch {
                // Для silent режима не показываем ошибку
                if !silent {
                    state = .error(error.localizedDescription)
                } else if isReady {
                    state = .done
                } else {
                    state = .error(error.localizedDescription)
                }
            }
        }
    }

    // MARK: - Private

    private func restoreFromPreviousIfNeeded() {
        guard let current = currentURL, let previous = previousURL else { return }
        
        // Проверяем, нужно ли восстанавливать из previous
        if !FileManager.default.fileExists(atPath: current.path) ||
           !hasCurrent("geoip.dat") ||
           !hasCurrent("geosite.dat") {
            
            // Если previous существует и содержит оба файла
            if FileManager.default.fileExists(atPath: previous.path) &&
               FileManager.default.fileExists(atPath: previous.appendingPathComponent("geoip.dat").path) &&
               FileManager.default.fileExists(atPath: previous.appendingPathComponent("geosite.dat").path) {
                
                // Удаляем неполный current (если есть)
                try? FileManager.default.removeItem(at: current)
                
                // Перемещаем previous в current
                try? FileManager.default.moveItem(at: previous, to: current)
            }
        }
    }

    private struct ReleaseInfo {
        let tag: String
        let publishedAt: String?
        let assets: [Asset]
        
        struct Asset: Codable {
            let name: String
            let browserDownloadURL: String
        }
    }

    private func fetchReleaseInfo() async throws -> ReleaseInfo {
        var req = URLRequest(url: releaseAPI)
        req.setValue("application/vnd.github+json", forHTTPHeaderField: "Accept")
        let (data, response) = try await URLSession.shared.data(for: req)
        guard let http = response as? HTTPURLResponse, http.statusCode == 200 else {
            throw GeoError.badResponse("GitHub API: неверный ответ")
        }
        let obj = try JSONSerialization.jsonObject(with: data) as? [String: Any]
        guard let tag = obj?["tag_name"] as? String else {
            throw GeoError.badResponse("GitHub API: нет tag_name")
        }
        let publishedAt = obj?["published_at"] as? String
        let assetsArray = obj?["assets"] as? [[String: Any]] ?? []
        var assets: [ReleaseInfo.Asset] = []
        for assetDict in assetsArray {
            if let name = assetDict["name"] as? String,
               let url = assetDict["browser_download_url"] as? String {
                assets.append(ReleaseInfo.Asset(name: name, browserDownloadURL: url))
            }
        }
        return ReleaseInfo(tag: tag, publishedAt: publishedAt, assets: assets)
    }

    private func downloadAndInstall() async throws {
        let fm = FileManager.default
        let info = try await fetchReleaseInfo()
        
        // Проверяем наличие нужных ассетов в релизе
        guard let geoipAsset = info.assets.first(where: { $0.name == "geoip.dat" }),
              let geositeAsset = info.assets.first(where: { $0.name == "geosite.dat" }),
              let sumAsset = info.assets.first(where: { $0.name == "geoip.dat.sha256sum" }) else {
            throw GeoError.badResponse("Не найдены необходимые файлы в релизе")
        }

        guard let staging = stagingURL() else {
            throw GeoError.noAppGroup
        }
        try fm.createDirectory(at: staging, withIntermediateDirectories: true)

        var metas: [String: Manifest.FileMeta] = [:]
        
        // Скачиваем geoip.dat и geosite.dat из конкретного релиза
        for name in ["geoip.dat", "geosite.dat"] {
            try Task.checkCancellation()
            try await download(name, into: staging, metas: &metas, releaseInfo: info)
        }

        // Атомарная установка: staging -> current (старый current уходит в previous)
        try Task.checkCancellation()
        guard let current = currentURL, let previous = previousURL else {
            throw GeoError.noAppGroup
        }
        
        // Создаем манифест до перемещения
        let manifest = Manifest(
            releaseTag: info.tag,
            publishedAt: info.publishedAt,
            downloadedAt: Date(),
            files: metas
        )
        let data = try JSONEncoder().encode(manifest)
        try data.write(to: staging.appendingPathComponent("manifest.json"), options: .atomic)
        
        // Удаляем старый previous
        try? fm.removeItem(at: previous)
        
        // Перемещаем текущий в previous, если он существует
        if fm.fileExists(atPath: current.path) {
            try fm.moveItem(at: current, to: previous)
        }
        
        // Создаем директорию для current
        try fm.createDirectory(at: current.deletingLastPathComponent(), withIntermediateDirectories: true)
        
        // Перемещаем staging в current
        try fm.moveItem(at: staging, to: current)
        
        // Удаляем staging после успешного перемещения (безопасно)
        defer { try? fm.removeItem(at: staging) }
    }

    private func download(_ name: String, into staging: URL, metas: inout [String: Manifest.FileMeta], releaseInfo: ReleaseInfo) async throws {
        // Определяем URL файла в зависимости от имени
        let assetURL: String
        switch name {
        case "geoip.dat":
            assetURL = releaseInfo.assets.first(where: { $0.name == "geoip.dat" })?.browserDownloadURL ?? ""
        case "geosite.dat":
            assetURL = releaseInfo.assets.first(where: { $0.name == "geosite.dat" })?.browserDownloadURL ?? ""
        default:
            throw GeoError.badResponse("Неизвестный файл: \(name)")
        }

        guard let url = URL(string: assetURL) else {
            throw GeoError.badResponse("Некорректный URL файла \(name)")
        }
        let fileURL = staging.appendingPathComponent(name)
        let limit = name.hasSuffix(".sha256sum") ? 4096 : maxFileSize

        // Качаем во временный файл (не в память), размер проверяем и по
        // Content-Length, и по факту — до записи в staging
        let (tmpURL, response) = try await URLSession.shared.download(for: URLRequest(url: url))
        guard let http = response as? HTTPURLResponse, http.statusCode == 200 else {
            try? FileManager.default.removeItem(at: tmpURL)
            throw GeoError.badResponse("Скачивание \(name): HTTP \(String(describing: (response as? HTTPURLResponse)?.statusCode))")
        }
        if http.expectedContentLength > limit {
            try? FileManager.default.removeItem(at: tmpURL)
            throw GeoError.tooLarge("\(name) слишком большой: \(http.expectedContentLength) байт")
        }
        let attrs = try? FileManager.default.attributesOfItem(atPath: tmpURL.path)
        let size = (attrs?[.size] as? Int) ?? 0
        if size > limit {
            try? FileManager.default.removeItem(at: tmpURL)
            throw GeoError.tooLarge("\(name) слишком большой: \(size) байт")
        }
        try FileManager.default.moveItem(at: tmpURL, to: fileURL)

        // Хешируем вне MainActor: SHA256 геобаз не должен фризить UI
        let digest: String
        if name == "geoip.dat" {
            digest = try await calculateSHA256Chunked(fileURL)
        } else {
            digest = try await Task.detached {
                let data = try Data(contentsOf: fileURL)
                let sha256 = SHA256.hash(data: data)
                return sha256.map { String(format: "%02x", $0) }.joined()
            }.value
        }

        // Проверяем sha256-сумму из релиза
        let sumURL = releaseInfo.assets.first(where: { $0.name == "\(name).sha256sum" })?.browserDownloadURL ?? ""
        if !sumURL.isEmpty {
            let (sumData, sumResponse) = try await URLSession.shared.data(for: URLRequest(url: URL(string: sumURL)!))
            guard let sumHttp = sumResponse as? HTTPURLResponse, sumHttp.statusCode == 200 else {
                throw GeoError.badResponse("Скачивание \(name).sha256sum: HTTP")
            }

            let expected = String(data: sumData, encoding: .utf8)?
                .split(separator: " ").first.map { String($0) } ?? ""

            guard digest.lowercased() == expected.lowercased() else {
                throw GeoError.shaMismatch("\(name): sha256 не совпадает")
            }
        }

        metas[name] = Manifest.FileMeta(sha256: digest.lowercased(), size: size)
    }

    private func cleanupStagingDirectories() {
        guard let containerURL,
              let items = try? FileManager.default.contentsOfDirectory(
                  at: containerURL.appendingPathComponent("GeoData"),
                  includingPropertiesForKeys: nil)
        else { return }
        for item in items where item.lastPathComponent.hasPrefix("staging-") {
            try? FileManager.default.removeItem(at: item)
        }
    }

    private func loadManifest() {
        guard let url = currentURL?.appendingPathComponent("manifest.json"),
              FileManager.default.fileExists(atPath: url.path),
              let data = try? Data(contentsOf: url),
              let m = try? JSONDecoder().decode(Manifest.self, from: data)
        else {
            current = nil
            return
        }
        current = m
    }

    /// SHA256 файла чанками по 1 МБ (не загружая файл целиком в память)
    nonisolated private func calculateSHA256Chunked(_ url: URL) async throws -> String {
        let handle = try FileHandle(forReadingFrom: url)
        defer { try? handle.close() }
        var hasher = SHA256()
        while true {
            try Task.checkCancellation()
            let chunk = try handle.read(upToCount: 1024 * 1024) ?? Data()
            if chunk.isEmpty { break }
            hasher.update(data: chunk)
        }
        return hasher.finalize().map { String(format: "%02x", $0) }.joined()
    }
}

enum GeoError: LocalizedError {
    case badResponse(String)
    case noAppGroup
    case tooLarge(String)
    case shaMismatch(String)

    var errorDescription: String? {
        switch self {
        case .badResponse(let msg): return msg
        case .noAppGroup: return "App Group недоступна"
        case .tooLarge(let msg): return msg
        case .shaMismatch(let msg): return msg
        }
    }
}


