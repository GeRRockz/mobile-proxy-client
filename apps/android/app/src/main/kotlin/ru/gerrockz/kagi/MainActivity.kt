package ru.gerrockz.kagi

import android.app.Activity
import android.net.VpnService
import android.os.Bundle
import androidx.activity.ComponentActivity
import androidx.activity.compose.setContent
import androidx.activity.enableEdgeToEdge
import androidx.activity.result.contract.ActivityResultContracts
import ru.gerrockz.kagi.ui.MainScreen
import ru.gerrockz.kagi.ui.theme.KagiTheme
import ru.gerrockz.kagi.vpn.Status
import ru.gerrockz.kagi.vpn.VpnStatus

class MainActivity : ComponentActivity() {

    // VpnService.prepare запускается через launcher: системный диалог согласия VPN.
    private val vpnPermissionLauncher =
        registerForActivityResult(ActivityResultContracts.StartActivityForResult()) { result ->
            if (result.resultCode == Activity.RESULT_OK) {
                TunnelRepository.connect(this)
            } else {
                VpnStatus.set(Status.Error(getString(R.string.vpn_permission_denied)))
            }
        }

    override fun onCreate(savedInstanceState: Bundle?) {
        super.onCreate(savedInstanceState)
        enableEdgeToEdge()
        setContent {
            KagiTheme {
                MainScreen(onConnectRequest = ::requestConnect)
            }
        }
    }

    private fun requestConnect() {
        val prepareIntent = VpnService.prepare(this)
        if (prepareIntent == null) {
            // Согласие уже дано (always-on VPN или повторный запуск).
            TunnelRepository.connect(this)
        } else {
            vpnPermissionLauncher.launch(prepareIntent)
        }
    }
}
