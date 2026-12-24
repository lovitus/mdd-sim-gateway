package com.lovitus.mddagent;

import android.app.AlertDialog;
import android.content.ClipData;
import android.content.ClipboardManager;
import android.graphics.Typeface;
import android.os.Handler;
import android.os.Looper;
import android.text.InputType;
import android.view.Gravity;
import android.view.View;
import android.widget.Button;
import android.widget.CheckBox;
import android.widget.EditText;
import android.widget.LinearLayout;
import android.widget.TextView;
import android.widget.Toast;

import androidx.appcompat.app.AppCompatActivity;

import com.google.android.material.button.MaterialButton;
import com.google.android.material.checkbox.MaterialCheckBox;
import com.google.android.material.textfield.TextInputLayout;
import com.lovitus.mddagent.ui.common.ThemeTokens;

import org.json.JSONObject;

import java.util.Date;
import java.util.concurrent.ExecutorService;
import java.util.function.Consumer;

/**
 * Owns Gateway login/enrollment UI, TLS certificate inspection & trust confirmation,
 * encrypted draft persistence, and session login state machine.
 */
final class GatewayAuthController {
    interface Host {
        boolean isResettingStorage();
        String storageError();
        JSONObject savedConfig();
        long savedStorageEpoch();
        void onAuthenticated(JSONObject savedConfig);
        void showError(String message);
        void showConfirm(String message, Runnable onConfirm);
        void launchQrScanner(Consumer<String> onResult);
        void reloadStorage();
        void render();
    }

    private final AppCompatActivity activity;
    private final ExecutorService io;
    private final Host host;
    private final Handler draftHandler = new Handler(Looper.getMainLooper());
    private final Runnable saveDraft = this::persistLoginDraft;

    private EditText server, pin, username, password;
    private CheckBox rememberLogin;
    private TextView draftStatus;
    private MaterialButton connectBtn;
    private Runnable onAuthenticatedHook;
    private long formRevision;
    private boolean certificateExpanded;
    private boolean populatingLogin;
    private volatile boolean loginBusy;
    private volatile long loginVersion;
    private volatile GatewayApi loginRequest;
    private LoginProfile loginProfile;

    GatewayAuthController(AppCompatActivity activity, ExecutorService io, Host host) {
        this.activity = activity;
        this.io = io;
        this.host = host;
    }

    void restoreRetained(Object retained) {
        if (retained instanceof LoginProfile && ((LoginProfile) retained).storageEpoch == ConfigStore.currentEpoch()) {
            loginProfile = (LoginProfile) retained;
        }
    }

    Object retainForConfigChange(boolean resettingStorage) {
        captureLoginDraft();
        return !resettingStorage && loginProfile != null && loginProfile.storageEpoch == ConfigStore.currentEpoch()
            ? loginProfile : null;
    }

    void onStorageLoaded(JSONObject loaded, long epoch) {
        if (loginProfile == null || loginProfile.storageEpoch != epoch) {
            loginProfile = LoginProfile.read(loaded, epoch);
        }
    }

    void clearProfileIfEpochChanged() {
        if (loginProfile != null && loginProfile.storageEpoch != ConfigStore.currentEpoch()) {
            loginProfile = null;
        }
    }

    void resetOnStorageReset() {
        loginProfile = null;
        clearLoginViews();
        formRevision++;
    }

    void setOnAuthenticatedHook(Runnable hook) {
        this.onAuthenticatedHook = hook;
    }

    long formRevision() {
        return formRevision;
    }

    boolean isLoginBusy() {
        return loginBusy;
    }

    void onStop() {
        captureLoginDraft();
        persistLoginDraft();
    }

    void onDestroy() {
        cancelLogin();
        draftHandler.removeCallbacks(saveDraft);
    }

    void cancelPendingDraftSave() {
        draftHandler.removeCallbacks(saveDraft);
    }

    void onLoginContainerDestroyed() {
        captureLoginDraft();
        clearLoginViews();
    }

    private void clearLoginViews() {
        server = pin = username = password = null;
        rememberLogin = null;
        draftStatus = null;
        connectBtn = null;
    }

