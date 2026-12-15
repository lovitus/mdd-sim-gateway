// SPDX-License-Identifier: AGPL-3.0-only

package mobilevowifi

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"net"
	"strings"
	"sync"
	"time"

	swusim "github.com/boa-z/vowifi-go/engine/sim"
	"github.com/boa-z/vowifi-go/runtimehost"
	"github.com/boa-z/vowifi-go/runtimehost/carrier"
	"github.com/boa-z/vowifi-go/runtimehost/identity"
	"github.com/boa-z/vowifi-go/runtimehost/messaging"
	"github.com/boa-z/vowifi-go/runtimehost/simauth"
	"github.com/boa-z/vowifi-go/runtimehost/voicehost"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/clientproxy"
	"github.com/lovitus/mdd-sim-gateway/providers/vowifi-go/internal/ims"
	"github.com/lovitus/mdd-sim-gateway/providers/vowifi-go/internal/imsinbound"
	"github.com/lovitus/mdd-sim-gateway/providers/vowifi-go/internal/media"
	"github.com/lovitus/mdd-sim-gateway/providers/vowifi-go/internal/outerudp"
	"github.com/lovitus/mdd-sim-gateway/providers/vowifi-go/internal/provider"
	"github.com/lovitus/mdd-sim-gateway/providers/vowifi-go/internal/swupeer"
	"github.com/lovitus/mdd-sim-gateway/providers/vowifi-go/internal/swuruntime"
	"github.com/lovitus/mdd-sim-gateway/providers/vowifi-go/internal/usernet"
	_ "github.com/lovitus/mdd-sim-gateway/providers/vowifi-go/internal/wgnetstack"
)

type callStream interface {
	WritePCM([]byte, time.Time) (bool, error)
	PCM() <-chan media.PCMFrame
	Errors() <-chan error
	End(context.Context) (voicehost.DialogInfoResult, error)
	SendDTMF(context.Context, string, int) (string, error)
}

type simAuthAdapter struct {
	auth SIMAKAAuthenticator
}

func (a simAuthAdapter) AuthenticateAKA(req swusim.AKAAuthRequest) (swusim.AKAResult, error) {
	if err := req.Validate(); err != nil {
		return swusim.AKAResult{}, err
	}
	res, err := a.auth.AuthenticateAKA(string(req.Application), req.RAND, req.AUTN)
	if err != nil {
		if len(res.AUTS) > 0 {
			return swusim.AKAResult{AUTS: res.AUTS}, swusim.NewSyncFailureError(res.AUTS)
		}
		return swusim.AKAResult{}, err
	}
	return swusim.AKAResult{
		RES:  append([]byte(nil), res.RES...),
		CK:   append([]byte(nil), res.CK...),
		IK:   append([]byte(nil), res.IK...),
		AUTS: append([]byte(nil), res.AUTS...),
	}, nil
}

type Client struct {
	cfg Config

	mu              sync.Mutex
	state           string
	code            string
	failedLayer     string
	failureDetail   string
	endpointAttempt uint64
	selectedFamily  string
	observedPCSCF   []string
	peerEpoch       uint64

	runtime         *mobileRuntime
	activeCall      *activeCallState
	pendingDial     *pendingDialState
	startCancel     context.CancelFunc
	startDone       chan struct{}
	uplinkFIFO      []byte
	uplinkHead      int
	pcmBuf          []byte
	resampleScratch []byte
	pcmMu           sync.Mutex
}

type activeCallState struct {
	callID   string
	stream   callStream
	stopPump context.CancelFunc
	pumpDone chan struct{}
}

type pendingDialState struct {
	callID   string
	cancel   context.CancelFunc
	done     chan struct{}
	canceled bool
}

type mobileRuntime struct {
	core          swuruntime.Core
	peer          *swupeer.Responder
	outer         *outerudp.Transport
	packetSession *provider.Session
	stack         *usernet.Stack
	closeTimeout  time.Duration
	deviceID      string
	imsi          string
	localIP       string
	pdnFamily     string
	epdgAddress   string
	messaging     *messaging.Service
	inbound       *imsinbound.Handler
	proxyBridge   *clientproxy.Bridge
}

