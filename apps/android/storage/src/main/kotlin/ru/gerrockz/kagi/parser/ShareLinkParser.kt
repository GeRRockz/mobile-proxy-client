package ru.gerrockz.kagi.parser

import android.net.Uri
import android.util.Base64
import org.json.JSONArray
import org.json.JSONException
import org.json.JSONObject

/**
 * Порт ShareLinkParser.swift (iOS) на Kotlin: «классические» share-ссылки
 * (vless/trojan/ss/vmess/hysteria2) -> outbound-секция конфига Xray;
 * naive/mieru(mieru://, mierus://)/openflux -> JSON-обёртки профилей.
 * Имя сервера: #fragment (percent-decoded), иначе host.
 *
 * Отличия от Swift-версии (этап 6.1b):
 * - tun-inbound инъектируется с именем "tun0" (Android) вместо "utun9";
 * - awg/vpn:// (AmneziaWG) не портирован — TODO(6.2);
 * - fedarisha (S3-профили), sanitizeLogText/collectSecrets, балансир — не портируются
 *   (нет UI-консьюмеров на Android; см. TODO.md);
 * - host:port парсим вручную (Uri.parse без схемы host не отдаёт); percent-decoding
 *   -> Uri.decode (+' не превращается в пробел, как у URLDecoder).
 */
object ShareLinkParser {

    /** Результат [parse]: имя сервера + proxy-outbound (settings/streamSettings, без тега). */
    data class ParsedLink(val name: String, val proxyOutbound: JSONObject)

    /** Имя TUN-интерфейса в инъектируемом inbound (Android: "tun0"; iOS: "utun9"). */
    private const val TUN_INTERFACE_NAME = "tun0"

    // MARK: - Диспетчер ссылок

    /**
     * vless/trojan/ss/vmess/hysteria2 -> (name, proxyOutbound). Информационные
     * заглушки панелей (sni=fake_ip_for_sub_link) и неподдерживаемые схемы —
     * null. Схема сравнивается в нижнем регистре, сама ссылка передаётся как есть
     * (uuid/пароли/ключи case-sensitive).
     */
    fun parse(link: String): ParsedLink? {
        val trimmed = link.trim()
        if (!trimmed.contains("://")) return null
        val lower = trimmed.lowercase()
        if (queryParams(trimmed)["sni"]?.lowercase() == "fake_ip_for_sub_link") {
            return null
        }
        return when {
            lower.startsWith("vless://") -> parseVless(trimmed)
            lower.startsWith("trojan://") -> parseTrojan(trimmed)
            lower.startsWith("ss://") -> parseSS(trimmed)
            lower.startsWith("vmess://") -> parseVmess(trimmed)
            lower.startsWith("hysteria2://") || lower.startsWith("hy2://") -> parseHysteria2(trimmed)
            else -> null
        }
    }

    // MARK: - Вспомогательные

    /// Разбивает "scheme://rest" на (scheme, rest) по первой "://".
    private fun splitScheme(link: String): Pair<String, String>? {
        val idx = link.indexOf("://")
        if (idx < 0) return null
        return link.substring(0, idx) to link.substring(idx + 3)
    }

    /// Фрагмент (#...) в конце ссылки, URL-decoded; "" если нет.
    private fun fragment(link: String): String {
        val hash = link.indexOf('#')
        if (hash < 0) return ""
        return Uri.decode(link.substring(hash + 1))
    }

    /// Имя сервера: fragment, иначе host.
    private fun nameFromLink(link: String, host: String): String {
        val frag = fragment(link)
        return if (frag.isEmpty()) host else frag
    }

    /// base64/base64url -> байты. Паддинг добиваем, -_ заменяем на +/, whitespace игнорируем.
    fun base64Decode(raw: String): ByteArray? {
        var s = raw.trim().replace('-', '+').replace('_', '/')
        if (s.isEmpty()) return null
        s = s.filter { !it.isWhitespace() }
        if (s.length % 4 != 0) {
            s += "=".repeat(4 - s.length % 4)
        }
        return try {
            Base64.decode(s, Base64.DEFAULT)
        } catch (e: IllegalArgumentException) {
            null
        }
    }

    /// Запросы вида "?a=b&c=d" -> сырые пары (без декода, порядок сохранён;
    /// повторы ключей допустимы). Для параметров с повторениями (extra-headers).
    private fun rawQueryPairs(link: String): List<Pair<String, String>> {
        val q = link.indexOf('?')
        if (q < 0) return emptyList()
        var query = link.substring(q + 1)
        val hash = query.indexOf('#')
        if (hash >= 0) query = query.substring(0, hash)
        val pairs = mutableListOf<Pair<String, String>>()
        for (pair in query.split('&')) {
            if (pair.isEmpty()) continue
            val eq = pair.indexOf('=')
            if (eq >= 0) {
                pairs.add(pair.substring(0, eq) to pair.substring(eq + 1))
            } else {
                pairs.add(pair to "")
            }
        }
        return pairs
    }