    void onHomeDestroyView() {
        onLoginContainerDestroyed();
    }

    void populateLoginSection(LinearLayout container) {
        if (loginProfile == null || loginProfile.storageEpoch != host.savedStorageEpoch()) {
            loginProfile = LoginProfile.read(host.savedConfig(), host.savedStorageEpoch());
        }
        populatingLogin = true;
        try {
            LinearLayout quickRow = ThemeTokens.horizontalRow(activity, 4, 8);
            MaterialButton pastePkg = ThemeTokens.tonalButton(activity,
                activity.getString(R.string.import_enrollment_package), R.drawable.ic_mdd_paste);
            pastePkg.setOnClickListener(v -> openEnrollmentImportDialog());
            ThemeTokens.addWeighted(quickRow, pastePkg, 0);

            MaterialButton scanQr = ThemeTokens.outlinedButton(activity, activity.getString(R.string.scan));
            scanQr.setIconResource(R.drawable.ic_mdd_qr);
            scanQr.setIconGravity(MaterialButton.ICON_GRAVITY_TEXT_START);
            scanQr.setOnClickListener(v -> host.launchQrScanner(this::importSetup));
            ThemeTokens.addWeighted(quickRow, scanQr, 8);
            container.addView(quickRow);

            server = ThemeTokens.outlinedInput(activity, container, R.id.gateway_server, R.string.server,
                InputType.TYPE_CLASS_TEXT | InputType.TYPE_TEXT_VARIATION_URI, true, loginProfile.address);
            server.setSaveEnabled(false);
            server.setSaveFromParentEnabled(false);

            username = ThemeTokens.outlinedInput(activity, container, R.id.gateway_username, R.string.username,
                InputType.TYPE_CLASS_TEXT, true, loginProfile.username);
            username.setSaveEnabled(false);
            username.setSaveFromParentEnabled(false);

            password = ThemeTokens.outlinedInput(activity, container, R.id.gateway_password, R.string.password,
                InputType.TYPE_CLASS_TEXT | InputType.TYPE_TEXT_VARIATION_PASSWORD, true, loginProfile.password);
            password.setSaveEnabled(false);
            password.setSaveFromParentEnabled(false);
            View pwBox = container.getChildAt(container.getChildCount() - 1);
            if (pwBox instanceof TextInputLayout) {
                ((TextInputLayout) pwBox).setEndIconMode(TextInputLayout.END_ICON_PASSWORD_TOGGLE);
            }

            rememberLogin = new MaterialCheckBox(activity);
            rememberLogin.setId(R.id.login_remember);
            rememberLogin.setSaveEnabled(false);
            rememberLogin.setSaveFromParentEnabled(false);
            rememberLogin.setText(R.string.remember_login);
            rememberLogin.setChecked(loginProfile.remember);
            container.addView(rememberLogin);

            draftStatus = ThemeTokens.text(activity, "", 12f);
            draftStatus.setId(R.id.login_saved);
            container.addView(draftStatus);

            LinearLayout advRow = ThemeTokens.horizontalRow(activity, 4, 6);
            MaterialButton certBtn = ThemeTokens.outlinedButton(activity, activity.getString(R.string.certificate_options));
            certBtn.setId(R.id.certificate_options);
            ThemeTokens.addWeighted(advRow, certBtn, 0);

            MaterialButton helpBtn = ThemeTokens.outlinedButton(activity, activity.getString(R.string.help));
            helpBtn.setOnClickListener(v -> host.showError(activity.getString(R.string.help_text)));
            ThemeTokens.addWeighted(advRow, helpBtn, 8);
            container.addView(advRow);

            pin = ThemeTokens.outlinedInput(activity, container, R.id.gateway_pin, R.string.fingerprint,
                InputType.TYPE_CLASS_TEXT, true, loginProfile.manualPin);
            pin.setSaveEnabled(false);
            pin.setSaveFromParentEnabled(false);
            View pinBox = container.getChildAt(container.getChildCount() - 1);
            pinBox.setVisibility(certificateExpanded || !loginProfile.manualPin.isEmpty() ? View.VISIBLE : View.GONE);
            certBtn.setOnClickListener(v -> {
                captureLoginDraft();
                certificateExpanded = !certificateExpanded;
                pinBox.setVisibility(certificateExpanded || !pin.getText().toString().trim().isEmpty() ? View.VISIBLE : View.GONE);
            });

            watchLogin(server, true);
            watchLogin(username, true);
            watchLogin(password, false);
            watchLogin(pin, false);
            rememberLogin.setOnCheckedChangeListener((b, checked) -> {
                if (populatingLogin) return;
                captureLoginDraft();
                loginVersion++;
                if (draftStatus != null) {
                    draftStatus.setText("");
                    draftStatus.setTextColor(ThemeTokens.neutral(activity));
                }
                persistLoginDraft();
            });

            this.connectBtn = ThemeTokens.primaryButton(activity, activity.getString(R.string.connect), 0);
            this.connectBtn.setId(R.id.connect_gateway);
            this.connectBtn.setOnClickListener(v -> login());
            LinearLayout.LayoutParams clp = new LinearLayout.LayoutParams(-1, -2);
            clp.topMargin = ThemeTokens.dp(activity, 8);
            container.addView(this.connectBtn, clp);
            setLoginBusy(loginBusy);
        } finally {
            populatingLogin = false;
        }
    }

