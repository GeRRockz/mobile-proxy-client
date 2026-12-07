package ru.gerrockz.kagi

import android.app.Activity
import android.net.VpnService
import android.os.Bundle
import androidx.activity.ComponentActivity
import androidx.activity.compose.setContent
import androidx.activity.enableEdgeToEdge
import androidx.activity.result.contract.ActivityResultContracts
import androidx.lifecycle.lifecycleScope
import androidx.navigation.compose.NavHost
import androidx.navigation.compose.composable
import androidx.navigation.compose.rememberNavController
import kotlinx.coroutines.flow.first
import kotlinx.coroutines.launch
import ru.gerrockz.kagi.storage.KagiStorage
import ru.gerrockz.kagi.ui.MainScreen
import ru.gerrockz.kagi.ui.ServersScreen
import ru.gerrockz.kagi.ui.theme.KagiTheme
import ru.gerrockz.kagi.vpn.Status
import ru.gerrockz.kagi.vpn.VpnStatus

class MainActivity : ComponentActivity() {

    // VpnService.prepare запускается через launcher: системный диалог согласия VPN.
    private val vpnPermissionLauncher =
        registerForActivityResult(ActivityResultContracts.StartActivityForResult()) { result ->
            if (result.resultCode == Activity.RESULT_OK) {
                connectWithSelectedNode()
            } else {
                VpnStatus.set(Status.Error(getString(R.string.vpn_permission_denied)))
            }
        }

    override fun onCreate(savedInstanceState: Bundle?) {
        super.onCreate(savedInstanceState)
        KagiStorage.init(this)
        enableEdgeToEdge()
        setContent {
            KagiTheme {
                val navController = rememberNavController()
                NavHost(navController = navController, startDestination = ROUTE_HOME) {
                    composable(ROUTE_HOME) {
                        MainScreen(
                            onConnectRequest = ::requestConnect,
                            onOpenServers = { navController.navigate(ROUTE_SERVERS) },
                        )
                    }
                    composable(ROUTE_SERVERS) {
                        ServersScreen(onBack = { navController.popBackStack() })
                    }
                }
            }
        }
    }

    private fun requestConnect() {
        val prepareIntent = VpnService.prepare(this)
        if (prepareIntent == null) {
            // Согласие уже дано (always-on VPN или повторный запуск).
            connectWithSelectedNode()
        } else {
            vpnPermissionLauncher.launch(prepareIntent)
        }
    }

    /**
     * Подключение к выбранному узлу. Gate-конфиг — только когда выбранного узла
     * нет в принципе (пустой DataStore). Узел выбран, но отсутствует в БД —
     * ошибка пользователю, без подключения (молчаливый fallback на gate
     * подключил бы к чужому маршруту).
     */
    private fun connectWithSelectedNode() {
        lifecycleScope.launch {
            val node = KagiStorage.selectedNodeStore.selected.first()
            if (node == null) {
                TunnelRepository.connect(this@MainActivity)
                return@launch
            }
            val server = KagiStorage.serverRepository.byId(node.id)
            if (server == null) {
                VpnStatus.set(Status.Error(getString(R.string.error_selected_server_gone)))
                return@launch
            }
            TunnelRepository.connect(this@MainActivity, server.configJson)
        }
    }

    companion object {
        const val ROUTE_HOME = "home"
        const val ROUTE_SERVERS = "servers"
    }
}
