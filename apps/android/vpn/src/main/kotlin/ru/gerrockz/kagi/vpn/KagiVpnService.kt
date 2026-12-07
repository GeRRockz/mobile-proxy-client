package ru.gerrockz.kagi.vpn

import android.content.Intent
import android.net.VpnService

class KagiVpnService : VpnService() {

    override fun onStartCommand(intent: Intent?, flags: Int, startId: Int): Int {
        // TODO(этап 6.1): foreground-режим, Builder+protect(), передача TUN fd
        // в TunnelCore.setTunFd() и запуск туннеля через ядро.
        return START_STICKY
    }
}
