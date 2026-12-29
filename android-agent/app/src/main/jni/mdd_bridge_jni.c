#include <jni.h>
#include <limits.h>
#include <pthread.h>
#include <stdint.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#if defined(__ANDROID__)
#include <android/multinetwork.h>
#endif

#include "libmddmobile.h"

static JavaVM *g_jvm = NULL;
static pthread_key_t g_jni_key;
static pthread_once_t g_jni_key_once = PTHREAD_ONCE_INIT;
static jclass g_string_cls = NULL;
static jmethodID g_string_ctor = NULL;
static jstring g_utf8_charset = NULL;

static void detach_current_thread(void *arg) {
    (void)arg;
    if (g_jvm != NULL) {
        (*g_jvm)->DetachCurrentThread(g_jvm);
    }
}

static void init_jni_key(void) {
    pthread_key_create(&g_jni_key, detach_current_thread);
}

JNIEXPORT jint JNICALL JNI_OnLoad(JavaVM *vm, void *reserved) {
    (void)reserved;
    g_jvm = vm;
    pthread_once(&g_jni_key_once, init_jni_key);
    JNIEnv *env = NULL;
    if ((*vm)->GetEnv(vm, (void **)&env, JNI_VERSION_1_6) == JNI_OK && env != NULL) {
        jclass str_cls = (*env)->FindClass(env, "java/lang/String");
        if (str_cls != NULL) {
            g_string_cls = (jclass)(*env)->NewGlobalRef(env, str_cls);
            g_string_ctor = (*env)->GetMethodID(env, str_cls, "<init>", "([BLjava/lang/String;)V");
            (*env)->DeleteLocalRef(env, str_cls);
        }
        jstring utf8 = (*env)->NewStringUTF(env, "UTF-8");
        if (utf8 != NULL) {
            g_utf8_charset = (jstring)(*env)->NewGlobalRef(env, utf8);
            (*env)->DeleteLocalRef(env, utf8);
        }
    }
    return JNI_VERSION_1_6;
}

/* Standard UTF-8 (including 4-byte supplementary emojis) -> jstring without NewStringUTF Modified UTF-8 aborts. */
static jstring utf8_to_jstring(JNIEnv *env, const char *utf8) {
    if (env == NULL || utf8 == NULL || g_string_cls == NULL || g_string_ctor == NULL || g_utf8_charset == NULL) {
        return NULL;
    }
    size_t len = strlen(utf8);
    if (len > (size_t)INT32_MAX) {
        return NULL;
    }
    jbyteArray bytes = (*env)->NewByteArray(env, (jsize)len);
    if (bytes == NULL) {
        if ((*env)->ExceptionCheck(env)) (*env)->ExceptionClear(env);
        return NULL;
    }
    if (len > 0) {
        (*env)->SetByteArrayRegion(env, bytes, 0, (jsize)len, (const jbyte *)utf8);
    }
    jstring out = (jstring)(*env)->NewObject(env, g_string_cls, g_string_ctor, bytes, g_utf8_charset);
    if ((*env)->ExceptionCheck(env)) {
        (*env)->ExceptionClear(env);
        out = NULL;
    }
    (*env)->DeleteLocalRef(env, bytes);
    return out;
}

static JNIEnv *acquire_jni_env(void) {
    if (g_jvm == NULL) {
        return NULL;
    }
    JNIEnv *env = NULL;
    jint status = (*g_jvm)->GetEnv(g_jvm, (void **)&env, JNI_VERSION_1_6);
    if (status == JNI_OK) {
        return env;
    }
    if (status == JNI_EDETACHED) {
        if ((*g_jvm)->AttachCurrentThread(g_jvm, &env, NULL) == JNI_OK) {
            pthread_once(&g_jni_key_once, init_jni_key);
            pthread_setspecific(g_jni_key, (void *)1);
            return env;
        }
    }
    return NULL;
}

typedef struct {
    jobject apdu;
    jobject audio;
    jobject events;
    jobject dns;
    jmethodID mid_apdu_transmit;
    jmethodID mid_audio_format;
    jmethodID mid_audio_pcm;
    jmethodID mid_on_event;
    jmethodID mid_dns_resolve;
    pthread_mutex_t audio_buf_mu;
    jbyteArray downlink_buf;
    jsize downlink_buf_len;
} mdd_jni_ctx_t;

static char *extract_java_exception(JNIEnv *env) {
    if (!(*env)->ExceptionCheck(env)) {
        return NULL;
    }
    jthrowable exc = (*env)->ExceptionOccurred(env);
    (*env)->ExceptionClear(env);
    if (exc == NULL) {
        return strdup("java exception");
    }
    jclass cls = (*env)->GetObjectClass(env, exc);
    jmethodID mid = cls ? (*env)->GetMethodID(env, cls, "toString", "()Ljava/lang/String;") : NULL;
    char *msg = NULL;
    if (mid != NULL) {
        jstring jstr = (jstring)(*env)->CallObjectMethod(env, exc, mid);
        if ((*env)->ExceptionCheck(env)) {
            (*env)->ExceptionClear(env);
        } else if (jstr != NULL) {
            const char *utf = (*env)->GetStringUTFChars(env, jstr, NULL);
            if (utf != NULL) {
                msg = strdup(utf);
                (*env)->ReleaseStringUTFChars(env, jstr, utf);
            }
            (*env)->DeleteLocalRef(env, jstr);
        }
    }
    if (cls != NULL) {
        (*env)->DeleteLocalRef(env, cls);
    }
    (*env)->DeleteLocalRef(env, exc);
    return msg != NULL ? msg : strdup("java exception");
}

static int jni_apdu_transmit(void *ctx_ptr, const uint8_t *cmd, int cmd_len, uint8_t **out_buf, int *out_len, char **err_out) {
    mdd_jni_ctx_t *ctx = (mdd_jni_ctx_t *)ctx_ptr;
    if (ctx == NULL || ctx->apdu == NULL || ctx->mid_apdu_transmit == NULL || cmd == NULL || cmd_len <= 0) {
        if (err_out) *err_out = strdup("APDU callback unavailable");
        return -1;
    }
    JNIEnv *env = acquire_jni_env();
    if (env == NULL) {
        if (err_out) *err_out = strdup("failed to acquire JNIEnv");
        return -1;
    }
    if ((*env)->PushLocalFrame(env, 16) < 0) {
        if (err_out) *err_out = strdup("JNI local frame exhausted");
        return -1;
    }
    jbyteArray jcmd = (*env)->NewByteArray(env, cmd_len);
    if (jcmd == NULL) {
        (*env)->PopLocalFrame(env, NULL);
        if (err_out) *err_out = strdup("failed to allocate APDU byte array");
        return -1;
    }
    (*env)->SetByteArrayRegion(env, jcmd, 0, cmd_len, (const jbyte *)cmd);
    jbyteArray jresp = (jbyteArray)(*env)->CallObjectMethod(env, ctx->apdu, ctx->mid_apdu_transmit, jcmd);
    if ((*env)->ExceptionCheck(env)) {
        if (err_out) *err_out = extract_java_exception(env);
        (*env)->PopLocalFrame(env, NULL);
        return -1;
    }
    if (jresp == NULL) {
        (*env)->PopLocalFrame(env, NULL);
        if (err_out) *err_out = strdup("APDU transmit returned null");
        return -1;
    }
    jsize resp_len = (*env)->GetArrayLength(env, jresp);
    if (resp_len <= 0) {
        (*env)->PopLocalFrame(env, NULL);
        if (err_out) *err_out = strdup("APDU transmit returned empty response");
        return -1;
    }
    uint8_t *buf = (uint8_t *)malloc((size_t)resp_len);
    if (buf == NULL) {
        (*env)->PopLocalFrame(env, NULL);
        if (err_out) *err_out = strdup("out of memory");
        return -1;
    }
    (*env)->GetByteArrayRegion(env, jresp, 0, resp_len, (jbyte *)buf);
    (*env)->PopLocalFrame(env, NULL);
    *out_buf = buf;
    *out_len = (int)resp_len;
    return 0;
}

