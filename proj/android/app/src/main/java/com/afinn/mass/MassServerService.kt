package com.afinn.mass

import android.app.Notification
import android.app.NotificationChannel
import android.app.NotificationManager
import android.app.PendingIntent
import android.app.Service
import android.content.Context
import android.content.Intent
import android.content.pm.ServiceInfo
import android.net.wifi.WifiManager
import android.os.Build
import android.os.IBinder
import android.os.PowerManager
import android.os.SystemClock
import android.util.Log
import androidx.core.app.NotificationCompat
import androidx.core.content.ContextCompat
import com.afinn.mass.control.DeviceControlServer
import kotlinx.coroutines.CoroutineScope
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.Job
import kotlinx.coroutines.SupervisorJob
import kotlinx.coroutines.cancel
import kotlinx.coroutines.delay
import kotlinx.coroutines.flow.MutableStateFlow
import kotlinx.coroutines.flow.StateFlow
import kotlinx.coroutines.flow.asStateFlow
import kotlinx.coroutines.isActive
import kotlinx.coroutines.launch
import java.net.HttpURLConnection
import java.net.URL

class MassServerService : Service() {
    private val serviceScope = CoroutineScope(SupervisorJob() + Dispatchers.IO)
    private var pollJob: Job? = null

    private val lockGuard = Any()
    private var wakeLock: PowerManager.WakeLock? = null
    private var wifiLock: WifiManager.WifiLock? = null
    private var lastWakeLockRenewElapsedMs: Long = 0L

    override fun onBind(intent: Intent?): IBinder? = null

    override fun onCreate() {
        super.onCreate()
        Log.i(MASS_ANDROID_LOG_TAG, "server.service_created")
        ensureNotificationChannel()
        DeviceControlServer.start(applicationContext)
    }

    override fun onStartCommand(intent: Intent?, flags: Int, startId: Int): Int {
        when (intent?.action) {
            ACTION_STOP -> {
                Log.i(MASS_ANDROID_LOG_TAG, "server.stop_requested")
                releaseExecutionLocks("stop_requested")
                stopForegroundCompat()
                DeviceControlServer.stop()
                serviceScope.launch {
                    pollJob?.cancel()
                    val stopped = MassBridge.stop()
                    _status.value = stopped
                    stopSelf()
                }
                return START_NOT_STICKY
            }

            ACTION_START, null -> {
                promoteToForeground("Starting local MASS server…")
                DeviceControlServer.start(applicationContext)
                val config = MassConfigStore.load(applicationContext)
                if (!config.canStartLocalServer()) {
                    releaseExecutionLocks("config_invalid")
                    _status.value = MassStatus(
                        ok = false,
                        state = MassStatus.STATE_ERROR,
                        mode = config.mode,
                        error = config.configError.ifBlank { "mass.yaml 配置不完整，无法启动本地服务端" }
                    )
                    updateNotification(_status.value)
                    stopForegroundCompat()
                    stopSelf()
                    return START_NOT_STICKY
                }
                if (config.mode == MassStatus.MODE_FULL) {
                    acquireOrRenewExecutionLocks(forceRenew = true)
                } else {
                    releaseExecutionLocks("non_full_mode")
                }
                startManagedServer(config)
            }
        }
        return START_STICKY
    }

    override fun onTimeout(startId: Int) {
        Log.w(MASS_ANDROID_LOG_TAG, "server.fgs_timeout start_id=$startId")
        releaseExecutionLocks("fgs_timeout")
        stopForegroundCompat()
        DeviceControlServer.stop()
        pollJob?.cancel()
        runCatching { _status.value = MassBridge.stop() }
        stopSelf(startId)
    }

    override fun onTaskRemoved(rootIntent: Intent?) {
        Log.i(MASS_ANDROID_LOG_TAG, "server.task_removed")
        releaseExecutionLocks("task_removed")
        stopForegroundCompat()
        DeviceControlServer.stop()
        pollJob?.cancel()
        val stopped = runCatching { MassBridge.stop() }.getOrNull()
        if (stopped != null) {
            _status.value = stopped
        }
        stopSelf()
        super.onTaskRemoved(rootIntent)
    }

    override fun onDestroy() {
        Log.i(MASS_ANDROID_LOG_TAG, "server.service_destroyed")
        releaseExecutionLocks("service_destroyed")
        DeviceControlServer.stop()
        pollJob?.cancel()
        if (_status.value.isRunning || _status.value.isStarting) {
            runCatching { _status.value = MassBridge.stop() }
        }
        serviceScope.cancel()
        super.onDestroy()
    }

