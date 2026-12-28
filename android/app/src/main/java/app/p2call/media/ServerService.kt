package app.p2call.media

import android.app.Notification
import android.app.NotificationChannel
import android.app.NotificationManager
import android.app.PendingIntent
import android.app.Service
import android.content.ComponentName
import android.content.Context
import android.content.Intent
import android.content.pm.ServiceInfo
import android.net.ConnectivityManager
import android.net.LinkProperties
import android.net.Network
import android.net.wifi.WifiManager
import android.os.Build
import android.os.IBinder
import android.os.PowerManager
import android.service.quicksettings.TileService
import android.util.Log
import java.io.File
import java.net.Inet4Address
import kotlin.concurrent.thread

/** Держит сервер запущенным, пока его не выключат. Сам сервер — отдельная программа внутри APK. */
class ServerService : Service() {
    private val lock = Object()
    private var server: Process? = null
    private var closed = false
    private var network: List<String> = emptyList()
    private lateinit var awake: PowerManager.WakeLock
    private lateinit var wifi: WifiManager.WifiLock
    private lateinit var everyone: WifiManager.MulticastLock

    private val watcher = object : ConnectivityManager.NetworkCallback() {
        // Сменилась сеть — сменились и адреса. Проще начать заново, чем догонять.
        override fun onLinkPropertiesChanged(network: Network, link: LinkProperties) = meet(link)
    }

    override fun onBind(intent: Intent?): IBinder? = null

    override fun onCreate() {
        super.onCreate()
        running = true
        val note = note()
        if (Build.VERSION.SDK_INT >= 34) {
            startForeground(1, note, ServiceInfo.FOREGROUND_SERVICE_TYPE_SPECIAL_USE)
        } else {
            startForeground(1, note)
        }
        awake = getSystemService(PowerManager::class.java)
            .newWakeLock(PowerManager.PARTIAL_WAKE_LOCK, "p2call:media").apply { acquire() }
        val radio = applicationContext.getSystemService(WifiManager::class.java)
        @Suppress("DEPRECATION")
        wifi = radio.createWifiLock(WifiManager.WIFI_MODE_FULL_HIGH_PERF, "p2call:media")
            .apply { acquire() }
        everyone = radio.createMulticastLock("p2call:media").apply { acquire() }
        val net = getSystemService(ConnectivityManager::class.java)
        net.activeNetwork?.let { net.getLinkProperties(it) }?.let { network = describe(it) }
        net.registerDefaultNetworkCallback(watcher)
        thread(name = "server") { keep() }
        thread(name = "copies") { copies() }
        TileService.requestListeningState(this, ComponentName(this, SwitchTile::class.java))
    }

    override fun onStartCommand(intent: Intent?, flags: Int, startId: Int): Int {
        if (intent?.action == STOP) {
            wanted(this, false)
            stopSelf()
            return START_NOT_STICKY
        }
        wanted(this, true)
        return START_STICKY
    }

    override fun onDestroy() {
        synchronized(lock) {
            closed = true
            server?.destroy()
            lock.notifyAll()
        }
        getSystemService(ConnectivityManager::class.java).unregisterNetworkCallback(watcher)
        everyone.release()
        wifi.release()
        awake.release()
        running = false
        TileService.requestListeningState(this, ComponentName(this, SwitchTile::class.java))
        super.onDestroy()
    }

    private fun describe(link: LinkProperties): List<String> =
        link.dnsServers.mapNotNull { it.hostAddress } +
            link.linkAddresses.filter { it.address is Inet4Address }.map { "=$it" }

    private fun meet(link: LinkProperties) {
        val now = describe(link)
        synchronized(lock) {
            if (now == network) return
            network = now
            server?.destroy()
        }
    }

    /** Запускает сервер и поднимает снова, если он закрылся. */
    private fun keep() {
        while (true) {
            val process = synchronized(lock) {
                if (closed) return
                start()?.also { server = it }
            }
            val began = System.currentTimeMillis()
            process?.inputStream?.bufferedReader()?.useLines { lines ->
                lines.forEach { Log.i("p2call-media", it) }
            }
            process?.waitFor()
            synchronized(lock) {
                server = null
                if (closed) return
                if (System.currentTimeMillis() - began < 5000) lock.wait(3000)
            }
        }
    }

    /** Раз в четверть часа смотрит, не пора ли сделать копию базы. */
    private fun copies() {
        while (true) {
            synchronized(lock) {
                if (!closed) lock.wait(15 * 60_000)
                if (closed) return
            }
            // Сервер может как раз перезапускаться: тогда в следующий раз.
            runCatching { Copies.make(this) }
        }
    }

    private fun start(): Process? = runCatching {
        val names = network.filter { !it.startsWith("=") } + listOf("1.1.1.1", "8.8.8.8")
        ProcessBuilder("${applicationInfo.nativeLibraryDir}/libserver.so", "serve")
            .redirectErrorStream(true)
            .apply {
                environment()["P2CALL_MEDIA_DIR"] = dir(this@ServerService).path
                environment()["P2CALL_MEDIA_DNS"] = names.joinToString(" ")
                environment()["TMPDIR"] = cacheDir.path
            }
            .start()
    }.onFailure { Log.e("p2call-media", "start", it) }.getOrNull()

    private fun note(): Notification {
        val manager = getSystemService(NotificationManager::class.java)
        val channel = NotificationChannel("server", getString(R.string.channel), NotificationManager.IMPORTANCE_LOW)
        channel.setShowBadge(false)
        manager.createNotificationChannel(channel)
        val open = PendingIntent.getActivity(
            this, 0, Intent(this, MainActivity::class.java), PendingIntent.FLAG_IMMUTABLE,
        )
        val stop = PendingIntent.getService(
            this, 0, Intent(this, ServerService::class.java).setAction(STOP), PendingIntent.FLAG_IMMUTABLE,
        )
        return Notification.Builder(this, "server")
            .setSmallIcon(R.drawable.status)
            .setContentTitle(getString(R.string.working))
            .setContentText(getString(R.string.working_note))
            .setContentIntent(open)
            .setOngoing(true)
            .addAction(Notification.Action.Builder(null, getString(R.string.stop), stop).build())
            .build()
    }

    companion object {
        private const val STOP = "stop"

        /** Работает ли сейчас: приложение и служба живут в одном процессе. */
        @Volatile
        var running = false
            private set

        fun dir(context: Context) = File(context.filesDir, "server").apply { mkdirs() }

        fun start(context: Context) {
            context.startForegroundService(Intent(context, ServerService::class.java))
        }

        fun stop(context: Context) {
            wanted(context, false)
            context.stopService(Intent(context, ServerService::class.java))
        }

        private fun settings(context: Context) = context.getSharedPreferences("app", Context.MODE_PRIVATE)

        fun wanted(context: Context, on: Boolean) = settings(context).edit().putBoolean("on", on).apply()

        fun isWanted(context: Context) = settings(context).getBoolean("on", true)
    }
}
