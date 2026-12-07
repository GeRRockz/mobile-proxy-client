package ru.gerrockz.kagi.storage

import android.content.Context
import androidx.datastore.preferences.core.edit
import androidx.datastore.preferences.core.longPreferencesKey
import androidx.datastore.preferences.core.stringPreferencesKey
import androidx.datastore.preferences.preferencesDataStore
import kotlinx.coroutines.flow.Flow
import kotlinx.coroutines.flow.map

private val Context.selectedNodeDataStore by preferencesDataStore(name = "selected_node")

/** Выбранный на экране серверов узел: id + имя (для главного экрана). */
data class SelectedNode(val id: Long, val name: String)

class SelectedNodeStore(context: Context) {

    private val store = context.applicationContext.selectedNodeDataStore

    val selected: Flow<SelectedNode?> = store.data.map { prefs ->
        val id = prefs[KEY_ID]
        val name = prefs[KEY_NAME]
        if (id != null && name != null) SelectedNode(id, name) else null
    }

    suspend fun select(id: Long, name: String) {
        store.edit { prefs ->
            prefs[KEY_ID] = id
            prefs[KEY_NAME] = name
        }
    }

    suspend fun clear() {
        store.edit { prefs ->
            prefs.remove(KEY_ID)
            prefs.remove(KEY_NAME)
        }
    }

    private companion object {
        val KEY_ID = longPreferencesKey("server_id")
        val KEY_NAME = stringPreferencesKey("server_name")
    }
}
