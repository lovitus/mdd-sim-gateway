// SPDX-License-Identifier: AGPL-3.0-only

package service

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	upstreamswu "github.com/boa-z/vowifi-go/engine/swu"
	"github.com/boa-z/vowifi-go/engine/swu/ikev2"
	"github.com/boa-z/vowifi-go/runtimehost"
	"github.com/boa-z/vowifi-go/runtimehost/carrier"
	"github.com/boa-z/vowifi-go/runtimehost/identity"
	"github.com/boa-z/vowifi-go/runtimehost/messaging"
	"github.com/boa-z/vowifi-go/runtimehost/simauth"
	"github.com/boa-z/vowifi-go/runtimehost/voicehost"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/agentlink"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/providermessages"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/vowifiipc"
	"github.com/lovitus/mdd-sim-gateway/providers/vowifi-go/internal/agentaka"
	"github.com/lovitus/mdd-sim-gateway/providers/vowifi-go/internal/ims"
	"github.com/lovitus/mdd-sim-gateway/providers/vowifi-go/internal/imsinbound"
	"github.com/lovitus/mdd-sim-gateway/providers/vowifi-go/internal/media"
	"github.com/lovitus/mdd-sim-gateway/providers/vowifi-go/internal/outerudp"
	"github.com/lovitus/mdd-sim-gateway/providers/vowifi-go/internal/provider"
	"github.com/lovitus/mdd-sim-gateway/providers/vowifi-go/internal/swupeer"
	"github.com/lovitus/mdd-sim-gateway/providers/vowifi-go/internal/swuruntime"
	"github.com/lovitus/mdd-sim-gateway/providers/vowifi-go/internal/usernet"
)

type UpstreamConfig struct {
	LineID, DeviceID, TraceID string
	Profile                   identity.Profile
	EPDGAddress               string
	PCSCF                     []string
	IMSAPN                    string
	IDRMode                   string
	PDNFamily                 string
	RekeyMinutes              int
	IKERekeyMinutes           int
	ProxyURL                  string
	IMPI, IMPU, IMSDomain     string
	UserAgent                 string
	AccessNetworkInfo         string
	VisitedNetworkID          string
	AccessType                string
	UserEqualsPhone           bool
	AKAAppPreference          string
	Agent                     agentaka.Config
	BrokerURL, BrokerToken    string
	IKETimeout, SIPTimeout    time.Duration
	CloseTimeout              time.Duration
	MTU                       int
	SIPNetwork, SIPServer     string
	SIPExpires                int
	Codec                     string // "AMR" (default), "AMR-WB", "PCMU", "PCMA"
}

type UpstreamFactory struct {
	config          UpstreamConfig
	codec           media.Codec
	mu              sync.Mutex
	sink            messageSinkBinding
	endpointAttempt uint64
	selectedFamily  string
	observedPCSCF   []string
	peerEpoch       uint64
}

type messageSinkBinding struct {
	sink       MessageSink
	providerID string
	generation string
}

func (factory *UpstreamFactory) SetMessageSink(sink MessageSink, providerID, generation string) error {
	if factory == nil || sink == nil || strings.TrimSpace(providerID) == "" || strings.TrimSpace(generation) == "" {
		return errors.New("invalid provider message sink binding")
	}
	factory.mu.Lock()
	factory.sink = messageSinkBinding{sink: sink, providerID: strings.TrimSpace(providerID), generation: strings.TrimSpace(generation)}
	factory.mu.Unlock()
	return nil
}

