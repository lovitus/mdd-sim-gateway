package agentlink

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"
)

type Client struct {
	URL                    string
	Token                  string
	Hello                  Hello
	HTTPClient             *http.Client
	Authenticator          Authenticator
	Modems                 ModemExecutor
	SMSSessionFencing      bool
	PIN                    SIMPINExecutor
	PINConfiguration       bool
	Recovery               ModemRecoveryExecutor
	Media                  ModemMediaExecutor
	Data                   ModemDataExecutor
	Policies               ModemPolicyExecutor
	DeviceDefaults         func(*DeviceDefaults) error
	DeviceDefaultsReset    func()
	RawUSB                 RawUSBExecutor
	EUICC                  EUICCProfileExecutor
	Downloads              EUICCDownloadExecutor
	Discovery              EUICCDiscoveryExecutor
	Notifications          EUICCNotificationExecutor
	Provision              ProvisionExecutor
	ReaderReadback         ReaderReadbackExecutor
	HostHealth             bool
	Events                 ModemEventSource
	HostedLines            HostedLineSource
	HostedTelephony        HostedTelephonyExecutor
	HostedEvents           HostedTelephonyEventSource
	MediaSignals           MediaSignalHandler
	HostedReportEvery      time.Duration
	OperationTimeout       time.Duration
	DialTimeout            time.Duration
	WriteTimeout           time.Duration
	PingEvery              time.Duration
	PingWait               time.Duration
	Connected              func()
	Disconnected           func()
	HealthReported         func()
	Health                 func() TopologySnapshot
	HealthEvery            time.Duration
	ReaderMetadataRecovery bool
	PrepareRestart         func(context.Context, AgentRestartRequest) (func(context.Context) error, error)
	SessionControl         *ClientSessionController
}

const maximumConcurrentRequests = 16

const maximumOperationTimeout = 3 * time.Minute

const smsSubmitOperationTimeout = 130 * time.Second

const euiccDiscoveryOperationTimeout = 120 * time.Second

const euiccNotificationOperationTimeout = 60 * time.Second
const provisionOperationTimeout = 90 * time.Second

const euiccNotificationMutationTimeout = 120 * time.Second

const modemDataPrepareTimeout = 60 * time.Second

const rawUSBStartTimeout = 2 * time.Minute

const defaultHealthEvery = 10 * time.Second

const (
	defaultClientDialTimeout  = 20 * time.Second
	defaultClientWriteTimeout = 15 * time.Second
	defaultClientPingEvery    = 15 * time.Second
	defaultClientPingWait     = 10 * time.Second
)

var ErrKeepaliveTimeout = errors.New("Agent WebSocket keepalive timed out")

const ModemEventRetryEvery = 5 * time.Second

