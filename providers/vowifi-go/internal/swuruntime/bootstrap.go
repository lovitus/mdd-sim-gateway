// SPDX-License-Identifier: AGPL-3.0-only

package swuruntime

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"strings"
	"time"

	upstreamswu "github.com/boa-z/vowifi-go/engine/swu"
	"github.com/boa-z/vowifi-go/engine/swu/ikev2"
	"github.com/boa-z/vowifi-go/runtimehost"
	"github.com/boa-z/vowifi-go/runtimehost/identity"
	"github.com/boa-z/vowifi-go/runtimehost/messaging"
	"github.com/boa-z/vowifi-go/runtimehost/simauth"
	"github.com/lovitus/mdd-sim-gateway/providers/vowifi-go/internal/ims"
	"github.com/lovitus/mdd-sim-gateway/providers/vowifi-go/internal/imsinbound"
	"github.com/lovitus/mdd-sim-gateway/providers/vowifi-go/internal/media"
	"github.com/lovitus/mdd-sim-gateway/providers/vowifi-go/internal/outerudp"
	"github.com/lovitus/mdd-sim-gateway/providers/vowifi-go/internal/provider"
	"github.com/lovitus/mdd-sim-gateway/providers/vowifi-go/internal/swupeer"
	"github.com/lovitus/mdd-sim-gateway/providers/vowifi-go/internal/usernet"
)

type SessionConfig struct {
	LineID, DeviceID, TraceID string
	SIMProvider               *simauth.AKAHostProvider
	Prepared                  identity.PreparedSession
	HasExplicitPCSCF          bool
	Profile                   identity.Profile
	ProxyURL                  string
	CandidateOffset           uint64
	ResolveContext            outerudp.ResolveContextFunc
	EffectiveFamily           string
	IMSAPN, IDRMode           string
	IKETimeout                time.Duration
	SIPTimeout                time.Duration
	CloseTimeout              time.Duration
	RekeyMinutes              int
	IKERekeyMinutes           int
	MTU                       int
	SIPNetwork, SIPServer     string
	SIPExpires                int
	Codec                     media.Codec
	UserAgent                 string
	AccessNetworkInfo         string
	VisitedNetworkID          string
	AccessType                string
	UserEqualsPhone           bool
	UpdatePCSCF               func([]string)
	OnPeerAbort               func(code, detail string) error
	CreateMessaging           func(imsi string) (*messaging.Service, *imsinbound.MessageTracker, *imsinbound.Handler, error)
	RequireInboundFlow        bool
	SetupInbound              func(*SessionResult)
	OnStage                   func(stage, localIP, pdnFamily string)
	EnrichRegisterError       func(err error, pcscf []string, stats upstreamswu.PacketTunnelStats) error
}

type SessionResult struct {
	Peer          *swupeer.Responder
	Outer         *outerudp.Transport
	PacketSession *provider.Session
	Stack         *usernet.Stack
	Registration  runtimehost.IMSRegistrationResult
	Messaging     *messaging.Service
	Tracker       *imsinbound.MessageTracker
	Inbound       *imsinbound.Handler
	LocalIP       string
	PDNFamily     string
	ResponderID   string
	EPDGAddr      string
}

type SessionError struct {
	Layer      string
	Code       string
	StatusCode int
	Permanent  bool
	Err        error
	RetryAfter time.Duration
	Outer      *outerudp.Transport
	IsOpenErr  bool
}

func isPermanentSIPRegisterStatus(code int) bool {
	switch code {
	case 403, 404, 405, 410, 420:
		return true
	default:
		return false
	}
}

func (e *SessionError) Error() string { return e.Err.Error() }
func (e *SessionError) Unwrap() error { return e.Err }

