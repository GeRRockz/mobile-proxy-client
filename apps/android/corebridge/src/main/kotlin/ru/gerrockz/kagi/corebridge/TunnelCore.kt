package ru.gerrockz.kagi.corebridge

/**
 * JNI-мост к Go-ядру туннеля (libtunnelcore.so).
 *
 * Нативные объявления зеркалят C-API из build/android/jni/libtunnelcore.h.
 * Шим (corebridge/src/main/cpp/tunnelcore_jni.c, собирается в libkagijni.so
 * скриптом core/scripts/build-android.sh) конвертирует строки сам:
 * аргументы — GetStringUTFChars/ReleaseStringUTFChars, возвраты char* —
 * NewStringUTF с последующим освобождением оригинала через C-API freeString
 * (со стороны Kotlin ничего освобождать не нужно).
 *
 * Функции с C-параметром `char** errOut` при ошибке бросают
 * [IllegalStateException] с текстом из ядра; нормальное возвращаемое
 * значение при этом теряется.
 *
 * Типовые контракты ядра:
 * - `start*Tunnel(...)` — возвращают "ok" при успехе;
 * - `startAwg/startMieru/startNaive/startOpenFlux` — возвращают локальный
 *   адрес SOCKS5-адаптера;
 * - `startXray` — возвращает null при успехе и строку ошибки при неудаче
 *   (errOut не используется);
 * - `awgLinkInfo` — ошибки возвращаются внутри JSON-ответа как
 *   {"error":"..."}, исключений не бросает;
 * - `pingConfig`/`pingConfig2` — задержка в мс, -1 при ошибке;
 * - `xrayVersion`/`coreMemStats`/`coreTrafficStats` — null означает
 *   «unknown» (ядро не запущено/паникало).
 */
object TunnelCore {

    init {
        // Порядок важен: libkagijni.so ссылается на символы libtunnelcore.so,
        // поэтому ядро загружается первым. Обе библиотеки попадают в APK через
        // jniLibs sourceSet модуля corebridge (build/android/jni).
        System.loadLibrary("tunnelcore")
        System.loadLibrary("kagijni")
    }

    /** Обёртка авто-туннеля: {"autoTunnel":true,"adapters":[...],"xray":{...}}. */
    external fun startAutoTunnel(payloadJSON: String): String?

    /** AWG-адаптер + Xray с TUN-инбаундом; wrapperJSON {"awg":{"url":...},"remarks":...}. */
    external fun startAwgTunnel(wrapperJSON: String): String?

    /** AWG-адаптер (локальный SOCKS5); возвращает адрес адаптера. */
    external fun startAwg(configJSON: String): String?

    external fun stopAwg()

    /** Разбор vpn://-ссылки без запуска туннеля; JSON {"name","host","port"} или {"error"}. */
    external fun awgLinkInfo(linkJSON: String): String?

    /** Диагностический HTTP-сервер; возвращает фактический порт строкой. */
    external fun startDiagServer(port: Int, token: String, logPath: String): String?

    external fun setIPv6Block(enabled: Boolean)

    /** fd TUN-интерфейса, созданного VpnService.Builder (этап 6.1). */
    external fun setTunFd(fd: Int)

    external fun setXrayAssetPath(path: String)

    /** Задержка до testURL через configJSON в мс; -1 при ошибке (без деталей). */
    external fun pingConfig(configJSON: String, testURL: String): Long

    /** То же, но при ошибке бросает [IllegalStateException] с текстом. */
    external fun pingConfig2(configJSON: String, testURL: String): Long

    /** Запуск Xray: null — успех, строка — текст ошибки. */
    external fun startXray(configJSON: String): String?

    external fun stopXray()

    external fun xrayRunning(): Boolean

    /** Версия ядра; null — «unknown». */
    external fun xrayVersion(): String?

    /** JSON со статистикой памяти Go-runtime; null — «unknown». */
    external fun coreMemStats(): String?

    /** JSON {"uplink":N,"downlink":N,...} — накопительный трафик в байтах; null — «unknown». */
    external fun coreTrafficStats(): String?

    /**
     * Заявлен для полноты покрытия C-API, но из Kotlin не нужен: шим
     * освобождает все C-строки сам сразу после конвертации в [String].
     * Реализация в шиме — no-op; реального освобождения не выполняет.
     */
    external fun freeString(s: String?)

    /** Mieru-адаптер + Xray с TUN-инбаундом; wrapperJSON {"mieru":{...},"remarks":...}. */
    external fun startMieruTunnel(wrapperJSON: String): String?

    /** Mieru-адаптер (локальный SOCKS5); возвращает адрес адаптера. */
    external fun startMieru(configJSON: String): String?

    external fun stopMieru()

    /** Naive-адаптер + Xray с TUN-инбаундом; wrapperJSON {"naive":{...},"remarks":...}. */
    external fun startNaiveTunnel(wrapperJSON: String): String?

    /** Naive-адаптер (локальный SOCKS5); возвращает адрес адаптера. */
    external fun startNaive(configJSON: String): String?

    external fun stopNaive()

    /** OpenFlux-адаптер + Xray с TUN-инбаундом; wrapperJSON {"openflux":{...},"remarks":...}. */
    external fun startOpenFluxTunnel(wrapperJSON: String): String?

    /** OpenFlux-адаптер (локальный SOCKS5); возвращает адрес адаптера. */
    external fun startOpenFlux(configJSON: String): String?

    external fun stopOpenFlux()

    /** Чистая трансформация Xray-конфига (маршрутизация/DNS); возвращает итоговый JSON. */
    external fun prepareXrayConfig(configJSON: String, optionsJSON: String): String?
}