static void jni_audio_format(void *ctx_ptr, int sample_rate, int channels) {
    mdd_jni_ctx_t *ctx = (mdd_jni_ctx_t *)ctx_ptr;
    if (ctx == NULL || ctx->audio == NULL || ctx->mid_audio_format == NULL) {
        return;
    }
    JNIEnv *env = acquire_jni_env();
    if (env == NULL) {
        return;
    }
    (*env)->CallVoidMethod(env, ctx->audio, ctx->mid_audio_format, (jint)sample_rate, (jint)channels);
    if ((*env)->ExceptionCheck(env)) {
        (*env)->ExceptionClear(env);
    }
}

static void jni_audio_pcm(void *ctx_ptr, const uint8_t *pcm, int pcm_len) {
    mdd_jni_ctx_t *ctx = (mdd_jni_ctx_t *)ctx_ptr;
    if (ctx == NULL || ctx->audio == NULL || ctx->mid_audio_pcm == NULL ||
            pcm == NULL || pcm_len <= 0 || pcm_len > 65536) {
        return;
    }
    JNIEnv *env = acquire_jni_env();
    if (env == NULL) {
        return;
    }
    pthread_mutex_lock(&ctx->audio_buf_mu);
    if (ctx->downlink_buf == NULL || ctx->downlink_buf_len != (jsize)pcm_len) {
        if (ctx->downlink_buf != NULL) {
            (*env)->DeleteGlobalRef(env, ctx->downlink_buf);
            ctx->downlink_buf = NULL;
            ctx->downlink_buf_len = 0;
        }
        jbyteArray local_arr = (*env)->NewByteArray(env, (jsize)pcm_len);
        if (local_arr == NULL) {
            if ((*env)->ExceptionCheck(env)) {
                (*env)->ExceptionClear(env);
            }
            pthread_mutex_unlock(&ctx->audio_buf_mu);
            return;
        }
        ctx->downlink_buf = (jbyteArray)(*env)->NewGlobalRef(env, local_arr);
        (*env)->DeleteLocalRef(env, local_arr);
        if (ctx->downlink_buf == NULL) {
            pthread_mutex_unlock(&ctx->audio_buf_mu);
            return;
        }
        ctx->downlink_buf_len = (jsize)pcm_len;
    }
    (*env)->SetByteArrayRegion(env, ctx->downlink_buf, 0, (jsize)pcm_len, (const jbyte *)pcm);
    if ((*env)->ExceptionCheck(env)) {
        (*env)->ExceptionClear(env);
        pthread_mutex_unlock(&ctx->audio_buf_mu);
        return;
    }
    (*env)->CallVoidMethod(env, ctx->audio, ctx->mid_audio_pcm, ctx->downlink_buf);
    if ((*env)->ExceptionCheck(env)) {
        (*env)->ExceptionClear(env);
    }
    pthread_mutex_unlock(&ctx->audio_buf_mu);
}

static void jni_on_event(void *ctx_ptr, const char *event_json) {
    mdd_jni_ctx_t *ctx = (mdd_jni_ctx_t *)ctx_ptr;
    if (ctx == NULL || ctx->events == NULL || ctx->mid_on_event == NULL || event_json == NULL) {
        return;
    }
    JNIEnv *env = acquire_jni_env();
    if (env == NULL) {
        return;
    }
    if ((*env)->PushLocalFrame(env, 8) < 0) {
        return;
    }
    jstring jstr = utf8_to_jstring(env, event_json);
    if (jstr != NULL) {
        (*env)->CallVoidMethod(env, ctx->events, ctx->mid_on_event, jstr);
        if ((*env)->ExceptionCheck(env)) {
            (*env)->ExceptionClear(env);
        }
    }
    (*env)->PopLocalFrame(env, NULL);
}

static int ensure_json_cap(char **buf, size_t *cap, size_t needed) {
    if (needed <= *cap) {
        return 0;
    }
    size_t new_cap = *cap;
    while (new_cap < needed) {
        if (new_cap > SIZE_MAX / 2) {
            return -1;
        }
        new_cap *= 2;
    }
    char *next = (char *)realloc(*buf, new_cap);
    if (next == NULL) {
        return -1;
    }
    *buf = next;
    *cap = new_cap;
    return 0;
}

static int append_json_escaped(char **buf, size_t *cap, size_t *len, const char *src) {
    while (*src != '\0') {
        unsigned char ch = (unsigned char)*src++;
        if (ensure_json_cap(buf, cap, *len + 8) != 0) {
            return -1;
        }
        if (ch == '"' || ch == '\\') {
            (*buf)[(*len)++] = '\\';
            (*buf)[(*len)++] = (char)ch;
        } else if (ch >= 0x20) {
            (*buf)[(*len)++] = (char)ch;
        }
    }
    return 0;
}