func NewUpstreamFactory(config UpstreamConfig) (*UpstreamFactory, error) {
	config.LineID = strings.TrimSpace(config.LineID)
	config.DeviceID = strings.TrimSpace(config.DeviceID)
	config.TraceID = strings.TrimSpace(config.TraceID)
	config.EPDGAddress = strings.TrimSpace(config.EPDGAddress)
	config.IMSAPN = strings.ToLower(strings.TrimSpace(config.IMSAPN))
	if config.IMSAPN == "" {
		config.IMSAPN = carrier.DefaultIMSAPN()
	}
	config.IDRMode = strings.ToLower(strings.TrimSpace(config.IDRMode))
	if config.IDRMode == "" {
		config.IDRMode = "apn"
	}
	config.PDNFamily = strings.ToLower(strings.TrimSpace(config.PDNFamily))
	if config.PDNFamily == "" {
		config.PDNFamily = "auto"
	}
	config.ProxyURL = strings.TrimSpace(config.ProxyURL)
	config.BrokerURL = strings.TrimSpace(config.BrokerURL)
	config.SIPNetwork = strings.TrimSpace(config.SIPNetwork)
	config.SIPServer = strings.TrimSpace(config.SIPServer)
	config.UserAgent = strings.TrimSpace(config.UserAgent)
	config.AccessNetworkInfo = strings.TrimSpace(config.AccessNetworkInfo)
	config.VisitedNetworkID = strings.TrimSpace(config.VisitedNetworkID)
	config.AccessType = strings.TrimSpace(config.AccessType)
	applyCarrierSIPDefaults(&config)
	if config.IKETimeout <= 0 {
		config.IKETimeout = 30 * time.Second
	}
	if config.SIPTimeout <= 0 {
		config.SIPTimeout = 15 * time.Second
	}
	if config.CloseTimeout <= 0 {
		config.CloseTimeout = 5 * time.Second
	}
	if config.SIPNetwork == "" {
		config.SIPNetwork = "tcp"
	}
	codecName, err := swuruntime.ParseCodec(config.Codec)
	if err != nil {
		return nil, err
	}
	config.Codec = codecName
	if config.LineID == "" || config.DeviceID == "" || config.Profile.IMSI == "" ||
		config.BrokerURL == "" || len(config.BrokerToken) < 32 || config.IKETimeout > time.Minute ||
		config.SIPTimeout > time.Minute || config.CloseTimeout > 30*time.Second {
		return nil, errors.New("invalid upstream VoWiFi runtime configuration")
	}
	if config.RekeyMinutes < 0 || config.RekeyMinutes > 1440 {
		return nil, errors.New("invalid CHILD-SA rekey period")
	}
	if config.IKERekeyMinutes < 0 || config.IKERekeyMinutes > 1440 {
		return nil, errors.New("invalid IKE-SA rekey period")
	}
	if config.SIPNetwork != "udp" && config.SIPNetwork != "tcp" {
		return nil, errors.New("IMS SIP network must be udp or tcp")
	}
	if config.IDRMode != "apn" && config.IDRMode != "fqdn" {
		return nil, errors.New("VoWiFi IDr mode must be apn or fqdn")
	}
	if config.IDRMode == "fqdn" && (!swuruntime.ExactDigits(config.Profile.MCC, 3, 3) || !swuruntime.ExactDigits(config.Profile.MNC, 2, 3)) {
		return nil, errors.New("VoWiFi FQDN IDr requires an exact MCC and MNC")
	}
	if config.PDNFamily != "auto" && config.PDNFamily != "v4" && config.PDNFamily != "v6" && config.PDNFamily != "dual" {
		return nil, errors.New("VoWiFi PDN family must be auto, v4, v6, or dual")
	}
	if err := validateProxyURL(config.ProxyURL); err != nil {
		return nil, err
	}
	return &UpstreamFactory{config: config, codec: media.Codec(codecName)}, nil
}