func (client Client) Run(ctx context.Context) (result error) {
	if err := client.validate(); err != nil {
		return err
	}
	headers := make(http.Header)
	headers.Set("Authorization", "Bearer "+client.Token)
	headers.Set("X-MDD-Agent-ID", client.Hello.AgentID)
	capabilities := []string{}
	if client.Events != nil {
		capabilities = append(capabilities, modemEventsFeature)
	}
	if client.Policies != nil {
		capabilities = append(capabilities, modemPolicyFeature)
		capabilities = append(capabilities, modemSIMAPDUPrepareFeature)
	}
	if client.Data != nil {
		capabilities = append(capabilities, modemDataRenewFeature)
		if client.Policies != nil {
			capabilities = append(capabilities, modemDataProbeFeature)
		}
	}
	if client.SMSSessionFencing {
		capabilities = append(capabilities, modemSMSSessionFeature)
	}
	if client.Recovery != nil {
		capabilities = append(capabilities, modemRecoveryFeature)
	}
	if client.PIN != nil {
		capabilities = append(capabilities, simPINFeature)
		if client.PINConfiguration {
			capabilities = append(capabilities, simPINConfigFeature)
		}
	}
	if client.ReaderReadback != nil {
		capabilities = append(capabilities, readerReadbackFeature)
		if scoped, ok := client.ReaderReadback.(ReaderSIMIdentityExecutor); ok && scoped.SupportsReaderSIMIdentity() {
			capabilities = append(capabilities, readerSIMIdentityFeature)
		}
	}
	if client.HostHealth {
		capabilities = append(capabilities, agentHostHealthFeature)
	}
	if client.ReaderMetadataRecovery {
		capabilities = append(capabilities, "reader-metadata-recovery-v1")
	}
	if client.PrepareRestart != nil {
		capabilities = append(capabilities, AgentRestartFeature)
	}
	if client.SessionControl != nil {
		capabilities = append(capabilities, ReaderDetachFeature)
	}
	if client.HostedLines != nil || client.HostedTelephony != nil || client.HostedEvents != nil {
		capabilities = append(capabilities, HostedTelephonyFeature)
	}
	if client.MediaSignals != nil {
		capabilities = append(capabilities, WebRTCMediaFeature)
	}
	if client.DeviceDefaults != nil {
		capabilities = append(capabilities, deviceDefaultsFeature)
		reset := func() {
			if client.DeviceDefaultsReset != nil {
				client.DeviceDefaultsReset()
			} else {
				_ = client.DeviceDefaults(nil)
			}
		}
		reset()
		defer reset()
	}
	if len(capabilities) != 0 {
		headers.Set(agentCapabilitiesHeader, strings.Join(capabilities, ","))
	}
	httpClient := cloneHTTPClient(client.HTTPClient)
	dialContext, cancelDial := context.WithTimeout(ctx, client.dialTimeout())
	socket, upgrade, err := websocket.Dial(dialContext, client.URL, &websocket.DialOptions{
		HTTPClient: httpClient, HTTPHeader: headers,
		CompressionMode: websocket.CompressionDisabled,
	})
	cancelDial()
	if err != nil {
		return fmt.Errorf("connect Agent WSS: %w", err)
	}
	eventsEnabled := upgrade != nil && featureEnabled(upgrade.Header.Get(agentFeaturesHeader), modemEventsFeature)
	policiesEnabled := upgrade != nil && featureEnabled(upgrade.Header.Get(agentFeaturesHeader), modemPolicyFeature)
	simAPDUPrepareEnabled := upgrade != nil && featureEnabled(upgrade.Header.Get(agentFeaturesHeader), modemSIMAPDUPrepareFeature)
	hostHealthEnabled := upgrade != nil && featureEnabled(upgrade.Header.Get(agentFeaturesHeader), agentHostHealthFeature)
	readerDiagnosticEnabled := upgrade != nil && featureEnabled(upgrade.Header.Get(agentFeaturesHeader), readerDiagnosticFeature)
	defaultsEnabled := upgrade != nil && featureEnabled(upgrade.Header.Get(agentFeaturesHeader), deviceDefaultsFeature)
	restartEnabled := upgrade != nil && featureEnabled(upgrade.Header.Get(agentFeaturesHeader), AgentRestartFeature)
	readerDetachEnabled := upgrade != nil && featureEnabled(upgrade.Header.Get(agentFeaturesHeader), ReaderDetachFeature)
	hostedTelephonyEnabled := upgrade != nil && featureEnabled(upgrade.Header.Get(agentFeaturesHeader), HostedTelephonyFeature)
	webrtcMediaEnabled := upgrade != nil && featureEnabled(upgrade.Header.Get(agentFeaturesHeader), WebRTCMediaFeature)
	defer socket.CloseNow()
	socket.SetReadLimit(maximumMessage)
	if err := client.writeBounded(ctx, socket, envelope{Kind: kindHello, Hello: &client.Hello}); err != nil {
		return fmt.Errorf("send Agent hello: %w", err)
	}
	ackContext, cancelAck := context.WithTimeout(ctx, 10*time.Second)
	acknowledgement, err := readEnvelope(ackContext, socket)
	cancelAck()
	if err != nil || acknowledgement.validate() != nil || acknowledgement.Kind != kindHelloAck {
		return errors.New("Core rejected or did not acknowledge Agent hello")
	}
	if client.DeviceDefaults != nil && !defaultsEnabled {
		if err := client.DeviceDefaults(nil); err != nil {
			return errors.New("Agent could not clear unsupported defaults")
		}
	}
	if client.Connected != nil {
		client.Connected()
	}
	var writes sync.Mutex
	var activeSess *activeClientSession
	if client.SessionControl != nil {
		activeSess = &activeClientSession{
			processGeneration: client.Hello.ProcessGeneration,
			detachEnabled:     readerDetachEnabled,
			closed:            make(chan struct{}),
			pending:           make(map[string]chan envelope),
			send: func(sendCtx context.Context, msg envelope) error {
				writes.Lock()
				defer writes.Unlock()
				return client.writeBounded(sendCtx, socket, msg)
			},
		}
		client.SessionControl.attach(activeSess)
		defer client.SessionControl.detach(activeSess)
	}
	reportContext, stopReports := context.WithCancel(ctx)
	var reportDone chan error
	var eventDone chan error
	var hostedReportDone chan error
	var hostedEventDone chan error
	var mediaSignalDone chan error
	pingDone := make(chan error, 1)
	go func() {
		err := client.keepalive(reportContext, socket)
		if err != nil && reportContext.Err() == nil {
			socket.CloseNow()
		}
		pingDone <- err
	}()
	if client.Health != nil {
		reportDone = make(chan error, 1)
		go func() {
			err := client.reportHealth(reportContext, socket, &writes, policiesEnabled, simAPDUPrepareEnabled, hostHealthEnabled, readerDiagnosticEnabled, defaultsEnabled)
			if err != nil && reportContext.Err() == nil {
				socket.CloseNow()
			}
			reportDone <- err
		}()
	}
	if client.Events != nil && eventsEnabled {
		eventDone = make(chan error, 1)
		go func() {
			err := client.reportEvents(reportContext, socket, &writes)
			if err != nil && reportContext.Err() == nil {
				socket.CloseNow()
			}
			eventDone <- err
		}()
	}
	if client.HostedLines != nil && hostedTelephonyEnabled {
		hostedReportDone = make(chan error, 1)
		go func() {
			err := client.reportHostedLines(reportContext, socket, &writes)
			if err != nil && reportContext.Err() == nil {
				socket.CloseNow()
			}
			hostedReportDone <- err
		}()
	}
	if client.HostedEvents != nil && hostedTelephonyEnabled {
		hostedEventDone = make(chan error, 1)
		go func() {
			err := client.reportHostedEvents(reportContext, socket, &writes)
			if err != nil && reportContext.Err() == nil {
				socket.CloseNow()
			}
			hostedEventDone <- err
		}()
	}
	if client.MediaSignals != nil && webrtcMediaEnabled {
		mediaSignalDone = make(chan error, 1)
		go func() {
			err := client.reportMediaSignals(reportContext, socket, &writes)
			if err != nil && reportContext.Err() == nil {
				socket.CloseNow()
			}
			mediaSignalDone <- err
		}()
	}
	defer func() {
		stopReports()
		if err := <-pingDone; err != nil && !errors.Is(err, context.Canceled) {
			result = errors.Join(result, err)
		}
		if reportDone != nil {
			if err := <-reportDone; err != nil && !errors.Is(err, context.Canceled) {
				result = errors.Join(result, fmt.Errorf("Agent health report failed: %w", err))
			}
		}
		if eventDone != nil {
			if err := <-eventDone; err != nil && !errors.Is(err, context.Canceled) {
				result = errors.Join(result, fmt.Errorf("Agent event report failed: %w", err))
			}
		}
		if hostedReportDone != nil {
			if err := <-hostedReportDone; err != nil && !errors.Is(err, context.Canceled) {
				result = errors.Join(result, fmt.Errorf("Agent hosted line report failed: %w", err))
			}
		}
		if hostedEventDone != nil {
			if err := <-hostedEventDone; err != nil && !errors.Is(err, context.Canceled) {
				result = errors.Join(result, fmt.Errorf("Agent telephony event report failed: %w", err))
			}
		}
		if mediaSignalDone != nil {
			if err := <-mediaSignalDone; err != nil && !errors.Is(err, context.Canceled) {
				result = errors.Join(result, fmt.Errorf("Agent media signal report failed: %w", err))
			}
		}
	}()
	var workers sync.WaitGroup
	slots := make(chan struct{}, maximumConcurrentRequests)
	// Dedicated high-priority worker slots for hosted call renew_lease
	// heartbeats so slow dial/answer/SMS operations can never starve the 5 s
	// lease renewal cadence and cause false 15 s physical carrier hangups.
	renewSlots := make(chan struct{}, 8)
	// Low-priority bounded slots for asynchronous WebRTC media_signal frames so
	// ICE candidate bursts never stall renew_lease, hangup, or revocation!
	signalSlots := make(chan struct{}, 4)
	operationParent, cancelOperations := context.WithCancel(ctx)
	defer func() {
		cancelOperations()
		stopReports()
		socket.CloseNow()
		// Keep ownership until even non-cancellable native work has returned.
		workers.Wait()
	}()
	// Publish the loss before waiting for in-flight hardware operations to drain.
	defer func() {
		if client.Disconnected != nil {
			client.Disconnected()
		}
	}()
	for {
		message, err := readEnvelope(ctx, socket)
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return fmt.Errorf("read Agent request: %w", err)
		}
		if err := message.validate(); err != nil {
			_ = socket.Close(websocket.StatusPolicyViolation, "invalid request")
			return errors.New("Core sent an invalid Agent request")
		}
		if message.Kind == kindModemEventAck {
			if client.Events == nil || !eventsEnabled {
				_ = socket.Close(websocket.StatusPolicyViolation, "unexpected event acknowledgement")
				return errors.New("Core sent an unexpected modem event acknowledgement")
			}
			ack := *message.ModemEventAck
			if ack.Accepted {
				err = client.Events.AckModemEvent(ack.EventID)
			} else if !ack.Retryable {
				err = client.Events.RejectModemEvent(ack.EventID, ack.Code)
			}
			if err != nil {
				return fmt.Errorf("apply modem event acknowledgement: %w", err)
			}
			continue
		}
		if message.Kind == kindReaderDetachResponse {
			if activeSess != nil {
				activeSess.deliverResponse(message)
			}
			continue
		}
		if message.Kind == kindAgentRestartRequest {
			request := *message.AgentRestartRequest
			result := AgentRestartResponse{OperationID: request.OperationID, ProcessGeneration: request.ProcessGeneration}
			var commit func(context.Context) error
			switch {
			case !restartEnabled || client.PrepareRestart == nil:
				result.Failure = &RemoteError{Kind: "not_ready", Code: "agent_restart_unavailable"}
			case request.ProcessGeneration != client.Hello.ProcessGeneration:
				result.Failure = &RemoteError{Kind: "conflict", Code: "agent_generation_changed"}
			case len(slots) != 0 || len(renewSlots) != 0:
				result.Failure = &RemoteError{Kind: "conflict", Code: "agent_busy"}
			default:
				checkContext, cancel := context.WithTimeout(ctx, 30*time.Second)
				var prepareErr error
				commit, prepareErr = client.PrepareRestart(checkContext, request)
				cancel()
				if prepareErr != nil || commit == nil {
					result.Failure = &RemoteError{Kind: "conflict", Code: "agent_restart_not_safe"}
				} else {
					result.Accepted = true
				}
			}
			writes.Lock()
			writeErr := client.writeBounded(ctx, socket, envelope{Kind: kindAgentRestartResponse, RequestID: message.RequestID, AgentRestartResult: &result})
			writes.Unlock()
			if writeErr != nil {
				return writeErr
			}
			if !result.Accepted {
				continue
			}
			restartContext, cancel := context.WithTimeout(ctx, 30*time.Second)
			commitErr := commit(restartContext)
			if commitErr == nil {
				<-restartContext.Done()
				commitErr = errors.New("Agent supervisor did not replace the process before the restart deadline")
			}
			cancel()
			return commitErr
		}
		if message.Kind == kindDeviceDefaults {
			if !defaultsEnabled || client.DeviceDefaults == nil {
				return errors.New("Core sent unnegotiated device defaults")
			}
			if err := client.DeviceDefaults(message.DeviceDefaults.Template); err != nil {
				return errors.New("Agent rejected device defaults")
			}
			continue
		}
		if message.Kind == kindHostedLineAck {
			if !hostedTelephonyEnabled || client.HostedLines == nil {
				_ = socket.Close(websocket.StatusPolicyViolation, "unexpected hosted line acknowledgement")
				return errors.New("Core sent an unexpected hosted line acknowledgement")
			}
			client.HostedLines.HandleHostedLineAck(*message.HostedLineAck)
			continue
		}
		if message.Kind == kindTelephonyEventAck {
			if !hostedTelephonyEnabled || client.HostedEvents == nil {
				_ = socket.Close(websocket.StatusPolicyViolation, "unexpected telephony event acknowledgement")
				return errors.New("Core sent an unexpected telephony event acknowledgement")
			}
			ack := *message.TelephonyEventAck
			if ack.Accepted {
				err = client.HostedEvents.AckTelephonyEvent(ack.OriginEventID, ack.CoreMessageID)
			} else if !ack.Retryable {
				err = client.HostedEvents.RejectTelephonyEvent(ack.OriginEventID, ack.Code)
			}
			if err != nil {
				return fmt.Errorf("apply telephony event acknowledgement: %w", err)
			}
			continue
		}
		if message.Kind == kindMediaSignal {
			if !webrtcMediaEnabled || client.MediaSignals == nil {
				_ = socket.Close(websocket.StatusPolicyViolation, "unexpected media signal")
				return errors.New("Core sent an unexpected media signal")
			}
			sig := *message.MediaSignal
			select {
			case signalSlots <- struct{}{}:
				workers.Add(1)
				go func(s MediaSignalMessage) {
					defer workers.Done()
					defer func() { <-signalSlots }()
					sigCtx, cancel := context.WithTimeout(operationParent, 10*time.Second)
					client.MediaSignals.HandleMediaSignal(sigCtx, s)
					cancel()
				}(sig)
			default:
				// Low-priority backpressure: drop excess signaling frame rather than
				// stalling renew_lease/hangup control loop.
			}
			continue
		}
		if message.Kind == kindTelephonyRequest && (!hostedTelephonyEnabled || client.HostedTelephony == nil) {
			_ = socket.Close(websocket.StatusPolicyViolation, "unexpected hosted telephony request")
			return errors.New("Core sent an unexpected hosted telephony request")
		}
		if message.Kind == kindPolicyRequest && (!policiesEnabled || client.Policies == nil) {
			_ = socket.Close(websocket.StatusPolicyViolation, "unexpected modem policy request")
			return errors.New("Core sent an unexpected modem policy request")
		}
		if _, supported := clientKindSpecs[message.Kind]; !supported {
			_ = socket.Close(websocket.StatusPolicyViolation, "invalid request")
			return errors.New("Core sent an invalid Agent request")
		}
		requestID := message.RequestID
		targetSlots := slots
		if message.Kind == kindTelephonyRequest && message.TelephonyRequest != nil &&
			message.TelephonyRequest.Action == TelephonyRenewLease {
			targetSlots = renewSlots
		}
		select {
		case targetSlots <- struct{}{}:
		default:
			writes.Lock()
			writeCtx, cancelWrite := context.WithTimeout(ctx, client.writeTimeout())
			err := client.writeOverload(writeCtx, socket, requestID, message)
			cancelWrite()
			writes.Unlock()
			if err != nil {
				return fmt.Errorf("send Agent overload response: %w", err)
			}
			continue
		}
		workers.Add(1)
		go func(acquired chan struct{}) {
			defer workers.Done()
			defer func() { <-acquired }()
			operationContext, cancel := context.WithTimeout(operationParent, client.timeoutFor(message))
			result := client.execute(operationContext, message)
			cancel()
			writes.Lock()
			defer writes.Unlock()
			result.RequestID = requestID
			if err := client.writeBounded(ctx, socket, result); err != nil {
				socket.CloseNow()
			}
		}(targetSlots)
	}
}

