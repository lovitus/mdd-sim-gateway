package main

/*
#include <stdint.h>
#include <stdlib.h>
#include <string.h>

typedef int (*mdd_apdu_transmit_fn)(void *ctx, const uint8_t *cmd, int cmd_len, uint8_t **out_buf, int *out_len, char **err_out);
typedef void (*mdd_audio_format_fn)(void *ctx, int sample_rate, int channels);
typedef void (*mdd_audio_pcm_fn)(void *ctx, const uint8_t *pcm, int pcm_len);
typedef void (*mdd_event_fn)(void *ctx, const char *event_json);
typedef int (*mdd_dns_resolve_fn)(void *ctx, const char *host, char **ips_json_out);
typedef int (*mdd_socket_bind_fn)(void *ctx, int fd);
typedef void (*mdd_free_fn)(void *ctx, void *ptr);

typedef struct mdd_callbacks_t {
	void *ctx;
	mdd_apdu_transmit_fn apdu_transmit;
	mdd_audio_format_fn audio_format;
	mdd_audio_pcm_fn audio_downlink_pcm;
	mdd_event_fn on_event;
	mdd_dns_resolve_fn dns_resolve;
	mdd_free_fn free_ctx;
} mdd_callbacks_t;

typedef struct mdd_webrtc_callbacks_t {
	void *ctx;
	mdd_audio_pcm_fn audio_downlink_pcm;
	mdd_event_fn on_event;
	mdd_dns_resolve_fn dns_resolve;
	mdd_socket_bind_fn socket_bind;
	mdd_free_fn free_ctx;
} mdd_webrtc_callbacks_t;

static inline int call_apdu_transmit(mdd_callbacks_t cb, const uint8_t *cmd, int cmd_len, uint8_t **out_buf, int *out_len, char **err_out) {
	if (!cb.apdu_transmit) return -1;
	return cb.apdu_transmit(cb.ctx, cmd, cmd_len, out_buf, out_len, err_out);
}
static inline void call_audio_format(mdd_callbacks_t cb, int rate, int ch) {
	if (cb.audio_format) cb.audio_format(cb.ctx, rate, ch);
}
static inline void call_audio_pcm(mdd_callbacks_t cb, const uint8_t *pcm, int pcm_len) {
	if (cb.audio_downlink_pcm) cb.audio_downlink_pcm(cb.ctx, pcm, pcm_len);
}
static inline void call_on_event(mdd_callbacks_t cb, const char *ev) {
	if (cb.on_event) cb.on_event(cb.ctx, ev);
}
static inline int call_dns_resolve(mdd_callbacks_t cb, const char *host, char **ips_json_out) {
	if (!cb.dns_resolve) return -1;
	return cb.dns_resolve(cb.ctx, host, ips_json_out);
}
static inline void call_free_ctx(mdd_callbacks_t cb) {
	if (cb.free_ctx && cb.ctx) cb.free_ctx(cb.ctx, NULL);
}
static inline void call_webrtc_audio_pcm(mdd_webrtc_callbacks_t cb, const uint8_t *pcm, int pcm_len) {
	if (cb.audio_downlink_pcm) cb.audio_downlink_pcm(cb.ctx, pcm, pcm_len);
}
static inline void call_webrtc_on_event(mdd_webrtc_callbacks_t cb, const char *ev) {
	if (cb.on_event) cb.on_event(cb.ctx, ev);
}
static inline int call_webrtc_dns_resolve(mdd_webrtc_callbacks_t cb, const char *host, char **ips_json_out) {
	if (!cb.dns_resolve) return -1;
	return cb.dns_resolve(cb.ctx, host, ips_json_out);
}
static inline int call_webrtc_socket_bind(mdd_webrtc_callbacks_t cb, int fd) {
	if (!cb.socket_bind) return 0;
	return cb.socket_bind(cb.ctx, fd);
}
static inline void call_webrtc_free_ctx(mdd_webrtc_callbacks_t cb) {
	if (cb.free_ctx && cb.ctx) cb.free_ctx(cb.ctx, NULL);
}
*/
import "C"

