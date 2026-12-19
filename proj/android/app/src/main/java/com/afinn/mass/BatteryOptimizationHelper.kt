package com.afinn.mass

import android.annotation.SuppressLint
import android.content.ActivityNotFoundException
import android.content.Context
import android.content.Intent
import android.net.Uri
import android.os.Build
import android.os.PowerManager
import android.provider.Settings
import android.util.Log

object BatteryOptimizationHelper {
    private const val PREF_NAME = "mass_android_config"
    private const val KEY_BATTERY_OPT_PROMPTED = "battery_opt_prompted"

    fun isIgnoringBatteryOptimizations(context: Context): Boolean {
        if (Build.VERSION.SDK_INT < Build.VERSION_CODES.M) {
            return true
        }
        val pm = context.getSystemService(PowerManager::class.java) ?: return false
        return runCatching { pm.isIgnoringBatteryOptimizations(context.packageName) }
            .getOrDefault(false)
    }

    fun hasPrompted(context: Context): Boolean {
        return context.getSharedPreferences(PREF_NAME, Context.MODE_PRIVATE)
            .getBoolean(KEY_BATTERY_OPT_PROMPTED, false)
    }

    fun markPrompted(context: Context) {
        context.getSharedPreferences(PREF_NAME, Context.MODE_PRIVATE)
            .edit()
            .putBoolean(KEY_BATTERY_OPT_PROMPTED, true)
            .apply()
    }

    /**
     * Prompts the system battery-optimization exemption dialog at most once
     * when running the local embedded MASS server.
     */
    fun maybePromptOnceForLocalServer(context: Context): Boolean {
        if (isIgnoringBatteryOptimizations(context) || hasPrompted(context)) {
            return false
        }
        markPrompted(context)
        return requestIgnoreBatteryOptimizations(context)
    }

    @SuppressLint("BatteryLife")
    fun requestIgnoreBatteryOptimizations(context: Context): Boolean {
        if (Build.VERSION.SDK_INT >= Build.VERSION_CODES.M) {
            val direct = Intent(Settings.ACTION_REQUEST_IGNORE_BATTERY_OPTIMIZATIONS).apply {
                data = Uri.parse("package:${context.packageName}")
                addFlags(Intent.FLAG_ACTIVITY_NEW_TASK)
            }
            if (tryStartActivity(context, direct)) {
                Log.i(MASS_ANDROID_LOG_TAG, "battery_opt.prompt_launched type=direct")
                return true
            }
            val listIntent = Intent(Settings.ACTION_IGNORE_BATTERY_OPTIMIZATION_SETTINGS).apply {
                addFlags(Intent.FLAG_ACTIVITY_NEW_TASK)
            }
            if (tryStartActivity(context, listIntent)) {
                Log.i(MASS_ANDROID_LOG_TAG, "battery_opt.prompt_launched type=settings_list")
                return true
            }
        }
        return openAppDetailsSettings(context)
    }

    fun openAppDetailsSettings(context: Context): Boolean {
        val details = Intent(Settings.ACTION_APPLICATION_DETAILS_SETTINGS).apply {
            data = Uri.parse("package:${context.packageName}")
            addFlags(Intent.FLAG_ACTIVITY_NEW_TASK)
        }
        val started = tryStartActivity(context, details)
        if (started) {
            Log.i(MASS_ANDROID_LOG_TAG, "battery_opt.prompt_launched type=app_details")
        }
        return started
    }

    private fun tryStartActivity(context: Context, intent: Intent): Boolean {
        return try {
            context.startActivity(intent)
            true
        } catch (_: ActivityNotFoundException) {
            false
        } catch (_: SecurityException) {
            false
        } catch (_: Throwable) {
            false
        }
    }
}