func (factory *UpstreamFactory) Start(ctx context.Context) (startedRuntime Runtime, startErr error) {
	if factory == nil {
		return nil, errors.New("nil upstream VoWiFi factory")
	}
	factory.mu.Lock()
	factory.peerEpoch++
	peerEpoch := factory.peerEpoch
	config := factory.config
	codec := factory.codec
	if codec == "" {
		codec = media.CodecAMR
	}
	applyCarrierSIPDefaults(&config)
	if len(factory.observedPCSCF) > 0 {
		config.PCSCF = append([]string(nil), factory.observedPCSCF...)
	}
	sinkBinding := factory.sink
	factory.mu.Unlock()
	effectiveFamily, candidateOffset, pinnedFamily := factory.beginNetworkAttempt()
	established := false
	defer func() { factory.completeNetworkAttempt(effectiveFamily, pinnedFamily, established) }()
	broker := agentlink.BrokerClient{URL: config.BrokerURL, Token: config.BrokerToken}
	authenticator, err := agentaka.New(broker, config.Agent)
	if err != nil {
		return nil, &StageError{Layer: "sim", Code: "agent_aka_invalid", Err: err}
	}
	simProvider := simauth.NewAKAHostProvider(authenticator, nil)
	prepared, err := prepareIdentity(config)
	if err != nil {
		return nil, &StageError{Layer: "sim", Code: "identity_invalid", Err: err}
	}
	var lastOuter *outerudp.Transport
	defer func() {
		var stage *StageError
		if errors.As(startErr, &stage) {
			stage.IKE = outerIKEEvidence(lastOuter)
		}
	}()
	runtime := &upstreamRuntime{
		closeTimeout: config.CloseTimeout,
		deviceID:     config.DeviceID,
		imsi:         prepared.Profile.IMSI,
		pdnFamily:    effectiveFamily,
		codec:        codec,
	}
	res, sessErr := swuruntime.StartSession(ctx, swuruntime.SessionConfig{
		LineID: config.LineID, DeviceID: config.DeviceID, TraceID: config.TraceID,
		SIMProvider: simProvider, Prepared: prepared, HasExplicitPCSCF: len(config.PCSCF) > 0,
		Profile: config.Profile, ProxyURL: config.ProxyURL, CandidateOffset: candidateOffset,
		EffectiveFamily: effectiveFamily, IMSAPN: config.IMSAPN, IDRMode: config.IDRMode,
		IKETimeout: config.IKETimeout, SIPTimeout: config.SIPTimeout, CloseTimeout: config.CloseTimeout,
		RekeyMinutes: config.RekeyMinutes, IKERekeyMinutes: config.IKERekeyMinutes, MTU: config.MTU,
		SIPNetwork: config.SIPNetwork, SIPServer: config.SIPServer, SIPExpires: config.SIPExpires,
		Codec:     codec,
		UserAgent: config.UserAgent, AccessNetworkInfo: config.AccessNetworkInfo,
		VisitedNetworkID: config.VisitedNetworkID, AccessType: config.AccessType, UserEqualsPhone: config.UserEqualsPhone,
		UpdatePCSCF: func(addresses []string) { factory.observePeerPCSCF(peerEpoch, addresses) },
		OnPeerAbort: peerTunnelFailure,
		CreateMessaging: func(imsi string) (*messaging.Service, *imsinbound.MessageTracker, *imsinbound.Handler, error) {
			eventIdentity := func(eventID string, kind providermessages.Kind) providermessages.Event {
				return providermessages.Event{
					SchemaVersion: providermessages.SchemaVersion, EventID: sinkBinding.generation + ":" + eventID,
					LineID: config.LineID, ProviderID: sinkBinding.providerID, ProcessGeneration: sinkBinding.generation,
					Kind: kind, ObservedAt: time.Now().UTC(),
				}
			}
			tracker := newMessageTracker(sinkBinding.sink, eventIdentity)
			messagingService := messaging.NewService(config.DeviceID, imsi, tracker, nil)
			var inbound *imsinbound.Handler
			if sinkBinding.sink != nil {
				var inboundErr error
				inbound, inboundErr = newInboundMessaging(messagingService, tracker, sinkBinding.sink)
				if inboundErr != nil {
					return nil, nil, nil, inboundErr
				}
			}
			return messagingService, tracker, inbound, nil
		},
		RequireInboundFlow: true,
		SetupInbound: func(r *swuruntime.SessionResult) {
			runtime.core.SetRegistration(r.Registration)
			runtime.core.SetMessaging(r.Messaging)
			// New SMS reports follow the registration owner; existing call dialogs
			// retain their original binding and transport.
			r.Inbound.RegistrationSnapshot = func() runtimehost.IMSRegistrationResult {
				reg, _ := runtime.registrationSnapshot()
				return reg
			}
		},
		EnrichRegisterError: imsRegisterDiagnostic,
	})
	if sessErr != nil {
		lastOuter = sessErr.Outer
		if sessErr.IsOpenErr {
			openErr := sessErr.Err
			if lastOuter != nil {
				if endpoint := lastOuter.SelectedRemote(); endpoint != "" {
					openErr = fmt.Errorf("ePDG endpoint %s: %w", endpoint, openErr)
				}
			}
			return nil, swuOpenFailure(openErr)
		}
		return nil, &StageError{Layer: sessErr.Layer, Code: sessErr.Code, Err: sessErr.Err, RetryAfter: sessErr.RetryAfter}
	}
	runtime.core.SetRegistration(res.Registration)
	runtime.core.SetMessaging(res.Messaging)
	runtime.outer, runtime.packetSession, runtime.stack = res.Outer, res.PacketSession, res.Stack
	runtime.localIP, runtime.responderID = res.LocalIP, res.ResponderID
	runtime.messaging, runtime.tracker, runtime.inbound, runtime.peer = res.Messaging, res.Tracker, res.Inbound, res.Peer
	go runtime.observeStack()
	established = true
	return runtime, nil
}

