package com.lovitus.mddagent.ui.common;

import androidx.fragment.app.Fragment;

import com.lovitus.mddagent.AgentService;
import com.lovitus.mddagent.R;
import com.lovitus.mddagent.usb.UsbReaderArbiter;

/**
 * Shared reader ownership switcher handling BusyException ("local_call_active") confirm-retry flow.
 */
public final class ReaderModeSwitcher {
    private ReaderModeSwitcher() {}

    public static void switchWithConfirm(Fragment fragment,
                                         AgentService svc,
                                         AppBridge bridge,
                                         String readerKey,
                                         UsbReaderArbiter.OwnerMode target,
                                         Runnable onSuccess,
                                         Runnable onErrorCleanup) {
        if (svc == null || bridge == null || fragment == null) return;
        svc.switchReaderMode(readerKey, target, false,
            s -> {
                if (fragment.isAdded() && onSuccess != null) onSuccess.run();
            },
            err -> {
                if (!fragment.isAdded()) return;
                if (err instanceof UsbReaderArbiter.BusyException
                        && "local_call_active".equals(((UsbReaderArbiter.BusyException) err).reasonCode)) {
                    bridge.showConfirm(fragment.getString(R.string.usb_switch_confirm_call),
                        () -> svc.switchReaderMode(readerKey, target, true,
                            s2 -> {
                                if (fragment.isAdded() && onSuccess != null) onSuccess.run();
                            },
                            err2 -> {
                                if (!fragment.isAdded()) return;
                                bridge.showError(err2.getMessage());
                                if (onErrorCleanup != null) onErrorCleanup.run();
                            }));
                } else {
                    bridge.showError(err.getMessage());
                    if (onErrorCleanup != null) onErrorCleanup.run();
                }
            });
    }
}