func (client Client) reportEvents(ctx context.Context, socket *websocket.Conn, writes *sync.Mutex) error {
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	lastSent := make(map[string]time.Time)
	for {
		now := time.Now()
		events, err := client.Events.PendingModemEvents(now, 64)
		if err != nil {
			return err
		}
		active := make(map[string]struct{}, len(events))
		for index := range events {
			event := events[index]
			active[event.EventID] = struct{}{}
			if sent := lastSent[event.EventID]; !sent.IsZero() && now.Sub(sent) < ModemEventRetryEvery {
				continue
			}
			writes.Lock()
			err = client.writeBounded(ctx, socket, envelope{Kind: kindModemEvent, ModemEvent: &event})
			writes.Unlock()
			if err != nil {
				return err
			}
			lastSent[event.EventID] = now
		}
		if len(events) < 64 {
			for eventID := range lastSent {
				if _, ok := active[eventID]; !ok {
					delete(lastSent, eventID)
				}
			}
		} else {
			for eventID, sent := range lastSent {
				if _, ok := active[eventID]; !ok && now.Sub(sent) >= ModemEventRetryEvery {
					delete(lastSent, eventID)
				}
			}
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-client.Events.ModemEventWake():
		case <-ticker.C:
		}
	}
}

type clientKindSpec struct {
	timeout  func(message envelope) time.Duration
	overload func(requestID string, message envelope, failure *RemoteError) envelope
	execute  func(client Client, ctx context.Context, message envelope) envelope
}