static int jni_dns_resolve(void *ctx_ptr, const char *host, char **ips_json_out) {
    mdd_jni_ctx_t *ctx = (mdd_jni_ctx_t *)ctx_ptr;
    if (ctx == NULL || ctx->dns == NULL || ctx->mid_dns_resolve == NULL || host == NULL) {
        if (ips_json_out) *ips_json_out = strdup("DNS callback unavailable");
        return -1;
    }
    JNIEnv *env = acquire_jni_env();
    if (env == NULL) {
        if (ips_json_out) *ips_json_out = strdup("failed to acquire JNIEnv");
        return -1;
    }
    if ((*env)->PushLocalFrame(env, 32) < 0) {
        if (ips_json_out) *ips_json_out = strdup("JNI local frame exhausted");
        return -1;
    }
    jstring jhost = utf8_to_jstring(env, host);
    jobjectArray arr = jhost ? (jobjectArray)(*env)->CallObjectMethod(env, ctx->dns, ctx->mid_dns_resolve, jhost) : NULL;
    if ((*env)->ExceptionCheck(env)) {
        if (ips_json_out) *ips_json_out = extract_java_exception(env);
        (*env)->PopLocalFrame(env, NULL);
        return -1;
    }
    if (arr == NULL) {
        (*env)->PopLocalFrame(env, NULL);
        if (ips_json_out) *ips_json_out = strdup("[]");
        return 0;
    }
    jsize count = (*env)->GetArrayLength(env, arr);
    size_t cap = 256;
    size_t len = 0;
    char *json = (char *)malloc(cap);
    if (json == NULL) {
        (*env)->PopLocalFrame(env, NULL);
        return -1;
    }
    json[len++] = '[';
    for (jsize i = 0; i < count; i++) {
        jstring item = (jstring)(*env)->GetObjectArrayElement(env, arr, i);
        if (item == NULL) continue;
        const char *utf = (*env)->GetStringUTFChars(env, item, NULL);
        if (utf != NULL) {
            if (len > 1) {
                if (ensure_json_cap(&json, &cap, len + 4) != 0) {
                    (*env)->ReleaseStringUTFChars(env, item, utf);
                    (*env)->DeleteLocalRef(env, item);
                    free(json);
                    (*env)->PopLocalFrame(env, NULL);
                    return -1;
                }
                json[len++] = ',';
            }
            if (ensure_json_cap(&json, &cap, len + 4) != 0) {
                (*env)->ReleaseStringUTFChars(env, item, utf);
                (*env)->DeleteLocalRef(env, item);
                free(json);
                (*env)->PopLocalFrame(env, NULL);
                return -1;
            }
            json[len++] = '"';
            if (append_json_escaped(&json, &cap, &len, utf) != 0) {
                (*env)->ReleaseStringUTFChars(env, item, utf);
                (*env)->DeleteLocalRef(env, item);
                free(json);
                (*env)->PopLocalFrame(env, NULL);
                return -1;
            }
            if (ensure_json_cap(&json, &cap, len + 4) != 0) {
                (*env)->ReleaseStringUTFChars(env, item, utf);
                (*env)->DeleteLocalRef(env, item);
                free(json);
                (*env)->PopLocalFrame(env, NULL);
                return -1;
            }
            json[len++] = '"';
            (*env)->ReleaseStringUTFChars(env, item, utf);
        }
        (*env)->DeleteLocalRef(env, item);
    }
    if (ensure_json_cap(&json, &cap, len + 2) != 0) {
        free(json);
        (*env)->PopLocalFrame(env, NULL);
        return -1;
    }
    json[len++] = ']';
    json[len] = '\0';
    (*env)->PopLocalFrame(env, NULL);
    if (ips_json_out) *ips_json_out = json;
    return 0;
}

static void jni_free_ctx(void *ctx_ptr, void *unused) {
    (void)unused;
    mdd_jni_ctx_t *ctx = (mdd_jni_ctx_t *)ctx_ptr;
    if (ctx == NULL) {
        return;
    }
    JNIEnv *env = acquire_jni_env();
    if (env != NULL) {
        if (ctx->apdu) (*env)->DeleteGlobalRef(env, ctx->apdu);
        if (ctx->audio) (*env)->DeleteGlobalRef(env, ctx->audio);
        if (ctx->events) (*env)->DeleteGlobalRef(env, ctx->events);
        if (ctx->dns) (*env)->DeleteGlobalRef(env, ctx->dns);
        if (ctx->downlink_buf) (*env)->DeleteGlobalRef(env, ctx->downlink_buf);
    }
    pthread_mutex_destroy(&ctx->audio_buf_mu);
    free(ctx);
}

static jstring take_go_string(JNIEnv *env, char *cstr) {
    if (cstr == NULL) {
        return NULL;
    }
    jstring out = utf8_to_jstring(env, cstr);
    mdd_free_string(cstr);
    return out;
}

static void clear_pending_exception(JNIEnv *env) {
    if ((*env)->ExceptionCheck(env)) {
        (*env)->ExceptionClear(env);
    }
}

JNIEXPORT jlong JNICALL
Java_com_lovitus_mddagent_nativebridge_MddCoreBridge_nativeInitRuntime(
        JNIEnv *env, jclass clazz,
        jobject apdu, jobject audio, jobject events, jobject dns, jstring dnsServersJson) {
    (void)clazz;
    mdd_jni_ctx_t *ctx = (mdd_jni_ctx_t *)calloc(1, sizeof(mdd_jni_ctx_t));
    if (ctx == NULL) {
        return -1;
    }
    if (pthread_mutex_init(&ctx->audio_buf_mu, NULL) != 0) {
        free(ctx);
        return -1;
    }
    if (apdu != NULL) {
        ctx->apdu = (*env)->NewGlobalRef(env, apdu);
        jclass cls = (*env)->GetObjectClass(env, apdu);
        ctx->mid_apdu_transmit = cls ? (*env)->GetMethodID(env, cls, "transmit", "([B)[B") : NULL;
        if (cls) (*env)->DeleteLocalRef(env, cls);
        if (ctx->mid_apdu_transmit == NULL) {
            clear_pending_exception(env);
            jni_free_ctx(ctx, NULL);
            return -2;
        }
    }
    if (audio != NULL) {
        ctx->audio = (*env)->NewGlobalRef(env, audio);
        jclass cls = (*env)->GetObjectClass(env, audio);
        ctx->mid_audio_format = cls ? (*env)->GetMethodID(env, cls, "onAudioFormat", "(II)V") : NULL;
        if (ctx->mid_audio_format != NULL) {
            ctx->mid_audio_pcm = (*env)->GetMethodID(env, cls, "onDownlinkPcm", "([B)V");
        }
        if (cls) (*env)->DeleteLocalRef(env, cls);
        if (ctx->mid_audio_format == NULL || ctx->mid_audio_pcm == NULL) {
            clear_pending_exception(env);
            jni_free_ctx(ctx, NULL);
            return -3;
        }
        jbyteArray init_buf = (*env)->NewByteArray(env, 320);
        if (init_buf != NULL) {
            ctx->downlink_buf = (jbyteArray)(*env)->NewGlobalRef(env, init_buf);
            (*env)->DeleteLocalRef(env, init_buf);
            if (ctx->downlink_buf != NULL) {
                ctx->downlink_buf_len = 320;
            }
        } else {
            clear_pending_exception(env);
        }
    }
    if (events != NULL) {
        ctx->events = (*env)->NewGlobalRef(env, events);
        jclass cls = (*env)->GetObjectClass(env, events);
        ctx->mid_on_event = cls ? (*env)->GetMethodID(env, cls, "onEvent", "(Ljava/lang/String;)V") : NULL;
        if (cls) (*env)->DeleteLocalRef(env, cls);
        if (ctx->mid_on_event == NULL) {
            clear_pending_exception(env);
            jni_free_ctx(ctx, NULL);
            return -4;
        }
    }
    if (dns != NULL) {
        ctx->dns = (*env)->NewGlobalRef(env, dns);
        jclass cls = (*env)->GetObjectClass(env, dns);
        ctx->mid_dns_resolve = cls ? (*env)->GetMethodID(env, cls, "resolveHost", "(Ljava/lang/String;)[Ljava/lang/String;") : NULL;
        if (cls) (*env)->DeleteLocalRef(env, cls);
        if (ctx->mid_dns_resolve == NULL) {
            clear_pending_exception(env);
            jni_free_ctx(ctx, NULL);
            return -5;
        }
    }

    const char *dns_servers = dnsServersJson != NULL ? (*env)->GetStringUTFChars(env, dnsServersJson, NULL) : NULL;
    mdd_callbacks_t cb = {
        .ctx = ctx,
        .apdu_transmit = jni_apdu_transmit,
        .audio_format = jni_audio_format,
        .audio_downlink_pcm = jni_audio_pcm,
        .on_event = jni_on_event,
        .dns_resolve = ctx->dns ? jni_dns_resolve : NULL,
        .free_ctx = jni_free_ctx,
    };
    int64_t handle = mdd_init_runtime(cb, (char *)dns_servers);
    if (dns_servers != NULL) {
        (*env)->ReleaseStringUTFChars(env, dnsServersJson, dns_servers);
    }
    return (jlong)handle;
}

