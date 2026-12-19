package com.afinn.mass

import android.app.ActivityManager
import android.app.Application
import android.os.Build
import android.os.Process
import android.util.Log

internal const val MASS_ANDROID_LOG_TAG = "MassAndroid"

class MassApplication : Application() {
    override fun onCreate() {
        super.onCreate()
        Log.i(MASS_ANDROID_LOG_TAG, "app.process_started pid=${Process.myPid()}")
        if (Build.VERSION.SDK_INT >= Build.VERSION_CODES.R) {
            val exit = getSystemService(ActivityManager::class.java)
                ?.getHistoricalProcessExitReasons(packageName, 0, 1)
                ?.firstOrNull()
            if (exit != null) {
                Log.i(
                    MASS_ANDROID_LOG_TAG,
                    "app.previous_process_exit pid=${exit.pid} timestamp_ms=${exit.timestamp} " +
                        "reason=${exit.reason} status=${exit.status} importance=${exit.importance} " +
                        "description=${exit.description}"
                )
            }
        }
    }
}
