package com.lbsg.proxy

import android.app.*
import android.content.Intent
import android.os.Build
import android.os.IBinder
import android.util.Log
import androidx.core.app.NotificationCompat
import java.io.File
import java.io.FileOutputStream

class ProxyService : Service() {

    companion object {
        const val CHANNEL_ID = "lbsg_proxy"
        const val NOTIF_ID = 1
        const val ACTION_STOP = "com.lbsg.proxy.STOP"
        var isRunning = false
            private set
        private var process: Process? = null
    }

    override fun onBind(intent: Intent?): IBinder? = null

    override fun onStartCommand(intent: Intent?, flags: Int, startId: Int): Int {
        if (intent?.action == ACTION_STOP) {
            stopProxy()
            stopSelf()
            return START_NOT_STICKY
        }

        createNotificationChannel()
        startForeground(NOTIF_ID, buildNotification("Proxy starting…"))
        startProxy()
        return START_STICKY
    }

    private fun startProxy() {
        try {
            val bin = prepareBinary()
            val workDir = filesDir
            process = ProcessBuilder(bin.absolutePath, "lifeboat")
                .directory(workDir)
                .redirectErrorStream(true)
                .start()
            isRunning = true
            updateNotification("Proxy running on :19132")
            Thread {
                process?.inputStream?.bufferedReader()?.use { reader ->
                    reader.forEachLine { line -> Log.d("LBSG", line) }
                }
                isRunning = false
                updateNotification("Proxy stopped")
            }.start()
        } catch (e: Exception) {
            Log.e("LBSG", "Failed to start proxy", e)
            updateNotification("Start failed: ${e.message}")
            isRunning = false
        }
    }

    private fun prepareBinary(): File {
        val out = File(filesDir, "lbsg-proxy")
        if (!out.exists() || out.length() == 0L) {
            assets.open("lbsg-proxy").use { input ->
                FileOutputStream(out).use { output -> input.copyTo(output) }
            }
            out.setExecutable(true)
        }
        return out
    }

    private fun stopProxy() {
        process?.destroy()
        process = null
        isRunning = false
    }

    private fun createNotificationChannel() {
        if (Build.VERSION.SDK_INT >= Build.VERSION_CODES.O) {
            val channel = NotificationChannel(
                CHANNEL_ID, "LBSG Proxy", NotificationManager.IMPORTANCE_LOW
            )
            getSystemService(NotificationManager::class.java).createNotificationChannel(channel)
        }
    }

    private fun buildNotification(text: String): Notification {
        val stopIntent = Intent(this, ProxyService::class.java).apply { action = ACTION_STOP }
        val stopPending = PendingIntent.getService(
            this, 0, stopIntent,
            PendingIntent.FLAG_UPDATE_CURRENT or PendingIntent.FLAG_IMMUTABLE
        )
        return NotificationCompat.Builder(this, CHANNEL_ID)
            .setContentTitle("LBSG Proxy")
            .setContentText(text)
            .setSmallIcon(android.R.drawable.ic_media_play)
            .setOngoing(true)
            .addAction(0, "Stop", stopPending)
            .build()
    }

    private fun updateNotification(text: String) {
        val nm = getSystemService(NotificationManager::class.java)
        nm.notify(NOTIF_ID, buildNotification(text))
    }

    override fun onDestroy() {
        stopProxy()
        super.onDestroy()
    }
}