import (
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"unsafe"

	"github.com/lovitus/mdd-sim-gateway/go-runtime/clientnotify"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/clientproxy"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/webrtcendpoint"
)

type cCallbacksAdapter struct {
	cb C.mdd_callbacks_t
}

func (a *cCallbacksAdapter) Transmit(command []byte) ([]byte, error) {
	if len(command) == 0 {
		return nil, errors.New("empty APDU command")
	}
	var outPtr *C.uint8_t
	var outLen C.int
	var errPtr *C.char
	rc := C.call_apdu_transmit(a.cb, (*C.uint8_t)(unsafe.Pointer(&command[0])), C.int(len(command)), &outPtr, &outLen, &errPtr)
	if errPtr != nil {
		msg := C.GoString(errPtr)
		C.free(unsafe.Pointer(errPtr))
		if outPtr != nil {
			C.free(unsafe.Pointer(outPtr))
		}
		return nil, errors.New(msg)
	}
	if rc != 0 || outPtr == nil || outLen < 2 {
		if outPtr != nil {
			C.free(unsafe.Pointer(outPtr))
		}
		return nil, errors.New("APDU callback failed")
	}
	res := C.GoBytes(unsafe.Pointer(outPtr), outLen)
	C.free(unsafe.Pointer(outPtr))
	return res, nil
}

func (a *cCallbacksAdapter) OnAudioFormat(sampleRate int, channels int) {
	C.call_audio_format(a.cb, C.int(sampleRate), C.int(channels))
}

func (a *cCallbacksAdapter) OnDownlinkPCM(pcm []byte) {
	if len(pcm) == 0 {
		return
	}
	C.call_audio_pcm(a.cb, (*C.uint8_t)(unsafe.Pointer(&pcm[0])), C.int(len(pcm)))
}

func (a *cCallbacksAdapter) OnEvent(eventJSON string) {
	cStr := C.CString(eventJSON)
	defer C.free(unsafe.Pointer(cStr))
	C.call_on_event(a.cb, cStr)
}

func (a *cCallbacksAdapter) resolveHost(host string) ([]string, error) {
	cHost := C.CString(host)
	defer C.free(unsafe.Pointer(cHost))
	var ipsOut *C.char
	rc := C.call_dns_resolve(a.cb, cHost, &ipsOut)
	if ipsOut == nil {
		if rc != 0 {
			return nil, errors.New("DNS callback failed")
		}
		return nil, nil
	}
	raw := C.GoString(ipsOut)
	C.free(unsafe.Pointer(ipsOut))
	if rc != 0 {
		return nil, errors.New(raw)
	}
	var ips []string
	if err := json.Unmarshal([]byte(raw), &ips); err != nil {
		return nil, err
	}
	return ips, nil
}

type runtimeEntry struct {
	rt      *Runtime
	cb      C.mdd_callbacks_t
	closing bool
	wg      sync.WaitGroup
}

var (
	runtimeSeq atomic.Int64
	runtimeMu  sync.Mutex
	runtimes   = make(map[int64]*runtimeEntry)
)

func acquireRuntime(handle int64) (*runtimeEntry, *Runtime, bool) {
	runtimeMu.Lock()
	defer runtimeMu.Unlock()
	entry, ok := runtimes[handle]
	if !ok || entry == nil || entry.closing || entry.rt == nil {
		return nil, nil, false
	}
	entry.wg.Add(1)
	return entry, entry.rt, true
}

func releaseRuntime(entry *runtimeEntry) {
	if entry != nil {
		entry.wg.Done()
	}
}

func withAcquiredRuntime(handle int64, fn func(*Runtime) *C.char) (out *C.char) {
	defer func() {
		if r := recover(); r != nil {
			out = jsonErr(fmt.Errorf("native core panic: %v", r))
		}
	}()
	entry, rt, ok := acquireRuntime(handle)
	if !ok {
		return jsonErr(errors.New("invalid or closing runtime handle"))
	}
	defer releaseRuntime(entry)
	return fn(rt)
}

