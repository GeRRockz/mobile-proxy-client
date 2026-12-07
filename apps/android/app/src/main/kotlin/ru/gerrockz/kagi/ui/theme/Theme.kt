package ru.gerrockz.kagi.ui.theme

import androidx.compose.foundation.isSystemInDarkTheme
import androidx.compose.material3.MaterialTheme
import androidx.compose.material3.darkColorScheme
import androidx.compose.material3.lightColorScheme
import androidx.compose.runtime.Composable
import androidx.compose.ui.graphics.Color

private val DarkColors = darkColorScheme(
    primary = Color(0xFFDCE2EA),
    onPrimary = Color(0xFF0B0D10),
    secondary = Color(0xFF9AA4B2),
    onSecondary = Color(0xFF0B0D10),
    background = Color(0xFF0B0D10),
    onBackground = Color(0xFFDCE2EA),
    surface = Color(0xFF15181D),
    onSurface = Color(0xFFDCE2EA),
    surfaceVariant = Color(0xFF1F242B),
    onSurfaceVariant = Color(0xFF9AA4B2),
)

private val LightColors = lightColorScheme(
    primary = Color(0xFF3C4654),
    onPrimary = Color(0xFFFFFFFF),
    secondary = Color(0xFF5A6472),
    onSecondary = Color(0xFFFFFFFF),
    background = Color(0xFFF3F5F8),
    onBackground = Color(0xFF17191D),
    surface = Color(0xFFFFFFFF),
    onSurface = Color(0xFF17191D),
    surfaceVariant = Color(0xFFE2E6EC),
    onSurfaceVariant = Color(0xFF5A6472),
)

@Composable
fun KagiTheme(
    darkTheme: Boolean = isSystemInDarkTheme(),
    content: @Composable () -> Unit,
) {
    MaterialTheme(
        colorScheme = if (darkTheme) DarkColors else LightColors,
        content = content,
    )
}