func (factory *UpstreamFactory) observePeerPCSCF(epoch uint64, addresses []string) {
	factory.mu.Lock()
	defer factory.mu.Unlock()
	if epoch == factory.peerEpoch {
		factory.observedPCSCF = append([]string(nil), addresses...)
	}
}

func peerTunnelFailure(code, detail string) error {
	return &StageError{Layer: "tunnel", Code: code, Err: errors.New(detail)}
}

func applyCarrierSIPDefaults(config *UpstreamConfig) {
	if config == nil {
		return
	}
	pani, accessType := swuruntime.ApplyCarrierSIPDefaults(config.Profile.MCC, config.Profile.MNC, config.Profile.IMSI, config.Agent.CardID)
	if strings.TrimSpace(config.AccessNetworkInfo) == "" && pani != "" {
		config.AccessNetworkInfo = pani
	}
	if strings.TrimSpace(config.AccessType) == "" && accessType != "" {
		config.AccessType = accessType
	}
}

func swuOpenFailure(err error) *StageError {
	code := "swu_open_failed"
	if errors.Is(err, ikev2.ErrNotifyAuthenticationFailed) || errors.Is(err, ikev2.ErrEAPFailure) {
		code = "swu_authentication_failed"
	} else if errors.Is(err, outerudp.ErrProxyDNSUnavailable) {
		code = "swu_proxy_dns_unavailable"
	}
	return &StageError{Layer: "tunnel", Code: code, Err: err}
}

func (factory *UpstreamFactory) beginNetworkAttempt() (family string, candidateOffset uint64, pinned bool) {
	factory.mu.Lock()
	defer factory.mu.Unlock()
	attempt := factory.endpointAttempt
	factory.endpointAttempt++
	if factory.selectedFamily != "" {
		return factory.selectedFamily, attempt, true
	}
	family, candidateOffset = swuruntime.PDNAttempt(factory.config.PDNFamily, factory.config.Profile.MCC, factory.config.Profile.MNC, attempt)
	return family, candidateOffset, false
}

func (factory *UpstreamFactory) completeNetworkAttempt(family string, pinned, success bool) {
	factory.mu.Lock()
	defer factory.mu.Unlock()
	if success {
		factory.selectedFamily = family
	} else if pinned && factory.selectedFamily == family {
		factory.selectedFamily = ""
	}
}