func jsonOK(payload any) *C.char {
	b, err := json.Marshal(payload)
	if err != nil {
		return jsonErr(err)
	}
	return C.CString(string(b))
}

func jsonErr(err error) *C.char {
	msg := "unknown error"
	if err != nil {
		msg = err.Error()
	}
	b, _ := json.Marshal(map[string]any{
		"ok":    false,
		"error": msg,
	})
	return C.CString(string(b))
}

//export mdd_free_string
func mdd_free_string(ptr *C.char) {
	if ptr != nil {
		C.free(unsafe.Pointer(ptr))
	}
}

//export mdd_init_runtime
func mdd_init_runtime(cb C.mdd_callbacks_t, dnsServersJSON *C.char) C.int64_t {
	defer func() { _ = recover() }()
	var servers []string
	if dnsServersJSON != nil {
		raw := C.GoString(dnsServersJSON)
		if raw != "" {
			_ = json.Unmarshal([]byte(raw), &servers)
		}
	}
	adapter := &cCallbacksAdapter{cb: cb}
	rt := NewRuntime(adapter, adapter, adapter, adapter.resolveHost, servers)
	id := runtimeSeq.Add(1)
	runtimeMu.Lock()
	runtimes[id] = &runtimeEntry{rt: rt, cb: cb}
	runtimeMu.Unlock()
	return C.int64_t(id)
}

//export mdd_destroy_runtime
func mdd_destroy_runtime(handle C.int64_t) {
	id := int64(handle)
	runtimeMu.Lock()
	entry, ok := runtimes[id]
	if ok && entry != nil && !entry.closing {
		entry.closing = true
		delete(runtimes, id)
	} else {
		entry = nil
	}
	runtimeMu.Unlock()
	if entry != nil {
		// Cancel active runtime operations, drain every in-flight CGO call, and
		// only then free the JNI callback context so callbacks never hit UAF.
		entry.rt.Close()
		entry.wg.Wait()
		C.call_free_ctx(entry.cb)
	}
}

//export mdd_update_dns_servers
func mdd_update_dns_servers(handle C.int64_t, dnsServersJSON *C.char) C.int {
	defer func() { _ = recover() }()
	entry, rt, ok := acquireRuntime(int64(handle))
	if !ok {
		return -1
	}
	defer releaseRuntime(entry)
	var servers []string
	if dnsServersJSON != nil {
		_ = json.Unmarshal([]byte(C.GoString(dnsServersJSON)), &servers)
	}
	rt.UpdateDnsServers(servers)
	return 0
}

//export mdd_sim_read_identity
func mdd_sim_read_identity(handle C.int64_t) *C.char {
	return withAcquiredRuntime(int64(handle), func(rt *Runtime) *C.char {
		id, err := rt.ReadSIMIdentity()
		if err != nil && id.IMSI == "" && !id.PINRequired {
			return jsonErr(err)
		}
		return jsonOK(id)
	})
}

//export mdd_esim_list_profiles
func mdd_esim_list_profiles(handle C.int64_t) *C.char {
	return withAcquiredRuntime(int64(handle), func(rt *Runtime) *C.char {
		inv, err := rt.EsimListProfiles()
		if err != nil {
			return jsonErr(err)
		}
		return jsonOK(inv)
	})
}

//export mdd_esim_set_profile_state
func mdd_esim_set_profile_state(handle C.int64_t, iccid *C.char, enabled C.int) *C.char {
	return withAcquiredRuntime(int64(handle), func(rt *Runtime) *C.char {
		if err := rt.EsimSetProfileState(C.GoString(iccid), enabled != 0); err != nil {
			return jsonErr(err)
		}
		return jsonOK(map[string]any{"ok": true})
	})
}