    /// Толерантный bool из query: true/1/yes/on (без учёта регистра)
    private fun naiveQueryBool(value: String): Boolean =
        value.trim().lowercase() in setOf("true", "1", "yes", "on")

    /// Заголовки из extra-headers (псевдонимы extraheaders/extra_headers, параметр
    /// может повторяться, записи через запятую): каждая запись percent-декодируется
    /// и режется по первому ':'. Пропускаются записи без ':', с пустым именем,
    /// с ':'/CR/LF в имени или CR/LF в значении.
    private fun naiveExtraHeaders(pairs: List<Pair<String, String>>): JSONArray {
        val headers = JSONArray()
        val keys = setOf("extra-headers", "extraheaders", "extra_headers")
        for ((key, value) in pairs) {
            if (key.lowercase() !in keys) continue
            for (record in value.split(',')) {
                val decoded = Uri.decode(record.trim())
                val colon = decoded.indexOf(':')
                if (colon < 0) continue
                val name = decoded.substring(0, colon).trim()
                val headerValue = decoded.substring(colon + 1)
                if (name.isEmpty() ||
                    name.contains(':') || name.contains('\r') || name.contains('\n') ||
                    headerValue.contains('\r') || headerValue.contains('\n')
                ) {
                    continue
                }
                headers.put(JSONObject().put("name", name).put("value", headerValue))
            }
        }
        return headers
    }

    /// Запросы вида "?a=b&c=d" -> словарь (последнее значение побеждает).
    private fun queryParams(link: String): Map<String, String> {
        val q = link.indexOf('?')
        if (q < 0) return emptyMap()
        var query = link.substring(q + 1)
        // Фрагмент не часть query
        val hash = query.indexOf('#')
        if (hash >= 0) query = query.substring(0, hash)
        val params = HashMap<String, String>()
        for (pair in query.split('&')) {
            val eq = pair.indexOf('=')
            if (eq < 0) {
                if (pair.isNotEmpty()) params[pair] = ""
            } else {
                params[pair.substring(0, eq)] = pair.substring(eq + 1)
            }
        }
        return params
    }

    /// Значение query-параметра с percent-decoding (если закодировано).
    private fun param(params: Map<String, String>, key: String): String {
        val raw = params[key] ?: return ""
        return if (raw.contains('%')) Uri.decode(raw) else raw
    }

    /// alpn="a,b" -> ["a","b"]
    private fun alpnList(raw: String): List<String> =
        raw.split(',').map { it.trim() }.filter { it.isNotEmpty() }

    /// Поверхностная валидация host: без пробелов/пустых меток, метки без
    /// ведущих/хвостовых и двойных дефисов (заглушки панелей вида
    /// «14.19--2026.12.02.time»). IPv6-литерал без скобок (содержит ':') валиден,
    /// если состоит из hex-цифр и ':' (в т.ч. «::»); скобочная форма "[..]" —
    /// как есть.
    fun isValidHost(host: String): Boolean {
        if (host.isEmpty() || host.any { it.isWhitespace() }) return false
        if (host.startsWith("[")) {
            return host.endsWith("]") && host.length > 2
        }
        if (host.contains(':')) {
            return host.all { c -> "0123456789abcdefABCDEF:".contains(c) }
        }
        for (label in host.split('.')) {
            val first = label.firstOrNull() ?: return false
            val last = label.last()
            if (!first.isLetterOrDigit() || !last.isLetterOrDigit() || label.contains("--")) {
                return false
            }
        }
        return true
    }

    /// ws/grpc/tcp настройки streamSettings по общим параметрам.
    /// xhttpExtra — downloadSettings из vless-параметра extra (JSON), пробрасывается
    /// в xhttpSettings.extra как есть.
    private fun wsGrpcTcpSettings(
        network: String,
        path: String,
        host: String,
        serviceName: String,
        mode: String,
        authority: String,
        xhttpExtra: JSONObject? = null,
    ): JSONObject? = when (network) {
        "ws" -> JSONObject().apply {
            if (path.isNotEmpty()) put("path", path)
            if (host.isNotEmpty()) put("headers", JSONObject().put("Host", host))
        }
        "grpc" -> {
            if (serviceName.isEmpty()) {
                null
            } else {
                JSONObject().apply {
                    put("serviceName", serviceName)
                    if (mode.lowercase() in setOf("multigun", "multi", "gun")) put("multiMode", true)
                    if (authority.isNotEmpty()) put("authority", authority)
                }
            }
        }
        "xhttp" -> JSONObject().apply {
            if (path.isNotEmpty()) put("path", path)
            if (host.isNotEmpty()) put("host", host)
            if (mode.isNotEmpty()) put("mode", mode)
            if (authority.isNotEmpty()) put("authority", authority)
            if (xhttpExtra != null) put("extra", xhttpExtra)
        }
        else -> null
    }

