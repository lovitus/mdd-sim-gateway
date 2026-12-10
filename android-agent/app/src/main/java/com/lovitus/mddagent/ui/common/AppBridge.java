package com.lovitus.mddagent.ui.common;

import android.content.Context;
import android.hardware.usb.UsbDevice;
import android.view.View;
import android.widget.EditText;
import android.widget.LinearLayout;
import android.widget.Spinner;

import com.lovitus.mddagent.AgentService;
import com.lovitus.mddagent.local.LocalEsimController;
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

    boolean isStorageLoaded();
    boolean isResettingStorage();
    String storageError();
    JSONObject savedConfig();
    boolean isLoggedIn();
    boolean isOnline();
    boolean isAvailable();
    boolean isSharing();

    UsbPreferences usbPreferences();
    UsbReaderArbiter arbiter();
    LocalEsimController localEsim();
    LocalVowifiController localVowifi();

    void openTab(int tab);
    void openEsim();
    void renderCurrent();
    LinearLayout primaryBar();

    void showError(String message);
    void showConfirm(String message, Runnable onConfirm);
    void copyToClipboard(String label, String value);

    // Gateway / onboarding helpers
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
    String lineLabel(JSONObject line);
    String middleIccid(String cardId);
    String cardSuffix(String cardId);
    String transportLabel(String mode);
    String callStateLabel(String code);
    int callStateColor(String code);
    String messageStateLabel(String code);
    String messageEventLabel(JSONObject event);
    String messageTimeLabel(JSONObject event);
    String messagePeer(JSONObject event);
    int messageColor(JSONObject event);
    String extractOtpCode(String body);
    int routeState(JSONObject line, String mode, boolean sms, boolean online);
    int routeColor(int state);
    String readinessReason(JSONObject reason);
    JSONArray messageHistoryRows(JSONArray events);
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
    Spinner createRichLineSpinner(Runnable onOpenSheet);
    View createLineStatusRow(JSONObject line, boolean online, boolean smsMode, boolean showChevron);

    String getDraftNumber();
    void setDraftNumber(String value);
    String getDraftMessage();
    void setDraftMessage(String value);
    String getSelectedLineId();
    String getSelectedCardId();
    void setSelectedLine(String lineId, String cardId);
    int getSelectedRoute();
    void setSelectedRoute(int route);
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

    // Message operations journal view helper
    void bindRemoteMessageOperations(LinearLayout container, boolean composingMode);
    void loadRemoteCallHistory(Consumer<JSONArray> onLoaded, Consumer<String> onError);
    void loadRemoteConversations(Consumer<JSONArray> onLoaded, Consumer<String> onError);
    long accountEpoch();
    boolean messageBusy();
}
