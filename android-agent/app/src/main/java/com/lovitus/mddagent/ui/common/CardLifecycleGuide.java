package com.lovitus.mddagent.ui.common;

import com.lovitus.mddagent.UiLabels;
import com.lovitus.mddagent.local.LocalProxyPoolStore;
import com.lovitus.mddagent.local.LocalVowifiController;
import com.lovitus.mddagent.usb.UsbReaderArbiter;

import org.json.JSONArray;
import org.json.JSONObject;

import java.util.ArrayList;
import java.util.Collections;
import java.util.List;
import java.util.Locale;

/**
 * Pure JVM-testable guided SIM/card lifecycle state derivation for Android
 * (ported from Windows desktop cardLifecycle.js with Android USB permission,
 * eUICC write-barrier, unreadable proxy-pool fail-closed, and multi-reader
 * session ownership support).
 */
public final class CardLifecycleGuide {
    private CardLifecycleGuide() {}

    public enum Tone {
        OK, INFO, BUSY, WARN, ERR, IDLE
    }

    public enum StepStatus {
        DONE, ACTIVE, WARN, ERR, PENDING
    }

    public enum ActionId {
        GRANT_USB,
        CONNECT_USB,
        RESET_USB,
        RESCAN_USB,
        READ_SIM,
        START_VOWIFI,
        RECONNECT_VOWIFI,
        RECOVER_PERMANENT,
        STOP_VOWIFI,
        OPEN_PROXY_POOL,
        OPEN_OVERRIDES,
        GO_CALLS,
        GO_MESSAGES,
        SWITCH_LOCAL,
        SWITCH_REMOTE,
        OPEN_LOGIN
    }

    public static final class Step {
        public final String key;
        public final String label;
        public final String caption;
        public final StepStatus status;

        public Step(String key, String label, String caption, StepStatus status) {
            this.key = key;
            this.label = label;
            this.caption = caption;
            this.status = status;
        }
    }

    public static final class Diagnosis {
        public final Tone tone;
        public final String layerLabel;
        public final String detail;
        public final String suggestion;

        public Diagnosis(Tone tone, String layerLabel, String detail, String suggestion) {
            this.tone = tone;
            this.layerLabel = layerLabel;
            this.detail = detail;
            this.suggestion = suggestion;
        }
    }

    public static final class Action {
        public final ActionId id;
        public final String label;
        public final boolean primary;

        public Action(ActionId id, String label, boolean primary) {
            this.id = id;
            this.label = label;
            this.primary = primary;
        }
    }

    public static final class OverseasInfo {
        public final boolean overseas;
        public final String regionHint;

        public OverseasInfo(boolean overseas, String regionHint) {
            this.overseas = overseas;
            this.regionHint = regionHint == null ? "" : regionHint;
        }
    }

    public static final class GuideModel {
        public final String readerKey;
        public final String mode; // "local" | "shared" | "usb_setup"
        public final Tone tone;
        public final String pillLabel;
        public final String title;
        public final String headline;
        public final String subline;
        public final List<Step> steps;
        public final Diagnosis diagnosis;
        public final Action primaryAction;
        public final Action secondaryAction;
        public final boolean needsAttention;

        public GuideModel(String readerKey, String mode, Tone tone, String pillLabel,
                          String title, String headline, String subline,
                          List<Step> steps, Diagnosis diagnosis,
                          Action primaryAction, Action secondaryAction, boolean needsAttention) {
            this.readerKey = readerKey == null ? "" : readerKey;
            this.mode = mode;
            this.tone = tone;
            this.pillLabel = pillLabel;
            this.title = title;
            this.headline = headline;
            this.subline = subline;
            this.steps = Collections.unmodifiableList(steps);
            this.diagnosis = diagnosis;
            this.primaryAction = primaryAction;
            this.secondaryAction = secondaryAction;
            this.needsAttention = needsAttention;
        }
    }

    public static final class Input {
        public String readerKey = "";
        public String readerLabel = "";
        public UsbReaderArbiter.ReaderSnapshot readerSnapshot;
        public boolean hasPermission = true;
        public LocalVowifiController.SimIdentity observedSim;
        public LocalVowifiController.State vowifiState;
        public LocalProxyPoolStore.Snapshot proxyPoolSnapshot;
        public boolean autoRegisterOnLocal;
        public boolean loggedIn;
        public boolean available;
        public boolean sharing;
        public boolean readerLinkOnline;
        public String sharedCardId = "";
        public JSONArray coreLines;
        public boolean snapshotIncomplete;
        public long nowMs = System.currentTimeMillis();
    }

    public static boolean isZhLocale() {
        Locale loc = Locale.getDefault();
        return loc != null && "zh".equalsIgnoreCase(loc.getLanguage());
    }

    private static final String[][] OVERSEAS_ICCID = {
        {"8944", "UK", "英国 (UK)"},
        {"8901", "US", "美国 (US)"},
        {"891", "US/CA", "北美 (US/CA)"},
        {"89852", "HK", "中国香港 (HK)"},
        {"89853", "MO", "中国澳门 (MO)"},
        {"89886", "TW", "中国台湾 (TW)"},
        {"8981", "JP", "日本 (JP)"},
        {"8982", "KR", "韩国 (KR)"},
        {"8965", "SG", "新加坡 (SG)"},
        {"8949", "DE", "德国 (DE)"},
        {"8933", "FR", "法国 (FR)"},
        {"8961", "AU", "澳大利亚 (AU)"},
        {"8931", "NL", "荷兰 (NL)"},
        {"8939", "IT", "意大利 (IT)"},
        {"8934", "ES", "西班牙 (ES)"},
        {"8941", "CH", "瑞士 (CH)"},
        {"8966", "TH", "泰国 (TH)"},
        {"8960", "MY", "马来西亚 (MY)"}
    };

    private static final String[][] OVERSEAS_MCC = {
        {"234", "UK", "英国 (UK)"},
        {"235", "UK", "英国 (UK)"},
        {"310", "US", "美国 (US)"},
        {"311", "US", "美国 (US)"},
        {"312", "US", "美国 (US)"},
        {"313", "US", "美国 (US)"},
        {"302", "CA", "加拿大 (CA)"},
        {"454", "HK", "中国香港 (HK)"},
        {"455", "MO", "中国澳门 (MO)"},
        {"466", "TW", "中国台湾 (TW)"},
        {"440", "JP", "日本 (JP)"},
        {"441", "JP", "日本 (JP)"},
        {"450", "KR", "韩国 (KR)"},
        {"525", "SG", "新加坡 (SG)"},
        {"262", "DE", "德国 (DE)"},
        {"208", "FR", "法国 (FR)"},
        {"505", "AU", "澳大利亚 (AU)"},
        {"204", "NL", "荷兰 (NL)"}
    };

    public static OverseasInfo detectOverseasCard(String iccid, String imsi, boolean zh) {
        String cleanImsi = digitsOnly(imsi);
        if (cleanImsi.length() >= 3) {
            String mcc = cleanImsi.substring(0, 3);
            if ("460".equals(mcc)) {
                return new OverseasInfo(false, zh ? "中国大陆 (CN)" : "Mainland China (CN)");
            }
            for (String[] row : OVERSEAS_MCC) {
                if (row[0].equals(mcc)) {
                    return new OverseasInfo(true, zh ? row[2] : row[1]);
                }
            }
            return new OverseasInfo(true, zh ? ("海外运营商 (MCC " + mcc + ")") : ("Overseas (MCC " + mcc + ")"));
        }
        String cleanIccid = digitsOnly(iccid);
        if (cleanIccid.startsWith("8986")) {
            return new OverseasInfo(false, zh ? "中国大陆 (CN)" : "Mainland China (CN)");
        }
        for (String[] row : OVERSEAS_ICCID) {
            if (cleanIccid.startsWith(row[0])) {
                return new OverseasInfo(true, zh ? row[2] : row[1]);
            }
        }
        if (cleanIccid.startsWith("89") && cleanIccid.length() >= 6) {
            return new OverseasInfo(true, zh ? "海外运营商" : "Overseas SIM");
        }
        return new OverseasInfo(false, "");
    }