func StartSession(ctx context.Context, cfg SessionConfig) (*SessionResult, *SessionError) {
	prepared := cfg.Prepared
	outer, err := outerudp.New(outerudp.Config{
		ProxyURL:        cfg.ProxyURL,
		CandidateOffset: cfg.CandidateOffset,
		ResolveContext:  cfg.ResolveContext,
	})
	if err != nil {
		return nil, &SessionError{Layer: "tunnel", Code: "outer_transport_invalid", Err: err}
	}
	fail := func(layer, code string, err error) (*SessionResult, *SessionError) {
		return nil, &SessionError{Layer: layer, Code: code, Err: err, Outer: outer}
	}

	configuration, selectors := SWUPDNConfiguration(cfg.EffectiveFamily)
	responderID := ResponderIdentity(cfg.IMSAPN, cfg.IDRMode, cfg.Profile.MCC, cfg.Profile.MNC)
	var peer *swupeer.Responder
	swuProvider, err := provider.NewUpstream(upstreamswu.IKEPacketTunnelManagerConfig{
		SIM:                     cfg.SIMProvider,
		Timeout:                 cfg.IKETimeout,
		ChildSARekey:            upstreamswu.ChildSARekeyPolicy{Lifetime: time.Duration(cfg.RekeyMinutes) * time.Minute, Disabled: cfg.RekeyMinutes == 0},
		TransactionalChildRekey: true,
		IKERekeyLifetime:        time.Duration(cfg.IKERekeyMinutes) * time.Minute,
		IKESAInstalled: func(old, next ikev2.InitResult) error {
			if peer == nil {
				return errors.New("peer IKE state unavailable")
			}
			return peer.InstallIKE(old, next)
		},
		IKESARetired: func(old ikev2.InitResult) {
			if peer != nil {
				peer.RetireIKE(old)
			}
		},
		ChildSARekeyDHGroup:        ikev2.DHGroup2048BitMODP,
		ResponderID:                ikev2.Identity{Type: ikev2.IDFQDN, Data: []byte(responderID)},
		InitialContact:             true,
		EAPOnlyAuth:                true,
		ForceUDPEncapsulation:      cfg.ProxyURL != "",
		AllowDeferredResponderAUTH: true,
		DeviceIdentity:             FirstNonEmpty(cfg.Profile.IMEISV, cfg.Profile.IMEI),
		SA:                         SWUIKEProposalForDH(ikev2.DHGroup2048BitMODP),
		InitRunner:                 RunSWUIKEInit,
		AuthRunner: func(authCtx context.Context, authCfg ikev2.FullAuthConfig) (ikev2.FullAuthResult, error) {
			// Retransmit an already encrypted request, never redo its SIM AKA work.
			authCfg.Transport = ikev2.RetransmitTransport{Transport: authCfg.Transport}
			result, authErr := ikev2.RunIKE_AUTH_Full(authCtx, authCfg)
			if authErr == nil {
				peer = swupeer.New(swupeer.Config{
					Init:        authCfg.Init,
					Profile:     cfg.Profile,
					UpdatePCSCF: cfg.UpdatePCSCF,
					OnAbort:     cfg.OnPeerAbort,
				})
			}
			return result, authErr
		},
		PacketSessionFactory: func(pktCfg upstreamswu.PacketSessionConfig) (upstreamswu.TunnelSession, error) {
			if peer == nil {
				return nil, errors.New("authenticated peer IKE state unavailable")
			}
			peer.SetChild(pktCfg.ChildSA.LocalSPI, pktCfg.ChildSA.RemoteSPI)
			pktCfg.ChildSAInstalled = peer.SetChild
			session, sessErr := upstreamswu.NewPacketSession(pktCfg)
			if sessErr != nil {
				return nil, sessErr
			}
			peer.SetOnAuthenticated(session.RecordIKELivenessInbound)
			if serveErr := outer.ServePeerIKE(peer.Handle); serveErr != nil {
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
		return fail("tunnel", "swu_provider_invalid", err)
	}

	packetSession, err := swuProvider.Open(ctx, provider.Config{
		LineID: cfg.LineID, DeviceID: cfg.DeviceID, TraceID: cfg.TraceID,
		IMSI: prepared.Profile.IMSI, MCC: prepared.Profile.MCC, MNC: prepared.Profile.MNC,
		EPDGAddress: prepared.EPDGAddr, CloseTimeout: cfg.CloseTimeout,
	})
	if err != nil {
		_ = CloseBounded(cfg.CloseTimeout, outer.Close)
		code := "swu_open_failed"
		permanent := false
		if errors.Is(err, ikev2.ErrEAPFailure) {
			code = "swu_authentication_failed"
			permanent = true
		}
		return nil, &SessionError{Layer: "tunnel", Code: code, Permanent: permanent, Err: err, Outer: outer, IsOpenErr: true}
	}
	info := packetSession.Info()
	if !cfg.HasExplicitPCSCF && len(info.PCSCFServers) > 0 {
		prepared.PCSCFFQDNs = CleanStrings(info.PCSCFServers)
	}
	localIP, err := netip.ParseAddr(strings.TrimSpace(info.LocalInnerIP))
	if err != nil || !localIP.IsGlobalUnicast() {
		_ = CloseBounded(cfg.CloseTimeout, packetSession.Close)
		return fail("tunnel", "inner_address_invalid", fmt.Errorf("invalid local inner IP %q", info.LocalInnerIP))
	}
	dns, err := ParseDNS(info.DNSServers)
	if err != nil {
		_ = CloseBounded(cfg.CloseTimeout, packetSession.Close)
		return fail("tunnel", "inner_dns_invalid", err)
	}
	res, sessErr := establishIMSOverTunnel(ctx, cfg, packetSession, packetSession.PacketStats, info, localIP, dns, prepared, outer, peer, responderID)
	if sessErr != nil {
		return nil, sessErr
	}
	res.PacketSession = packetSession
	return res, nil
}

func establishIMSOverTunnel(
	ctx context.Context,
	cfg SessionConfig,
	packets usernet.PacketSession,
	statsFn func() upstreamswu.PacketTunnelStats,
	info provider.Info,
	localIP netip.Addr,
	dns []netip.Addr,
	prepared identity.PreparedSession,
	outer *outerudp.Transport,
	peer *swupeer.Responder,
	responderID string,
) (*SessionResult, *SessionError) {
	fail := func(layer, code string, err error) (*SessionResult, *SessionError) {
		return nil, &SessionError{Layer: layer, Code: code, Err: err, Outer: outer}
	}

	stack, err := usernet.Open(ctx, packets, usernet.Config{
		Addresses: []netip.Addr{localIP}, DNS: dns, MTU: cfg.MTU, CloseTimeout: cfg.CloseTimeout,
	})
	if err != nil {
		_ = CloseBounded(cfg.CloseTimeout, packets.Close)
		return fail("tunnel", "userspace_stack_failed", err)
	}
	if cfg.OnStage != nil {
		cfg.OnStage("tunnel_up", localIP.String(), cfg.EffectiveFamily)
	}

	msgService, tracker, inbound, err := cfg.CreateMessaging(prepared.Profile.IMSI)
	if err != nil {
		_ = CloseBounded(cfg.CloseTimeout, stack.Close)
		return fail("messaging", "inbound_handler_failed", err)
	}
	allowTCPUDPFallback := strings.TrimSpace(cfg.SIPNetwork) == "" || strings.HasPrefix(strings.ToLower(strings.TrimSpace(cfg.SIPNetwork)), "tcp")
	registrar, err := ims.NewRegistrar(stack, runtimehost.WireIMSRegistrar{
		Network: cfg.SIPNetwork, ServerAddr: cfg.SIPServer, ContactHost: localIP.String(),
		ContactPort: 5060, Timeout: cfg.SIPTimeout, Expires: cfg.SIPExpires, IncomingHandler: inbound,
		UserAgent: cfg.UserAgent, AccessNetworkInfo: cfg.AccessNetworkInfo,
		VisitedNetworkID: cfg.VisitedNetworkID, AccessType: cfg.AccessType,
		UserEqualsPhone: cfg.UserEqualsPhone, DisableDerivedVisitedNetworkID: true,
		AllowTCPUDPFallback: allowTCPUDPFallback,
		ContactUser:         ContactUser(cfg.LineID, cfg.DeviceID, cfg.TraceID), SMSEnabled: true,
	})
	if err != nil {
		if inbound != nil {
			_ = CloseBounded(cfg.CloseTimeout, inbound.Close)
		}
		_ = CloseBounded(cfg.CloseTimeout, stack.Close)
		return fail("ims", "ims_config_invalid", err)
	}

	tunnel := upstreamswu.TunnelResult{
		Ready: true, Mode: upstreamswu.DataplaneModeUserspace,
		EPDGAddress: info.EPDGAddress, LocalInnerIP: info.LocalInnerIP, RemoteInnerIP: info.RemoteInnerIP,
		DNSServers: append([]string(nil), info.DNSServers...), IKEEstablished: true, IPsecEstablished: true,
	}
	if cfg.OnStage != nil {
		cfg.OnStage("ims_registering", localIP.String(), cfg.EffectiveFamily)
	}
	registration, err := registrar.RegisterIMS(ctx, runtimehost.IMSRegistrationConfig{
		DeviceID: cfg.DeviceID, TraceID: cfg.TraceID,
		Profile: prepared.Profile, Prepared: &prepared, SIM: NewKnownSIM(cfg.SIMProvider, prepared.Profile.IMSI),
		NetworkMode: "vowifi", Dataplane: runtimehost.DataplanePolicy{Mode: upstreamswu.DataplaneModeUserspace},
		Tunnel: tunnel,
	})
	if err != nil || !registration.Registered {
		var stats upstreamswu.PacketTunnelStats
		if statsFn != nil {
			stats = statsFn()
		}
		if inbound != nil {
			_ = CloseBounded(cfg.CloseTimeout, inbound.Close)
		}
		closeErr := CloseBounded(cfg.CloseTimeout, stack.Close)
		if err == nil {
			err = fmt.Errorf("IMS registration rejected: %d %s", registration.StatusCode, strings.TrimSpace(registration.Reason))
		}
		if cfg.EnrichRegisterError != nil {
			err = cfg.EnrichRegisterError(err, info.PCSCFServers, stats)
		}
		return nil, &SessionError{
			Layer:      "ims",
			Code:       "ims_register_failed",
			StatusCode: registration.StatusCode,
			Permanent:  isPermanentSIPRegisterStatus(registration.StatusCode),
			Err:        errors.Join(err, closeErr),
			RetryAfter: max(time.Duration(0), time.Until(registration.RecoveryState.RetryAfterUntil)),
			Outer:      outer,
		}
	}

	res := &SessionResult{
		Peer: peer, Outer: outer, Stack: stack,
		Registration: registration, Messaging: msgService, Tracker: tracker, Inbound: inbound,
		LocalIP: localIP.String(), PDNFamily: cfg.EffectiveFamily, ResponderID: responderID, EPDGAddr: prepared.EPDGAddr,
	}
	if inbound != nil {
		if cfg.Codec != "" {
			inbound.SetPreferredCodec(cfg.Codec)
		}
		if cfg.SetupInbound != nil {
			cfg.SetupInbound(res)
		}
		localTag := ContactUser(cfg.LineID, cfg.DeviceID, cfg.TraceID) + "-inbound"
		if err := inbound.ConfigureVoice(stack, res.LocalIP, registration.Binding.ContactURI, localTag, cfg.UserAgent,
			registration.Profile, registration.Binding, registration.VoiceTransport); err != nil {
			closeSessionOnFailure(cfg.CloseTimeout, registration, stack)
			return fail("voice", "inbound_voice_unavailable", err)
		}
		flow, ok := registration.VoiceTransport.(imsinbound.InboundSIPFlow)
		if !ok && cfg.RequireInboundFlow {
			closeSessionOnFailure(cfg.CloseTimeout, registration, stack)
			return fail("messaging", "inbound_flow_unavailable", errors.New("registered SIP transport cannot serve inbound requests"))
		}
		if ok {
			if err := inbound.Start(flow); err != nil {
				closeSessionOnFailure(cfg.CloseTimeout, registration, stack)
				return fail("messaging", "inbound_flow_failed", err)
			}
		}
	}
	msgService.SetSMSTransport(registration.SMSTransport)
	return res, nil
}

func closeSessionOnFailure(timeout time.Duration, registration runtimehost.IMSRegistrationResult, stack *usernet.Stack) {
	if registration.Close != nil {
		_ = CloseBounded(timeout, registration.Close)
	}
	_ = CloseBounded(timeout, stack.Close)
}
