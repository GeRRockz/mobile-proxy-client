import Foundation
#if canImport(FoundationNetworking)
import FoundationNetworking
#endif
#if canImport(CryptoKit)
import CryptoKit
#endif
#if canImport(Darwin)
import Darwin
#endif

public struct GeoDataManifest: Codable, Equatable, Sendable {
    public var releaseTag: String
    public var publishedAt: String?
    public var downloadedAt: Date
    public var files: [String: FileMeta]

    public struct FileMeta: Codable, Equatable, Sendable {
        public var sha256: String
        public var size: Int

        public init(sha256: String, size: Int) {
            self.sha256 = sha256
            self.size = size
        }
    }

    public init(releaseTag: String, publishedAt: String?, downloadedAt: Date, files: [String: FileMeta]) {
        self.releaseTag = releaseTag
        self.publishedAt = publishedAt
        self.downloadedAt = downloadedAt
        self.files = files
    }

    private enum CodingKeys: String, CodingKey {
        case releaseTag
        case publishedAt
        case downloadedAt
        case files
    }

    public init(from decoder: Decoder) throws {
        let c = try decoder.container(keyedBy: CodingKeys.self)
        releaseTag = try c.decodeIfPresent(String.self, forKey: .releaseTag) ?? ""
        publishedAt = try c.decodeIfPresent(String.self, forKey: .publishedAt)
        files = try c.decodeIfPresent([String: FileMeta].self, forKey: .files) ?? [:]

        // Совместимость со старыми manifest.json:
        // - старый GeoDataStore писал seconds since 1970 (~1.7e9);
        // - старый GeoDataManager писал JSONEncoder default (seconds since 2001, ~8e8).
        if let ts = try? c.decode(Double.self, forKey: .downloadedAt), ts > 0 {
            if ts >= 1_200_000_000 {
                downloadedAt = Date(timeIntervalSince1970: ts)
            } else {
                downloadedAt = Date(timeIntervalSinceReferenceDate: ts)
            }
        } else if let s = try? c.decode(String.self, forKey: .downloadedAt),
                  let d = ISO8601DateFormatter().date(from: s) {
            downloadedAt = d
        } else {
            downloadedAt = Date(timeIntervalSince1970: 0)
        }
    }

    public func encode(to encoder: Encoder) throws {
        var c = encoder.container(keyedBy: CodingKeys.self)
        try c.encode(releaseTag, forKey: .releaseTag)
        try c.encodeIfPresent(publishedAt, forKey: .publishedAt)
        try c.encode(downloadedAt.timeIntervalSince1970, forKey: .downloadedAt)
        try c.encode(files, forKey: .files)
    }
}

public enum GeoError: LocalizedError {
    case badResponse(String)
    case noAppGroup
    case tooLarge(String)
    case shaMismatch(String)

    public var errorDescription: String? {
        switch self {
        case .badResponse(let msg): return msg
        case .noAppGroup: return "App Group недоступна"
        case .tooLarge(let msg): return msg
        case .shaMismatch(let msg): return msg
        }
    }
}

/// Единая точка скачивания, проверки sha256, атомарной установки и чтения
/// метаданных геобаз. Используется и приложением (GeoDataManager), и
/// расширением PacketTunnel — один формат manifest.json и общий flock.
public enum GeoDataStore {
    public static let appGroupID = "group.ru.gerrockz.kagi"
    private static let releaseAPI = URL(string: "https://api.github.com/repos/Loyalsoldier/v2ray-rules-dat/releases/latest")!
    private static let maxFileSize = 30 * 1024 * 1024

    /// Каталог GeoData внутри App Group (общий для приложения и расширения).
    public static func appGroupBase() -> URL? {
        #if canImport(Darwin)
        guard let container = FileManager.default.containerURL(forSecurityApplicationGroupIdentifier: appGroupID) else {
            return nil
        }
        return makeBaseDir(container.appendingPathComponent("GeoData"))
        #else
        return nil
        #endif
    }

    /// App Group GeoData, а при её отсутствии — локальный Application Support
    /// текущего процесса (fallback расширения при подписи без App Group).
    public static func resolveBase() -> URL? {
        if let appGroup = appGroupBase() {
            return appGroup
        }
        if let appSupport = FileManager.default.urls(for: .applicationSupportDirectory, in: .userDomainMask).first {
            return makeBaseDir(appSupport.appendingPathComponent("Kagi/GeoData"))
        }
        return nil
    }

    private static func makeBaseDir(_ url: URL) -> URL? {
        do {
            try FileManager.default.createDirectory(at: url, withIntermediateDirectories: true, attributes: nil)
            return url
        } catch {
            return nil
        }
    }

    public static func currentDir(_ base: URL) -> URL {
        base.appendingPathComponent("current")
    }

    public static func hasCurrent(_ base: URL, _ name: String) -> Bool {
        FileManager.default.fileExists(atPath: currentDir(base).appendingPathComponent(name).path)
    }

