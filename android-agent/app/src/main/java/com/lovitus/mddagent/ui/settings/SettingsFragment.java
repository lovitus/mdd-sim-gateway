package com.lovitus.mddagent.ui.settings;

import android.content.Context;
import android.content.res.ColorStateList;
import android.graphics.Typeface;
import android.os.Bundle;
import android.text.InputType;
import android.view.LayoutInflater;
import android.view.View;
import android.view.ViewGroup;
import android.view.inputmethod.EditorInfo;
import android.widget.EditText;
import android.widget.LinearLayout;
import android.widget.TextView;
import android.widget.Toast;

import androidx.annotation.NonNull;
import androidx.annotation.Nullable;
import androidx.fragment.app.Fragment;

import com.google.android.material.button.MaterialButton;
import com.google.android.material.button.MaterialButtonToggleGroup;
import com.google.android.material.materialswitch.MaterialSwitch;
import com.google.android.material.textfield.TextInputEditText;
import com.google.android.material.textfield.TextInputLayout;
import com.lovitus.mddagent.R;
import com.lovitus.mddagent.databinding.FragmentSettingsBinding;
import com.lovitus.mddagent.local.LocalVowifiController;
import com.lovitus.mddagent.ui.common.AppBridge;
import com.lovitus.mddagent.ui.common.ThemeTokens;
import com.lovitus.mddagent.usb.UsbPreferences;

import org.json.JSONObject;

/**
 * Settings workspace for Core Connection, Local VoWiFi overrides, USB Auto-Connect defaults, and Diagnostics.
 */
public final class SettingsFragment extends Fragment {
    private FragmentSettingsBinding binding;
    private AppBridge bridge;
    private String builtDepsKey = "";

    @Override
    public void onAttach(@NonNull Context context) {
        super.onAttach(context);
        if (context instanceof AppBridge) bridge = (AppBridge) context;
    }

    @Nullable
    @Override
    public View onCreateView(@NonNull LayoutInflater inflater, @Nullable ViewGroup container,
                             @Nullable Bundle savedInstanceState) {
        binding = FragmentSettingsBinding.inflate(inflater, container, false);
        render();
        return binding.getRoot();
    }

    @Override
    public void onDestroyView() {
        super.onDestroyView();
        binding = null;
        builtDepsKey = "";
    }

    public void refreshState() {
        if (binding == null || bridge == null || getContext() == null) return;
        if (!currentDepsKey().equals(builtDepsKey)) {
            render();
        }
    }

    private String currentDepsKey() {
        if (bridge == null) return "";
        return (bridge.usbPreferences() != null) + "|"
            + (bridge.localVowifi() != null) + "|"
            + bridge.isLoggedIn() + "|"
            + bridge.savedConfig().optString("server");
    }

