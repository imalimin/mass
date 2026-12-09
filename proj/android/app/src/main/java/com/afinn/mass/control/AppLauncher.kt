package com.afinn.mass.control

import android.content.Context
import android.content.Intent
import android.content.pm.PackageManager
import android.os.Build

object AppLauncher {

    fun listLaunchableApps(context: Context, query: String = ""): List<InstalledAppInfo> {
        val pm = context.packageManager
        val intent = Intent(Intent.ACTION_MAIN).apply {
            addCategory(Intent.CATEGORY_LAUNCHER)
        }
        val resolved = if (Build.VERSION.SDK_INT >= Build.VERSION_CODES.TIRAMISU) {
            pm.queryIntentActivities(intent, PackageManager.ResolveInfoFlags.of(0L))
        } else {
            @Suppress("DEPRECATION")
            pm.queryIntentActivities(intent, 0)
        }
        val q = query.trim().lowercase()
        val seen = LinkedHashMap<String, InstalledAppInfo>()
        for (ri in resolved) {
            val pkg = ri.activityInfo?.packageName?.trim().orEmpty()
            if (pkg.isBlank() || seen.containsKey(pkg)) continue
            val label = runCatching { ri.loadLabel(pm)?.toString()?.trim().orEmpty() }.getOrDefault("")
                .ifBlank { pkg }
            if (q.isNotEmpty() && !label.lowercase().contains(q) && !pkg.lowercase().contains(q)) {
                continue
            }
            seen[pkg] = InstalledAppInfo(packageName = pkg, label = label)
        }
        return seen.values.sortedBy { it.label.lowercase() }
    }

    fun resolveAppLabel(context: Context, packageName: String): String {
        if (packageName.isBlank()) return ""
        val pm = context.packageManager
        return runCatching {
            val appInfo = if (Build.VERSION.SDK_INT >= Build.VERSION_CODES.TIRAMISU) {
                pm.getApplicationInfo(packageName, PackageManager.ApplicationInfoFlags.of(0L))
            } else {
                @Suppress("DEPRECATION")
                pm.getApplicationInfo(packageName, 0)
            }
            pm.getApplicationLabel(appInfo).toString().trim()
        }.getOrDefault("").ifBlank { packageName }
    }

    fun resolveTargetPackage(context: Context, pkgOrName: String): InstalledAppInfo? {
        val target = pkgOrName.trim()
        if (target.isBlank()) return null
        val pm = context.packageManager
        // 1. Direct package match via getLaunchIntentForPackage
        if (pm.getLaunchIntentForPackage(target) != null) {
            return InstalledAppInfo(packageName = target, label = resolveAppLabel(context, target))
        }
        // 2. Exact case-insensitive label or package match among launcher apps
        val all = listLaunchableApps(context)
        val lower = target.lowercase()
        all.firstOrNull { it.packageName.equals(target, ignoreCase = true) }?.let { return it }
        all.firstOrNull { it.label.equals(target, ignoreCase = true) }?.let { return it }
        // 3. Substring match on label or package
        return all.firstOrNull {
            it.label.lowercase().contains(lower) || it.packageName.lowercase().contains(lower)
        }
    }

    fun launchPackage(context: Context, packageName: String): Boolean {
        val launchIntent = context.packageManager.getLaunchIntentForPackage(packageName) ?: return false
        launchIntent.addFlags(
            Intent.FLAG_ACTIVITY_NEW_TASK or
                Intent.FLAG_ACTIVITY_RESET_TASK_IF_NEEDED
        )
        context.startActivity(launchIntent)
        return true
    }
}