    private void openEnrollmentImportDialog() {
        LinearLayout box = new LinearLayout(activity);
        box.setOrientation(LinearLayout.VERTICAL);
        box.setPadding(ThemeTokens.dp(activity, 18), ThemeTokens.dp(activity, 10),
            ThemeTokens.dp(activity, 18), ThemeTokens.dp(activity, 4));
        TextView hint = ThemeTokens.text(activity, activity.getString(R.string.import_dialog_hint), 13f);
        hint.setTextColor(ThemeTokens.textSecondary(activity));
        box.addView(hint);

        EditText v = new EditText(activity);
        v.setHint("{\"kind\":\"mdd-agent-connection\",\"version\":1,…}");
        v.setMinLines(4);
        v.setMaxLines(8);
        v.setGravity(Gravity.TOP | Gravity.START);
        v.setTextSize(13f);
        v.setTypeface(Typeface.MONOSPACE);
        v.setBackground(ThemeTokens.rounded(activity, ThemeTokens.bgPage(activity), ThemeTokens.strokeCard(activity), 10, 1));
        v.setPadding(ThemeTokens.dp(activity, 10), ThemeTokens.dp(activity, 10),
            ThemeTokens.dp(activity, 10), ThemeTokens.dp(activity, 10));
        LinearLayout.LayoutParams vLp = new LinearLayout.LayoutParams(-1, -2);
        vLp.topMargin = ThemeTokens.dp(activity, 8);
        box.addView(v, vLp);

        MaterialButton clipBtn = ThemeTokens.tonalButton(activity,
            activity.getString(R.string.paste_from_clipboard), R.drawable.ic_mdd_paste);
        clipBtn.setOnClickListener(btn -> {
            ClipboardManager cm = activity.getSystemService(ClipboardManager.class);
            ClipData clip = cm == null ? null : cm.getPrimaryClip();
            CharSequence item = clip != null && clip.getItemCount() > 0 ? clip.getItemAt(0).coerceToText(activity) : "";
            if (item == null || item.toString().trim().isEmpty()) {
                Toast.makeText(activity, R.string.clipboard_empty, Toast.LENGTH_SHORT).show();
                return;
            }
            v.setText(item.toString().trim());
            v.setSelection(v.getText().length());
        });
        LinearLayout.LayoutParams cLp = new LinearLayout.LayoutParams(-1, -2);
        cLp.topMargin = ThemeTokens.dp(activity, 8);
        box.addView(clipBtn, cLp);

        new AlertDialog.Builder(activity)
            .setTitle(R.string.import_enrollment_package)
            .setView(box)
            .setPositiveButton(R.string.confirm, (d, w) -> importSetup(v.getText().toString()))
            .setNegativeButton(R.string.cancel, null)
            .show();
    }

