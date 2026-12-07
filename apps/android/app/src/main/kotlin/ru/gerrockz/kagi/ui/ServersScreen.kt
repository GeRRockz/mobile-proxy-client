package ru.gerrockz.kagi.ui

import android.text.format.DateFormat
import java.text.DateFormat as TextDateFormat
import androidx.compose.foundation.ExperimentalFoundationApi
import androidx.compose.foundation.combinedClickable
import androidx.compose.foundation.layout.Arrangement
import androidx.compose.foundation.layout.Column
import androidx.compose.foundation.layout.PaddingValues
import androidx.compose.foundation.layout.Row
import androidx.compose.foundation.layout.Spacer
import androidx.compose.foundation.layout.fillMaxSize
import androidx.compose.foundation.layout.fillMaxWidth
import androidx.compose.foundation.layout.height
import androidx.compose.foundation.layout.padding
import androidx.compose.foundation.layout.size
import androidx.compose.foundation.layout.width
import androidx.compose.foundation.lazy.LazyColumn
import androidx.compose.foundation.lazy.items
import androidx.compose.material.icons.Icons
import androidx.compose.material.icons.automirrored.filled.ArrowBack
import androidx.compose.material.icons.filled.Add
import androidx.compose.material.icons.filled.Check
import androidx.compose.material.icons.filled.Refresh
import androidx.compose.material3.AlertDialog
import androidx.compose.material3.CircularProgressIndicator
import androidx.compose.material3.ExperimentalMaterial3Api
import androidx.compose.material3.FilterChip
import androidx.compose.material3.FloatingActionButton
import androidx.compose.material3.Icon
import androidx.compose.material3.IconButton
import androidx.compose.material3.MaterialTheme
import androidx.compose.material3.OutlinedTextField
import androidx.compose.material3.Scaffold
import androidx.compose.material3.Surface
import androidx.compose.material3.Text
import androidx.compose.material3.TextButton
import androidx.compose.material3.TopAppBar
import androidx.compose.runtime.Composable
import androidx.compose.runtime.getValue
import androidx.compose.runtime.mutableStateListOf
import androidx.compose.runtime.mutableStateMapOf
import androidx.compose.runtime.mutableStateOf
import androidx.compose.runtime.remember
import androidx.compose.runtime.rememberCoroutineScope
import androidx.compose.runtime.setValue
import androidx.compose.ui.Alignment
import androidx.compose.ui.Modifier
import androidx.compose.ui.platform.LocalContext
import androidx.compose.ui.res.stringResource
import androidx.compose.ui.text.font.FontWeight
import androidx.compose.ui.unit.dp
import androidx.lifecycle.compose.collectAsStateWithLifecycle
import java.util.Date
import kotlinx.coroutines.launch
import ru.gerrockz.kagi.R
import ru.gerrockz.kagi.parser.ServerKind
import ru.gerrockz.kagi.storage.KagiStorage
import ru.gerrockz.kagi.storage.ServerEntity
import ru.gerrockz.kagi.storage.SubscriptionEntity

/**
 * Экран серверов: секции = подписки (заголовок + обновление) и «Вручную».
 * Тап — выбор узла (SelectedNodeStore) и возврат назад; долгий тап — удаление
 * сервера/подписки с подтверждением; FAB — диалог добавления подписки/ссылки.
 */
