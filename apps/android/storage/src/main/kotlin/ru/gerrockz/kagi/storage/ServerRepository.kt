package ru.gerrockz.kagi.storage

import kotlinx.coroutines.flow.Flow
import kotlinx.coroutines.flow.first
import ru.gerrockz.kagi.parser.ImportReport
import ru.gerrockz.kagi.parser.SavedServer
import ru.gerrockz.kagi.parser.ShareLinkParser

/** Ручные серверы (подписка «Вручную», subscriptionId = null): ссылки, выборка, удаление. */
class ServerRepository(
    private val db: KagiDatabase,
    private val selectedNodeStore: SelectedNodeStore,
) {

    private val serverDao get() = db.serverDao()

    val manualServers: Flow<List<ServerEntity>> = serverDao.observeManual()

    suspend fun byId(id: Long): ServerEntity? = serverDao.byId(id)

    /** Одиночная share-ссылка или многострочная паста -> ручные серверы. */
    suspend fun addManualLinks(text: String): ImportReport {
        val imported = mutableListOf<SavedServer>()
        val skipped = mutableListOf<String>()
        for (token in text.split(Regex("\\s+"))) {
            val candidate = token.trim()
            if (!candidate.contains("://")) continue
            val server = ShareLinkParser.makeSavedServerFromShareLink(candidate)
            if (server != null) {
                imported.add(server)
            } else {
                skipped.add(candidate)
            }
        }
        if (imported.isNotEmpty()) {
            var sortIndex = (serverDao.maxManualSortIndex() ?: -1) + 1
            serverDao.upsertAll(
                imported.map { server ->
                    ServerEntity(
                        subscriptionId = null,
                        name = server.name,
                        description = server.desc,
                        kind = server.kind,
                        configJson = server.configJson,
                        sortIndex = sortIndex++,
                    )
                }
            )
        }
        return ImportReport(imported = imported.size, skipped = skipped)
    }

    /** Удаление сервера; выбор сбрасывается, если удалён выбранный узел. */
    suspend fun delete(server: ServerEntity) {
        selectedNodeStore.selected.first()?.let { selected ->
            if (selected.id == server.id) {
                selectedNodeStore.clear()
            }
        }
        serverDao.delete(server)
    }
}
