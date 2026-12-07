package ru.gerrockz.kagi.vpn

import android.app.Notification
import android.app.NotificationChannel
import android.app.NotificationManager
import android.content.Context
import android.content.Intent
import android.content.pm.PackageManager
import android.content.pm.ServiceInfo
import android.net.VpnService
import android.os.Build
import android.os.IBinder
import android.os.ParcelFileDescriptor
import androidx.core.app.NotificationCompat
import androidx.core.app.NotificationManagerCompat
import androidx.core.app.ServiceCompat
import java.io.IOException
import kotlinx.coroutines.CoroutineScope
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.Job
import kotlinx.coroutines.SupervisorJob
import kotlinx.coroutines.cancel
import kotlinx.coroutines.isActive
import kotlinx.coroutines.launch
import kotlinx.coroutines.sync.Mutex
import kotlinx.coroutines.sync.withLock
import ru.gerrockz.kagi.corebridge.TunnelCore

/**
 * VPN-сервис Kagi: поднимает TUN-интерфейс через [VpnService.Builder],
 * передаёт его fd в Go-ядро ([TunnelCore.setTunFd]) и запускает Xray
 * ([TunnelCore.startXray]) с gate-конфигом.
 *
 * Upstream-сокеты ядра не заворачиваются обратно в VPN через
 * [VpnService.Builder.addDisallowedApplication] — весь UID приложения
 * исключён из маршрутизации туннеля (процессный аналог protect()).
 *
 * Connect/disconnect сериализованы [tunnelMutex]: cleanup не может разорвать
 * fd между establish() и startXray(). onDestroy не ждёт корутин — он лишь
 * выставляет [destroyed] и переносит остановку ядра/закрытие fd в
 * [shutdownScope], а корутины подключения перед публикацией статуса
 * проверяют, не поздно ли уже.
 */
class KagiVpnService : VpnService() {

    private val scope = CoroutineScope(SupervisorJob() + Dispatchers.IO)

    // Переживает onDestroy: stopXray() — блокирующий JNI-вызов, его нельзя
    // делать на main-потоке из onDestroy, поэтому гасим ядро здесь, а fd
    // закрываем после остановки ядра (внутри одной корутины — это и есть
    // «с ожиданием перед close»).
    private val shutdownScope = CoroutineScope(SupervisorJob() + Dispatchers.IO)

    private val tunnelMutex = Mutex()

    @Volatile
    private var destroyed = false
    private var connectJob: Job? = null
    private var tunInterface: ParcelFileDescriptor? = null

    override fun onCreate() {
        super.onCreate()
        createNotificationChannel()
    }

    override fun onStartCommand(intent: Intent?, flags: Int, startId: Int): Int {
        when (intent?.action) {
            // SERVICE_INTERFACE — системный рестарт для always-on VPN:
            // конфига в интенте нет, читаем gate-конфиг из assets сами.
            ACTION_CONNECT, VpnService.SERVICE_INTERFACE -> {
                val config = intent.getStringExtra(EXTRA_CONFIG)
                // Foreground-промоушен синхронно, до корутины: у системы ~5 секунд
                // с момента старта сервиса, иначе ForegroundServiceDidNotStartException.
                ServiceCompat.startForeground(
                    this,
                    NOTIFICATION_ID,
                    buildNotification(R.string.vpn_notification_connecting),
                    ServiceInfo.FOREGROUND_SERVICE_TYPE_SYSTEM_EXEMPTED,
                )
                if (connectJob?.isActive == true) return START_NOT_STICKY
                VpnStatus.set(Status.Connecting)
                connectJob = scope.launch {
                    tunnelMutex.withLock {
                        val cfg = config ?: try {
                            loadGateConfig()
                        } catch (e: IOException) {
                            VpnStatus.set(Status.Error(getString(R.string.vpn_error_config)))
                            stopSelf()
                            return@withLock
                        }
                        connect(cfg)
                    }
                }
            }
            ACTION_DISCONNECT -> scope.launch {
                tunnelMutex.withLock { disconnect() }
            }
            else -> stopSelf()
        }
        return START_NOT_STICKY
    }

    override fun onDestroy() {
        destroyed = true
        scope.cancel()
        ServiceCompat.stopForeground(this, ServiceCompat.STOP_FOREGROUND_REMOVE)
        shutdownScope.launch {
            TunnelCore.stopXray()
            tunInterface?.close()
            tunInterface = null
        }
        // Error не затираем: это финальный статус, который видит пользователь.
        if (VpnStatus.state.value !is Status.Error) {
            VpnStatus.set(Status.Disconnected)
        }
        super.onDestroy()
    }

    override fun onBind(intent: Intent): IBinder? = super.onBind(intent)