//export mdd_esim_set_nickname
func mdd_esim_set_nickname(handle C.int64_t, reqJSON *C.char) *C.char {
	return withAcquiredRuntime(int64(handle), func(rt *Runtime) *C.char {
		var req SetNicknameRequest
		if reqJSON != nil {
			if err := json.Unmarshal([]byte(C.GoString(reqJSON)), &req); err != nil {
				return jsonErr(err)
			}
		}
		if err := rt.EsimSetNickname(req); err != nil {
			return jsonErr(err)
		}
		return jsonOK(map[string]any{"ok": true})
	})
}

//export mdd_esim_delete_profile
func mdd_esim_delete_profile(handle C.int64_t, iccid *C.char) *C.char {
	return withAcquiredRuntime(int64(handle), func(rt *Runtime) *C.char {
		res, err := rt.EsimDeleteProfile(C.GoString(iccid))
		if err != nil {
			return jsonErr(err)
		}
		return jsonOK(res)
	})
}

//export mdd_esim_list_notifications
func mdd_esim_list_notifications(handle C.int64_t) *C.char {
	return withAcquiredRuntime(int64(handle), func(rt *Runtime) *C.char {
		items, err := rt.EsimListNotifications()
		if err != nil {
			return jsonErr(err)
		}
		return jsonOK(map[string]any{"ok": true, "notifications": items})
	})
}

//export mdd_esim_replay_notification
func mdd_esim_replay_notification(handle C.int64_t, reqJSON *C.char) *C.char {
	return withAcquiredRuntime(int64(handle), func(rt *Runtime) *C.char {
		var req ReplayNotificationRequest
		if err := json.Unmarshal([]byte(C.GoString(reqJSON)), &req); err != nil {
			return jsonErr(err)
		}
		res, err := rt.EsimReplayNotification(req)
		if err != nil {
			return jsonErr(err)
		}
		return jsonOK(res)
	})
}

//export mdd_esim_remove_notification
func mdd_esim_remove_notification(handle C.int64_t, seq C.int64_t) *C.char {
	return withAcquiredRuntime(int64(handle), func(rt *Runtime) *C.char {
		if err := rt.EsimRemoveNotification(int64(seq)); err != nil {
			return jsonErr(err)
		}
		return jsonOK(map[string]any{"ok": true})
	})
}

//export mdd_esim_download_profile
func mdd_esim_download_profile(handle C.int64_t, reqJSON *C.char) *C.char {
	return withAcquiredRuntime(int64(handle), func(rt *Runtime) *C.char {
		var req DownloadProfileRequest
		if err := json.Unmarshal([]byte(C.GoString(reqJSON)), &req); err != nil {
			return jsonErr(err)
		}
		res, err := rt.EsimDownloadProfile(req)
		if err != nil {
			info := ClassifyDownloadError(err)
			return jsonOK(map[string]any{
				"ok":               false,
				"error":            info.Message,
				"error_code":       info.Code,
				"details":          info.Details,
				"bpp_command_id":   info.BPPCommandID,
				"bpp_error_reason": info.BPPErrorReason,
			})
		}
		return jsonOK(res)
	})
}

//export mdd_vowifi_resolve_carrier_compat
func mdd_vowifi_resolve_carrier_compat(cfgJSON *C.char) *C.char {
	var cfg VoWiFiRegisterConfig
	if cfgJSON != nil {
		if raw := C.GoString(cfgJSON); raw != "" {
			if err := json.Unmarshal([]byte(raw), &cfg); err != nil {
				return jsonErr(err)
			}
		}
	}
	res := ResolveVoWiFiCarrierCompat(cfg)
	return jsonOK(map[string]any{
		"ok":                  true,
		"profile_name":        res.ProfileName,
		"score":               res.Score,
		"access_network_info": res.AccessNetworkInfo,
		"access_type":         res.AccessType,
		"user_equals_phone":   res.UserEqualsPhone,
		"ims_apn":             res.IMSAPN,
		"pdn_family":          res.PDNFamily,
		"sip_network":         res.SIPNetwork,
		"codec":               res.Codec,
		"user_agent":          res.UserAgent,
		"visited_network_id":  res.VisitedNetworkID,
	})
}

