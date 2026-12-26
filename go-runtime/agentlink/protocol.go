package agentlink

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"strings"

	"github.com/coder/websocket"
)

const (
	agentFeaturesHeader        = "X-MDD-Agent-Features"
	agentCapabilitiesHeader    = "X-MDD-Agent-Capabilities"
	modemEventsFeature         = "modem-events-v1"
	modemPolicyFeature         = "modem-policy-v1"
	modemSIMAPDUPrepareFeature = "modem-sim-apdu-prepare-v1"
	modemDataRenewFeature      = "modem-data-renew-v1"
	modemDataProbeFeature      = "modem-data-policy-probe-v1"
	modemSMSSessionFeature     = "modem-sms-session-v1"
	modemRecoveryFeature       = "modem-recovery-v1"
	simPINFeature              = "sim-pin-v1"
	simPINConfigFeature        = "sim-pin-config-v1"
	readerReadbackFeature      = "reader-readback-v1"
	readerSIMIdentityFeature   = "reader-sim-identity-v1"
	readerDiagnosticFeature    = "reader-diagnostic-v1"
	agentHostHealthFeature     = "agent-host-health-v1"
)

func featureEnabled(header, feature string) bool {
	for _, value := range strings.Split(header, ",") {
		if strings.TrimSpace(value) == feature {
			return true
		}
	}
	return false
}

const (
	kindHello                  = "hello"
	kindHelloAck               = "hello_ack"
	kindAKARequest             = "aka_request"
	kindAKAResponse            = "aka_response"
	kindModemRequest           = "modem_request"
	kindModemResponse          = "modem_response"
	kindSIMPINRequest          = "sim_pin_request"
	kindSIMPINResponse         = "sim_pin_response"
	kindModemRecoveryRequest   = "modem_recovery_request"
	kindModemRecoveryResponse  = "modem_recovery_response"
	kindMediaRequest           = "modem_media_request"
	kindMediaResponse          = "modem_media_response"
	kindDataRequest            = "modem_data_request"
	kindDataResponse           = "modem_data_response"
	kindPolicyRequest          = "modem_policy_request"
	kindPolicyResponse         = "modem_policy_response"
	kindRawUSBRequest          = "raw_usb_request"
	kindRawUSBResponse         = "raw_usb_response"
	kindEUICCRequest           = "euicc_profile_request"
	kindEUICCResponse          = "euicc_profile_response"
	kindDownloadRequest        = "euicc_download_request"
	kindDownloadResponse       = "euicc_download_response"
	kindDiscoveryRequest       = "euicc_discovery_request"
	kindDiscoveryResponse      = "euicc_discovery_response"
	kindNotificationRequest    = "euicc_notification_request"
	kindNotificationResponse   = "euicc_notification_response"
	kindProvisionRequest       = "provision_request"
	kindProvisionResponse      = "provision_response"
	kindReaderReadbackRequest  = "reader_readback_request"
	kindReaderReadbackResponse = "reader_readback_response"
	kindHealth                 = "health"
	kindModemEvent             = "modem_event"
	kindModemEventAck          = "modem_event_ack"
	kindHostedLineReport       = "hosted_line_report"
	kindHostedLineAck          = "hosted_line_ack"
	kindTelephonyRequest       = "telephony_request"
	kindTelephonyResponse      = "telephony_response"
	kindTelephonyEvent         = "telephony_event"
	kindTelephonyEventAck      = "telephony_event_ack"
	kindMediaSignal            = "media_signal"
)

