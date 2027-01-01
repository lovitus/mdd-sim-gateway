/*
 * Adapted from shellus/phonelink (commit 985c20a9, bridge/telephony/AudioPolicyRoute.java)
 * Copyright (c) 2026 shellus — Licensed under the MIT License (retained in THIRD_PARTY_LICENSES.md).
 */
package com.lovitus.mddagent.phonelink;

import java.util.regex.Matcher;
import java.util.regex.Pattern;

/**
 * Matches our exact {@code AudioTrack} session ID inside {@code dumpsys media.audio_policy}
 * (supporting both Android 12 {@code - Output N dump:} and Android 13+ {@code Port ID: ...;
 * I/O handle: N;} formats) to verify genuine {@code AUDIO_DEVICE_OUT_TELEPHONY_TX} +
 * {@code AUDIO_OUTPUT_FLAG_INCALL_MUSIC} routing before reporting {@code uplink_ready=true}.
 */
public final class AudioPolicyRoute {
    public static final int OUTPUT_FLAG_DIRECT = 0x1;
    public static final int INCALL_MUSIC_V12 = 0x10000;
    public static final int INCALL_MUSIC_V13 = 0x80000000;
    private static final Pattern TELEPHONY_TX_PATTERN =
        Pattern.compile("AUDIO_DEVICE_OUT_TELEPHONY_TX\\b|type:0x10000\\b");
    private static final Pattern DEVICE_LINE_PATTERN =
        Pattern.compile("(?mi)^\\s*(?:Devices|Device|Selected\\s+Device(?:s)?)\\s*:(.*)$");
    private static final Pattern NON_TELEPHONY_OUTPUT_PATTERN = Pattern.compile(
        "(?i)AUDIO_DEVICE_OUT_(?:SPEAKER|EARPIECE|WIRED_HEADSET|WIRED_HEADPHONE|BLUETOOTH_|USB_|HDMI|LINE|AUX)|\\btype:0x(?:1|2|4|8|10|20|40|80|40000)\\b");

    public final int output;
    public final int flags;
    public final boolean active;
    public final boolean telephony;
    public final boolean incallMusic;
    public final boolean direct;

    public AudioPolicyRoute(int output, int flags, boolean active, boolean telephony, boolean incallMusic) {
        this(output, flags, active, telephony, incallMusic, (flags & OUTPUT_FLAG_DIRECT) != 0);
    }

    public AudioPolicyRoute(int output, int flags, boolean active, boolean telephony,
                            boolean incallMusic, boolean direct) {
        this.output = output;
        this.flags = flags;
        this.active = active;
        this.telephony = telephony;
        this.incallMusic = incallMusic;
        this.direct = direct;
    }

    public boolean injectable() {
        return active && telephony && incallMusic;
    }

    public boolean supportsStrategy(String strategy) {
        if (UplinkAudioStrategy.STRATEGY_INCALL_MUSIC_MONO_DIRECT.equals(strategy)) {
            return active && telephony && (incallMusic || direct);
        }
        if (UplinkAudioStrategy.STRATEGY_VOICE_TX_COMMUNICATION.equals(strategy)) {
            return active && telephony;
        }
        return injectable();
    }

    public static AudioPolicyRoute find(String dump, int session) {
        if (dump == null || dump.isEmpty() || session < 0) {
            return new AudioPolicyRoute(-1, 0, false, false, false);
        }
        AudioPolicyRoute v12 = findLegacy(dump, session);
        if (v12.output >= 0) return v12;
        return findModern(dump, session);
    }