JNIEXPORT void JNICALL
Java_com_lovitus_mddagent_nativebridge_MddCoreBridge_nativeDestroyRuntime(JNIEnv *env, jclass clazz, jlong handle) {
    (void)env;
    (void)clazz;
    mdd_destroy_runtime((int64_t)handle);
}

JNIEXPORT jint JNICALL
Java_com_lovitus_mddagent_nativebridge_MddCoreBridge_nativeUpdateDnsServers(JNIEnv *env, jclass clazz, jlong handle, jstring dnsServersJson) {
    (void)clazz;
    const char *raw = dnsServersJson != NULL ? (*env)->GetStringUTFChars(env, dnsServersJson, NULL) : NULL;
    int rc = mdd_update_dns_servers((int64_t)handle, (char *)raw);
    if (raw != NULL) {
        (*env)->ReleaseStringUTFChars(env, dnsServersJson, raw);
    }
    return (jint)rc;
}

JNIEXPORT jstring JNICALL
Java_com_lovitus_mddagent_nativebridge_MddCoreBridge_nativeSimReadIdentity(JNIEnv *env, jclass clazz, jlong handle) {
    (void)clazz;
    return take_go_string(env, mdd_sim_read_identity((int64_t)handle));
}

JNIEXPORT jstring JNICALL
Java_com_lovitus_mddagent_nativebridge_MddCoreBridge_nativeEsimListProfiles(JNIEnv *env, jclass clazz, jlong handle) {
    (void)clazz;
    return take_go_string(env, mdd_esim_list_profiles((int64_t)handle));
}

JNIEXPORT jstring JNICALL
Java_com_lovitus_mddagent_nativebridge_MddCoreBridge_nativeEsimSetProfileState(JNIEnv *env, jclass clazz, jlong handle, jstring iccid, jboolean enabled) {
    (void)clazz;
    const char *c_iccid = iccid != NULL ? (*env)->GetStringUTFChars(env, iccid, NULL) : "";
    char *res = mdd_esim_set_profile_state((int64_t)handle, (char *)c_iccid, enabled ? 1 : 0);
    if (iccid != NULL) (*env)->ReleaseStringUTFChars(env, iccid, c_iccid);
    return take_go_string(env, res);
}

JNIEXPORT jstring JNICALL
Java_com_lovitus_mddagent_nativebridge_MddCoreBridge_nativeEsimSetNickname(JNIEnv *env, jclass clazz, jlong handle, jstring reqJson) {
    (void)clazz;
    const char *c_req = reqJson != NULL ? (*env)->GetStringUTFChars(env, reqJson, NULL) : "{}";
    char *res = mdd_esim_set_nickname((int64_t)handle, (char *)c_req);
    if (reqJson != NULL) (*env)->ReleaseStringUTFChars(env, reqJson, c_req);
    return take_go_string(env, res);
}

JNIEXPORT jstring JNICALL
Java_com_lovitus_mddagent_nativebridge_MddCoreBridge_nativeEsimDeleteProfile(JNIEnv *env, jclass clazz, jlong handle, jstring iccid) {
    (void)clazz;
    const char *c_iccid = iccid != NULL ? (*env)->GetStringUTFChars(env, iccid, NULL) : "";
    char *res = mdd_esim_delete_profile((int64_t)handle, (char *)c_iccid);
    if (iccid != NULL) (*env)->ReleaseStringUTFChars(env, iccid, c_iccid);
    return take_go_string(env, res);
}

JNIEXPORT jstring JNICALL
Java_com_lovitus_mddagent_nativebridge_MddCoreBridge_nativeEsimListNotifications(JNIEnv *env, jclass clazz, jlong handle) {
    (void)clazz;
    return take_go_string(env, mdd_esim_list_notifications((int64_t)handle));
}

JNIEXPORT jstring JNICALL
Java_com_lovitus_mddagent_nativebridge_MddCoreBridge_nativeEsimReplayNotification(JNIEnv *env, jclass clazz, jlong handle, jstring reqJson) {
    (void)clazz;
    const char *c_req = reqJson != NULL ? (*env)->GetStringUTFChars(env, reqJson, NULL) : "{}";
    char *res = mdd_esim_replay_notification((int64_t)handle, (char *)c_req);
    if (reqJson != NULL) (*env)->ReleaseStringUTFChars(env, reqJson, c_req);
    return take_go_string(env, res);
}

JNIEXPORT jstring JNICALL
Java_com_lovitus_mddagent_nativebridge_MddCoreBridge_nativeEsimRemoveNotification(JNIEnv *env, jclass clazz, jlong handle, jlong seq) {
    (void)clazz;
    return take_go_string(env, mdd_esim_remove_notification((int64_t)handle, (int64_t)seq));
}

JNIEXPORT jstring JNICALL
Java_com_lovitus_mddagent_nativebridge_MddCoreBridge_nativeEsimDownloadProfile(JNIEnv *env, jclass clazz, jlong handle, jstring reqJson) {
    (void)clazz;
    const char *c_req = reqJson != NULL ? (*env)->GetStringUTFChars(env, reqJson, NULL) : "{}";
    char *res = mdd_esim_download_profile((int64_t)handle, (char *)c_req);
    if (reqJson != NULL) (*env)->ReleaseStringUTFChars(env, reqJson, c_req);
    return take_go_string(env, res);
}

JNIEXPORT jstring JNICALL
Java_com_lovitus_mddagent_nativebridge_MddCoreBridge_nativeVowifiRegister(JNIEnv *env, jclass clazz, jlong handle, jstring cfgJson) {
    (void)clazz;
    const char *c_cfg = cfgJson != NULL ? (*env)->GetStringUTFChars(env, cfgJson, NULL) : "{}";
    char *res = mdd_vowifi_register((int64_t)handle, (char *)c_cfg);
    if (cfgJson != NULL) (*env)->ReleaseStringUTFChars(env, cfgJson, c_cfg);
    return take_go_string(env, res);
}

JNIEXPORT jstring JNICALL
Java_com_lovitus_mddagent_nativebridge_MddCoreBridge_nativeVowifiUnregister(JNIEnv *env, jclass clazz, jlong handle) {
    (void)clazz;
    return take_go_string(env, mdd_vowifi_unregister((int64_t)handle));
}