type envelope struct {
	AgentRestartRequest   *AgentRestartRequest       `json:"agent_restart_request,omitempty"`
	AgentRestartResult    *AgentRestartResponse      `json:"agent_restart_response,omitempty"`
	ReaderDetachRequest   *ReaderDetachRequest       `json:"reader_detach_request,omitempty"`
	ReaderDetachResult    *ReaderDetachResponse      `json:"reader_detach_response,omitempty"`
	DeviceDefaults        *deviceDefaultsUpdate      `json:"device_defaults,omitempty"`
	Kind                  string                     `json:"kind"`
	RequestID             string                     `json:"request_id,omitempty"`
	Hello                 *Hello                     `json:"hello,omitempty"`
	AKARequest            *AKARequest                `json:"aka_request,omitempty"`
	AKAResult             *AKAResponse               `json:"aka_response,omitempty"`
	ModemRequest          *ModemRequest              `json:"modem_request,omitempty"`
	ModemResult           *ModemResponse             `json:"modem_response,omitempty"`
	SIMPINRequest         *SIMPINRequest             `json:"sim_pin_request,omitempty"`
	SIMPINResult          *SIMPINResponse            `json:"sim_pin_response,omitempty"`
	ModemRecoveryRequest  *ModemRecoveryRequest      `json:"modem_recovery_request,omitempty"`
	ModemRecoveryResult   *ModemRecoveryResponse     `json:"modem_recovery_response,omitempty"`
	MediaRequest          *ModemMediaRequest         `json:"modem_media_request,omitempty"`
	MediaResult           *ModemMediaResponse        `json:"modem_media_response,omitempty"`
	DataRequest           *ModemDataRequest          `json:"modem_data_request,omitempty"`
	DataResult            *ModemDataResponse         `json:"modem_data_response,omitempty"`
	PolicyRequest         *ModemPolicyRequest        `json:"modem_policy_request,omitempty"`
	PolicyResult          *ModemPolicyResponse       `json:"modem_policy_response,omitempty"`
	RawUSBRequest         *RawUSBRequest             `json:"raw_usb_request,omitempty"`
	RawUSBResult          *RawUSBResponse            `json:"raw_usb_response,omitempty"`
	EUICCRequest          *EUICCProfileRequest       `json:"euicc_profile_request,omitempty"`
	EUICCResult           *EUICCProfileResponse      `json:"euicc_profile_response,omitempty"`
	DownloadRequest       *EUICCDownloadRequest      `json:"euicc_download_request,omitempty"`
	DownloadResult        *EUICCDownloadResponse     `json:"euicc_download_response,omitempty"`
	DiscoveryRequest      *EUICCDiscoveryRequest     `json:"euicc_discovery_request,omitempty"`
	DiscoveryResult       *EUICCDiscoveryResponse    `json:"euicc_discovery_response,omitempty"`
	NotificationRequest   *EUICCNotificationRequest  `json:"euicc_notification_request,omitempty"`
	NotificationResult    *EUICCNotificationResponse `json:"euicc_notification_response,omitempty"`
	ProvisionRequest      *ProvisionRequest          `json:"provision_request,omitempty"`
	ProvisionResult       *ProvisionResponse         `json:"provision_response,omitempty"`
	ReaderReadbackRequest *ReaderReadbackRequest     `json:"reader_readback_request,omitempty"`
	ReaderReadbackResult  *ReaderReadbackResponse    `json:"reader_readback_response,omitempty"`
	Health                *HealthReport              `json:"health,omitempty"`
	ModemEvent            *ModemEvent                `json:"modem_event,omitempty"`
	ModemEventAck         *ModemEventAck             `json:"modem_event_ack,omitempty"`
	HostedLineReport      *HostedLineReport          `json:"hosted_line_report,omitempty"`
	HostedLineAck         *HostedLineAck             `json:"hosted_line_ack,omitempty"`
	TelephonyRequest      *TelephonyRequest          `json:"telephony_request,omitempty"`
	TelephonyResult       *TelephonyResponse         `json:"telephony_response,omitempty"`
	TelephonyEvent        *TelephonyEvent            `json:"telephony_event,omitempty"`
	TelephonyEventAck     *TelephonyEventAck         `json:"telephony_event_ack,omitempty"`
	MediaSignal           *MediaSignalMessage        `json:"media_signal,omitempty"`
}

type kindPayloadSpec struct {
	requireRequestID bool
	allowZeroPayload bool
	present          func(envelope) bool
	validate         func(envelope) error
	invalidMessage   string
}