    private static AudioPolicyRoute findLegacy(String dump, int session) {
        Matcher outputs = Pattern.compile("(?m)^- Output (\\d+) dump:").matcher(dump);
        while (outputs.find()) {
            int output = Integer.parseInt(outputs.group(1));
            int start = outputs.end();
            Matcher boundary = Pattern.compile("(?m)^- Output \\d+ dump:|^Inputs dump:").matcher(dump);
            boundary.region(start, dump.length());
            String block = dump.substring(start, boundary.find() ? boundary.start() : dump.length());
            Matcher flags = Pattern.compile("(?m)^ Flags (?:0x)?([0-9a-fA-F]{1,16})\\b").matcher(block);
            if (!flags.find()) continue;
            int bits = parseHexIntSafe(flags.group(1));
            int clients = block.indexOf(" AudioTrack Clients:");
            if (clients < 0) continue;
            String headerBlock = block.substring(0, clients);
            String table = block.substring(clients);
            int end = table.indexOf(" AudioTrack active");
            if (end >= 0) table = table.substring(0, end);
            for (String client : table.split("(?m)^  Client \\d+:")) {
                if (!Pattern.compile("Session Id: " + session + "\\b").matcher(client).find()) continue;
                boolean tel = hasExclusiveTelephonyDevice(headerBlock);
                boolean incall = (bits & (INCALL_MUSIC_V12 | INCALL_MUSIC_V13)) != 0;
                boolean isDirect = (bits & OUTPUT_FLAG_DIRECT) != 0;
                return new AudioPolicyRoute(output, bits, client.contains("- State: Active"), tel, incall, isDirect);
            }
        }
        return new AudioPolicyRoute(-1, 0, false, false, false, false);
    }

    private static AudioPolicyRoute findModern(String dump, int session) {
        Matcher outputs = Pattern.compile(
            "(?m)^\\s*\\d+\\. Port ID: \\d+; I/O handle: (\\d+);(?:\\s*[^;\\s\\n][^;\\n]*;)*\\s*Latency:\\s*-?\\d+; 0x([0-9a-fA-F]+) \\(([^)]*)\\)"
        ).matcher(dump);
        while (outputs.find()) {
            int output = Integer.parseInt(outputs.group(1));
            int bits = parseHexIntSafe(outputs.group(2));
            String flagNames = outputs.group(3);
            int start = outputs.end();
            Matcher boundary = Pattern.compile(
                "(?m)^\\s*\\d+\\. Port ID: \\d+; I/O handle: \\d+;|^\\s*Inputs \\(\\d+\\):|^\\s*Audio Patches"
            ).matcher(dump);
            boundary.region(start, dump.length());
            String block = dump.substring(start, boundary.find() ? boundary.start() : dump.length());
            int clients = block.indexOf("AudioTrack clients");
            if (clients < 0) continue;
            String headerBlock = block.substring(0, clients);
            String table = block.substring(clients);
            Matcher clientMatcher = Pattern.compile(
                "(?m)^\\s*\\d+\\. Port ID: \\d+; Session ID: " + session + "\\b[^\\n]*"
            ).matcher(table);
            if (!clientMatcher.find()) continue;
            String clientLine = clientMatcher.group(0);
            boolean active = clientLine.contains("State: Active");
            boolean tel = hasExclusiveTelephonyDevice(headerBlock);
            boolean incall = flagNames.contains("AUDIO_OUTPUT_FLAG_INCALL_MUSIC")
                || (bits & (INCALL_MUSIC_V12 | INCALL_MUSIC_V13)) != 0;
            boolean isDirect = flagNames.contains("AUDIO_OUTPUT_FLAG_DIRECT")
                || (bits & OUTPUT_FLAG_DIRECT) != 0;
            return new AudioPolicyRoute(output, bits, active, tel, incall, isDirect);
        }
        return new AudioPolicyRoute(-1, 0, false, false, false, false);
    }

    private static boolean hasExclusiveTelephonyDevice(String headerBlock) {
        if (headerBlock == null || headerBlock.isEmpty()) return false;
        Matcher m = DEVICE_LINE_PATTERN.matcher(headerBlock);
        StringBuilder devices = new StringBuilder();
        while (m.find()) {
            devices.append(m.group(1)).append('\n');
        }
        if (devices.length() == 0) return false;
        String devText = devices.toString();
        if (NON_TELEPHONY_OUTPUT_PATTERN.matcher(devText).find()) {
            return false;
        }
        return TELEPHONY_TX_PATTERN.matcher(devText).find();
    }

    private static int parseHexIntSafe(String hex) {
        if (hex == null || hex.isEmpty() || hex.length() > 16) return 0;
        try {
            return (int) Long.parseLong(hex, 16);
        } catch (NumberFormatException ignored) {
            return 0;
        }
    }
}
