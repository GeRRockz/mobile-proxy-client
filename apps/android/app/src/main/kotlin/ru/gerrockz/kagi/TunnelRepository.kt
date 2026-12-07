package ru.gerrockz.kagi

import android.content.Context
import ru.gerrockz.kagi.vpn.KagiVpnService

/** Точка входа UI в VPN: дёргает [KagiVpnService] с конфигом сервера или gate-конфигом. */
object TunnelRepository {

    private const val GATE_CONFIG_ASSET = "gate_direct_config.json"

    /** Подключение к выбранному серверу: полный Xray-конфиг или JSON-обёртка адаптера. */
    fun connect(context: Context, configJson: String) {
        context.startForegroundService(KagiVpnService.connectIntent(context, configJson))
    }

    /** Gate-конфиг из assets (нет выбранного узла; системный рестарт always-on VPN). */
    fun connect(context: Context) {
        val config = context.assets.open(GATE_CONFIG_ASSET).bufferedReader().use { it.readText() }
        connect(context, config)
    }

    fun disconnect(context: Context) {
        context.startService(KagiVpnService.disconnectIntent(context))
    }
}
