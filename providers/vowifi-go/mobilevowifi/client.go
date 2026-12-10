// SPDX-License-Identifier: AGPL-3.0-only

package mobilevowifi

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"strings"
	"sync"
	"time"

	swusim "github.com/boa-z/vowifi-go/engine/sim"
	upstreamswu "github.com/boa-z/vowifi-go/engine/swu"
	"github.com/boa-z/vowifi-go/engine/swu/ikev2"
	"github.com/boa-z/vowifi-go/runtimehost"
	"github.com/boa-z/vowifi-go/runtimehost/carrier"
	"github.com/boa-z/vowifi-go/runtimehost/identity"
	"github.com/boa-z/vowifi-go/runtimehost/messaging"
	"github.com/boa-z/vowifi-go/runtimehost/simauth"
	"github.com/boa-z/vowifi-go/runtimehost/voicehost"
	"github.com/lovitus/mdd-sim-gateway/providers/vowifi-go/internal/ims"
	"github.com/lovitus/mdd-sim-gateway/providers/vowifi-go/internal/media"
	"github.com/lovitus/mdd-sim-gateway/providers/vowifi-go/internal/outerudp"
	"github.com/lovitus/mdd-sim-gateway/providers/vowifi-go/internal/provider"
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

type knownSIM struct {
	provider *simauth.AKAHostProvider
	imsi     string
}

func (s *knownSIM) GetIMSI() (string, error) { return s.imsi, nil }
func (s *knownSIM) CalculateAKA(rand16, autn16 []byte) (simauth.AKAResult, error) {
	return s.provider.CalculateAKA(rand16, autn16)
}
func (s *knownSIM) CalculateAKAWithPreference(rand16, autn16 []byte, preference string) (simauth.AKAResult, error) {
	return s.provider.CalculateAKAWithPreference(rand16, autn16, preference)
}
func (*knownSIM) Close() error { return nil }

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

	runtime     *mobileRuntime
	activeCall  *activeCallState
	startCancel context.CancelFunc
	startDone   chan struct{}
	uplinkFIFO  []byte
	pcmMu       sync.Mutex
}

type activeCallState struct {
	callID     string
	stream     callStream
	stopPump   context.CancelFunc
	pumpDone   chan struct{}
}

type mobileRuntime struct {
	peer                 *peerIKEResponder
	outer                *outerudp.Transport
	packetSession        *provider.Session
	stack                *usernet.Stack
	registration         runtimehost.IMSRegistrationResult
	registrationMu       sync.RWMutex
	registrationRevision uint64
	recoveryMu           sync.Mutex
	closeTimeout         time.Duration
	deviceID             string
	imsi                 string
	localIP              string
	pdnFamily            string
	epdgAddress          string
	messaging            *messaging.Service
	inbound              *mobileInboundHandler
	faultMu              sync.Mutex
	fault                error
}

// NewClient validates Config and constructs an idle local VoWiFi client.
func NewClient(cfg Config) (*Client, error) {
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
	pani, accessType := ApplyCarrierSIPDefaults(cfg.MCC, cfg.MNC, cfg.IMSI, cfg.CardID)
	if strings.TrimSpace(cfg.AccessNetworkInfo) == "" && pani != "" {
		cfg.AccessNetworkInfo = pani
	}
	if strings.TrimSpace(cfg.AccessType) == "" && accessType != "" {
		cfg.AccessType = accessType
	}
	return &Client{
		cfg:   cfg,
		state: "stopped",
		code:  "stopped",
	}, nil
}

func parseCodec(value string) (media.Codec, error) {
	switch strings.ToUpper(strings.TrimSpace(value)) {
	case "", "AMR", "AMR-NB":
		return media.CodecAMR, nil
	case "PCMU":
		return media.CodecPCMU, nil
	case "PCMA":
		return media.CodecPCMA, nil
	default:
		return "", fmt.Errorf("%w: unsupported codec %q", ErrInvalidConfig, value)
	}
}