var kindPayloadSpecs = map[string]kindPayloadSpec{
	kindHello: {
		present:        func(m envelope) bool { return m.Hello != nil },
		validate:       func(m envelope) error { return m.Hello.Validate() },
		invalidMessage: "invalid Agent hello envelope",
	},
	kindHelloAck: {
		allowZeroPayload: true,
		invalidMessage:   "invalid Agent hello acknowledgement envelope",
	},
	kindAKARequest: {
		requireRequestID: true,
		present:          func(m envelope) bool { return m.AKARequest != nil },
		validate:         func(m envelope) error { return m.AKARequest.Validate() },
		invalidMessage:   "invalid AKA request envelope",
	},
	kindAKAResponse: {
		requireRequestID: true,
		present:          func(m envelope) bool { return m.AKAResult != nil },
		invalidMessage:   "invalid AKA response envelope",
	},
	kindModemRequest: {
		requireRequestID: true,
		present:          func(m envelope) bool { return m.ModemRequest != nil },
		validate:         func(m envelope) error { return m.ModemRequest.Validate() },
		invalidMessage:   "invalid modem request envelope",
	},
	kindModemResponse: {
		requireRequestID: true,
		present:          func(m envelope) bool { return m.ModemResult != nil },
		invalidMessage:   "invalid modem response envelope",
	},
	kindSIMPINRequest: {
		requireRequestID: true,
		present:          func(m envelope) bool { return m.SIMPINRequest != nil },
		validate:         func(m envelope) error { return m.SIMPINRequest.Validate() },
		invalidMessage:   "invalid SIM PIN request envelope",
	},
	kindSIMPINResponse: {
		requireRequestID: true,
		present:          func(m envelope) bool { return m.SIMPINResult != nil },
		validate:         func(m envelope) error { return m.SIMPINResult.Validate() },
		invalidMessage:   "invalid SIM PIN response envelope",
	},
	kindModemRecoveryRequest: {
		requireRequestID: true,
		present:          func(m envelope) bool { return m.ModemRecoveryRequest != nil },
		validate:         func(m envelope) error { return m.ModemRecoveryRequest.Validate() },
		invalidMessage:   "invalid modem recovery request envelope",
	},
	kindModemRecoveryResponse: {
		requireRequestID: true,
		present:          func(m envelope) bool { return m.ModemRecoveryResult != nil },
		invalidMessage:   "invalid modem recovery response envelope",
	},
	kindMediaRequest: {
		requireRequestID: true,
		present:          func(m envelope) bool { return m.MediaRequest != nil },
		validate:         func(m envelope) error { return m.MediaRequest.Validate() },
		invalidMessage:   "invalid modem media request envelope",
	},
	kindMediaResponse: {
		requireRequestID: true,
		present:          func(m envelope) bool { return m.MediaResult != nil },
		invalidMessage:   "invalid modem media response envelope",
	},
	kindDataRequest: {
		requireRequestID: true,
		present:          func(m envelope) bool { return m.DataRequest != nil },
		validate:         func(m envelope) error { return m.DataRequest.Validate() },
		invalidMessage:   "invalid modem data request envelope",
	},
	kindDataResponse: {
		requireRequestID: true,
		present:          func(m envelope) bool { return m.DataResult != nil },
		invalidMessage:   "invalid modem data response envelope",
	},
	kindPolicyRequest: {
		requireRequestID: true,
		present:          func(m envelope) bool { return m.PolicyRequest != nil },
		validate:         func(m envelope) error { return m.PolicyRequest.Validate() },
		invalidMessage:   "invalid modem policy request envelope",
	},
	kindPolicyResponse: {
		requireRequestID: true,
		present:          func(m envelope) bool { return m.PolicyResult != nil },
		invalidMessage:   "invalid modem policy response envelope",
	},
	kindRawUSBRequest: {
		requireRequestID: true,
		present:          func(m envelope) bool { return m.RawUSBRequest != nil },
		validate:         func(m envelope) error { return m.RawUSBRequest.Validate() },
		invalidMessage:   "invalid raw USB request envelope",
	},
	kindRawUSBResponse: {
		requireRequestID: true,
		present:          func(m envelope) bool { return m.RawUSBResult != nil },
		invalidMessage:   "invalid raw USB response envelope",
	},
	kindEUICCRequest: {
		requireRequestID: true,
		present:          func(m envelope) bool { return m.EUICCRequest != nil },
		validate:         func(m envelope) error { return m.EUICCRequest.Validate() },
		invalidMessage:   "invalid eUICC profile request envelope",
	},
	kindEUICCResponse: {
		requireRequestID: true,
		present:          func(m envelope) bool { return m.EUICCResult != nil },
		invalidMessage:   "invalid eUICC profile response envelope",
	},
	kindDownloadRequest: {
		requireRequestID: true,
		present:          func(m envelope) bool { return m.DownloadRequest != nil },
		validate:         func(m envelope) error { return m.DownloadRequest.Validate() },
		invalidMessage:   "invalid eUICC download request envelope",
	},
	kindDownloadResponse: {
		requireRequestID: true,
		present:          func(m envelope) bool { return m.DownloadResult != nil },
		invalidMessage:   "invalid eUICC download response envelope",
	},
	kindDiscoveryRequest: {
		requireRequestID: true,
		present:          func(m envelope) bool { return m.DiscoveryRequest != nil },
		validate:         func(m envelope) error { return m.DiscoveryRequest.Validate() },
		invalidMessage:   "invalid eUICC discovery request envelope",
	},
	kindDiscoveryResponse: {
		requireRequestID: true,
		present:          func(m envelope) bool { return m.DiscoveryResult != nil },
		invalidMessage:   "invalid eUICC discovery response envelope",
	},
	kindNotificationRequest: {
		requireRequestID: true,
		present:          func(m envelope) bool { return m.NotificationRequest != nil },
		validate:         func(m envelope) error { return m.NotificationRequest.Validate() },
		invalidMessage:   "invalid eUICC notification request envelope",
	},
	kindNotificationResponse: {
		requireRequestID: true,
		present:          func(m envelope) bool { return m.NotificationResult != nil },
		invalidMessage:   "invalid eUICC notification response envelope",
	},
	kindProvisionRequest: {
		requireRequestID: true,
		present:          func(m envelope) bool { return m.ProvisionRequest != nil },
		validate:         func(m envelope) error { return m.ProvisionRequest.Validate() },
		invalidMessage:   "invalid provision request envelope",
	},
	kindProvisionResponse: {
		requireRequestID: true,
		present:          func(m envelope) bool { return m.ProvisionResult != nil },
		validate:         func(m envelope) error { return m.ProvisionResult.Validate() },
		invalidMessage:   "invalid provision response envelope",
	},
	kindReaderReadbackRequest: {
		requireRequestID: true,
		present:          func(m envelope) bool { return m.ReaderReadbackRequest != nil },
		validate:         func(m envelope) error { return m.ReaderReadbackRequest.Validate() },
		invalidMessage:   "invalid reader readback request envelope",
	},
	kindReaderReadbackResponse: {
		requireRequestID: true,
		present:          func(m envelope) bool { return m.ReaderReadbackResult != nil },
		invalidMessage:   "invalid reader readback response envelope",
	},
	kindHealth: {
		present:        func(m envelope) bool { return m.Health != nil },
		validate:       func(m envelope) error { return m.Health.Validate() },
		invalidMessage: "invalid Agent health envelope",
	},
	kindModemEvent: {
		present:        func(m envelope) bool { return m.ModemEvent != nil },
		validate:       func(m envelope) error { return m.ModemEvent.Validate() },
		invalidMessage: "invalid modem event envelope",
	},
	kindModemEventAck: {
		present:        func(m envelope) bool { return m.ModemEventAck != nil },
		validate:       func(m envelope) error { return m.ModemEventAck.Validate() },
		invalidMessage: "invalid modem event acknowledgement envelope",
	},
	kindHostedLineReport: {
		present:        func(m envelope) bool { return m.HostedLineReport != nil },
		validate:       func(m envelope) error { return m.HostedLineReport.Validate() },
		invalidMessage: "invalid hosted line report envelope",
	},
	kindHostedLineAck: {
		present:        func(m envelope) bool { return m.HostedLineAck != nil },
		validate:       func(m envelope) error { return m.HostedLineAck.Validate() },
		invalidMessage: "invalid hosted line acknowledgement envelope",
	},
	kindTelephonyRequest: {
		requireRequestID: true,
		present:          func(m envelope) bool { return m.TelephonyRequest != nil },
		validate:         func(m envelope) error { return m.TelephonyRequest.Validate() },
		invalidMessage:   "invalid telephony request envelope",
	},
	kindTelephonyResponse: {
		requireRequestID: true,
		present:          func(m envelope) bool { return m.TelephonyResult != nil },
		validate:         func(m envelope) error { return m.TelephonyResult.Validate() },
		invalidMessage:   "invalid telephony response envelope",
	},
	kindTelephonyEvent: {
		present:        func(m envelope) bool { return m.TelephonyEvent != nil },
		validate:       func(m envelope) error { return m.TelephonyEvent.Validate() },
		invalidMessage: "invalid telephony event envelope",
	},
	kindTelephonyEventAck: {
		present:        func(m envelope) bool { return m.TelephonyEventAck != nil },
		validate:       func(m envelope) error { return m.TelephonyEventAck.Validate() },
		invalidMessage: "invalid telephony event acknowledgement envelope",
	},
	kindMediaSignal: {
		present:        func(m envelope) bool { return m.MediaSignal != nil },
		validate:       func(m envelope) error { return m.MediaSignal.Validate() },
		invalidMessage: "invalid media signal envelope",
	},
}