//export mdd_proxy_test
func mdd_proxy_test(handle C.int64_t, reqJSON *C.char) *C.char {
	defer func() { _ = recover() }()
	var req struct {
		Profile    clientproxy.Profile `json:"profile"`
		CheckExit  bool                `json:"check_exit"`
		DnsServers []string            `json:"dns_servers,omitempty"`
	}
	if reqJSON != nil {
		if raw := C.GoString(reqJSON); raw != "" {
			if err := json.Unmarshal([]byte(raw), &req); err != nil {
				return jsonErr(err)
			}
		}
	}
	return jsonOK(proxyTestWithHandle(int64(handle), req.Profile, req.CheckExit, req.DnsServers))
}

//export mdd_proxy_pool_op
func mdd_proxy_pool_op(reqJSON *C.char) *C.char {
	defer func() { _ = recover() }()
	var raw []byte
	if reqJSON != nil {
		raw = []byte(C.GoString(reqJSON))
	}
	return jsonOK(ProxyPoolOpStandalone(raw))
}

//export mdd_notify_deliver
func mdd_notify_deliver(reqJSON *C.char) *C.char {
	defer func() { _ = recover() }()
	var req clientnotify.DeliverRequest
	if reqJSON != nil {
		if raw := C.GoString(reqJSON); raw != "" {
			if err := json.Unmarshal([]byte(raw), &req); err != nil {
				return jsonOK(clientnotify.DeliverResult{
					OK:      false,
					Channel: req.Channel,
					Code:    "invalid_request_json",
					Error:   err.Error(),
				})
			}
		}
	}
	return jsonOK(DeliverNotificationStandalone(req))
}

//export mdd_clientcore_vowifi_reduce
func mdd_clientcore_vowifi_reduce(reqJSON *C.char) *C.char {
	defer func() { _ = recover() }()
	var raw []byte
	if reqJSON != nil {
		raw = []byte(C.GoString(reqJSON))
	}
	return jsonOK(ClientCoreVoWiFiReduce(raw))
}

//export mdd_clientcore_call_reduce
func mdd_clientcore_call_reduce(reqJSON *C.char) *C.char {
	defer func() { _ = recover() }()
	var raw []byte
	if reqJSON != nil {
		raw = []byte(C.GoString(reqJSON))
	}
	return jsonOK(ClientCoreCallReduce(raw))
}

//export mdd_clientcore_messaging_op
func mdd_clientcore_messaging_op(reqJSON *C.char) *C.char {
	defer func() { _ = recover() }()
	var raw []byte
	if reqJSON != nil {
		raw = []byte(C.GoString(reqJSON))
	}
	return jsonOK(ClientCoreMessagingOp(raw))
}

//export mdd_vowifi_register
func mdd_vowifi_register(handle C.int64_t, cfgJSON *C.char) *C.char {
	return withAcquiredRuntime(int64(handle), func(rt *Runtime) *C.char {
		var cfg VoWiFiRegisterConfig
		if cfgJSON != nil {
			if raw := C.GoString(cfgJSON); raw != "" {
				if err := json.Unmarshal([]byte(raw), &cfg); err != nil {
					return jsonErr(err)
				}
			}
		}
		return jsonOK(rt.VoWiFiRegisterResponse(cfg))
	})
}

//export mdd_vowifi_unregister
func mdd_vowifi_unregister(handle C.int64_t) *C.char {
	return withAcquiredRuntime(int64(handle), func(rt *Runtime) *C.char {
		if err := rt.VoWiFiUnregister(); err != nil {
			return jsonErr(err)
		}
		return jsonOK(map[string]any{"ok": true})
	})
}

//export mdd_vowifi_status
func mdd_vowifi_status(handle C.int64_t) *C.char {
	return withAcquiredRuntime(int64(handle), func(rt *Runtime) *C.char {
		return jsonOK(rt.VoWiFiStatus())
	})
}

