package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/lovitus/mdd-sim-gateway/go-runtime/clientnotify"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/clientproxy"
	"github.com/lovitus/mdd-sim-gateway/providers/vowifi-go/mobilevowifi"
)

type EventSink interface {
	OnEvent(eventJSON string)
}

type AudioSink interface {
	OnAudioFormat(sampleRate int, channels int)
	OnDownlinkPCM(pcm []byte)
}

type VoWiFiRegisterConfig struct {
	AttemptID         int64                `json:"attempt_id,omitempty"`
	LineID            string               `json:"line_id,omitempty"`
	DeviceID          string               `json:"device_id,omitempty"`
	CardID            string               `json:"card_id,omitempty"`
	ICCID             string               `json:"iccid,omitempty"`
	IMSI              string               `json:"imsi,omitempty"`
	MCC               string               `json:"mcc,omitempty"`
	MNC               string               `json:"mnc,omitempty"`
	HPLMN             string               `json:"hplmn,omitempty"`
	EFSPN             string               `json:"ef_spn,omitempty"`
	EFGID1            string               `json:"ef_gid1,omitempty"`
	EFGID2            string               `json:"ef_gid2,omitempty"`
	IMEI              string               `json:"imei,omitempty"`
	SMSC              string               `json:"smsc,omitempty"`
	EPDGAddress       string               `json:"epdg_address,omitempty"`
	PCSCF             []string             `json:"pcscf,omitempty"`
	IMSAPN            string               `json:"ims_apn,omitempty"`
	IDRMode           string               `json:"idr_mode,omitempty"`
	PDNFamily         string               `json:"pdn_family,omitempty"`
	IMPI              string               `json:"impi,omitempty"`
	IMPU              string               `json:"impu,omitempty"`
	IMSDomain         string               `json:"ims_domain,omitempty"`
	AKAAppPreference  string               `json:"aka_app_preference,omitempty"`
	UserAgent         string               `json:"user_agent,omitempty"`
	AccessNetworkInfo string               `json:"access_network_info,omitempty"`
	VisitedNetworkID  string               `json:"visited_network_id,omitempty"`
	AccessType        string               `json:"access_type,omitempty"`
	UserEqualsPhone   bool                 `json:"user_equals_phone,omitempty"`
	SIPNetwork        string               `json:"sip_network,omitempty"`
	Codec             string               `json:"codec,omitempty"`
	MTU               int                  `json:"mtu,omitempty"`
	MediaBufferMS     int                  `json:"media_buffer_ms,omitempty"`
	DnsServers        []string             `json:"dns_servers,omitempty"`
	ProxyURL          string               `json:"proxy_url,omitempty"`
	ProxyProfile      *clientproxy.Profile `json:"proxy_profile,omitempty"`
}

type Runtime struct {
	apdu   ApduTransport
	audio  AudioSink
	events EventSink
	dns    *DnsBridge

	ctx    context.Context
	cancel context.CancelFunc

	apduMu          sync.Mutex
	regMu           sync.Mutex
	mu              sync.Mutex
	hostedAudioMu   sync.RWMutex
	hostedAudio     AudioSink
	vowifi          *mobilevowifi.Client
	lastSimID       *SIMIdentity
	activeAttemptID int64
	attemptSeq      int64
	activeRegCancel context.CancelFunc
	closed          bool
}

type taggedEvent struct {
	mobilevowifi.Event
	AttemptID int64 `json:"attempt_id,omitempty"`
}

func NewRuntime(apdu ApduTransport, audio AudioSink, events EventSink, dnsFn DnsResolveFunc, dnsServers []string) *Runtime {
	dns := NewDnsBridge(dnsFn, dnsServers)
	ctx, cancel := context.WithCancel(context.Background())
	return &Runtime{
		apdu:   apdu,
		audio:  audio,
		events: events,
		dns:    dns,
		ctx:    ctx,
		cancel: cancel,
	}
}

func (r *Runtime) opCtx(timeout time.Duration) (context.Context, context.CancelFunc) {
	base := r.ctx
	if base == nil {
		base = context.Background()
	}
	if timeout <= 0 {
		return context.WithCancel(base)
	}
	return context.WithTimeout(base, timeout)
}

func (r *Runtime) Close() {
	if r == nil {
		return
	}
	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		return
	}
	r.closed = true
	r.activeAttemptID = -1
	cancel := r.cancel
	regCancel := r.activeRegCancel
	r.activeRegCancel = nil
	dns := r.dns
	r.mu.Unlock()
	if dns != nil {
		dns.Close()
	}
	if regCancel != nil {
		regCancel()
	}
	if cancel != nil {
		cancel()
	}
	r.regMu.Lock()
	defer r.regMu.Unlock()
	r.mu.Lock()
	client := r.vowifi
	r.vowifi = nil
	r.mu.Unlock()
	if client != nil {
		ctx, teardownCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer teardownCancel()
		_ = client.Unregister(ctx)
	}
}