func countPresentPayloads(message envelope) int {
	present := []bool{
		message.AgentRestartRequest != nil,
		message.AgentRestartResult != nil,
		message.ReaderDetachRequest != nil,
		message.ReaderDetachResult != nil,
		message.DeviceDefaults != nil,
		message.Hello != nil,
		message.AKARequest != nil,
		message.AKAResult != nil,
		message.ModemRequest != nil,
		message.ModemResult != nil,
		message.SIMPINRequest != nil,
		message.SIMPINResult != nil,
		message.ModemRecoveryRequest != nil,
		message.ModemRecoveryResult != nil,
		message.MediaRequest != nil,
		message.MediaResult != nil,
		message.DataRequest != nil,
		message.DataResult != nil,
		message.PolicyRequest != nil,
		message.PolicyResult != nil,
		message.RawUSBRequest != nil,
		message.RawUSBResult != nil,
		message.EUICCRequest != nil,
		message.EUICCResult != nil,
		message.DownloadRequest != nil,
		message.DownloadResult != nil,
		message.DiscoveryRequest != nil,
		message.DiscoveryResult != nil,
		message.NotificationRequest != nil,
		message.NotificationResult != nil,
		message.ProvisionRequest != nil,
		message.ProvisionResult != nil,
		message.ReaderReadbackRequest != nil,
		message.ReaderReadbackResult != nil,
		message.Health != nil,
		message.ModemEvent != nil,
		message.ModemEventAck != nil,
		message.HostedLineReport != nil,
		message.HostedLineAck != nil,
		message.TelephonyRequest != nil,
		message.TelephonyResult != nil,
		message.TelephonyEvent != nil,
		message.TelephonyEventAck != nil,
		message.MediaSignal != nil,
	}
	count := 0
	for _, isSet := range present {
		if isSet {
			count++
		}
	}
	return count
}