    public static func isReady(_ base: URL) -> Bool {
        hasCurrent(base, "geoip.dat") && hasCurrent(base, "geosite.dat")
    }

    public static func loadManifest(_ base: URL) -> GeoDataManifest? {
        let url = currentDir(base).appendingPathComponent("manifest.json")
        guard let data = try? Data(contentsOf: url) else { return nil }
        return try? JSONDecoder().decode(GeoDataManifest.self, from: data)
    }

    public static func isStale(_ base: URL, days: Int = 7) -> Bool {
        guard isReady(base) else { return true }
        let now = Date()
        if let downloadedAt = loadManifest(base)?.downloadedAt,
           downloadedAt.timeIntervalSince1970 > 86400 {
            // Манифест из будущего (битые часы/старый формат) не считаем свежим.
            if downloadedAt.timeIntervalSince(now) > 3600 {
                return true
            }
            return now.timeIntervalSince(downloadedAt) > TimeInterval(days) * 86_400
        }
        let geoip = currentDir(base).appendingPathComponent("geoip.dat")
        if let attrs = try? FileManager.default.attributesOfItem(atPath: geoip.path),
           let mod = attrs[.modificationDate] as? Date {
            return now.timeIntervalSince(mod) > TimeInterval(days) * 86_400
        }
        return true
    }

    public static func configNeedsGeoData(_ json: String) -> Bool {
        json.contains("geosite:") || json.contains("geoip:")
    }

    public static func ensure(_ base: URL, needed: Bool, maxAgeDays: Int = 7, autoUpdate: Bool = true) async throws -> URL {
        if !needed { return currentDir(base) }
        restoreFromPreviousIfNeeded(base)
        if isReady(base) && (!autoUpdate || !isStale(base, days: maxAgeDays)) { return currentDir(base) }
        do {
            try await downloadAndInstall(base)
            return currentDir(base)
        } catch {
            if isReady(base) { return currentDir(base) }
            throw error
        }
    }

    public static func restoreFromPreviousIfNeeded(_ base: URL) {
        try? withExclusiveLock(base: base) {
            let current = base.appendingPathComponent("current")
            let previous = base.appendingPathComponent("previous")
            let fm = FileManager.default
            if !fm.fileExists(atPath: current.path) || !isReady(base) {
                if fm.fileExists(atPath: previous.appendingPathComponent("geoip.dat").path) &&
                    fm.fileExists(atPath: previous.appendingPathComponent("geosite.dat").path) {
                    try? fm.removeItem(at: current)
                    try? fm.moveItem(at: previous, to: current)
                }
            }
        }
    }

    public static func cleanupStaging(_ base: URL) {
        #if canImport(Darwin)
        let fm = FileManager.default
        try? withExclusiveLock(base: base) {
            let items = try fm.contentsOfDirectory(at: base, includingPropertiesForKeys: nil)
            for item in items where item.lastPathComponent.hasPrefix("staging-") {
                let fd = open(item.path, O_RDONLY | O_DIRECTORY)
                guard fd >= 0 else { continue }
                defer { close(fd) }
                if flock(fd, LOCK_EX | LOCK_NB) == 0 {
                    try? fm.removeItem(at: item)
                }
            }
        }
        #endif
    }

    public static func refresh(base: URL) async throws {
        restoreFromPreviousIfNeeded(base)
        try await downloadAndInstall(base)
    }

    // MARK: - Private

    private struct ReleaseInfo {
        let tag: String
        let publishedAt: String?
        let assets: [Asset]

        struct Asset {
            let name: String
            let browserDownloadURL: String
        }
    }

    private static func fetchReleaseInfo() async throws -> ReleaseInfo {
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
        for dict in assetsArray {
            if let name = dict["name"] as? String,
               let url = dict["browser_download_url"] as? String {
                assets.append(ReleaseInfo.Asset(name: name, browserDownloadURL: url))
            }
        }
        return ReleaseInfo(tag: tag, publishedAt: publishedAt, assets: assets)
    }