func (client Client) reportHostedLines(ctx context.Context, socket *websocket.Conn, writes *sync.Mutex) error {
	every := client.HostedReportEvery
	if every <= 0 {
		every = DefaultHostedLineRefreshEvery
	}
	ticker := time.NewTicker(every)
	defer ticker.Stop()
	for {
		if report, ok := client.HostedLines.HostedLineSnapshot(client.Hello.ProcessGeneration); ok {
			writes.Lock()
			err := client.writeBounded(ctx, socket, envelope{Kind: kindHostedLineReport, HostedLineReport: &report})
			writes.Unlock()
			if err != nil {
				return err
			}
		}
		wake := client.HostedLines.HostedLineWake()
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-wake:
		case <-ticker.C:
		}
	}
}

func (client Client) reportHostedEvents(ctx context.Context, socket *websocket.Conn, writes *sync.Mutex) error {
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	lastSent := make(map[string]time.Time)
	for {
		now := time.Now()
		events, err := client.HostedEvents.PendingTelephonyEvents(now, 64)
		if err != nil {
			return err
		}
		active := make(map[string]struct{}, len(events))
		for index := range events {
			event := events[index]
			active[event.OriginEventID] = struct{}{}
			if sent := lastSent[event.OriginEventID]; !sent.IsZero() && now.Sub(sent) < ModemEventRetryEvery {
				continue
			}
			writes.Lock()
			err = client.writeBounded(ctx, socket, envelope{Kind: kindTelephonyEvent, TelephonyEvent: &event})
			writes.Unlock()
			if err != nil {
				return err
			}
			lastSent[event.OriginEventID] = now
		}
		if len(events) < 64 {
			for eventID := range lastSent {
				if _, ok := active[eventID]; !ok {
					delete(lastSent, eventID)
				}
			}
		}
		wake := client.HostedEvents.TelephonyEventWake()
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-wake:
		case <-ticker.C:
		}
	}
}

func (client Client) reportMediaSignals(ctx context.Context, socket *websocket.Conn, writes *sync.Mutex) error {
	outbound := client.MediaSignals.OutboundMediaSignals()
	if outbound == nil {
		<-ctx.Done()
		return ctx.Err()
	}
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case sig, ok := <-outbound:
			if !ok {
				return nil
			}
			if err := sig.Validate(); err != nil {
				continue
			}
			writes.Lock()
			err := client.writeBounded(ctx, socket, envelope{Kind: kindMediaSignal, MediaSignal: &sig})
			writes.Unlock()
			if err != nil && !errors.Is(err, ErrMediaSignalTooLarge) {
				return err
			}
		}
	}
}

