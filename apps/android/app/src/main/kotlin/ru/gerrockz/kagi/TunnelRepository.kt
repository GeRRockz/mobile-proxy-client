package ru.gerrockz.kagi

import android.content.Context
import ru.gerrockz.kagi.vpn.KagiVpnService

/** Точка входа UI в VPN: читает gate-конфиг и дёргает [KagiVpnService]. */
object TunnelRepository {

    private const val GATE_CONFIG_ASSET = "gate_direct_config.json"

    fun connect(context: Context) {
        val config = context.assets.open(GATE_CONFIG_ASSET).bufferedReader().use { it.readText() }
        context.startForegroundService(KagiVpnService.connectIntent(context, config))
    }

    fun disconnect(context: Context) {
        context.startService(KagiVpnService.disconnectIntent(context))
    }
}
