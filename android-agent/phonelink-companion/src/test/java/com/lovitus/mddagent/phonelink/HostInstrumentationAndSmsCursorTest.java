package com.lovitus.mddagent.phonelink;

import org.junit.Test;

import java.util.List;

import static org.junit.Assert.*;

/**
 * Regression tests for LineageOS/Android 11+ UID-mode AppOps blocking inbound SMS despite
 * package-level allow, and safe initial SMS cursor lookback bounds.
 */
public class HostInstrumentationAndSmsCursorTest {

    @Test
    public void parseBlockedSmsAppOpsDetectsUidModeIgnoreEvenWhenPackageModeIsAllow() {
        String lineage11BlockedDump =
            "Uid mode: READ_SMS: ignore\n" +
            "RECEIVE_SMS: ignore\n" +
            "SEND_SMS: ignore\n" +
            "READ_PHONE_STATE: ignore\n" +
            "READ_SMS: allow; time=+10h42m47s68ms ago; rejectTime=+1s71ms ago\n" +
            "WRITE_SMS: allow\n" +
            "RECEIVE_SMS: allow\n" +
            "SEND_SMS: allow\n";
        List<String> blocked = HostInstrumentation.parseBlockedSmsAppOps(lineage11BlockedDump);
        assertTrue("Must detect UID-mode READ_SMS: ignore", blocked.contains("READ_SMS"));
        assertTrue("Must detect UID-mode RECEIVE_SMS: ignore", blocked.contains("RECEIVE_SMS"));
        assertTrue("Must detect UID-mode SEND_SMS: ignore", blocked.contains("SEND_SMS"));

        String healthyMiuiDump =
            "Uid mode: POST_NOTIFICATION: ignore\n" +
            "READ_SMS: allow; time=+1d ago\n" +
            "RECEIVE_SMS: allow\n" +
            "SEND_SMS: allow\n";
        assertTrue("Healthy SMS ops must return empty blocked list",
            HostInstrumentation.parseBlockedSmsAppOps(healthyMiuiDump).isEmpty());
    }

    @Test
    public void buildSafeInboundSelectionBoundsEmptyInitialCursorToRecentWindow() {
        long now = 1_800_000_000_000L;
        String[] emptyCursorSel = PrivilegedBridge.buildSafeInboundSelection(0L, now);
        assertEquals("_id > 0 AND date >= ?", emptyCursorSel[0]);
        assertEquals(String.valueOf(now - PrivilegedBridge.INITIAL_EMPTY_CURSOR_LOOKBACK_MS), emptyCursorSel[1]);

        String[] normalCursorSel = PrivilegedBridge.buildSafeInboundSelection(6095L, now);
        assertEquals("_id > ?", normalCursorSel[0]);
        assertEquals("6095", normalCursorSel[1]);
    }

    @Test
    public void filterShellAdoptablePermissionsExcludesReceiveSmsAndReadCallLogAndUngrantedPerms() {
        int granted = android.content.pm.PackageInfo.REQUESTED_PERMISSION_GRANTED;
        String[] requested = new String[]{
            "android.permission.READ_PRIVILEGED_PHONE_STATE",
            "android.permission.CAPTURE_AUDIO_OUTPUT",
            "android.permission.RECEIVE_SMS",
            "android.permission.READ_CALL_LOG",
            "android.permission.READ_SMS",
            "android.permission.UNGRANTED_EXAMPLE"
        };
        int[] flags = new int[]{granted, granted, granted, granted, granted, 0};

        java.util.List<String> adopted = java.util.Arrays.asList(
            HostInstrumentation.filterShellAdoptablePermissions(requested, flags));

        assertTrue(adopted.contains("android.permission.READ_PRIVILEGED_PHONE_STATE"));
        assertTrue(adopted.contains("android.permission.CAPTURE_AUDIO_OUTPUT"));
        assertTrue(adopted.contains("android.permission.READ_SMS"));
        assertFalse("RECEIVE_SMS must stay owned by companion so Android 10-11 ShellDelegate never shadows it",
            adopted.contains("android.permission.RECEIVE_SMS"));
        assertFalse("READ_CALL_LOG must stay owned by companion so Android 10-11 ShellDelegate never shadows it",
            adopted.contains("android.permission.READ_CALL_LOG"));
        assertFalse("Ungranted shell permissions must not be adopted",
            adopted.contains("android.permission.UNGRANTED_EXAMPLE"));
    }
}