var clientKindSpecs = map[string]clientKindSpec{
	kindTelephonyRequest: {
		timeout: func(message envelope) time.Duration {
			if message.TelephonyRequest == nil {
				return 30 * time.Second
			}
			switch message.TelephonyRequest.Action {
			case TelephonySendSMS:
				return smsSubmitOperationTimeout
			case TelephonyDial, TelephonyAnswer:
				return 45 * time.Second
			case TelephonyPrepareMedia, TelephonyObserveStatus:
				return 30 * time.Second
			case TelephonyRenewLease:
				return 0
			default:
				return 15 * time.Second
			}
		},
		overload: func(requestID string, message envelope, failure *RemoteError) envelope {
			request := *message.TelephonyRequest
			result := TelephonyResponse{
				SchemaVersion: SchemaVersion,
				RequestID:     requestID,
				OperationID:   request.OperationID,
				Action:        request.Action,
				LineID:        request.LineID,
				CardID:        request.CardID,
				Fence:         request.Fence,
				Failure:       failure,
			}
			return envelope{Kind: kindTelephonyResponse, RequestID: requestID, TelephonyResult: &result}
		},
		execute: func(client Client, ctx context.Context, message envelope) envelope {
			request := *message.TelephonyRequest
			result := TelephonyResponse{
				SchemaVersion: SchemaVersion,
				RequestID:     message.RequestID,
				OperationID:   request.OperationID,
				Action:        request.Action,
				LineID:        request.LineID,
				CardID:        request.CardID,
				Fence:         request.Fence,
				Failure:       &RemoteError{Kind: "not_ready", Code: "hosted_telephony_unavailable"},
			}
			if client.HostedTelephony != nil {
				result = client.HostedTelephony.ExecuteTelephony(ctx, request)
				if result.SchemaVersion == 0 {
					result.SchemaVersion = SchemaVersion
				}
				result.RequestID = message.RequestID
			}
			if err := result.ValidateFor(message.RequestID, request); err != nil {
				result = TelephonyResponse{
					SchemaVersion: SchemaVersion,
					RequestID:     message.RequestID,
					OperationID:   request.OperationID,
					Action:        request.Action,
					LineID:        request.LineID,
					CardID:        request.CardID,
					Fence:         request.Fence,
					Failure:       &RemoteError{Kind: "failed", Code: "invalid_agent_telephony_result"},
				}
			}
			return envelope{Kind: kindTelephonyResponse, RequestID: message.RequestID, TelephonyResult: &result}
		},
	},
	kindReaderReadbackRequest: {
		overload: func(requestID string, message envelope, failure *RemoteError) envelope {
			request := *message.ReaderReadbackRequest
			result := ReaderReadbackResponse{Scope: request.Scope, OperationID: request.OperationID,
				ProcessGeneration: request.ProcessGeneration, ReaderName: request.ReaderName,
				CardID: request.CardID, SIMSessionGeneration: request.SIMSessionGeneration,
				State: "failed", ErrorCode: failure.Code}
			return envelope{Kind: kindReaderReadbackResponse, RequestID: requestID, ReaderReadbackResult: &result}
		},
		execute: func(client Client, ctx context.Context, message envelope) envelope {
			request := *message.ReaderReadbackRequest
			result := ReaderReadbackResponse{
				Scope:       request.Scope,
				OperationID: request.OperationID, ProcessGeneration: request.ProcessGeneration,
				ReaderName: request.ReaderName, CardID: request.CardID,
				SIMSessionGeneration: request.SIMSessionGeneration, State: "unknown",
				ErrorCode: "reader_readback_unavailable",
			}
			if client.ReaderReadback != nil {
				result = client.ReaderReadback.ReadReader(ctx, request)
			}
			if err := result.ValidateFor(request); err != nil {
				result = ReaderReadbackResponse{
					Scope:       request.Scope,
					OperationID: request.OperationID, ProcessGeneration: request.ProcessGeneration,
					ReaderName: request.ReaderName, CardID: request.CardID,
					SIMSessionGeneration: request.SIMSessionGeneration, State: "failed",
					ErrorCode: "invalid_agent_reader_readback_result",
				}
			}
			return envelope{Kind: kindReaderReadbackResponse, ReaderReadbackResult: &result}
		},
	},
	kindProvisionRequest: {
		timeout: func(envelope) time.Duration { return provisionOperationTimeout },
		overload: func(requestID string, message envelope, _ *RemoteError) envelope {
			request := *message.ProvisionRequest
			result := ProvisionResponse{
				OperationID: request.OperationID, EquipmentID: request.EquipmentID,
				CardID: request.CardID, SIMSessionGeneration: request.SIMSessionGeneration,
				State: ProvisionUnknown, ErrorCode: "agent_operation_limit",
			}
			return envelope{Kind: kindProvisionResponse, RequestID: requestID, ProvisionResult: &result}
		},
		execute: func(client Client, ctx context.Context, message envelope) envelope {
			request := *message.ProvisionRequest
			result := ProvisionResponse{OperationID: request.OperationID, EquipmentID: request.EquipmentID,
				CardID: request.CardID, SIMSessionGeneration: request.SIMSessionGeneration,
				State: ProvisionUnknown, ErrorCode: "provision_unavailable"}
			if request.ReadOnly {
				if reconciler, ok := client.Provision.(ProvisionReconciler); ok {
					result = reconciler.ReconcileProvision(ctx, request)
				} else {
					result.ErrorCode = "provision_reconcile_unavailable"
				}
			} else if client.Provision != nil {
				result = client.Provision.ExecuteProvision(ctx, request)
			}
			return envelope{Kind: kindProvisionResponse, ProvisionResult: &result}
		},
	},
	kindSIMPINRequest: {
		overload: func(requestID string, message envelope, failure *RemoteError) envelope {
			request := *message.SIMPINRequest
			result := SIMPINResponse{OperationID: request.OperationID, CardID: request.CardID, ReaderName: request.ReaderName,
				AttachmentID: request.AttachmentID, EquipmentID: request.EquipmentID, SIMSessionGeneration: request.SIMSessionGeneration,
				Action: request.Action, State: "unavailable", Failure: failure}
			return envelope{Kind: kindSIMPINResponse, RequestID: requestID, SIMPINResult: &result}
		},
		execute: func(client Client, ctx context.Context, message envelope) envelope {
			request := *message.SIMPINRequest
			result := SIMPINResponse{OperationID: request.OperationID, CardID: request.CardID, ReaderName: request.ReaderName, AttachmentID: request.AttachmentID, EquipmentID: request.EquipmentID, SIMSessionGeneration: request.SIMSessionGeneration, Action: request.Action, State: "unavailable", Failure: &RemoteError{Kind: "not_ready", Code: "sim_pin_unavailable"}}
			if client.PIN != nil {
				result = client.PIN.ExecuteSIMPIN(ctx, request)
			}
			if result.OperationID == "" {
				result.OperationID = request.OperationID
			}
			if result.CardID == "" {
				result.CardID = request.CardID
			}
			if result.Action == "" {
				result.Action = request.Action
			}
			return envelope{Kind: kindSIMPINResponse, SIMPINResult: &result}
		},
	},
	kindModemRecoveryRequest: {
		overload: func(requestID string, message envelope, failure *RemoteError) envelope {
			request := *message.ModemRecoveryRequest
			result := ModemRecoveryResponse{OperationID: request.OperationID, EquipmentID: request.EquipmentID,
				CardID: request.CardID, AttachmentID: request.AttachmentID, SIMSessionGeneration: request.SIMSessionGeneration,
				Action: request.Action, State: "unavailable", Failure: failure}
			return envelope{Kind: kindModemRecoveryResponse, RequestID: requestID, ModemRecoveryResult: &result}
		},
		execute: func(client Client, ctx context.Context, message envelope) envelope {
			request := *message.ModemRecoveryRequest
			result := ModemRecoveryResponse{OperationID: request.OperationID, EquipmentID: request.EquipmentID,
				CardID: request.CardID, AttachmentID: request.AttachmentID, SIMSessionGeneration: request.SIMSessionGeneration,
				Action: request.Action, State: "unavailable",
				Failure: &RemoteError{Kind: "not_ready", Code: "modem_recovery_unavailable"}}
			if client.Recovery != nil {
				result = client.Recovery.ExecuteModemRecovery(ctx, request)
			}
			return envelope{Kind: kindModemRecoveryResponse, ModemRecoveryResult: &result}
		},
	},
	kindPolicyRequest: {
		overload: func(requestID string, message envelope, failure *RemoteError) envelope {
			request := *message.PolicyRequest
			result := ModemPolicyResponse{OperationID: request.OperationID, AttachmentID: request.AttachmentID,
				EquipmentID: request.EquipmentID, CardID: request.CardID,
				SIMSessionGeneration: request.SIMSessionGeneration, Failure: failure}
			return envelope{Kind: kindPolicyResponse, RequestID: requestID, PolicyResult: &result}
		},
		execute: func(client Client, ctx context.Context, message envelope) envelope {
			request := *message.PolicyRequest
			result := ModemPolicyResponse{OperationID: request.OperationID, AttachmentID: request.AttachmentID,
				EquipmentID: request.EquipmentID, CardID: request.CardID,
				SIMSessionGeneration: request.SIMSessionGeneration,
				Failure:              &RemoteError{Kind: "not_ready", Code: "modem_policy_unavailable"}}
			if client.Policies != nil {
				result = client.Policies.ExecuteModemPolicy(ctx, request)
			}
			if err := result.ValidateFor(request); err != nil {
				result = ModemPolicyResponse{OperationID: request.OperationID, AttachmentID: request.AttachmentID,
					EquipmentID: request.EquipmentID, CardID: request.CardID,
					SIMSessionGeneration: request.SIMSessionGeneration,
					Failure:              &RemoteError{Kind: "failed", Code: "invalid_agent_policy_result"}}
			}
			return envelope{Kind: kindPolicyResponse, PolicyResult: &result}
		},
	},
	kindRawUSBRequest: {
		timeout: func(message envelope) time.Duration {
			if message.RawUSBRequest != nil && message.RawUSBRequest.Action != RawUSBStop {
				return rawUSBStartTimeout
			}
			return 0
		},
		overload: func(requestID string, message envelope, failure *RemoteError) envelope {
			result := rawUSBResponse(*message.RawUSBRequest)
			result.Failure = failure
			return envelope{Kind: kindRawUSBResponse, RequestID: requestID, RawUSBResult: &result}
		},
		execute: func(client Client, ctx context.Context, message envelope) envelope {
			request := *message.RawUSBRequest
			result := rawUSBResponse(request)
			result.Failure = &RemoteError{Kind: "not_ready", Code: "raw_usb_unavailable"}
			if client.RawUSB != nil {
				result = client.RawUSB.ExecuteRawUSB(ctx, request)
			}
			if err := result.ValidateFor(request); err != nil {
				result = rawUSBResponse(request)
				result.Failure = &RemoteError{Kind: "failed", Code: "invalid_agent_raw_usb_result"}
			}
			return envelope{Kind: kindRawUSBResponse, RawUSBResult: &result}
		},
	},
	kindDataRequest: {
		timeout: func(message envelope) time.Duration {
			if message.DataRequest != nil && message.DataRequest.Action == ModemDataPrepare {
				return modemDataPrepareTimeout
			}
			return 0
		},
		overload: func(requestID string, message envelope, failure *RemoteError) envelope {
			request := *message.DataRequest
			result := ModemDataResponse{
				OperationID: request.OperationID, AttachmentID: request.AttachmentID,
				EquipmentID: request.EquipmentID, CardID: request.CardID,
				SIMSessionGeneration: request.SIMSessionGeneration, SessionID: request.SessionID,
				StreamID: request.StreamID, Failure: failure,
			}
			return envelope{Kind: kindDataResponse, RequestID: requestID, DataResult: &result}
		},
		execute: func(client Client, ctx context.Context, message envelope) envelope {
			request := *message.DataRequest
			result := ModemDataResponse{
				OperationID: request.OperationID, AttachmentID: request.AttachmentID,
				EquipmentID: request.EquipmentID, CardID: request.CardID,
				SIMSessionGeneration: request.SIMSessionGeneration, SessionID: request.SessionID,
				StreamID: request.StreamID,
				Failure:  &RemoteError{Kind: "not_ready", Code: "modem_data_unavailable"},
			}
			if client.Data != nil {
				result = client.Data.ExecuteModemData(ctx, request)
			}
			if err := result.ValidateFor(request); err != nil {
				result = ModemDataResponse{
					OperationID: request.OperationID, AttachmentID: request.AttachmentID,
					EquipmentID: request.EquipmentID, CardID: request.CardID,
					SIMSessionGeneration: request.SIMSessionGeneration, SessionID: request.SessionID,
					StreamID: request.StreamID,
					Failure:  &RemoteError{Kind: "failed", Code: "invalid_agent_data_result"},
				}
			}
			return envelope{Kind: kindDataResponse, DataResult: &result}
		},
	},
	kindNotificationRequest: {
		timeout: func(message envelope) time.Duration {
			if message.NotificationRequest != nil && message.NotificationRequest.Action != "" {
				return euiccNotificationMutationTimeout
			}
			return euiccNotificationOperationTimeout
		},
		overload: func(requestID string, message envelope, failure *RemoteError) envelope {
			request := *message.NotificationRequest
			result := EUICCNotificationResponse{
				OperationID: request.OperationID, SessionGeneration: request.SessionGeneration,
				EID: request.EID, Failure: failure,
			}
			return envelope{Kind: kindNotificationResponse, RequestID: requestID, NotificationResult: &result}
		},
		execute: func(client Client, ctx context.Context, message envelope) envelope {
			request := *message.NotificationRequest
			result := EUICCNotificationResponse{
				OperationID: request.OperationID, SessionGeneration: request.SessionGeneration,
				EID:     request.EID,
				Failure: &RemoteError{Kind: "not_ready", Code: "euicc_notification_inventory_unavailable"},
			}
			if client.Notifications != nil {
				result = client.Notifications.ExecuteEUICCNotification(ctx, request)
			}
			if err := result.ValidateFor(request); err != nil {
				result = EUICCNotificationResponse{
					OperationID: request.OperationID, SessionGeneration: request.SessionGeneration,
					EID:     request.EID,
					Failure: &RemoteError{Kind: "failed", Code: "invalid_agent_euicc_notification_result"},
				}
			}
			return envelope{Kind: kindNotificationResponse, NotificationResult: &result}
		},
	},
	kindDiscoveryRequest: {
		timeout: func(envelope) time.Duration { return euiccDiscoveryOperationTimeout },
		overload: func(requestID string, message envelope, failure *RemoteError) envelope {
			request := *message.DiscoveryRequest
			result := EUICCDiscoveryResponse{
				OperationID: request.OperationID, SessionGeneration: request.SessionGeneration,
				EID: request.EID, Failure: failure,
			}
			return envelope{Kind: kindDiscoveryResponse, RequestID: requestID, DiscoveryResult: &result}
		},
		execute: func(client Client, ctx context.Context, message envelope) envelope {
			request := *message.DiscoveryRequest
			result := EUICCDiscoveryResponse{
				OperationID: request.OperationID, SessionGeneration: request.SessionGeneration,
				EID:     request.EID,
				Failure: &RemoteError{Kind: "not_ready", Code: "euicc_discovery_unavailable"},
			}
			if client.Discovery != nil {
				result = client.Discovery.ExecuteEUICCDiscovery(ctx, request)
			}
			if err := result.ValidateFor(request); err != nil {
				result = EUICCDiscoveryResponse{
					OperationID: request.OperationID, SessionGeneration: request.SessionGeneration,
					EID:     request.EID,
					Failure: &RemoteError{Kind: "failed", Code: "invalid_agent_euicc_discovery_result"},
				}
			}
			return envelope{Kind: kindDiscoveryResponse, DiscoveryResult: &result}
		},
	},
	kindDownloadRequest: {
		overload: func(requestID string, message envelope, failure *RemoteError) envelope {
			request := *message.DownloadRequest
			result := EUICCDownloadResponse{
				OperationID: request.OperationID, SessionGeneration: request.SessionGeneration,
				EID: request.EID, Action: request.Action, Failure: failure,
			}
			return envelope{Kind: kindDownloadResponse, RequestID: requestID, DownloadResult: &result}
		},
		execute: func(client Client, ctx context.Context, message envelope) envelope {
			request := *message.DownloadRequest
			result := EUICCDownloadResponse{
				OperationID: request.OperationID, SessionGeneration: request.SessionGeneration,
				EID: request.EID, Action: request.Action,
				Failure: &RemoteError{Kind: "not_ready", Code: "euicc_download_unavailable"},
			}
			if client.Downloads != nil {
				result = client.Downloads.ExecuteEUICCDownload(ctx, request)
			}
			if err := result.ValidateFor(request); err != nil {
				result = EUICCDownloadResponse{
					OperationID: request.OperationID, SessionGeneration: request.SessionGeneration,
					EID: request.EID, Action: request.Action,
					Failure: &RemoteError{Kind: "failed", Code: "invalid_agent_euicc_download_result"},
				}
			}
			return envelope{Kind: kindDownloadResponse, DownloadResult: &result}
		},
	},
	kindEUICCRequest: {
		overload: func(requestID string, message envelope, failure *RemoteError) envelope {
			request := *message.EUICCRequest
			result := EUICCProfileResponse{
				OperationID: request.OperationID, SessionGeneration: request.SessionGeneration,
				EID: request.EID, ICCID: request.ICCID, Action: request.Action, Failure: failure,
			}
			return envelope{Kind: kindEUICCResponse, RequestID: requestID, EUICCResult: &result}
		},
		execute: func(client Client, ctx context.Context, message envelope) envelope {
			request := *message.EUICCRequest
			result := EUICCProfileResponse{
				OperationID: request.OperationID, SessionGeneration: request.SessionGeneration,
				EID: request.EID, ICCID: request.ICCID, Action: request.Action,
				Failure: &RemoteError{Kind: "not_ready", Code: "euicc_profile_management_unavailable"},
			}
			if client.EUICC != nil {
				result = client.EUICC.ExecuteEUICCProfile(ctx, request)
			}
			if err := result.ValidateFor(request); err != nil {
				result = EUICCProfileResponse{
					OperationID: request.OperationID, SessionGeneration: request.SessionGeneration,
					EID: request.EID, ICCID: request.ICCID, Action: request.Action,
					Failure: &RemoteError{Kind: "failed", Code: "invalid_agent_euicc_result"},
				}
			}
			return envelope{Kind: kindEUICCResponse, EUICCResult: &result}
		},
	},
	kindMediaRequest: {
		overload: func(requestID string, message envelope, failure *RemoteError) envelope {
			request := *message.MediaRequest
			result := ModemMediaResponse{
				OperationID: request.OperationID, AttachmentID: request.AttachmentID,
				EquipmentID: request.EquipmentID, CardID: request.CardID, SessionID: request.SessionID,
				Failure: failure,
			}
			return envelope{Kind: kindMediaResponse, RequestID: requestID, MediaResult: &result}
		},
		execute: func(client Client, ctx context.Context, message envelope) envelope {
			request := *message.MediaRequest
			result := ModemMediaResponse{
				OperationID: request.OperationID, AttachmentID: request.AttachmentID,
				EquipmentID: request.EquipmentID, CardID: request.CardID, SessionID: request.SessionID,
				Failure: &RemoteError{Kind: "not_ready", Code: "modem_media_unavailable"},
			}
			if client.Media != nil {
				result = client.Media.ExecuteModemMedia(ctx, request)
			}
			if err := result.ValidateFor(request); err != nil {
				result = ModemMediaResponse{
					OperationID: request.OperationID, AttachmentID: request.AttachmentID,
					EquipmentID: request.EquipmentID, CardID: request.CardID, SessionID: request.SessionID,
					Failure: &RemoteError{Kind: "failed", Code: "invalid_agent_media_result"},
				}
			}
			return envelope{Kind: kindMediaResponse, MediaResult: &result}
		},
	},
	kindModemRequest: {
		timeout: func(message envelope) time.Duration {
			if message.ModemRequest != nil && message.ModemRequest.Action == ModemSMSSend {
				return smsSubmitOperationTimeout
			}
			return 0
		},
		overload: func(requestID string, message envelope, failure *RemoteError) envelope {
			request := *message.ModemRequest
			result := ModemResponse{
				OperationID: request.OperationID, AttachmentID: request.AttachmentID,
				EquipmentID: request.EquipmentID, CardID: request.CardID, Failure: failure,
			}
			return envelope{Kind: kindModemResponse, RequestID: requestID, ModemResult: &result}
		},
		execute: func(client Client, ctx context.Context, message envelope) envelope {
			request := *message.ModemRequest
			result := ModemResponse{
				OperationID: request.OperationID, AttachmentID: request.AttachmentID,
				EquipmentID: request.EquipmentID, CardID: request.CardID,
				Failure: &RemoteError{Kind: "not_ready", Code: "modem_operations_unavailable"},
			}
			if client.Modems != nil {
				result = client.Modems.ExecuteModem(ctx, request)
			}
			if err := result.ValidateFor(request); err != nil {
				result = ModemResponse{
					OperationID: request.OperationID, AttachmentID: request.AttachmentID,
					EquipmentID: request.EquipmentID, CardID: request.CardID,
					Failure: &RemoteError{Kind: "failed", Code: "invalid_agent_result"},
				}
			}
			return envelope{Kind: kindModemResponse, ModemResult: &result}
		},
	},
	kindAKARequest: {
		overload: func(requestID string, message envelope, failure *RemoteError) envelope {
			request := *message.AKARequest
			result := AKAResponse{
				OperationID: request.OperationID, SessionGeneration: request.SessionGeneration, Failure: failure,
			}
			return envelope{Kind: kindAKAResponse, RequestID: requestID, AKAResult: &result}
		},
		execute: func(client Client, ctx context.Context, message envelope) envelope {
			request := *message.AKARequest
			result := client.Authenticator.AuthenticateAKA(ctx, request)
			if result.OperationID == "" {
				result.OperationID = request.OperationID
			}
			if result.SessionGeneration == "" {
				result.SessionGeneration = request.SessionGeneration
			}
			if err := result.ValidateFor(request); err != nil {
				result = AKAResponse{
					OperationID: request.OperationID, SessionGeneration: request.SessionGeneration,
					Failure: &RemoteError{Kind: "failed", Code: "invalid_agent_result"},
				}
			}
			return envelope{Kind: kindAKAResponse, AKAResult: &result}
		},
	},
}

