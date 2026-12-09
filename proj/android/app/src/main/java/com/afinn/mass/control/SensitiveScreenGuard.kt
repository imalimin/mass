package com.afinn.mass.control

/**
 * Blocks automated inspection or manipulation of high-sensitivity Android system
 * security screens (accessibility settings, runtime permission grant prompts,
 * device admin activation, biometric/lockscreen/credential confirmation, and
 * package installer security dialogs).
 */
object SensitiveScreenGuard {

    private val blockedPackages = setOf(
        "com.android.permissioncontroller",
        "com.google.android.permissioncontroller",
        "com.android.keychain"
    )

    private val settingsPackages = setOf(
        "com.android.settings",
        "com.miui.securitycenter",
        "com.coloros.safecenter",
        "com.oplus.safecenter",
        "com.huawei.systemmanager",
        "com.vivo.permissionmanager"
    )

    private val sensitiveActivityKeywords = listOf(
        "accessibility",
        "deviceadmin",
        "confirmdevicecredential",
        "chooselock",
        "biometric",
        "fingerprint",
        "faceenroll",
        "grantpermissions",
        "keyguard",
        "credential",
        "overlaysettings",
        "installappprogress",
        "packageinstalleractivity"
    )

    data class GuardResult(
        val blocked: Boolean,
        val reason: String = ""
    )

    fun check(packageName: String, activityName: String): GuardResult {
        val pkg = packageName.trim().lowercase()
        val act = activityName.trim().lowercase()
        if (pkg.isEmpty()) return GuardResult(false)

        if (pkg in blockedPackages) {
            return GuardResult(
                blocked = true,
                reason = "System permission or credential dialog ($packageName) is protected and cannot be controlled automatically. Use ask_user so the user can review and confirm it directly."
            )
        }

        if (pkg == "com.android.packageinstaller" || pkg == "com.google.android.packageinstaller") {
            return GuardResult(
                blocked = true,
                reason = "System package installer ($packageName) is protected and cannot be operated automatically. Ask the user via ask_user to confirm installation/uninstallation manually."
            )
        }

        if (act.isNotEmpty() && sensitiveActivityKeywords.any { act.contains(it) }) {
            if (pkg in settingsPackages || pkg == "com.android.systemui" || pkg.contains("permission") || pkg.contains("security")) {
                return GuardResult(
                    blocked = true,
                    reason = "Protected system security screen ($packageName / $activityName) cannot be controlled automatically. Use ask_user so the user can complete this step manually."
                )
            }
        }

        return GuardResult(false)
    }
}
