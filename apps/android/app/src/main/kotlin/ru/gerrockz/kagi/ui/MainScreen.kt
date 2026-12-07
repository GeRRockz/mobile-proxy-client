package ru.gerrockz.kagi.ui

import androidx.compose.foundation.Canvas
import androidx.compose.foundation.layout.Arrangement
import androidx.compose.foundation.layout.Column
import androidx.compose.foundation.layout.Spacer
import androidx.compose.foundation.layout.fillMaxSize
import androidx.compose.foundation.layout.height
import androidx.compose.foundation.layout.size
import androidx.compose.material3.FilledIconButton
import androidx.compose.material3.MaterialTheme
import androidx.compose.material3.Text
import androidx.compose.runtime.Composable
import androidx.compose.ui.Alignment
import androidx.compose.ui.Modifier
import androidx.compose.ui.geometry.Offset
import androidx.compose.ui.geometry.Size
import androidx.compose.ui.graphics.Color
import androidx.compose.ui.graphics.StrokeCap
import androidx.compose.ui.graphics.drawscope.Stroke
import androidx.compose.ui.res.stringResource
import androidx.compose.ui.semantics.contentDescription
import androidx.compose.ui.semantics.semantics
import androidx.compose.ui.unit.dp
import ru.gerrockz.kagi.R

@Composable
fun MainScreen(modifier: Modifier = Modifier) {
    Column(
        modifier = modifier.fillMaxSize(),
        horizontalAlignment = Alignment.CenterHorizontally,
        verticalArrangement = Arrangement.Center,
    ) {
        ConnectButton(onClick = { /* TODO(этап 6.1): запуск KagiVpnService */ })
        Spacer(Modifier.height(32.dp))
        Text(
            text = stringResource(R.string.status_disconnected),
            style = MaterialTheme.typography.titleMedium,
        )
        Spacer(Modifier.height(8.dp))
        Text(
            text = stringResource(R.string.node_none),
            style = MaterialTheme.typography.bodyMedium,
            color = MaterialTheme.colorScheme.onSurfaceVariant,
        )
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