    /// streamSettings целиком (network + security + tls/reality + ws/grpc/xhttp).
    private fun streamSettings(
        network: String,
        security: String,
        sni: String,
        alpn: List<String>,
        fingerprint: String,
        pbk: String,
        sid: String,
        spx: String,
        path: String,
        host: String,
        serviceName: String,
        mode: String,
        authority: String,
        xhttpExtra: JSONObject? = null,
    ): JSONObject {
        val stream = JSONObject().put("network", network)
        when (security) {
            "tls" -> {
                stream.put("security", "tls")
                val tls = JSONObject().put("serverName", sni)
                if (alpn.isNotEmpty()) tls.put("alpn", JSONArray(alpn))
                if (fingerprint.isNotEmpty()) tls.put("fingerprint", fingerprint)
                stream.put("tlsSettings", tls)
            }
            "reality" -> {
                stream.put("security", "reality")
                val reality = JSONObject().put("serverName", sni).put("publicKey", pbk)
                if (sid.isNotEmpty()) reality.put("shortId", sid)
                if (spx.isNotEmpty()) reality.put("spiderX", spx)
                if (fingerprint.isNotEmpty()) reality.put("fingerprint", fingerprint)
                stream.put("realitySettings", reality)
            }
        }
        val extra = wsGrpcTcpSettings(
            network = network, path = path, host = host,
            serviceName = serviceName, mode = mode, authority = authority,
            xhttpExtra = xhttpExtra,
        )
        if (extra != null) {
            stream.put(network + "Settings", extra)
        }
        return stream
    }

    /**
     * "host[:port]" / "[ipv6][:port]" -> (host, port). Ручной парсинг без
     * android.net.Uri: Uri.parse("//…") БЕЗ схемы authority не отдаёт (host=null
     * на устройстве) — все ссылки через него терялись. Входы — "host", "host:port",
     * "[ipv6]", "[ipv6]:port" (userinfo вызывающий код уже отрезал; страхуемся
     * через substringAfterLast('@')). IPv6 возвращаем БЕЗ скобок — как ждёт Xray
     * в address. После ':' не только цифры (или ':' нет) — вся строка это host
     * с дефолтным портом. Порт: digits, вне 1..65535 или пустой/невалидный ->
     * defaultPort. Host обязан проходить [isValidHost], иначе null.
     * Percent-encoded хосты не поддерживаем (как и раньше).
     */
    private fun parseHostPort(hostPortPart: String, defaultPort: Int): Pair<String, Int>? {
        // Отсекаем query/fragment: вызывающий код режет '?', но '#' может остаться
        val s0 = hostPortPart.substringBefore('#')
        val s = s0.substringAfterLast('@')
        if (s.isEmpty()) return null

        val host: String
        val port: Int
        if (s.startsWith("[")) {
            // IPv6-литерал: скобки снимаем — address в outbound ждёт голый IPv6
            // (isValidHost принимает hex+':'), порт после ']' (":digits" или дефолт)
            val close = s.indexOf(']')
            if (close < 0) return null
            host = s.substring(1, close)
            val rest = s.substring(close + 1)
            port = if (rest.isEmpty()) {
                defaultPort
            } else {
                parsePort(rest.removePrefix(":"), defaultPort)
            }
        } else {
            if (s.count { it == ':' } > 1) {
                // Несколько ':' без скобок — голый IPv6 без порта
                // (порт у IPv6 — только в скобочной форме)
                host = s
                port = defaultPort
            } else {
                val colon = s.lastIndexOf(':')
                if (colon < 0) {
                    host = s
                    port = defaultPort
                } else {
                    val after = s.substring(colon + 1)
                    when {
                        // "host:" -> host с дефолтным портом
                        after.isEmpty() -> {
                            host = s.substring(0, colon)
                            port = defaultPort
                        }
                        // "host:443" -> порт; вне диапазона/переполнение — дефолт
                        after.all { it.isDigit() } -> {
                            host = s.substring(0, colon)
                            port = parsePort(after, defaultPort)
                        }
                        // "host:abc" — вся строка host (isValidHost отсекает по ':')
                        else -> {
                            host = s
                            port = defaultPort
                        }
                    }
                }
            }
        }
        if (host.isEmpty() || !isValidHost(host)) return null
        return host to port
    }

    /// Порт из digits; пустой/невалидный/вне 1..65535 -> defaultPort.
    private fun parsePort(digits: String, defaultPort: Int): Int {
        val value = digits.toIntOrNull() ?: return defaultPort
        return if (value in 1..65535) value else defaultPort
    }