// NewClient validates Config and constructs an idle local VoWiFi client.
func NewClient(cfg Config) (*Client, error) {
	cfg = ApplyCarrierCompat(cfg)
	cfg.LineID = firstNonEmpty(cfg.LineID, "local-vowifi")
	cfg.DeviceID = firstNonEmpty(cfg.DeviceID, "android-local")
	cfg.TraceID = firstNonEmpty(cfg.TraceID, "android-trace")
	cfg.IMSI = strings.TrimSpace(cfg.IMSI)
	cfg.MCC = strings.TrimSpace(cfg.MCC)
	cfg.MNC = strings.TrimSpace(cfg.MNC)
	cfg.EPDGAddress = strings.TrimSpace(cfg.EPDGAddress)
	cfg.IMSAPN = strings.ToLower(strings.TrimSpace(cfg.IMSAPN))
	if cfg.IMSAPN == "" {
		cfg.IMSAPN = carrier.DefaultIMSAPN()
	}
	cfg.IDRMode = strings.ToLower(strings.TrimSpace(cfg.IDRMode))
	if cfg.IDRMode == "" {
		cfg.IDRMode = "apn"
	}
	cfg.PDNFamily = strings.ToLower(strings.TrimSpace(cfg.PDNFamily))
	if cfg.PDNFamily == "" {
		cfg.PDNFamily = "auto"
	}
	cfg.SIPNetwork = strings.ToLower(strings.TrimSpace(cfg.SIPNetwork))
	if cfg.SIPNetwork == "" {
		cfg.SIPNetwork = "tcp"
	}
	if cfg.IKETimeout <= 0 {
		cfg.IKETimeout = 30 * time.Second
	}
	if cfg.SIPTimeout <= 0 {
		cfg.SIPTimeout = 15 * time.Second
	}
	if cfg.CloseTimeout <= 0 {
		cfg.CloseTimeout = 5 * time.Second
	}
	if cfg.MTU == 0 {
		cfg.MTU = DefaultTunnelMTU
	}
	if cfg.MediaBufferMS == 0 {
		cfg.MediaBufferMS = DefaultMediaBufferMS
	}
	if cfg.MediaBufferMS < 100 || cfg.MediaBufferMS > 2000 {
		return nil, fmt.Errorf("%w: media buffer must be 100..2000 ms", ErrInvalidConfig)
	}
	if cfg.Codec == "" {
		cfg.Codec = string(media.CodecAMR)
	}
	if _, err := parseCodec(cfg.Codec); err != nil {
		return nil, err
	}
	if cfg.IMSI == "" {
		return nil, fmt.Errorf("%w: IMSI is required", ErrInvalidConfig)
	}
	if cfg.SIMAuth == nil {
		return nil, fmt.Errorf("%w: SIMAuth is required", ErrInvalidConfig)
	}
	if cfg.SIPNetwork != "udp" && cfg.SIPNetwork != "tcp" {
		return nil, fmt.Errorf("%w: SIP network must be tcp or udp", ErrInvalidConfig)
	}
	if cfg.IDRMode != "apn" && cfg.IDRMode != "fqdn" {
		return nil, fmt.Errorf("%w: IDr mode must be apn or fqdn", ErrInvalidConfig)
	}
	if cfg.PDNFamily != "auto" && cfg.PDNFamily != "v4" && cfg.PDNFamily != "v6" && cfg.PDNFamily != "dual" {
		return nil, fmt.Errorf("%w: PDN family must be auto, v4, v6, or dual", ErrInvalidConfig)
	}
	cfg.ProxyURL = strings.TrimSpace(cfg.ProxyURL)
	if cfg.ProxyProfile != nil {
		if err := cfg.ProxyProfile.Validate(); err != nil {
			return nil, fmt.Errorf("%w: %v", ErrInvalidConfig, err)
		}
	}
	return &Client{
		cfg:             cfg,
		state:           "stopped",
		code:            "stopped",
		uplinkFIFO:      make([]byte, 0, DefaultPCMFrameBytes*8),
		pcmBuf:          make([]byte, DefaultPCMFrameBytes),
		resampleScratch: make([]byte, 0, DefaultPCMFrameBytes*2),
	}, nil
}

// EffectiveMTU returns the configured inner userspace stack MTU.
func (c *Client) EffectiveMTU() int {
	if c == nil {
		return 0
	}
	return c.cfg.MTU
}

func (c *Client) proxyIdentityKey() string {
	if c == nil {
		return ""
	}
	if c.cfg.ProxyProfile != nil {
		return "profile:" + strings.TrimSpace(c.cfg.ProxyProfile.ID) + "|" +
			strings.TrimSpace(c.cfg.ProxyProfile.Type) + "|" +
			strings.TrimSpace(c.cfg.ProxyProfile.Server) + "|" +
			fmt.Sprintf("%d", c.cfg.ProxyProfile.Port) + "|" +
			strings.TrimSpace(c.cfg.ProxyProfile.Value)
	}
	return "url:" + strings.TrimSpace(c.cfg.ProxyURL)
}

// CarryRetryStateFrom preserves ePDG candidate/PDN-family rotation progress and
// peer-observed P-CSCF hints across consecutive retry clients for the same SIM
// and egress configuration.
func (c *Client) CarryRetryStateFrom(prev *Client) {
	if c == nil || prev == nil || c == prev {
		return
	}
	if prev.cfg.IMSI != c.cfg.IMSI || prev.cfg.EPDGAddress != c.cfg.EPDGAddress ||
		prev.proxyIdentityKey() != c.proxyIdentityKey() {
		return
	}
	prev.mu.Lock()
	attempt := prev.endpointAttempt
	observed := append([]string(nil), prev.observedPCSCF...)
	prev.mu.Unlock()

	c.mu.Lock()
	c.endpointAttempt = attempt
	if len(observed) > 0 && len(c.observedPCSCF) == 0 {
		c.observedPCSCF = observed
	}
	c.mu.Unlock()
}

// NextAttemptSelection previews the PDN family and GeoDNS candidate offset that
// the next Register call will try.
func (c *Client) NextAttemptSelection() (pdnFamily string, candidateOffset uint64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	fam, off, _ := c.selectFamilyLocked(c.endpointAttempt)
	return fam, off
}

func parseCodec(value string) (media.Codec, error) {
	name, err := swuruntime.ParseCodec(value)
	if err != nil {
		return "", fmt.Errorf("%w: %v", ErrInvalidConfig, err)
	}
	return media.Codec(name), nil
}

func (c *Client) emitEvent(ev Event) {
	if ev.ObservedAt.IsZero() {
		ev.ObservedAt = time.Now().UTC()
	}
	if c.cfg.OnEvent != nil {
		c.cfg.OnEvent(ev)
	}
}

func tunnelFaultCode(fault error) string {
	var abort *swupeer.AbortError
	if errors.As(fault, &abort) && abort.Code != "" {
		return abort.Code
	}
	return "tunnel_fault"
}