func (client Client) timeoutFor(message envelope) time.Duration {
	if spec, ok := clientKindSpecs[message.Kind]; ok && spec.timeout != nil {
		if minimum := spec.timeout(message); client.OperationTimeout < minimum {
			return minimum
		}
	}
	return client.OperationTimeout
}

func (client Client) writeOverload(ctx context.Context, socket *websocket.Conn, requestID string, message envelope) error {
	failure := &RemoteError{Kind: "conflict", Code: "agent_operation_limit", Retryable: true}
	spec := clientKindSpecs[message.Kind]
	return writeEnvelope(ctx, socket, spec.overload(requestID, message, failure))
}

func (client Client) execute(ctx context.Context, message envelope) envelope {
	spec := clientKindSpecs[message.Kind]
	return spec.execute(client, ctx, message)
}

func rawUSBResponse(request RawUSBRequest) RawUSBResponse {
	return RawUSBResponse{
		OperationID: request.OperationID, Action: request.Action, Role: request.Role,
		SourceAgentID: request.SourceAgentID, SourceProcessGeneration: request.SourceProcessGeneration,
		AttachmentID: request.AttachmentID, SessionGeneration: request.SessionGeneration,
		EquipmentID: request.EquipmentID, CardID: request.CardID,
		USBSessionID: request.USBSessionID, StreamID: request.StreamID,
	}
}