    // MARK: - XRAY_JSON-подписки

    /// Xray-конфиг -> SavedServer: инъекция tun-inbound (tun0) + сериализация.
    /// Имя: remarks (первая строка), иначе fallbackName. Описание:
    /// meta.serverDescription панели, иначе вторая строка remarks. null — не сериализуется.
    fun makeSavedServer(config: JSONObject, fallbackName: String): SavedServer? {
        val metaDesc = config.optJSONObject("meta")?.optString("serverDescription")
        val (remarksName, remarksDesc) = splitRemarks(config.optString("remarks"))
        val name = if (remarksName.isEmpty()) fallbackName else remarksName
        val desc = metaDesc?.takeIf { it.isNotEmpty() } ?: remarksDesc
        config.put(
            "inbounds",
            JSONArray().put(
                JSONObject()
                    .put("tag", "tun")
                    .put("port", 0)
                    .put("protocol", "tun")
                    .put(
                        "settings",
                        JSONObject().put("mtu", 1500).put("name", TUN_INTERFACE_NAME),
                    )
            ),
        )
        return SavedServer(
            name = name,
            desc = desc,
            configJson = config.toString(),
            kind = ServerKind.XRAY,
        )
    }

    /// remarks панели: первая строка — имя, вторая (и далее) — описание.
    /// Строки триммим, пустые отбрасываем.
    private fun splitRemarks(remarks: String?): Pair<String, String?> {
        if (remarks.isNullOrEmpty()) return "" to null
        val lines = remarks
            .split('\n')
            .map { it.trim() }
            .filter { it.isNotEmpty() }
        val first = lines.firstOrNull() ?: return "" to null
        val desc = if (lines.size > 1) lines.drop(1).joinToString(" · ") else null
        return first to desc
    }

    /// XRAY_JSON: массив конфигов -> серверы (не-объектные элементы пропускаем).
    fun parseXrayConfigArray(array: JSONArray): List<SavedServer> {
        val items = mutableListOf<SavedServer>()
        for (i in 0 until array.length()) {
            val config = array.optJSONObject(i) ?: continue
            makeSavedServer(config, fallbackName = "Сервер ${items.size + 1}")?.let { items.add(it) }
        }
        return items
    }

    // MARK: - vless://

    /// vless://uuid@host:port?params#name
    private fun parseVless(link: String): ParsedLink? {
        val parts = splitScheme(link) ?: return null
        val rest = parts.second
        val atIdx = rest.indexOf('@')
        if (atIdx < 0) return null
        val uuid = rest.substring(0, atIdx)
        var hostPortPart = rest.substring(atIdx + 1)
        val q = hostPortPart.indexOf('?')
        if (q >= 0) hostPortPart = hostPortPart.substring(0, q)
        val (host, port) = parseHostPort(hostPortPart, 443) ?: return null
        val params = queryParams(link)

        val security = param(params, "security").lowercase()
        val sni = param(params, "sni")
        val fingerprint = param(params, "fp")
        val pbk = param(params, "pbk")
        val sid = param(params, "sid")
        val spx = param(params, "spx")
        val flow = param(params, "flow")
        val network = param(params, "type").lowercase()
        val path = param(params, "path")
        val wsHost = param(params, "host")
        val serviceName = param(params, "serviceName")
        val mode = param(params, "mode")
        val authority = param(params, "authority")
        val alpn = alpnList(param(params, "alpn"))
        val encryption = param(params, "encryption").lowercase()
        // vless xhttp: extra={URL-encoded JSON} — раздельные настройки
        // download/upload XHTTP; пробрасываем в xhttpSettings.extra как есть
        var xhttpExtra: JSONObject? = null
        if (network == "xhttp") {
            val extraRaw = param(params, "extra")
            if (extraRaw.isNotEmpty()) {
                xhttpExtra = try {
                    JSONObject(extraRaw)
                } catch (e: JSONException) {
                    null
                }
            }
        }

        val user = JSONObject()
            .put("id", uuid)
            .put("encryption", if (encryption.isEmpty()) "none" else encryption)
        if (flow.isNotEmpty()) user.put("flow", flow)

        val settings = JSONObject().put(
            "vnext",
            JSONArray().put(
                JSONObject()
                    .put("address", host)
                    .put("port", port)
                    .put("users", JSONArray().put(user))
            ),
        )
        // streamSettings — на уровне outbound (Xray игнорирует его внутри settings)
        val outbound = JSONObject()
            .put("protocol", "vless")
            .put("settings", settings)
            .put(
                "streamSettings",
                streamSettings(
                    network = if (network.isEmpty()) "tcp" else network,
                    security = security,
                    sni = sni, alpn = alpn, fingerprint = fingerprint,
                    pbk = pbk, sid = sid, spx = spx,
                    path = path, host = wsHost, serviceName = serviceName,
                    mode = mode, authority = authority,
                    xhttpExtra = xhttpExtra,
                ),
            )
        return ParsedLink(nameFromLink(link, host), outbound)
    }