func convertRekeyStatus(status *swuruntime.ChildSARekeyStatus) *RekeyStatus {
	if status == nil {
		return nil
	}
	return &RekeyStatus{
		Enabled:       status.Enabled,
		PeriodMinutes: status.PeriodMinutes,
		Code:          status.Code,
		RetryAt:       status.RetryAt,
	}
}

func convertRuntimeHealth(health *swuruntime.RuntimeHealth) *RuntimeHealth {
	if health == nil {
		return nil
	}
	return &RuntimeHealth{
		LastInboundAt:      health.LastInboundAt,
		LastDPDSuccessAt:   health.LastDPDSuccessAt,
		DPDEnabled:         health.DPDEnabled,
		DPDDead:            health.DPDDead,
		MissedDPDProbes:    health.MissedDPDProbes,
		IMSRegistered:      health.IMSRegistered,
		IMSExpiresAt:       health.IMSExpiresAt,
		IMSStatusCode:      health.IMSStatusCode,
		IMSFailureCode:     health.IMSFailureCode,
		IMSFailures:        health.IMSFailures,
		IMSRecovering:      health.IMSRecovering,
		IMSNextAttemptAt:   health.IMSNextAttemptAt,
		IMSRetryAfterUntil: health.IMSRetryAfterUntil,
	}
}

func (c *Client) Fault() error {
	c.mu.Lock()
	rt := c.runtime
	c.mu.Unlock()
	if rt == nil {
		return nil
	}
	var inboundFault error
	if rt.inbound != nil {
		inboundFault = rt.inbound.Fault()
	}
	return errors.Join(rt.core.Fault(), inboundFault)
}

func (c *Client) RekeyStatus() *RekeyStatus {
	c.mu.Lock()
	rt := c.runtime
	state := c.state
	c.mu.Unlock()
	if rt == nil || state != "running" {
		return nil
	}
	return convertRekeyStatus(swuruntime.ComputeRekeyStatus(rt.packetSession))
}

func (c *Client) RuntimeHealth() *RuntimeHealth {
	c.mu.Lock()
	rt := c.runtime
	state := c.state
	c.mu.Unlock()
	if rt == nil || state != "running" {
		return nil
	}
	reg, _ := rt.core.RegistrationSnapshot()
	rebindPending := rt.peer != nil && rt.peer.NeedsRebind()
	return convertRuntimeHealth(swuruntime.ComputeRuntimeHealth(rt.packetSession, reg, rebindPending))
}

func (c *Client) Status() Status {
	c.mu.Lock()
	defer c.mu.Unlock()
	status := Status{
		State:         c.state,
		Code:          c.code,
		FailedLayer:   c.failedLayer,
		FailureDetail: c.failureDetail,
	}
	if c.activeCall != nil {
		status.ActiveCallID = c.activeCall.callID
	} else if c.pendingDial != nil {
		status.ActiveCallID = c.pendingDial.callID
	}
	if c.runtime != nil && (c.state == "running" || c.state == "failed") {
		if fault := c.runtime.core.Fault(); fault != nil {
			status.State = "failed"
			status.Code = tunnelFaultCode(fault)
			status.FailedLayer = "tunnel"
			status.FailureDetail = fault.Error()
			return status
		}
	}
	if c.runtime != nil && c.state == "running" {
		reg, _ := c.runtime.core.RegistrationSnapshot()
		rebindPending := c.runtime.peer != nil && c.runtime.peer.NeedsRebind()
		status.TunnelReady = true
		status.IMSRegistered = reg.Registered && !rebindPending
		status.LocalIP = c.runtime.localIP
		status.PDNFamily = c.runtime.pdnFamily
		status.EPDGAddress = c.runtime.epdgAddress
		status.AssociatedURIs = swuruntime.CleanStrings(reg.Binding.AssociatedURIs)
		status.Rekey = convertRekeyStatus(swuruntime.ComputeRekeyStatus(c.runtime.packetSession))
		status.Health = convertRuntimeHealth(swuruntime.ComputeRuntimeHealth(c.runtime.packetSession, reg, rebindPending))
		if rebindPending {
			status.Code = swupeer.PeerPCSCFChangedCode
		}
		if status.IMSRegistered {
			if _, err := ims.NewOutboundAgent(reg); err == nil {
				status.VoiceAvailable = true
			}
			if c.runtime.inbound != nil {
				if fault := c.runtime.inbound.Fault(); fault != nil {
					if !rebindPending {
						status.Code = "inbound_messaging_failed"
					}
				} else if reg.SMSTransport != nil {
					status.MessagingAvailable = true
				}
			}
		}
		if c.runtime.inbound != nil {
			if pending, ok := c.runtime.inbound.PendingCall(); ok {
				status.PendingIncomingCallID = pending.CallID
				status.PendingCaller = pending.Caller
			}
		}
	}
	return status
}

