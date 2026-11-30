import Foundation
import CryptoKit

enum GeoDataStore {
    // Resolve base URL for geo data storage
    static func resolveBase() -> URL? {
        let groupID = "group.ru.gerrockz.kagi"
        if let container = FileManager.default.containerURL(forSecurityApplicationGroupIdentifier: groupID) {
            let base = container.appendingPathComponent("GeoData")
            try? FileManager.default.createDirectory(at: base, withIntermediateDirectories: true, attributes: nil)
            return base
        }
        // fallback to Application Support
        if let appSupport = FileManager.default.urls(for: .applicationSupportDirectory, in: .userDomainMask).first {
            let kagiFolder = appSupport.appendingPathComponent("Kagi")
            try? FileManager.default.createDirectory(at: kagiFolder, withIntermediateDirectories: true, attributes: nil)
            let base = kagiFolder.appendingPathComponent("GeoData")
            try? FileManager.default.createDirectory(at: base, withIntermediateDirectories: true, attributes: nil)
            return base
        }
        return nil
    }

    static func currentDir(_ base: URL) -> URL {
        return base.appendingPathComponent("current")
    }

    static func isReady(_ base: URL) -> Bool {
        let cur = currentDir(base)
        let geoip = cur.appendingPathComponent("geoip.dat")
        let geosite = cur.appendingPathComponent("geosite.dat")
        return FileManager.default.fileExists(atPath: geoip.path) && FileManager.default.fileExists(atPath: geosite.path)
    }

    static func isStale(_ base: URL, days: Int = 7) -> Bool {
        let cur = currentDir(base)
        let geoip = cur.appendingPathComponent("geoip.dat")
        guard FileManager.default.fileExists(atPath: geoip.path) else { return true }
        if let attrs = try? FileManager.default.attributesOfItem(atPath: geoip.path), let mod = attrs[.modificationDate] as? Date {
            return Date().timeIntervalSince(mod) > TimeInterval(days * 24 * 60 * 60)
        }
        return true
    }

    static func configNeedsGeoData(_ json: String) -> Bool {
        return json.contains("geosite:") || json.contains("geoip:")
    }

    static func ensure(_ base: URL, needed: Bool) async throws -> URL {
        if !needed { return currentDir(base) }
        if isReady(base) && !isStale(base) { return currentDir(base) }
        do {
            try await downloadAndInstall(base)
            return currentDir(base)
        } catch {
            if isReady(base) { return currentDir(base) }
            throw error
        }
    }

    private static func downloadAndInstall(_ base: URL) async throws {
        // Fetch release info
        guard let url = URL(string: "https://api.github.com/repos/Loyalsoldier/v2ray-rules-dat/releases/latest") else { throw GeoStoreError.badResponse("invalid URL") }
        let (data, response) = try await URLSession.shared.data(from: url)
        guard let http = response as? HTTPURLResponse, http.statusCode == 200 else { throw GeoStoreError.badResponse("HTTP \( (response as? HTTPURLResponse)?.statusCode ?? 0)") }
        guard let json = try? JSONSerialization.jsonObject(with: data) as? [String:Any] else { throw GeoStoreError.badResponse("invalid JSON") }
        guard let tag = json["tag_name"] as? String else { throw GeoStoreError.badResponse("no tag") }
        guard let assets = json["assets"] as? [[String:Any]] else { throw GeoStoreError.badResponse("no assets") }
        let names = ["geoip.dat", "geosite.dat"]
        let staging = base.appendingPathComponent("staging-\(UUID().uuidString)")
        try? FileManager.default.createDirectory(at: staging, withIntermediateDirectories: true, attributes: nil)
        defer { try? FileManager.default.removeItem(at: staging) }
        for name in names {
            guard let asset = assets.first(where: { ($0["name"] as? String) == name }),
                  let urlString = asset["browser_download_url"] as? String,
                  let fileURL = URL(string: urlString)
            else { throw GeoStoreError.badResponse("нет ассета \(name)") }
            let (tmp, res) = try await URLSession.shared.download(from: fileURL)
            guard let h = res as? HTTPURLResponse else { throw GeoStoreError.badResponse("no HTTP response") }
            guard h.statusCode == 200 else { throw GeoStoreError.badResponse("download HTTP \(h.statusCode)") }
            let fileData = try Data(contentsOf: tmp)
            if fileData.count > 30 * 1024 * 1024 { throw GeoStoreError.tooLarge("\(name) exceeds 30MB") }
            let hash = SHA256.hash(data: fileData).compactMap { String(format: "%02x", $0) }.joined().lowercased()
            // Verify sha256 against the published .sha256sum asset
            let shaName = "\(name).sha256sum"
            guard let shaAsset = assets.first(where: { ($0["name"] as? String) == shaName }),
                  let shaUrlString = shaAsset["browser_download_url"] as? String,
                  let shaFileURL = URL(string: shaUrlString)
            else { throw GeoStoreError.badResponse("нет sha256sum для \(name)") }
            let (shaData, shaRes) = try await URLSession.shared.data(from: shaFileURL)
            guard let shaHttp = shaRes as? HTTPURLResponse, shaHttp.statusCode == 200 else {
                throw GeoStoreError.badResponse("sha256sum HTTP для \(name)")
            }
            guard shaData.count <= 4096 else { throw GeoStoreError.badResponse("sha256sum слишком большой для \(name)") }
            guard let shaText = String(data: shaData, encoding: .utf8),
                  let expected = shaText.split(whereSeparator: \.isWhitespace).first?.lowercased()
            else { throw GeoStoreError.badResponse("не удалось прочитать sha256sum для \(name)") }
            if expected != hash { throw GeoStoreError.shaMismatch("\(name) sha mismatch") }
            let dest = staging.appendingPathComponent(name)
            try? FileManager.default.removeItem(at: dest)
            try FileManager.default.moveItem(at: tmp, to: dest)
        }
        guard FileManager.default.fileExists(atPath: staging.appendingPathComponent("geoip.dat").path),
              FileManager.default.fileExists(atPath: staging.appendingPathComponent("geosite.dat").path)
        else { throw GeoStoreError.badResponse("не все файлы скачаны") }
        // manifest
        let manifest: [String:Any] = ["releaseTag": tag, "downloadedAt": Date().timeIntervalSince1970]
        let manifestData = try JSONSerialization.data(withJSONObject: manifest, options: [])
        let manifestURL = staging.appendingPathComponent("manifest.json")
        try manifestData.write(to: manifestURL)
        // rotate
        let previous = base.appendingPathComponent("previous")
        let current = currentDir(base)
        try? FileManager.default.removeItem(at: previous)
        if FileManager.default.fileExists(atPath: current.path) { try? FileManager.default.moveItem(at: current, to: previous) }
        try FileManager.default.moveItem(at: staging, to: current)
    }

    struct GeoStoreError: LocalizedError {
        let message: String
        var errorDescription: String? { message }
        static func badResponse(_ msg: String) -> GeoStoreError { GeoStoreError(message: "badResponse: \(msg)") }
        static func tooLarge(_ msg: String) -> GeoStoreError { GeoStoreError(message: "tooLarge: \(msg)") }
        static func shaMismatch(_ msg: String) -> GeoStoreError { GeoStoreError(message: "shaMismatch: \(msg)") }
        static func noBase(_ msg: String) -> GeoStoreError { GeoStoreError(message: "noBase: \(msg)") }
    }
}