@OptIn(ExperimentalMaterial3Api::class)
@Composable
fun ServersScreen(onBack: () -> Unit, modifier: Modifier = Modifier) {
    val scope = rememberCoroutineScope()
    val subscriptions by KagiStorage.subscriptionRepository.subscriptions
        .collectAsStateWithLifecycle(initialValue = emptyList())
    val manualServers by KagiStorage.serverRepository.manualServers
        .collectAsStateWithLifecycle(initialValue = emptyList())
    val selectedNode by KagiStorage.selectedNodeStore.selected
        .collectAsStateWithLifecycle(initialValue = null)

    var showAddDialog by remember { mutableStateOf(false) }
    var serverToDelete by remember { mutableStateOf<ServerEntity?>(null) }
    var subscriptionToDelete by remember { mutableStateOf<SubscriptionEntity?>(null) }

    val updatingIds = remember { mutableStateListOf<Long>() }
    val updateErrors = remember { mutableStateMapOf<Long, String>() }

    Scaffold(
        modifier = modifier,
        topBar = {
            TopAppBar(
                title = { Text(stringResource(R.string.servers_title)) },
                navigationIcon = {
                    IconButton(onClick = onBack) {
                        Icon(
                            Icons.AutoMirrored.Filled.ArrowBack,
                            contentDescription = stringResource(R.string.cd_back),
                        )
                    }
                },
            )
        },
        floatingActionButton = {
            FloatingActionButton(onClick = { showAddDialog = true }) {
                Icon(
                    Icons.Default.Add,
                    contentDescription = stringResource(R.string.cd_servers_add),
                )
            }
        },
    ) { padding ->
        LazyColumn(
            modifier = Modifier
                .fillMaxSize()
                .padding(padding),
            contentPadding = PaddingValues(vertical = 8.dp),
        ) {
            if (subscriptions.isEmpty() && manualServers.isEmpty()) {
                item(key = "empty-hint") {
                    Text(
                        text = stringResource(R.string.servers_empty_hint),
                        style = MaterialTheme.typography.bodyMedium,
                        color = MaterialTheme.colorScheme.onSurfaceVariant,
                        modifier = Modifier.padding(16.dp),
                    )
                }
            }
            subscriptions.forEach { entry ->
                item(key = "sub-${entry.subscription.id}") {
                    SubscriptionHeader(
                        subscription = entry.subscription,
                        updating = entry.subscription.id in updatingIds,
                        error = updateErrors[entry.subscription.id],
                        onUpdate = {
                            scope.launch {
                                updatingIds.add(entry.subscription.id)
                                val error =
                                    KagiStorage.subscriptionRepository.updateSubscription(entry.subscription)
                                if (error != null) {
                                    updateErrors[entry.subscription.id] = error
                                } else {
                                    updateErrors.remove(entry.subscription.id)
                                }
                                updatingIds.remove(entry.subscription.id)
                            }
                        },
                        onLongClick = { subscriptionToDelete = entry.subscription },
                    )
                }
                items(entry.servers, key = { "server-${it.id}" }) { server ->
                    ServerRow(
                        server = server,
                        selected = selectedNode?.id == server.id,
                        onClick = {
                            scope.launch {
                                KagiStorage.selectedNodeStore.select(server.id, server.name)
                                onBack()
                            }
                        },
                        onLongClick = { serverToDelete = server },
                    )
                }
            }
            item(key = "manual-header") {
                ManualSectionHeader()
            }
            items(manualServers, key = { "server-${it.id}" }) { server ->
                ServerRow(
                    server = server,
                    selected = selectedNode?.id == server.id,
                    onClick = {
                        scope.launch {
                            KagiStorage.selectedNodeStore.select(server.id, server.name)
                            onBack()
                        }
                    },
                    onLongClick = { serverToDelete = server },
                )
            }
        }
    }

    if (showAddDialog) {
        AddServerDialog(onDismiss = { showAddDialog = false })
    }

    serverToDelete?.let { server ->
        AlertDialog(
            onDismissRequest = { serverToDelete = null },
            text = {
                Text(stringResource(R.string.servers_delete_server_template, server.name))
            },
            confirmButton = {
                TextButton(onClick = {
                    scope.launch { KagiStorage.serverRepository.delete(server) }
                    serverToDelete = null
                }) {
                    Text(stringResource(R.string.action_delete))
                }
            },
            dismissButton = {
                TextButton(onClick = { serverToDelete = null }) {
                    Text(stringResource(R.string.action_cancel))
                }
            },
        )
    }

    subscriptionToDelete?.let { subscription ->
        AlertDialog(
            onDismissRequest = { subscriptionToDelete = null },
            text = {
                Text(stringResource(R.string.servers_delete_subscription_template, subscription.name))
            },
            confirmButton = {
                TextButton(onClick = {
                    scope.launch { KagiStorage.subscriptionRepository.removeSubscription(subscription.id) }
                    subscriptionToDelete = null
                }) {
                    Text(stringResource(R.string.action_delete))
                }
            },
            dismissButton = {
                TextButton(onClick = { subscriptionToDelete = null }) {
                    Text(stringResource(R.string.action_cancel))
                }
            },
        )
    }
}