//export mdd_vowifi_dial
func mdd_vowifi_dial(handle C.int64_t, callID *C.char, callee *C.char) *C.char {
	return withAcquiredRuntime(int64(handle), func(rt *Runtime) *C.char {
		return jsonOK(rt.VoWiFiDialResponse(C.GoString(callID), C.GoString(callee)))
	})
}

//export mdd_vowifi_answer
func mdd_vowifi_answer(handle C.int64_t, callID *C.char) *C.char {
	return withAcquiredRuntime(int64(handle), func(rt *Runtime) *C.char {
		return jsonOK(rt.VoWiFiAnswerResponse(C.GoString(callID)))
	})
}

//export mdd_vowifi_reject
func mdd_vowifi_reject(handle C.int64_t, callID *C.char) *C.char {
	return withAcquiredRuntime(int64(handle), func(rt *Runtime) *C.char {
		if err := rt.VoWiFiReject(C.GoString(callID)); err != nil {
			return jsonErr(err)
		}
		return jsonOK(map[string]any{"ok": true})
	})
}

//export mdd_vowifi_hangup
func mdd_vowifi_hangup(handle C.int64_t, callID *C.char) *C.char {
	return withAcquiredRuntime(int64(handle), func(rt *Runtime) *C.char {
		return jsonOK(rt.VoWiFiHangupResponse(C.GoString(callID)))
	})
}

//export mdd_vowifi_send_dtmf
func mdd_vowifi_send_dtmf(handle C.int64_t, callID *C.char, signal *C.char, durationMS C.int) *C.char {
	return withAcquiredRuntime(int64(handle), func(rt *Runtime) *C.char {
		if err := rt.VoWiFiSendDTMF(C.GoString(callID), C.GoString(signal), int(durationMS)); err != nil {
			return jsonErr(err)
		}
		return jsonOK(map[string]any{"ok": true})
	})
}

//export mdd_vowifi_send_sms
func mdd_vowifi_send_sms(handle C.int64_t, messageID *C.char, recipient *C.char, body *C.char) *C.char {
	return withAcquiredRuntime(int64(handle), func(rt *Runtime) *C.char {
		return jsonOK(rt.VoWiFiSendSMSResponse(C.GoString(messageID), C.GoString(recipient), C.GoString(body)))
	})
}

//export mdd_push_uplink_pcm
func mdd_push_uplink_pcm(handle C.int64_t, sampleRate C.int, pcm *C.uint8_t, pcmLen C.int) C.int {
	defer func() { _ = recover() }()
	if pcm == nil || pcmLen < 0 {
		return -1
	}
	entry, rt, ok := acquireRuntime(int64(handle))
	if !ok {
		return -1
	}
	defer releaseRuntime(entry)
	var buf []byte
	if pcmLen > 0 {
		buf = unsafe.Slice((*byte)(unsafe.Pointer(pcm)), int(pcmLen))
	}
	if err := rt.PushUplinkPCM(int(sampleRate), buf); err != nil {
		return -2
	}
	return 0
}

type cWebRTCCallbacksAdapter struct {
	cb C.mdd_webrtc_callbacks_t
}

func (a *cWebRTCCallbacksAdapter) OnDownlinkPCM(pcm []byte) {
	if len(pcm) == 0 {
		return
	}
	C.call_webrtc_audio_pcm(a.cb, (*C.uint8_t)(unsafe.Pointer(&pcm[0])), C.int(len(pcm)))
}

func (a *cWebRTCCallbacksAdapter) OnEvent(eventJSON string) {
	cStr := C.CString(eventJSON)
	defer C.free(unsafe.Pointer(cStr))
	C.call_webrtc_on_event(a.cb, cStr)
}