    public static String humanizeCoreBlocked(JSONObject line, boolean online, boolean zh) {
        if (!online) return zh ? "Core 网关离线" : "Core gateway offline";
        if (line == null) return "";
        if (!line.optBoolean("enabled", true)) {
            return zh ? "Core 线路已停用" : "Line disabled on Core";
        }
        // mobile.go sends string "failure" (e.g. "observation_timeout", "provider_status_unavailable")
        Object rawFailure = line.opt("failure");
        if (rawFailure instanceof String) {
            String f = trim((String) rawFailure);
            if (!f.isEmpty()) return translateBlockedCode(f, zh);
        } else if (rawFailure instanceof JSONObject) {
            String reason = trim(((JSONObject) rawFailure).optString("reason", ((JSONObject) rawFailure).optString("code")));
            if (!reason.isEmpty()) return translateBlockedCode(reason, zh);
        }
        // Inspect real state.Readiness operations: {"ready": false, "blocked": [...], "facts": [{layer, condition, code, detail}]}
        JSONObject ops = line.optJSONObject("operations");
        if (ops != null) {
            String[] keys = {"vowifi_call", "cellular_call", "vowifi_sms", "cellular_sms"};
            for (String k : keys) {
                JSONObject op = ops.optJSONObject(k);
                if (op == null || op.optBoolean("ready")) continue;
                JSONArray blocked = op.optJSONArray("blocked");
                JSONArray facts = op.optJSONArray("facts");
                String firstBlockedLayer = (blocked != null && blocked.length() > 0) ? trim(blocked.optString(0)) : "";
                if (facts != null) {
                    for (int i = 0; i < facts.length(); i++) {
                        JSONObject fact = facts.optJSONObject(i);
                        if (fact == null) continue;
                        String layer = trim(fact.optString("layer"));
                        String cond = trim(fact.optString("condition"));
                        if (!firstBlockedLayer.isEmpty() && !firstBlockedLayer.equalsIgnoreCase(layer)) continue;
                        if ("ready".equalsIgnoreCase(cond)) continue;
                        String fCode = trim(fact.optString("code"));
                        if (!fCode.isEmpty()) return translateBlockedCode(fCode, zh);
                        String fDetail = trim(fact.optString("detail"));
                        if (!fDetail.isEmpty()) return fDetail;
                        if (!layer.isEmpty()) return translateBlockedLayer(layer, cond, zh);
                    }
                }
                if (!firstBlockedLayer.isEmpty()) {
                    return translateBlockedLayer(firstBlockedLayer, "", zh);
                }
                String legacyReason = trim(op.optString("reason", op.optString("code")));
                if (!legacyReason.isEmpty()) return translateBlockedCode(legacyReason, zh);
            }
        }
        // mobile.go sends string "ims" (e.g. "ready", "disabled", "unknown", "degraded")
        Object rawIms = line.opt("ims");
        if (rawIms instanceof String) {
            String st = trim((String) rawIms);
            if ("stopped".equalsIgnoreCase(st) || "disabled".equalsIgnoreCase(st)) {
                return zh ? "Core 侧 VoWiFi 未启用" : "VoWiFi stopped on Core";
            }
            if (!st.isEmpty() && !"ready".equalsIgnoreCase(st) && !"ok".equalsIgnoreCase(st) && !"unknown".equalsIgnoreCase(st)) {
                return translateBlockedCode(st, zh);
            }
        } else if (rawIms instanceof JSONObject) {
            JSONObject ims = (JSONObject) rawIms;
            String st = trim(ims.optString("state"));
            String code = trim(ims.optString("code"));
            if ("stopped".equalsIgnoreCase(st) || "disabled".equalsIgnoreCase(st)) {
                return zh ? "Core 侧 VoWiFi 未启用" : "VoWiFi stopped on Core";
            }
            if (!code.isEmpty() && !"ready".equalsIgnoreCase(code) && !"ok".equalsIgnoreCase(code)) {
                return translateBlockedCode(code, zh);
            }
        }
        return zh ? "等待 Core 注册就绪" : "Waiting for Core registration";
    }

    private static String translateBlockedLayer(String layer, String condition, boolean zh) {
        String lower = layer.toLowerCase(Locale.ROOT);
        switch (lower) {
            case "reader":
            case "agent":
                return zh ? "关联读卡器或 Agent 未就绪" : "Reader or agent not ready";
            case "sim":
            case "card":
                return zh ? "SIM 卡身份或状态未就绪" : "SIM card not ready";
            case "egress":
            case "proxy":
                return zh ? "出口代理未就绪" : "Egress proxy not ready";
            case "tunnel":
            case "swu":
                return zh ? "Core ePDG 隧道未就绪" : "Core ePDG tunnel not ready";
            case "ims":
            case "vowifi":
                return zh ? "Core IMS 注册未就绪" : "Core IMS not registered";
            case "modem":
            case "cellular":
                return zh ? "蜂窝调制解调器未就绪" : "Cellular modem not ready";
            default:
                return condition.isEmpty() ? layer : (layer + " (" + condition + ")");
        }
    }

    private static String translateBlockedCode(String code, boolean zh) {
        String lower = code.toLowerCase(Locale.ROOT);
        switch (lower) {
            case "observation_timeout":
                return zh ? "Core 状态观测超时" : "Core observation timeout";
            case "provider_status_unavailable":
                return zh ? "Provider 状态暂不可达" : "Provider status unavailable";
            case "card_not_present":
            case "no_card":
                return zh ? "未检测到 SIM 卡" : "SIM card not present";
            case "vowifi_disabled":
            case "vowifi_stopped":
                return zh ? "Core 侧 VoWiFi 未启动" : "VoWiFi stopped on Core";
            case "pin_required":
            case "sim_pin_required":
                return zh ? "SIM 需输入 PIN 解锁" : "SIM PIN unlock required";
            case "egress_not_ready":
            case "proxy_not_ready":
                return zh ? "出口代理未就绪" : "Egress proxy not ready";
            case "hardware_not_found":
                return zh ? "关联硬件未在线" : "Associated hardware offline";
            case "agent_offline":
                return zh ? "关联 Agent 已离线" : "Agent offline";
            case "permanent_rejection":
                return zh ? "运营商已永久拒绝注册" : "Permanently rejected by carrier";
            case "carrier_retry_after":
                return zh ? "遵循运营商退避窗口等待中" : "Carrier Retry-After holdoff active";
            default:
                return code;
        }
    }