func readEnvelope(ctx context.Context, socket *websocket.Conn) (envelope, error) {
	messageType, payload, err := socket.Read(ctx)
	if err != nil {
		return envelope{}, err
	}
	if messageType != websocket.MessageText {
		return envelope{}, errors.New("Agent link message is not JSON text")
	}
	return decodeEnvelope(payload)
}

func decodeEnvelope(payload []byte) (envelope, error) {
	decoder := json.NewDecoder(bytes.NewReader(payload))
	decoder.DisallowUnknownFields()
	var message envelope
	if err := decoder.Decode(&message); err != nil {
		return envelope{}, err
	}
	if err := decoder.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return envelope{}, errors.New("Agent link message has trailing JSON")
	}
	return message, nil
}

func writeEnvelope(ctx context.Context, socket *websocket.Conn, message envelope) error {
	payload, err := json.Marshal(message)
	if err != nil {
		return err
	}
	if len(payload) > maximumMessage {
		return ErrMediaSignalTooLarge
	}
	return socket.Write(ctx, websocket.MessageText, payload)
}

func (message envelope) validate() error {
	if message.Kind == kindAgentRestartRequest || message.Kind == kindAgentRestartResponse {
		return validateAgentRestartEnvelope(message)
	}
	if message.Kind == kindReaderDetachRequest || message.Kind == kindReaderDetachResponse {
		return validateReaderDetachEnvelope(message)
	}
	if message.Kind == kindDeviceDefaults {
		if message.DeviceDefaults == nil {
			return errors.New("missing device defaults payload")
		}
		if value := message.DeviceDefaults.Template; value != nil {
			if err := value.Validate(); err != nil {
				return err
			}
		}
		message.DeviceDefaults = nil
		message.Kind = kindHelloAck
		return message.validate()
	}
	spec, ok := kindPayloadSpecs[message.Kind]
	if !ok {
		return errors.New("unknown Agent link message kind")
	}
	if spec.requireRequestID && !validIdentifier(message.RequestID) {
		return errors.New(spec.invalidMessage)
	}
	if !spec.requireRequestID && message.RequestID != "" {
		return errors.New(spec.invalidMessage)
	}
	presentCount := countPresentPayloads(message)
	if spec.allowZeroPayload {
		if presentCount != 0 {
			return errors.New(spec.invalidMessage)
		}
		return nil
	}
	if presentCount != 1 || spec.present == nil || !spec.present(message) {
		return errors.New(spec.invalidMessage)
	}
	if spec.validate != nil {
		return spec.validate(message)
	}
	return nil
}
