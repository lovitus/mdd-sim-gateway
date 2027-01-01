# Preserve line numbers and generic metadata for diagnostics
-keepattributes SourceFile,LineNumberTable
-keepattributes Signature,InnerClasses,EnclosingMethod

# JNI native entrypoints
-keepclasseswithmembernames,includedescriptorclasses class * {
    native <methods>;
}

# MddCoreBridge and all JNI callback interfaces/implementations referenced via GetObjectClass + GetMethodID in mdd_bridge_jni.c
-keep class com.lovitus.mddagent.nativebridge.MddCoreBridge { *; }
-keep interface com.lovitus.mddagent.nativebridge.MddCoreBridge$* { *; }
-keep class * implements com.lovitus.mddagent.nativebridge.MddCoreBridge$ApduCallbacks { <methods>; }
-keep class * implements com.lovitus.mddagent.nativebridge.MddCoreBridge$AudioCallbacks { <methods>; }
-keep class * implements com.lovitus.mddagent.nativebridge.MddCoreBridge$EventCallbacks { <methods>; }
-keep class * implements com.lovitus.mddagent.nativebridge.MddCoreBridge$DnsCallbacks { <methods>; }

# USB native reset / bulk transfer JNI bridge (usb_reset.c)
-keep class com.lovitus.mddagent.UsbPortReset { *; }

# Audio and SIM/USB/OMAPI runtime components
-keep class com.lovitus.mddagent.audio.VoiceAudioEngine { *; }
-keep class com.lovitus.mddagent.audio.VoiceAudioEngine$* { *; }
-keep class com.lovitus.mddagent.local.LocalAudioBridge { *; }
-keep class com.lovitus.mddagent.local.LocalAudioBridge$* { *; }
-keep class com.lovitus.mddagent.NativeAudio { *; }
-keep class com.lovitus.mddagent.OmapiCard { *; }
-keep class com.lovitus.mddagent.UsbCard { *; }
-keep class com.lovitus.mddagent.SimProtocol { *; }
-keep interface com.lovitus.mddagent.SimProtocol$* { *; }

# Manifest components, Fragments, and ViewBinding
-keep public class com.lovitus.mddagent.MainActivity
-keep public class com.lovitus.mddagent.AgentService
-keep public class com.lovitus.mddagent.AgentTileService
-keep public class com.lovitus.mddagent.NotificationActionReceiver
-keep class com.lovitus.mddagent.ui.** { *; }
-keepclassmembers class * implements androidx.viewbinding.ViewBinding {
    public static ** bind(android.view.View);
    public static ** inflate(android.view.LayoutInflater);
    public static ** inflate(android.view.LayoutInflater, android.view.ViewGroup, boolean);
}

# BuildConfig & AndroidX @Keep annotations
-keep class com.lovitus.mddagent.BuildConfig { *; }
-keep @androidx.annotation.Keep class * { *; }
-keepclassmembers class * {
    @androidx.annotation.Keep <methods>;
    @androidx.annotation.Keep <fields>;
}

# OMAPI (framework Android 9+)
-dontwarn android.se.omapi.**

# OkHttp / Okio optional runtime platform dependencies
-dontwarn org.conscrypt.**
-dontwarn org.bouncycastle.**
-dontwarn org.openjsse.**
-dontwarn org.codehaus.mojo.animal_sniffer.IgnoreJRERequirement
-dontwarn javax.annotation.**

# PhoneLink Companion shared AIDL client interfaces
-keep class com.lovitus.mddagent.phonelink.IMddPhoneLinkCompanion** { *; }
-keep class com.lovitus.mddagent.phonelink.IMddPhoneLinkCallback** { *; }

# Opt-in Tier-3 root app_process eSIM & SMS helper CLI entrypoints
-keep class com.lovitus.mddagent.local.RootEsimHelper { *; }
-keep class com.lovitus.mddagent.local.RootEsimHelper$* { *; }
-keep class com.lovitus.mddagent.local.RootSmsHelper { *; }
-keep class com.lovitus.mddagent.local.RootSmsHelper$* { *; }

# ZXing QR scanner
-keep class com.journeyapps.barcodescanner.** { *; }
-keep class com.google.zxing.** { *; }
-dontwarn com.google.zxing.**