JNIEXPORT jstring JNICALL
Java_com_lovitus_mddagent_nativebridge_MddCoreBridge_nativeVowifiResolveCarrierCompat(JNIEnv *env, jclass clazz, jstring cfgJson) {
    (void)clazz;
    const char *c_cfg = cfgJson != NULL ? (*env)->GetStringUTFChars(env, cfgJson, NULL) : "{}";
    char *res = mdd_vowifi_resolve_carrier_compat((char *)c_cfg);
    if (cfgJson != NULL) (*env)->ReleaseStringUTFChars(env, cfgJson, c_cfg);
    return take_go_string(env, res);
}

JNIEXPORT jstring JNICALL
Java_com_lovitus_mddagent_nativebridge_MddCoreBridge_nativeProxyTest(JNIEnv *env, jclass clazz, jlong handle, jstring reqJson) {
    (void)clazz;
    const char *c_req = reqJson != NULL ? (*env)->GetStringUTFChars(env, reqJson, NULL) : "{}";
    char *res = mdd_proxy_test((int64_t)handle, (char *)c_req);
    if (reqJson != NULL) (*env)->ReleaseStringUTFChars(env, reqJson, c_req);
    return take_go_string(env, res);
}

JNIEXPORT jstring JNICALL
Java_com_lovitus_mddagent_nativebridge_MddCoreBridge_nativeProxyPoolOp(JNIEnv *env, jclass clazz, jbyteArray reqUtf8) {
    (void)clazz;
    if (reqUtf8 == NULL) {
        return take_go_string(env, mdd_proxy_pool_op("{}"));
    }
    jsize len = (*env)->GetArrayLength(env, reqUtf8);
    if (len < 0) {
        return take_go_string(env, mdd_proxy_pool_op("{}"));
    }
    char *buf = (char *)malloc((size_t)len + 1);
    if (buf == NULL) {
        return NULL;
    }
    if (len > 0) {
        (*env)->GetByteArrayRegion(env, reqUtf8, 0, len, (jbyte *)buf);
        if ((*env)->ExceptionCheck(env)) {
            (*env)->ExceptionClear(env);
            free(buf);
            return NULL;
        }
    }
    buf[len] = '\0';
    char *res = mdd_proxy_pool_op(buf);
    free(buf);
    return take_go_string(env, res);
}

JNIEXPORT jstring JNICALL
Java_com_lovitus_mddagent_nativebridge_MddCoreBridge_nativeNotifyDeliver(JNIEnv *env, jclass clazz, jbyteArray reqUtf8) {
    (void)clazz;
    if (reqUtf8 == NULL) {
        return take_go_string(env, mdd_notify_deliver("{}"));
    }
    jsize len = (*env)->GetArrayLength(env, reqUtf8);
    if (len < 0) {
        return take_go_string(env, mdd_notify_deliver("{}"));
    }
    char *buf = (char *)malloc((size_t)len + 1);
    if (buf == NULL) {
        return NULL;
    }
    if (len > 0) {
        (*env)->GetByteArrayRegion(env, reqUtf8, 0, len, (jbyte *)buf);
        if ((*env)->ExceptionCheck(env)) {
            (*env)->ExceptionClear(env);
            free(buf);
            return NULL;
        }
    }
    buf[len] = '\0';
    char *res = mdd_notify_deliver(buf);
    free(buf);
    return take_go_string(env, res);
}

static jstring invoke_utf8_json_fn(JNIEnv *env, jbyteArray reqUtf8, char *(*fn)(char *)) {
    if (reqUtf8 == NULL) {
        return take_go_string(env, fn("{}"));
    }
    jsize len = (*env)->GetArrayLength(env, reqUtf8);
    if (len < 0) {
        return take_go_string(env, fn("{}"));
    }
    char *buf = (char *)malloc((size_t)len + 1);
    if (buf == NULL) {
        return NULL;
    }
    if (len > 0) {
        (*env)->GetByteArrayRegion(env, reqUtf8, 0, len, (jbyte *)buf);
        if ((*env)->ExceptionCheck(env)) {
            (*env)->ExceptionClear(env);
            free(buf);
            return NULL;
        }
    }
    buf[len] = '\0';
    char *res = fn(buf);
    free(buf);
    return take_go_string(env, res);
}

JNIEXPORT jstring JNICALL
Java_com_lovitus_mddagent_nativebridge_MddCoreBridge_nativeClientcoreVowifiReduce(JNIEnv *env, jclass clazz, jbyteArray reqUtf8) {
    (void)clazz;
    return invoke_utf8_json_fn(env, reqUtf8, mdd_clientcore_vowifi_reduce);
}

JNIEXPORT jstring JNICALL
Java_com_lovitus_mddagent_nativebridge_MddCoreBridge_nativeClientcoreCallReduce(JNIEnv *env, jclass clazz, jbyteArray reqUtf8) {
    (void)clazz;
    return invoke_utf8_json_fn(env, reqUtf8, mdd_clientcore_call_reduce);
}

JNIEXPORT jstring JNICALL
Java_com_lovitus_mddagent_nativebridge_MddCoreBridge_nativeClientcoreMessagingOp(JNIEnv *env, jclass clazz, jbyteArray reqUtf8) {
    (void)clazz;
    return invoke_utf8_json_fn(env, reqUtf8, mdd_clientcore_messaging_op);
}

JNIEXPORT jstring JNICALL
Java_com_lovitus_mddagent_nativebridge_MddCoreBridge_nativeVowifiStatus(JNIEnv *env, jclass clazz, jlong handle) {
    (void)clazz;
    return take_go_string(env, mdd_vowifi_status((int64_t)handle));
}

JNIEXPORT jstring JNICALL
Java_com_lovitus_mddagent_nativebridge_MddCoreBridge_nativeVowifiDial(JNIEnv *env, jclass clazz, jlong handle, jstring callId, jstring callee) {
    (void)clazz;
    const char *c_call = callId != NULL ? (*env)->GetStringUTFChars(env, callId, NULL) : "";
    const char *c_callee = callee != NULL ? (*env)->GetStringUTFChars(env, callee, NULL) : "";
    char *res = mdd_vowifi_dial((int64_t)handle, (char *)c_call, (char *)c_callee);
    if (callId != NULL) (*env)->ReleaseStringUTFChars(env, callId, c_call);
    if (callee != NULL) (*env)->ReleaseStringUTFChars(env, callee, c_callee);
    return take_go_string(env, res);
}

JNIEXPORT jstring JNICALL
Java_com_lovitus_mddagent_nativebridge_MddCoreBridge_nativeVowifiAnswer(JNIEnv *env, jclass clazz, jlong handle, jstring callId) {
    (void)clazz;
    const char *c_call = callId != NULL ? (*env)->GetStringUTFChars(env, callId, NULL) : "";
    char *res = mdd_vowifi_answer((int64_t)handle, (char *)c_call);
    if (callId != NULL) (*env)->ReleaseStringUTFChars(env, callId, c_call);
    return take_go_string(env, res);
}