func (client Client) reportHealth(ctx context.Context, socket *websocket.Conn, writes *sync.Mutex,
	policiesEnabled, simAPDUPrepareEnabled, hostHealthEnabled, readerDiagnosticEnabled, defaultsEnabled bool) error {
	every := client.HealthEvery
	if every == 0 {
		every = defaultHealthEvery
	}
	ticker := time.NewTicker(every)
	defer ticker.Stop()
	var sequence uint64
	lastRevision := ""
	for {
		topology := NormalizeTopology(client.Health())
		if !hostHealthEnabled {
			topology.Host = nil
		}
		if !readerDiagnosticEnabled {
			topology.ReaderDiagnostic = ""
		}
		if !policiesEnabled {
			for index := range topology.Modems {
				topology.Modems[index].Policy = nil
			}
		}
		if !defaultsEnabled {
			for index := range topology.Modems {
				if topology.Modems[index].Policy != nil {
					topology.Modems[index].Policy.Enrollment = nil
				}
			}
		}
		if !simAPDUPrepareEnabled {
			for index := range topology.Modems {
				topology.Modems[index].AT.SIMAPDUOnDemand = false
			}
		}
		revision, err := topology.Revision()
		if err != nil {
			return err
		}
		sequence++
		report := HealthReport{
			SchemaVersion: SchemaVersion, Sequence: sequence, TopologyRevision: revision,
		}
		if revision != lastRevision {
			report.Topology = &topology
		}
		writes.Lock()
		err = client.writeBounded(ctx, socket, envelope{Kind: kindHealth, Health: &report})
		writes.Unlock()
		if err != nil {
			return err
		}
		lastRevision = revision
		if client.HealthReported != nil {
			client.HealthReported()
		}
		var wakeCh <-chan struct{}
		if client.SessionControl != nil {
			wakeCh = client.SessionControl.healthWake
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		case <-wakeCh:
		}
	}
}