    private fun acquireOrRenewExecutionLocks(forceRenew: Boolean = false) {
        synchronized(lockGuard) {
            val now = SystemClock.elapsedRealtime()
            val shouldRenewWake = forceRenew ||
                wakeLock?.isHeld != true ||
                (now - lastWakeLockRenewElapsedMs) >= WAKELOCK_RENEW_INTERVAL_MS

            if (shouldRenewWake) {
                runCatching {
                    val wl = wakeLock ?: getSystemService(PowerManager::class.java)
                        ?.newWakeLock(PowerManager.PARTIAL_WAKE_LOCK, WAKELOCK_TAG)
                        ?.apply { setReferenceCounted(false) }
                        ?.also { wakeLock = it }
                    if (wl != null) {
                        val wasHeld = wl.isHeld
                        wl.acquire(WAKELOCK_TIMEOUT_MS)
                        lastWakeLockRenewElapsedMs = now
                        if (!wasHeld) {
                            Log.i(MASS_ANDROID_LOG_TAG, "server.wakelock_acquired timeout_ms=$WAKELOCK_TIMEOUT_MS")
                        }
                    }
                }.onFailure { err ->
                    Log.w(MASS_ANDROID_LOG_TAG, "server.wakelock_acquire_failed err=${err.message}")
                }
            }

            if (wifiLock?.isHeld != true) {
                runCatching {
                    val wm = applicationContext.getSystemService(WifiManager::class.java)
                    val mode = if (Build.VERSION.SDK_INT >= Build.VERSION_CODES.Q) {
                        WifiManager.WIFI_MODE_FULL_LOW_LATENCY
                    } else {
                        @Suppress("DEPRECATION")
                        WifiManager.WIFI_MODE_FULL_HIGH_PERF
                    }
                    val fl = wifiLock ?: wm?.createWifiLock(mode, WIFILOCK_TAG)
                        ?.apply { setReferenceCounted(false) }
                        ?.also { wifiLock = it }
                    if (fl != null && !fl.isHeld) {
                        fl.acquire()
                        Log.i(MASS_ANDROID_LOG_TAG, "server.wifilock_acquired mode=$mode")
                    }
                }.onFailure { err ->
                    Log.w(MASS_ANDROID_LOG_TAG, "server.wifilock_acquire_failed err=${err.message}")
                }
            }

            _wakeLockHeld.value = wakeLock?.isHeld == true
        }
    }

    private fun releaseExecutionLocks(reason: String) {
        synchronized(lockGuard) {
            var releasedAny = false
            runCatching {
                if (wakeLock?.isHeld == true) {
                    wakeLock?.release()
                    releasedAny = true
                }
            }
            runCatching {
                if (wifiLock?.isHeld == true) {
                    wifiLock?.release()
                    releasedAny = true
                }
            }
            lastWakeLockRenewElapsedMs = 0L
            _wakeLockHeld.value = false
            if (releasedAny) {
                Log.i(MASS_ANDROID_LOG_TAG, "server.locks_released reason=$reason")
            }
        }
    }

    private fun startManagedServer(config: MassConfig) {
        pollJob?.cancel()
        pollJob = serviceScope.launch {
            val reqJson = config.toStartRequestJson(applicationContext)
            val initial = MassBridge.start(reqJson)
            _status.value = initial
            updateNotification(initial)

            while (isActive) {
                val current = MassBridge.status()
                val live = if (current.url.isNotBlank() && (current.isRunning || current.isStarting)) {
                    probeLive(current.url)
                } else {
                    false
                }
                val merged = if (live && current.isStarting) {
                    current.copy(state = MassStatus.STATE_RUNNING, httpLive = true)
                } else {
                    current.copy(httpLive = live)
                }
                if (merged != _status.value) {
                    _status.value = merged
                    updateNotification(merged)
                }
                if (merged.state == MassStatus.STATE_STOPPED || merged.state == MassStatus.STATE_ERROR) {
                    releaseExecutionLocks("server_${merged.state}")
                    break
                }
                if (merged.mode == MassStatus.MODE_FULL && (merged.isRunning || merged.isStarting)) {
                    acquireOrRenewExecutionLocks()
                } else {
                    releaseExecutionLocks("idle_mode_${merged.mode}")
                }
                delay(if (merged.isRunning) 2500L else 300L)
            }
        }
    }