    // MARK: - trojan://

    /// trojan://password@host:port?params#name
    private fun parseTrojan(link: String): ParsedLink? {
        val parts = splitScheme(link) ?: return null
        val rest = parts.second
        val atIdx = rest.indexOf('@')
        if (atIdx < 0) return null
        val password = rest.substring(0, atIdx)
        var hostPortPart = rest.substring(atIdx + 1)
        val q = hostPortPart.indexOf('?')
        if (q >= 0) hostPortPart = hostPortPart.substring(0, q)
        val (host, port) = parseHostPort(hostPortPart, 443) ?: return null
        val params = queryParams(link)

        val security = param(params, "security").lowercase()
        val sni = param(params, "sni")
        val fingerprint = param(params, "fp")
        val network = param(params, "type").lowercase()
        val path = param(params, "path")
        val wsHost = param(params, "host")
        val serviceName = param(params, "serviceName")
        val alpn = alpnList(param(params, "alpn"))

        val settings = JSONObject().put(
            "servers",
            JSONArray().put(
                JSONObject()
                    .put("address", host)
                    .put("port", port)
                    .put("password", password)
            ),
        )
        // streamSettings — на уровне outbound (Xray игнорирует его внутри settings)
        val outbound = JSONObject()
            .put("protocol", "trojan")
            .put("settings", settings)
            .put(
                "streamSettings",
                streamSettings(
                    network = if (network.isEmpty()) "tcp" else network,
                    security = security,
                    sni = sni, alpn = alpn, fingerprint = fingerprint,
                    pbk = "", sid = "", spx = "",
                    path = path, host = wsHost, serviceName = serviceName,
                    mode = "", authority = "",
                ),
            )
        return ParsedLink(nameFromLink(link, host), outbound)
    }

    // MARK: - ss:// (SIP002 + legacy)

    /// ss://[base64url(method:password)|method:password]@host:port#name
    private fun parseSS(link: String): ParsedLink? {
        val parts = splitScheme(link) ?: return null
        val rest = parts.second

        // userinfo до "@", host:port после
        val atIdx = rest.indexOf('@')
        if (atIdx < 0) return null
        val userinfo = rest.substring(0, atIdx)

        // method:password — userinfo может быть целиком base64url
        val decoded = base64Decode(userinfo)?.toString(Charsets.UTF_8)
        val (method, password) = if (decoded != null) {
            splitMethodPassword(decoded)
        } else {
            splitMethodPassword(userinfo)
        }
        if (method.isEmpty() || password.isEmpty()) return null

        // host:port (без "?"/"#")
        var hostPortPart = rest.substring(atIdx + 1)
        val q = hostPortPart.indexOf('?')
        if (q >= 0) hostPortPart = hostPortPart.substring(0, q)
        val (host, port) = parseHostPort(hostPortPart, 8388) ?: return null

        val settings = JSONObject().put(
            "servers",
            JSONArray().put(
                JSONObject()
                    .put("address", host)
                    .put("port", port)
                    .put("method", method)
                    .put("password", password)
            ),
        )
        val outbound = JSONObject()
            .put("protocol", "shadowsocks")
            .put("settings", settings)
        return ParsedLink(nameFromLink(link, host), outbound)
    }

    /// "method:password" -> (method, password); password может содержать ":".
    private fun splitMethodPassword(s: String): Pair<String, String> {
        val colon = s.indexOf(':')
        if (colon < 0) return "" to ""
        return s.substring(0, colon) to s.substring(colon + 1)
    }

    // MARK: - vmess://base64(json)