func (client Client) dialTimeout() time.Duration {
	if client.DialTimeout > 0 {
		return client.DialTimeout
	}
	return defaultClientDialTimeout
}

func (client Client) writeTimeout() time.Duration {
	if client.WriteTimeout > 0 {
		return client.WriteTimeout
	}
	return defaultClientWriteTimeout
}

func (client Client) pingEvery() time.Duration {
	if client.PingEvery > 0 {
		return client.PingEvery
	}
	return defaultClientPingEvery
}

func (client Client) pingWait() time.Duration {
	if client.PingWait > 0 {
		return client.PingWait
	}
	return defaultClientPingWait
}

func (client Client) writeBounded(ctx context.Context, socket *websocket.Conn, message envelope) error {
	writeCtx, cancel := context.WithTimeout(ctx, client.writeTimeout())
	defer cancel()
	return writeEnvelope(writeCtx, socket, message)
}

func (client Client) keepalive(ctx context.Context, socket *websocket.Conn) error {
	ticker := time.NewTicker(client.pingEvery())
	defer ticker.Stop()
	missed := 0
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
			pingCtx, cancel := context.WithTimeout(ctx, client.pingWait())
			err := socket.Ping(pingCtx)
			cancel()
			if err != nil {
				if ctx.Err() != nil {
					return ctx.Err()
				}
				missed++
				if missed >= 2 {
					return ErrKeepaliveTimeout
				}
				continue
			}
			missed = 0
		}
	}
}

func (client Client) validate() error {
	if len(client.Token) < minimumTokenBytes || client.Authenticator == nil ||
		client.OperationTimeout <= 0 || client.OperationTimeout > maximumOperationTimeout {
		return errors.New("invalid Agent link client configuration")
	}
	if err := client.Hello.Validate(); err != nil {
		return err
	}
	if client.HealthEvery != 0 && (client.HealthEvery < 10*time.Millisecond || client.HealthEvery > time.Minute) {
		return errors.New("invalid Agent health interval")
	}
	if client.SMSSessionFencing && client.Modems == nil {
		return errors.New("SMS session fencing requires a modem executor")
	}
	if client.HostHealth && client.Health == nil {
		return errors.New("Agent host health requires a health reporter")
	}
	parsed, err := url.Parse(client.URL)
	if err != nil || parsed.User != nil || parsed.RawQuery != "" || parsed.Fragment != "" || parsed.Path == "" {
		return errors.New("invalid Agent link URL")
	}
	host := parsed.Hostname()
	if parsed.Scheme == "wss" && host != "" {
		return nil
	}
	if parsed.Scheme != "ws" || net.ParseIP(host) == nil || !net.ParseIP(host).IsLoopback() {
		return errors.New("Agent link requires wss, except literal-loopback ws for local testing")
	}
	return nil
}

func cloneHTTPClient(source *http.Client) *http.Client {
	if source == nil {
		source = http.DefaultClient
	}
	clone := *source
	clone.CheckRedirect = func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}
	return &clone
}