    public static GuideModel deriveForReader(Input in, boolean zh) {
        String key = trim(in.readerKey);
        String title = trim(in.readerLabel).isEmpty() ? (key.isEmpty() ? (zh ? "USB 读卡器" : "USB Reader") : key) : trim(in.readerLabel);
        UsbReaderArbiter.ReaderSnapshot snap = in.readerSnapshot;
        boolean hasPerm = snap != null ? snap.hasPermission : in.hasPermission;

        // Case 0a: Missing USB Host permission
        if (!hasPerm) {
            List<Step> steps = new ArrayList<>();
            steps.add(new Step("usb", zh ? "1. USB 授权" : "1. USB Access",
                zh ? "等待系统授权" : "Permission required", StepStatus.WARN));
            steps.add(new Step("egress", zh ? "2. 出口与 IMEI" : "2. Egress & IMEI",
                zh ? "待授权后匹配" : "Pending access", StepStatus.PENDING));
            steps.add(new Step("tunnel", zh ? "3. ePDG / Core" : "3. ePDG / Core",
                zh ? "待建连" : "Waiting", StepStatus.PENDING));
            return new GuideModel(
                key, "usb_setup", Tone.WARN,
                zh ? "待授权 USB 读卡器" : "USB Permission Needed",
                title,
                zh ? "请先授予 MDD 访问此 USB CCID 读卡器的权限" : "Grant Android USB permission to access this CCID reader",
                zh ? "在系统弹窗中勾选「始终打开」并点击确定，后续插卡可自动接管。" : "Check 'Always open' in Android's prompt so future attachments connect automatically.",
                steps, null,
                new Action(ActionId.GRANT_USB, zh ? "授权 USB 读卡器" : "Grant USB Permission", true),
                null, true
            );
        }

        // Case 0b: Detached or not yet acquired
        if (snap == null || !snap.attached || snap.state == UsbReaderArbiter.ReaderState.DETACHED) {
            List<Step> steps = new ArrayList<>();
            steps.add(new Step("usb", zh ? "1. 读卡器接管" : "1. Reader Connect",
                zh ? "未连接" : "Disconnected", StepStatus.WARN));
            steps.add(new Step("sim", zh ? "2. SIM 检测" : "2. SIM Readback",
                zh ? "等待连接" : "Waiting", StepStatus.PENDING));
            steps.add(new Step("service", zh ? "3. 线路就绪" : "3. Line Ready",
                zh ? "等待连接" : "Waiting", StepStatus.PENDING));
            return new GuideModel(
                key, "usb_setup", Tone.IDLE,
                zh ? "未连接读卡器" : "Disconnected",
                title,
                zh ? "读卡器已插入但尚未接管，点击下方按钮立即连接" : "Reader attached but not yet connected",
                zh ? "接管后可在本机独占模式直接注册 VoWiFi，或切换共享给远程 Core。" : "Connect to register VoWiFi locally or share with remote Core.",
                steps, null,
                new Action(ActionId.CONNECT_USB, zh ? "连接读卡器" : "Connect Reader", true),
                null, true
            );
        }

        // Case 0c: USB Error Recovery
        if (snap.state == UsbReaderArbiter.ReaderState.ERROR_RECOVERY) {
            String err = trim(snap.lastError);
            List<Step> steps = new ArrayList<>();
            steps.add(new Step("usb", zh ? "1. 读卡器通信" : "1. USB Transport",
                zh ? "通信异常" : "Transport error", StepStatus.ERR));
            steps.add(new Step("sim", zh ? "2. SIM 检测" : "2. SIM Readback",
                zh ? "待恢复" : "Blocked", StepStatus.PENDING));
            steps.add(new Step("service", zh ? "3. 线路就绪" : "3. Line Ready",
                zh ? "待恢复" : "Blocked", StepStatus.PENDING));
            Diagnosis diag = new Diagnosis(
                Tone.ERR,
                zh ? "USB 读卡器层" : "USB Reader Layer",
                err.isEmpty() ? (zh ? "CCID 上电或通信失败" : "CCID power-on or transport failed") : err,
                zh ? "请确认 SIM 卡已插紧，或点击「USB 端口重置」尝试恢复读卡器。" : "Reseat the SIM card or run USB Port Reset to recover the reader."
            );
            return new GuideModel(
                key, "usb_setup", Tone.ERR,
                zh ? "读卡器异常" : "Reader Error",
                title,
                zh ? "USB CCID 读卡器初始化失败，请检查插卡或执行端口重置" : "USB CCID reader initialization failed",
                zh ? "若仍无法识别，请重新插拔 OTG 线缆或更换供电稳定的转接头。" : "Check SIM seating or reconnect the USB-OTG adapter.",
                steps, diag,
                new Action(ActionId.RESET_USB, zh ? "USB 端口重置" : "Reset USB Port", true),
                new Action(ActionId.CONNECT_USB, zh ? "重新扫描" : "Rescan", false),
                true
            );
        }

        // Case 1: REMOTE_SHARED -> 3-stage Core Shared pipeline
        if (snap.state == UsbReaderArbiter.ReaderState.REMOTE_SHARED) {
            return deriveSharedGuide(in, title, snap, zh);
        }

        // Case 2: LOCAL_OWNED (or ACQUIRING/SWITCHING) -> 5-stage Local VoWiFi pipeline
        return deriveLocalGuide(in, title, snap, zh);
    }

    private static GuideModel deriveSharedGuide(Input in, String title, UsbReaderArbiter.ReaderSnapshot snap, boolean zh) {
        String key = trim(in.readerKey);
        String iccid = !trim(in.sharedCardId).isEmpty()
            ? trim(in.sharedCardId)
            : (in.observedSim == null ? "" : trim(in.observedSim.iccid));
        boolean hasAtr = !trim(snap.atrHex).isEmpty();
        boolean coreTransportReady = in.loggedIn && in.available && in.sharing && in.readerLinkOnline;

        // Match unambiguous card_id in Core directory ONLY when snapshot is complete.
        JSONObject matchedLine = null;
        int matchCount = 0;
        if (!iccid.isEmpty() && in.coreLines != null && !in.snapshotIncomplete) {
            for (int i = 0; i < in.coreLines.length(); i++) {
                JSONObject row = in.coreLines.optJSONObject(i);
                if (row == null || row.optBoolean("is_local")) continue;
                if (iccid.equals(trim(row.optString("card_id")))) {
                    matchedLine = row;
                    matchCount++;
                }
            }
        }
        boolean unambiguousMatch = matchCount == 1 && matchedLine != null;
        boolean coreLineReady = unambiguousMatch && isCoreLineReady(matchedLine, in.loggedIn && in.available);

        String step2Caption;
        StepStatus step2Status;
        if (!in.loggedIn) {
            step2Status = StepStatus.WARN;
            step2Caption = zh ? "未登录 Core" : "Not signed in";
        } else if (!in.available) {
            step2Status = StepStatus.WARN;
            step2Caption = zh ? "在线已暂停" : "Availability paused";
        } else if (!in.sharing) {
            step2Status = StepStatus.WARN;
            step2Caption = zh ? "共享未开启" : "Sharing disabled";
        } else if (!in.readerLinkOnline) {
            step2Status = StepStatus.ACTIVE;
            step2Caption = zh ? "链路重连中…" : "Link reconnecting…";
        } else {
            step2Status = StepStatus.DONE;
            step2Caption = zh ? "已接入 Core" : "Connected to Core";
        }

        StepStatus step3Status;
        String step3Caption;
        if (!coreTransportReady) {
            step3Status = StepStatus.PENDING;
            step3Caption = zh ? "等待接入 Core" : "Waiting for Core link";
        } else if (in.snapshotIncomplete) {
            step3Status = StepStatus.ACTIVE;
            step3Caption = zh ? "目录部分同步中" : "Directory partial";
        } else if (matchCount > 1) {
            step3Status = StepStatus.WARN;
            step3Caption = zh ? "匹配到多条线路" : "Ambiguous Core lines";
        } else if (unambiguousMatch) {
            step3Status = coreLineReady ? StepStatus.DONE : StepStatus.WARN;
            step3Caption = coreLineReady
                ? (zh ? "Core 线路就绪" : "Core line ready")
                : humanizeCoreBlocked(matchedLine, true, zh);
        } else {
            step3Status = StepStatus.ACTIVE;
            step3Caption = zh ? "由 Core 托管 / 待纳管" : "Managed by Core";
        }

        List<Step> steps = new ArrayList<>();
        steps.add(new Step("sim", zh ? "1. 插卡检测" : "1. Card Check",
            !iccid.isEmpty() ? UiLabels.middleIccid(iccid) : (hasAtr ? (zh ? "读卡器已接入" : "Reader attached") : (zh ? "检测中…" : "Detecting…")),
            hasAtr || !iccid.isEmpty() ? StepStatus.DONE : StepStatus.ACTIVE));
        steps.add(new Step("core", zh ? "2. 共享给 Core" : "2. Core Share", step2Caption, step2Status));
        steps.add(new Step("remote", zh ? "3. 远端注册" : "3. Remote Line", step3Caption, step3Status));

        if (!in.loggedIn) {
            return new GuideModel(
                key, "shared", Tone.WARN,
                zh ? "共享模式（未登 Core）" : "Shared (Signed Out)",
                title,
                zh ? "读卡器当前处于共享模式，但未登录远程 Core" : "Reader is in Shared mode while signed out of Core",
                zh ? "如需在本机直接使用本地代理池注册 VoWiFi，请切换为「本地模式」；或前往首页登录 Core。" : "Switch to Local mode for on-device VoWiFi, or sign in to Core on Home.",
                steps, null,
                new Action(ActionId.SWITCH_LOCAL, zh ? "切为本地模式" : "Switch to Local", true),
                new Action(ActionId.OPEN_LOGIN, zh ? "去登录 Core" : "Sign In to Core", false),
                true
            );
        }

        if (unambiguousMatch && coreLineReady) {
            String lineName = trim(matchedLine.optString("name", matchedLine.optString("id")));
            return new GuideModel(
                key, "shared", Tone.OK,
                zh ? "Core 托管已就绪" : "Core Line Ready",
                title,
                zh ? ("已由远程 Core 注册就绪（" + lineName + "）") : ("Ready on remote Core (" + lineName + ")"),
                zh ? "可直接在「通话」「短信」页使用该线路；如需改用本机代理注册，可随时切为本地模式。" : "Use Calls or Messages tabs now, or switch to Local mode for on-device VoWiFi.",
                steps, null,
                new Action(ActionId.GO_CALLS, zh ? "去拨号 / 短信" : "Open Calls", true),
                new Action(ActionId.SWITCH_LOCAL, zh ? "切为本地模式" : "Switch to Local", false),
                false
            );
        }

        Tone overall = (!coreTransportReady || (unambiguousMatch && !coreLineReady)) ? Tone.WARN : Tone.INFO;
        String pill = coreTransportReady
            ? (unambiguousMatch ? (zh ? "Core 待就绪" : "Core Pending") : (zh ? "已共享给 Core" : "Shared to Core"))
            : step2Caption;
        String headline;
        if (!coreTransportReady) {
            headline = zh ? ("读卡器待共享至 Core：" + step2Caption) : ("Waiting to share with Core: " + step2Caption);
        } else if (unambiguousMatch) {
            headline = zh ? ("Core 已识别线路：" + step3Caption) : ("Core line status: " + step3Caption);
        } else {
            headline = zh ? "读卡器已共享给 Core 托管（可在 Core 服务端纳管，或切为本地独占）"
                : "Reader is shared to Core (provision on Core or switch to Local mode)";
        }
        return new GuideModel(
            key, "shared", overall, pill, title, headline,
            zh ? "本地模式支持直接绑定本地代理池与 15 位 IMEI，无需依赖远程 Core。" : "Local mode supports on-device proxy pool and 15-digit IMEI registration.",
            steps, null,
            new Action(ActionId.SWITCH_LOCAL, zh ? "切为本地模式" : "Switch to Local", true),
            null,
            overall == Tone.WARN
        );
    }

