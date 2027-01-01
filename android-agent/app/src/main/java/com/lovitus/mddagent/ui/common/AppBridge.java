package com.lovitus.mddagent.ui.common;

import android.content.Context;
import android.hardware.usb.UsbDevice;
import android.widget.LinearLayout;

import com.lovitus.mddagent.AgentService;
import com.lovitus.mddagent.local.LocalEsimController;
import com.lovitus.mddagent.local.LocalNotificationDispatcher;
import com.lovitus.mddagent.local.LocalNotificationStore;
import com.lovitus.mddagent.local.LocalVowifiController;
import com.lovitus.mddagent.usb.UsbPreferences;
import com.lovitus.mddagent.usb.UsbReaderArbiter;

import org.json.JSONArray;
import org.json.JSONObject;

import java.util.List;
import java.util.concurrent.ExecutorService;
import java.util.function.Consumer;

/**
 * Clean public bridge implemented by MainActivity so Fragments in ui/* subpackages can access
 * AgentService, UsbReaderArbiter, LocalEsimController, LocalVowifiController, and Activity-owned
 * navigation/dialogs without requiring package-private access into com.lovitus.mddagent.
 */
public interface AppBridge {
    int TAB_HOME = 0;
    int TAB_CALLS = 1;
    int TAB_MESSAGES = 2;
    int TAB_READERS = 3;
    int TAB_SETTINGS = 4;
    int TAB_ESIM = 5;

    AgentService service();
    ExecutorService ioExecutor();
    default ExecutorService proxyExecutor() { return ioExecutor(); }

    boolean isStorageLoaded();
    boolean isResettingStorage();
    String storageError();
    JSONObject savedConfig();
    boolean isLoggedIn();
    boolean isOnline();
    boolean isAvailable();
    boolean isSharing();
    default boolean isMemberRole() { return false; }
    default boolean isOwnerRole() { return !isMemberRole(); }
    default String currentRole() { return "owner"; }
    default String currentUsername() { return ""; }
    default long currentGrantRevision() { return 0L; }
    default void openMyUsageDialog() {}
    default void loadMyUsage(Consumer<JSONObject> onLoaded, Consumer<String> onError) {}
    default void clearPinnedLine() { clearPinnedReply(); }
    default boolean isPublishLocalLines() { return false; }
    default boolean hasAgentCredential() { return false; }
    default void setPublishLocalLines(boolean enabled) {}
    default com.lovitus.mddagent.local.PhoneLinkCompanionController phoneLinkCompanion() { return null; }
    default void setPhoneLinkDedicatedVoiceEnabled(boolean enabled) {}
    default boolean isRootInternalEsimEnabled() { return false; }
    default boolean isRootSuBinaryPresent() { return false; }
    default void setRootInternalEsimEnabled(boolean enabled) {}
    default com.lovitus.mddagent.local.CompatibilityPreferences compatibilityPreferences() { return null; }
    default void setVoiceCompatStrategy(String strategy) {}
    default void markVoiceCompatVerified(boolean verified) {}
    default void runVoiceCompatDiagnostic(Consumer<com.lovitus.mddagent.local.RootCompatManager.VoiceDiagResult> callback) {}
    default void applyRuntimeBindAudioPolicy(Consumer<com.lovitus.mddagent.local.RootCompatManager.ActionResult> callback) {}
    default void unmountRuntimeBindAudioPolicy(Consumer<com.lovitus.mddagent.local.RootCompatManager.ActionResult> callback) {}
    default void setSmsCompatStrategy(String strategy) {}
    default void markSmsCompatVerified(boolean verified) {}
    default void runRootSmsAppOpsGrant(Consumer<com.lovitus.mddagent.local.RootCompatManager.AppOpsGrantResult> callback) {}
    default void runRootIsmsPing(Consumer<JSONObject> callback) {}
    default void openAdvancedCompatSettings() { openTab(TAB_SETTINGS); }
    default boolean consumePendingOpenAdvancedCompatDialog() { return false; }

    UsbPreferences usbPreferences();
    UsbReaderArbiter arbiter();
    LocalEsimController localEsim();
    default List<com.lovitus.mddagent.local.InternalSlotEsimPort.InternalSlotInfo> listInternalEsimSlots() {
        LocalEsimController le = localEsim();
        return le == null ? java.util.Collections.emptyList() : le.listInternalEsimSlots();
    }
    LocalVowifiController localVowifi();

    void openTab(int tab);
    void openEsim();
    void renderCurrent();
    LinearLayout primaryBar();

    void showError(String message);
    void showConfirm(String message, Runnable onConfirm);
    void copyToClipboard(String label, String value);

    // Gateway / onboarding helpers
    void openGatewayHub();
    default void confirmRemoveRemoteCard(String cardId, String displayName) {}
    default void openConfirmedRemovedCardsDialog() {}
    void populateLoginSection(LinearLayout container);
    void onHomeDestroyView();
    void startAvailability();
    void pauseAvailability();
    void refreshLineNumbers(boolean explicit);
    void syncMessages();
    void openDiagnostics();
    void openBatterySettings();
    void openGatewayBrowser();
    void signInAgain();
    void forgetSavedPassword();
    void logoutAccount();
    void reloadStorage();
    void requestStorageReset();
    void hangupActiveRemoteCall();

    // Remote + Unified Call & SMS helpers
    JSONObject snapshotJson();
    JSONArray linesArray();
    JSONObject messageLine(String lineId);

