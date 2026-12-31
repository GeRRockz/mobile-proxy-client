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

    /// settings.storage fedarisha-outbound'а конфига, собранного формой
    static func builtStorage(_ config: [String: Any]) -> [String: Any]? {
        let outbounds = config["outbounds"] as? [[String: Any]] ?? []
        guard let outbound = outbounds.first(where: { ($0["protocol"] as? String) == "fedarisha" })
        else { return nil }
        return (outbound["settings"] as? [String: Any])?["storage"] as? [String: Any]
    }

    /// settings.tuning fedarisha-outbound'а конфига, собранного формой
    static func builtTuning(_ config: [String: Any]) -> [String: Any]? {
        let outbounds = config["outbounds"] as? [[String: Any]] ?? []
        guard let outbound = outbounds.first(where: { ($0["protocol"] as? String) == "fedarisha" })
        else { return nil }
        return (outbound["settings"] as? [String: Any])?["tuning"] as? [String: Any]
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
        expectEqual(ShareLinkParser.countryFlag(in: "Берлин 🇩🇪 · 🇳🇱"), "🇩🇪",
                    "из названия берётся первый флаг страны")
        expect(ShareLinkParser.countryFlag(in: "🏳️‍🌈 Узел 🇩") == nil,
               "одиночная буква и составной эмодзи не считаются флагами страны")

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

        var upperFedarisha = fedOutbound
        upperFedarisha["protocol"] = "FEDARISHA"
        reordered["outbounds"] = [directOutbound, upperFedarisha]
        expect(ShareLinkParser.isFedarishaConfig(jsonString(reordered)),
               "FEDARISHA в верхнем регистре исключён из проверок S3")

        let infra: [[String: Any]] = [
            ["protocol": "DIRECT"], ["protocol": "freedom"], ["protocol": "block"],
            ["protocol": "BLACKHOLE"], ["protocol": "DNS"], ["protocol": "loopback"], [:],
        ]
        expect(ShareLinkParser.firstProxyOutbound(in: ["outbounds": infra]) == nil,
               "служебные outbounds не входят в Авто")
        let mixed: [String: Any] = ["outbounds": infra + [["protocol": "vless", "tag": "vpn"]]]
        expectEqual(ShareLinkParser.firstProxyOutbound(in: mixed)?["tag"] as? String, "vpn",
                    "Авто выбирает vless после служебных outbounds")
        let namedXray: [String: Any] = [
            "remarks": "naive",
            "outbounds": [["protocol": "vless", "tag": "awg"]],
            "meta": ["mieru": ["url": "mieru://example"]],
        ]
        expect(ShareLinkParser.wrapperType(in: namedXray) == nil,
               "названия и теги адаптеров внутри Xray не задают тип профиля")
        expectEqual(ShareLinkParser.wrapperType(in: ["remarks": "naive", "openflux": ["url": "openflux://example"]]),
                    "openflux", "объект адаптера верхнего уровня задаёт тип профиля")

        var displayProfile = mixed
        displayProfile["remarks"] = "Новое название"
        displayProfile["meta"] = ["serverDescription": "Новое описание"]
        let oldKey = ShareLinkParser.subscriptionConfigKey(jsonString(mixed))
        let displayKey = ShareLinkParser.subscriptionConfigKey(jsonString(displayProfile))
        expect(oldKey.config == displayKey.config && oldKey.presentation != displayKey.presentation,
               "переименование и описание учитываются отдельно от конфига подключения")
        displayProfile["outbounds"] = [["protocol": "trojan", "tag": "vpn"]]
        expect(oldKey.config != ShareLinkParser.subscriptionConfigKey(jsonString(displayProfile)).config,
               "смена протокола обновляет ключ конфига")

        // makeSavedServer пропускает fedarisha-конфиг как есть (замена только
        // inbounds на TUN) — путь импорта JSON
        let saved = ShareLinkParser.makeSavedServer(validFedConfig, fallbackName: "fallback")
        expect(saved != nil, "makeSavedServer сериализует fedarisha-конфиг")
        expect(ShareLinkParser.parseXrayConfigArray([[:]]).isEmpty,
               "пустой объект не заменяет список серверов подписки")
        expect(ShareLinkParser.parseXrayConfigArray([[:], validFedConfig]).count == 1,
               "валидный конфиг из подписки сохраняется")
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

        // MARK: Форма S3-профиля (итерация 4)

        // Дефолты формы: prefix/sessionsDir и тюнинг reference-клиента
        let defaults = ShareLinkParser.Fields()
        expect(defaults.prefix == "fedarisha/4/", "дефолт prefix = fedarisha/4/ (ID клиента)")
        expect(defaults.sessionsDir == "sessions", "дефолт sessionsDir = sessions")
        expect(defaults.idleTimeoutSec == 300, "дефолт idleTimeoutSec = 300")
        expect(defaults.pollIntervalMs == 100, "дефолт pollIntervalMs = 100")
        expect(defaults.writeIntervalMs == 20, "дефолт writeIntervalMs = 20")
        expect(defaults.maxFileSizeBytes == 2_097_152, "дефолт maxFileSizeBytes = 2097152")

        // Валидация: корректные поля проходят
        let formFields = ShareLinkParser.Fields(
            name: "Мой S3", endpoint: "https://s3.ru1.storage.beget.cloud",
            region: "ru1", bucket: "B", prefix: "fedarisha/4/",
            sessionsDir: "sessions", accessKey: "AK-placeholder",
            secretKey: "SK-placeholder"
        )
        expect(ShareLinkParser.FedarishaProfile.validate(formFields) == nil,
               "валидные поля формы проходят валидацию")

        // Валидация: каждое пустое обязательное поле даёт ошибку с его именем
        for (label, mutate) in [("Endpoint", { (f: inout ShareLinkParser.Fields) in f.endpoint = "" }),
                                ("Bucket", { (f: inout ShareLinkParser.Fields) in f.bucket = " " }),
                                ("Access Key", { (f: inout ShareLinkParser.Fields) in f.accessKey = "" }),
                                ("Secret Key", { (f: inout ShareLinkParser.Fields) in f.secretKey = "" })] {
            var f = formFields
            mutate(&f)
            let error = ShareLinkParser.FedarishaProfile.validate(f)
            expect(error != nil, "пустой \(label) даёт ошибку валидации")
            expect(error?.contains(label) == true,
                   "ошибка про \(label) называет поле (получено: \(error ?? "nil"))")
        }

        // Валидация: неположительные числовые поля отклоняются
        for (label, mutate) in [("idleTimeoutSec", { (f: inout ShareLinkParser.Fields) in f.idleTimeoutSec = 0 }),
                                ("pollIntervalMs", { (f: inout ShareLinkParser.Fields) in f.pollIntervalMs = -5 }),
                                ("writeIntervalMs", { (f: inout ShareLinkParser.Fields) in f.writeIntervalMs = 0 }),
                                ("maxFileSizeBytes", { (f: inout ShareLinkParser.Fields) in f.maxFileSizeBytes = -1 })] {
            var f = formFields
            mutate(&f)
            let error = ShareLinkParser.FedarishaProfile.validate(f)
            expect(error != nil && error?.contains(label) == true,
                   "неположительный \(label) даёт ошибку (получено: \(error ?? "nil"))")
        }

        // Валидация: значения ключей не попадают в тексты ошибок
        var leaky = formFields
        leaky.secretKey = ""
        let leakError = ShareLinkParser.FedarishaProfile.validate(leaky) ?? ""
        expect(!leakError.contains("AK-placeholder") && !leakError.contains("SK-placeholder"),
               "ключи не утекают в ошибку валидации формы")

        // Сборка JSON: структура конфига (fedarisha + freedom + routing)
        let builtConfig = ShareLinkParser.FedarishaProfile.buildConfig(formFields)
        expect(ShareLinkParser.validateFedarishaConfig(builtConfig) == nil,
               "собранный из формы конфиг проходит fedarisha-валидацию")
        expectEqual(ShareLinkParser.fedarishaBadgeProtocol(jsonString(builtConfig)), "s3",
                    "собранный конфиг детектируется как \"s3\"")
        let builtLog = builtConfig["log"] as? [String: Any]
        expect(builtLog?["loglevel"] as? String == "info",
               "log.loglevel собранного конфига = info (диагностика fedarisha)")
        let builtOutbounds = builtConfig["outbounds"] as? [[String: Any]] ?? []
        expect(builtOutbounds.count == 2, "в собранном конфиге 2 outbound'а (proxy + direct)")
        expect(builtOutbounds.last?["protocol"] as? String == "freedom",
               "второй outbound собранного конфига — freedom (direct)")
        let builtRules = (builtConfig["routing"] as? [String: Any])?["rules"] as? [[String: Any]] ?? []
        expect(builtRules.count == 2, "в собранном конфиге 2 правила роутинга (DNS + общий)")
        expect(builtRules.first?["port"] as? String == "53"
              && builtRules.first?["outboundTag"] as? String == "proxy"
              && builtRules.first?["network"] as? String == "tcp,udp",
              "первое правило — DNS (port 53, tcp,udp) через fedarisha-туннель (proxy)")
        expect(builtRules.last?["outboundTag"] as? String == "proxy"
              && builtRules.last?["network"] as? String == "tcp,udp"
              && builtRules.last?["port"] == nil,
              "второе правило — весь tcp,udp в proxy")
        if let storage = builtStorage(builtConfig) {
            expect(storage["type"] as? String == "s3", "storage.type собранного конфига = s3")
            expect(storage["region"] as? String == "ru1", "region попадает в storage")
            expect(storage["prefix"] as? String == "fedarisha/4/", "prefix попадает в storage")
            expect(storage["sessionsDir"] as? String == "sessions", "sessionsDir попадает в storage")
        } else {
            expect(false, "в собранном конфиге есть settings.storage")
        }
        if let tuning = builtTuning(builtConfig) {
            expect(tuning["idleTimeoutSec"] as? Int == 300
                  && tuning["pollIntervalMs"] as? Int == 100
                  && tuning["writeIntervalMs"] as? Int == 20
                  && tuning["maxFileSizeBytes"] as? Int == 2_097_152,
                   "тюнинг собранного конфига совпадает с полями формы")
        } else {
            expect(false, "в собранном конфиге есть settings.tuning")
        }

        // omitempty: пустые region/prefix/sessionsDir не попадают в storage
        var sparse = formFields
        sparse.region = " "
        sparse.prefix = ""
        sparse.sessionsDir = ""
        let sparseConfig = ShareLinkParser.FedarishaProfile.buildConfig(sparse)
        if let storage = builtStorage(sparseConfig) {
            expect(storage["region"] == nil && storage["prefix"] == nil && storage["sessionsDir"] == nil,
                   "пустые region/prefix/sessionsDir не пишутся в storage")
        } else {
            expect(false, "в разреженном конфиге есть settings.storage")
        }

        // Дефолт Fields: prefix с ID клиента попадает в собранный JSON
        var defaultsOnly = ShareLinkParser.Fields()
        defaultsOnly.endpoint = "https://s3.example"
        defaultsOnly.bucket = "B"
        defaultsOnly.accessKey = "AK-placeholder"
        defaultsOnly.secretKey = "SK-placeholder"
        if let storage = builtStorage(ShareLinkParser.FedarishaProfile.buildConfig(defaultsOnly)) {
            expect(storage["prefix"] as? String == "fedarisha/4/",
                   "дефолт prefix (fedarisha/4/) попадает в собранный JSON")
        } else {
            expect(false, "в конфиге из дефолтных полей есть settings.storage")
        }

        // Round-trip: поля -> JSON -> разбор обратно в поля
        let roundTrip = ShareLinkParser.FedarishaProfile.parseFields(jsonString(builtConfig))
        expect(roundTrip == formFields, "round-trip поля -> JSON -> поля без потерь")

        // Round-trip через makeSavedServer (путь сохранения): TUN-inbound не мешает разбору
        if let server = ShareLinkParser.makeSavedServer(builtConfig, fallbackName: "S3") {
            expect(ShareLinkParser.FedarishaProfile.parseFields(server.json) == formFields,
                   "round-trip через makeSavedServer сохраняет поля")
        } else {
            expect(false, "makeSavedServer сериализует конфиг из формы")
        }

        // Разбор: дефолты при отсутствии region/prefix/sessionsDir/tuning
        var minimal = validFedConfig
        var minOutbounds = minimal["outbounds"] as! [[String: Any]]
        var minOutbound = minOutbounds[0]
        var minSettings = minOutbound["settings"] as! [String: Any]
        var minStorage = minSettings["storage"] as! [String: Any]
        minStorage.removeValue(forKey: "region")
        minStorage.removeValue(forKey: "prefix")
        minStorage.removeValue(forKey: "sessionsDir")
        minSettings["storage"] = minStorage
        minSettings.removeValue(forKey: "tuning")
        minOutbound["settings"] = minSettings
        minOutbounds[0] = minOutbound
        minimal["outbounds"] = minOutbounds
        if let minimalFields = ShareLinkParser.FedarishaProfile.parseFields(jsonString(minimal)) {
            expect(minimalFields.region == "", "отсутствующий region -> пустое поле")
            expect(minimalFields.prefix == "fedarisha/4/", "отсутствующий prefix -> дефолт формы")
            expect(minimalFields.sessionsDir == "sessions", "отсутствующий sessionsDir -> дефолт формы")
            expect(minimalFields.idleTimeoutSec == 300 && minimalFields.pollIntervalMs == 100
                  && minimalFields.writeIntervalMs == 20 && minimalFields.maxFileSizeBytes == 2_097_152,
                   "отсутствующий tuning -> дефолты формы")
        } else {
            expect(false, "минимальный конфиг парсится в поля формы")
        }

        // Разбор: nil для нередактируемых конфигов
        expect(ShareLinkParser.FedarishaProfile.parseFields(jsonString(vlessConfig)) == nil,
               "обычный vless-конфиг не парсится в поля S3-формы")
        expect(ShareLinkParser.FedarishaProfile.parseFields(jsonString(remarksOnly)) == nil,
               "\"fedarisha\" только в remarks не парсится в поля формы")
        expect(ShareLinkParser.FedarishaProfile.parseFields(jsonString(fedConfig(without: "endpoint"))) == nil,
               "конфиг без обязательного поля storage не парсится в поля формы")
        expect(ShareLinkParser.FedarishaProfile.parseFields("не json") == nil,
               "битый JSON не парсится в поля формы")

        // Разбор reference-конфига: поля совпадают с ожидаемыми
        let reference = ShareLinkParser.FedarishaProfile.parseFields(validJSON)
        let expectedReference = ShareLinkParser.Fields(
            name: "", endpoint: "https://s3.ru1.storage.beget.cloud", region: "ru1",
            bucket: "B", prefix: "fedarisha/4/", sessionsDir: "sessions",
            accessKey: "AK-placeholder", secretKey: "SK-placeholder"
        )
        expect(reference == expectedReference,
               "reference-конфиг разбирается в ожидаемые поля (tuning дефолтный)")

        // MARK: Исключение s3 из авто-выбора/пинга (итерация 5)

        // isFedarishaConfig — предикат, которым production-пути
        // (buildAutoConfig / pingAll / pingServer / start) исключают s3
        let vlessJSON = jsonString(vlessConfig)
        expect(ShareLinkParser.isFedarishaConfig(validJSON),
               "fedarisha-конфиг детектируется предикатом исключения")
        expect(!ShareLinkParser.isFedarishaConfig(vlessJSON),
               "обычный vless-конфиг не считается fedarisha")
        expect(!ShareLinkParser.isFedarishaConfig(jsonString(remarksOnly)),
               "\"fedarisha\" только в remarks не считается fedarisha")

        // Фильтрация списка (как в buildAutoConfig/pingAll): s3 исключается,
        // порядок остальных сохраняется
        let configs = [vlessJSON, validJSON, jsonString(remarksOnly), vlessJSON]
        let eligible = configs.filter { !ShareLinkParser.isFedarishaConfig($0) }
        expect(eligible.count == 3,
               "s3 исключён из авто-выбора/пинга (получено: \(eligible.count) из 4)")
        expect(eligible.allSatisfy { !ShareLinkParser.isFedarishaConfig($0) },
               "в авто-выбор не попадает ни одного fedarisha-конфига")
        expect(eligible.first == vlessJSON && eligible.last == vlessJSON,
               "порядок не-s3 конфигов сохраняется")
        expect([validJSON].filter { !ShareLinkParser.isFedarishaConfig($0) }.isEmpty,
               "подписка только из s3 даёт пустой набор для авто-выбора")

        // MARK: Маскировка секретов при экспорте журнала (C2)

        // Несколько секретов маскируются; вхождение внутри слова — целиком
        let logText = "dialing vless://user@host err AK-placeholder failed "
            + "uuid-vless-123456 timeout secret42 present"
        let sanitized = ShareLinkParser.sanitizeLogText(
            logText,
            secrets: ["AK-placeholder", "uuid-vless-123456", "secret42"]
        )
        expect(!sanitized.contains("AK-placeholder") && !sanitized.contains("uuid-vless-123456")
              && !sanitized.contains("secret42"),
               "все секреты замаскированы")
        expect(sanitized.contains("•••"), "маска — •••")
        expect(sanitized.contains("dialing vless://user@host err ••• failed"),
               "окружающий текст журнала не пострадал")

        // Секрет внутри слова замещается как подстрока (без границ слов)
        let inWord = ShareLinkParser.sanitizeLogText("xxxsecret42yyy", secrets: ["secret42"])
        expect(inWord == "xxx•••yyy", "вхождение секрета внутри слова маскируется (получено: \(inWord))")

        // Короткие (<6) и пустые секреты пропускаются (none/true не маскируются)
        let shortText = "encryption none true pass abc 12345"
        let shortSanitized = ShareLinkParser.sanitizeLogText(
            shortText, secrets: ["none", "true", "pass", "abc", "12345", ""]
        )
        expect(shortSanitized == shortText,
               "короткие и пустые секреты не маскируются (получено: \(shortSanitized))")

        // Дедуп: один секрет дважды в списке — результат как с одним
        let dedup = ShareLinkParser.sanitizeLogText("a b a b", secrets: ["a-secret-value", "a-secret-value"])
        expect(dedup == ShareLinkParser.sanitizeLogText("a b a b", secrets: ["a-secret-value"]),
               "дубликат секрета в списке не меняет результат")

        // Секрет со спецсимволами (+/=) маскируется литерально
        let base64Secret = "AbC+Def/GhI+JkL+MnO7pQ=="
        let specialText = "PutObject \(base64Secret) failed"
        let specialSanitized = ShareLinkParser.sanitizeLogText(specialText, secrets: [base64Secret])
        expect(specialSanitized == "PutObject ••• failed",
               "секрет со спецсимволами (+/=) маскируется (получено: \(specialSanitized))")

        // Пустой список секретов — текст не меняется
        let untouched = ShareLinkParser.sanitizeLogText(logText, secrets: [])
        expect(untouched == logText, "пустой список секретов не меняет текст")

        // Сбор секретов из vless-конфига (id в vnext[].users[])
        let vlessSecretConfig: [String: Any] = [
            "remarks": "srv",
            "outbounds": [[
                "tag": "proxy", "protocol": "vless",
                "settings": ["vnext": [[
                    "address": "example.com", "port": 443,
                    "users": [["id": "uuid-vless-123456", "encryption": "none", "flow": "xtls"]],
                ]]],
            ]],
        ]
        let vlessSecrets = ShareLinkParser.collectSecrets(from: vlessSecretConfig)
        expect(vlessSecrets.contains("uuid-vless-123456"),
               "id из vnext[].users[] собирается")
        expect(!vlessSecrets.contains("none") && !vlessSecrets.contains("xtls")
              && !vlessSecrets.contains("example.com"),
               "не-секретные значения (encryption/flow/address) не собираются")
        expect(ShareLinkParser.collectSecrets(from: jsonString(vlessSecretConfig)).contains("uuid-vless-123456"),
               "строчная обёртка сбора работает")

        // Сбор секретов из s3-конфига (storage.accessKey/secretKey)
        let s3Secrets = ShareLinkParser.collectSecrets(from: validFedConfig)
        expect(s3Secrets.contains("AK-placeholder") && s3Secrets.contains("SK-placeholder"),
               "accessKey/secretKey из settings.storage собираются")
        expect(!s3Secrets.contains("ru1") && !s3Secrets.contains("fedarisha/4/")
              && !s3Secrets.contains("https://s3.ru1.storage.beget.cloud"),
               "не-секретные поля s3 (region/prefix/endpoint/bucket) не собираются")

        // Нестроковые значения секрет-имен пропускаются; битый JSON — []
        let nonStringConfig: [String: Any] = ["token": 12345, "password": NSNull()]
        expect(ShareLinkParser.collectSecrets(from: nonStringConfig).isEmpty,
               "нестроковые значения не собираются")
        expect(ShareLinkParser.collectSecrets(from: "не json").isEmpty,
               "битый JSON даёт пустой список секретов")

        // Маскировка журнала секретами, собранными из конфигов (сквозной сценарий)
        let allSecrets = vlessSecrets + s3Secrets
        let dirtyLog = "core err: uuid-vless-123456 AK-placeholder SK-placeholder"
        let cleanLog = ShareLinkParser.sanitizeLogText(dirtyLog, secrets: allSecrets)
        expect(cleanLog == "core err: ••• ••• •••",
               "сбор+маскировка вместе чистят журнал (получено: \(cleanLog))")

        print("")
        if failures == 0 {
            print("S3 import tests: \(passed) passed, \(failures) failed")
        } else {
            print("S3 import tests: \(passed) passed, \(failures) failed")
            exit(1)
        }
    }
}