func imsRegisterDiagnostic(err error, pcscf []string, stats upstreamswu.PacketTunnelStats) error {
	targets := strings.Join(swuruntime.CleanStrings(pcscf), ",")
	if targets == "" {
		targets = "<none>"
	}
	return fmt.Errorf(
		"P-CSCF candidates %s; SWu packets tx_inner=%d tx_esp=%d rx_esp=%d rx_inner=%d tx_errors=%d rx_errors=%d invalid_drops=%d replay_drops=%d: %w",
		targets,
		stats.OutboundInnerPackets, stats.OutboundESPPackets,
		stats.InboundESPPackets, stats.InboundInnerPackets,
		stats.OutboundErrors, stats.InboundErrors,
		stats.InvalidDrops, stats.ReplayDrops,
		err,
	)
}

func validateProxyURL(value string) error {
	if value == "" {
		return nil
	}
	parsed, err := url.Parse(value)
	if err != nil || parsed.Scheme != "socks5" || parsed.Hostname() == "" || parsed.Port() == "" ||
		parsed.Path != "" || parsed.RawQuery != "" || parsed.Fragment != "" {
		return errors.New("VoWiFi proxy must be an exact socks5 URL with host and port")
	}
	port, err := strconv.ParseUint(parsed.Port(), 10, 16)
	if err != nil || port == 0 {
		return errors.New("VoWiFi proxy port is invalid")
	}
	if parsed.User != nil {
		password, found := parsed.User.Password()
		if parsed.User.Username() == "" || !found || password == "" {
			return errors.New("VoWiFi proxy credentials are incomplete")
		}
	}
	return nil
}

func prepareIdentity(config UpstreamConfig) (identity.PreparedSession, error) {
	return swuruntime.PrepareIdentity(swuruntime.IdentityConfig{
		DeviceID:         config.DeviceID,
		Profile:          config.Profile,
		EPDGAddress:      config.EPDGAddress,
		PCSCF:            config.PCSCF,
		IMPI:             config.IMPI,
		IMPU:             config.IMPU,
		IMSDomain:        config.IMSDomain,
		AKAAppPreference: config.AKAAppPreference,
	})
}

func closeBounded(timeout time.Duration, close func(context.Context) error) error {
	return swuruntime.CloseBounded(timeout, close)
}

type upstreamRuntime struct {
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
	responderID   string
	codec         media.Codec
	messaging     *messaging.Service
	tracker       *imsinbound.MessageTracker
	inbound       *imsinbound.Handler
}

func (runtime *upstreamRuntime) effectiveCodec() media.Codec {
	if runtime != nil && runtime.codec != "" {
		return runtime.codec
	}
	return media.CodecAMR
}

func outerIKEEvidence(transport *outerudp.Transport) *vowifiipc.IKEExchangeEvidence {
	if transport == nil {
		return nil
	}
	stats := transport.IKEStats()
	return &vowifiipc.IKEExchangeEvidence{RequestsSent: stats.RequestsSent,
		ResponseDatagrams: stats.ResponseDatagrams, ResponseTimeouts: stats.ResponseTimeouts}
}

func (runtime *upstreamRuntime) IKEEvidence() *vowifiipc.IKEExchangeEvidence {
	return outerIKEEvidence(runtime.outer)
}

func (runtime *upstreamRuntime) NetworkSelection() (string, string) {
	return runtime.pdnFamily, runtime.responderID
}

func (runtime *upstreamRuntime) RekeyStatus() *vowifiipc.ChildSARekeyStatus {
	status := swuruntime.ComputeRekeyStatus(runtime.packetSession)
	if status == nil {
		return nil
	}
	return &vowifiipc.ChildSARekeyStatus{
		Enabled:       status.Enabled,
		PeriodMinutes: status.PeriodMinutes,
		Code:          status.Code,
		RetryAt:       status.RetryAt,
	}
}