func (c *Client) Register(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	c.mu.Lock()
	if c.state == "starting" || c.state == "stopping" {
		c.mu.Unlock()
		return ErrAlreadyRunning
	}
	if c.state == "running" && c.runtime != nil {
		rt := c.runtime
		if fault := rt.core.Fault(); fault == nil {
			c.mu.Unlock()
			_, err := rt.core.RecoverRegistration(ctx)
			return err
		}
		// Faulted userspace stack cannot be recovered in place; tear down and rebuild.
		active := c.activeCall
		c.activeCall = nil
		c.runtime = nil
		c.state = "stopping"
		c.code = "closing_faulted"
		c.mu.Unlock()
		if active != nil {
			_, _ = active.stream.End(context.Background())
			active.stopPump()
			<-active.pumpDone
		}
		_ = rt.Close(context.Background())
		c.mu.Lock()
		if c.state == "stopping" {
			c.state = "stopped"
			c.code = "stopped"
		}
		if c.state != "stopped" {
			c.mu.Unlock()
			return ErrAlreadyRunning
		}
	}
	c.peerEpoch++
	peerEpoch := c.peerEpoch
	cfg := c.cfg
	observedPCSCF := append([]string(nil), c.observedPCSCF...)
	attempt := c.endpointAttempt
	c.endpointAttempt++
	effectiveFamily, candidateOffset, pinned := c.selectFamilyLocked(attempt)

	regCtx, regCancel := context.WithCancel(ctx)
	startDone := make(chan struct{})
	c.startCancel = regCancel
	c.startDone = startDone
	c.state = "starting"
	c.code = "opening_swu"
	c.failedLayer = ""
	c.failureDetail = ""
	c.mu.Unlock()

	defer func() {
		regCancel()
		c.mu.Lock()
		if c.startDone == startDone {
			c.startCancel = nil
			c.startDone = nil
		}
		c.mu.Unlock()
		close(startDone)
	}()

	c.emitEvent(Event{Kind: EventRegistrationState, State: "registering", Code: "opening_swu"})

	established := false
	defer func() {
		c.mu.Lock()
		if established {
			c.selectedFamily = effectiveFamily
		} else if pinned && c.selectedFamily == effectiveFamily {
			c.selectedFamily = ""
		}
		c.mu.Unlock()
	}()

	simProvider := simauth.NewAKAHostProvider(simAuthAdapter{auth: cfg.SIMAuth}, nil)
	prepared, err := swuruntime.PrepareIdentity(swuruntime.IdentityConfig{
		DeviceID: cfg.DeviceID,
		Profile: identity.Profile{
			IMSI: cfg.IMSI, MCC: cfg.MCC, MNC: cfg.MNC, IMEI: cfg.IMEI, SMSC: cfg.SMSC,
		},
		EPDGAddress: cfg.EPDGAddress, PCSCF: cfg.PCSCF, ObservedPCSCF: observedPCSCF,
		IMPI: cfg.IMPI, IMPU: cfg.IMPU, IMSDomain: cfg.IMSDomain, AKAAppPreference: cfg.AKAAppPreference,
	})
	if err != nil {
		return c.failStart(regCtx, "sim", "identity_invalid", err)
	}
	rt := &mobileRuntime{
		closeTimeout: cfg.CloseTimeout,
		deviceID:     cfg.DeviceID,
		imsi:         prepared.Profile.IMSI,
		pdnFamily:    effectiveFamily,
		epdgAddress:  prepared.EPDGAddr,
	}
	effectiveProxyURL := strings.TrimSpace(cfg.ProxyURL)
	if cfg.ProxyProfile != nil {
		var hostResolver clientproxy.HostResolveFunc
		if cfg.ResolveContext != nil {
			hostResolver = clientproxy.HostResolveFunc(cfg.ResolveContext)
		}
		bridge, bridgeErr := clientproxy.StartBridge(regCtx, *cfg.ProxyProfile, clientproxy.BridgeOptions{
			HostResolver:   hostResolver,
			ConnectTimeout: min(cfg.IKETimeout, 12*time.Second),
		})
		if bridgeErr != nil {
			return c.failStart(regCtx, "tunnel", "proxy_bridge_failed", bridgeErr)
		}
		rt.proxyBridge = bridge
		effectiveProxyURL = bridge.ProxyURL()
	}

	var resolveCtx outerudp.ResolveContextFunc
	// When routing via an outer proxy, ePDG hostnames must resolve inside the
	// proxy tunnel (proxyResolveContext + EDNS0 GeoDNS) rather than on the host
	// network, preventing Fake-IP VPN DNS leaks (e.g. 198.18.0.0/15).
	if effectiveProxyURL == "" && cfg.ResolveContext != nil {
		resolveCtx = outerudp.ResolveContextFunc(cfg.ResolveContext)
	}
	res, sessErr := swuruntime.StartSession(regCtx, swuruntime.SessionConfig{
		LineID: cfg.LineID, DeviceID: cfg.DeviceID, TraceID: cfg.TraceID,
		SIMProvider: simProvider, Prepared: prepared, HasExplicitPCSCF: len(cfg.PCSCF) > 0 || len(observedPCSCF) > 0,
		Profile: prepared.Profile, ProxyURL: effectiveProxyURL, CandidateOffset: candidateOffset, ResolveContext: resolveCtx,
		EffectiveFamily: effectiveFamily, IMSAPN: cfg.IMSAPN, IDRMode: cfg.IDRMode,
		IKETimeout: cfg.IKETimeout, SIPTimeout: cfg.SIPTimeout, CloseTimeout: cfg.CloseTimeout,
		RekeyMinutes: cfg.RekeyMinutes, IKERekeyMinutes: cfg.IKERekeyMinutes, MTU: cfg.MTU,
		SIPNetwork: cfg.SIPNetwork, SIPServer: cfg.SIPServer, SIPExpires: cfg.SIPExpires,
		Codec:     media.Codec(cfg.Codec),
		UserAgent: cfg.UserAgent, AccessNetworkInfo: cfg.AccessNetworkInfo,
		VisitedNetworkID: cfg.VisitedNetworkID, AccessType: cfg.AccessType, UserEqualsPhone: cfg.UserEqualsPhone,
		UpdatePCSCF: func(addresses []string) { c.observePeerPCSCF(peerEpoch, addresses) },
		CreateMessaging: func(imsi string) (*messaging.Service, *imsinbound.MessageTracker, *imsinbound.Handler, error) {
			tracker := newMobileMessageTracker(c.emitEvent)
			msgService := messaging.NewService(cfg.DeviceID, imsi, tracker, nil)
			inbound, inboundErr := newMobileInboundHandler(msgService, tracker, c.emitEvent)
			return msgService, tracker, inbound, inboundErr
		},
		SetupInbound: func(r *swuruntime.SessionResult) {
			rt.core.SetRegistration(r.Registration)
			rt.core.SetMessaging(r.Messaging)
			r.Inbound.RegistrationSnapshot = func() runtimehost.IMSRegistrationResult {
				reg, _ := rt.core.RegistrationSnapshot()
				return reg
			}
			r.Inbound.SetCallAvailability(func() bool {
				c.mu.Lock()
				defer c.mu.Unlock()
				return c.state == "running" && c.runtime == rt && c.activeCall == nil && c.pendingDial == nil && rt.core.Fault() == nil && !r.Peer.NeedsRebind()
			})
		},
	})
	if sessErr != nil {
		if rt.proxyBridge != nil {
			_ = rt.proxyBridge.Close()
			rt.proxyBridge = nil
		}
		return c.failStart(regCtx, sessErr.Layer, sessErr.Code, sessErr.Err)
	}
	rt.peer, rt.outer, rt.packetSession, rt.stack = res.Peer, res.Outer, res.PacketSession, res.Stack
	rt.localIP, rt.messaging, rt.inbound = res.LocalIP, res.Messaging, res.Inbound

	c.mu.Lock()
	if regCtx.Err() != nil || c.state != "starting" {
		c.mu.Unlock()
		_ = rt.Close(context.Background())
		if err := regCtx.Err(); err != nil {
			return err
		}
		return ErrNotRegistered
	}
	c.runtime = rt
	c.state = "running"
	c.code = "ready"
	c.mu.Unlock()
	established = true
	go c.observeStack(rt)

	reg, _ := rt.core.RegistrationSnapshot()
	c.emitEvent(Event{
		Kind:           EventRegistrationState,
		State:          "registered",
		Code:           "ready",
		LocalIP:        rt.localIP,
		PDNFamily:      rt.pdnFamily,
		AssociatedURIs: swuruntime.CleanStrings(reg.Binding.AssociatedURIs),
	})
	return nil
}