    private void render() {
        if (binding == null || bridge == null || getContext() == null) return;
        Context c = getContext();
        builtDepsKey = currentDepsKey();
        LinearLayout content = binding.settingsContent;
        content.removeAllViews();

        JSONObject cfg = bridge.savedConfig();

        // 1. Core Connection Card
        LinearLayout connCard = ThemeTokens.surfaceCard(c);
        connCard.addView(ThemeTokens.sectionTitle(c, R.string.connection_section));
        String serverUrl = cfg.optString("server").trim();
        MaterialButton gwBtn;
        if (!serverUrl.isEmpty()) {
            TextView srv = ThemeTokens.text(c, serverUrl, 15f);
            srv.setTypeface(null, Typeface.BOLD);
            connCard.addView(srv);

            TextView tls = ThemeTokens.text(c,
                getString(cfg.optString("pin").isEmpty() ? R.string.tls_system : R.string.tls_pinned), 12.5f);
            tls.setTextColor(ThemeTokens.textSecondary(c));
            connCard.addView(tls);

            gwBtn = ThemeTokens.tonalButton(c, getString(R.string.gateway), 0);
            gwBtn.setId(R.id.gateway_manage);
            gwBtn.setOnClickListener(v -> bridge.openGatewayBrowser());
        } else {
            TextView offlineTv = ThemeTokens.text(c, getString(R.string.gateway_not_configured), 13.5f);
            offlineTv.setTextColor(ThemeTokens.textSecondary(c));
            connCard.addView(offlineTv);

            gwBtn = ThemeTokens.outlinedButton(c, getString(R.string.connect_gateway_cta));
            gwBtn.setId(R.id.gateway_manage);
            gwBtn.setOnClickListener(v -> bridge.openTab(AppBridge.TAB_HOME));
        }
        LinearLayout.LayoutParams gwLp = new LinearLayout.LayoutParams(-1, -2);
        gwLp.topMargin = ThemeTokens.dp(c, 8);
        connCard.addView(gwBtn, gwLp);
        content.addView(connCard);

        // 2. USB Auto-Connect Defaults Card
        UsbPreferences usbPrefs = bridge.usbPreferences();
        if (usbPrefs != null) {
            UsbPreferences.GlobalDefaults def = usbPrefs.getGlobalDefaults();
            LinearLayout usbCard = ThemeTokens.surfaceCard(c);
            usbCard.addView(ThemeTokens.sectionTitle(c, R.string.usb_defaults_section));

            MaterialSwitch autoAttach = new MaterialSwitch(c);
            autoAttach.setText(R.string.usb_auto_connect);
            autoAttach.setChecked(def.defaultAutoConnect);
            usbCard.addView(autoAttach);

            MaterialSwitch autoShare = new MaterialSwitch(c);
            autoShare.setText(R.string.usb_auto_share_online);
            autoShare.setChecked(def.defaultAutoShareWhenOnline);
            usbCard.addView(autoShare);

            MaterialButtonToggleGroup prefMode = new MaterialButtonToggleGroup(c);
            prefMode.setSingleSelection(true);
            prefMode.setSelectionRequired(true);
            UsbPreferences.PreferredMode[] modes = {
                UsbPreferences.PreferredMode.AUTO,
                UsbPreferences.PreferredMode.LOCAL,
                UsbPreferences.PreferredMode.REMOTE
            };
            int[] modeLabels = {
                R.string.usb_preferred_mode_auto,
                R.string.usb_preferred_mode_local,
                R.string.usb_preferred_mode_remote
            };
            int[] btnIds = new int[3];
            for (int i = 0; i < 3; i++) {
                MaterialButton b = ThemeTokens.outlinedButton(c, getString(modeLabels[i]));
                b.setId(View.generateViewId());
                btnIds[i] = b.getId();
                b.setCheckable(true);
                b.setMinHeight(ThemeTokens.dp(c, 48));
                b.setMinimumHeight(ThemeTokens.dp(c, 48));
                b.setBackgroundTintList(new ColorStateList(
                    new int[][]{new int[]{android.R.attr.state_checked}, new int[]{}},
                    new int[]{ThemeTokens.tonalTealBg(c), ThemeTokens.bgCard(c)}));
                b.setTextColor(new ColorStateList(
                    new int[][]{new int[]{android.R.attr.state_checked}, new int[]{}},
                    new int[]{ThemeTokens.tonalTealText(c), ThemeTokens.textSecondary(c)}));
                prefMode.addView(b, new LinearLayout.LayoutParams(0, -2, 1));
                if (def.defaultPreferredMode == modes[i]) prefMode.check(btnIds[i]);
            }
            LinearLayout.LayoutParams plp = new LinearLayout.LayoutParams(-1, -2);
            plp.topMargin = ThemeTokens.dp(c, 6);
            usbCard.addView(prefMode, plp);

            Runnable saveUsb = () -> {
                int checkedId = prefMode.getCheckedButtonId();
                UsbPreferences.PreferredMode chosen = UsbPreferences.PreferredMode.AUTO;
                if (checkedId == btnIds[1]) chosen = UsbPreferences.PreferredMode.LOCAL;
                else if (checkedId == btnIds[2]) chosen = UsbPreferences.PreferredMode.REMOTE;
                final UsbPreferences.GlobalDefaults nextDef = new UsbPreferences.GlobalDefaults(
                    autoAttach.isChecked(), chosen, autoShare.isChecked());
                bridge.ioExecutor().execute(() -> {
                    try {
                        usbPrefs.setGlobalDefaults(nextDef);
                    } catch (RuntimeException ex) {
                        android.app.Activity act = getActivity();
                        if (act != null) act.runOnUiThread(() -> { if (isAdded()) bridge.showError(ex.getMessage()); });
                    }
                });
            };
            autoAttach.setOnCheckedChangeListener((b, v) -> saveUsb.run());
            autoShare.setOnCheckedChangeListener((b, v) -> saveUsb.run());
            prefMode.addOnButtonCheckedListener((g, id, checked) -> { if (checked) saveUsb.run(); });
            content.addView(usbCard);
        }

        // 3. Local VoWiFi Carrier Overrides Card
        LocalVowifiController lv = bridge.localVowifi();
        if (lv != null) {
            LocalVowifiController.Overrides ov = lv.getOverrides();
            LinearLayout lvCard = ThemeTokens.surfaceCard(c);
            lvCard.addView(ThemeTokens.sectionTitle(c, R.string.local_vowifi_settings_section));

            EditText epdgIn = addInput(c, lvCard, R.string.local_vowifi_epdg, ov.epdgAddress);
            EditText pcscfIn = addInput(c, lvCard, R.string.local_vowifi_pcscf, ov.pcscf);
            EditText apnIn = addInput(c, lvCard, R.string.local_vowifi_apn, ov.imsApn);
            EditText paniIn = addInput(c, lvCard, R.string.local_vowifi_pani, ov.pani);
            EditText codecIn = addInput(c, lvCard, R.string.local_vowifi_codec, ov.codec);

            MaterialSwitch autoReg = new MaterialSwitch(c);
            autoReg.setText(R.string.local_vowifi_auto_reg);
            autoReg.setChecked(ov.autoRegisterOnLocal);
            lvCard.addView(autoReg);

            MaterialButton saveOv = ThemeTokens.tonalButton(c, getString(R.string.save_settings), 0);
            LinearLayout.LayoutParams slp = new LinearLayout.LayoutParams(-1, -2);
            slp.topMargin = ThemeTokens.dp(c, 8);
            saveOv.setOnClickListener(v -> {
                final LocalVowifiController.Overrides nextOv = new LocalVowifiController.Overrides(
                    epdgIn.getText().toString(),
                    pcscfIn.getText().toString(),
                    apnIn.getText().toString(),
                    paniIn.getText().toString(),
                    codecIn.getText().toString(),
                    autoReg.isChecked()
                );
                bridge.ioExecutor().execute(() -> {
                    lv.saveOverrides(nextOv);
                    android.app.Activity act = getActivity();
                    if (act != null) {
                        act.runOnUiThread(() -> {
                            if (isAdded()) {
                                Toast.makeText(requireContext(), R.string.settings_saved_toast, Toast.LENGTH_SHORT).show();
                            }
                        });
                    }
                });
            });
            lvCard.addView(saveOv, slp);
            content.addView(lvCard);
        }

        // 4. Device & Diagnostics Card
        LinearLayout devCard = ThemeTokens.surfaceCard(c);
        devCard.addView(ThemeTokens.sectionTitle(c, R.string.device_section));
        devCard.addView(ThemeTokens.text(c, versionLabel(c), 14f));
        String revision = getString(R.string.source_revision);
        TextView rev = ThemeTokens.text(c, getString(R.string.revision_label,
            "unknown".equals(revision) ? getString(R.string.unknown)
                : revision.substring(0, Math.min(12, revision.length()))), 12.5f);
        rev.setTextColor(ThemeTokens.textSecondary(c));
        devCard.addView(rev);

        LinearLayout devBtns = ThemeTokens.horizontalRow(c, 8, 0);
        MaterialButton diagBtn = ThemeTokens.outlinedButton(c, getString(R.string.diagnostics));
        diagBtn.setId(R.id.diagnostics_open);
        diagBtn.setOnClickListener(v -> bridge.openDiagnostics());
        ThemeTokens.addWeighted(devBtns, diagBtn, 0);

        MaterialButton batBtn = ThemeTokens.outlinedButton(c, getString(R.string.battery));
        batBtn.setOnClickListener(v -> bridge.openBatterySettings());
        ThemeTokens.addWeighted(devBtns, batBtn, 8);
        devCard.addView(devBtns);
        content.addView(devCard);

        // 5. Account Actions Card
        LinearLayout acctCard = ThemeTokens.surfaceCard(c);
        acctCard.addView(ThemeTokens.sectionTitle(c, R.string.account_section));
        LinearLayout acctRow = ThemeTokens.horizontalRow(c, 4, 8);

        MaterialButton signInAgainBtn = ThemeTokens.outlinedButton(c, getString(R.string.sign_in_again));
        signInAgainBtn.setId(R.id.sign_in_again);
        signInAgainBtn.setOnClickListener(v -> bridge.signInAgain());
        ThemeTokens.addWeighted(acctRow, signInAgainBtn, 0);

        MaterialButton forgetBtn = ThemeTokens.outlinedButton(c, getString(R.string.forget_login));
        forgetBtn.setId(R.id.forget_login);
        forgetBtn.setOnClickListener(v -> bridge.forgetSavedPassword());
        ThemeTokens.addWeighted(acctRow, forgetBtn, 8);
        acctCard.addView(acctRow);

        MaterialButton logoutBtn = ThemeTokens.dangerButton(c, getString(R.string.logout), 0);
        logoutBtn.setId(R.id.logout);
        logoutBtn.setOnClickListener(v -> bridge.logoutAccount());
        acctCard.addView(logoutBtn);

        MaterialButton helpBtn = ThemeTokens.outlinedButton(c, getString(R.string.help));
        LinearLayout.LayoutParams hlp = new LinearLayout.LayoutParams(-1, -2);
        hlp.topMargin = ThemeTokens.dp(c, 8);
        helpBtn.setOnClickListener(v -> bridge.showError(getString(R.string.help_text)));
        acctCard.addView(helpBtn, hlp);

        content.addView(acctCard);
    }