    void captureLoginDraft() {
        if (loginProfile == null || loginProfile.storageEpoch != ConfigStore.currentEpoch() || server == null) return;
        loginProfile.address = server.getText().toString();
        loginProfile.username = username.getText().toString();
        loginProfile.password = password.getText().toString();
        loginProfile.manualPin = pin.getText().toString();
        loginProfile.remember = rememberLogin.isChecked();
    }

    private void watchLogin(EditText field, boolean identity) {
        field.addTextChangedListener(new android.text.TextWatcher() {
            @Override public void beforeTextChanged(CharSequence s, int start, int count, int after) {}
            @Override public void onTextChanged(CharSequence s, int start, int before, int count) {
                if (populatingLogin) return;
                if (identity && loginProfile != null) {
                    String currentVal = s == null ? "" : s.toString();
                    String prevVal = field == server ? loginProfile.address : loginProfile.username;
                    if (!currentVal.equals(prevVal)) {
                        password.setText("");
                        if (field == server) {
                            pin.setText("");
                            loginProfile.enrollmentOrigin = loginProfile.agentID = loginProfile.agentToken = "";
                        }
                    }
                }
                captureLoginDraft();
                loginVersion++;
                if (draftStatus != null) {
                    draftStatus.setText("");
                    draftStatus.setTextColor(ThemeTokens.neutral(activity));
                }
                draftHandler.removeCallbacks(saveDraft);
                draftHandler.postDelayed(saveDraft, 350);
            }
            @Override public void afterTextChanged(android.text.Editable value) {}
        });
    }

    void persistLoginDraft() {
        persistLoginDraft(null);
    }

    private void persistLoginDraft(Runnable success) {
        draftHandler.removeCallbacks(saveDraft);
        if (host.isResettingStorage() || loginProfile == null
                || loginProfile.storageEpoch != ConfigStore.currentEpoch() || !host.storageError().isEmpty()) {
            return;
        }
        final JSONObject draft = loginProfile.persisted();
        final long version = loginVersion, epoch = loginProfile.storageEpoch;
        ConfigStore.intent(() -> {
            try {
                new ConfigStore(activity).update(current -> {
                    if (epoch != ConfigStore.currentEpoch()) throw new IllegalStateException("Login draft owner changed");
                    current.put("login_profile", draft);
                });
                activity.runOnUiThread(() -> {
                    if (activity.isDestroyed() || version != loginVersion || epoch != ConfigStore.currentEpoch()) return;
                    if (draftStatus != null) {
                        boolean remembered = draft.optBoolean("remember");
                        draftStatus.setText(remembered ? R.string.login_saved : R.string.password_not_saved);
                        draftStatus.setTextColor(remembered ? UiLabels.OK : UiLabels.NEUTRAL);
                    }
                    if (success != null) success.run();
                });
            } catch (Exception failure) {
                activity.runOnUiThread(() -> {
                    if (activity.isDestroyed() || version != loginVersion || epoch != ConfigStore.currentEpoch()) return;
                    if (draftStatus != null) {
                        draftStatus.setText(R.string.login_save_failed);
                        draftStatus.setTextColor(UiLabels.ERROR);
                    } else {
                        host.showError(activity.getString(R.string.login_save_failed));
                    }
                });
            }
        });
    }

    private void setLoginBusy(boolean busy) {
        loginBusy = busy;
        for (EditText f : new EditText[]{server, username, password, pin}) {
            if (f != null) f.setEnabled(!busy);
        }
        if (rememberLogin != null) rememberLogin.setEnabled(!busy);
        Button connect = this.connectBtn != null ? this.connectBtn : activity.findViewById(R.id.connect_gateway);
        if (connect != null) {
            connect.setEnabled(!busy);
            connect.setText(busy ? R.string.connecting : R.string.connect);
        }
    }

    private boolean currentLogin(long version) {
        return !activity.isDestroyed() && !activity.isFinishing() && loginBusy && loginVersion == version
            && loginProfile != null && loginProfile.storageEpoch == ConfigStore.currentEpoch();
    }