func (c *Client) Unregister(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	c.mu.Lock()
	if c.state == "stopped" && c.runtime == nil && c.startDone == nil {
		c.mu.Unlock()
		return nil
	}
	c.state = "stopping"
	c.code = "closing"
	startCancel := c.startCancel
	startDone := c.startDone
	c.startCancel = nil
	pending := c.pendingDial
	if pending != nil {
		pending.canceled = true
	}
	rt := c.runtime
	active := c.activeCall
	c.activeCall = nil
	c.runtime = nil
	c.mu.Unlock()

	if pending != nil {
		pending.cancel()
		select {
		case <-pending.done:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	if startCancel != nil {
		startCancel()
	}
	if startDone != nil {
		select {
		case <-startDone:
		case <-ctx.Done():
			return ctx.Err()
		}
	}

	var errs []error
	if active != nil {
		if _, err := active.stream.End(ctx); err != nil {
			errs = append(errs, err)
		}
		active.stopPump()
		<-active.pumpDone
	}
	if rt != nil {
		if err := rt.Close(ctx); err != nil {
			errs = append(errs, err)
		}
	}

	c.mu.Lock()
	c.state = "stopped"
	c.code = "stopped"
	c.mu.Unlock()

	c.emitEvent(Event{Kind: EventRegistrationState, State: "stopped", Code: "stopped"})
	return errors.Join(errs...)
}

func (c *Client) Dial(ctx context.Context, callID, callee string) (string, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	callee = strings.TrimSpace(callee)
	if callee == "" {
		return "", fmt.Errorf("%w: callee is empty", ErrInvalidConfig)
	}
	if strings.TrimSpace(callID) == "" {
		callID = "mdd-call-" + rand.Text()
	}

	c.mu.Lock()
	if c.state != "running" || c.runtime == nil || c.runtime.core.Fault() != nil ||
		(c.runtime.peer != nil && c.runtime.peer.NeedsRebind()) {
		c.mu.Unlock()
		return "", ErrNotRegistered
	}
	if c.activeCall != nil || c.pendingDial != nil {
		c.mu.Unlock()
		return "", ErrCallBusy
	}
	codec, err := parseCodec(c.cfg.Codec)
	if err != nil {
		c.mu.Unlock()
		return "", err
	}
	dialCtx, dialCancel := context.WithCancel(ctx)
	pending := &pendingDialState{
		callID: callID,
		cancel: dialCancel,
		done:   make(chan struct{}),
	}
	c.pendingDial = pending
	rt := c.runtime
	c.mu.Unlock()

	defer func() {
		dialCancel()
		c.mu.Lock()
		if c.pendingDial == pending {
			c.pendingDial = nil
		}
		c.mu.Unlock()
		close(pending.done)
	}()

	mediaCall, result, err := swuruntime.StartCallWithRecovery(&rt.core, dialCtx, func(reg runtimehost.IMSRegistrationResult) (*ims.MediaCall, bool, voicehost.OutboundCallResult, error) {
		agent, agentErr := ims.NewOutboundAgent(reg)
		if agentErr != nil {
			return nil, false, voicehost.OutboundCallResult{}, agentErr
		}
		var outboundBinding *imsinbound.OutboundCallBinding
		if rt.inbound != nil {
			outboundBinding = rt.inbound.TrackOutboundCall(callID, agent)
		}
		started, res, callErr := ims.StartMediaCall(dialCtx, agent, rt.stack, ims.MediaCallConfig{
			LocalRTP:  net.JoinHostPort(rt.localIP, "0"),
			LocalRTCP: net.JoinHostPort(rt.localIP, "0"),
			Codec:     codec,
			BufferMS:  c.cfg.MediaBufferMS,
		}, voicehost.OutboundCallRequest{
			DeviceID: rt.deviceID,
			CallID:   callID,
			Callee:   callee,
		})
		if started == nil {
			if outboundBinding != nil {
				outboundBinding.Release()
			}
			return nil, false, res, callErr
		}
		if callErr != nil || !res.Accepted {
			if outboundBinding != nil {
				outboundBinding.Release()
			}
			return started, true, res, callErr
		}
		if outboundBinding != nil {
			outboundBinding.Attach(started)
		}
		return started, true, res, nil
	})

	c.mu.Lock()
	localCanceled := pending.canceled
	c.mu.Unlock()
	if localCanceled {
		if mediaCall != nil {
			_, _ = mediaCall.End(context.Background())
		}
		if err != nil {
			return "", err
		}
		return "", context.Canceled
	}
	if err != nil {
		if mediaCall != nil {
			_, _ = mediaCall.End(context.Background())
		}
		return "", err
	}
	if !result.Accepted || mediaCall == nil {
		return "", fmt.Errorf("call rejected: %s", strings.TrimSpace(result.Reason))
	}

	if err := c.attachOutboundCall(pending, callID, mediaCall, mediaCall.RemoteEnded()); err != nil {
		_, _ = mediaCall.End(context.Background())
		return "", err
	}
	c.emitEvent(Event{Kind: EventCallActive, CallID: callID, Callee: callee})
	return callID, nil
}

func (c *Client) Answer(ctx context.Context, callID string) error {
	if ctx == nil {
		ctx = context.Background()
	}
	callID = strings.TrimSpace(callID)
	c.mu.Lock()
	if c.state != "running" || c.runtime == nil || c.runtime.inbound == nil || c.runtime.core.Fault() != nil {
		c.mu.Unlock()
		return ErrNotRegistered
	}
	if c.activeCall != nil || c.pendingDial != nil {
		c.mu.Unlock()
		return ErrCallBusy
	}
	rt := c.runtime
	c.mu.Unlock()

	if callID == "" {
		if pending, ok := rt.inbound.PendingCall(); ok {
			callID = pending.CallID
		}
	}
	if callID == "" {
		return ErrIncomingNotFound
	}
	call, err := rt.inbound.AnswerCall(ctx, callID, c.cfg.MediaBufferMS)
	if err != nil {
		return err
	}
	if err := c.attachActiveCall(callID, call, call.RemoteEnded()); err != nil {
		_, _ = call.End(context.Background())
		return err
	}
	c.emitEvent(Event{Kind: EventCallActive, CallID: callID})
	return nil
}

func (c *Client) Reject(callID string) error {
	callID = strings.TrimSpace(callID)
	c.mu.Lock()
	rt := c.runtime
	c.mu.Unlock()
	if rt == nil || rt.inbound == nil {
		return ErrNotRegistered
	}
	if callID == "" {
		if pending, ok := rt.inbound.PendingCall(); ok {
			callID = pending.CallID
		}
	}
	if callID == "" {
		return ErrIncomingNotFound
	}
	if err := rt.inbound.RejectCall(callID); err != nil {
		return err
	}
	c.emitEvent(Event{Kind: EventCallEnded, CallID: callID, Code: "rejected", Detail: "local_reject"})
	return nil
}

func (c *Client) Hangup(ctx context.Context, callID string) error {
	if ctx == nil {
		ctx = context.Background()
	}
	callID = strings.TrimSpace(callID)
	c.mu.Lock()
	active := c.activeCall
	if active != nil {
		if callID != "" && active.callID != callID {
			c.mu.Unlock()
			return ErrCallNotFound
		}
		c.activeCall = nil
		c.mu.Unlock()

		_, err := active.stream.End(ctx)
		active.stopPump()
		<-active.pumpDone
		c.emitEvent(Event{Kind: EventCallEnded, CallID: active.callID, Code: "hangup", Detail: "local_hangup"})
		return err
	}
	pending := c.pendingDial
	if pending != nil && (callID == "" || pending.callID == callID) {
		alreadyCanceled := pending.canceled
		pending.canceled = true
		c.mu.Unlock()

		pending.cancel()
		select {
		case <-pending.done:
		case <-ctx.Done():
			return ctx.Err()
		}
		if !alreadyCanceled {
			c.emitEvent(Event{Kind: EventCallEnded, CallID: pending.callID, Code: "hangup", Detail: "local_cancel"})
		}
		return nil
	}
	c.mu.Unlock()
	return ErrCallNotFound
}

func (c *Client) SendDTMF(ctx context.Context, callID, signal string, durationMS int) error {
	if ctx == nil {
		ctx = context.Background()
	}
	c.mu.Lock()
	active := c.activeCall
	if active == nil || (strings.TrimSpace(callID) != "" && active.callID != strings.TrimSpace(callID)) {
		c.mu.Unlock()
		return ErrCallNotFound
	}
	stream := active.stream
	c.mu.Unlock()
	if durationMS <= 0 {
		durationMS = voicehost.DefaultDTMFDurationMS
	}
	_, err := stream.SendDTMF(ctx, strings.ToUpper(strings.TrimSpace(signal)), durationMS)
	return err
}

func (c *Client) SendSMS(ctx context.Context, messageID, recipient, body string) error {
	if ctx == nil {
		ctx = context.Background()
	}
	recipient = strings.TrimSpace(recipient)
	if recipient == "" || body == "" {
		return fmt.Errorf("%w: SMS recipient and body are required", ErrInvalidConfig)
	}
	if strings.TrimSpace(messageID) == "" {
		messageID = "mdd-sms-" + rand.Text()
	}
	c.mu.Lock()
	if c.state != "running" || c.runtime == nil || c.runtime.core.Fault() != nil ||
		(c.runtime.peer != nil && c.runtime.peer.NeedsRebind()) {
		c.mu.Unlock()
		return ErrNotRegistered
	}
	rt := c.runtime
	c.mu.Unlock()

	reg, _ := rt.core.RegistrationSnapshot()
	if !reg.Registered || reg.SMSTransport == nil {
		return ErrNotRegistered
	}
	rt.messaging.SetSMSTransport(reg.SMSTransport)
	_, err := rt.messaging.SendSMSWithOptions(ctx, recipient, body, messaging.SendOptions{MessageID: messageID})
	return err
}

// PushUplinkPCM buffers and writes 8 kHz (or 16 kHz downsampled 2:1) S16LE mono
// PCM into the active VoWiFi call in exact 320-byte (20 ms) frames.
func (c *Client) PushUplinkPCM(sampleRate int, pcm []byte) error {
	if len(pcm) == 0 {
		return nil
	}
	if sampleRate == 0 {
		sampleRate = DefaultSampleRate
	}
	if sampleRate != 8000 && sampleRate != 16000 {
		return fmt.Errorf("%w: unsupported sample rate %d", ErrInvalidConfig, sampleRate)
	}
	if len(pcm)%2 != 0 {
		return fmt.Errorf("%w: PCM byte length must be even", ErrInvalidConfig)
	}

	c.mu.Lock()
	active := c.activeCall
	c.mu.Unlock()
	if active == nil {
		return ErrCallNotFound
	}

	c.pcmMu.Lock()
	defer c.pcmMu.Unlock()

	if sampleRate == 16000 {
		needed := (len(pcm) / 4) * 2
		if cap(c.resampleScratch) < needed {
			c.resampleScratch = make([]byte, needed, max(needed, DefaultPCMFrameBytes*2))
		} else {
			c.resampleScratch = c.resampleScratch[:needed]
		}
		for i, j := 0, 0; i+3 < len(pcm); i, j = i+4, j+2 {
			c.resampleScratch[j] = pcm[i]
			c.resampleScratch[j+1] = pcm[i+1]
		}
		pcm = c.resampleScratch
		if len(pcm) == 0 {
			return nil
		}
	}

	if len(c.pcmBuf) != DefaultPCMFrameBytes {
		c.pcmBuf = make([]byte, DefaultPCMFrameBytes)
	}

	if c.uplinkHead == len(c.uplinkFIFO) {
		c.uplinkHead = 0
		c.uplinkFIFO = c.uplinkFIFO[:0]
	}
	unread := len(c.uplinkFIFO) - c.uplinkHead
	if len(c.uplinkFIFO)+len(pcm) > cap(c.uplinkFIFO) {
		if c.uplinkHead > 0 {
			copy(c.uplinkFIFO, c.uplinkFIFO[c.uplinkHead:])
			c.uplinkFIFO = c.uplinkFIFO[:unread]
			c.uplinkHead = 0
		}
		if unread+len(pcm) > cap(c.uplinkFIFO) {
			newCap := max(cap(c.uplinkFIFO)*2, unread+len(pcm))
			if newCap < DefaultPCMFrameBytes*8 {
				newCap = DefaultPCMFrameBytes * 8
			}
			grown := make([]byte, unread, newCap)
			copy(grown, c.uplinkFIFO[:unread])
			c.uplinkFIFO = grown
			c.uplinkHead = 0
		}
	}
	c.uplinkFIFO = append(c.uplinkFIFO, pcm...)

	for len(c.uplinkFIFO)-c.uplinkHead >= DefaultPCMFrameBytes {
		copy(c.pcmBuf, c.uplinkFIFO[c.uplinkHead:c.uplinkHead+DefaultPCMFrameBytes])
		c.uplinkHead += DefaultPCMFrameBytes
		if c.uplinkHead == len(c.uplinkFIFO) {
			c.uplinkHead = 0
			c.uplinkFIFO = c.uplinkFIFO[:0]
		}
		if _, err := active.stream.WritePCM(c.pcmBuf, time.Now()); err != nil {
			return err
		}
	}
	return nil
}

func (c *Client) attachActiveCall(callID string, stream callStream, remoteEnded <-chan struct{}) error {
	return c.attachOutboundCall(nil, callID, stream, remoteEnded)
}

func (c *Client) attachOutboundCall(pending *pendingDialState, callID string, stream callStream, remoteEnded <-chan struct{}) error {
	pumpCtx, stopPump := context.WithCancel(context.Background())
	active := &activeCallState{
		callID:   callID,
		stream:   stream,
		stopPump: stopPump,
		pumpDone: make(chan struct{}),
	}
	c.mu.Lock()
	if pending != nil && pending.canceled {
		c.mu.Unlock()
		stopPump()
		close(active.pumpDone)
		return context.Canceled
	}
	if c.activeCall != nil {
		c.mu.Unlock()
		stopPump()
		close(active.pumpDone)
		return ErrCallBusy
	}
	if pending != nil && c.pendingDial == pending {
		c.pendingDial = nil
	}
	c.activeCall = active
	c.mu.Unlock()

	c.pcmMu.Lock()
	c.uplinkHead = 0
	c.uplinkFIFO = c.uplinkFIFO[:0]
	c.pcmMu.Unlock()

	if c.cfg.Audio != nil {
		c.cfg.Audio.OnAudioFormat(DefaultSampleRate, 1)
	}

	go func() {
		defer close(active.pumpDone)
		pcmCh := stream.PCM()
		errCh := stream.Errors()
		for {
			select {
			case <-pumpCtx.Done():
				return
			case frame, ok := <-pcmCh:
				if !ok {
					select {
					case <-remoteEnded:
						c.handleRemoteCallEnd(active, "remote_ended")
					default:
					}
					return
				}
				if c.cfg.Audio != nil && len(frame.Data) > 0 {
					c.cfg.Audio.OnDownlinkPCM(frame.Data)
				}
			case <-remoteEnded:
				c.handleRemoteCallEnd(active, "remote_ended")
				return
			case err, ok := <-errCh:
				if ok && err != nil {
					c.handleMediaCallFault(active, err)
					return
				}
				errCh = nil
			}
		}
	}()
	return nil
}

func (c *Client) handleRemoteCallEnd(active *activeCallState, reason string) {
	c.mu.Lock()
	if c.activeCall != active {
		c.mu.Unlock()
		return
	}
	c.activeCall = nil
	c.mu.Unlock()
	active.stopPump()
	c.emitEvent(Event{Kind: EventCallEnded, CallID: active.callID, Code: "ended", Detail: reason})
}

func (c *Client) handleMediaCallFault(active *activeCallState, mediaErr error) {
	c.mu.Lock()
	if c.activeCall != active {
		c.mu.Unlock()
		return
	}
	c.activeCall = nil
	closeTimeout := c.cfg.CloseTimeout
	c.mu.Unlock()

	active.stopPump()
	if closeTimeout <= 0 {
		closeTimeout = 5 * time.Second
	}
	endCtx, cancel := context.WithTimeout(context.Background(), closeTimeout)
	_, _ = active.stream.End(endCtx)
	cancel()

	detail := "media_fault"
	if mediaErr != nil && strings.TrimSpace(mediaErr.Error()) != "" {
		detail = mediaErr.Error()
	}
	c.emitEvent(Event{Kind: EventCallEnded, CallID: active.callID, Code: "failed", Detail: detail})
}

func (c *Client) observeStack(rt *mobileRuntime) {
	rt.core.ObserveStack(rt.stack, func(err error) {
		code := tunnelFaultCode(err)
		shouldEmitRegFailed := false
		var bridgeToClose *clientproxy.Bridge
		c.mu.Lock()
		if c.runtime == rt && c.state == "running" {
			c.state = "failed"
			c.code = code
			c.failedLayer = "tunnel"
			c.failureDetail = err.Error()
			bridgeToClose = rt.proxyBridge
			rt.proxyBridge = nil
			shouldEmitRegFailed = true
		}
		c.mu.Unlock()
		if bridgeToClose != nil {
			_ = bridgeToClose.Close()
		}
		if shouldEmitRegFailed {
			c.emitEvent(Event{Kind: EventRegistrationState, State: "failed", Code: code, Detail: err.Error()})
		}
		c.emitEvent(Event{Kind: EventError, Code: code, Detail: err.Error()})
	})
}

func (c *Client) failStart(regCtx context.Context, layer, code string, err error) error {
	c.mu.Lock()
	if regCtx == nil || regCtx.Err() == nil && c.state == "starting" {
		c.state = "failed"
		c.code = code
		c.failedLayer = layer
		c.failureDetail = err.Error()
	}
	c.mu.Unlock()
	if regCtx == nil || regCtx.Err() == nil {
		c.emitEvent(Event{Kind: EventRegistrationState, State: "failed", Code: code, Detail: err.Error()})
	}
	return err
}

func (c *Client) observePeerPCSCF(epoch uint64, addresses []string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if epoch == c.peerEpoch {
		c.observedPCSCF = append([]string(nil), addresses...)
	}
}

func (c *Client) selectFamilyLocked(attempt uint64) (family string, candidateOffset uint64, pinned bool) {
	if c.selectedFamily != "" {
		return c.selectedFamily, attempt, true
	}
	order := swuruntime.PDNFamilyOrder(c.cfg.PDNFamily, c.cfg.MCC, c.cfg.MNC)
	return order[attempt%uint64(len(order))], attempt / uint64(len(order)), false
}

func (rt *mobileRuntime) Close(ctx context.Context) error {
	if ctx == nil {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(context.Background(), rt.closeTimeout)
		defer cancel()
	}
	var errs []error
	if rt.inbound != nil {
		if err := rt.inbound.Close(ctx); err != nil {
			errs = append(errs, err)
		}
	}
	reg, _ := rt.core.RegistrationSnapshot()
	if reg.Close != nil {
		if err := reg.Close(ctx); err != nil {
			errs = append(errs, err)
		}
	}
	if rt.stack != nil {
		if err := rt.stack.Close(ctx); err != nil {
			errs = append(errs, err)
		}
	}
	if rt.proxyBridge != nil {
		if err := rt.proxyBridge.Close(); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}