    boolean hasActiveRemoteCall();
    String activeRemoteCallSummary();
    String activeRemoteCallIdentity();
    String activeRemoteCallAudioDescription();
    int activeRemoteCallAudioColor();
    boolean hasActiveRemoteAudio();
    boolean isRemoteAudioMuted();
    boolean isRemoteAudioSpeaker();
    boolean canSendRemoteDtmf();
    void toggleRemoteMute();
    void toggleRemoteSpeaker();
    void openRemoteDtmfDialog();
    void reconcileRemoteCall();
    boolean canDismissUnavailableRemoteCall();
    void dismissUnavailableRemoteCall();
    void hangupRemoteCall();
    void startRemoteCall(JSONObject line, String mode, String number, JSONObject incoming);
    void sendRemoteSms(JSONObject line, String mode, String to, String body) throws Exception;
    void openIncomingCallsDialog();
    void openRemoteCallHistoryDialog();
    void openAllLinesDirectoryDialog(boolean smsMode, Consumer<JSONObject> onSelected);
    void openAllConversationsDialog();
    void openLineHistoryDialog();
    void openConversationThreadDialog(String lineId, String transport, String title, String peer);
    void openReplyLinePickerDialog(String mode, String target, JSONObject event);
    void openLinePickerSheet(JSONArray snapshot, int currentIndex, boolean smsMode, Consumer<Integer> onPicked);
    default void openLinePickerSheet(JSONArray snapshot, int currentIndex, boolean smsMode,
                                     String customTitle, Consumer<Integer> onPicked) {
        openLinePickerSheet(snapshot, currentIndex, smsMode, onPicked);
    }

    String getDraftNumber();
    void setDraftNumber(String value);
    String getDraftMessage();
    void setDraftMessage(String value);
    String getSelectedLineId();
    String getSelectedCardId();
    default String getSelectedLocalToken() { return ""; }
    void setSelectedLine(String lineId, String cardId);
    default void setSelectedLine(String lineId, String cardId, String localToken) {
        setSelectedLine(lineId, cardId);
    }
    int getSelectedRoute();
    void setSelectedRoute(int route);
    default String getMessageFilterLineId() { return ""; }
    default String getMessageFilterCardId() { return ""; }
    default void setMessageFilterLine(String lineId, String cardId) {}
    default void openCallsForLine(String lineId, String cardId, String localToken, int preferredRoute) {
        setSelectedLine(lineId, cardId, localToken);
        setSelectedRoute(preferredRoute);
        openTab(TAB_CALLS);
    }
    default void openMessagesForLine(String lineId, String cardId, String localToken, int preferredRoute) {
        setMessageFilterLine(lineId, cardId);
        setSelectedLine(lineId, cardId, localToken);
        setSelectedRoute(preferredRoute);
        setComposingMessage(false);
        openTab(TAB_MESSAGES);
    }
    boolean isComposingMessage();
    void setComposingMessage(boolean composing);
    String getReplyBannerPeer();
    JSONObject getPinnedLine();
    void clearPinnedReply();
    long getComposeDraftVersion();
    void prepareLocalReply(String peer);

    // Readers helpers
    List<UsbDevice> attachedCcidDevices();
    String usbReaderKey(UsbDevice device);
    String usbLegacyAttachmentKey(UsbDevice device);
    boolean hasUsbPermission(UsbDevice device);
    int readerAccessStatusRes(UsbDevice device);
    boolean readerAccessCanRequest(String attachment);
    void requestReaderAccess(String attachment);
    void shareReaders(boolean enabled);
    void refreshReaderMetadata();

    // Recent events & Activity log
    long activityLogRevision();
    List<String[]> recentActivityEntries(Context context);

    // QR scanning for both onboarding and eSIM LPA
    void launchQrScanner(Consumer<String> onResult);
    void requestMicrophonePermission();
    boolean hasMicrophonePermission();

    // Remote history & conversations
    void loadRemoteCallHistory(Consumer<JSONArray> onLoaded, Consumer<String> onError);
    void loadRemoteConversations(Consumer<JSONArray> onLoaded, Consumer<String> onError);
    long accountEpoch();
    boolean messageBusy();

    // Permissions & background keepalive readiness
    boolean hasNotificationPermission();
    boolean isIgnoringBatteryOptimizations();
    void requestNotificationPermissionOrSettings();
    default com.lovitus.mddagent.PermissionReadiness.KeepAliveReadiness keepAliveReadiness() {
        return new com.lovitus.mddagent.PermissionReadiness.KeepAliveReadiness(
            com.lovitus.mddagent.PermissionReadiness.VENDOR_GENERIC,
            hasNotificationPermission(),
            isIgnoringBatteryOptimizations(),
            true,
            com.lovitus.mddagent.PermissionReadiness.AutoStartState.UNKNOWN,
            true,
            false,
            false,
            "",
            com.lovitus.mddagent.PermissionReadiness.AutoStartState.UNKNOWN,
            false
        );
    }
    default com.lovitus.mddagent.ProcessExitMonitor.AbnormalKill lastAbnormalKill() { return null; }
    default void acknowledgeAbnormalKill() {}
    default void openAutoStartSettings(String targetPackage) {}
    default void openVendorBatteryPolicySettings(String targetPackage, String targetLabel) { openBatterySettings(); }
    default void confirmMiuiBatteryPolicyUnrestricted() {}

    // Unread SMS & missed-call badges
    int missedCallCount();
    int unreadSmsCount();
    int unreadSmsCountForLocalThread(String peer);
    int unreadSmsCountForRemoteThread(String lineId, String transport, String peer);
    void markLocalSmsThreadRead(String peer);
    void markAllSmsRead();

    // Outbound notifications (Telegram & Email)
    LocalNotificationStore localNotificationStore();
    LocalNotificationDispatcher localNotificationDispatcher();
}