@Composable
private fun updatedText(lastUpdatedAt: Long?): String =
    if (lastUpdatedAt == null) {
        stringResource(R.string.servers_never_updated)
    } else {
        TextDateFormat.getDateTimeInstance(TextDateFormat.SHORT, TextDateFormat.SHORT).format(Date(lastUpdatedAt))
    }

@OptIn(ExperimentalFoundationApi::class)
@Composable
private fun SubscriptionHeader(
    subscription: SubscriptionEntity,
    updating: Boolean,
    error: String?,
    onUpdate: () -> Unit,
    onLongClick: () -> Unit,
) {
    Column(
        modifier = Modifier
            .fillMaxWidth()
            .combinedClickable(onClick = {}, onLongClick = onLongClick)
            .padding(horizontal = 16.dp, vertical = 8.dp),
    ) {
        Row(verticalAlignment = Alignment.CenterVertically) {
            Text(
                text = subscription.name,
                style = MaterialTheme.typography.titleSmall,
                fontWeight = FontWeight.Bold,
                modifier = Modifier.weight(1f),
            )
            if (updating) {
                CircularProgressIndicator(
                    modifier = Modifier.size(22.dp),
                    strokeWidth = 2.dp,
                )
            } else {
                IconButton(onClick = onUpdate) {
                    Icon(
                        Icons.Default.Refresh,
                        contentDescription = stringResource(R.string.cd_update_subscription),
                    )
                }
            }
        }
        Text(
            text = stringResource(
                R.string.servers_updated_template,
                updatedText(subscription.lastUpdatedAt),
            ),
            style = MaterialTheme.typography.bodySmall,
            color = MaterialTheme.colorScheme.onSurfaceVariant,
        )
        if (error != null) {
            Text(
                text = error,
                style = MaterialTheme.typography.bodySmall,
                color = MaterialTheme.colorScheme.error,
            )
        }
    }
}

@Composable
private fun ManualSectionHeader() {
    Text(
        text = stringResource(R.string.servers_manual),
        style = MaterialTheme.typography.titleSmall,
        fontWeight = FontWeight.Bold,
        modifier = Modifier.padding(horizontal = 16.dp, vertical = 8.dp),
    )
}

@OptIn(ExperimentalFoundationApi::class)
@Composable
private fun ServerRow(
    server: ServerEntity,
    selected: Boolean,
    onClick: () -> Unit,
    onLongClick: () -> Unit,
) {
    Row(
        verticalAlignment = Alignment.CenterVertically,
        modifier = Modifier
            .fillMaxWidth()
            .combinedClickable(onClick = onClick, onLongClick = onLongClick)
            .padding(horizontal = 16.dp, vertical = 12.dp),
    ) {
        Column(modifier = Modifier.weight(1f)) {
            Text(server.name, style = MaterialTheme.typography.bodyLarge)
            val description = server.description
            if (!description.isNullOrEmpty()) {
                Text(
                    text = description,
                    style = MaterialTheme.typography.bodySmall,
                    color = MaterialTheme.colorScheme.onSurfaceVariant,
                )
            }
        }
        KindBadge(server.kind)
        if (selected) {
            Spacer(Modifier.width(8.dp))
            Icon(
                Icons.Default.Check,
                contentDescription = null,
                tint = MaterialTheme.colorScheme.primary,
            )
        }
    }
}