    /// vmess://base64(v2rayN JSON: add/port/id/aid/net/host/path/tls/sni/scy/ps)
    private fun parseVmess(link: String): ParsedLink? {
        val parts = splitScheme(link) ?: return null
        val raw = parts.second.trim()
        val data = base64Decode(raw) ?: return null
        val json = try {
            JSONObject(data.toString(Charsets.UTF_8))
        } catch (e: JSONException) {
            null
        } ?: return null

        val add = json.optString("add")
        if (add.isEmpty()) return null
        val port = jsonValueAsInt(json.opt("port")) ?: return null
        val id = json.optString("id")
        if (id.isEmpty()) return null
        val aid = jsonValueAsInt(json.opt("aid")) ?: 0
        val net = json.optString("net", "tcp").lowercase()
        val host = json.optString("host")
        val path = json.optString("path")
        val tls = json.optString("tls").lowercase()
        val sni = json.optString("sni")
        val scy = json.optString("scy", "auto")
        val ps = json.optString("ps")
        val name = if (ps.isEmpty()) add else ps

        val user = JSONObject()
            .put("id", id)
            .put("alterId", aid)
            .put("security", if (scy.isEmpty()) "auto" else scy)
        val settings = JSONObject().put(
            "vnext",
            JSONArray().put(
                JSONObject()
                    .put("address", add)
                    .put("port", port)
                    .put("users", JSONArray().put(user))
            ),
        )

        val stream = JSONObject().put("network", net)
        if (tls == "tls") {
            stream.put("security", "tls")
            stream.put(
                "tlsSettings",
                JSONObject().put("serverName", if (sni.isEmpty()) host else sni),
            )
        }
        val extra = wsGrpcTcpSettings(
            network = net, path = path, host = host,
            serviceName = "", mode = "", authority = "",
        )
        if (extra != null) {
            stream.put(net + "Settings", extra)
        }
        // streamSettings — на уровне outbound (Xray игнорирует его внутри settings)
        val outbound = JSONObject()
            .put("protocol", "vmess")
            .put("settings", settings)
            .put("streamSettings", stream)
        return ParsedLink(name, outbound)
    }

    /// vmess-поля port/aid бывают строками или числами (v2rayN)
    private fun jsonValueAsInt(value: Any?): Int? = when (value) {
        is Number -> value.toInt()
        is String -> value.toIntOrNull()
        else -> null
    }

    // MARK: - hysteria2:// / hy2://

    /// hysteria2://[auth@]host:port?sni=..&insecure=1&obfs=salamander&obfs-password=..#name
    private fun parseHysteria2(link: String): ParsedLink? {
        val parts = splitScheme(link) ?: return null
        val rest = parts.second

        // [auth@]host:port
        var hostPortPart = rest
        var auth = ""
        val atIdx = rest.indexOf('@')
        if (atIdx >= 0) {
            auth = rest.substring(0, atIdx)
            hostPortPart = rest.substring(atIdx + 1)
        }
        val q = hostPortPart.indexOf('?')
        if (q >= 0) hostPortPart = hostPortPart.substring(0, q)
        val (host, port) = parseHostPort(hostPortPart, 443) ?: return null
        val params = queryParams(link)

        val sni = param(params, "sni")
        val insecure = param(params, "insecure") == "1"
        val obfs = param(params, "obfs").lowercase()
        val obfsPassword = param(params, "obfs-password")
        val alpnRaw = param(params, "alpn")

        val stream = JSONObject().put("network", "hysteria")
        val hysteria = JSONObject().put("version", 2)
        if (auth.isNotEmpty()) hysteria.put("auth", auth)
        stream.put("hysteriaSettings", hysteria)
        stream.put("security", "tls")

        val tls = JSONObject()
            .put("serverName", if (sni.isEmpty()) host else sni)
            .put("allowInsecure", insecure)
        val alpn = if (alpnRaw.isEmpty()) listOf("h3") else alpnList(alpnRaw)
        if (alpn.isNotEmpty()) {
            tls.put("alpn", JSONArray(alpn))
        }
        stream.put("tlsSettings", tls)

        if (obfs == "salamander") {
            val salamander = JSONObject().put("type", "salamander")
            if (obfsPassword.isNotEmpty()) {
                salamander.put("settings", JSONObject().put("password", obfsPassword))
            }
            stream.put("finalmask", JSONObject().put("udp", JSONArray().put(salamander)))
        }

        val settings = JSONObject()
            .put("address", host)
            .put("port", port)
            .put("version", 2)
        val outbound = JSONObject()
            .put("protocol", "hysteria")
            .put("settings", settings)
            .put("streamSettings", stream)
        return ParsedLink(nameFromLink(link, host), outbound)
    }

    // MARK: - naive+https:// / naive://

