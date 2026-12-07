package ru.gerrockz.kagi.ui

import androidx.compose.foundation.Canvas
import androidx.compose.foundation.layout.Arrangement
import androidx.compose.foundation.layout.Column
import androidx.compose.foundation.layout.Spacer
import androidx.compose.foundation.layout.fillMaxSize
import androidx.compose.foundation.layout.height
import androidx.compose.foundation.layout.size
import androidx.compose.material3.Button
import androidx.compose.material3.CircularProgressIndicator
import androidx.compose.material3.FilledIconButton
import androidx.compose.material3.MaterialTheme
import androidx.compose.material3.Text
import androidx.compose.material3.TextButton
import androidx.compose.runtime.Composable
import androidx.compose.runtime.getValue
import androidx.compose.ui.Alignment
import androidx.compose.ui.Modifier
import androidx.compose.ui.geometry.Offset
import androidx.compose.ui.geometry.Size
import androidx.compose.ui.graphics.Color
import androidx.compose.ui.graphics.StrokeCap
import androidx.compose.ui.graphics.drawscope.Stroke
import androidx.compose.ui.platform.LocalContext
import androidx.compose.ui.res.stringResource
import androidx.compose.ui.semantics.contentDescription
import androidx.compose.ui.semantics.semantics
import androidx.compose.ui.unit.dp
import androidx.lifecycle.compose.collectAsStateWithLifecycle
import ru.gerrockz.kagi.R
import ru.gerrockz.kagi.TunnelRepository
import ru.gerrockz.kagi.storage.KagiStorage
import ru.gerrockz.kagi.vpn.Status
import ru.gerrockz.kagi.vpn.VpnStatus

@Composable
fun MainScreen(
    onConnectRequest: () -> Unit,
    onOpenServers: () -> Unit,
    modifier: Modifier = Modifier,
) {
    val status by VpnStatus.state.collectAsStateWithLifecycle()
    val selectedNode by KagiStorage.selectedNodeStore.selected.collectAsStateWithLifecycle(initialValue = null)
    val context = LocalContext.current

    Column(
        modifier = modifier.fillMaxSize(),
        horizontalAlignment = Alignment.CenterHorizontally,
        verticalArrangement = Arrangement.Center,
    ) {
        when (val s = status) {
            Status.Connecting -> CircularProgressIndicator()
            Status.Connected -> Button(onClick = { TunnelRepository.disconnect(context) }) {
                Text(stringResource(R.string.action_disconnect))
            }
            is Status.Error -> {
                Text(
                    text = stringResource(R.string.status_error_template, s.message),
                    style = MaterialTheme.typography.titleMedium,
                    color = MaterialTheme.colorScheme.error,
                )
                Spacer(Modifier.height(32.dp))
                ConnectButton(onClick = onConnectRequest)
            }
            else -> ConnectButton(onClick = onConnectRequest)
        }
        Spacer(Modifier.height(32.dp))
        Text(
            text = when (status) {
                Status.Connecting -> stringResource(R.string.status_connecting)
                Status.Connected -> stringResource(R.string.status_connected)
                else -> stringResource(R.string.status_disconnected)
            },
            style = MaterialTheme.typography.titleMedium,
        )
        Spacer(Modifier.height(8.dp))
        Text(
            text = selectedNode?.let { stringResource(R.string.node_selected_template, it.name) }
                ?: stringResource(R.string.node_none),
            style = MaterialTheme.typography.bodyMedium,
            color = MaterialTheme.colorScheme.onSurfaceVariant,
        )
        TextButton(onClick = onOpenServers) {
            Text(stringResource(R.string.servers_open))
        }
    }
}

@Composable
private fun ConnectButton(onClick: () -> Unit, modifier: Modifier = Modifier) {
    val description = stringResource(R.string.cd_connect_button)
    FilledIconButton(
        onClick = onClick,
        modifier = modifier.size(176.dp),
        shape = androidx.compose.foundation.shape.CircleShape,
    ) {
        PowerIcon(
            modifier = Modifier.size(56.dp),
            tint = MaterialTheme.colorScheme.onPrimary,
            description = description,
        )
    }
}

@Composable
private fun PowerIcon(modifier: Modifier, tint: Color, description: String) {
    Canvas(modifier = modifier.semantics { contentDescription = description }) {
        val strokeWidth = 7.dp.toPx()
        val radius = (size.minDimension - strokeWidth) / 2
        val arcSize = Size(radius * 2, radius * 2)
        val topLeft = Offset((size.width - arcSize.width) / 2, (size.height - arcSize.height) / 2)
        val gapHalf = 35f
        drawArc(
            color = tint,
            startAngle = -90f + gapHalf,
            sweepAngle = 360f - gapHalf * 2,
            useCenter = false,
            topLeft = topLeft,
            size = arcSize,
            style = Stroke(width = strokeWidth, cap = StrokeCap.Round),
        )
        drawLine(
            color = tint,
            start = Offset(size.width / 2, topLeft.y),
            end = Offset(size.width / 2, size.height / 2),
            strokeWidth = strokeWidth,
            cap = StrokeCap.Round,
        )
    }
}