    private static boolean isCoreLineReady(JSONObject line, boolean online) {
        if (line == null || !online || !line.optBoolean("enabled", true)) return false;
        JSONObject ops = line.optJSONObject("operations");
        if (ops == null) return false;
        return isOpReady(ops, "vowifi_call") || isOpReady(ops, "cellular_call")
            || isOpReady(ops, "vowifi_sms") || isOpReady(ops, "cellular_sms");
    }

    private static boolean isOpReady(JSONObject ops, String key) {
        JSONObject op = ops.optJSONObject(key);
        return op != null && op.optBoolean("ready", false);
    }

    private static GuideModel deriveLocalGuide(Input in, String title, UsbReaderArbiter.ReaderSnapshot snap, boolean zh) {
        String key = trim(in.readerKey);
        LocalVowifiController.SimIdentity sim = in.observedSim;
        LocalVowifiController.State lv = in.vowifiState;

        String observedIccid = sim != null ? trim(sim.iccid) : "";
        String sessionCard = lv == null ? ""
            : (!trim(lv.sessionIccid).isEmpty() ? trim(lv.sessionIccid)
                : (lv.simIdentity != null ? trim(lv.simIdentity.iccid) : ""));
        // Scope call-lease/teardown blockers to the physical reader key, while keeping registration
        // readiness and per-SIM carrier policy strictly scoped to the observed SIM ICCID.
        boolean readerOwnsSession = lv != null && (key.equals(lv.readerKey) || trim(lv.readerKey).isEmpty());
        boolean ownsSession = readerOwnsSession
            && (observedIccid.isEmpty() || sessionCard.isEmpty() || observedIccid.equals(sessionCard));
        boolean otherReaderBusy = lv != null && !trim(lv.readerKey).isEmpty() && !key.equals(lv.readerKey)
            && (lv.imsRegistered || lv.registrationState == LocalVowifiController.RegistrationState.REGISTERING);
        boolean euiccBarrier = snap.hasActiveOrQueuedBarrier();

        String iccid = !observedIccid.isEmpty() ? observedIccid : (ownsSession ? sessionCard : "");
        String imsi = sim != null ? trim(sim.imsi) : (ownsSession && lv != null && lv.simIdentity != null ? trim(lv.simIdentity.imsi) : "");
        String msisdn = sim != null ? trim(sim.msisdn) : (ownsSession && lv != null && lv.simIdentity != null ? trim(lv.simIdentity.msisdn) : "");
        boolean pinRequired = (sim != null && sim.pinRequired)
            || (ownsSession && lv != null && ("pin_required".equals(lv.statusCode) || (lv.simIdentity != null && lv.simIdentity.pinRequired)));

        LocalProxyPoolStore.Snapshot pool = in.proxyPoolSnapshot;
        boolean poolHealthy = pool == null || pool.healthy;
        boolean hasPoolNodes = pool != null && !pool.profiles.isEmpty();

        String boundProxyId = LocalProxyPoolStore.MODE_DIRECT;
        String effectiveImei = LocalProxyPoolStore.PRESET_DEFAULT_IMEI;
        String proxyLabel = zh ? "直连（手机网络 / 本机 VPN）" : "Direct (Phone / VPN)";
        boolean missingBoundProxy = false;
        if (pool != null && poolHealthy) {
            LocalProxyPoolStore.CardBinding cb = iccid.isEmpty() ? null : pool.cardBindings.get(iccid);
            boundProxyId = cb != null ? cb.proxyId : pool.defaultProxyId;
            effectiveImei = (cb != null && !cb.imei.isEmpty()) ? cb.imei : pool.defaultImei;
            if (!LocalProxyPoolStore.MODE_DIRECT.equals(boundProxyId)) {
                LocalProxyPoolStore.ProxyProfile prof = pool.findProfile(boundProxyId);
                if (prof != null) {
                    proxyLabel = prof.name;
                } else {
                    missingBoundProxy = true;
                    proxyLabel = zh ? ("代理节点缺失 (" + boundProxyId + ")") : ("Missing proxy (" + boundProxyId + ")");
                }
            }
        }
        boolean isDirect = LocalProxyPoolStore.MODE_DIRECT.equals(boundProxyId);
        OverseasInfo overseas = detectOverseasCard(iccid, imsi, zh);

        LocalVowifiController.RegistrationState regState = (ownsSession && lv != null)
            ? lv.registrationState : LocalVowifiController.RegistrationState.STOPPED;
        String stage = (ownsSession && lv != null) ? trim(lv.registrationStage) : "stopped";
        String errLayer = (ownsSession && lv != null) ? trim(lv.failedLayer).toLowerCase(Locale.ROOT) : "";
        String code = (ownsSession && lv != null) ? trim(lv.statusCode) : "stopped";
        String detail = (ownsSession && lv != null) ? trim(lv.failureDetail) : "";
        int sipCode = (ownsSession && lv != null) ? lv.sipStatusCode : 0;
        boolean tunnelReady = ownsSession && lv != null && lv.tunnelReady;
        boolean imsReady = ownsSession && lv != null && lv.imsRegistered;
        boolean voiceReady = ownsSession && lv != null && lv.voiceAvailable;
        boolean smsReady = ownsSession && lv != null && lv.messagingAvailable;
        String localIp = (ownsSession && lv != null) ? trim(lv.localIp) : "";
        String pdnFamily = (ownsSession && lv != null) ? trim(lv.pdnFamily) : "";
        boolean reconnecting = ownsSession && lv != null && lv.reconnecting;
        int attempt = (ownsSession && lv != null) ? lv.reconnectAttempt : 0;
        long nextRetryAt = (ownsSession && lv != null) ? lv.nextRetryAtMs : 0L;
        boolean permanentFailure = lv != null && (lv.isPermanentFailureFor(iccid, key) || (ownsSession && lv.permanentFailure));
        boolean policyStorageUnrecoverable = lv != null && lv.policyStorageUnrecoverable;
        boolean carrierPolicyUnknown = lv != null && (lv.isCarrierPolicyUnknownFor(iccid, key) || (iccid.isEmpty() && ownsSession && lv.carrierPolicyUnknown));
        boolean staleBlocked = readerOwnsSession && lv != null && (lv.staleCardSwapBlocked || (lv.activeCall != null && !ownsSession));
        boolean endingUnknown = readerOwnsSession && lv != null && lv.endingUnknown;
        String callLeaseDetail = readerOwnsSession && lv != null ? trim(lv.failureDetail) : "";
        boolean overridesHealthy = lv == null || lv.overridesHealthy;

        // Step 1: SIM & Unlock
        StepStatus s1Status;
        String s1Caption;
        if (pinRequired) {
            s1Status = StepStatus.ERR;
            s1Caption = zh ? "需要 PIN 解锁" : "PIN required";
        } else if (iccid.isEmpty()) {
            s1Status = StepStatus.ACTIVE;
            s1Caption = zh ? "读取 ICCID 中…" : "Reading ICCID…";
        } else {
            s1Status = StepStatus.DONE;
            s1Caption = UiLabels.middleIccid(iccid);
        }

        // Step 2: Egress & IMEI
        StepStatus s2Status = StepStatus.PENDING;
        String s2Caption = isDirect ? (zh ? "直连" : "Direct") : proxyLabel;
        if (!pinRequired && !iccid.isEmpty()) {
            if (!poolHealthy || "proxy_pool_unreadable".equals(code)) {
                s2Status = StepStatus.ERR;
                s2Caption = zh ? "代理池存储不可读" : "Proxy store unreadable";
            } else if (missingBoundProxy || "proxy_binding_invalid".equals(code) || "proxy".equals(errLayer)) {
                s2Status = StepStatus.ERR;
                s2Caption = zh ? "代理异常" : "Proxy error";
            } else if (imsReady) {
                s2Status = StepStatus.DONE;
                s2Caption = isDirect ? (zh ? "直连 · IMEI 就绪" : "Direct · IMEI OK") : proxyLabel;
            } else if (isDirect && overseas.overseas && regState != LocalVowifiController.RegistrationState.REGISTERING) {
                s2Status = StepStatus.WARN;
                s2Caption = zh ? "直连（建议选代理/VPN）" : "Direct (proxy/VPN advised)";
            } else {
                s2Status = StepStatus.DONE;
                s2Caption = isDirect ? (zh ? "直连 · IMEI 就绪" : "Direct · IMEI OK") : proxyLabel;
            }
        }

        // Step 3: ePDG / SWu Tunnel
        StepStatus s3Status = StepStatus.PENDING;
        String s3Caption = zh ? "待建连" : "Pending";
        if (staleBlocked || endingUnknown) {
            s3Status = StepStatus.ERR;
            s3Caption = zh ? "旧卡/通话锁阻塞" : "Call lease blocked";
        } else if (euiccBarrier) {
            s3Status = StepStatus.WARN;
            s3Caption = zh ? "eSIM 写卡占用中" : "eSIM write active";
        } else if (imsReady || tunnelReady || "tunnel_up".equals(stage) || "ims_registering".equals(stage) || "ready".equals(stage)) {
            s3Status = StepStatus.DONE;
            s3Caption = !localIp.isEmpty() ? localIp : (zh ? "SWu 已建立" : "SWu up");
        } else if (regState == LocalVowifiController.RegistrationState.REGISTERING) {
            if ("aka_auth".equals(stage)) {
                s3Status = StepStatus.ACTIVE;
                s3Caption = zh ? "EAP-AKA 鉴权中…" : "EAP-AKA auth…";
            } else if ("sim_check".equals(stage)) {
                s3Status = StepStatus.PENDING;
                s3Caption = zh ? "校验 SIM 中…" : "Checking SIM…";
            } else {
                s3Status = StepStatus.ACTIVE;
                s3Caption = zh ? "连接 ePDG 中…" : "Connecting ePDG…";
            }
        } else if (regState == LocalVowifiController.RegistrationState.FAILED) {
            if ("ims".equals(errLayer) || "ims_sip".equals(errLayer)) {
                s3Status = StepStatus.DONE;
                s3Caption = !localIp.isEmpty() ? localIp : (zh ? "隧道已通" : "Tunnel up");
            } else {
                s3Status = permanentFailure ? StepStatus.ERR : StepStatus.WARN;
                s3Caption = "eap_aka".equals(errLayer) ? (zh ? "AKA 鉴权受阻" : "AKA blocked")
                    : "proxy".equals(errLayer) ? (zh ? "代理不通" : "Proxy failed")
                    : (zh ? "隧道受阻" : "Tunnel blocked");
            }
        }

        // Step 4: IMS Registration
        StepStatus s4Status = StepStatus.PENDING;
        String s4Caption = zh ? "待注册" : "Pending";
        if (imsReady || "ready".equals(stage)) {
            s4Status = StepStatus.DONE;
            s4Caption = sipCode > 0 ? ("SIP " + sipCode + " OK") : "SIP 200 OK";
        } else if ("ims_registering".equals(stage)) {
            s4Status = StepStatus.ACTIVE;
            s4Caption = zh ? "IMS 注册中…" : "IMS registering…";
        } else if (regState == LocalVowifiController.RegistrationState.FAILED
                && ("ims".equals(errLayer) || "ims_sip".equals(errLayer))) {
            s4Status = permanentFailure ? StepStatus.ERR : StepStatus.WARN;
            s4Caption = sipCode > 0 ? ("SIP " + sipCode) : (zh ? "IMS 失败" : "IMS failed");
        }

        // Step 5: Voice & SMS Ready
        StepStatus s5Status = StepStatus.PENDING;
        String s5Caption = zh ? "等待注册完成" : "Waiting for IMS";
        if (imsReady) {
            if (voiceReady && smsReady) {
                s5Status = StepStatus.DONE;
                s5Caption = zh ? "可拨号 / 收发短信" : "Calls & SMS ready";
            } else if (voiceReady) {
                s5Status = StepStatus.DONE;
                s5Caption = zh ? "语音就绪（短信待确认）" : "Voice ready";
            } else if (smsReady) {
                s5Status = StepStatus.DONE;
                s5Caption = zh ? "短信就绪（语音待确认）" : "SMS ready";
            } else {
                s5Status = StepStatus.ACTIVE;
                s5Caption = zh ? "校验通话/短信能力…" : "Checking capabilities…";
            }
        }

        List<Step> steps = new ArrayList<>(5);
        steps.add(new Step("sim", zh ? "1. 插卡与解锁" : "1. SIM & Unlock", s1Caption, s1Status));
        steps.add(new Step("egress", zh ? "2. 出口与 IMEI" : "2. Egress & IMEI", s2Caption, s2Status));
        steps.add(new Step("tunnel", zh ? "3. ePDG 隧道" : "3. ePDG Tunnel", s3Caption, s3Status));
        steps.add(new Step("ims", zh ? "4. IMS 注册" : "4. IMS Register", s4Caption, s4Status));
        steps.add(new Step("service", zh ? "5. 通话与短信" : "5. Calls & SMS", s5Caption, s5Status));

        // --- Derive top-level summary, diagnosis & CTAs ---
        if (euiccBarrier) {
            return new GuideModel(
                key, "local", Tone.WARN,
                zh ? "eSIM 写卡占用中" : "eSIM Write Active",
                title,
                zh ? "读卡器正被 eSIM 写卡屏障锁定，VoWiFi 启动与重连已自动延后" : "eSIM write barrier active; VoWiFi start/retry is deferred safely",
                zh ? "写卡完成后将自动解除占用，避免 APDU 冲突。" : "VoWiFi will resume once the eUICC write operation completes.",
                steps,
                new Diagnosis(Tone.WARN, zh ? "eSIM 写卡占用" : "eSIM Write Barrier",
                    zh ? "当前存在进行中或排队中的 EUICC_WRITE 屏障。" : "An active or queued EUICC_WRITE barrier holds this reader.",
                    zh ? "请等待 eSIM 下载/启用/删除完成后再操作 VoWiFi。" : "Wait for the eSIM operation to finish before starting VoWiFi."),
                null, null, true
            );
        }

        if (staleBlocked || endingUnknown) {
            return new GuideModel(
                key, "local", Tone.ERR,
                zh ? "通话保护锁阻塞" : "Call Lease Blocked",
                title,
                zh ? "存在进行中或未核销挂断的通话，已暂停切换/重连以防重复计费" : "Active or unconfirmed call termination blocks session switch/restart",
                zh ? "请前往「通话」页挂断或核对通话状态，确认结束后再继续。" : "Open Calls to hang up or confirm call termination before switching.",
                steps,
                new Diagnosis(Tone.ERR, zh ? "通话保护锁" : "Call Lease Guard",
                    callLeaseDetail.isEmpty() ? (zh ? "通话终止状态尚未确认" : "Call termination unconfirmed") : callLeaseDetail,
                    zh ? "前往「通话」页挂断或刷新状态，确认挂断后即可恢复。" : "Go to Calls to end or reconcile the call state."),
                new Action(ActionId.GO_CALLS, zh ? "前往通话页核销/挂断" : "Open Calls to Reconcile", true),
                null, true
            );
        }

        if (pinRequired) {
            return new GuideModel(
                key, "local", Tone.ERR,
                zh ? "SIM PIN 待解锁" : "SIM PIN Locked",
                title,
                zh ? "该 SIM 卡已开启 PIN 保护，请先解锁后再启动 VoWiFi" : "SIM PIN lock is active; unlock before registering VoWiFi",
                zh ? "未解锁 PIN 前系统不会重复尝试注册，避免锁卡。" : "Auto-retry is halted while PIN is locked to protect the SIM.",
                steps,
                new Diagnosis(Tone.ERR, zh ? "SIM 卡 / PIN 层" : "SIM / PIN Layer",
                    detail.isEmpty() ? (zh ? "SIM 卡返回 PIN_REQUIRED" : "SIM reported PIN_REQUIRED") : detail,
                    zh ? "解锁 SIM PIN 后点击「重新读取 SIM 身份」。" : "Unlock the SIM PIN, then tap Read SIM Identity."),
                new Action(ActionId.READ_SIM, zh ? "重新读取 SIM 身份" : "Read SIM Identity", true),
                null, true
            );
        }

        if (!poolHealthy || "proxy_pool_unreadable".equals(code)) {
            return new GuideModel(
                key, "local", Tone.ERR,
                zh ? "代理池存储不可读" : "Proxy Pool Unreadable",
                title,
                zh ? "加密代理池存储损坏或密钥不可用，已阻断直连回退保护出口" : "Encrypted proxy pool is unreadable; Direct fallback is blocked",
                zh ? "请检查本地代理池存储状态，修正后才可启动 VoWiFi。" : "Inspect Local Proxy Pool settings before starting VoWiFi.",
                steps,
                new Diagnosis(Tone.ERR, zh ? "代理出口层" : "Proxy Egress Layer",
                    detail.isEmpty() ? (zh ? "本地代理池加密文件无法解密" : "Failed to decrypt local proxy pool") : detail,
                    zh ? "前往「设置 → 本地代理池」检查错误详情。" : "Open Settings → Local Proxy Pool to inspect the storage error."),
                new Action(ActionId.OPEN_PROXY_POOL, zh ? "查看代理池设置" : "Open Proxy Pool", true),
                null, true
            );
        }

        if (!overridesHealthy || "overrides_unreadable".equals(code)) {
            return new GuideModel(
                key, "local", Tone.ERR,
                zh ? "覆盖配置不可读" : "Overrides Unreadable",
                title,
                zh ? "本地 VoWiFi 运营商覆盖文件损坏，已停止自动启动" : "Local VoWiFi overrides file is unreadable; auto-start blocked",
                zh ? "请前往「设置 → 运营商参数覆盖」重新保存覆盖设置。" : "Re-save Carrier Overrides in Settings to repair the file.",
                steps,
                new Diagnosis(Tone.ERR, zh ? "配置存储层" : "Config Storage Layer",
                    detail.isEmpty() ? (zh ? "无法解析 local-vowifi-overrides-v1.json" : "Unable to parse overrides file") : detail,
                    zh ? "打开「设置 → 运营商参数覆盖」核对并重新保存。" : "Open Settings → Carrier Overrides and save again."),
                new Action(ActionId.OPEN_OVERRIDES, zh ? "前往运营商覆盖" : "Open Carrier Overrides", true),
                null, true
            );
        }

        if (policyStorageUnrecoverable) {
            return new GuideModel(
                key, "local", Tone.ERR,
                zh ? "策略日志损坏（已锁定）" : "Policy Journal Corrupt",
                title,
                zh ? "运营商策略日志或脏标记损坏/不可读，已锁定注册与确认覆盖以防绕过运营商退避" : "Carrier policy journal or dirty marker is corrupt/unreadable; registration and reconciliation locked",
                zh ? "必须先恢复完整的策略日志记录后才可继续注册。" : "Restore an intact carrier policy record before registering; reconciliation cannot overwrite unreadable policy.",
                steps,
                new Diagnosis(Tone.ERR, zh ? "策略日志损坏保护" : "Corrupt Policy Journal Guard",
                    detail.isEmpty() ? (zh ? "无法恢复完整的运营商退避/拒绝记录" : "Unable to recover intact carrier holdoff/rejection record") : detail,
                    zh ? "请先恢复完整的本地策略日志记录，确认未丢失运营商退避期限后再重试。" : "Restore an intact policy record on storage before attempting VoWiFi registration."),
                null, null, true
            );
        }

        if (carrierPolicyUnknown) {
            return new GuideModel(
                key, "local", Tone.ERR,
                zh ? "运营商策略待核对" : "Carrier Policy Unverified",
                title,
                zh ? "上次运营商策略或注册回执未落盘，已暂停自动启动以防绕过退避/永久拒绝" : "Prior carrier policy write did not finalize; auto-start paused until reconciled",
                zh ? "请核对 SIM / 代理配置并点击下方按钮进行单卡确认恢复。" : "Inspect SIM/proxy settings and tap Reconcile below with the verified SIM ICCID.",
                steps,
                new Diagnosis(Tone.ERR, zh ? "策略存储保护" : "Carrier Policy Guard",
                    detail.isEmpty() ? (zh ? "需要单卡确认以恢复策略状态" : "Explicit card-verified reconciliation required") : detail,
                    zh ? "确认存储正常并核对配置后，点击「核对并恢复注册」。" : "Confirm storage is healthy and tap Reconcile Carrier Policy."),
                new Action(ActionId.RECOVER_PERMANENT, zh ? "核对并恢复注册" : "Reconcile Carrier Policy", true),
                new Action(ActionId.OPEN_OVERRIDES, zh ? "检查运营商覆盖" : "Carrier Overrides", false),
                true
            );
        }

        if (iccid.isEmpty()) {
            return new GuideModel(
                key, "local", Tone.BUSY,
                zh ? "读取 SIM 身份中" : "Reading SIM",
                title,
                zh ? "已接管读卡器，点击或等待读取 SIM 卡 ICCID 与运营商信息" : "Reader connected; reading SIM ICCID and carrier identity",
                zh ? "读取完成后将自动匹配您保存的 ICCID 代理出口与 15 位注册 IMEI。" : "Once read, saved ICCID proxy and 15-digit IMEI bindings apply automatically.",
                steps, null,
                new Action(ActionId.READ_SIM, zh ? "立即读取 SIM 身份" : "Read SIM Identity", true),
                null, true
            );
        }

        if (permanentFailure && regState != LocalVowifiController.RegistrationState.FAILED) {
            Diagnosis diag = buildFailureDiagnosis(errLayer.isEmpty() ? "ims_sip" : errLayer,
                code.isEmpty() || "stopped".equals(code) ? "permanent_rejection" : code, detail, true, zh);
            return new GuideModel(
                key, "local", Tone.ERR,
                zh ? "注册受阻（已停机保护）" : "Permanently Blocked",
                title,
                zh ? ("VoWiFi 注册受阻（" + diag.layerLabel + "），修正配置后可手动恢复")
                    : ("VoWiFi blocked (" + diag.layerLabel + "); fix configuration then recover"),
                (zh ? "当前出口：" : "Egress: ") + proxyLabel + (sipCode > 0 ? (" · SIP " + sipCode) : ""),
                steps, diag,
                new Action(ActionId.RECOVER_PERMANENT,
                    zh ? "确认已修复并恢复注册" : "Acknowledge & Recover", true),
                new Action(ActionId.OPEN_OVERRIDES, zh ? "检查运营商覆盖" : "Carrier Overrides", false),
                true
            );
        }

        if (imsReady) {
            StringBuilder meta = new StringBuilder();
            meta.append(zh ? "出口：" : "Egress: ").append(proxyLabel);
            if (!localIp.isEmpty()) meta.append(" · IP ").append(localIp);
            if (!pdnFamily.isEmpty()) meta.append(" · ").append(pdnFamily.toUpperCase(Locale.ROOT));
            if (!msisdn.isEmpty()) meta.append(" · ").append(msisdn);
            return new GuideModel(
                key, "local", Tone.OK,
                zh ? "VoWiFi 已就绪" : "VoWiFi Ready",
                title,
                zh ? "本机 VoWiFi 注册完成，可正常拨打接听电话与收发短信" : "Local VoWiFi registered; ready for calls and SMS",
                meta.toString(),
                steps, null,
                new Action(ActionId.GO_CALLS, zh ? "去拨号" : "Open Calls", true),
                new Action(ActionId.STOP_VOWIFI, zh ? "停止 VoWiFi" : "Stop VoWiFi", false),
                false
            );
        }

        if (regState == LocalVowifiController.RegistrationState.REGISTERING) {
            String stagePill;
            if ("sim_check".equals(stage)) stagePill = zh ? "1/5 校验 SIM…" : "1/5 Checking SIM…";
            else if ("aka_auth".equals(stage)) stagePill = zh ? "3/5 EAP-AKA 鉴权…" : "3/5 EAP-AKA…";
            else if ("tunnel_up".equals(stage)) stagePill = zh ? "3/5 隧道已建立…" : "3/5 Tunnel up…";
            else if ("ims_registering".equals(stage)) stagePill = zh ? "4/5 IMS 注册中…" : "4/5 IMS registering…";
            else stagePill = zh ? "3/5 连接 ePDG…" : "3/5 Connecting ePDG…";
            String stageHeadline = (ownsSession && lv != null && !trim(lv.stageDetail).isEmpty())
                ? trim(lv.stageDetail)
                : (zh ? "正在通过所选出口建立 ePDG 隧道并注册 IMS…" : "Establishing ePDG tunnel and IMS registration…");
            return new GuideModel(
                key, "local", Tone.BUSY,
                stagePill,
                title,
                stageHeadline,
                (zh ? "当前出口：" : "Egress: ") + proxyLabel + " · IMEI " + effectiveImei,
                steps, null,
                new Action(ActionId.STOP_VOWIFI, zh ? "停止注册" : "Stop", false),
                null, true
            );
        }

        if (regState == LocalVowifiController.RegistrationState.FAILED) {
            Diagnosis diag = buildFailureDiagnosis(errLayer, code, detail, permanentFailure, zh);
            if (permanentFailure || !reconnecting) {
                return new GuideModel(
                    key, "local", Tone.ERR,
                    permanentFailure ? (zh ? "注册受阻（已停机保护）" : "Permanently Blocked")
                        : (zh ? "注册受阻" : "Registration Failed"),
                    title,
                    zh ? ("VoWiFi 注册受阻（" + diag.layerLabel + "），修正配置后可手动重启")
                        : ("VoWiFi blocked (" + diag.layerLabel + "); fix configuration then retry"),
                    (zh ? "当前出口：" : "Egress: ") + proxyLabel + (sipCode > 0 ? (" · SIP " + sipCode) : ""),
                    steps, diag,
                    new Action(permanentFailure ? ActionId.RECOVER_PERMANENT : ActionId.RECONNECT_VOWIFI,
                        permanentFailure
                            ? (zh ? "确认已修复并恢复注册" : "Acknowledge & Recover")
                            : (zh ? "修正后重新启动" : "Retry Registration"),
                        true),
                    ("proxy".equals(errLayer) || "epdg_ike".equals(errLayer) || "tunnel".equals(errLayer))
                        ? new Action(ActionId.OPEN_PROXY_POOL, zh ? "管理代理池" : "Open Proxy Pool", false)
                        : new Action(ActionId.OPEN_OVERRIDES, zh ? "检查运营商覆盖" : "Carrier Overrides", false),
                    true
                );
            }
            long remSec = nextRetryAt > in.nowMs ? Math.max(1L, (nextRetryAt - in.nowMs + 999L) / 1000L) : 0L;
            String retryPill = remSec > 0
                ? (zh ? ("退避重试中 (#" + Math.max(1, attempt) + " · " + remSec + "s)") : ("Retrying (#" + Math.max(1, attempt) + " · " + remSec + "s)"))
                : (zh ? ("退避重试中 (#" + Math.max(1, attempt) + ")") : ("Retrying (#" + Math.max(1, attempt) + ")"));
            return new GuideModel(
                key, "local", Tone.WARN,
                retryPill,
                title,
                zh ? ("VoWiFi 注册受阻（" + diag.layerLabel + "），正按指数退避自动重连")
                    : ("VoWiFi blocked (" + diag.layerLabel + "); auto-retrying with backoff"),
                (zh ? "当前出口：" : "Egress: ") + proxyLabel + (sipCode > 0 ? (" · SIP " + sipCode) : ""),
                steps, diag,
                new Action(ActionId.RECONNECT_VOWIFI, zh ? "立即重试连接" : "Retry Now", true),
                new Action(ActionId.STOP_VOWIFI, zh ? "停止重试" : "Stop", false),
                true
            );
        }

        if (otherReaderBusy) {
            return new GuideModel(
                key, "local", Tone.INFO,
                zh ? "待机（另一读卡器运行中）" : "Standby (Other Reader Active)",
                title,
                zh ? "本机单路 VoWiFi 正运行在另一读卡器上；可独立配置此卡出口与 IMEI" : "Another reader holds the active local VoWiFi session; you can still configure this card",
                (zh ? "出口：" : "Egress: ") + proxyLabel + " · IMEI " + effectiveImei,
                steps, null,
                new Action(ActionId.START_VOWIFI, zh ? "切换到此卡启动 VoWiFi" : "Start VoWiFi on This Card", true),
                null, false
            );
        }

        // Default STOPPED / idle with card present & unlocked
        String headline;
        Diagnosis diag = null;
        Action secondary = null;
        if (missingBoundProxy) {
            headline = zh ? "该卡绑定的代理节点已不存在，请重新选择代理或切回直连"
                : "Bound proxy node is missing; select another proxy or switch to Direct";
            diag = new Diagnosis(Tone.ERR, zh ? "代理出口层" : "Proxy Egress Layer",
                proxyLabel, zh ? "在下方代理下拉框选择有效节点后点「保存并启动 VoWiFi」。" : "Pick a valid proxy below and tap Save & Start VoWiFi.");
            secondary = new Action(ActionId.OPEN_PROXY_POOL, zh ? "去配置代理池" : "Open Proxy Pool", false);
        } else if (!isDirect) {
            headline = zh ? ("已绑定代理出口「" + proxyLabel + "」与 15 位 IMEI，点击启动即可注册 VoWiFi")
                : ("Bound to proxy '" + proxyLabel + "' with 15-digit IMEI; tap Start to register VoWiFi");
        } else if (overseas.overseas) {
            headline = hasPoolNodes
                ? (zh ? ("检测到 " + overseas.regionHint + " SIM 卡（当前直连），可先选代理节点或直接启动")
                    : ("Detected " + overseas.regionHint + " SIM on Direct; pick a proxy below or start via VPN"))
                : (zh ? ("检测到 " + overseas.regionHint + " SIM 卡（当前直连），未开本机 VPN 时建议先配代理")
                    : ("Detected " + overseas.regionHint + " SIM on Direct; add a UDP proxy if not using phone VPN"));
            diag = new Diagnosis(
                Tone.WARN,
                zh ? "海外卡直连提示" : "Overseas SIM Direct Hint",
                zh ? ("该卡归属 " + overseas.regionHint + "，目前出口为「直连（手机网络 / 本机 VPN）」。")
                    : ("SIM region: " + overseas.regionHint + "; current egress is Direct (Phone / VPN)."),
                hasPoolNodes
                    ? (zh ? "若手机未开对应地区系统 VPN，请先在下方选择代理节点后点「保存并启动 VoWiFi」；若已开系统 VPN 可直接启动。"
                        : "Select a saved UDP proxy below and tap Save & Start, or start directly if a matching phone VPN is active.")
                    : (zh ? "若手机未开对应地区系统 VPN，建议先前往「设置 → 本地代理池」添加支持 UDP 的节点；若已开系统 VPN 可直接启动。"
                        : "Add a UDP-capable proxy in Settings → Local Proxy Pool unless a matching phone VPN is active.")
            );
            secondary = new Action(ActionId.OPEN_PROXY_POOL, zh ? "去配置代理池" : "Open Proxy Pool", false);
        } else {
            headline = zh ? "SIM 卡已就绪，点击下方按钮启动本机 VoWiFi 注册"
                : "SIM is ready; tap below to start local VoWiFi registration";
        }

        String subline = (zh ? "出口：" : "Egress: ") + proxyLabel + " · IMEI " + effectiveImei
            + (in.autoRegisterOnLocal ? "" : (zh ? "（可在下方开启“独占模式自动启动 VoWiFi”）" : " (or enable Auto-start below)"));
        return new GuideModel(
            key, "local", missingBoundProxy ? Tone.ERR : Tone.WARN,
            zh ? "待启动 VoWiFi" : "Ready to Start",
            title, headline, subline,
            steps, diag,
            new Action(ActionId.START_VOWIFI, zh ? "启动本机 VoWiFi" : "Start Local VoWiFi", true),
            secondary, true
        );
    }