    /// naive+https://user:pass@host[:port]/?padding=true&extra-headers=…&sni=…
    /// / naive://… -> JSON-обёртка профиля naive {"naive":{…},"remarks":name}
    /// (без tun-inbound; Xray-конфиг из обёртки строит ядро, startNaiveTunnel).
    fun parseNaiveLink(link: String): String? {
        val trimmed = link.trim()
        val lower = trimmed.lowercase()
        val rest = when {
            lower.startsWith("naive+https://") -> trimmed.substring("naive+https://".length)
            lower.startsWith("naive://") -> trimmed.substring("naive://".length)
            else -> return null
        }

        // userinfo до "@", host[:port] после (без "?"/"#")
        val atIdx = rest.indexOf('@')
        if (atIdx < 0) return null
        val userinfo = rest.substring(0, atIdx)
        var hostPortPart = rest.substring(atIdx + 1)
        val q = hostPortPart.indexOf('?')
        if (q >= 0) hostPortPart = hostPortPart.substring(0, q)
        val h = hostPortPart.indexOf('#')
        if (h >= 0) hostPortPart = hostPortPart.substring(0, h)
        val colon = userinfo.indexOf(':')
        if (colon < 0) return null
        val username = Uri.decode(userinfo.substring(0, colon))
        val password = Uri.decode(userinfo.substring(colon + 1))
        if (username.isEmpty() || password.isEmpty()) return null

        val (host, port) = parseHostPort(hostPortPart, 443) ?: return null
        // Имя: #fragment (percent-decoded), иначе host
        val frag = fragment(link)
        val name = if (frag.isEmpty()) host else frag

        // Query-параметры в обёртку (поля с omitempty-семантикой: пишем только заданные)
        val pairs = rawQueryPairs(trimmed)
        fun last(vararg keys: String): String? =
            pairs.lastOrNull { it.first.lowercase() in keys }?.let { Uri.decode(it.second) }

        val naive = JSONObject()
            .put("server", host)
            .put("port", port)
            .put("username", username)
            .put("password", password)
        last("sni")?.takeIf { it.isNotEmpty() }?.let { naive.put("sni", it) }
        last("padding")?.let { if (naiveQueryBool(it)) naive.put("padding", true) }
        last("insecure", "insecure-skip-verify", "allow-insecure", "allowinsecure")
            ?.let { if (naiveQueryBool(it)) naive.put("insecureSkipVerify", true) }
        val headers = naiveExtraHeaders(pairs)
        if (headers.length() > 0) {
            naive.put("headers", headers)
        }

        val wrapper = JSONObject()
            .put("naive", naive)
            .put("remarks", name)
        return wrapper.toString()
    }

    // MARK: - mieru:// / mierus://

    /// mierus://user:pass@host?profile=..&port=..&protocol=.. (простой профиль)
    /// и mieru://base64 (полный ClientConfig) -> JSON-обёртка {"mieru":{"url":…},
    /// "remarks":name}. Fragment срезается ДО сохранения: для mieru:// всё после
    /// схемы — base64, "#…" в ядре сломал бы декод.
    fun parseMieruLink(link: String): String? {
        val trimmed = link.trim()
        val lower = trimmed.lowercase()
        if (!lower.startsWith("mierus://") && !lower.startsWith("mieru://")) return null

        var urlPart = trimmed
        var name = "Mieru"
        val hash = urlPart.indexOf('#')
        if (hash >= 0) {
            val fragmentRaw = urlPart.substring(hash + 1)
            urlPart = urlPart.substring(0, hash)
            val decoded = Uri.decode(fragmentRaw)
            name = when {
                decoded.isNotEmpty() -> decoded
                fragmentRaw.isNotEmpty() -> fragmentRaw
                else -> name
            }
        }

        val wrapper = JSONObject()
            .put("mieru", JSONObject().put("url", urlPart))
            .put("remarks", name)
        return wrapper.toString()
    }

    // MARK: - openflux://

    /// openflux://v1/<payload> (base64url(raw-deflate(JSON))) -> JSON-обёртка
    /// {"openflux":{"url":…},"remarks":name}. Payload НЕ декодируем (base64+deflate
    /// +валидация — ядро, openfluxLinkConfig); имя из payload не извлечь: дефолт
    /// "OpenFlux", #fragment (percent-decoded) переопределяет. Fragment срезается
    /// ДО сохранения — как у mieru://.
    fun parseOpenFluxLink(link: String): String? {
        val trimmed = link.trim()
        if (!trimmed.lowercase().startsWith("openflux://")) return null

        var urlPart = trimmed
        var name = "OpenFlux"
        val hash = urlPart.indexOf('#')
        if (hash >= 0) {
            val fragmentRaw = urlPart.substring(hash + 1)
            urlPart = urlPart.substring(0, hash)
            val decoded = Uri.decode(fragmentRaw)
            name = when {
                decoded.isNotEmpty() -> decoded
                fragmentRaw.isNotEmpty() -> fragmentRaw
                else -> name
            }
        }

        val wrapper = JSONObject()
            .put("openflux", JSONObject().put("url", urlPart))
            .put("remarks", name)
        return wrapper.toString()
    }

    // MARK: - awg/vpn:// — не портирован
    // TODO(6.2): vpn:// (Amnezia, base64url(qCompress(JSON))) -> обёртка {"awg":{"url":…},
    // "remarks":…} + имя из awgLinkInfo ядра (TunnelCore.awgLinkInfo). На iOS:
    // ShareLinkParser.parseAwgLink + App.awgLinkInfoJSON.

    // MARK: - Сборка серверов

