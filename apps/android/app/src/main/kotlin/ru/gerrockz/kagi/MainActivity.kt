package ru.gerrockz.kagi

import android.os.Bundle
import androidx.activity.ComponentActivity
import androidx.activity.compose.setContent
import androidx.activity.enableEdgeToEdge
import ru.gerrockz.kagi.ui.MainScreen
import ru.gerrockz.kagi.ui.theme.KagiTheme

class MainActivity : ComponentActivity() {

    override fun onCreate(savedInstanceState: Bundle?) {
        super.onCreate(savedInstanceState)
        enableEdgeToEdge()
        setContent {
            KagiTheme {
                MainScreen()
            }
        }
    }
}