@Composable
private fun KindBadge(kind: ServerKind) {
    val label = stringResource(
        when (kind) {
            ServerKind.XRAY -> R.string.kind_xray
            ServerKind.NAIVE -> R.string.kind_naive
            ServerKind.MIERU -> R.string.kind_mieru
            ServerKind.OPENFLUX -> R.string.kind_openflux
        }
    )
    Surface(
        color = MaterialTheme.colorScheme.surfaceVariant,
        shape = MaterialTheme.shapes.small,
    ) {
        Text(
            text = label,
            style = MaterialTheme.typography.labelSmall,
            modifier = Modifier.padding(horizontal = 6.dp, vertical = 2.dp),
        )
    }
}

private enum class AddTab { SUBSCRIPTION, LINK }

@Composable
private fun AddServerDialog(onDismiss: () -> Unit) {
    val scope = rememberCoroutineScope()
    val context = LocalContext.current
    var tab by remember { mutableStateOf(AddTab.SUBSCRIPTION) }
    var text by remember { mutableStateOf("") }
    var busy by remember { mutableStateOf(false) }
    var error by remember { mutableStateOf<String?>(null) }

    AlertDialog(
        onDismissRequest = { if (!busy) onDismiss() },
        title = {
            Text(
                stringResource(
                    if (tab == AddTab.SUBSCRIPTION) {
                        R.string.servers_add_subscription
                    } else {
                        R.string.servers_add_link
                    }
                )
            )
        },
        text = {
            Column {
                Row(horizontalArrangement = Arrangement.spacedBy(8.dp)) {
                    FilterChip(
                        selected = tab == AddTab.SUBSCRIPTION,
                        onClick = { tab = AddTab.SUBSCRIPTION; error = null },
                        label = { Text(stringResource(R.string.servers_tab_subscription)) },
                    )
                    FilterChip(
                        selected = tab == AddTab.LINK,
                        onClick = { tab = AddTab.LINK; error = null },
                        label = { Text(stringResource(R.string.servers_tab_link)) },
                    )
                }
                Spacer(Modifier.height(12.dp))
                OutlinedTextField(
                    value = text,
                    onValueChange = { text = it; error = null },
                    label = {
                        Text(
                            stringResource(
                                if (tab == AddTab.SUBSCRIPTION) {
                                    R.string.servers_hint_subscription_url
                                } else {
                                    R.string.servers_hint_share_link
                                }
                            )
                        )
                    },
                    singleLine = true,
                    modifier = Modifier.fillMaxWidth(),
                )
                if (error != null) {
                    Spacer(Modifier.height(8.dp))
                    Text(
                        text = error!!,
                        style = MaterialTheme.typography.bodySmall,
                        color = MaterialTheme.colorScheme.error,
                    )
                }
            }
        },
        confirmButton = {
            TextButton(
                enabled = !busy && text.isNotBlank(),
                onClick = {
                    scope.launch {
                        busy = true
                        if (tab == AddTab.SUBSCRIPTION) {
                            val result = KagiStorage.subscriptionRepository.addSubscription(text)
                            if (result == null) {
                                onDismiss()
                            } else {
                                error = result
                            }
                        } else {
                            val report = KagiStorage.serverRepository.addManualLinks(text)
                            if (report.imported > 0) {
                                onDismiss()
                            } else {
                                error = context.getString(R.string.servers_error_link)
                            }
                        }
                        busy = false
                    }
                },
            ) {
                Text(stringResource(R.string.servers_action_add))
            }
        },
        dismissButton = {
            TextButton(onClick = onDismiss, enabled = !busy) {
                Text(stringResource(R.string.action_cancel))
            }
        },
    )
}