JNIEXPORT jstring JNICALL
Java_com_lovitus_mddagent_nativebridge_MddCoreBridge_nativeVowifiReject(JNIEnv *env, jclass clazz, jlong handle, jstring callId) {
    (void)clazz;
    const char *c_call = callId != NULL ? (*env)->GetStringUTFChars(env, callId, NULL) : "";
    char *res = mdd_vowifi_reject((int64_t)handle, (char *)c_call);
    if (callId != NULL) (*env)->ReleaseStringUTFChars(env, callId, c_call);
    return take_go_string(env, res);
}

JNIEXPORT jstring JNICALL
Java_com_lovitus_mddagent_nativebridge_MddCoreBridge_nativeVowifiHangup(JNIEnv *env, jclass clazz, jlong handle, jstring callId) {
    (void)clazz;
    const char *c_call = callId != NULL ? (*env)->GetStringUTFChars(env, callId, NULL) : "";
    char *res = mdd_vowifi_hangup((int64_t)handle, (char *)c_call);
    if (callId != NULL) (*env)->ReleaseStringUTFChars(env, callId, c_call);
    return take_go_string(env, res);
}

JNIEXPORT jstring JNICALL
Java_com_lovitus_mddagent_nativebridge_MddCoreBridge_nativeVowifiSendDtmf(JNIEnv *env, jclass clazz, jlong handle, jstring callId, jstring signal, jint durationMs) {
    (void)clazz;
    const char *c_call = callId != NULL ? (*env)->GetStringUTFChars(env, callId, NULL) : "";
    const char *c_sig = signal != NULL ? (*env)->GetStringUTFChars(env, signal, NULL) : "";
    char *res = mdd_vowifi_send_dtmf((int64_t)handle, (char *)c_call, (char *)c_sig, (int)durationMs);
    if (callId != NULL) (*env)->ReleaseStringUTFChars(env, callId, c_call);
    if (signal != NULL) (*env)->ReleaseStringUTFChars(env, signal, c_sig);
    return take_go_string(env, res);
}

JNIEXPORT jstring JNICALL
Java_com_lovitus_mddagent_nativebridge_MddCoreBridge_nativeVowifiSendSms(JNIEnv *env, jclass clazz, jlong handle, jstring messageId, jstring recipient, jstring body) {
    (void)clazz;
    const char *c_msg = messageId != NULL ? (*env)->GetStringUTFChars(env, messageId, NULL) : "";
    const char *c_rec = recipient != NULL ? (*env)->GetStringUTFChars(env, recipient, NULL) : "";
    const char *c_body = body != NULL ? (*env)->GetStringUTFChars(env, body, NULL) : "";
    char *res = mdd_vowifi_send_sms((int64_t)handle, (char *)c_msg, (char *)c_rec, (char *)c_body);
    if (messageId != NULL) (*env)->ReleaseStringUTFChars(env, messageId, c_msg);
    if (recipient != NULL) (*env)->ReleaseStringUTFChars(env, recipient, c_rec);
    if (body != NULL) (*env)->ReleaseStringUTFChars(env, body, c_body);
    return take_go_string(env, res);
}

JNIEXPORT jint JNICALL
Java_com_lovitus_mddagent_nativebridge_MddCoreBridge_nativePushUplinkPcm(JNIEnv *env, jclass clazz, jlong handle, jint sampleRate, jbyteArray pcm, jint length) {
    (void)clazz;
    if (pcm == NULL || length <= 0 || length > 65536) {
        return -1;
    }
    jsize capacity = (*env)->GetArrayLength(env, pcm);
    if (length > capacity) {
        return -1;
    }
    uint8_t stack_buf[4096];
    uint8_t *buf = stack_buf;
    uint8_t *heap_buf = NULL;
    if ((size_t)length > sizeof(stack_buf)) {
        heap_buf = (uint8_t *)malloc((size_t)length);
        if (heap_buf == NULL) {
            return -1;
        }
        buf = heap_buf;
    }
    (*env)->GetByteArrayRegion(env, pcm, 0, (jsize)length, (jbyte *)buf);
    if ((*env)->ExceptionCheck(env)) {
        (*env)->ExceptionClear(env);
        free(heap_buf);
        return -1;
    }
    int rc = mdd_push_uplink_pcm((int64_t)handle, (int)sampleRate, buf, (int)length);
    free(heap_buf);
    return (jint)rc;
}

typedef struct mdd_webrtc_jni_ctx_t {
    jobject audio;
    jobject events;
    jobject dns;
    jmethodID mid_audio_pcm;
    jmethodID mid_on_event;
    jmethodID mid_dns_resolve;
    int64_t network_handle;
    pthread_mutex_t audio_buf_mu;
    jbyteArray downlink_buf;
    jsize downlink_buf_cap;
} mdd_webrtc_jni_ctx_t;

static void jni_webrtc_audio_pcm(void *ctx_ptr, const uint8_t *pcm, int pcm_len) {
    mdd_webrtc_jni_ctx_t *ctx = (mdd_webrtc_jni_ctx_t *)ctx_ptr;
    if (ctx == NULL || ctx->audio == NULL || ctx->mid_audio_pcm == NULL || pcm == NULL || pcm_len <= 0) {
        return;
    }
    JNIEnv *env = acquire_jni_env();
    if (env == NULL) {
        return;
    }
    pthread_mutex_lock(&ctx->audio_buf_mu);
    if (ctx->downlink_buf == NULL || ctx->downlink_buf_cap < (jsize)pcm_len) {
        if (ctx->downlink_buf != NULL) {
            (*env)->DeleteGlobalRef(env, ctx->downlink_buf);
            ctx->downlink_buf = NULL;
            ctx->downlink_buf_cap = 0;
        }
        jbyteArray local = (*env)->NewByteArray(env, (jsize)pcm_len);
        if (local != NULL) {
            ctx->downlink_buf = (jbyteArray)(*env)->NewGlobalRef(env, local);
            (*env)->DeleteLocalRef(env, local);
            if (ctx->downlink_buf != NULL) {
                ctx->downlink_buf_cap = (jsize)pcm_len;
            }
        }
    }
    if (ctx->downlink_buf != NULL) {
        jbyteArray exact = ctx->downlink_buf;
        jbyteArray tmp = NULL;
        if (ctx->downlink_buf_cap != (jsize)pcm_len) {
            tmp = (*env)->NewByteArray(env, (jsize)pcm_len);
            exact = tmp;
        }
        if (exact != NULL) {
            (*env)->SetByteArrayRegion(env, exact, 0, (jsize)pcm_len, (const jbyte *)pcm);
            (*env)->CallVoidMethod(env, ctx->audio, ctx->mid_audio_pcm, exact);
            if ((*env)->ExceptionCheck(env)) {
                (*env)->ExceptionClear(env);
            }
        }
        if (tmp != NULL) {
            (*env)->DeleteLocalRef(env, tmp);
        }
    }
    pthread_mutex_unlock(&ctx->audio_buf_mu);
}

