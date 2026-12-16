package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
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

	apduMu    sync.Mutex
	mu        sync.Mutex
	vowifi    *mobilevowifi.Client
	lastSimID *SIMIdentity
	closed    bool
}

func NewRuntime(apdu ApduTransport, audio AudioSink, events EventSink, dnsFn DnsResolveFunc, dnsServers []string) *Runtime {
	dns := NewDnsBridge(dnsFn, dnsServers)
	InstallGlobalDnsBridge(dns)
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
	cancel := r.cancel
	client := r.vowifi
	r.vowifi = nil
	dns := r.dns
	r.mu.Unlock()
	if dns != nil {
		dns.Close()
		UninstallGlobalDnsBridge(dns)
	}
	if cancel != nil {
		cancel()
	}
	if client != nil {
		ctx, teardownCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer teardownCancel()
		_ = client.Unregister(ctx)
	}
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
	if len(cfg.DnsServers) > 0 {
		r.UpdateDnsServers(cfg.DnsServers)
	}
	// If offline SIM identity was not pre-supplied, extract EF_IMSI, EF_AD, EF_MSISDN, EF_SPN, EF_GID1, EF_GID2, EF_UST/EF_IST via APDU.
	if strings.TrimSpace(cfg.IMSI) == "" || strings.TrimSpace(cfg.MCC) == "" || strings.TrimSpace(cfg.MNC) == "" {
		if _, err := r.ReadSIMIdentity(); err != nil {
			return mobilevowifi.Status{}, fmt.Errorf("read local SIM EF identity: %w", err)
		}
	}
	if simID := r.cachedSIMIdentity(); simID != nil {
		reqICCID := strings.TrimSpace(cfg.ICCID)
		reqIMSI := strings.TrimSpace(cfg.IMSI)
		sameCard := (reqICCID == "" || simID.ICCID == "" || reqICCID == simID.ICCID) &&
			(reqIMSI == "" || simID.IMSI == "" || reqIMSI == simID.IMSI)
		if sameCard {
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
	}

	clientCfg := toMobileConfig(cfg, r)

	client, err := mobilevowifi.NewClient(clientCfg)
	if err != nil {
		return mobilevowifi.Status{}, err
	}

	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		return mobilevowifi.Status{}, errors.New("runtime closed")
	}
	old := r.vowifi
	if old != nil {
		client.CarryRetryStateFrom(old)
	}
	r.vowifi = client
	r.mu.Unlock()

	if old != nil {
		_ = old.Unregister(context.Background())
	}

	ctx, cancel := r.opCtx(45 * time.Second)
	defer cancel()
	if err := client.Register(ctx); err != nil {
		return client.Status(), err
	}
	return client.Status(), nil
}

func (r *Runtime) VoWiFiUnregister() error {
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
	r.mu.Lock()
	client := r.vowifi
	r.mu.Unlock()
	if client == nil {
		return nil, mobilevowifi.ErrNotRegistered
	}
	return client, nil
}

func (r *Runtime) VoWiFiDial(callID, callee string) (string, error) {
	client, err := r.getVoWiFi()
	if err != nil {
		return "", err
	}
	ctx, cancel := r.opCtx(30 * time.Second)
	defer cancel()
	return client.Dial(ctx, callID, callee)
}

func (r *Runtime) VoWiFiAnswer(callID string) error {
	client, err := r.getVoWiFi()
	if err != nil {
		return err
	}
	ctx, cancel := r.opCtx(15 * time.Second)
	defer cancel()
	return client.Answer(ctx, callID)
}

func (r *Runtime) VoWiFiReject(callID string) error {
	client, err := r.getVoWiFi()
	if err != nil {
		return err
	}
	return client.Reject(callID)
}

func (r *Runtime) VoWiFiHangup(callID string) error {
	client, err := r.getVoWiFi()
	if err != nil {
		return err
	}
	ctx, cancel := r.opCtx(10 * time.Second)
	defer cancel()
	return client.Hangup(ctx, callID)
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

func (r *Runtime) VoWiFiSendSMS(messageID, recipient, body string) error {
	client, err := r.getVoWiFi()
	if err != nil {
		return err
	}
	ctx, cancel := r.opCtx(20 * time.Second)
	defer cancel()
	return client.SendSMS(ctx, messageID, recipient, body)
}

func (r *Runtime) PushUplinkPCM(sampleRate int, pcm []byte) error {
	client, err := r.getVoWiFi()
	if err != nil {
		return err
	}
	return client.PushUplinkPCM(sampleRate, pcm)
}

func toMobileConfig(cfg VoWiFiRegisterConfig, r *Runtime) mobilevowifi.Config {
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
			raw, _ := json.Marshal(ev)
			r.emitEvent(string(ev.Kind), string(raw))
		}
		out.Audio = r.audio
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

func TestProxyProfileStandalone(profile clientproxy.Profile, checkExit bool, dnsServers []string) clientproxy.TestResult {
	globalDnsMu.RLock()
	active := globalDnsBridge
	globalDnsMu.RUnlock()

	var resolver clientproxy.HostResolveFunc
	if active != nil {
		resolver = active.ResolveContext
	} else if len(dnsServers) > 0 {
		tmpBridge := NewDnsBridge(nil, dnsServers)
		resolver = tmpBridge.ResolveContext
	}
	ctx, cancel := context.WithTimeout(context.Background(), 14*time.Second)
	defer cancel()
	return clientproxy.TestProfile(ctx, profile, clientproxy.ProbeOptions{
		HostResolver: resolver,
		Timeout:      12 * time.Second,
		CheckExit:    checkExit,
	})
}

func DeliverNotificationStandalone(req clientnotify.DeliverRequest) clientnotify.DeliverResult {
	globalDnsMu.RLock()
	active := globalDnsBridge
	globalDnsMu.RUnlock()

	var resolver clientproxy.HostResolveFunc
	if active != nil {
		resolver = active.ResolveContext
	} else if len(req.DnsServers) > 0 {
		tmpBridge := NewDnsBridge(nil, req.DnsServers)
		resolver = tmpBridge.ResolveContext
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	return clientnotify.Deliver(ctx, req, clientnotify.DeliverOptions{
		HostResolver: resolver,
	})
}