func (runtime *upstreamRuntime) RecoverRegistration(ctx context.Context) error {
	if runtime.IMSRebindPending() {
		return errors.New("P-CSCF change requires idle runtime recovery")
	}
	_, revision := runtime.registrationSnapshot()
	_, applied, err := runtime.recoverCallRegistration(ctx, revision, 0)
	if err != nil {
		return err
	}
	if !applied {
		return errors.New("IMS registration recovery is unavailable")
	}
	return nil
}

func (runtime *upstreamRuntime) IMSRebindPending() bool { return runtime.peer.NeedsRebind() }

func (runtime *upstreamRuntime) SendMessage(ctx context.Context, request vowifiipc.SendMessageRequest) error {
	registration, _ := runtime.registrationSnapshot()
	if !registration.Registered || registration.SMSTransport == nil {
		return &vowifiipc.OperationError{
			Kind: vowifiipc.ErrorNotReady, Code: "messaging_transport_unavailable", Layer: "messaging",
		}
	}
	messagingService := runtime.messaging
	if messagingService == nil {
		// Narrow unit fixtures constructed before the inbound service existed
		// still exercise the registered upstream transport directly. Production
		// runtimes always install the long-lived service in Start.
		messagingService = messaging.NewService(runtime.deviceID, runtime.imsi, nil, nil)
	}
	messagingService.SetSMSTransport(registration.SMSTransport)
	_, err := messagingService.SendSMSWithOptions(ctx, request.Recipient, request.Body, messaging.SendOptions{MessageID: request.MessageID})
	if err == nil && runtime.tracker != nil {
		if persistErr := runtime.tracker.TakeFailure(request.MessageID); persistErr != nil {
			return &vowifiipc.OperationError{
				Kind: vowifiipc.ErrorFailed, Code: "message_status_persist_failed", Layer: "messaging",
				Detail: "message was submitted but its delivery identity could not be persisted",
			}
		}
	}
	return err
}

func (runtime *upstreamRuntime) StartMediaCall(ctx context.Context, request vowifiipc.StartCallRequest) (VoiceCall, error) {
	codec := runtime.effectiveCodec()
	call, result, err := runtime.startMediaCallWithRecovery(ctx, func(registration runtimehost.IMSRegistrationResult) (VoiceCall, voicehost.OutboundCallResult, error) {
		agent, agentErr := ims.NewOutboundAgent(registration)
		if agentErr != nil {
			return nil, voicehost.OutboundCallResult{}, &StageError{Layer: "voice", Code: "voice_transport_unavailable", Err: agentErr}
		}
		var outboundBinding *imsinbound.OutboundCallBinding
		if runtime.inbound != nil {
			outboundBinding = runtime.inbound.TrackOutboundCall(request.CallID, agent)
		}
		mediaCall, result, err := ims.StartMediaCall(ctx, agent, runtime.stack, ims.MediaCallConfig{
			LocalRTP: net.JoinHostPort(runtime.localIP, "0"), LocalRTCP: net.JoinHostPort(runtime.localIP, "0"),
			Codec: codec, BufferMS: request.MediaBufferMS,
		}, voicehost.OutboundCallRequest{
			DeviceID: runtime.deviceID, CallID: request.CallID, Callee: request.Callee,
		})
		if mediaCall == nil {
			if outboundBinding != nil {
				outboundBinding.Release()
			}
			return nil, result, err // Do not create a typed-nil VoiceCall.
		}
		if err != nil || !result.Accepted {
			if outboundBinding != nil {
				outboundBinding.Release()
			}
			return mediaCall, result, err
		}
		if outboundBinding != nil {
			outboundBinding.Attach(mediaCall)
		}
		return mediaCall, result, err
	})
	if err != nil {
		var stage *StageError
		if errors.As(err, &stage) {
			return call, err
		}
		return call, &StageError{Layer: "voice", Code: "call_start_failed", Err: err}
	}
	if !result.Accepted || call == nil {
		failure := &vowifiipc.OperationError{
			Kind: vowifiipc.ErrorRejected, Code: "call_rejected", Layer: "voice",
			Detail: strings.TrimSpace(result.Reason), RetryAfter: result.RetryAfter,
		}
		if result.RetryAfter > 0 {
			failure.RetryAfterMS = result.RetryAfter.Milliseconds()
		}
		return call, failure
	}
	return call, nil
}

