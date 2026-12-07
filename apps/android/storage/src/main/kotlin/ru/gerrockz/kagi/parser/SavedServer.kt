package ru.gerrockz.kagi.parser

/** Вид профиля сервера: полный Xray-конфиг или JSON-обёртка адаптера. */
enum class ServerKind {
    XRAY,
    NAIVE,
    MIERU,
    OPENFLUX,
}

/** Сохранённый сервер подписки: имя, описание, готовый JSON конфига/обёртки. */
data class SavedServer(
    val name: String,
    val desc: String?,
    val configJson: String,
    val kind: ServerKind,
)

/** Отчёт импорта share-ссылок: сколько принято, какие строки пропущены. */
data class ImportReport(
    val imported: Int,
    val skipped: List<String>,
)