    /**
     * Share-ссылка -> сервер. vless/trojan/ss/vmess/hysteria2 -> полный Xray-конфиг
     * (proxy/direct/block + freedom UseIPv4 + blackhole + routing + tun-inbound tun0);
     * naive/mieru/openflux -> JSON-обёртка без tun-inbound. null — ссылка не распознана.
     */
    fun makeSavedServerFromShareLink(link: String): SavedServer? {
        // naive-, mieru- и openflux-профили: конфиг остаётся обёрткой,
        // tun-inbound не инъектируем
        val wrapperJSON = parseNaiveLink(link) ?: parseMieruLink(link) ?: parseOpenFluxLink(link)
        if (wrapperJSON != null) {
            var name = "Naive"
            val wrapper = try {
                JSONObject(wrapperJSON)
            } catch (e: JSONException) {
                null
            }
            val remarks = wrapper?.optString("remarks")
            if (!remarks.isNullOrEmpty()) {
                name = remarks
            }
            val kind = when {
                wrapper?.optJSONObject("naive") != null -> ServerKind.NAIVE
                wrapper?.optJSONObject("mieru") != null -> ServerKind.MIERU
                else -> ServerKind.OPENFLUX
            }
            return SavedServer(name = name, desc = null, configJson = wrapperJSON, kind = kind)
        }
        // TODO(6.2): awg/vpn:// — см. MARK выше.
        val parsed = parse(link) ?: return null
        val proxy = parsed.proxyOutbound.put("tag", "proxy")
        val config = JSONObject()
            .put("remarks", parsed.name)
            .put(
                "outbounds",
                JSONArray()
                    .put(proxy)
                    .put(
                        JSONObject()
                            .put("tag", "direct")
                            .put("protocol", "freedom")
                            .put("settings", JSONObject().put("domainStrategy", "UseIPv4"))
                    )
                    .put(
                        JSONObject()
                            .put("tag", "block")
                            .put("protocol", "blackhole")
                    ),
            )
            .put(
                "routing",
                JSONObject().put(
                    "rules",
                    JSONArray().put(
                        JSONObject()
                            .put("type", "field")
                            .put("network", "tcp,udp")
                            .put("outboundTag", "proxy")
                    ),
                ),
            )
        return makeSavedServer(config, fallbackName = parsed.name)
    }

    /// Токены со схемой xxx:// (построчно/через пробелы) -> серверы в порядке следования.
    private fun parseShareLinkServers(body: String): List<SavedServer> {
        val items = mutableListOf<SavedServer>()
        for (token in body.split(Regex("\\s+"))) {
            val trimmed = token.trim()
            if (!trimmed.contains("://")) continue
            makeSavedServerFromShareLink(trimmed)?.let { items.add(it) }
        }
        return items
    }

    /** Тело подписки/паста -> отчёт импорта: сколько принято, какие строки пропущены. */
    fun parseShareLinks(body: String): ImportReport {
        val imported = mutableListOf<SavedServer>()
        val skipped = mutableListOf<String>()
        for (token in body.split(Regex("\\s+"))) {
            val trimmed = token.trim()
            if (!trimmed.contains("://")) continue
            val server = makeSavedServerFromShareLink(trimmed)
            if (server != null) imported.add(server) else skipped.add(trimmed)
        }
        return ImportReport(imported = imported.size, skipped = skipped)
    }

    /**
     * Парсинг тела подписки: XRAY_JSON-массив конфигов ИЛИ «классические»
     * share-ссылки в тексте ИЛИ base64(весь body) -> текст со ссылками.
     * Возвращает [] если формат не распознан.
     */
    fun parseSubscriptionData(data: ByteArray): List<SavedServer> {
        val text = data.toString(Charsets.UTF_8)
        // 1) XRAY_JSON: массив объектов-конфигов (Swift: cast к [[String: Any]] —
        // любой не-объектный элемент обламывает весь путь)
        val xrayArray = if (text.trimStart().startsWith("[")) {
            try {
                JSONArray(text)
            } catch (e: JSONException) {
                null
            }
        } else {
            null
        }
        if (xrayArray != null) {
            var allObjects = true
            for (i in 0 until xrayArray.length()) {
                if (xrayArray.optJSONObject(i) == null) {
                    allObjects = false
                    break
                }
            }
            if (allObjects) {
                return parseXrayConfigArray(xrayArray)
            }
        }
        // 2) Тело как текст (строки со ссылками xxx://)
        parseShareLinkServers(text).let { if (it.isNotEmpty()) return it }
        // 3) Тело как base64 (весь body) -> текст со ссылками
        val decoded = base64Decode(text) ?: return emptyList()
        return parseShareLinkServers(decoded.toString(Charsets.UTF_8))
    }

    fun parseSubscriptionData(text: String): List<SavedServer> =
        parseSubscriptionData(text.toByteArray(Charsets.UTF_8))
}