type mediaCallAttempt func(runtimehost.IMSRegistrationResult) (VoiceCall, voicehost.OutboundCallResult, error)

func (runtime *upstreamRuntime) startMediaCallWithRecovery(ctx context.Context, attempt mediaCallAttempt) (VoiceCall, voicehost.OutboundCallResult, error) {
	return swuruntime.StartCallWithRecovery(&runtime.core, ctx, func(reg runtimehost.IMSRegistrationResult) (VoiceCall, bool, voicehost.OutboundCallResult, error) {
		call, res, err := attempt(reg)
		return call, call != nil, res, err
	})
}

func (runtime *upstreamRuntime) recoverCallRegistration(ctx context.Context, failedRevision uint64, retryAfter time.Duration) (runtimehost.IMSRegistrationResult, bool, error) {
	return runtime.core.RecoverCallRegistration(ctx, failedRevision, retryAfter)
}

func (runtime *upstreamRuntime) registrationSnapshot() (runtimehost.IMSRegistrationResult, uint64) {
	return runtime.core.RegistrationSnapshot()
}

func (runtime *upstreamRuntime) PendingIncomingCall() (vowifiipc.PendingIncomingCall, bool) {
	if runtime == nil || runtime.inbound == nil {
		return vowifiipc.PendingIncomingCall{}, false
	}
	pending, found := runtime.inbound.PendingCall()
	if !found {
		return vowifiipc.PendingIncomingCall{}, false
	}
	return vowifiipc.PendingIncomingCall{
		CallID: pending.CallID, Caller: pending.Caller, Callee: pending.Callee, ReceivedAt: pending.ReceivedAt,
	}, true
}

func (runtime *upstreamRuntime) SetIncomingCallAvailability(available func() bool) {
	if runtime != nil && runtime.inbound != nil {
		runtime.inbound.SetCallAvailability(available)
	}
}

func (runtime *upstreamRuntime) AnswerIncomingCall(ctx context.Context, callID string, bufferMS int) (VoiceCall, error) {
	if runtime == nil || runtime.inbound == nil {
		return nil, ims.ErrIncomingCallNotFound
	}
	return runtime.inbound.AnswerCall(ctx, callID, bufferMS)
}

func (runtime *upstreamRuntime) RejectIncomingCall(callID string) error {
	if runtime == nil || runtime.inbound == nil {
		return ims.ErrIncomingCallNotFound
	}
	return runtime.inbound.RejectCall(callID)
}

func (runtime *upstreamRuntime) observeStack() {
	runtime.core.ObserveStack(runtime.stack, nil)
}

func (runtime *upstreamRuntime) Layers() Layers {
	registration, _ := runtime.registrationSnapshot()
	return runtime.registrationLayers(registration)
}

