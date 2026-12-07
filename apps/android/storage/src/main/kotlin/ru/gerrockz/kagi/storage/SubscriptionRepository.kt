package ru.gerrockz.kagi.storage

import android.content.Context
import android.net.Uri
import android.os.Build
import android.provider.Settings
import androidx.room.withTransaction
import java.io.IOException
import java.util.Locale
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.flow.Flow
import kotlinx.coroutines.flow.first
import kotlinx.coroutines.withContext
import okhttp3.OkHttpClient
import okhttp3.Request
import ru.gerrockz.kagi.parser.ShareLinkParser

/**
 * Загрузка и обновление подписок: GET через OkHttp (UA Happ/1.0, заголовки
 * X-HWID / X-Device-Model / X-Device-OS=Android / X-Device-Locale), таймауты 15 с.
 * Замена серверов транзакционная: сетевой сбой/не-2xx/пустой парсинг не трогают
 * сохранённый список.
 *
 * Тексты ошибок — на русском литералами (storage-модуль без ресурсов приложения;
 * как в iOS-референсе App.swift).
 */
class SubscriptionRepository(
    private val context: Context,
    private val db: KagiDatabase,
    private val selectedNodeStore: SelectedNodeStore,
    private val client: OkHttpClient,
) {

    private val subscriptionDao get() = db.subscriptionDao()
    private val serverDao get() = db.serverDao()

    /** Подписки с серверами для экрана серверов. */
    val subscriptions: Flow<List<SubscriptionWithServers>> = subscriptionDao.observeWithServers()

    /** Добавление новой подписки по URL; null — успех, иначе текст ошибки. */
    suspend fun addSubscription(rawUrl: String): String? {
        val url = rawUrl.trim()
        if (!isValidSubscriptionUrl(url)) return ERR_INVALID_URL
        if (subscriptionDao.byUrl(url) != null) return ERR_DUPLICATE
        return fetchParseStore(url, existing = null)
    }

    /**
     * Обновление существующей подписки; null — успех, иначе текст ошибки.
     * После успешной замены серверов восстанавливает выбранный узел: тот же
     * configJson (или то же имя) у новых серверов, иначе сброс выбора.
     */
    suspend fun updateSubscription(subscription: SubscriptionEntity): String? {
        // Снимок выбора ДО транзакции: старые id после замены исчезают из БД,
        // совпадение ищем по configJson/name старого сервера.
        val selectedBefore = selectedNodeStore.selected.first()
        val selectedServerBefore = selectedBefore?.let { serverDao.byId(it.id) }
        val error = fetchParseStore(subscription.url, existing = subscription)
        if (error == null && selectedBefore != null && selectedServerBefore != null &&
            serverDao.byId(selectedBefore.id) == null
        ) {
            restoreSelectionAfterUpdate(selectedServerBefore)
        }
        return error
    }

    /// Выбор после обновления подписки: сервер с тем же configJson, иначе с тем
    /// же именем, иначе сброс. Ручные серверы (subscriptionId = null) обновление
    /// подписки не трогает — их id не исчезают.
    private suspend fun restoreSelectionAfterUpdate(oldServer: ServerEntity) {
        val subscriptionId = oldServer.subscriptionId ?: return
        val newServers = serverDao.bySubscription(subscriptionId)
        val match = newServers.firstOrNull { it.configJson == oldServer.configJson }
            ?: newServers.firstOrNull { it.name == oldServer.name }
        if (match != null) {
            selectedNodeStore.select(match.id, match.name)
        } else {
            selectedNodeStore.clear()
        }
    }

    /** Удаление подписки вместе с её серверами (CASCADE). */
    suspend fun removeSubscription(id: Long) {
        db.withTransaction {
            serverDao.deleteBySubscription(id)
            subscriptionDao.deleteById(id)
        }
        // Если выбранный узел принадлежал подписке — сбрасываем выбор.
        selectedNodeStore.selected.first()?.let { selected ->
            if (serverDao.byId(selected.id) == null) {
                selectedNodeStore.clear()
            }
        }
    }

    private suspend fun fetchParseStore(url: String, existing: SubscriptionEntity?): String? =
        when (val result = fetch(url)) {
            is FetchResult.HttpError -> "Панель вернула HTTP ${result.code}"
            is FetchResult.NetworkError -> "Ошибка сети: ${result.message}"
            FetchResult.TooLarge -> "Ответ подписки слишком большой (>10 МБ)"
            is FetchResult.Ok -> {
                val parsed = ShareLinkParser.parseSubscriptionData(result.body)
                if (parsed.isEmpty()) {
                    // 2xx, но серверов не распознано: сохранённый список не трогаем
                    ERR_EMPTY
                } else {
                    val now = System.currentTimeMillis()
                    db.withTransaction {
                        val subscriptionId = if (existing != null) {
                            subscriptionDao.upsert(existing.copy(lastUpdatedAt = now))
                            existing.id
                        } else {
                            subscriptionDao.upsert(
                                SubscriptionEntity(url = url, name = url, lastUpdatedAt = now)
                            )
                        }
                        serverDao.deleteBySubscription(subscriptionId)
                        serverDao.upsertAll(
                            parsed.mapIndexed { index, server ->
                                ServerEntity(
                                    subscriptionId = subscriptionId,
                                    name = server.name,
                                    description = server.desc,
                                    kind = server.kind,
                                    configJson = server.configJson,
                                    sortIndex = index,
                                )
                            }
                        )
                    }
                    null
                }
            }
        }

    private suspend fun fetch(url: String): FetchResult = withContext(Dispatchers.IO) {
        val request = Request.Builder()
            .url(url)
            // UA, при котором панель отдаёт нужный формат подписки (Happ —
            // полный XRAY_JSON с описаниями хостов)
            .header("User-Agent", USER_AGENT)
            .header(HEADER_HWID, deviceHwid())
            .header(HEADER_DEVICE_MODEL, Build.MODEL ?: "")
            .header(HEADER_DEVICE_OS, "Android")
            .header(HEADER_DEVICE_LOCALE, Locale.getDefault().toString())
            .build()
        try {
            client.newCall(request).execute().use { response ->
                if (!response.isSuccessful) {
                    FetchResult.HttpError(response.code)
                } else {
                    val body = response.body?.bytes() ?: ByteArray(0)
                    // Лимит размера: гигантский ответ не тащим в парсер
                    if (body.size > MAX_SUBSCRIPTION_BYTES) {
                        FetchResult.TooLarge
                    } else {
                        FetchResult.Ok(body)
                    }
                }
            }
        } catch (e: IOException) {
            FetchResult.NetworkError(e.message ?: e.javaClass.simpleName)
        }
    }

    private fun deviceHwid(): String =
        Settings.Secure.getString(context.contentResolver, Settings.Secure.ANDROID_ID) ?: "unknown"

    private fun isValidSubscriptionUrl(url: String): Boolean {
        if (url.isEmpty()) return false
        val uri = Uri.parse(url)
        val scheme = uri.scheme?.lowercase()
        return (scheme == "http" || scheme == "https") && !uri.host.isNullOrEmpty()
    }

    private sealed interface FetchResult {
        class Ok(val body: ByteArray) : FetchResult
        class HttpError(val code: Int) : FetchResult
        class NetworkError(val message: String) : FetchResult
        data object TooLarge : FetchResult
    }

    private companion object {
        const val USER_AGENT = "Happ/1.0"
        const val HEADER_HWID = "X-HWID"
        const val HEADER_DEVICE_MODEL = "X-Device-Model"
        const val HEADER_DEVICE_OS = "X-Device-OS"
        const val HEADER_DEVICE_LOCALE = "X-Device-Locale"
        const val MAX_SUBSCRIPTION_BYTES = 10 * 1024 * 1024

        const val ERR_INVALID_URL = "Некорректный URL подписки"
        const val ERR_DUPLICATE = "Подписка уже добавлена"
        const val ERR_EMPTY = "Подписка пустая: серверы не найдены"
    }
}