    private EditText addInput(Context c, LinearLayout parent, int hintRes, String value) {
        TextInputLayout til = new TextInputLayout(c);
        til.setBoxBackgroundMode(TextInputLayout.BOX_BACKGROUND_OUTLINE);
        til.setHint(getString(hintRes));
        til.setBoxCornerRadii(ThemeTokens.dp(c, 12), ThemeTokens.dp(c, 12), ThemeTokens.dp(c, 12), ThemeTokens.dp(c, 12));
        TextInputEditText edit = new TextInputEditText(til.getContext());
        edit.setSingleLine(true);
        edit.setTextSize(14f);
        edit.setInputType(InputType.TYPE_CLASS_TEXT);
        edit.setImeOptions(EditorInfo.IME_FLAG_NO_EXTRACT_UI | EditorInfo.IME_FLAG_NO_FULLSCREEN);
        edit.setText(value);
        til.addView(edit, new LinearLayout.LayoutParams(-1, -2));
        LinearLayout.LayoutParams lp = new LinearLayout.LayoutParams(-1, -2);
        lp.bottomMargin = ThemeTokens.dp(c, 8);
        parent.addView(til, lp);
        return edit;
    }

    private static String versionLabel(Context c) {
        try {
            android.content.pm.PackageInfo info = c.getPackageManager().getPackageInfo(c.getPackageName(), 0);
            return c.getString(R.string.version_label, info.versionName, info.getLongVersionCode());
        } catch (android.content.pm.PackageManager.NameNotFoundException e) {
            return c.getString(R.string.unknown);
        }
    }
}