func (runtime *upstreamRuntime) registrationLayers(registration runtimehost.IMSRegistrationResult) Layers {
	ready := vowifiipc.LayerStatus{Condition: vowifiipc.LayerReady, Available: true, Code: "ready"}
	if fault := runtime.core.Fault(); fault != nil {
		code := "userspace_stack_failed"
		if errors.Is(fault, provider.ErrIKELivenessDead) {
			code = "tunnel_liveness_failed"
		}
		if errors.Is(fault, upstreamswu.ErrChildSARetirement) {
			code = "child_sa_retirement_failed"
		}
		if errors.Is(fault, upstreamswu.ErrIKESAReplacement) {
			code = "ike_sa_retirement_failed"
		}
		var stage *StageError
		if errors.As(fault, &stage) && stage.Layer == "tunnel" {
			code = stage.Code
		}
		blocked := vowifiipc.LayerStatus{Condition: vowifiipc.LayerBlocked, Code: code}
		return Layers{Tunnel: vowifiipc.LayerStatus{Condition: vowifiipc.LayerDegraded, Code: code}, IMS: blocked, Voice: blocked, Messaging: blocked}
	}
	if runtime.peer.NeedsRebind() {
		blocked := vowifiipc.LayerStatus{Condition: vowifiipc.LayerBlocked, Code: vowifiipc.PeerPCSCFChanged}
		return Layers{Tunnel: ready, IMS: blocked, Voice: blocked, Messaging: blocked}
	}
	if !registration.Registered {
		code := "ims_not_registered"
		switch {
		case registration.RecoveryState.ConsecutiveFailures > 0:
			code = "ims_recovery_failed"
		case !registration.ExpiresAt.IsZero() && !time.Now().Before(registration.ExpiresAt):
			code = "ims_expired"
		case registration.RecoveryState.InProgress:
			code = "ims_recovering"
		}
		blocked := vowifiipc.LayerStatus{Condition: vowifiipc.LayerBlocked, Code: code}
		return Layers{Tunnel: ready, IMS: blocked, Voice: blocked, Messaging: blocked}
	}
	voice := ready
	if _, err := ims.NewOutboundAgent(registration); err != nil {
		voice = vowifiipc.LayerStatus{Condition: vowifiipc.LayerBlocked, Code: "voice_transport_unavailable"}
	}
	messaging := ready
	if registration.SMSTransport == nil {
		messaging = vowifiipc.LayerStatus{Condition: vowifiipc.LayerBlocked, Code: "messaging_transport_unavailable"}
	} else if runtime.inbound == nil {
		messaging = vowifiipc.LayerStatus{Condition: vowifiipc.LayerBlocked, Code: "messaging_event_sink_unavailable"}
	} else if runtime.inbound.Fault() != nil {
		messaging = vowifiipc.LayerStatus{Condition: vowifiipc.LayerBlocked, Code: "inbound_messaging_failed"}
	}
	return Layers{Tunnel: ready, IMS: ready, Voice: voice, Messaging: messaging}
}

func (runtime *upstreamRuntime) Close(ctx context.Context) error {
	if ctx == nil {
		return closeBounded(runtime.closeTimeout, runtime.Close)
	}
	var inboundErr error
	if runtime.inbound != nil {
		inboundErr = runtime.inbound.Close(ctx)
	}
	var registrationErr error
	registration, _ := runtime.registrationSnapshot()
	if registration.Close != nil {
		registrationErr = registration.Close(ctx)
	}
	stackErr := runtime.stack.Close(ctx)
	return classifyUpstreamClose(registrationErr, inboundErr, stackErr, runtime.stack.Released())
}

func classifyUpstreamClose(registrationErr, inboundErr, stackErr error, stackReleased bool) error {
	failure := errors.Join(registrationErr, inboundErr, stackErr)
	if failure != nil && stackReleased {
		// The userspace stack owns the local packet session, sockets and packet
		// protector. Once it confirms shutdown, SIP, IKE and remote transport
		// errors cannot be repaired by retaining this runtime.
		return &localResourcesReleasedError{cause: failure}
	}
	return failure
}

type localResourcesReleasedError struct{ cause error }

func (failure *localResourcesReleasedError) Error() string      { return failure.cause.Error() }
func (failure *localResourcesReleasedError) Unwrap() error      { return failure.cause }
func (*localResourcesReleasedError) LocalRuntimeReleased() bool { return true }

var _ Factory = (*UpstreamFactory)(nil)
var _ Runtime = (*upstreamRuntime)(nil)
var _ MessagingRuntime = (*upstreamRuntime)(nil)