func (a *cWebRTCCallbacksAdapter) resolveHost(host string) ([]string, error) {
	cHost := C.CString(host)
	defer C.free(unsafe.Pointer(cHost))
	var ipsOut *C.char
	rc := C.call_webrtc_dns_resolve(a.cb, cHost, &ipsOut)
	if ipsOut == nil {
		if rc != 0 {
			return nil, errors.New("WebRTC DNS callback failed")
		}
		return nil, nil
	}
	raw := C.GoString(ipsOut)
	C.free(unsafe.Pointer(ipsOut))
	if rc != 0 {
		return nil, errors.New(raw)
	}
	var ips []string
	if err := json.Unmarshal([]byte(raw), &ips); err != nil {
		return nil, err
	}
	return ips, nil
}

func (a *cWebRTCCallbacksAdapter) bindSocket(fd uintptr) error {
	if a.cb.socket_bind == nil {
		return nil
	}
	if rc := C.call_webrtc_socket_bind(a.cb, C.int(fd)); rc != 0 {
		return fmt.Errorf("android socket network bind failed (rc=%d)", int(rc))
	}
	return nil
}

type webrtcEntry struct {
	sess    *WebRTCSession
	cb      C.mdd_webrtc_callbacks_t
	closing bool
	wg      sync.WaitGroup
}

var (
	webrtcSeq      atomic.Int64
	webrtcMu       sync.Mutex
	webrtcSessions = make(map[int64]*webrtcEntry)
)

func acquireWebRTC(handle int64) (*webrtcEntry, *WebRTCSession, bool) {
	webrtcMu.Lock()
	defer webrtcMu.Unlock()
	entry, ok := webrtcSessions[handle]
	if !ok || entry == nil || entry.closing || entry.sess == nil {
		return nil, nil, false
	}
	entry.wg.Add(1)
	return entry, entry.sess, true
}

func releaseWebRTC(entry *webrtcEntry) {
	if entry != nil {
		entry.wg.Done()
	}
}

func withAcquiredWebRTC(handle int64, fn func(*WebRTCSession) *C.char) (out *C.char) {
	defer func() {
		if r := recover(); r != nil {
			out = jsonErr(fmt.Errorf("native webrtc panic: %v", r))
		}
	}()
	entry, sess, ok := acquireWebRTC(handle)
	if !ok {
		return jsonErr(errors.New("invalid or closing webrtc handle"))
	}
	defer releaseWebRTC(entry)
	return fn(sess)
}

//export mdd_webrtc_create
func mdd_webrtc_create(cb C.mdd_webrtc_callbacks_t, cfgJSON *C.char) C.int64_t {
	defer func() { _ = recover() }()
	var cfg WebRTCSessionConfig
	if cfgJSON != nil {
		if raw := C.GoString(cfgJSON); raw != "" {
			if err := json.Unmarshal([]byte(raw), &cfg); err != nil {
				C.call_webrtc_free_ctx(cb)
				return -1
			}
		}
	}
	var boundRT *Runtime
	if cfg.BoundRuntimeHandle > 0 {
		runtimeMu.Lock()
		if entry := runtimes[cfg.BoundRuntimeHandle]; entry != nil && !entry.closing {
			boundRT = entry.rt
		}
		runtimeMu.Unlock()
		if boundRT == nil {
			C.call_webrtc_free_ctx(cb)
			return -2
		}
	}
	adapter := &cWebRTCCallbacksAdapter{cb: cb}
	var dnsFn DnsResolveFunc
	if cb.dns_resolve != nil {
		dnsFn = adapter.resolveHost
	}
	var bindFn WebRTCSocketBindFunc
	if cb.socket_bind != nil {
		bindFn = adapter.bindSocket
	}
	sess, err := NewWebRTCSession(cfg, adapter, adapter, dnsFn, bindFn, boundRT)
	if err != nil {
		C.call_webrtc_free_ctx(cb)
		return -3
	}
	id := webrtcSeq.Add(1)
	webrtcMu.Lock()
	webrtcSessions[id] = &webrtcEntry{sess: sess, cb: cb}
	webrtcMu.Unlock()
	return C.int64_t(id)
}