    void cancelLogin() {
        loginVersion++;
        setLoginBusy(false);
        GatewayApi req = loginRequest;
        loginRequest = null;
        if (req != null) req.close();
    }

    void forgetSavedPassword() {
        if (loginProfile == null || loginProfile.storageEpoch != host.savedStorageEpoch()) {
            loginProfile = LoginProfile.read(host.savedConfig(), host.savedStorageEpoch());
        }
        loginProfile.password = "";
        loginProfile.remember = false;
        loginVersion++;
        formRevision++;
        setLoginBusy(false);
        persistLoginDraft(() -> host.showError(activity.getString(R.string.password_forgotten)));
    }

    private void loginFailed(long version, Exception failure) {
        activity.runOnUiThread(() -> {
            if (!currentLogin(version)) return;
            setLoginBusy(false);
            host.showError(activity.getString(R.string.login_failed) + " " + RemoteCall.safe(failure));
        });
    }

    private void login() {
        if (loginProfile == null || loginProfile.storageEpoch != ConfigStore.currentEpoch()) {
            host.reloadStorage();
            return;
        }
        captureLoginDraft();
        final Endpoint endpoint;
        try {
            endpoint = loginProfile.endpoint();
        } catch (Exception failure) {
            host.showError(failure.getMessage());
            return;
        }
        final String user = loginProfile.username.trim(), pass = loginProfile.password;
        if (user.isEmpty() || pass.isEmpty()) {
            host.showError(activity.getString(R.string.login_credentials_required));
            return;
        }
        final long version = ++loginVersion, epoch = loginProfile.storageEpoch;
        final JSONObject draft = loginProfile.persisted();
        setLoginBusy(true);
        ConfigStore.intent(() -> {
            try {
                JSONObject current = new ConfigStore(activity).update(state -> {
                    if (epoch != ConfigStore.currentEpoch() || !currentLogin(version)) {
                        throw new IllegalStateException("Login draft owner changed");
                    }
                    state.put("login_profile", draft);
                });
                String previous = LoginProfile.pin(current, endpoint.origin);
                io.execute(() -> {
                    try {
                        CertificateProbe.Presented presented = CertificateProbe.inspect(endpoint);
                        activity.runOnUiThread(() -> {
                            if (!currentLogin(version)) return;
                            if (!endpoint.fingerprint.isEmpty() && !endpoint.fingerprint.equals(presented.fingerprint)) {
                                setLoginBusy(false);
                                host.showError(activity.getString(R.string.certificate_pin_mismatch));
                                return;
                            }
                            if (presented.fingerprint.equals(previous) || (previous.isEmpty() && !endpoint.fingerprint.isEmpty())) {
                                authenticate(version, endpoint, user, pass, previous, presented);
                                return;
                            }
                            String details = endpoint.origin + "\n\n"
                                + (previous.isEmpty() ? activity.getString(R.string.certificate_first_warning)
                                    : activity.getString(R.string.certificate_changed_warning) + "\n\n"
                                        + activity.getString(R.string.certificate_previous) + "\n" + previous)
                                + "\n\nSHA-256\n" + presented.fingerprint + "\n\n" + presented.subject
                                + "\n" + java.text.DateFormat.getDateInstance().format(new Date(presented.notAfter));
                            AlertDialog dialog = new AlertDialog.Builder(activity)
                                .setTitle(previous.isEmpty() ? R.string.certificate_first : R.string.certificate_changed)
                                .setMessage(details)
                                .setNegativeButton(R.string.cancel, (d, w) -> { loginVersion++; setLoginBusy(false); })
                                .setPositiveButton(R.string.certificate_trust, (d, w) -> {
                                    if (currentLogin(version)) authenticate(version, endpoint, user, pass, previous, presented);
                                })
                                .create();
                            dialog.setOnCancelListener(d -> { loginVersion++; setLoginBusy(false); });
                            dialog.show();
                        });
                    } catch (Exception failure) {
                        loginFailed(version, failure);
                    }
                });
            } catch (Exception failure) {
                loginFailed(version, failure);
            }
        });
    }

