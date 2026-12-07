package ru.gerrockz.kagi.vpn

import kotlinx.coroutines.flow.MutableStateFlow
import kotlinx.coroutines.flow.StateFlow
import kotlinx.coroutines.flow.asStateFlow

/** Состояние VPN-туннеля. Сервис пишет через [VpnStatus.set], UI собирает [VpnStatus.state]. */
sealed interface Status {
    data object Idle : Status
    data object Connecting : Status
    data object Connected : Status
    data object Disconnected : Status
    data class Error(val message: String) : Status
}

object VpnStatus {

    private val _state = MutableStateFlow<Status>(Status.Idle)
    val state: StateFlow<Status> = _state.asStateFlow()

    fun set(status: Status) {
        _state.value = status
    }
}