    private fun connect(config: String) {
        if (TunnelCore.xrayRunning()) {
            VpnStatus.set(Status.Connected)
            updateStatusNotification(R.string.vpn_notification_connected)
            return
        }
        // Тумблер IPv6 — позже (этап 6.2); пока всегда блокируем: пакеты ::/0
        // попадают в туннель и фейлятся на blackhole-правиле ядра, ОС уходит на IPv4.
        TunnelCore.setIPv6Block(true)

        val builder = Builder()
            .addAddress("10.0.0.2", 24)
            .addRoute("0.0.0.0", 0)
            .addAddress("fd00::2", 64)
            .addRoute("::", 0)
            .addDnsServer("1.1.1.1")
            .setMtu(1500)
            .setSession(SESSION_NAME)
            .addDisallowedApplication(packageName)

        val tun = builder.establish()
        if (tun == null) {
            VpnStatus.set(Status.Error(getString(R.string.vpn_error_interface)))
            stopSelf()
            return
        }
        tunInterface = tun
        TunnelCore.setTunFd(tun.fd)
        TunnelCore.setXrayAssetPath(filesDir.absolutePath)

        val err = TunnelCore.startXray(config)
        if (err != null) {
            VpnStatus.set(Status.Error(err))
            stopCoreAndCloseTun()
            stopSelf()
            return
        }

        // onDestroy мог пройти, пока ядро стартовало: публиковать Connected
        // поздно — гасим поднятое ядро и fd, статус выставит onDestroy.
        if (destroyed || !scope.isActive) {
            stopCoreAndCloseTun()
            return
        }

        VpnStatus.set(Status.Connected)
        updateStatusNotification(R.string.vpn_notification_connected)
    }

    private fun disconnect() {
        stopCoreAndCloseTun()
        ServiceCompat.stopForeground(this, ServiceCompat.STOP_FOREGROUND_REMOVE)
        // onDestroy уже выставил статус — не публикуем поверх.
        if (!destroyed) {
            VpnStatus.set(Status.Disconnected)
        }
        stopSelf()
    }

    /** Блокирующая остановка ядра + закрытие fd. Только из IO-корутин под [tunnelMutex]. */
    private fun stopCoreAndCloseTun() {
        TunnelCore.stopXray()
        tunInterface?.close()
        tunInterface = null
    }

    private fun createNotificationChannel() {
        val channel = NotificationChannel(
            CHANNEL_ID,
            getString(R.string.vpn_channel_name),
            NotificationManager.IMPORTANCE_LOW,
        )
        getSystemService(NotificationManager::class.java).createNotificationChannel(channel)
    }

    private fun buildNotification(textRes: Int): Notification =
        NotificationCompat.Builder(this, CHANNEL_ID)
            .setSmallIcon(R.drawable.ic_vpn_notification)
            .setContentTitle(getString(R.string.vpn_notification_title))
            .setContentText(getString(textRes))
            .setOngoing(true)
            .setCategory(NotificationCompat.CATEGORY_SERVICE)
            .build()

    private fun updateStatusNotification(textRes: Int) {
        if (destroyed) return
        val notification = buildNotification(textRes)
        // startForeground с тем же id обновляет уведомление и не зависит
        // от POST_NOTIFICATIONS (на API 33+ разрешение может быть не дано).
        runCatching {
            ServiceCompat.startForeground(
                this,
                NOTIFICATION_ID,
                notification,
                ServiceInfo.FOREGROUND_SERVICE_TYPE_SYSTEM_EXEMPTED,
            )
        }.onFailure {
            if (Build.VERSION.SDK_INT < 33 ||
                checkSelfPermission(android.Manifest.permission.POST_NOTIFICATIONS) ==
                PackageManager.PERMISSION_GRANTED
            ) {
                NotificationManagerCompat.from(this).notify(NOTIFICATION_ID, notification)
            }
        }
    }

    /** Gate-конфиг из assets приложения (для системного рестарта always-on VPN). */
    private suspend fun loadGateConfig(): String =
        assets.open(GATE_CONFIG_ASSET).bufferedReader().use { it.readText() }

    companion object {
        const val ACTION_CONNECT = "ru.gerrockz.kagi.vpn.CONNECT"
        const val ACTION_DISCONNECT = "ru.gerrockz.kagi.vpn.DISCONNECT"
        const val EXTRA_CONFIG = "config"

        private const val CHANNEL_ID = "vpn"
        private const val NOTIFICATION_ID = 1
        private const val SESSION_NAME = "Kagi"
        private const val GATE_CONFIG_ASSET = "gate_direct_config.json"

        fun connectIntent(context: Context, configJson: String): Intent =
            Intent(context, KagiVpnService::class.java)
                .setAction(ACTION_CONNECT)
                .putExtra(EXTRA_CONFIG, configJson)

        fun disconnectIntent(context: Context): Intent =
            Intent(context, KagiVpnService::class.java).setAction(ACTION_DISCONNECT)
    }
}