    private void authenticate(long version, Endpoint original, String user, String pass,
                              String previous, CertificateProbe.Presented certificate) {
        if (!currentLogin(version)) return;
        final String enrollmentOrigin = loginProfile.enrollmentOrigin;
        final String enrolledID = loginProfile.agentID;
        final String enrolledToken = loginProfile.agentToken;
        ConfigStore.intent(() -> {
            try {
                if (!currentLogin(version)) return;
                new ConfigStore(activity).update(current -> {
                    if (!currentLogin(version)) throw new IllegalStateException("Login target changed");
                    LoginProfile.acceptPin(current, original.origin, previous, certificate.fingerprint);
                });
                io.execute(() -> {
                    GatewayApi candidate = null;
                    try {
                        if (!currentLogin(version)) return;
                        Endpoint endpoint = new Endpoint(original.origin, certificate.fingerprint);
                        candidate = new GatewayApi(endpoint, "", "");
                        loginRequest = candidate;
                        if (!currentLogin(version)) return;
                        candidate.login(user, pass);
                        if (!currentLogin(version)) return;
                        final String token = candidate.token, csrf = candidate.csrf;
                        final String scope = candidate.authenticatedScope(), accountName = candidate.authenticatedName();
                        ConfigStore.intent(() -> {
                            try {
                                if (!currentLogin(version)) return;
                                JSONObject cfg = new ConfigStore(activity).update(current -> {
                                    if (!currentLogin(version)) throw new IllegalStateException("Login target changed");
                                    String prior = current.optString("server");
                                    if (!prior.isEmpty()) prior = new Endpoint(prior, "").origin;
                                    if (!prior.equals(endpoint.origin)) {
                                        current.remove("agent_token");
                                        current.remove("agent_id");
                                        current.remove("share");
                                    }
                                    if (enrollmentOrigin.equals(endpoint.origin) && !enrolledID.isEmpty() && !enrolledToken.isEmpty()) {
                                        current.put("agent_id", enrolledID).put("agent_token", enrolledToken);
                                    }
                                    MessageJournal.adoptConfirmedTrustChange(current, endpoint.origin, endpoint.fingerprint, accountName);
                                    current.put("server", endpoint.origin).put("pin", endpoint.fingerprint)
                                        .put("username", user).put("token", token).put("csrf", csrf)
                                        .put("account_scope", scope).put("account_user", accountName);
                                });
                                activity.runOnUiThread(() -> {
                                    if (!currentLogin(version)) return;
                                    setLoginBusy(false);
                                    host.onAuthenticated(cfg);
                                    if (onAuthenticatedHook != null) onAuthenticatedHook.run();
                                });
                            } catch (Exception failure) {
                                loginFailed(version, failure);
                            }
                        });
                    } catch (Exception failure) {
                        loginFailed(version, failure);
                    } finally {
                        if (loginRequest == candidate) loginRequest = null;
                        if (candidate != null) candidate.close();
                    }
                });
            } catch (Exception failure) {
                loginFailed(version, failure);
            }
        });
    }

    void importSetup(String data) {
        try {
            Setup s = new Setup(data);
            host.showConfirm(activity.getString(R.string.setup_confirm, s.endpoint.origin,
                    s.endpoint.fingerprint.isEmpty() ? activity.getString(R.string.tls_system) : s.endpoint.fingerprint),
                () -> {
                    captureLoginDraft();
                    loginVersion++;
                    setLoginBusy(false);
                    if (loginProfile == null) loginProfile = LoginProfile.read(host.savedConfig(), host.savedStorageEpoch());
                    loginProfile.address = s.endpoint.origin;
                    loginProfile.password = "";
                    loginProfile.manualPin = s.endpoint.fingerprint;
                    loginProfile.enrollmentOrigin = s.agentID.isEmpty() ? "" : s.endpoint.origin;
                    loginProfile.agentID = s.agentID;
                    loginProfile.agentToken = s.agentToken;
                    clearLoginViews();
                    formRevision++;
                    persistLoginDraft();
                    host.render();
                });
        } catch (Exception e) {
            host.showError(e.getMessage());
        }
    }
}