static void jni_webrtc_on_event(void *ctx_ptr, const char *event_json) {
    mdd_webrtc_jni_ctx_t *ctx = (mdd_webrtc_jni_ctx_t *)ctx_ptr;
    if (ctx == NULL || ctx->events == NULL || ctx->mid_on_event == NULL || event_json == NULL) {
        return;
    }
    JNIEnv *env = acquire_jni_env();
    if (env == NULL) {
        return;
    }
    if ((*env)->PushLocalFrame(env, 8) < 0) {
        return;
    }
    jstring jstr = utf8_to_jstring(env, event_json);
    if (jstr != NULL) {
        (*env)->CallVoidMethod(env, ctx->events, ctx->mid_on_event, jstr);
        if ((*env)->ExceptionCheck(env)) {
            (*env)->ExceptionClear(env);
        }
    }
    (*env)->PopLocalFrame(env, NULL);
}

static int jni_webrtc_dns_resolve(void *ctx_ptr, const char *host, char **ips_json_out) {
    mdd_webrtc_jni_ctx_t *ctx = (mdd_webrtc_jni_ctx_t *)ctx_ptr;
    if (ctx == NULL || ctx->dns == NULL || ctx->mid_dns_resolve == NULL || host == NULL) {
        if (ips_json_out) *ips_json_out = strdup("WebRTC DNS callback unavailable");
        return -1;
    }
    JNIEnv *env = acquire_jni_env();
    if (env == NULL) {
        if (ips_json_out) *ips_json_out = strdup("failed to acquire JNIEnv");
        return -1;
    }
    if ((*env)->PushLocalFrame(env, 32) < 0) {
        if (ips_json_out) *ips_json_out = strdup("JNI local frame exhausted");
        return -1;
    }
    jstring jhost = utf8_to_jstring(env, host);
    jobjectArray arr = jhost ? (jobjectArray)(*env)->CallObjectMethod(env, ctx->dns, ctx->mid_dns_resolve, jhost) : NULL;
    if ((*env)->ExceptionCheck(env)) {
        if (ips_json_out) *ips_json_out = extract_java_exception(env);
        (*env)->PopLocalFrame(env, NULL);
        return -1;
    }
    if (arr == NULL) {
        (*env)->PopLocalFrame(env, NULL);
        if (ips_json_out) *ips_json_out = strdup("[]");
        return 0;
    }
    jsize count = (*env)->GetArrayLength(env, arr);
    size_t cap = 256;
    size_t len = 0;
    char *json = (char *)malloc(cap);
    if (json == NULL) {
        (*env)->PopLocalFrame(env, NULL);
        return -1;
    }
    json[len++] = '[';
    for (jsize i = 0; i < count; i++) {
        jstring item = (jstring)(*env)->GetObjectArrayElement(env, arr, i);
        if (item == NULL) continue;
        const char *utf = (*env)->GetStringUTFChars(env, item, NULL);
        if (utf != NULL) {
            if (len > 1) {
                if (ensure_json_cap(&json, &cap, len + 4) != 0) {
                    (*env)->ReleaseStringUTFChars(env, item, utf);
                    (*env)->DeleteLocalRef(env, item);
                    free(json);
                    (*env)->PopLocalFrame(env, NULL);
                    return -1;
                }
                json[len++] = ',';
            }
            if (ensure_json_cap(&json, &cap, len + 4) != 0) {
                (*env)->ReleaseStringUTFChars(env, item, utf);
                (*env)->DeleteLocalRef(env, item);
                free(json);
                (*env)->PopLocalFrame(env, NULL);
                return -1;
            }
            json[len++] = '"';
            if (append_json_escaped(&json, &cap, &len, utf) != 0) {
                (*env)->ReleaseStringUTFChars(env, item, utf);
                (*env)->DeleteLocalRef(env, item);
                free(json);
                (*env)->PopLocalFrame(env, NULL);
                return -1;
            }
            if (ensure_json_cap(&json, &cap, len + 4) != 0) {
                (*env)->ReleaseStringUTFChars(env, item, utf);
                (*env)->DeleteLocalRef(env, item);
                free(json);
                (*env)->PopLocalFrame(env, NULL);
                return -1;
            }
            json[len++] = '"';
            (*env)->ReleaseStringUTFChars(env, item, utf);
        }
        (*env)->DeleteLocalRef(env, item);
    }
    if (ensure_json_cap(&json, &cap, len + 2) != 0) {
        free(json);
        (*env)->PopLocalFrame(env, NULL);
        return -1;
    }
    json[len++] = ']';
    json[len] = '\0';
    (*env)->PopLocalFrame(env, NULL);
    if (ips_json_out) *ips_json_out = json;
    return 0;
}

static int jni_webrtc_socket_bind(void *ctx_ptr, int fd) {
    mdd_webrtc_jni_ctx_t *ctx = (mdd_webrtc_jni_ctx_t *)ctx_ptr;
    if (ctx == NULL || ctx->network_handle <= 0) {
        return 0;
    }
#if defined(__ANDROID__)
    return android_setsocknetwork((net_handle_t)ctx->network_handle, fd);
#else
    (void)fd;
    return 0;
#endif
}

static void jni_webrtc_free_ctx(void *ctx_ptr, void *unused) {
    (void)unused;
    mdd_webrtc_jni_ctx_t *ctx = (mdd_webrtc_jni_ctx_t *)ctx_ptr;
    if (ctx == NULL) {
        return;
    }
    JNIEnv *env = acquire_jni_env();
    if (env != NULL) {
        if (ctx->audio) (*env)->DeleteGlobalRef(env, ctx->audio);
        if (ctx->events) (*env)->DeleteGlobalRef(env, ctx->events);
        if (ctx->dns) (*env)->DeleteGlobalRef(env, ctx->dns);
        if (ctx->downlink_buf) (*env)->DeleteGlobalRef(env, ctx->downlink_buf);
    }
    pthread_mutex_destroy(&ctx->audio_buf_mu);
    free(ctx);
}