    private static func downloadAndInstall(_ base: URL) async throws {
        let fm = FileManager.default
        let info = try await fetchReleaseInfo()

        for name in ["geoip.dat", "geosite.dat", "geoip.dat.sha256sum", "geosite.dat.sha256sum"] {
            if !info.assets.contains(where: { $0.name == name }) {
                throw GeoError.badResponse("В релизе нет \(name)")
            }
        }

        let staging = base.appendingPathComponent("staging-\(UUID().uuidString)")
        #if canImport(Darwin)
        // Ротация не блокируется на время загрузки, но cleanup не удалит живой staging.
        let stagingFD: Int32 = try withExclusiveLock(base: base) {
            try fm.createDirectory(at: staging, withIntermediateDirectories: true)
            let fd = open(staging.path, O_RDONLY | O_DIRECTORY)
            if fd >= 0, flock(fd, LOCK_EX | LOCK_NB) == 0 { return fd }
            let error = POSIXError(POSIXErrorCode(rawValue: errno) ?? .EIO)
            if fd >= 0 { close(fd) }
            try? fm.removeItem(at: staging)
            throw error
        }
        defer { close(stagingFD) }
        #else
        try fm.createDirectory(at: staging, withIntermediateDirectories: true)
        #endif
        defer { try? fm.removeItem(at: staging) }

        var metas: [String: GeoDataManifest.FileMeta] = [:]
        for name in ["geoip.dat", "geosite.dat"] {
            try Task.checkCancellation()
            try await downloadFile(name, into: staging, metas: &metas, releaseInfo: info)
        }

        let manifest = GeoDataManifest(
            releaseTag: info.tag,
            publishedAt: info.publishedAt,
            downloadedAt: Date(),
            files: metas
        )
        let manifestData = try JSONEncoder().encode(manifest)
        try manifestData.write(to: staging.appendingPathComponent("manifest.json"), options: .atomic)

        // Сеть заняла время — блокировку держим только на атомарную ротацию.
        try withExclusiveLock(base: base) {
            let current = base.appendingPathComponent("current")
            let previous = base.appendingPathComponent("previous")

            // Если параллельный процесс уже установил ровно этот же релиз — не крутим каталоги.
            if let existing = loadManifest(base),
               existing.releaseTag == manifest.releaseTag,
               existing.files["geoip.dat"]?.sha256 == metas["geoip.dat"]?.sha256,
               existing.files["geosite.dat"]?.sha256 == metas["geosite.dat"]?.sha256 {
                return
            }

            try? fm.removeItem(at: previous)
            let hadCurrent = fm.fileExists(atPath: current.path)
            if hadCurrent {
                try fm.moveItem(at: current, to: previous)
            }
            do {
                try fm.moveItem(at: staging, to: current)
            } catch {
                if hadCurrent, !fm.fileExists(atPath: current.path) {
                    try? fm.moveItem(at: previous, to: current)
                }
                throw error
            }
        }
    }

    private static func downloadFile(
        _ name: String,
        into staging: URL,
        metas: inout [String: GeoDataManifest.FileMeta],
        releaseInfo: ReleaseInfo
    ) async throws {
        guard let assetURL = releaseInfo.assets.first(where: { $0.name == name })?.browserDownloadURL,
              let url = URL(string: assetURL) else {
            throw GeoError.badResponse("Некорректный URL файла \(name)")
        }
        let fileURL = staging.appendingPathComponent(name)
        let limit = maxFileSize

        let (tmpURL, response) = try await URLSession.shared.download(for: URLRequest(url: url))
        guard let http = response as? HTTPURLResponse, http.statusCode == 200 else {
            try? FileManager.default.removeItem(at: tmpURL)
            throw GeoError.badResponse("Скачивание \(name): HTTP \((response as? HTTPURLResponse)?.statusCode ?? 0)")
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

        let digest = try await sha256Hex(fileURL)

        guard let sumURL = releaseInfo.assets.first(where: { $0.name == "\(name).sha256sum" })?.browserDownloadURL,
              let sumParsedURL = URL(string: sumURL) else {
            throw GeoError.badResponse("Некорректный URL суммы для \(name)")
        }
        let (sumData, sumResponse) = try await URLSession.shared.data(for: URLRequest(url: sumParsedURL))
        guard let sumHttp = sumResponse as? HTTPURLResponse, sumHttp.statusCode == 200, sumData.count <= 4096 else {
            throw GeoError.badResponse("Скачивание \(name).sha256sum: ошибка")
        }
        let expected = String(data: sumData, encoding: .utf8)?
            .split(whereSeparator: \.isWhitespace).first.map { String($0) } ?? ""

        guard digest.lowercased() == expected.lowercased(), !expected.isEmpty else {
            throw GeoError.shaMismatch("\(name): sha256 не совпадает")
        }

        metas[name] = GeoDataManifest.FileMeta(sha256: digest.lowercased(), size: size)
    }

    private static func sha256Hex(_ url: URL) async throws -> String {
        try await Task.detached(priority: .utility) {
            let data = try Data(contentsOf: url)
            return SHA256.hash(data: data).map { String(format: "%02x", $0) }.joined()
        }.value
    }

    private static func withExclusiveLock<T>(base: URL, _ body: () throws -> T) throws -> T {
        try FileManager.default.createDirectory(at: base, withIntermediateDirectories: true)
        let lockURL = base.appendingPathComponent(".install.lock")
        if !FileManager.default.fileExists(atPath: lockURL.path) {
            _ = FileManager.default.createFile(atPath: lockURL.path, contents: nil)
        }
        let handle = try FileHandle(forUpdating: lockURL)
        defer { try? handle.close() }
        #if canImport(Darwin)
        guard flock(handle.fileDescriptor, LOCK_EX) == 0 else {
            throw POSIXError(POSIXErrorCode(rawValue: errno) ?? .EIO)
        }
        defer { flock(handle.fileDescriptor, LOCK_UN) }
        #endif
        return try body()
    }
}
