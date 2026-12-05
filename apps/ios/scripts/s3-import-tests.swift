// Тесты валидации/детекции fedarisha (S3) из ShareLinkParser.swift.
// Компилируются на Linux вместе с ShareLinkParser.swift (чистый Foundation)
// скриптом scripts/test-s3-import.sh; тестируемая логика живёт в
// ShareLinkParser, App.swift (protocolName/бейдж) сюда не входит — он
// тянет SwiftUI. Секреты в тестах — плейсхолдеры, НЕ настоящие ключи.
//
// swiftc -parse-as-library apps/ios/Sources/Kagi/ShareLinkParser.swift \
//   apps/ios/scripts/s3-import-tests.swift -o <bin> && <bin>

import Foundation

@main
struct S3ImportTests {
    static var failures = 0
    static var passed = 0

    /// Конфиг fedarisha (формат reference-клиента) с плейсхолдерами ключей.
    static let validFedConfig: [String: Any] = [
        "log": ["loglevel": "info"],
        "inbounds": [[
            "tag": "socks-in", "listen": "127.0.0.1", "port": 10808,
            "protocol": "socks", "settings": ["auth": "noauth", "udp": true],
        ]],
        "outbounds": [
            [
                "tag": "proxy", "protocol": "fedarisha",
                "settings": [
                    "storage": [
                        "type": "s3", "bucket": "B",
                        "endpoint": "https://s3.ru1.storage.beget.cloud",
                        "region": "ru1", "prefix": "fedarisha/4/",
                        "sessionsDir": "sessions",
                        "accessKey": "AK-placeholder",
                        "secretKey": "SK-placeholder",
                    ],
                    "tuning": [
                        "idleTimeoutSec": 300, "pollIntervalMs": 100,
                        "writeIntervalMs": 20, "maxFileSizeBytes": 2_097_152,
                    ],
                ],
            ],
            ["tag": "direct", "protocol": "freedom", "settings": [:]],
        ],
    ]

    static func jsonString(_ obj: Any) -> String {
        let data = try! JSONSerialization.data(withJSONObject: obj)
        return String(data: data, encoding: .utf8)!
    }

    /// Конфиг fedarisha без одного поля storage (или с заменой поля).
    static func fedConfig(without field: String, type: String? = nil) -> [String: Any] {
        var config = validFedConfig
        var outbounds = config["outbounds"] as! [[String: Any]]
        var outbound = outbounds[0]
        var settings = outbound["settings"] as! [String: Any]
        var storage = settings["storage"] as! [String: Any]
        if let type { storage["type"] = type } else { storage.removeValue(forKey: field) }
        settings["storage"] = storage
        outbound["settings"] = settings
        outbounds[0] = outbound
        config["outbounds"] = outbounds
        return config
    }

    static func expect(_ condition: Bool, _ name: String) {
        if condition {
            passed += 1
            print("ok: \(name)")
        } else {
            failures += 1
            print("FAIL: \(name)")
        }
    }

    static func expectEqual(_ actual: String?, _ expected: String?, _ name: String) {
        expect(actual == expected, "\(name) (получено: \(actual ?? "nil"), ожидалось: \(expected ?? "nil"))")
    }

