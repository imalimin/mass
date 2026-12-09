package com.afinn.mass.control

import org.junit.Assert.assertFalse
import org.junit.Assert.assertTrue
import org.junit.Test

class SensitiveScreenGuardTest {

    @Test
    fun blocksSystemPermissionAndInstallerPackages() {
        assertTrue(SensitiveScreenGuard.check("com.google.android.permissioncontroller", "").blocked)
        assertTrue(SensitiveScreenGuard.check("com.android.permissioncontroller", "GrantPermissionsActivity").blocked)
        assertTrue(SensitiveScreenGuard.check("com.android.packageinstaller", "PackageInstallerActivity").blocked)
        assertTrue(SensitiveScreenGuard.check("com.android.keychain", "").blocked)
    }

    @Test
    fun blocksSensitiveSettingsActivitiesOnly() {
        assertTrue(
            SensitiveScreenGuard.check(
                "com.android.settings",
                "com.android.settings.SubSettings\$AccessibilitySettingsActivity"
            ).blocked
        )
        assertTrue(
            SensitiveScreenGuard.check(
                "com.android.settings",
                "com.android.settings.password.ConfirmDeviceCredentialActivity"
            ).blocked
        )
        assertFalse(
            SensitiveScreenGuard.check(
                "com.android.settings",
                "com.android.settings.wifi.WifiSettings"
            ).blocked
        )
    }

    @Test
    fun allowsNormalUserApps() {
        assertFalse(SensitiveScreenGuard.check("com.tencent.mm", "com.tencent.mm.ui.LauncherUI").blocked)
        assertFalse(SensitiveScreenGuard.check("com.eg.android.AlipayGphone", "MainActivity").blocked)
    }
}