    private static Diagnosis buildFailureDiagnosis(String layer, String code, String detail, boolean permanent, boolean zh) {
        String normLayer = trim(layer).toLowerCase(Locale.ROOT);
        String msg = !trim(detail).isEmpty() ? trim(detail) : (!trim(code).isEmpty() ? trim(code) : (zh ? "注册尝试失败" : "Registration failed"));
        Tone t = permanent ? Tone.ERR : Tone.WARN;
        switch (normLayer) {
            case "sim":
                return new Diagnosis(t, zh ? "SIM 卡 / PIN 层" : "SIM / PIN Layer", msg,
                    zh ? "请确认 SIM 卡接触良好、未开启 PIN 锁且未被其他应用占用。" : "Verify SIM seating, PIN unlock state, and exclusive reader access.");
            case "proxy":
                return new Diagnosis(t, zh ? "代理出口层" : "Proxy Egress Layer", msg,
                    zh ? "请前往「设置 → 本地代理池」测试所绑节点的 UDP 连通性，或切换至支持 UDP 转发的地区节点。"
                        : "Test UDP reachability in Settings → Local Proxy Pool or pick a UDP-capable exit node.");
            case "eap_aka":
                return new Diagnosis(t, zh ? "SIM EAP-AKA 鉴权层" : "SIM EAP-AKA Auth Layer", msg,
                    zh ? "请确认 SIM 卡未停机、读卡器稳定且 IMEI 为合法 15 位号码；若持续被拒请勿高频重试。"
                        : "Verify SIM status, reader stability, and valid 15-digit IMEI; avoid rapid retries.");
            case "ims":
            case "ims_sip":
                return new Diagnosis(t, zh ? "IMS / SIP 注册层" : "IMS / SIP Layer", msg,
                    zh ? "隧道已通但 IMS 拒绝或超时，请核实运营商已开通 Wi-Fi Calling，或尝试更换出口节点 / PDN 地址族。"
                        : "Tunnel succeeded but IMS failed; confirm Wi-Fi Calling provisioning or try another exit/PDN family.");
            case "call_lease":
                return new Diagnosis(Tone.ERR, zh ? "通话保护锁" : "Call Lease Guard", msg,
                    zh ? "检测到未核销的通话状态，系统已暂停重连以防止重复计费；请先在通话页核销。"
                        : "Reconcile or end the active/unconfirmed call on the Calls tab first.");
            case "epdg_ike":
            case "tunnel":
            default:
                return new Diagnosis(t, zh ? "ePDG / IKEv2 隧道层" : "ePDG / IKEv2 Tunnel Layer", msg,
                    zh ? "请检查出口代理是否支持 UDP 500/4500 且地区符合运营商要求，或检查运营商覆盖中的 ePDG 地址。"
                        : "Verify UDP 500/4500 support and target region on your proxy, or inspect ePDG overrides.");
        }
    }

    private static String digitsOnly(String raw) {
        if (raw == null || raw.isEmpty()) return "";
        StringBuilder sb = new StringBuilder(raw.length());
        for (int i = 0; i < raw.length(); i++) {
            char ch = raw.charAt(i);
            if (ch >= '0' && ch <= '9') sb.append(ch);
        }
        return sb.toString();
    }

    private static String trim(String s) {
        return s == null ? "" : s.trim();
    }
}