func (c *Client) emitEvent(ev Event) {
	if ev.ObservedAt.IsZero() {
		ev.ObservedAt = time.Now().UTC()
	}
	if c.cfg.OnEvent != nil {
		c.cfg.OnEvent(ev)
	}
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
	}
	if c.runtime != nil && (c.state == "running" || c.state == "failed") {
		if fault := c.runtime.getFault(); fault != nil {
			status.State = "failed"
			status.Code = "tunnel_fault"
			status.FailedLayer = "tunnel"
			status.FailureDetail = fault.Error()
			return status
		}
	}
	if c.runtime != nil && c.state == "running" {
		reg, _ := c.runtime.registrationSnapshot()
		status.TunnelReady = true
		status.IMSRegistered = reg.Registered
		status.LocalIP = c.runtime.localIP
		status.PDNFamily = c.runtime.pdnFamily
		status.EPDGAddress = c.runtime.epdgAddress
		if reg.Registered {
			if _, err := ims.NewOutboundAgent(reg); err == nil {
				status.VoiceAvailable = true
			}
			if reg.SMSTransport != nil && c.runtime.inbound != nil {
				status.MessagingAvailable = true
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
		if fault := rt.getFault(); fault == nil {
			c.mu.Unlock()
			_, err := rt.recoverRegistration(ctx)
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
	prepared, err := prepareIdentity(cfg, observedPCSCF)
	if err != nil {
		return c.failStart(regCtx, "sim", "identity_invalid", err)
	}
	outerCfg := outerudp.Config{CandidateOffset: candidateOffset}
	if cfg.ResolveContext != nil {
		outerCfg.ResolveContext = outerudp.ResolveContextFunc(cfg.ResolveContext)
	}
	outer, err := outerudp.New(outerCfg)
	if err != nil {
		return c.failStart(regCtx, "tunnel", "outer_transport_invalid", err)
	}

	configuration, selectors := swuPDNConfiguration(effectiveFamily)
	responderID := responderIdentity(cfg.IMSAPN, cfg.IDRMode, cfg.MCC, cfg.MNC)
	var peer *peerIKEResponder
	swuProvider, err := provider.NewUpstream(upstreamswu.IKEPacketTunnelManagerConfig{
		SIM:                     simProvider,
		Timeout:                 cfg.IKETimeout,
		ChildSARekey:            upstreamswu.ChildSARekeyPolicy{Lifetime: time.Duration(cfg.RekeyMinutes) * time.Minute, Disabled: cfg.RekeyMinutes == 0},
		TransactionalChildRekey: true,
		IKERekeyLifetime:        time.Duration(cfg.IKERekeyMinutes) * time.Minute,
		IKESAInstalled: func(old, next ikev2.InitResult) error {
			if peer == nil {
				return errors.New("peer IKE state unavailable")
			}
			return peer.installIKE(old, next)
		},
		IKESARetired: func(old ikev2.InitResult) {
			if peer != nil {
				peer.retireIKE(old)
			}
		},
		ChildSARekeyDHGroup: ikev2.DHGroup2048BitMODP,
		ResponderID:         ikev2.Identity{Type: ikev2.IDFQDN, Data: []byte(responderID)},
		InitialContact:      true,
		EAPOnlyAuth:         true,
		SA:                  swuIKEProposalForDH(ikev2.DHGroup2048BitMODP),
		InitRunner:          runSWUIKEInit,
		AuthRunner: func(authCtx context.Context, authCfg ikev2.FullAuthConfig) (ikev2.FullAuthResult, error) {
			authCfg.Transport = ikev2.RetransmitTransport{Transport: authCfg.Transport}
			result, authErr := ikev2.RunIKE_AUTH_Full(authCtx, authCfg)
			if authErr == nil {
				peer = newPeerIKEResponder(authCfg.Init, prepared.Profile, func(addresses []string) {
					c.observePeerPCSCF(peerEpoch, addresses)
				})
			}
			return result, authErr
		},
		PacketSessionFactory: func(pktCfg upstreamswu.PacketSessionConfig) (upstreamswu.TunnelSession, error) {
			if peer == nil {
				return nil, errors.New("authenticated peer IKE state unavailable")
			}
			peer.setChild(pktCfg.ChildSA.LocalSPI, pktCfg.ChildSA.RemoteSPI)
			pktCfg.ChildSAInstalled = peer.setChild
			session, sessErr := upstreamswu.NewPacketSession(pktCfg)
			if sessErr != nil {
				return nil, sessErr
			}
			peer.onAuthenticated = session.RecordIKELivenessInbound
			if serveErr := outer.ServePeerIKE(peer.handle); serveErr != nil {
				_ = session.Close(context.Background())
				return nil, serveErr
			}
			return session, nil
		},
		Configuration: configuration, TSi: selectors, TSr: selectors,
		IKETransportFactory: func(_ upstreamswu.TunnelConfig, transport upstreamswu.IKETransportConfig) (ikev2.InitTransport, error) {
			if bindErr := outer.Bind(transport.RemoteAddr, transport.Timeout); bindErr != nil {
				return nil, bindErr
			}
			return outer, nil
		},
		ESPTransportFactory: func(_ upstreamswu.TunnelConfig, transport upstreamswu.ESPTransportConfig) (upstreamswu.ESPPacketTransport, error) {
			if bindErr := outer.Bind(transport.RemoteAddr, transport.Timeout); bindErr != nil {
				return nil, bindErr
			}
			return outer, nil
		},
	})
	if err != nil {
		_ = outer.Close(context.Background())
		return c.failStart(regCtx, "tunnel", "swu_provider_invalid", err)
	}

	packetSession, err := swuProvider.Open(regCtx, provider.Config{
		LineID: cfg.LineID, DeviceID: cfg.DeviceID, TraceID: cfg.TraceID,
		IMSI: prepared.Profile.IMSI, MCC: prepared.Profile.MCC, MNC: prepared.Profile.MNC,
		EPDGAddress: prepared.EPDGAddr, CloseTimeout: cfg.CloseTimeout,
	})
	if err != nil {
		_ = closeBounded(cfg.CloseTimeout, outer.Close)
		return c.failStart(regCtx, "tunnel", "swu_open_failed", err)
	}
	info := packetSession.Info()
	if len(cfg.PCSCF) == 0 && len(observedPCSCF) == 0 && len(info.PCSCFServers) > 0 {
		prepared.PCSCFFQDNs = cleanStrings(info.PCSCFServers)
	}
	localIP, err := netip.ParseAddr(strings.TrimSpace(info.LocalInnerIP))
	if err != nil || !localIP.IsGlobalUnicast() {
		_ = closeBounded(cfg.CloseTimeout, packetSession.Close)
		return c.failStart(regCtx, "tunnel", "inner_address_invalid", fmt.Errorf("invalid local inner IP %q", info.LocalInnerIP))
	}
	dns, err := parseDNS(info.DNSServers)
	if err != nil {
		_ = closeBounded(cfg.CloseTimeout, packetSession.Close)
		return c.failStart(regCtx, "tunnel", "inner_dns_invalid", err)
	}
	stack, err := usernet.Open(regCtx, packetSession, usernet.Config{
		Addresses: []netip.Addr{localIP}, DNS: dns, MTU: cfg.MTU, CloseTimeout: cfg.CloseTimeout,
	})
	if err != nil {
		_ = closeBounded(cfg.CloseTimeout, packetSession.Close)
		return c.failStart(regCtx, "tunnel", "userspace_stack_failed", err)
	}

	tracker := newMobileMessageTracker(c.emitEvent)
	msgService := messaging.NewService(cfg.DeviceID, prepared.Profile.IMSI, tracker, nil)
	inbound, err := newMobileInboundHandler(msgService, tracker, c.emitEvent)
	if err != nil {
		_ = closeBounded(cfg.CloseTimeout, stack.Close)
		return c.failStart(regCtx, "messaging", "inbound_handler_failed", err)
	}

	registrar, err := ims.NewRegistrar(stack, runtimehost.WireIMSRegistrar{
		Network: cfg.SIPNetwork, ServerAddr: cfg.SIPServer, ContactHost: localIP.String(),
		ContactPort: 5060, Timeout: cfg.SIPTimeout, Expires: cfg.SIPExpires, IncomingHandler: inbound,
		UserAgent: cfg.UserAgent, AccessNetworkInfo: cfg.AccessNetworkInfo,
		VisitedNetworkID: cfg.VisitedNetworkID, AccessType: cfg.AccessType,
		UserEqualsPhone: cfg.UserEqualsPhone, DisableDerivedVisitedNetworkID: true,
		ContactUser: contactUser(cfg.LineID, cfg.DeviceID, cfg.TraceID), SMSEnabled: true,
	})
	if err != nil {
		_ = closeBounded(cfg.CloseTimeout, inbound.Close)
		_ = closeBounded(cfg.CloseTimeout, stack.Close)
		return c.failStart(regCtx, "ims", "ims_config_invalid", err)
	}

	tunnel := upstreamswu.TunnelResult{
		Ready: true, Mode: upstreamswu.DataplaneModeUserspace,
		EPDGAddress: info.EPDGAddress, LocalInnerIP: info.LocalInnerIP, RemoteInnerIP: info.RemoteInnerIP,
		DNSServers: append([]string(nil), info.DNSServers...), IKEEstablished: true, IPsecEstablished: true,
	}
	registration, err := registrar.RegisterIMS(regCtx, runtimehost.IMSRegistrationConfig{
		DeviceID: cfg.DeviceID, TraceID: cfg.TraceID,
		Profile: prepared.Profile, Prepared: &prepared, SIM: &knownSIM{provider: simProvider, imsi: prepared.Profile.IMSI},
		NetworkMode: "vowifi", Dataplane: runtimehost.DataplanePolicy{Mode: upstreamswu.DataplaneModeUserspace},
		Tunnel: tunnel,
	})
	if err != nil || !registration.Registered {
		_ = closeBounded(cfg.CloseTimeout, inbound.Close)
		_ = closeBounded(cfg.CloseTimeout, stack.Close)
		if err == nil {
			err = fmt.Errorf("IMS registration rejected: %d %s", registration.StatusCode, strings.TrimSpace(registration.Reason))
		}
		return c.failStart(regCtx, "ims", "ims_register_failed", err)
	}

	rt := &mobileRuntime{
		peer:          peer,
		outer:         outer,
		packetSession: packetSession,
		stack:         stack,
		registration:  registration,
		closeTimeout:  cfg.CloseTimeout,
		deviceID:      cfg.DeviceID,
		imsi:          prepared.Profile.IMSI,
		localIP:       localIP.String(),
		pdnFamily:     effectiveFamily,
		epdgAddress:   prepared.EPDGAddr,
		messaging:     msgService,
		inbound:       inbound,
	}
	inbound.registrationSnapshot = func() runtimehost.IMSRegistrationResult {
		reg, _ := rt.registrationSnapshot()
		return reg
	}
	localTag := contactUser(cfg.LineID, cfg.DeviceID, cfg.TraceID) + "-inbound"
	if err := inbound.ConfigureVoice(stack, localIP.String(), registration.Binding.ContactURI, localTag, cfg.UserAgent,
		registration.Profile, registration.Binding, registration.VoiceTransport); err != nil {
		_ = rt.Close(context.Background())
		return c.failStart(regCtx, "voice", "inbound_voice_unavailable", err)
	}
	inbound.SetCallAvailability(func() bool {
		c.mu.Lock()
		defer c.mu.Unlock()
		return c.state == "running" && c.runtime == rt && c.activeCall == nil && rt.getFault() == nil && !peer.needsRebind()
	})
	if flow, ok := registration.VoiceTransport.(inboundSIPFlow); ok {
		if err := inbound.Start(flow); err != nil {
			_ = rt.Close(context.Background())
			return c.failStart(regCtx, "messaging", "inbound_flow_failed", err)
		}
	}
	msgService.SetSMSTransport(registration.SMSTransport)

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

	c.emitEvent(Event{
		Kind:      EventRegistrationState,
		State:     "registered",
		Code:      "ready",
		LocalIP:   rt.localIP,
		PDNFamily: rt.pdnFamily,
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
	rt := c.runtime
	active := c.activeCall
	c.activeCall = nil
	c.runtime = nil
	c.mu.Unlock()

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
	if c.state != "running" || c.runtime == nil || c.runtime.getFault() != nil {
		c.mu.Unlock()
		return "", ErrNotRegistered
	}
	if c.activeCall != nil {
		c.mu.Unlock()
		return "", ErrCallBusy
	}
	rt := c.runtime
	c.mu.Unlock()

	reg, _ := rt.registrationSnapshot()
	agent, err := ims.NewOutboundAgent(reg)
	if err != nil {
		return "", err
	}
	codec, err := parseCodec(c.cfg.Codec)
	if err != nil {
		return "", err
	}
	mediaCall, result, err := ims.StartMediaCall(ctx, agent, rt.stack, ims.MediaCallConfig{
		LocalRTP:  net.JoinHostPort(rt.localIP, "0"),
		LocalRTCP: net.JoinHostPort(rt.localIP, "0"),
		Codec:     codec,
		BufferMS:  c.cfg.MediaBufferMS,
	}, voicehost.OutboundCallRequest{
		DeviceID: rt.deviceID,
		CallID:   callID,
		Callee:   callee,
	})
	if err != nil {
		return "", err
	}
	if !result.Accepted || mediaCall == nil {
		return "", fmt.Errorf("call rejected: %s", strings.TrimSpace(result.Reason))
	}

	if err := c.attachActiveCall(callID, mediaCall, nil); err != nil {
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
	if c.state != "running" || c.runtime == nil || c.runtime.inbound == nil || c.runtime.getFault() != nil {
		c.mu.Unlock()
		return ErrNotRegistered
	}
	if c.activeCall != nil {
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
	if active == nil || (callID != "" && active.callID != callID) {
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
	if c.state != "running" || c.runtime == nil || c.runtime.getFault() != nil {
		c.mu.Unlock()
		return ErrNotRegistered
	}
	rt := c.runtime
	c.mu.Unlock()

	reg, _ := rt.registrationSnapshot()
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
	if sampleRate == 16000 {
		downsampled := make([]byte, 0, len(pcm)/2)
		for i := 0; i+3 < len(pcm); i += 4 {
			downsampled = append(downsampled, pcm[i], pcm[i+1])
		}
		pcm = downsampled
	}

	c.mu.Lock()
	active := c.activeCall
	c.mu.Unlock()
	if active == nil {
		return ErrCallNotFound
	}

	c.pcmMu.Lock()
	defer c.pcmMu.Unlock()
	c.uplinkFIFO = append(c.uplinkFIFO, pcm...)
	for len(c.uplinkFIFO) >= DefaultPCMFrameBytes {
		frame := make([]byte, DefaultPCMFrameBytes)
		copy(frame, c.uplinkFIFO[:DefaultPCMFrameBytes])
		c.uplinkFIFO = c.uplinkFIFO[DefaultPCMFrameBytes:]
		if _, err := active.stream.WritePCM(frame, time.Now()); err != nil {
			return err
		}
	}
	return nil
}

func (c *Client) attachActiveCall(callID string, stream callStream, remoteEnded <-chan struct{}) error {
	pumpCtx, stopPump := context.WithCancel(context.Background())
	active := &activeCallState{
		callID:   callID,
		stream:   stream,
		stopPump: stopPump,
		pumpDone: make(chan struct{}),
	}
	c.mu.Lock()
	if c.activeCall != nil {
		c.mu.Unlock()
		stopPump()
		close(active.pumpDone)
		return ErrCallBusy
	}
	c.activeCall = active
	c.mu.Unlock()

	c.pcmMu.Lock()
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
					c.handleRemoteCallEnd(active, err.Error())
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

func (c *Client) observeStack(rt *mobileRuntime) {
	if err, ok := <-rt.stack.Errors(); ok && err != nil {
		rt.faultMu.Lock()
		rt.fault = err
		rt.faultMu.Unlock()
		c.mu.Lock()
		if c.runtime == rt && c.state == "running" {
			c.state = "failed"
			c.code = "tunnel_fault"
			c.failedLayer = "tunnel"
			c.failureDetail = err.Error()
		}
		c.mu.Unlock()
		c.emitEvent(Event{Kind: EventError, Code: "tunnel_fault", Detail: err.Error()})
	}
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

func (rt *mobileRuntime) getFault() error {
	if rt == nil {
		return nil
	}
	rt.faultMu.Lock()
	defer rt.faultMu.Unlock()
	return rt.fault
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
	order := pdnFamilyOrder(c.cfg.PDNFamily, c.cfg.MCC, c.cfg.MNC)
	return order[attempt%uint64(len(order))], attempt / uint64(len(order)), false
}

func (rt *mobileRuntime) registrationSnapshot() (runtimehost.IMSRegistrationResult, uint64) {
	rt.registrationMu.RLock()
	reg := rt.registration
	rev := rt.registrationRevision
	rt.registrationMu.RUnlock()
	if reg.Snapshot != nil {
		reg = reg.Snapshot()
	}
	return reg, rev
}

func (rt *mobileRuntime) recoverRegistration(ctx context.Context) (bool, error) {
	if !rt.recoveryMu.TryLock() {
		return false, runtimehost.ErrIMSRegistrationInProgress
	}
	defer rt.recoveryMu.Unlock()
	reg, rev := rt.registrationSnapshot()
	if reg.Recover == nil {
		return false, nil
	}
	recovered, err := reg.Recover(ctx)
	if err != nil {
		return false, err
	}
	if !recovered.Registered {
		return false, fmt.Errorf("IMS recovery rejected: %d %s", recovered.StatusCode, strings.TrimSpace(recovered.Reason))
	}
	rt.registrationMu.Lock()
	if rt.registrationRevision == rev {
		rt.registration = recovered
		rt.registrationRevision++
	}
	rt.registrationMu.Unlock()
	if rt.messaging != nil && recovered.SMSTransport != nil {
		rt.messaging.SetSMSTransport(recovered.SMSTransport)
	}
	return true, nil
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
	reg, _ := rt.registrationSnapshot()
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
	return errors.Join(errs...)
}

func prepareIdentity(cfg Config, observedPCSCF []string) (identity.PreparedSession, error) {
	prepared, err := identity.PrepareStart(identity.PrepareStartInput{
		DeviceID: cfg.DeviceID,
		Profile: identity.Profile{
			IMSI: cfg.IMSI, MCC: cfg.MCC, MNC: cfg.MNC, IMEI: cfg.IMEI, SMSC: cfg.SMSC,
		},
		RuntimeEPDGOverride: cfg.EPDGAddress,
	})
	if err != nil {
		return identity.PreparedSession{}, err
	}
	if len(cfg.PCSCF) > 0 {
		prepared.PCSCFFQDNs = cleanStrings(cfg.PCSCF)
	} else if len(observedPCSCF) > 0 {
		prepared.PCSCFFQDNs = cleanStrings(observedPCSCF)
	}
	if cfg.IMPI != "" && cfg.IMPU != "" && cfg.IMSDomain != "" {
		prepared.IMSIdentity = identity.IMSIdentityResolution{
			RequestedSource:  identity.IMSIdentitySourceProfile,
			ActualSource:     identity.IMSIdentitySourceProfile,
			AKAAppPreference: firstNonEmpty(cfg.AKAAppPreference, identity.AKAAppPreferenceUSIM),
			Applied:          true,
			IMPI:             strings.TrimSpace(cfg.IMPI),
			IMPU:             strings.TrimSpace(cfg.IMPU),
			Domain:           strings.TrimSpace(cfg.IMSDomain),
		}
	}
	if pref := strings.TrimSpace(cfg.AKAAppPreference); pref != "" {
		prepared.IMSIdentity.AKAAppPreference = pref
	}
	return prepared, nil
}

func pdnFamilyOrder(mode, mcc, mnc string) []string {
	if mode != "auto" {
		return []string{mode}
	}
	preferred := map[string]string{
		"302-220": "v6",
		"234-15":  "dual",
		"234-30":  "v6",
		"234-33":  "v6",
	}
	keys := []string{mcc + "-" + mnc, leftPadDigits(mcc, 3) + "-" + leftPadDigits(mnc, 3), mcc + "-" + strings.TrimLeft(mnc, "0")}
	order := make([]string, 0, 3)
	for _, key := range keys {
		if value := preferred[key]; value != "" {
			order = append(order, value)
			break
		}
	}
	for _, value := range []string{"v6", "dual", "v4"} {
		found := false
		for _, existing := range order {
			found = found || existing == value
		}
		if !found {
			order = append(order, value)
		}
	}
	return order
}

func responderIdentity(apn, mode, mcc, mnc string) string {
	apn = strings.ToLower(strings.TrimSpace(apn))
	if mode != "fqdn" {
		return apn
	}
	return fmt.Sprintf("%s.apn.epc.mnc%s.mcc%s.pub.3gppnetwork.org", apn, leftPadDigits(mnc, 3), leftPadDigits(mcc, 3))
}

func swuPDNConfiguration(family string) (ikev2.Configuration, ikev2.TrafficSelectors) {
	switch family {
	case "v4":
		return ikev2.SWuIPv4ConfigurationRequest(), ikev2.IPv4AnyTrafficSelectors()
	case "dual":
		return ikev2.SWuDualStackConfigurationRequest(), ikev2.DualStackAnyTrafficSelectors()
	default:
		return ikev2.SWuIPv6ConfigurationRequest(), ikev2.IPv6AnyTrafficSelectors()
	}
}

func swuIKEProposalForDH(group uint16) ikev2.SecurityAssociation {
	proposal := func(number uint8, bits, prf, integrity uint16) ikev2.Proposal {
		return ikev2.Proposal{
			Number:     number,
			ProtocolID: ikev2.ProtocolIKE,
			Transforms: []ikev2.Transform{
				{Type: ikev2.TransformENCR, ID: ikev2.ENCR_AES_CBC, Attributes: []ikev2.TransformAttribute{ikev2.KeyLengthAttribute(bits)}},
				{Type: ikev2.TransformPRF, ID: prf},
				{Type: ikev2.TransformINTEG, ID: integrity},
				{Type: ikev2.TransformDHRGroup, ID: group},
			},
		}
	}
	return ikev2.SecurityAssociation{Proposals: []ikev2.Proposal{
		proposal(1, 256, ikev2.PRF_HMAC_SHA2_256, ikev2.INTEG_HMAC_SHA2_256_128),
		proposal(2, 128, ikev2.PRF_HMAC_SHA2_256, ikev2.INTEG_HMAC_SHA2_256_128),
		proposal(3, 256, ikev2.PRF_HMAC_SHA1, ikev2.INTEG_HMAC_SHA1_96),
		proposal(4, 128, ikev2.PRF_HMAC_SHA1, ikev2.INTEG_HMAC_SHA1_96),
	}}
}

func runSWUIKEInit(ctx context.Context, config ikev2.InitConfig) (ikev2.InitResult, error) {
	result, err := ikev2.RunIKE_SA_INIT(ctx, config)
	if err == nil || !shouldFallbackLegacyIKE(err) {
		return result, err
	}
	legacy := config
	legacy.SA = swuIKEProposalForDH(ikev2.DHGroup1024BitMODP)
	legacy.InitiatorSPI = 0
	legacy.NonceI = nil
	legacy.X25519PrivateKey = nil
	return ikev2.RunIKE_SA_INIT(ctx, legacy)
}

func shouldFallbackLegacyIKE(err error) bool {
	if errors.Is(err, ikev2.ErrNotifyNoProposalChosen) {
		return true
	}
	group, ok, parseErr := ikev2.InvalidKEPayloadAlternativeGroupFromError(err)
	return parseErr == nil && ok && group == ikev2.DHGroup1024BitMODP
}

func contactUser(lineID, deviceID, traceID string) string {
	sum := sha256.Sum256([]byte(strings.TrimSpace(lineID) + "\x00" + strings.TrimSpace(deviceID) + "\x00" + strings.TrimSpace(traceID)))
	sum[6] = (sum[6] & 0x0f) | 0x40
	sum[8] = (sum[8] & 0x3f) | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", sum[0:4], sum[4:6], sum[6:8], sum[8:10], sum[10:16])
}

func parseDNS(values []string) ([]netip.Addr, error) {
	out := make([]netip.Addr, 0, len(values))
	for _, value := range values {
		address, err := netip.ParseAddr(strings.TrimSpace(value))
		if err != nil || address.IsUnspecified() {
			return nil, fmt.Errorf("invalid inner DNS address %q", value)
		}
		out = append(out, address)
	}
	return out, nil
}

func cleanStrings(values []string) []string {
	out := make([]string, 0, len(values))
	for _, value := range values {
		if value = strings.TrimSpace(value); value != "" {
			out = append(out, value)
		}
	}
	return out
}

func closeBounded(timeout time.Duration, fn func(context.Context) error) error {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	return fn(ctx)
}

// Keep binary imported for future codec/helper needs without unused warnings.
var _ = binary.LittleEndian