    private fun probeLive(baseUrl: String): Boolean {
        return runCatching {
            val conn = (URL("${baseUrl.trimEnd('/')}/health/live").openConnection() as HttpURLConnection).apply {
                connectTimeout = 800
                readTimeout = 800
                requestMethod = "GET"
            }
            try {
                conn.responseCode == HttpURLConnection.HTTP_OK
            } finally {
                conn.disconnect()
            }
        }.getOrDefault(false)
    }

    private fun ensureNotificationChannel() {
        if (Build.VERSION.SDK_INT >= Build.VERSION_CODES.O) {
            val channel = NotificationChannel(
                CHANNEL_ID,
                "MASS Local Server",
                NotificationManager.IMPORTANCE_LOW
            ).apply {
                description = "Keeps the embedded MASS Go server running in the background"
            }
            val nm = getSystemService(NotificationManager::class.java)
            nm.createNotificationChannel(channel)
        }
    }

    private fun buildNotification(text: String): Notification {
        val openIntent = Intent(this, MainActivity::class.java).apply {
            flags = Intent.FLAG_ACTIVITY_SINGLE_TOP or Intent.FLAG_ACTIVITY_CLEAR_TOP
        }
        val pendingIntent = PendingIntent.getActivity(
            this,
            0,
            openIntent,
            PendingIntent.FLAG_UPDATE_CURRENT or PendingIntent.FLAG_IMMUTABLE
        )
        return NotificationCompat.Builder(this, CHANNEL_ID)
            .setContentTitle("MASS Local Server")
            .setContentText(text)
            .setSmallIcon(R.drawable.ic_stat_mass)
            .setOngoing(true)
            .setContentIntent(pendingIntent)
            .build()
    }

    private fun promoteToForeground(text: String) {
        val notification = buildNotification(text)
        if (Build.VERSION.SDK_INT >= Build.VERSION_CODES.UPSIDE_DOWN_CAKE) {
            startForeground(
                NOTIFICATION_ID,
                notification,
                ServiceInfo.FOREGROUND_SERVICE_TYPE_SPECIAL_USE
            )
        } else {
            startForeground(NOTIFICATION_ID, notification)
        }
    }

    private fun updateNotification(status: MassStatus) {
        val text = when (status.state) {
            MassStatus.STATE_RUNNING -> {
                val label = if (status.mode == MassStatus.MODE_UI_ONLY) "UI Preview" else "Full (Form A)"
                "Running [$label] at ${status.url}"
            }
            MassStatus.STATE_STARTING -> "Starting MASS server…"
            MassStatus.STATE_ERROR -> "Error: ${status.error.take(80)}"
            else -> "Stopped"
        }
        val nm = getSystemService(NotificationManager::class.java)
        nm.notify(NOTIFICATION_ID, buildNotification(text))
    }

    private fun stopForegroundCompat() {
        if (Build.VERSION.SDK_INT >= Build.VERSION_CODES.N) {
            stopForeground(STOP_FOREGROUND_REMOVE)
        } else {
            @Suppress("DEPRECATION")
            stopForeground(true)
        }
    }

    companion object {
        private const val CHANNEL_ID = "mass_local_server"
        private const val NOTIFICATION_ID = 1001
        private const val ACTION_START = "com.afinn.mass.action.START"
        private const val ACTION_STOP = "com.afinn.mass.action.STOP"
        private const val WAKELOCK_TAG = "mass:server_runtime"
        private const val WIFILOCK_TAG = "mass:server_wifi"
        private const val WAKELOCK_TIMEOUT_MS = 30 * 60 * 1000L
        private const val WAKELOCK_RENEW_INTERVAL_MS = 10 * 60 * 1000L

        private val _status = MutableStateFlow(MassStatus())
        val status: StateFlow<MassStatus> = _status.asStateFlow()

        private val _wakeLockHeld = MutableStateFlow(false)
        val wakeLockHeld: StateFlow<Boolean> = _wakeLockHeld.asStateFlow()

        fun refreshStatus() {
            _status.value = MassBridge.status()
        }

        fun start(context: Context) {
            val intent = Intent(context, MassServerService::class.java).apply {
                action = ACTION_START
            }
            ContextCompat.startForegroundService(context, intent)
        }

        fun stop(context: Context) {
            val current = _status.value
            if (!current.isRunning && !current.isStarting && current.state != MassStatus.STATE_STOPPING) {
                return
            }
            val intent = Intent(context, MassServerService::class.java).apply {
                action = ACTION_STOP
            }
            runCatching { context.startService(intent) }
        }
    }
}