//export mdd_webrtc_destroy
func mdd_webrtc_destroy(handle C.int64_t) {
	id := int64(handle)
	webrtcMu.Lock()
	entry, ok := webrtcSessions[id]
	if ok && entry != nil && !entry.closing {
		entry.closing = true
		delete(webrtcSessions, id)
	} else {
		entry = nil
	}
	webrtcMu.Unlock()
	if entry != nil {
		entry.sess.Close()
		entry.wg.Wait()
		C.call_webrtc_free_ctx(entry.cb)
	}
}

//export mdd_webrtc_create_offer
func mdd_webrtc_create_offer(handle C.int64_t) *C.char {
	return withAcquiredWebRTC(int64(handle), func(sess *WebRTCSession) *C.char {
		res, err := sess.CreateOffer()
		if err != nil {
			return jsonErr(err)
		}
		return jsonOK(res)
	})
}

//export mdd_webrtc_restart_ice
func mdd_webrtc_restart_ice(handle C.int64_t) *C.char {
	return withAcquiredWebRTC(int64(handle), func(sess *WebRTCSession) *C.char {
		res, err := sess.RestartICE()
		if err != nil {
			return jsonErr(err)
		}
		return jsonOK(res)
	})
}

//export mdd_webrtc_accept_offer
func mdd_webrtc_accept_offer(handle C.int64_t, offerSDP *C.char) *C.char {
	return withAcquiredWebRTC(int64(handle), func(sess *WebRTCSession) *C.char {
		res, err := sess.AcceptOfferAndCreateAnswer(C.GoString(offerSDP))
		if err != nil {
			return jsonErr(err)
		}
		return jsonOK(res)
	})
}

//export mdd_webrtc_accept_answer
func mdd_webrtc_accept_answer(handle C.int64_t, answerSDP *C.char) *C.char {
	return withAcquiredWebRTC(int64(handle), func(sess *WebRTCSession) *C.char {
		if err := sess.AcceptAnswer(C.GoString(answerSDP)); err != nil {
			return jsonErr(err)
		}
		return jsonOK(map[string]any{"ok": true})
	})
}

//export mdd_webrtc_add_candidate
func mdd_webrtc_add_candidate(handle C.int64_t, candJSON *C.char) *C.char {
	return withAcquiredWebRTC(int64(handle), func(sess *WebRTCSession) *C.char {
		var cand webrtcendpoint.CandidateEnvelope
		if candJSON != nil {
			if err := json.Unmarshal([]byte(C.GoString(candJSON)), &cand); err != nil {
				return jsonErr(err)
			}
		}
		if err := sess.AddRemoteCandidate(cand); err != nil {
			return jsonErr(err)
		}
		return jsonOK(map[string]any{"ok": true})
	})
}

//export mdd_webrtc_run_preflight
func mdd_webrtc_run_preflight(handle C.int64_t, challenge *C.char, timeoutMS C.int) *C.char {
	return withAcquiredWebRTC(int64(handle), func(sess *WebRTCSession) *C.char {
		return jsonOK(sess.RunPreflight(C.GoString(challenge), int(timeoutMS)))
	})
}

//export mdd_webrtc_promote_live
func mdd_webrtc_promote_live(handle C.int64_t) *C.char {
	return withAcquiredWebRTC(int64(handle), func(sess *WebRTCSession) *C.char {
		if err := sess.PromoteToLiveCall(); err != nil {
			return jsonErr(err)
		}
		return jsonOK(map[string]any{"ok": true})
	})
}

//export mdd_webrtc_push_uplink_pcm
func mdd_webrtc_push_uplink_pcm(handle C.int64_t, pcm *C.uint8_t, pcmLen C.int) C.int {
	defer func() { _ = recover() }()
	if pcm == nil || pcmLen <= 0 {
		return -1
	}
	entry, sess, ok := acquireWebRTC(int64(handle))
	if !ok {
		return -1
	}
	defer releaseWebRTC(entry)
	buf := unsafe.Slice((*byte)(unsafe.Pointer(pcm)), int(pcmLen))
	if err := sess.PushUplinkPCM(buf); err != nil {
		return -2
	}
	return 0
}

func main() {}