JNIEXPORT jlong JNICALL
Java_com_lovitus_mddagent_nativebridge_MddCoreBridge_nativeWebrtcCreate(
        JNIEnv *env, jclass clazz,
        jobject audio, jobject events, jobject dns, jlong networkHandle, jbyteArray cfgUtf8) {
    (void)clazz;
    mdd_webrtc_jni_ctx_t *ctx = (mdd_webrtc_jni_ctx_t *)calloc(1, sizeof(mdd_webrtc_jni_ctx_t));
    if (ctx == NULL) {
        return -1;
    }
    if (pthread_mutex_init(&ctx->audio_buf_mu, NULL) != 0) {
        free(ctx);
        return -1;
    }
    ctx->network_handle = (int64_t)networkHandle;
    if (audio != NULL) {
        ctx->audio = (*env)->NewGlobalRef(env, audio);
        jclass cls = (*env)->GetObjectClass(env, audio);
        ctx->mid_audio_pcm = (*env)->GetMethodID(env, cls, "onDownlinkPcm", "([B)V");
        (*env)->DeleteLocalRef(env, cls);
        clear_pending_exception(env);
    }
    if (events != NULL) {
        ctx->events = (*env)->NewGlobalRef(env, events);
        jclass cls = (*env)->GetObjectClass(env, events);
        ctx->mid_on_event = (*env)->GetMethodID(env, cls, "onEvent", "(Ljava/lang/String;)V");
        (*env)->DeleteLocalRef(env, cls);
        clear_pending_exception(env);
    }
    if (dns != NULL) {
        ctx->dns = (*env)->NewGlobalRef(env, dns);
        jclass cls = (*env)->GetObjectClass(env, dns);
        ctx->mid_dns_resolve = (*env)->GetMethodID(env, cls, "resolveHost", "(Ljava/lang/String;)[Ljava/lang/String;");
        (*env)->DeleteLocalRef(env, cls);
        clear_pending_exception(env);
    }
    mdd_webrtc_callbacks_t cb;
    memset(&cb, 0, sizeof(cb));
    cb.ctx = ctx;
    cb.audio_downlink_pcm = ctx->audio ? jni_webrtc_audio_pcm : NULL;
    cb.on_event = ctx->events ? jni_webrtc_on_event : NULL;
    cb.dns_resolve = ctx->dns ? jni_webrtc_dns_resolve : NULL;
    cb.socket_bind = ctx->network_handle > 0 ? jni_webrtc_socket_bind : NULL;
    cb.free_ctx = jni_webrtc_free_ctx;

    char *cfg_buf = NULL;
    if (cfgUtf8 != NULL) {
        jsize len = (*env)->GetArrayLength(env, cfgUtf8);
        if (len >= 0) {
            cfg_buf = (char *)malloc((size_t)len + 1);
            if (cfg_buf != NULL) {
                if (len > 0) {
                    (*env)->GetByteArrayRegion(env, cfgUtf8, 0, len, (jbyte *)cfg_buf);
                    if ((*env)->ExceptionCheck(env)) {
                        (*env)->ExceptionClear(env);
                        free(cfg_buf);
                        cfg_buf = NULL;
                    }
                }
                if (cfg_buf != NULL) cfg_buf[len] = '\0';
            }
        }
    }
    int64_t handle = mdd_webrtc_create(cb, cfg_buf != NULL ? cfg_buf : (char *)"{}");
    free(cfg_buf);
    return (jlong)handle;
}

JNIEXPORT void JNICALL
Java_com_lovitus_mddagent_nativebridge_MddCoreBridge_nativeWebrtcDestroy(JNIEnv *env, jclass clazz, jlong handle) {
    (void)env;
    (void)clazz;
    mdd_webrtc_destroy((int64_t)handle);
}

JNIEXPORT jstring JNICALL
Java_com_lovitus_mddagent_nativebridge_MddCoreBridge_nativeWebrtcCreateOffer(JNIEnv *env, jclass clazz, jlong handle) {
    (void)clazz;
    return take_go_string(env, mdd_webrtc_create_offer((int64_t)handle));
}

JNIEXPORT jstring JNICALL
Java_com_lovitus_mddagent_nativebridge_MddCoreBridge_nativeWebrtcRestartIce(JNIEnv *env, jclass clazz, jlong handle) {
    (void)clazz;
    return take_go_string(env, mdd_webrtc_restart_ice((int64_t)handle));
}

JNIEXPORT jstring JNICALL
Java_com_lovitus_mddagent_nativebridge_MddCoreBridge_nativeWebrtcAcceptOffer(JNIEnv *env, jclass clazz, jlong handle, jstring offerSdp) {
    (void)clazz;
    const char *c_sdp = offerSdp != NULL ? (*env)->GetStringUTFChars(env, offerSdp, NULL) : "";
    char *res = mdd_webrtc_accept_offer((int64_t)handle, (char *)c_sdp);
    if (offerSdp != NULL) (*env)->ReleaseStringUTFChars(env, offerSdp, c_sdp);
    return take_go_string(env, res);
}

JNIEXPORT jstring JNICALL
Java_com_lovitus_mddagent_nativebridge_MddCoreBridge_nativeWebrtcAcceptAnswer(JNIEnv *env, jclass clazz, jlong handle, jstring answerSdp) {
    (void)clazz;
    const char *c_sdp = answerSdp != NULL ? (*env)->GetStringUTFChars(env, answerSdp, NULL) : "";
    char *res = mdd_webrtc_accept_answer((int64_t)handle, (char *)c_sdp);
    if (answerSdp != NULL) (*env)->ReleaseStringUTFChars(env, answerSdp, c_sdp);
    return take_go_string(env, res);
}

JNIEXPORT jstring JNICALL
Java_com_lovitus_mddagent_nativebridge_MddCoreBridge_nativeWebrtcAddCandidate(JNIEnv *env, jclass clazz, jlong handle, jstring candJson) {
    (void)clazz;
    const char *c_cand = candJson != NULL ? (*env)->GetStringUTFChars(env, candJson, NULL) : "{}";
    char *res = mdd_webrtc_add_candidate((int64_t)handle, (char *)c_cand);
    if (candJson != NULL) (*env)->ReleaseStringUTFChars(env, candJson, c_cand);
    return take_go_string(env, res);
}

JNIEXPORT jstring JNICALL
Java_com_lovitus_mddagent_nativebridge_MddCoreBridge_nativeWebrtcRunPreflight(JNIEnv *env, jclass clazz, jlong handle, jstring challenge, jint timeoutMs) {
    (void)clazz;
    const char *c_ch = challenge != NULL ? (*env)->GetStringUTFChars(env, challenge, NULL) : "";
    char *res = mdd_webrtc_run_preflight((int64_t)handle, (char *)c_ch, (int)timeoutMs);
    if (challenge != NULL) (*env)->ReleaseStringUTFChars(env, challenge, c_ch);
    return take_go_string(env, res);
}

JNIEXPORT jstring JNICALL
Java_com_lovitus_mddagent_nativebridge_MddCoreBridge_nativeWebrtcPromoteLive(JNIEnv *env, jclass clazz, jlong handle) {
    (void)clazz;
    return take_go_string(env, mdd_webrtc_promote_live((int64_t)handle));
}

JNIEXPORT jint JNICALL
Java_com_lovitus_mddagent_nativebridge_MddCoreBridge_nativeWebrtcPushUplinkPcm(JNIEnv *env, jclass clazz, jlong handle, jbyteArray pcm, jint length) {
    (void)clazz;
    if (pcm == NULL || length <= 0 || length > 65536) {
        return -1;
    }
    jsize capacity = (*env)->GetArrayLength(env, pcm);
    if (length > capacity) {
        return -1;
    }
    uint8_t stack_buf[4096];
    uint8_t *buf = stack_buf;
    uint8_t *heap_buf = NULL;
    if ((size_t)length > sizeof(stack_buf)) {
        heap_buf = (uint8_t *)malloc((size_t)length);
        if (heap_buf == NULL) {
            return -1;
        }
        buf = heap_buf;
    }
    (*env)->GetByteArrayRegion(env, pcm, 0, (jsize)length, (jbyte *)buf);
    if ((*env)->ExceptionCheck(env)) {
        (*env)->ExceptionClear(env);
        free(heap_buf);
        return -1;
    }
    int rc = mdd_webrtc_push_uplink_pcm((int64_t)handle, buf, (int)length);
    free(heap_buf);
    return (jint)rc;
}