    static func main() {
        // Валидный конфиг принимается (обе сигнатуры: словарь и строка)
        expect(ShareLinkParser.validateFedarishaConfig(validFedConfig) == nil,
               "валидный fedarisha JSON проходит валидацию (словарь)")
        let validJSON = jsonString(validFedConfig)
        expect(ShareLinkParser.validateFedarishaConfig(validJSON) == nil,
               "валидный fedarisha JSON проходит валидацию (строка)")

        // Каждое отсутствующее обязательное поле даёт ошибку с его именем
        for field in ["bucket", "endpoint", "accessKey", "secretKey", "type"] {
            let error = ShareLinkParser.validateFedarishaConfig(fedConfig(without: field))
            expect(error != nil, "отсутствие \(field) даёт ошибку")
            expect(error?.contains("storage.\(field)") == true,
                   "ошибка про \(field) называет поле (получено: \(error ?? "nil"))")
        }

        // storage.type != "s3" — ошибка
        let gcs = ShareLinkParser.validateFedarishaConfig(fedConfig(without: "", type: "gcs"))
        expect(gcs != nil && gcs?.contains("s3") == true,
               "storage.type \"gcs\" отклоняется (получено: \(gcs ?? "nil"))")

        // storage.type в верхнем регистре отклоняется (строгое сравнение "s3",
        // без lowercased/trim)
        let upperType = ShareLinkParser.validateFedarishaConfig(fedConfig(without: "", type: "S3"))
        expect(upperType != nil && upperType?.contains("s3") == true,
               "storage.type \"S3\" отклоняется (получено: \(upperType ?? "nil"))")

        // Секция storage отсутствует целиком
        var noStorage = validFedConfig
        var outbounds = noStorage["outbounds"] as! [[String: Any]]
        var settings = outbounds[0]["settings"] as! [String: Any]
        settings.removeValue(forKey: "storage")
        outbounds[0]["settings"] = settings
        noStorage["outbounds"] = outbounds
        let noStorageError = ShareLinkParser.validateFedarishaConfig(noStorage)
        expect(noStorageError != nil && noStorageError?.contains("settings.storage") == true,
               "отсутствие settings.storage даёт ошибку (получено: \(noStorageError ?? "nil"))")

        // Значения ключей не попадают в тексты ошибок
        let leakCases: [(String, [String: Any])] = [
            ("no bucket", fedConfig(without: "bucket")),
            ("no accessKey", fedConfig(without: "accessKey")),
            ("bad type", fedConfig(without: "", type: "gcs")),
        ]
        for (name, config) in leakCases {
            let error = ShareLinkParser.validateFedarishaConfig(config) ?? ""
            expect(!error.contains("AK-placeholder") && !error.contains("SK-placeholder"),
                   "ключи не утекают в текст ошибки (\(name))")
        }

        // Конфиг без fedarisha: валидация не применяется (nil, не ошибка)
        let vlessConfig: [String: Any] = [
            "remarks": "обычный сервер",
            "outbounds": [[
                "tag": "proxy", "protocol": "vless",
                "settings": ["vnext": []],
            ]],
        ]
        expect(ShareLinkParser.validateFedarishaConfig(vlessConfig) == nil,
               "конфиг без fedarisha не проходит fedarisha-валидацию (nil)")

        // Детекция бейджа "s3": структурная, remarks с "fedarisha" не считается
        expectEqual(ShareLinkParser.fedarishaBadgeProtocol(validJSON), "s3",
                    "fedarisha-конфиг детектируется как \"s3\"")

        let remarksOnly: [String: Any] = [
            "remarks": "fedarisha тестовый сервер",
            "outbounds": [[
                "tag": "proxy", "protocol": "vless",
                "settings": ["vnext": []],
            ]],
        ]
        expect(ShareLinkParser.fedarishaBadgeProtocol(jsonString(remarksOnly)) == nil,
               "\"fedarisha\" в remarks не детектируется как fedarisha")

        // fedarisha не первым outbound'ом — тоже детектируется
        var reordered = validFedConfig
        let fedOutbound = (reordered["outbounds"] as! [[String: Any]])[0]
        let directOutbound = (reordered["outbounds"] as! [[String: Any]])[1]
        reordered["outbounds"] = [directOutbound, fedOutbound]
        expectEqual(ShareLinkParser.fedarishaBadgeProtocol(jsonString(reordered)), "s3",
                    "fedarisha вторым outbound'ом детектируется как \"s3\"")

        // makeSavedServer пропускает fedarisha-конфиг как есть (замена только
        // inbounds на TUN) — путь импорта JSON
        let saved = ShareLinkParser.makeSavedServer(validFedConfig, fallbackName: "fallback")
        expect(saved != nil, "makeSavedServer сериализует fedarisha-конфиг")
        if let saved,
           let data = saved.json.data(using: .utf8),
           let parsed = (try? JSONSerialization.jsonObject(with: data)) as? [String: Any] {
            let out = parsed["outbounds"] as? [[String: Any]] ?? []
            let inb = parsed["inbounds"] as? [[String: Any]] ?? []
            expect(out.first?["protocol"] as? String == "fedarisha",
                   "makeSavedServer сохраняет fedarisha-outbound")
            expect(inb.first?["protocol"] as? String == "tun",
                   "makeSavedServer заменяет inbounds на TUN")
            expectEqual(ShareLinkParser.fedarishaBadgeProtocol(saved.json), "s3",
                        "сохранённый fedarisha-сервер детектируется как \"s3\"")
        }

        print("")
        if failures == 0 {
            print("S3 import tests: \(passed) passed, \(failures) failed")
        } else {
            print("S3 import tests: \(passed) passed, \(failures) failed")
            exit(1)
        }
    }
}