func (r *Runtime) NextAttemptID() int64 {
	if r == nil {
		return 1
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.attemptSeq++
	return r.attemptSeq
}

func (r *Runtime) UpdateDnsServers(servers []string) {
	if r != nil && r.dns != nil {
		r.dns.SetServers(servers)
	}
}

func (r *Runtime) emitEvent(kind, payloadJSON string) {
	if r != nil && r.events != nil {
		if payloadJSON == "" {
			payloadJSON = fmt.Sprintf(`{"kind":%q}`, kind)
		}
		r.events.OnEvent(payloadJSON)
	}
}

func (r *Runtime) lockedApdu() ApduTransport {
	return &synchronizedApdu{mu: &r.apduMu, inner: r.apdu}
}

type synchronizedApdu struct {
	mu    *sync.Mutex
	inner ApduTransport
}

func (s *synchronizedApdu) Transmit(command []byte) ([]byte, error) {
	if s.inner == nil {
		return nil, errors.New("APDU transport unavailable")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.inner.Transmit(command)
}

func (r *Runtime) ReadSIMIdentity() (SIMIdentity, error) {
	simID, err := ReadSIMIdentity(r.lockedApdu())
	if err == nil && r != nil {
		cp := simID
		cp.IMPU = append([]string(nil), simID.IMPU...)
		r.mu.Lock()
		r.lastSimID = &cp
		r.mu.Unlock()
	}
	return simID, err
}

func (r *Runtime) cachedSIMIdentity() *SIMIdentity {
	if r == nil {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.lastSimID == nil {
		return nil
	}
	cp := *r.lastSimID
	cp.IMPU = append([]string(nil), r.lastSimID.IMPU...)
	return &cp
}

func (r *Runtime) EsimListProfiles() (*EsimInventory, error) {
	return ListEsimProfiles(r.lockedApdu())
}

func (r *Runtime) EsimSetProfileState(iccid string, enabled bool) error {
	return SetEsimProfileState(r.lockedApdu(), iccid, enabled)
}

func (r *Runtime) EsimSetNickname(req SetNicknameRequest) error {
	return SetEsimProfileNickname(r.lockedApdu(), req)
}

func (r *Runtime) EsimDeleteProfile(iccid string) (*EsimDeleteResult, error) {
	return DeleteEsimProfile(r.lockedApdu(), iccid)
}

func (r *Runtime) EsimListNotifications() ([]EsimNotification, error) {
	return ListEsimNotifications(r.lockedApdu())
}

func (r *Runtime) EsimReplayNotification(req ReplayNotificationRequest) (*ReplayNotificationResult, error) {
	ctx, cancel := r.opCtx(60 * time.Second)
	defer cancel()
	return ReplayEsimNotification(ctx, r.lockedApdu(), r.dns, req)
}

func (r *Runtime) EsimRemoveNotification(seq int64) error {
	return RemoveEsimNotification(r.lockedApdu(), seq)
}

func (r *Runtime) EsimDownloadProfile(req DownloadProfileRequest) (*DownloadProfileResult, error) {
	ctx, cancel := r.opCtx(120 * time.Second)
	defer cancel()
	return DownloadEsimProfile(ctx, r.lockedApdu(), r.dns, req, func(stage string) {
		raw, _ := json.Marshal(map[string]string{
			"kind":  "esim_download_progress",
			"stage": stage,
		})
		r.emitEvent("esim_download_progress", string(raw))
	})
}

func (r *Runtime) VoWiFiRegister(cfg VoWiFiRegisterConfig) (mobilevowifi.Status, error) {
	_, status, err := r.voWiFiRegisterWithID(cfg)
	return status, err
}

func (r *Runtime) voWiFiRegisterWithID(cfg VoWiFiRegisterConfig) (int64, mobilevowifi.Status, error) {
	if r == nil {
		return cfg.AttemptID, mobilevowifi.Status{State: "stopped", Code: "runtime_closed"}, errors.New("runtime unavailable")
	}

	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		return cfg.AttemptID, mobilevowifi.Status{State: "stopped", Code: "runtime_closed"}, errors.New("runtime closed")
	}
	attemptID := cfg.AttemptID
	if attemptID <= 0 {
		r.attemptSeq++
		attemptID = r.attemptSeq
	} else if attemptID <= r.attemptSeq {
		r.mu.Unlock()
		return attemptID, mobilevowifi.Status{State: "stopped", Code: "superseded"}, errors.New("stale or duplicate registration attempt_id")
	} else {
		r.attemptSeq = attemptID
	}
	r.activeAttemptID = attemptID
	prevCancel := r.activeRegCancel
	baseCtx := r.ctx
	if baseCtx == nil {
		baseCtx = context.Background()
	}
	regCtx, regCancel := context.WithCancel(baseCtx)
	r.activeRegCancel = regCancel
	r.mu.Unlock()

	if prevCancel != nil {
		prevCancel()
	}
	defer func() {
		regCancel()
		r.mu.Lock()
		if r.activeAttemptID == attemptID {
			r.activeRegCancel = nil
		}
		r.mu.Unlock()
	}()

	r.regMu.Lock()
	defer r.regMu.Unlock()

	isSuperseded := func() bool {
		r.mu.Lock()
		defer r.mu.Unlock()
		return r.closed || r.activeAttemptID != attemptID
	}
	if isSuperseded() {
		return attemptID, mobilevowifi.Status{State: "stopped", Code: "superseded"}, errors.New("registration attempt superseded")
	}

	if len(cfg.DnsServers) > 0 {
		r.UpdateDnsServers(cfg.DnsServers)
	}
	// If offline SIM identity was not pre-supplied (or EF IMS defaults like IMPI/IMSDomain are absent),
	// extract EF_IMSI, EF_AD, EF_MSISDN, EF_SPN, EF_GID1, EF_GID2, EF_UST/EF_IST/ISIM via APDU.
	needEFRead := strings.TrimSpace(cfg.IMSI) == "" || strings.TrimSpace(cfg.MCC) == "" || strings.TrimSpace(cfg.MNC) == ""
	if needEFRead {
		if _, err := r.ReadSIMIdentity(); err != nil {
			return attemptID, mobilevowifi.Status{
				State:         "failed",
				FailedLayer:   "sim",
				Code:          "sim_read_failed",
				FailureDetail: err.Error(),
			}, fmt.Errorf("read local SIM EF identity: %w", err)
		}
	}
	if isSuperseded() {
		return attemptID, mobilevowifi.Status{State: "stopped", Code: "superseded"}, errors.New("registration attempt superseded")
	}
	if simID := r.cachedSIMIdentity(); simID != nil {
		reqICCID := strings.TrimSpace(cfg.ICCID)
		reqIMSI := strings.TrimSpace(cfg.IMSI)
		iccidMismatch := reqICCID != "" && simID.ICCID != "" && reqICCID != simID.ICCID
		imsiMismatch := reqIMSI != "" && simID.IMSI != "" && reqIMSI != simID.IMSI
		if iccidMismatch || imsiMismatch {
			return attemptID, mobilevowifi.Status{
				State:         "failed",
				FailedLayer:   "sim",
				Code:          "sim_identity_mismatch",
				FailureDetail: "SIM card identity changed between observation and registration",
			}, errors.New("SIM card identity mismatch between observation and registration")
		}
		if cfg.IMSI == "" {
			cfg.IMSI = simID.IMSI
		}
		if cfg.MCC == "" {
			cfg.MCC = simID.MCC
		}
		if cfg.MNC == "" {
			cfg.MNC = simID.MNC
		}
		if cfg.HPLMN == "" && simID.MCC != "" && simID.MNC != "" {
			cfg.HPLMN = simID.MCC + simID.MNC
		}
		if cfg.ICCID == "" {
			cfg.ICCID = simID.ICCID
		}
		if cfg.CardID == "" {
			cfg.CardID = simID.ICCID
		}
		if cfg.SMSC == "" && simID.SMSC != "" {
			cfg.SMSC = simID.SMSC
		}
		if cfg.EFSPN == "" {
			cfg.EFSPN = simID.SPN
		}
		if cfg.EFGID1 == "" {
			cfg.EFGID1 = simID.GID1
		}
		if cfg.EFGID2 == "" {
			cfg.EFGID2 = simID.GID2
		}
		if cfg.EPDGAddress == "" {
			cfg.EPDGAddress = simID.EPDGFQDN
		}
		if cfg.AccessNetworkInfo == "" {
			cfg.AccessNetworkInfo = simID.PANI
		}
		if cfg.AccessType == "" {
			cfg.AccessType = simID.AccessType
		}
		if cfg.IMPI == "" && simID.IMPI != "" {
			cfg.IMPI = simID.IMPI
		}
		if cfg.IMSDomain == "" && simID.IMSDomain != "" {
			cfg.IMSDomain = simID.IMSDomain
		}
		if cfg.IMPU == "" && len(simID.IMPU) > 0 {
			cfg.IMPU = simID.IMPU[0]
		}
	}

	clientCfg := toMobileConfigWithAttempt(cfg, r, attemptID)

	client, err := mobilevowifi.NewClient(clientCfg)
	if err != nil {
		return attemptID, mobilevowifi.Status{
			State:         "failed",
			FailedLayer:   "sim",
			Code:          "invalid_config",
			FailureDetail: err.Error(),
		}, err
	}

	r.mu.Lock()
	if r.closed || r.activeAttemptID != attemptID {
		r.mu.Unlock()
		return attemptID, mobilevowifi.Status{State: "stopped", Code: "superseded"}, errors.New("registration attempt superseded")
	}
	old := r.vowifi
	r.vowifi = nil
	r.mu.Unlock()

	if old != nil {
		client.CarryRetryStateFrom(old)
		oldCtx, oldCancel := context.WithTimeout(context.Background(), 5*time.Second)
		_ = old.Unregister(oldCtx)
		oldCancel()
	}

	r.mu.Lock()
	if r.closed || r.activeAttemptID != attemptID {
		r.mu.Unlock()
		return attemptID, mobilevowifi.Status{State: "stopped", Code: "superseded"}, errors.New("registration attempt superseded")
	}
	r.vowifi = client
	r.mu.Unlock()

	opCtx, opCancel := context.WithTimeout(regCtx, 45*time.Second)
	defer opCancel()
	regErr := client.Register(opCtx)

	r.mu.Lock()
	superseded := r.closed || r.activeAttemptID != attemptID
	if superseded && r.vowifi == client {
		r.vowifi = nil
	}
	r.mu.Unlock()

	if superseded {
		tdCtx, tdCancel := context.WithTimeout(context.Background(), 5*time.Second)
		_ = client.Unregister(tdCtx)
		tdCancel()
		return attemptID, mobilevowifi.Status{State: "stopped", Code: "superseded"}, errors.New("registration attempt superseded")
	}
	return attemptID, client.Status(), regErr
}

func (r *Runtime) VoWiFiRegisterResponse(cfg VoWiFiRegisterConfig) map[string]any {
	admittedID, status, err := r.voWiFiRegisterWithID(cfg)
	if err != nil {
		sipCode := 0
		var regErr *mobilevowifi.RegistrationError
		if errors.As(err, &regErr) && regErr != nil {
			if status.FailedLayer == "" && regErr.Layer != "" {
				status.FailedLayer = regErr.Layer
			}
			if (status.Code == "" || status.Code == "stopped") && regErr.Code != "" {
				status.Code = regErr.Code
			}
			if status.RetryAfterMS <= 0 && regErr.RetryAfterMS > 0 {
				status.RetryAfterMS = regErr.RetryAfterMS
			}
			if !status.PermanentFailure && regErr.Permanent {
				status.PermanentFailure = true
			}
			sipCode = regErr.StatusCode
		}
		resp := map[string]any{
			"ok":         false,
			"error":      err.Error(),
			"status":     status,
			"attempt_id": admittedID,
		}
		if sipCode > 0 {
			resp["sip_code"] = sipCode
		}
		return resp
	}
	return map[string]any{
		"ok":         true,
		"status":     status,
		"attempt_id": admittedID,
	}
}

func (r *Runtime) VoWiFiUnregister() error {
	if r == nil {
		return nil
	}
	r.mu.Lock()
	r.attemptSeq++
	r.activeAttemptID = r.attemptSeq
	regCancel := r.activeRegCancel
	r.activeRegCancel = nil
	r.mu.Unlock()
	if regCancel != nil {
		regCancel()
	}

	r.regMu.Lock()
	defer r.regMu.Unlock()
	r.mu.Lock()
	client := r.vowifi
	r.vowifi = nil
	r.mu.Unlock()
	if client == nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	return client.Unregister(ctx)
}

func (r *Runtime) VoWiFiStatus() mobilevowifi.Status {
	r.mu.Lock()
	client := r.vowifi
	r.mu.Unlock()
	if client == nil {
		return mobilevowifi.Status{State: "stopped", Code: "stopped"}
	}
	return client.Status()
}

func (r *Runtime) getVoWiFi() (*mobilevowifi.Client, error) {
	if r == nil {
		return nil, mobilevowifi.ErrNotRegistered
	}
	r.mu.Lock()
	client := r.vowifi
	r.mu.Unlock()
	if client == nil {
		return nil, mobilevowifi.ErrNotRegistered
	}
	return client, nil
}

func (r *Runtime) VoWiFiDialWithOutcome(callID, callee string) (mobilevowifi.DialResult, error) {
	cleanID := strings.TrimSpace(callID)
	client, err := r.getVoWiFi()
	if err != nil {
		return mobilevowifi.DialResult{
			CallID:  cleanID,
			Outcome: mobilevowifi.DialOutcomeLocalPrecheckFailed,
			Reason:  err.Error(),
		}, err
	}
	ctx, cancel := r.opCtx(30 * time.Second)
	defer cancel()
	return client.DialWithOutcome(ctx, callID, callee)
}

func (r *Runtime) VoWiFiDial(callID, callee string) (string, error) {
	res, err := r.VoWiFiDialWithOutcome(callID, callee)
	if err != nil {
		return "", err
	}
	return res.CallID, nil
}

func (r *Runtime) VoWiFiDialResponse(callID, callee string) map[string]any {
	res, err := r.VoWiFiDialWithOutcome(callID, callee)
	id := strings.TrimSpace(res.CallID)
	if id == "" {
		id = strings.TrimSpace(callID)
		res.CallID = id
	}
	if err != nil {
		return map[string]any{
			"ok":      false,
			"call_id": id,
			"error":   err.Error(),
			"outcome": res,
		}
	}
	return map[string]any{
		"ok":      true,
		"call_id": id,
		"outcome": res,
	}
}

func (r *Runtime) VoWiFiAnswerWithOutcome(callID string) (mobilevowifi.AnswerOutcome, error) {
	cleanID := strings.TrimSpace(callID)
	if cleanID == "" {
		return mobilevowifi.AnswerOutcome{Outcome: "pre_answer_failed"}, errors.New("call_id is required")
	}
	client, err := r.getVoWiFi()
	if err != nil {
		return mobilevowifi.AnswerOutcome{CallID: cleanID, Outcome: "pre_answer_failed"}, err
	}
	ctx, cancel := r.opCtx(15 * time.Second)
	defer cancel()
	out, ansErr := client.AnswerWithOutcome(ctx, cleanID)
	if strings.TrimSpace(out.CallID) == "" {
		out.CallID = cleanID
	}
	if strings.TrimSpace(out.Outcome) == "" {
		if ansErr != nil {
			out.Outcome = "pre_answer_failed"
		} else {
			out.Outcome = "accepted"
		}
	}
	return out, ansErr
}

func (r *Runtime) VoWiFiAnswer(callID string) error {
	_, err := r.VoWiFiAnswerWithOutcome(callID)
	return err
}

func (r *Runtime) VoWiFiAnswerResponse(callID string) map[string]any {
	out, err := r.VoWiFiAnswerWithOutcome(callID)
	id := strings.TrimSpace(out.CallID)
	if id == "" {
		id = strings.TrimSpace(callID)
		out.CallID = id
	}
	if err != nil {
		return map[string]any{
			"ok":      false,
			"call_id": id,
			"error":   err.Error(),
			"outcome": out,
		}
	}
	return map[string]any{
		"ok":      true,
		"call_id": id,
		"outcome": out,
	}
}

func (r *Runtime) VoWiFiReject(callID string) error {
	cleanID := strings.TrimSpace(callID)
	if cleanID == "" {
		return errors.New("call_id is required")
	}
	client, err := r.getVoWiFi()
	if err != nil {
		return err
	}
	return client.Reject(cleanID)
}

func (r *Runtime) VoWiFiHangup(callID string) (mobilevowifi.Status, error) {
	client, err := r.getVoWiFi()
	if err != nil {
		return r.VoWiFiStatus(), err
	}
	ctx, cancel := r.opCtx(10 * time.Second)
	defer cancel()
	hangErr := client.Hangup(ctx, callID)
	return client.Status(), hangErr
}

func (r *Runtime) VoWiFiHangupResponse(callID string) map[string]any {
	st, err := r.VoWiFiHangup(callID)
	if err != nil {
		return map[string]any{
			"ok":     false,
			"error":  err.Error(),
			"status": st,
		}
	}
	return map[string]any{
		"ok":     true,
		"status": st,
	}
}

func (r *Runtime) VoWiFiSendDTMF(callID, signal string, durationMS int) error {
	client, err := r.getVoWiFi()
	if err != nil {
		return err
	}
	ctx, cancel := r.opCtx(5 * time.Second)
	defer cancel()
	return client.SendDTMF(ctx, callID, signal, durationMS)
}

func (r *Runtime) VoWiFiSendSMSWithResult(messageID, recipient, body string) (mobilevowifi.SMSSendOutcome, error) {
	client, err := r.getVoWiFi()
	if err != nil {
		return mobilevowifi.SMSSendOutcome{MessageID: strings.TrimSpace(messageID), State: "failed"}, err
	}
	ctx, cancel := r.opCtx(20 * time.Second)
	defer cancel()
	return client.SendSMSWithResult(ctx, messageID, recipient, body)
}

func (r *Runtime) VoWiFiSendSMS(messageID, recipient, body string) error {
	_, err := r.VoWiFiSendSMSWithResult(messageID, recipient, body)
	return err
}

func (r *Runtime) VoWiFiSendSMSResponse(messageID, recipient, body string) map[string]any {
	out, err := r.VoWiFiSendSMSWithResult(messageID, recipient, body)
	msgID := strings.TrimSpace(out.MessageID)
	if msgID == "" {
		msgID = strings.TrimSpace(messageID)
		out.MessageID = msgID
	}
	if err != nil {
		return map[string]any{
			"ok":           false,
			"error":        err.Error(),
			"message_id":   msgID,
			"operation_id": msgID,
			"outcome":      out,
		}
	}
	return map[string]any{
		"ok":           true,
		"message_id":   msgID,
		"operation_id": msgID,
		"outcome":      out,
	}
}

func (r *Runtime) AttachHostedWebRTCAudio(sink AudioSink) {
	if r == nil {
		return
	}
	r.hostedAudioMu.Lock()
	r.hostedAudio = sink
	r.hostedAudioMu.Unlock()
}

func (r *Runtime) DetachHostedWebRTCAudio(sink AudioSink) {
	if r == nil {
		return
	}
	r.hostedAudioMu.Lock()
	if sink == nil || r.hostedAudio == sink {
		r.hostedAudio = nil
	}
	r.hostedAudioMu.Unlock()
}

type runtimeAudioRouter struct {
	r *Runtime
}

func (rt runtimeAudioRouter) OnAudioFormat(sampleRate int, channels int) {
	if rt.r == nil {
		return
	}
	rt.r.hostedAudioMu.RLock()
	h := rt.r.hostedAudio
	rt.r.hostedAudioMu.RUnlock()
	if h != nil {
		h.OnAudioFormat(sampleRate, channels)
		return
	}
	if rt.r.audio != nil {
		rt.r.audio.OnAudioFormat(sampleRate, channels)
	}
}

func (rt runtimeAudioRouter) OnDownlinkPCM(pcm []byte) {
	if rt.r == nil {
		return
	}
	rt.r.hostedAudioMu.RLock()
	h := rt.r.hostedAudio
	rt.r.hostedAudioMu.RUnlock()
	if h != nil {
		h.OnDownlinkPCM(pcm)
		return
	}
	if rt.r.audio != nil {
		rt.r.audio.OnDownlinkPCM(pcm)
	}
}

func (r *Runtime) PushUplinkPCM(sampleRate int, pcm []byte) error {
	client, err := r.getVoWiFi()
	if err != nil {
		return err
	}
	return client.PushUplinkPCM(sampleRate, pcm)
}

func toMobileConfig(cfg VoWiFiRegisterConfig, r *Runtime) mobilevowifi.Config {
	return toMobileConfigWithAttempt(cfg, r, cfg.AttemptID)
}

func toMobileConfigWithAttempt(cfg VoWiFiRegisterConfig, r *Runtime, attemptID int64) mobilevowifi.Config {
	hplmn := strings.TrimSpace(cfg.HPLMN)
	if hplmn == "" && cfg.MCC != "" && cfg.MNC != "" {
		hplmn = cfg.MCC + cfg.MNC
	}
	iccid := strings.TrimSpace(cfg.ICCID)
	if iccid == "" {
		iccid = strings.TrimSpace(cfg.CardID)
	}
	cardID := strings.TrimSpace(cfg.CardID)
	if cardID == "" {
		cardID = iccid
	}
	imei := strings.TrimSpace(cfg.IMEI)
	if imei == "" {
		imei = clientproxy.PresetDefaultIMEI
	}
	out := mobilevowifi.Config{
		LineID:            cfg.LineID,
		DeviceID:          cfg.DeviceID,
		CardID:            cardID,
		ICCID:             iccid,
		IMSI:              cfg.IMSI,
		MCC:               cfg.MCC,
		MNC:               cfg.MNC,
		HPLMN:             hplmn,
		EFSPN:             cfg.EFSPN,
		EFGID1:            cfg.EFGID1,
		EFGID2:            cfg.EFGID2,
		IMEI:              imei,
		SMSC:              cfg.SMSC,
		EPDGAddress:       cfg.EPDGAddress,
		PCSCF:             cfg.PCSCF,
		IMSAPN:            cfg.IMSAPN,
		IDRMode:           cfg.IDRMode,
		PDNFamily:         cfg.PDNFamily,
		IMPI:              cfg.IMPI,
		IMPU:              cfg.IMPU,
		IMSDomain:         cfg.IMSDomain,
		AKAAppPreference:  cfg.AKAAppPreference,
		UserAgent:         cfg.UserAgent,
		AccessNetworkInfo: cfg.AccessNetworkInfo,
		VisitedNetworkID:  cfg.VisitedNetworkID,
		AccessType:        cfg.AccessType,
		UserEqualsPhone:   cfg.UserEqualsPhone,
		SIPNetwork:        cfg.SIPNetwork,
		Codec:             cfg.Codec,
		MTU:               cfg.MTU,
		MediaBufferMS:     cfg.MediaBufferMS,
		ProxyURL:          cfg.ProxyURL,
		ProxyProfile:      cfg.ProxyProfile,
	}
	if r != nil {
		out.SIMAuth = newLocalSIMAKA(r.lockedApdu())
		out.ResolveContext = r.dns.ResolveContext
		out.OnEvent = func(ev mobilevowifi.Event) {
			r.mu.Lock()
			drop := r.closed || (attemptID > 0 && r.activeAttemptID != attemptID)
			r.mu.Unlock()
			if drop {
				return
			}
			raw, _ := json.Marshal(taggedEvent{Event: ev, AttemptID: attemptID})
			r.emitEvent(string(ev.Kind), string(raw))
		}
		out.Audio = runtimeAudioRouter{r: r}
	}
	return out
}

func ResolveVoWiFiCarrierCompat(cfg VoWiFiRegisterConfig) mobilevowifi.CarrierCompatResult {
	return mobilevowifi.ResolveCarrierCompat(toMobileConfig(cfg, nil))
}

func (r *Runtime) TestProxyProfile(profile clientproxy.Profile, checkExit bool) clientproxy.TestResult {
	ctx, cancel := r.opCtx(15 * time.Second)
	defer cancel()
	var resolver clientproxy.HostResolveFunc
	if r != nil && r.dns != nil {
		resolver = r.dns.ResolveContext
	}
	return clientproxy.TestProfile(ctx, profile, clientproxy.ProbeOptions{
		HostResolver: resolver,
		Timeout:      12 * time.Second,
		CheckExit:    checkExit,
	})
}

// resolveStandaloneHostResolver builds a request-owned Go-only DNS resolver with
// zero borrowed runtime JNI callbacks and zero process-global net.DefaultResolver state.
func resolveStandaloneHostResolver(dnsServers []string) clientproxy.HostResolveFunc {
	tmpBridge := NewDnsBridge(nil, dnsServers)
	return tmpBridge.ResolveContext
}

// proxyTestWithHandle enforces strict runtime handle scoping:
// - handle == 0: standalone Go-only DNS probe (never borrows a runtime's JNI callback).
// - handle > 0: executes strictly on the acquired live runtime, failing closed on stale/closed handles.
// - handle < 0: fails closed.
func proxyTestWithHandle(handle int64, profile clientproxy.Profile, checkExit bool, dnsServers []string) clientproxy.TestResult {
	if handle == 0 {
		return TestProxyProfileStandalone(profile, checkExit, dnsServers)
	}
	if handle < 0 {
		return clientproxy.TestResult{
			OK:    false,
			Error: "invalid runtime handle",
		}
	}
	entry, rt, ok := acquireRuntime(handle)
	if !ok {
		return clientproxy.TestResult{
			OK:    false,
			Error: "invalid or closing runtime handle",
		}
	}
	defer releaseRuntime(entry)
	return rt.TestProxyProfile(profile, checkExit)
}

var embeddedHTTPURLPattern = regexp.MustCompile(`https?://[^\s"'<>]+`)

// redactSingleURL strips userinfo, path tokens, query parameters, and fragments,
// exposing only the safe origin (scheme://host[:port]) so path-embedded bearer
// tokens can never leak into UI rows or error strings.
func redactSingleURL(raw string) string {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u == nil || u.Scheme == "" || u.Host == "" {
		return "redacted-url"
	}
	out := u.Scheme + "://" + u.Host
	if u.Path != "" && u.Path != "/" {
		out += "/..."
	}
	return out
}

func redactURLSecrets(rawURL, errMsg string) string {
	if errMsg == "" {
		return ""
	}
	out := errMsg
	trimmedURL := strings.TrimSpace(rawURL)
	if trimmedURL != "" {
		redacted := redactSingleURL(trimmedURL)
		out = strings.ReplaceAll(out, trimmedURL, redacted)
		if u, err := url.Parse(trimmedURL); err == nil && u != nil {
			if u.User != nil {
				if user := u.User.Username(); len(user) >= 3 {
					out = strings.ReplaceAll(out, user, "***")
				}
				if pass, ok := u.User.Password(); ok && len(pass) >= 3 {
					out = strings.ReplaceAll(out, pass, "***")
				}
			}
			if u.RawPath != "" && u.RawPath != "/" {
				out = strings.ReplaceAll(out, u.RawPath, "/...")
			}
			if u.Path != "" && u.Path != "/" {
				out = strings.ReplaceAll(out, u.Path, "/...")
				for _, seg := range strings.Split(u.Path, "/") {
					if len(seg) >= 6 {
						out = strings.ReplaceAll(out, seg, "***")
					}
				}
			}
			if u.RawQuery != "" {
				out = strings.ReplaceAll(out, u.RawQuery, "redacted")
				for _, vals := range u.Query() {
					for _, v := range vals {
						if len(v) >= 4 {
							out = strings.ReplaceAll(out, v, "***")
						}
					}
				}
			}
		}
	}
	out = embeddedHTTPURLPattern.ReplaceAllStringFunc(out, func(match string) string {
		trimmed := strings.TrimRight(match, ".,;:)]}")
		suffix := match[len(trimmed):]
		return redactSingleURL(trimmed) + suffix
	})
	return out
}

type proxyPoolOpRequest struct {
	Action     string                `json:"action"`
	Payload    string                `json:"payload,omitempty"`
	URL        string                `json:"url,omitempty"`
	SubID      string                `json:"sub_id,omitempty"`
	NamePrefix string                `json:"name_prefix,omitempty"`
	DialVia    *clientproxy.Profile  `json:"dial_via,omitempty"`
	Profiles   []clientproxy.Profile `json:"profiles,omitempty"`
	CheckExit  bool                  `json:"check_exit,omitempty"`
	DnsServers []string              `json:"dns_servers,omitempty"`
}

func ProxyPoolOpStandalone(reqRaw []byte) map[string]any {
	var req proxyPoolOpRequest
	if len(reqRaw) > 0 {
		if err := json.Unmarshal(reqRaw, &req); err != nil {
			return map[string]any{
				"ok":    false,
				"error": fmt.Sprintf("invalid proxy pool op JSON: %v", err),
			}
		}
	}
	resolver := resolveStandaloneHostResolver(req.DnsServers)
	switch strings.ToLower(strings.TrimSpace(req.Action)) {
	case "parse_batch":
		profiles, skipped, err := clientproxy.ParseBatchAndSubscriptionPayload([]byte(req.Payload), req.SubID, req.NamePrefix)
		if err != nil {
			return map[string]any{
				"ok":      false,
				"error":   err.Error(),
				"skipped": skipped,
			}
		}
		return map[string]any{
			"ok":       true,
			"profiles": profiles,
			"skipped":  skipped,
		}

	case "fetch_subscription":
		subURL := strings.TrimSpace(req.URL)
		if subURL == "" {
			return map[string]any{
				"ok":    false,
				"error": "订阅地址不能为空",
			}
		}
		ctx, cancel := context.WithTimeout(context.Background(), 22*time.Second)
		defer cancel()
		body, err := clientproxy.FetchSubscriptionPayload(ctx, subURL, req.DialVia, clientproxy.ProbeOptions{
			HostResolver: resolver,
			Timeout:      20 * time.Second,
		})
		if err != nil {
			return map[string]any{
				"ok":    false,
				"error": redactURLSecrets(subURL, err.Error()),
			}
		}
		profiles, skipped, parseErr := clientproxy.ParseBatchAndSubscriptionPayload(body, req.SubID, req.NamePrefix)
		if parseErr != nil {
			return map[string]any{
				"ok":      false,
				"error":   redactURLSecrets(subURL, parseErr.Error()),
				"skipped": skipped,
			}
		}
		return map[string]any{
			"ok":       true,
			"profiles": profiles,
			"skipped":  skipped,
		}

	case "batch_test":
		results := make(map[string]clientproxy.TestResult, len(req.Profiles))
		if len(req.Profiles) == 0 {
			return map[string]any{"ok": true, "results": results}
		}
		// Hard overall batch budget so large unreachable pools cannot stall callers for minutes.
		batchCtx, batchCancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer batchCancel()
		const maxWorkers = 5
		sem := make(chan struct{}, maxWorkers)
		var mu sync.Mutex
		var wg sync.WaitGroup
		for i, prof := range req.Profiles {
			idx := i
			p := prof
			key := strings.TrimSpace(p.ID)
			if key == "" {
				key = fmt.Sprintf("idx-%d", idx)
			}
			wg.Add(1)
			go func() {
				defer wg.Done()
				select {
				case sem <- struct{}{}:
				case <-batchCtx.Done():
					mu.Lock()
					results[key] = clientproxy.TestResult{OK: false, Error: "batch test time budget exceeded"}
					mu.Unlock()
					return
				}
				defer func() { <-sem }()
				pCtx, pCancel := context.WithTimeout(batchCtx, 10*time.Second)
				defer pCancel()
				res := clientproxy.TestProfile(pCtx, p, clientproxy.ProbeOptions{
					HostResolver: resolver,
					Timeout:      10 * time.Second,
					CheckExit:    req.CheckExit,
				})
				mu.Lock()
				results[key] = res
				mu.Unlock()
			}()
		}
		wg.Wait()
		return map[string]any{
			"ok":      true,
			"results": results,
		}

	default:
		return map[string]any{
			"ok":    false,
			"error": "unsupported proxy pool action",
		}
	}
}

func TestProxyProfileStandalone(profile clientproxy.Profile, checkExit bool, dnsServers []string) clientproxy.TestResult {
	resolver := resolveStandaloneHostResolver(dnsServers)
	ctx, cancel := context.WithTimeout(context.Background(), 14*time.Second)
	defer cancel()
	return clientproxy.TestProfile(ctx, profile, clientproxy.ProbeOptions{
		HostResolver: resolver,
		Timeout:      12 * time.Second,
		CheckExit:    checkExit,
	})
}

func DeliverNotificationStandalone(req clientnotify.DeliverRequest) clientnotify.DeliverResult {
	resolver := resolveStandaloneHostResolver(req.DnsServers)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	return clientnotify.Deliver(ctx, req, clientnotify.DeliverOptions{
		HostResolver: resolver,
	})
}
