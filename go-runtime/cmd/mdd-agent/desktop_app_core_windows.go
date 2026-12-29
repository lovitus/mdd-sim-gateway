//go:build gui && windows

package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/lovitus/mdd-sim-gateway/go-runtime/agentlink"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/buildidentity"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/clientcore/hosted"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/clientnotify"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/clientproxy"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/agentsim"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/callhistory"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/redactedlog"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/providermessages"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/telephony"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/vowifiipc"
	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/svc"
)

const (
	defaultAutoReleaseIdleMinutes = 5
	maxAutoReleaseIdleMinutes     = 60
)

type desktopUIPrefs struct {
	PlaybackID             string `json:"playback_id,omitempty"`
	CaptureID              string `json:"capture_id,omitempty"`
	AutoReleaseIdleMinutes int    `json:"auto_release_idle_minutes"`
	AutoReleaseConfigured  bool   `json:"auto_release_configured,omitempty"`
	PublishLocalLines      bool   `json:"publish_local_lines,omitempty"`
}

type desktopGateDTO struct {
	State             string                `json:"state"`
	Message           string                `json:"message,omitempty"`
	ServiceInstalled  bool                  `json:"service_installed"`
	ServiceRunning    bool                  `json:"service_running"`
	ServiceConfigPath string                `json:"service_config_path,omitempty"`
	IsElevatedAdmin   bool                  `json:"is_elevated_admin"`
	StandaloneMode    bool                  `json:"standalone_mode"`
	RemoteOnlyMode    bool                  `json:"remote_only_mode"`
	AgentID           string                `json:"agent_id,omitempty"`
	LocalVersion      string                `json:"local_version,omitempty"`
	ServiceVersion    string                `json:"service_version,omitempty"`
	VersionSkew       bool                  `json:"version_skew"`
	PipeCapabilities  localPipeCapabilities `json:"pipe_capabilities"`
	ServiceState      *localManagementState `json:"service_state,omitempty"`
	ServiceAccess     desktopSvcAccessDTO   `json:"service_access"`
}

type desktopSvcAccessDTO struct {
	Installed           bool   `json:"installed"`
	Elevated            bool   `json:"elevated"`
	Granted             bool   `json:"granted"`
	OperatorSID         string `json:"operator_sid,omitempty"`
	AccountLabel        string `json:"account_label,omitempty"`
	ConnectionAuthority bool   `json:"connection_authority"`
	HardwareControl     bool   `json:"hardware_control"`
	StatusText          string `json:"status_text"`
}

type desktopCoreAuthDTO struct {
	Authenticated   bool       `json:"authenticated"`
	Username        string     `json:"username,omitempty"`
	AccountID       string     `json:"account_id,omitempty"`
	PrincipalID     string     `json:"principal_id,omitempty"`
	Role            string     `json:"role,omitempty"`
	GrantRevision   uint64     `json:"grant_revision,omitempty"`
	AuthSessionGen  uint64     `json:"auth_session_gen,omitempty"`
	BaseURL         string     `json:"base_url,omitempty"`
	TLSMode         string     `json:"tls_mode,omitempty"`
	TLSPin          string     `json:"tls_pin,omitempty"`
	DefaultURL      string     `json:"default_url,omitempty"`
	DefaultTLSMode  string     `json:"default_tls_mode,omitempty"`
	DefaultTLSPin   string     `json:"default_tls_pin,omitempty"`
	DefaultUsername string     `json:"default_username,omitempty"`
	DefaultRemember bool       `json:"default_remember"`
	RememberSession bool       `json:"remember_session"`
	PersistWarning  string     `json:"persist_warning,omitempty"`
	StreamPaused    bool       `json:"stream_paused"`
	SessionExpired  bool       `json:"session_expired"`
	StatusBanner    string     `json:"status_banner,omitempty"`
	WSState         string     `json:"ws_state"`
	WSSReconnects   int        `json:"wss_reconnects"`
	LastSnapshotAt  *time.Time `json:"last_snapshot_at,omitempty"`
	LastRefreshAt   *time.Time `json:"last_refresh_at,omitempty"`
	LastRefreshErr  string     `json:"last_refresh_err,omitempty"`
}

type desktopAttentionDTO struct {
	UnreadSMS         int            `json:"unread_sms"`
	UnreadMissed      int            `json:"unread_missed"`
	PendingSetupCount int            `json:"pending_setup_count"`
	PerThread         map[string]int `json:"per_thread,omitempty"`
	HealthError       string         `json:"health_error,omitempty"`
}

type desktopLineDTO struct {
	Source             string                   `json:"source"` // "core" | "local"
	ReaderName         string                   `json:"reader_name,omitempty"`
	LineID             string                   `json:"line_id"`
	Name               string                   `json:"name"`
	CardID             string                   `json:"card_id,omitempty"`
	MSISDN             string                   `json:"msisdn,omitempty"`
	EgressCountry      string                   `json:"egress_country,omitempty"`
	BlockedSummary     string                   `json:"blocked_summary,omitempty"`
	Enabled            bool                     `json:"enabled"`
	PresenceState      string                   `json:"presence_state,omitempty"`
	AgentID            string                   `json:"agent_id,omitempty"`
	PreviousAgentID    string                   `json:"previous_agent_id,omitempty"`
	VoWiFiReady        bool                     `json:"vowifi_ready"`
	VoWiFiSMS          bool                     `json:"vowifi_sms"`
	CellularCall       bool                     `json:"cellular_call"`
	CellularSMS        bool                     `json:"cellular_sms"`
	LocalState         string                   `json:"local_state,omitempty"`
	LocalCode          string                   `json:"local_code,omitempty"`
	LocalDetail        string                   `json:"local_detail,omitempty"`
	Carrier            string                   `json:"carrier,omitempty"`
	ServingNetwork     string                   `json:"serving_network,omitempty"`
	ProfileName        string                   `json:"profile_name,omitempty"`
	MCCMNC             string                   `json:"mcc_mnc,omitempty"`
	DeviceLabel        string                   `json:"device_label,omitempty"`
	AgentLabel         string                   `json:"agent_label,omitempty"`
	IMEI               string                   `json:"imei,omitempty"`
	ProxyID            string                   `json:"proxy_id,omitempty"`
	ProxyLabel         string                   `json:"proxy_label,omitempty"`
	SessionGeneration  string                   `json:"session_generation,omitempty"`
	ExecutionMode      string                   `json:"execution_mode,omitempty"`
	Management         string                   `json:"management,omitempty"`
	ProviderKind       string                   `json:"provider_kind,omitempty"`
	HostAgentID        string                   `json:"host_agent_id,omitempty"`
	HostLabel          string                   `json:"host_label,omitempty"`
	SMSReady           bool                     `json:"sms_ready,omitempty"`
	BlockingReason     string                   `json:"blocking_reason,omitempty"`
	ExecutionRevision  uint64                   `json:"execution_revision,omitempty"`
	GrantID            string                   `json:"grant_id,omitempty"`
	Capabilities       *desktopLineCapabilities `json:"capabilities,omitempty"`
	MediaPrivacyPolicy string                   `json:"media_privacy_policy,omitempty"`
}

type desktopActiveCallDTO struct {
	Source                    string    `json:"source"`
	Mode                      string    `json:"mode"`
	LineID                    string    `json:"line_id"`
	ReaderName                string    `json:"reader_name,omitempty"`
	ExpectedCardID            string    `json:"expected_card_id,omitempty"`
	CallID                    string    `json:"call_id"`
	Direction                 string    `json:"direction"`
	Peer                      string    `json:"peer"`
	Phase                     string    `json:"phase"`
	TransportTier             string    `json:"transport_tier,omitempty"`
	Message                   string    `json:"message,omitempty"`
	Muted                     bool      `json:"muted"`
	StartedAt                 time.Time `json:"started_at,omitempty"`
	TxFrames                  uint64    `json:"tx_frames"`
	RxFrames                  uint64    `json:"rx_frames"`
	EndingUnknown             bool      `json:"ending_unknown,omitempty"`
	UncertainCallID           string    `json:"uncertain_call_id,omitempty"`
	PendingLeaseConfirmInstID uint64    `json:"pending_lease_confirm_inst_id,omitempty"`
	PendingLeaseConfirmCallID string    `json:"pending_lease_confirm_call_id,omitempty"`
	PendingLeaseConfirmErr    string    `json:"pending_lease_confirm_err,omitempty"`
}

type desktopConversationDTO struct {
	Key         string                    `json:"key"`
	Source      string                    `json:"source"`
	CardID      string                    `json:"card_id,omitempty"`
	LineID      string                    `json:"line_id"`
	Transport   string                    `json:"transport"`
	Peer        string                    `json:"peer"`
	LastAt      time.Time                 `json:"last_at"`
	Preview     string                    `json:"preview"`
	Unread      int                       `json:"unread"`
	TotalCount  int                       `json:"total_count"`
	SummaryOnly bool                      `json:"summary_only,omitempty"`
	NextBefore  string                    `json:"next_before,omitempty"`
	Messages    []providermessages.Record `json:"messages"`
}

type desktopLocalReaderDTO struct {
	localReaderStatus
	ObservedICCID             string     `json:"observed_iccid,omitempty"`
	ObservedIMSI              string     `json:"observed_imsi,omitempty"`
	ObservedMSISDN            string     `json:"observed_msisdn,omitempty"`
	ObservedSPN               string     `json:"observed_spn,omitempty"`
	ObservedPINState          string     `json:"observed_pin_state,omitempty"`
	EffectiveCardID           string     `json:"effective_card_id,omitempty"`
	BoundIMEI                 string     `json:"bound_imei,omitempty"`
	EffectiveIMEI             string     `json:"effective_imei,omitempty"`
	UsingDefaultIMEI          bool       `json:"using_default_imei"`
	BoundProxyID              string     `json:"bound_proxy_id,omitempty"`
	EffectiveProxyLabel       string     `json:"effective_proxy_label,omitempty"`
	VoWiFiState               string     `json:"vowifi_state,omitempty"`
	VoWiFiStage               string     `json:"vowifi_stage,omitempty"`
	VoWiFiErrorLayer          string     `json:"vowifi_error_layer,omitempty"`
	VoWiFiTunnelIP            string     `json:"vowifi_tunnel_ip,omitempty"`
	VoWiFiPDNFamily           string     `json:"vowifi_pdn_family,omitempty"`
	VoWiFiSIPCode             int        `json:"vowifi_sip_code,omitempty"`
	VoWiFiCode                string     `json:"vowifi_code,omitempty"`
	VoWiFiDetail              string     `json:"vowifi_detail,omitempty"`
	VoWiFiAttempt             int        `json:"vowifi_attempt,omitempty"`
	VoWiFiNextRetryAt         *time.Time `json:"vowifi_next_retry_at,omitempty"`
	VoWiFiAssociatedURIs      []string   `json:"vowifi_associated_uris,omitempty"`
	VoWiFiEndingUnknown       bool       `json:"vowifi_ending_unknown,omitempty"`
	VoWiFiUncertainCallID     string     `json:"vowifi_uncertain_call_id,omitempty"`
	PendingLeaseConfirmInstID uint64     `json:"pending_lease_confirm_inst_id,omitempty"`
	PendingLeaseConfirmCallID string     `json:"pending_lease_confirm_call_id,omitempty"`
	PendingLeaseConfirmErr    string     `json:"pending_lease_confirm_err,omitempty"`
}

type desktopLocalHardwareDTO struct {
	StatusError               string                    `json:"status_error,omitempty"`
	AgentState                string                    `json:"agent_state,omitempty"`
	ConnectionState           string                    `json:"connection_state,omitempty"`
	Readers                   []desktopLocalReaderDTO   `json:"readers"`
	Modems                    []localModemStatus        `json:"modems"`
	DataGuard                 localDataGuardStatus      `json:"data_guard"`
	DataGuardSummary          string                    `json:"data_guard_summary"`
	VoWiFiOverrides           localVoWiFiOverridesState `json:"vowifi_overrides"`
	PublishLocalLines         bool                      `json:"publish_local_lines"`
	CanPublishLocalLines      bool                      `json:"can_publish_local_lines"`
	PublishBlockedReason      string                    `json:"publish_blocked_reason,omitempty"`
	PendingInboundOutboxCount int                       `json:"pending_inbound_outbox_count,omitempty"`
}

type desktopProxyProfileDTO struct {
	ID              string `json:"id"`
	Name            string `json:"name"`
	Type            string `json:"type"`
	SubscriptionID  string `json:"subscription_id,omitempty"`
	Server          string `json:"server,omitempty"`
	Port            int    `json:"port,omitempty"`
	HasUsername     bool   `json:"has_username"`
	HasPassword     bool   `json:"has_password"`
	HasValue        bool   `json:"has_value"`
	RedactedSummary string `json:"redacted_summary"`
}

type desktopSubscriptionDTO struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	RedactedURL string `json:"redacted_url"`
	HasURL      bool   `json:"has_url"`
	UpdatedAt   string `json:"updated_at,omitempty"`
	NodeCount   int    `json:"node_count,omitempty"`
	LastError   string `json:"last_error,omitempty"`
}

type desktopProxyPoolViewDTO struct {
	Version        int                                `json:"version"`
	DefaultIMEI    string                             `json:"default_imei,omitempty"`
	DefaultProxyID string                             `json:"default_proxy_id,omitempty"`
	Profiles       []desktopProxyProfileDTO           `json:"profiles"`
	Subscriptions  []desktopSubscriptionDTO           `json:"subscriptions"`
	CardBindings   map[string]clientproxy.CardBinding `json:"card_bindings"`
}

type desktopProxyPoolDTO struct {
	Config            desktopProxyPoolViewDTO `json:"config"`
	HealthError       string                  `json:"health_error,omitempty"`
	PresetDefaultIMEI string                  `json:"preset_default_imei"`
}

type desktopProxyProfileUpsertInput struct {
	ID            string `json:"id"`
	Name          string `json:"name"`
	Type          string `json:"type"`
	Server        string `json:"server,omitempty"`
	Port          int    `json:"port,omitempty"`
	Username      string `json:"username,omitempty"`
	ClearUsername bool   `json:"clear_username,omitempty"`
	Password      string `json:"password,omitempty"`
	ClearPassword bool   `json:"clear_password,omitempty"`
	Value         string `json:"value,omitempty"`
}

func redactProxyProfile(p clientproxy.Profile) desktopProxyProfileDTO {
	return desktopProxyProfileDTO{
		ID:              p.ID,
		Name:            p.Name,
		Type:            p.Type,
		SubscriptionID:  p.SubscriptionID,
		Server:          p.Server,
		Port:            p.Port,
		HasUsername:     strings.TrimSpace(p.Username) != "",
		HasPassword:     strings.TrimSpace(p.Password) != "",
		HasValue:        strings.TrimSpace(p.Value) != "",
		RedactedSummary: p.RedactedSummary(),
	}
}

func redactSubscriptionURL(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	u, err := url.Parse(trimmed)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return "[redacted-url]"
	}
	if u.Path != "" && u.Path != "/" || u.RawQuery != "" || u.User != nil {
		return fmt.Sprintf("%s://%s/…", u.Scheme, u.Host)
	}
	return fmt.Sprintf("%s://%s", u.Scheme, u.Host)
}

func redactSubscriptionSource(s clientproxy.SubscriptionSource) desktopSubscriptionDTO {
	return desktopSubscriptionDTO{
		ID:          s.ID,
		Name:        s.Name,
		RedactedURL: redactSubscriptionURL(s.URL),
		HasURL:      strings.TrimSpace(s.URL) != "",
		UpdatedAt:   s.UpdatedAt,
		NodeCount:   s.NodeCount,
		LastError:   s.LastError,
	}
}

func redactProxyPoolConfig(cfg clientproxy.PoolConfig) desktopProxyPoolViewDTO {
	profiles := make([]desktopProxyProfileDTO, 0, len(cfg.Profiles))
	for _, p := range cfg.Profiles {
		profiles = append(profiles, redactProxyProfile(p))
	}
	subs := make([]desktopSubscriptionDTO, 0, len(cfg.Subscriptions))
	for _, s := range cfg.Subscriptions {
		subs = append(subs, redactSubscriptionSource(s))
	}
	bindings := make(map[string]clientproxy.CardBinding, len(cfg.CardBindings))
	for k, v := range cfg.CardBindings {
		bindings[k] = v
	}
	return desktopProxyPoolViewDTO{
		Version:        cfg.Version,
		DefaultIMEI:    cfg.DefaultIMEI,
		DefaultProxyID: cfg.DefaultProxyID,
		Profiles:       profiles,
		Subscriptions:  subs,
		CardBindings:   bindings,
	}
}

type desktopAudioDTO struct {
	PlaybackDevices  []AudioEndpoint `json:"playback_devices"`
	CaptureDevices   []AudioEndpoint `json:"capture_devices"`
	SelectedPlayback string          `json:"selected_playback,omitempty"`
	SelectedCapture  string          `json:"selected_capture,omitempty"`
	LastError        string          `json:"last_error,omitempty"`
}

type desktopFleetDTO struct {
	Agents          []agentlink.ConnectionStatus  `json:"agents"`
	Devices         []coreDeviceProjection        `json:"devices"`
	LineProjections []browserLineProjection       `json:"line_projections"`
	VoWiFiStatuses  map[string]vowifiipc.Snapshot `json:"vowifi_statuses"`
}

type desktopNotifyDTO struct {
	Enabled             bool                    `json:"enabled"`
	TelegramEnabled     bool                    `json:"telegram_enabled"`
	TelegramBotTokenSet bool                    `json:"telegram_bot_token_set"`
	TelegramChatID      string                  `json:"telegram_chat_id,omitempty"`
	TelegramProxyID     string                  `json:"telegram_proxy_id,omitempty"`
	EmailEnabled        bool                    `json:"email_enabled"`
	EmailHost           string                  `json:"email_host,omitempty"`
	EmailPort           int                     `json:"email_port"`
	EmailSecurity       string                  `json:"email_security,omitempty"`
	EmailUsername       string                  `json:"email_username,omitempty"`
	EmailPasswordSet    bool                    `json:"email_password_set"`
	EmailFrom           string                  `json:"email_from,omitempty"`
	EmailTo             string                  `json:"email_to,omitempty"`
	EmailProxyID        string                  `json:"email_proxy_id,omitempty"`
	NotifyIncomingSMS   bool                    `json:"notify_incoming_sms"`
	NotifyMissedCall    bool                    `json:"notify_missed_call"`
	NotifyFaultAlert    bool                    `json:"notify_fault_alert"`
	ForwardRemoteEvents bool                    `json:"forward_remote_events"`
	Receipts            []notifyDeliveryReceipt `json:"receipts"`
	DroppedCount        uint64                  `json:"dropped_count"`
	HealthError         string                  `json:"health_error,omitempty"`
}

type desktopESIMDTO struct {
	LocalState       *localESIMState              `json:"local_state,omitempty"`
	LocalLoading     bool                         `json:"local_loading"`
	LocalError       string                       `json:"local_error,omitempty"`
	ActiveDownloadOp string                       `json:"active_download_op,omitempty"`
	RemoteEUICCs     []coreEUICCInventoryEntry    `json:"remote_euiccs"`
	RemoteLoading    bool                         `json:"remote_loading"`
	RemoteError      string                       `json:"remote_error,omitempty"`
	RemoteDetails    map[string]*desktopRemoteEID `json:"remote_details,omitempty"`
}

type desktopRemoteEID struct {
	EID           string                             `json:"eid"`
	Notifications []agentlink.EUICCNotificationEntry `json:"notifications,omitempty"`
	Archives      []coreEUICCNotificationArchive     `json:"archives,omitempty"`
	Deletions     []coreEUICCDeletionEntry           `json:"deletions,omitempty"`
	LastError     string                             `json:"last_error,omitempty"`
	UpdatedAt     time.Time                          `json:"updated_at"`
}

type desktopRuntimeTelemetryDTO struct {
	WebView2Active         bool     `json:"webview2_active"`
	WebView2LoadCount      uint64   `json:"webview2_load_count"`
	WebView2ReleaseCount   uint64   `json:"webview2_release_count"`
	LastReleaseReason      string   `json:"last_release_reason,omitempty"`
	LastActiveRoute        string   `json:"last_active_route,omitempty"`
	AutoReleaseIdleMinutes int      `json:"auto_release_idle_minutes"`
	UIBusy                 bool     `json:"ui_busy"`
	ActiveUISubscribers    int64    `json:"active_ui_subscribers"`
	RuntimeVersion         string   `json:"runtime_version,omitempty"`
	GoroutineCount         int      `json:"goroutine_count"`
	GoHeapMB               float64  `json:"go_heap_mb"`
	GUILogsTail            []string `json:"gui_logs_tail,omitempty"`
	LastCallStatus         string   `json:"last_call_status,omitempty"`
}

type desktopCallHistoryDTO struct {
	callhistory.Record
	Source       string `json:"source"`
	CardID       string `json:"card_id,omitempty"`
	UnreadMissed bool   `json:"unread_missed,omitempty"`
}

type desktopSnapshotDTO struct {
	Revision      uint64                     `json:"revision"`
	GeneratedAt   time.Time                  `json:"generated_at"`
	Gate          desktopGateDTO             `json:"gate"`
	Core          desktopCoreAuthDTO         `json:"core"`
	Attention     desktopAttentionDTO        `json:"attention"`
	Lines         []desktopLineDTO           `json:"lines"`
	IncomingCalls []incomingCallItem         `json:"incoming_calls"`
	ActiveCalls   []desktopActiveCallDTO     `json:"active_calls"`
	Calls         []desktopCallHistoryDTO    `json:"calls"`
	Conversations []desktopConversationDTO   `json:"conversations"`
	PendingSMS    []smsJournalEntry          `json:"pending_sms"`
	Audio         desktopAudioDTO            `json:"audio"`
	LocalHardware desktopLocalHardwareDTO    `json:"local_hardware"`
	ProxyPool     desktopProxyPoolDTO        `json:"proxy_pool"`
	Fleet         desktopFleetDTO            `json:"fleet"`
	ESIM          desktopESIMDTO             `json:"esim"`
	Notify        desktopNotifyDTO           `json:"notify"`
	Runtime       desktopRuntimeTelemetryDTO `json:"runtime"`
}

// desktopAppCore is the headless, resident Go coordinator for the Windows
// Desktop Agent. It owns all business engines, DPAPI stores, Core WebSocket
// sync, Local VoWiFi helpers, and hardware pipe operations with zero Fyne or
// WebView2 process residency.
type observedLocalSIM struct {
	Identity            agentsim.LocalSIMIdentity
	OwnershipGeneration uint64
	SessionGeneration   string
}

func (o observedLocalSIM) matchesReader(r localReaderStatus) bool {
	if o.OwnershipGeneration != r.OwnershipGeneration {
		return false
	}
	rSess := strings.TrimSpace(r.SessionGeneration)
	oSess := strings.TrimSpace(o.SessionGeneration)
	if rSess != "" && oSess != "" && rSess != oSess {
		return false
	}
	rCard := strings.TrimSpace(r.CardID)
	oCard := strings.TrimSpace(o.Identity.ICCID)
	if rCard != "" && oCard != "" && rCard != oCard {
		return false
	}
	return true
}

func (o observedLocalSIM) matchesRuntime(vw localVoWiFiSessionState) bool {
	if vw.OwnershipGen != 0 && o.OwnershipGeneration != vw.OwnershipGen {
		return false
	}
	vwSess := strings.TrimSpace(vw.SessionGeneration)
	oSess := strings.TrimSpace(o.SessionGeneration)
	if vwSess != "" && oSess != "" && vwSess != oSess {
		return false
	}
	vwCard := strings.TrimSpace(vw.ICCID)
	oCard := strings.TrimSpace(o.Identity.ICCID)
	if vwCard != "" && oCard != "" && vwCard != oCard {
		return false
	}
	return true
}

func runtimeMatchesReader(vw localVoWiFiSessionState, r localReaderStatus) bool {
	if strings.ToLower(strings.TrimSpace(r.SharingMode)) != "local" || !r.CardPresent {
		return false
	}
	if vw.OwnershipGen != 0 && r.OwnershipGeneration != 0 && vw.OwnershipGen != r.OwnershipGeneration {
		return false
	}
	vwSess := strings.TrimSpace(vw.SessionGeneration)
	rSess := strings.TrimSpace(r.SessionGeneration)
	if vwSess != "" && rSess != "" && vwSess != rSess {
		return false
	}
	vwCard := strings.TrimSpace(vw.ICCID)
	rCard := strings.TrimSpace(r.CardID)
	if vwCard != "" && rCard != "" && vwCard != rCard {
		return false
	}
	return true
}

type desktopAppCore struct {
	bgCtx    context.Context
	bgCancel context.CancelFunc
	bgWG     sync.WaitGroup
	closed   atomic.Bool

	requestedConfigPath string
	hooks               installedServiceGUIHooks
	prefsPath           string

	// Resident backend engines
	comms             *desktopCommsEngine
	localVoWiFi       *localVoWiFiManager
	proxyPool         *dpapiProxyPoolStore
	vowifiOverrides   *dpapiVoWiFiOverridesStore
	esimStore         *dpapiESIMStore
	localJournals     *dpapiLocalJournalsStore
	hostedOutbox      *hostedInboundOutboxStore
	hostedOpStore     *hostedOperationJournalStore
	hostedVoice       *hostedVoiceController
	hostedWebRTCHost  *hostedWebRTCHostManager
	hostedPublisher   *hostedRendezvousClient
	hostRuntimeID     string
	attentionStore    *dpapiAttentionStore
	pendingCoreMissed *corePendingMissedTracker
	notifyEngine      *desktopNotifyEngine

	mu                         sync.Mutex
	settings                   config
	serviceClient              guiServiceClient
	serviceState               *localManagementState
	localOps                   localOpsPipeClient
	standaloneOps              *standaloneInProcessLocalOpsClient
	localStatus                *localStatusResponse
	localStatusErr             string
	localStatusSeq             uint64
	localStatusPublishedSeq    uint64
	readerStatusPublishedSeq   map[string]uint64
	pendingReconcileByReader   map[string]localVoWiFiSessionState
	reconcileLeaseWakeSeq      map[string]uint64
	observedSIMByReader        map[string]observedLocalSIM
	simReadInFlight            map[string]bool
	autoStartedGen             map[string]string
	autoStartInFlight          map[string]string
	autoStartRetries           map[string]int
	autoStartRetryKey          map[string]string
	autoStartRetryUntil        map[string]time.Time
	manualStoppedGen           map[string]string
	lastAutoStartErr           map[string]string
	autoStartRetryDelay        time.Duration
	testBeforeAutoStartAdmit   func(readerName string)
	testAfterAutoStartAdmit    func(readerName string)
	testBeforeReconcileRuntime func(readerName string, target localVoWiFiSessionState)
	testAfterReconcileRuntime  func(readerName string, target localVoWiFiSessionState)
	testAfterReconcileStopErr  func(readerName string, err error)

	// Bootstrap gate state
	gateState         string
	gateMessage       string
	serviceInstalled  bool
	serviceRunning    bool
	serviceConfigPath string
	isElevatedAdmin   bool
	standaloneMode    bool
	remoteOnlyMode    bool
	coreRestoreOnce   sync.Once

	// Audio cache
	playbackDevices []AudioEndpoint
	captureDevices  []AudioEndpoint
	selectedPlayID  string
	selectedCapID   string
	audioErr        string

	// eSIM cache & background download proxy bridges
	localESIMState          *localESIMState
	localESIMLoading        bool
	localESIMErr            string
	activeDownloadOp        string
	activeDownloadBridges   map[string]func()
	pendingDownloadReceipts map[string]localESIMDownloadReceipt
	reconcilingDownloadOps  map[string]bool
	downloadPollInterval    time.Duration
	remoteEUICCs            []coreEUICCInventoryEntry
	remoteESIMLoading       bool
	remoteESIMErr           string
	remoteDetails           map[string]*desktopRemoteEID

	// WebView2 lifecycle telemetry & UI state
	webview2Active         bool
	webview2LoadCount      uint64
	webview2ReleaseCount   uint64
	lastReleaseReason      string
	lastActiveRoute        string
	autoReleaseIdleMinutes int
	publishLocalLines      bool
	uiBusy                 bool
	runtimeVersion         string
	lastCallStatus         string
	activeSubscribers      atomic.Int64
	revision               atomic.Uint64

	// Host callbacks (wired by win32TrayHost)
	onNotifyBalloon func(title, body string)
	onWakeUI        func(route string)
	onReleaseUI     func(reason string)
	onRequestQuit   func()
	onSwitchFyne    func()

	// Generation-fenced state subscribers
	subMu sync.Mutex
	subs  map[uint64]chan struct{}
	subID atomic.Uint64
}

func newDesktopAppCore(parentCtx context.Context, settings config, requestedConfigPath string) *desktopAppCore {
	if parentCtx == nil {
		parentCtx = context.Background()
	}
	bgCtx, bgCancel := context.WithCancel(parentCtx)

	prefsPath := ""
	if cfgDir, err := os.UserConfigDir(); err == nil && strings.TrimSpace(cfgDir) != "" {
		prefsPath = filepath.Join(cfgDir, "MDD", "desktop-ui-prefs.json")
	}

	c := &desktopAppCore{
		bgCtx:                    bgCtx,
		bgCancel:                 bgCancel,
		requestedConfigPath:      strings.TrimSpace(requestedConfigPath),
		hooks:                    defaultInstalledServiceGUIHooks(),
		prefsPath:                prefsPath,
		settings:                 settings,
		gateState:                "connecting",
		gateMessage:              "正在连接本机 Agent 服务…",
		autoReleaseIdleMinutes:   defaultAutoReleaseIdleMinutes,
		lastActiveRoute:          "overview",
		readerStatusPublishedSeq: make(map[string]uint64),
		pendingReconcileByReader: make(map[string]localVoWiFiSessionState),
		reconcileLeaseWakeSeq:    make(map[string]uint64),
		observedSIMByReader:      make(map[string]observedLocalSIM),
		simReadInFlight:          make(map[string]bool),
		autoStartedGen:           make(map[string]string),
		autoStartInFlight:        make(map[string]string),
		autoStartRetries:         make(map[string]int),
		autoStartRetryKey:        make(map[string]string),
		autoStartRetryUntil:      make(map[string]time.Time),
		manualStoppedGen:         make(map[string]string),
		lastAutoStartErr:         make(map[string]string),
		autoStartRetryDelay:      3 * time.Second,
		activeDownloadBridges:    make(map[string]func()),
		pendingDownloadReceipts:  make(map[string]localESIMDownloadReceipt),
		reconcilingDownloadOps:   make(map[string]bool),
		downloadPollInterval:     1500 * time.Millisecond,
		remoteDetails:            make(map[string]*desktopRemoteEID),
		subs:                     make(map[uint64]chan struct{}),
		proxyPool:                defaultDPAPIProxyPoolStore(),
		vowifiOverrides:          defaultDPAPIVoWiFiOverridesStore(),
		esimStore:                defaultDPAPIESIMStore(),
		localJournals:            defaultDPAPILocalJournalsStore(),
		hostedOutbox:             defaultDPAPIHostedInboundOutboxStore(),
		hostedOpStore:            defaultDPAPIHostedOperationStore(),
		hostRuntimeID:            newHostedRandomToken("winhost"),
		attentionStore:           defaultDPAPIAttentionStore(),
		pendingCoreMissed:        newCorePendingMissedTracker(2500 * time.Millisecond),
	}

	c.notifyEngine = defaultDesktopNotifyEngine(func(proxyID string) (*clientproxy.Profile, error) {
		snap, err := c.proxyPool.Snapshot()
		if err != nil {
			return nil, err
		}
		p, ok := snap.FindProfile(proxyID)
		if !ok || p == nil {
			return nil, fmt.Errorf("未找到通知绑定代理节点：%s", proxyID)
		}
		return p, nil
	})
	c.notifyEngine.SetOnReceipt(c.scheduleRender)

	c.localVoWiFi = newLocalVoWiFiManager(c)
	c.comms = newDesktopCommsEngine(bgCtx, settings, nil, nil, nil, nil)
	c.comms.SetOnChange(c.scheduleRender)
	c.comms.SetOnDesktopNotify(c.handleDesktopCommsNotify)
	c.comms.SetCoreAttentionHooks(c.handleCoreNewSMS, c.handleCoreIncomingSnapshot)
	c.comms.SetOnCoreCallsRefreshed(c.handleCoreCallsRefreshed)
	c.comms.SetLocalOriginEchoMatcher(c.matchLocalOriginSMSEcho)
	c.comms.SetOnCoreAuthChange(func(scope coreNotifyScope) {
		c.mu.Lock()
		c.remoteEUICCs = nil
		c.remoteESIMLoading = false
		c.remoteESIMErr = ""
		c.remoteDetails = make(map[string]*desktopRemoteEID)
		c.mu.Unlock()
		c.pendingCoreMissed.ApplyAuthScope(scope)
		syncAttentionOnCoreAuthChange(c.attentionStore, scope)
		c.notifyEngine.SyncCoreScope(scope)
		c.scheduleRender()
	})

	c.loadUIPrefs()
	return c
}

func (c *desktopAppCore) Start() {
	c.launchBG(func(ctx context.Context) {
		c.RefreshAudioEndpoints()
		c.RefreshBootstrap(ctx)
		if c.IsGateReady() {
			c.maybeRestoreCoreSession(ctx)
		}
		c.scheduleRender()
	})
}

func (c *desktopAppCore) IsGateReady() bool {
	if c == nil {
		return false
	}
	c.mu.Lock()
	ready := c.gateState == "ready"
	c.mu.Unlock()
	return ready
}

func (c *desktopAppCore) GateState() string {
	if c == nil {
		return "error"
	}
	c.mu.Lock()
	st := c.gateState
	c.mu.Unlock()
	return st
}

func (c *desktopAppCore) maybeRestoreCoreSession(ctx context.Context) {
	if c == nil || c.comms == nil || c.comms.getDPAPI() == nil || !c.IsGateReady() {
		return
	}
	c.coreRestoreOnce.Do(func() {
		c.launchBG(func(bg context.Context) {
			if bg.Err() != nil || !c.IsGateReady() {
				return
			}
			rCtx, cancel := context.WithTimeout(bg, 8*time.Second)
			_ = c.comms.RestoreSavedSession(rCtx)
			cancel()
			c.scheduleRender()
		})
	})
}

func (c *desktopAppCore) UpsertProxyProfileRedacted(in desktopProxyProfileUpsertInput) (desktopProxyProfileDTO, error) {
	p := clientproxy.Profile{
		ID:       strings.TrimSpace(in.ID),
		Name:     strings.TrimSpace(in.Name),
		Type:     strings.TrimSpace(in.Type),
		Server:   strings.TrimSpace(in.Server),
		Port:     in.Port,
		Username: strings.TrimSpace(in.Username),
		Password: in.Password,
		Value:    strings.TrimSpace(in.Value),
	}
	if p.ID != "" {
		snap, err := c.proxyPool.Snapshot()
		if err != nil {
			return desktopProxyProfileDTO{}, fmt.Errorf("读取现有代理节点失败（已拒绝覆盖已存凭据）：%w", err)
		}
		if existing, ok := snap.FindProfile(p.ID); ok && existing != nil {
			p.SubscriptionID = existing.SubscriptionID
			if p.Type == clientproxy.ProfileTypeSOCKS5 && p.Username == "" && !in.ClearUsername {
				p.Username = existing.Username
			}
			if p.Type == clientproxy.ProfileTypeSOCKS5 && p.Password == "" && !in.ClearPassword {
				p.Password = existing.Password
			}
			if p.Type == clientproxy.ProfileTypeNode && p.Value == "" {
				p.Value = existing.Value
			}
		}
	}
	saved, err := c.proxyPool.UpsertProfile(p)
	if err != nil {
		return desktopProxyProfileDTO{}, err
	}
	c.scheduleRender()
	return redactProxyProfile(saved), nil
}

func (c *desktopAppCore) ResolveStoredSubscriptionURL(subID string) (string, error) {
	subID = strings.TrimSpace(subID)
	if subID == "" {
		return "", errors.New("订阅 URL 不能为空")
	}
	snap, err := c.proxyPool.Snapshot()
	if err != nil {
		return "", err
	}
	for _, s := range snap.Subscriptions {
		if s.ID == subID && strings.TrimSpace(s.URL) != "" {
			return s.URL, nil
		}
	}
	return "", errors.New("未找到已保存的订阅源 URL")
}

func (c *desktopAppCore) Close() {
	if c == nil || !c.closed.CompareAndSwap(false, true) {
		return
	}
	c.bgCancel()
	c.mu.Lock()
	pub := c.hostedPublisher
	c.hostedPublisher = nil
	hVoice := c.hostedVoice
	c.hostedVoice = nil
	hWebRTC := c.hostedWebRTCHost
	c.hostedWebRTCHost = nil
	c.mu.Unlock()
	if pub != nil {
		pub.Close()
	}
	if hWebRTC != nil {
		hWebRTC.Close()
	}
	if hVoice != nil {
		hVoice.Close()
	}
	if c.localVoWiFi != nil {
		c.localVoWiFi.Close()
	}
	if c.comms != nil {
		c.comms.Close()
	}
	if c.pendingCoreMissed != nil {
		c.pendingCoreMissed.Close()
	}
	if c.notifyEngine != nil {
		c.notifyEngine.Close()
	}
	c.mu.Lock()
	bridges := make([]func(), 0, len(c.activeDownloadBridges))
	for k, fn := range c.activeDownloadBridges {
		if fn != nil {
			bridges = append(bridges, fn)
		}
		delete(c.activeDownloadBridges, k)
	}
	standalone := c.standaloneOps
	c.standaloneOps = nil
	c.mu.Unlock()
	for _, fn := range bridges {
		fn()
	}
	if standalone != nil {
		standalone.Close()
	}
	c.subMu.Lock()
	for id, ch := range c.subs {
		close(ch)
		delete(c.subs, id)
	}
	c.subMu.Unlock()
	c.bgWG.Wait()
}

func (c *desktopAppCore) launchBG(fn func(context.Context)) {
	if c == nil || c.closed.Load() {
		return
	}
	c.bgWG.Add(1)
	go func() {
		defer c.bgWG.Done()
		fn(c.bgCtx)
	}()
}

// --- localVoWiFiHost implementation ---

func (c *desktopAppCore) getLocalOps() localOpsPipeClient {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.localOps
}

func (c *desktopAppCore) baseCtx() context.Context {
	if c != nil && c.bgCtx != nil {
		return c.bgCtx
	}
	return context.Background()
}

func (c *desktopAppCore) scheduleRender() {
	if c == nil || c.closed.Load() {
		return
	}
	c.revision.Add(1)
	c.subMu.Lock()
	for _, ch := range c.subs {
		select {
		case ch <- struct{}{}:
		default:
		}
	}
	c.subMu.Unlock()
}

func (c *desktopAppCore) setCallStatus(msg string) {
	c.mu.Lock()
	c.lastCallStatus = strings.TrimSpace(msg)
	c.mu.Unlock()
	c.scheduleRender()
}

func (c *desktopAppCore) getProxyPoolStore() *dpapiProxyPoolStore { return c.proxyPool }
func (c *desktopAppCore) getVoWiFiOverridesStore() *dpapiVoWiFiOverridesStore {
	return c.vowifiOverrides
}
func (c *desktopAppCore) getLocalJournalsStore() *dpapiLocalJournalsStore   { return c.localJournals }
func (c *desktopAppCore) getHostedInboundOutbox() *hostedInboundOutboxStore { return c.hostedOutbox }
func (c *desktopAppCore) getAttentionStore() *dpapiAttentionStore           { return c.attentionStore }

func (c *desktopAppCore) matchLocalOriginSMSEcho(rec providermessages.Record, originEventID string) bool {
	if c == nil || c.hostedOutbox == nil {
		return false
	}
	matched, _ := c.hostedOutbox.BindCoreEcho(rec, originEventID)
	return matched
}

func (c *desktopAppCore) onLocalHostedStateChanged() {
	c.wakeHostedPublisher()
}

func (c *desktopAppCore) ensureHostedPublisher() {
	if c == nil || c.closed.Load() {
		return
	}
	c.mu.Lock()
	if c.hostedPublisher != nil {
		pub := c.hostedPublisher
		c.mu.Unlock()
		pub.NotifyChange()
		return
	}
	if c.standaloneMode || c.remoteOnlyMode {
		c.mu.Unlock()
		return
	}
	transport, ok := c.localOps.(hostedRendezvousTransport)
	if !ok || transport == nil {
		c.mu.Unlock()
		return
	}
	hostLabel, _ := os.Hostname()
	hostLabel = strings.TrimSpace(hostLabel)
	if hostLabel == "" {
		hostLabel = firstNonEmpty(c.settings.Agent.ID, "Windows Desktop")
	}
	var pub *hostedRendezvousClient
	voiceCtrl := newHostedVoiceController(hostedVoiceControllerConfig{
		Carrier:  c.localVoWiFi,
		DialPipe: defaultHostedPCMPipeDial,
		EmitEvent: func(ev agentlink.TelephonyEvent) {
			if pub != nil {
				pub.EnqueueVoiceEvent(ev)
			}
		},
		OnQuarantineDelta: c.wakeHostedPublisher,
	})
	webrtcHost := newHostedWebRTCHostManager(hostedWebRTCHostConfig{
		NetGuard: newPlatformWebRTCNetGuard(),
		SendSignal: func(ctx context.Context, sig agentlink.MediaSignalMessage) error {
			if pub == nil {
				return errors.New("hosted publisher unavailable")
			}
			return pub.SendMediaSignal(ctx, sig)
		},
		EnsureSwitchable: voiceCtrl.EnsureSwitchableEndpoint,
		OnPeerMedia:      voiceCtrl.recordLivePeerMediaAt,
		OnFallbackWSS:    voiceCtrl.SwitchSessionToPipe,
	})
	voiceCtrl.SetWebRTCHostManager(webrtcHost)
	pub = newHostedRendezvousClient(hostedRendezvousClientConfig{
		ProcessRuntimeID:  c.hostRuntimeID,
		HostLabel:         hostLabel,
		Transport:         transport,
		Outbox:            newHostedClientCoreOutbox(c.hostedOutbox),
		Operations:        c.hostedOpStore,
		Voice:             voiceCtrl,
		HandleMediaSignal: webrtcHost.HandleMediaSignal,
		SnapshotInputs: func() (bool, []hosted.LocalRuntimeInput) {
			c.mu.Lock()
			enabled := c.publishLocalLines && !c.standaloneMode && !c.remoteOnlyMode && c.serviceRunning
			c.mu.Unlock()
			if !enabled || c.localVoWiFi == nil {
				return false, nil
			}
			return true, c.localVoWiFi.HostedRuntimeInputs(hostLabel)
		},
		ExecuteSMS: func(ctx context.Context, req agentlink.TelephonyRequest) (telephony.SMSResult, error) {
			if c.localVoWiFi == nil {
				return telephony.SMSResult{OperationID: telephony.OperationID(req.OperationID)}, preDispatchRejectionError{err: errors.New("local_vowifi_unavailable")}
			}
			return c.localVoWiFi.ExecuteHostedSMS(ctx, req)
		},
		OnStatusChange: c.scheduleRender,
	})
	c.hostedVoice = voiceCtrl
	c.hostedWebRTCHost = webrtcHost
	c.hostedPublisher = pub
	bgCtx := c.bgCtx
	c.mu.Unlock()
	if c.localVoWiFi != nil {
		c.localVoWiFi.SetHostedVoiceController(voiceCtrl)
	}
	voiceCtrl.Start(bgCtx)
	pub.Start(bgCtx)
}

func (c *desktopAppCore) wakeHostedPublisher() {
	if c == nil || c.closed.Load() {
		return
	}
	c.mu.Lock()
	pub := c.hostedPublisher
	c.mu.Unlock()
	if pub != nil {
		pub.NotifyChange()
		return
	}
	c.ensureHostedPublisher()
}

// SetPublishLocalLines updates the user's independent hosted-line publication
// preference without ever calling SetReaderMode or mutating readerModeStore.
func (c *desktopAppCore) SetPublishLocalLines(enabled bool) error {
	if c == nil {
		return errors.New("desktop core unavailable")
	}
	c.mu.Lock()
	c.publishLocalLines = enabled
	c.mu.Unlock()
	if err := c.saveUIPrefsChecked(); err != nil {
		return err
	}
	c.wakeHostedPublisher()
	c.scheduleRender()
	return nil
}
func (c *desktopAppCore) getComms() *desktopCommsEngine { return c.comms }

func (c *desktopAppCore) dispatchLocalFaultAlert(readerName, code, detail string) {
	c.dispatchDesktopNotification(desktopNotifyEvent{
		DedupKey: fmt.Sprintf("local:fault:%s:%s", readerName, code),
		Source:   "local",
		Kind:     "fault_alert",
		Title:    fmt.Sprintf("[本机 VoWiFi 告警] %s", readerName),
		Body:     strings.TrimSpace(firstNonEmpty(detail, code)),
	})
}

func (c *desktopAppCore) dispatchDesktopNotification(ev desktopNotifyEvent) {
	if c.notifyEngine != nil {
		c.notifyEngine.Enqueue(ev)
	}
}

func (c *desktopAppCore) onLocalIncomingCall(inc incomingCallItem) {
	if c.comms != nil {
		c.comms.notifyIncomingCall(inc)
	} else {
		c.handleDesktopCommsNotify("incoming_call", "来电 · VoWiFi", fmt.Sprintf("%s (%s)", inc.Caller, inc.LineName))
	}
	c.scheduleRender()
}

func (c *desktopAppCore) handleDesktopCommsNotify(kind, title, body string) {
	c.mu.Lock()
	balloon := c.onNotifyBalloon
	wake := c.onWakeUI
	active := c.webview2Active
	c.mu.Unlock()
	if balloon != nil {
		balloon(title, body)
	}
	if kind == "incoming_call" && wake != nil && !active {
		wake("calls")
	}
}

func (c *desktopAppCore) handleCoreNewSMS(scope coreNotifyScope, msg providermessages.Record) {
	if c.comms != nil && !c.comms.MatchesNotifyScope(scope) {
		return
	}
	originID := ""
	if c.comms != nil {
		originID = c.comms.CoreMessageOrigin(msg.EventID)
	}
	if c.matchLocalOriginSMSEcho(msg, originID) {
		return
	}
	threadKey := conversationThreadKey("core", msg.LineID, msg.CardID, msg.Transport, firstNonEmpty(msg.Sender, msg.Recipient, "unknown"))
	added, err := c.attentionStore.RecordIncomingSMSForSession("core", scope, msg.EventID, threadKey)
	if err == nil && added {
		c.dispatchDesktopNotification(desktopNotifyEvent{
			DedupKey:  "core:sms:" + msg.EventID,
			Source:    "core",
			CoreScope: scope,
			Kind:      "incoming_sms",
			Title:     "[Core] 新短信 · " + firstNonEmpty(msg.Sender, msg.LineID),
			Body:      msg.Body,
		})
	}
}

func (c *desktopAppCore) onCoreMissedCommitted(scope coreNotifyScope, m incomingCallItem) {
	c.dispatchDesktopNotification(desktopNotifyEvent{
		DedupKey:  "core:missed:" + firstNonEmpty(m.CallID, m.EventKey),
		Source:    "core",
		CoreScope: scope,
		Kind:      "missed_call",
		Title:     "[Core] 未接来电 · " + firstNonEmpty(m.Caller, "未知号码"),
		Body:      fmt.Sprintf("线路：%s (%s)", firstNonEmpty(m.LineName, m.LineID), m.Mode),
	})
}

func (c *desktopAppCore) handleCoreIncomingSnapshot(scope coreNotifyScope, incoming []incomingCallItem) {
	c.pendingCoreMissed.ObserveIncoming(scope, incoming, c.comms, c.attentionStore, c.onCoreMissedCommitted, c.scheduleRender)
}

func (c *desktopAppCore) handleCoreCallsRefreshed(scope coreNotifyScope, callsRefreshedOK bool, callsReqStartedAt time.Time) {
	c.pendingCoreMissed.ReconcileAfterCallsRefresh(scope, callsRefreshedOK, callsReqStartedAt, c.comms, c.attentionStore, c.onCoreMissedCommitted, c.scheduleRender)
}

// --- Subscriber bus (for ephemeral SSE bridge) ---

func (c *desktopAppCore) Subscribe() (chan struct{}, func()) {
	id := c.subID.Add(1)
	ch := make(chan struct{}, 1)
	c.subMu.Lock()
	if c.closed.Load() {
		close(ch)
		c.subMu.Unlock()
		return ch, func() {}
	}
	c.subs[id] = ch
	c.subMu.Unlock()
	c.activeSubscribers.Add(1)

	var once sync.Once
	unsub := func() {
		once.Do(func() {
			c.subMu.Lock()
			if existing, ok := c.subs[id]; ok {
				delete(c.subs, id)
				close(existing)
			}
			c.subMu.Unlock()
			c.activeSubscribers.Add(-1)
		})
	}
	return ch, unsub
}

// --- WebView2 lifecycle telemetry & preferences ---

func (c *desktopAppCore) SetRuntimeVersion(v string) {
	c.mu.Lock()
	c.runtimeVersion = strings.TrimSpace(v)
	c.mu.Unlock()
}

func (c *desktopAppCore) RecordWebView2Opened(route string) {
	c.mu.Lock()
	c.webview2Active = true
	c.webview2LoadCount++
	if strings.TrimSpace(route) != "" {
		c.lastActiveRoute = strings.TrimSpace(route)
	}
	c.mu.Unlock()
	c.scheduleRender()
}

func (c *desktopAppCore) RecordWebView2Released(reason string) {
	c.mu.Lock()
	c.webview2Active = false
	c.webview2ReleaseCount++
	c.lastReleaseReason = strings.TrimSpace(reason)
	c.uiBusy = false
	c.mu.Unlock()
	c.scheduleRender()
}

func (c *desktopAppCore) UpdateUIState(route string, busy *bool, idleMinutes *int) {
	prefsChanged := false
	c.mu.Lock()
	if strings.TrimSpace(route) != "" {
		c.lastActiveRoute = strings.TrimSpace(route)
	}
	if busy != nil {
		c.uiBusy = *busy
	}
	if idleMinutes != nil {
		val := *idleMinutes
		if val < 0 {
			val = 0
		}
		if val > maxAutoReleaseIdleMinutes {
			val = maxAutoReleaseIdleMinutes
		}
		if c.autoReleaseIdleMinutes != val {
			c.autoReleaseIdleMinutes = val
			prefsChanged = true
		}
	}
	c.mu.Unlock()
	if prefsChanged {
		c.saveUIPrefs()
	}
	c.scheduleRender()
}

func (c *desktopAppCore) IsUIBusy() bool {
	c.mu.Lock()
	busy := c.uiBusy
	c.mu.Unlock()
	if busy {
		return true
	}
	// Never auto-release while a live call is active or ringing.
	if c.comms != nil {
		st := c.comms.Snapshot()
		if st.ActiveCall != nil || len(st.IncomingCalls) > 0 {
			return true
		}
	}
	if c.localVoWiFi != nil {
		for _, ls := range c.localVoWiFi.SnapshotStates() {
			if ls.ActiveCall != nil || ls.IncomingCall != nil {
				return true
			}
		}
	}
	return false
}

func (c *desktopAppCore) AutoReleaseIdleDuration() time.Duration {
	c.mu.Lock()
	mins := c.autoReleaseIdleMinutes
	c.mu.Unlock()
	if mins <= 0 {
		return 0
	}
	return time.Duration(mins) * time.Minute
}

func (c *desktopAppCore) LastActiveRoute() string {
	c.mu.Lock()
	r := c.lastActiveRoute
	c.mu.Unlock()
	if r == "" {
		return "overview"
	}
	return r
}

func (c *desktopAppCore) loadUIPrefs() {
	if c.prefsPath == "" {
		return
	}
	p, err := loadHostedDesktopPrefs(c.prefsPath)
	if err != nil {
		return
	}
	c.mu.Lock()
	c.selectedPlayID = strings.TrimSpace(p.PlaybackID)
	c.selectedCapID = strings.TrimSpace(p.CaptureID)
	c.publishLocalLines = p.PublishLocalLines
	if p.AutoReleaseConfigured {
		if p.AutoReleaseIdleMinutes >= 0 && p.AutoReleaseIdleMinutes <= maxAutoReleaseIdleMinutes {
			c.autoReleaseIdleMinutes = p.AutoReleaseIdleMinutes
		}
	} else if p.AutoReleaseIdleMinutes > 0 && p.AutoReleaseIdleMinutes <= maxAutoReleaseIdleMinutes {
		c.autoReleaseIdleMinutes = p.AutoReleaseIdleMinutes
	}
	c.mu.Unlock()
	if c.comms != nil {
		c.comms.SetAudioEndpoints(p.PlaybackID, p.CaptureID)
	}
}

func (c *desktopAppCore) saveUIPrefs() {
	_ = c.saveUIPrefsChecked()
}

func (c *desktopAppCore) saveUIPrefsChecked() error {
	if c.prefsPath == "" {
		return nil
	}
	c.mu.Lock()
	p := hostedDesktopPrefs{
		PlaybackID:             c.selectedPlayID,
		CaptureID:              c.selectedCapID,
		AutoReleaseIdleMinutes: c.autoReleaseIdleMinutes,
		AutoReleaseConfigured:  true,
		PublishLocalLines:      c.publishLocalLines,
	}
	c.mu.Unlock()
	return saveHostedDesktopPrefs(c.prefsPath, p)
}

// --- Service Bootstrap Gate (fail-closed) ---

func (c *desktopAppCore) RefreshBootstrap(ctx context.Context) {
	if ctx == nil {
		ctx = c.baseCtx()
	}
	elevated := c.hooks.isElevatedAdmin()
	path, pathErr := explicitOrEnvironmentPath(c.requestedConfigPath)
	if pathErr != nil {
		c.mu.Lock()
		c.isElevatedAdmin = elevated
		c.gateState = "invalid_config_path"
		c.gateMessage = "指定配置路径无效；-config / MDD_AGENT_CONFIG 必须是绝对文件路径。未打开其他身份。"
		c.mu.Unlock()
		c.scheduleRender()
		return
	}

	c.mu.Lock()
	if c.standaloneMode && c.standaloneOps != nil {
		c.isElevatedAdmin = elevated
		c.gateState = "ready"
		c.mu.Unlock()
		c.RefreshLocalStatus(ctx)
		c.StartESIMDownloadRecovery()
		return
	}
	wasRemoteOnly := c.remoteOnlyMode
	c.mu.Unlock()

	installed, err := c.hooks.installedService()
	if errors.Is(err, windows.ERROR_SERVICE_DOES_NOT_EXIST) {
		c.mu.Lock()
		c.isElevatedAdmin = elevated
		c.serviceInstalled = false
		c.serviceRunning = false
		if wasRemoteOnly {
			c.gateState = "ready"
			c.gateMessage = ""
		} else {
			c.gateState = "standalone_setup"
			c.gateMessage = "未检测到已安装的 MDDAgent Windows 系统服务。您可以选择“进入本机离线模式 (Local-Only)”独占读卡器与本地 VoWiFi/eSIM，或在此先“登录远程 Core”并进入仅远程工作台（不启用本机硬件）。"
		}
		c.mu.Unlock()
		if wasRemoteOnly {
			c.maybeRestoreCoreSession(ctx)
		}
		c.scheduleRender()
		return
	}
	if err != nil {
		c.mu.Lock()
		c.isElevatedAdmin = elevated
		c.serviceInstalled = true
		c.serviceRunning = false
		c.gateState = "error"
		c.gateMessage = "无法确认原服务安装目标；请由管理员检查。没有读取秘密配置或创建新 Agent。"
		c.mu.Unlock()
		c.scheduleRender()
		return
	}
	if path != "" && !sameWindowsPath(path, installed.path) {
		c.mu.Lock()
		c.isElevatedAdmin = elevated
		c.serviceInstalled = true
		c.serviceConfigPath = installed.path
		c.gateState = "config_mismatch"
		c.gateMessage = "指定配置与现有服务不一致；不会接管其他身份。请打开原安装的 Agent。"
		c.mu.Unlock()
		c.scheduleRender()
		return
	}
	if installed.state != svc.Running {
		c.mu.Lock()
		c.isElevatedAdmin = elevated
		c.serviceInstalled = true
		c.serviceRunning = false
		c.serviceConfigPath = installed.path
		c.gateState = "service_not_running"
		c.gateMessage = fmt.Sprintf("原 Windows 服务尚未运行（SCM 状态 %v）；请由管理员按原维护流程启动。未新建身份或启动硬件。", installed.state)
		c.mu.Unlock()
		c.scheduleRender()
		return
	}

	client := c.hooks.newClient(installed)
	reqCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	state, reqErr := client.request(reqCtx, nil)
	if reqErr == nil {
		cfg := state.Running.guiConfig()
		var pipeOps localOpsPipeClient
		if winClient, ok := client.(*windowsManagementClient); ok && winClient != nil {
			pipeOps = &windowsLocalOpsPipeClient{installation: winClient.installation}
		}
		stateCopy := state
		c.mu.Lock()
		c.isElevatedAdmin = elevated
		c.serviceInstalled = true
		c.serviceRunning = true
		c.serviceConfigPath = installed.path
		c.serviceClient = client
		c.serviceState = &stateCopy
		c.settings = cfg
		if pipeOps != nil {
			c.localOps = pipeOps
		}
		c.gateState = "ready"
		c.gateMessage = ""
		c.mu.Unlock()
		if c.comms != nil {
			c.comms.UpdateConnectionConfig(cfg)
		}
		c.maybeRestoreCoreSession(ctx)
		c.RefreshLocalStatus(ctx)
		c.StartESIMDownloadRecovery()
		c.ensureHostedPublisher()
		return
	}

	// H2: HardwareControl-only delegated operator bootstrap via /v1/local/bootstrap
	if bc, ok := client.(guiBootstrapClient); ok && bc != nil {
		if boot, bootErr := bc.bootstrap(reqCtx); bootErr == nil && boot.PipeCapabilities.HardwareControl {
			var bootCfg config
			bootCfg.Agent.ID = boot.AgentID
			bootCfg.OperationTimeoutSeconds = 45
			var pipeOps localOpsPipeClient
			if winClient, ok := client.(*windowsManagementClient); ok && winClient != nil {
				pipeOps = &windowsLocalOpsPipeClient{installation: winClient.installation}
			}
			c.mu.Lock()
			c.isElevatedAdmin = elevated
			c.serviceInstalled = true
			c.serviceRunning = true
			c.serviceConfigPath = installed.path
			c.serviceClient = client
			c.settings = bootCfg
			if pipeOps != nil {
				c.localOps = pipeOps
			}
			c.gateState = "ready"
			c.gateMessage = ""
			c.mu.Unlock()
			c.maybeRestoreCoreSession(ctx)
			c.RefreshLocalStatus(ctx)
			c.StartESIMDownloadRecovery()
			return
		}
	}

	c.mu.Lock()
	c.isElevatedAdmin = elevated
	c.serviceInstalled = true
	c.serviceRunning = true
	c.serviceConfigPath = installed.path
	c.gateState = "access_denied"
	c.gateMessage = "原服务正在运行；本机管理连接未成功。\n" + reqErr.Error()
	c.mu.Unlock()
	c.scheduleRender()
}

func (c *desktopAppCore) RelaunchElevated() error {
	if err := c.hooks.relaunchElevated(); err != nil {
		return err
	}
	c.mu.Lock()
	quit := c.onRequestQuit
	c.mu.Unlock()
	if quit != nil {
		go func() {
			time.Sleep(150 * time.Millisecond)
			quit()
		}()
	}
	return nil
}

func (c *desktopAppCore) ensureNoInstalledServiceForUnattendedMode() error {
	if _, pathErr := explicitOrEnvironmentPath(c.requestedConfigPath); pathErr != nil {
		return errors.New("指定配置路径无效；拒绝跳过服务引导")
	}
	_, svcErr := c.hooks.installedService()
	if !errors.Is(svcErr, windows.ERROR_SERVICE_DOES_NOT_EXIST) {
		return errors.New("检测到本机已安装或无法确认 MDDAgent 服务，禁止绕过服务管道进入独立/仅远程模式")
	}
	return nil
}

func (c *desktopAppCore) EnterStandaloneLocalOnly(ctx context.Context) error {
	if err := c.ensureNoInstalledServiceForUnattendedMode(); err != nil {
		return err
	}
	if ctx == nil {
		ctx = c.baseCtx()
	}
	standalone, err := newStandaloneInProcessLocalOpsClient(ctx)
	if err != nil {
		return err
	}
	c.mu.Lock()
	if c.standaloneOps != nil {
		c.standaloneOps.Close()
	}
	c.standaloneOps = standalone
	c.localOps = standalone
	c.standaloneMode = true
	c.remoteOnlyMode = false
	c.settings = config{OperationTimeoutSeconds: 45}
	c.gateState = "ready"
	c.gateMessage = ""
	c.mu.Unlock()
	c.maybeRestoreCoreSession(ctx)
	c.RefreshLocalStatus(ctx)
	c.StartESIMDownloadRecovery()
	return nil
}

func (c *desktopAppCore) EnterRemoteOnlyMode(ctx context.Context) error {
	if err := c.ensureNoInstalledServiceForUnattendedMode(); err != nil {
		return err
	}
	if ctx == nil {
		ctx = c.baseCtx()
	}
	c.mu.Lock()
	if c.standaloneOps != nil {
		c.standaloneOps.Close()
		c.standaloneOps = nil
	}
	c.localOps = nil
	c.standaloneMode = false
	c.remoteOnlyMode = true
	c.settings = config{OperationTimeoutSeconds: 45}
	c.gateState = "ready"
	c.gateMessage = ""
	c.mu.Unlock()
	c.maybeRestoreCoreSession(ctx)
	c.scheduleRender()
	return nil
}

func (c *desktopAppCore) UpdateServiceConnection(ctx context.Context, change connectionChange) (localManagementState, error) {
	c.mu.Lock()
	client := c.serviceClient
	st := c.serviceState
	c.mu.Unlock()
	if client == nil || st == nil {
		return localManagementState{}, errors.New("当前无本机服务连接配置写权限（需要管理员或连接配置授权）")
	}
	edit := &localManagementEdit{
		Version:  localManagementVersion,
		Session:  st.Session,
		Revision: st.Revision,
		Change:   change,
	}
	updated, err := client.request(ctx, edit)
	if err != nil {
		return localManagementState{}, err
	}
	cp := updated
	c.mu.Lock()
	c.serviceState = &cp
	c.settings = updated.Running.guiConfig()
	c.mu.Unlock()
	if c.comms != nil {
		c.comms.UpdateConnectionConfig(updated.Running.guiConfig())
	}
	c.scheduleRender()
	return updated, nil
}

func (c *desktopAppCore) GrantServiceAccess(account string, connAuth, hwCtrl bool) (string, error) {
	if !windows.GetCurrentProcessToken().IsElevated() {
		return "", errors.New("修改普通桌面账户免提权授权需要管理员权限")
	}
	if !connAuth && !hwCtrl {
		return "", errors.New("请至少勾选一项权限")
	}
	sidStr, acctLabel, err := resolveOrdinaryUserSID(account)
	if err != nil {
		return "", err
	}
	args := []string{"-operator-sid", sidStr}
	if connAuth {
		args = append(args, "-confirm-connection-authority")
	}
	if hwCtrl {
		args = append(args, "-confirm-hardware-control")
	}
	var out bytes.Buffer
	if err := runServiceAccess(args, &out); err != nil {
		return "", err
	}
	c.scheduleRender()
	return fmt.Sprintf("已为 %s (%s) 授予所选免提权管理权限", acctLabel, sidStr), nil
}

func (c *desktopAppCore) RevokeServiceAccess() error {
	if !windows.GetCurrentProcessToken().IsElevated() {
		return errors.New("撤销免提权授权需要管理员权限")
	}
	var out bytes.Buffer
	if err := runServiceAccess([]string{"-revoke"}, &out); err != nil {
		return err
	}
	c.scheduleRender()
	return nil
}

// --- Local Hardware Status, Readers & Automatic Post-Switch SIM Identity ---

func (c *desktopAppCore) RefreshLocalStatus(ctx context.Context) {
	ops := c.getLocalOps()
	if ops == nil {
		c.scheduleRender()
		return
	}
	if ctx == nil {
		ctx = c.baseCtx()
	}
	c.mu.Lock()
	c.localStatusSeq++
	reqSeq := c.localStatusSeq
	c.mu.Unlock()

	reqCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	st, err := ops.LocalStatus(reqCtx)

	var readersNeedingIdentity []localReaderStatus
	var staleRuntimesToReconcile []localVoWiFiSessionState

	var activeByReader map[string]localVoWiFiSessionState
	if err == nil && c.localVoWiFi != nil {
		states := c.localVoWiFi.SnapshotStates()
		activeByReader = make(map[string]localVoWiFiSessionState, len(states))
		for _, s := range states {
			activeByReader[s.ReaderName] = s
		}
	}

	c.mu.Lock()
	if reqSeq < c.localStatusPublishedSeq {
		// Discard out-of-order older full status response so it cannot overwrite a
		// newer full refresh. Per-reader updates (verifyLiveLocalReader, SetReaderMode,
		// StopLocalVoWiFi) only advance readerStatusPublishedSeq[readerName] and are
		// merged per reader below so one reader's verification never drops another
		// reader's swap detection.
		c.mu.Unlock()
		return
	}
	if err != nil {
		c.localStatusErr = err.Error()
	} else {
		c.localStatusPublishedSeq = reqSeq
		prevByReader := make(map[string]localReaderStatus)
		if c.localStatus != nil {
			for _, pr := range c.localStatus.Readers {
				prevByReader[pr.ReaderName] = pr
			}
		}
		if c.readerStatusPublishedSeq == nil {
			c.readerStatusPublishedSeq = make(map[string]uint64)
		}
		clearReaderStateLocked := func(name, keepManualKey string) {
			delete(c.observedSIMByReader, name)
			delete(c.autoStartedGen, name)
			delete(c.autoStartInFlight, name)
			delete(c.autoStartRetries, name)
			delete(c.autoStartRetryKey, name)
			delete(c.autoStartRetryUntil, name)
			delete(c.lastAutoStartErr, name)
			if keepManualKey == "" || c.manualStoppedGen[name] != keepManualKey {
				delete(c.manualStoppedGen, name)
			}
		}
		mergedReaders := make([]localReaderStatus, 0, len(st.Readers))
		seenInFull := make(map[string]bool, len(st.Readers))
		presentLocal := make(map[string]bool)
		for _, r := range st.Readers {
			seenInFull[r.ReaderName] = true
			if reqSeq < c.readerStatusPublishedSeq[r.ReaderName] {
				// Preserve newer per-reader entry (e.g. from verifyLiveLocalReader,
				// SetReaderMode, or StopLocalVoWiFi) without disturbing its state.
				if prev, ok := prevByReader[r.ReaderName]; ok {
					mergedReaders = append(mergedReaders, prev)
					if strings.ToLower(strings.TrimSpace(prev.SharingMode)) == "local" {
						presentLocal[prev.ReaderName] = true
					}
				}
				continue
			}
			c.readerStatusPublishedSeq[r.ReaderName] = reqSeq
			mergedReaders = append(mergedReaders, r)
			mode := strings.ToLower(strings.TrimSpace(r.SharingMode))
			if mode == "local" {
				presentLocal[r.ReaderName] = true
				curKey := localReaderSessionKey(r)
				if r.CardPresent {
					obs, hasObs := c.observedSIMByReader[r.ReaderName]
					if hasObs && !obs.matchesReader(r) {
						// Same-slot SIM swap or ownership/session change: invalidate stale card state.
						clearReaderStateLocked(r.ReaderName, curKey)
						hasObs = false
					}
					if (!hasObs || strings.TrimSpace(obs.Identity.ICCID) == "") && !c.simReadInFlight[r.ReaderName] {
						c.simReadInFlight[r.ReaderName] = true
						readersNeedingIdentity = append(readersNeedingIdentity, r)
					}
					rCheck := r
					if hasObs {
						rCheck.CardID = firstNonEmpty(r.CardID, obs.Identity.ICCID)
						rCheck.SessionGeneration = firstNonEmpty(r.SessionGeneration, obs.SessionGeneration)
					}
					if vw, hasVW := activeByReader[r.ReaderName]; hasVW && vw.State != "" && vw.State != "stopped" && !runtimeMatchesReader(vw, rCheck) {
						staleRuntimesToReconcile = append(staleRuntimesToReconcile, vw)
					}
				} else {
					clearReaderStateLocked(r.ReaderName, "")
					if vw, hasVW := activeByReader[r.ReaderName]; hasVW && vw.State != "" && vw.State != "stopped" {
						staleRuntimesToReconcile = append(staleRuntimesToReconcile, vw)
					}
				}
			} else {
				clearReaderStateLocked(r.ReaderName, "")
				if vw, hasVW := activeByReader[r.ReaderName]; hasVW && vw.State != "" && vw.State != "stopped" {
					staleRuntimesToReconcile = append(staleRuntimesToReconcile, vw)
				}
			}
		}
		// Preserve any reader absent from this older full scan if it has a newer
		// per-reader publication; otherwise clear its state and retire any stale runtime.
		for name, prev := range prevByReader {
			if seenInFull[name] {
				continue
			}
			if reqSeq < c.readerStatusPublishedSeq[name] {
				mergedReaders = append(mergedReaders, prev)
				if strings.ToLower(strings.TrimSpace(prev.SharingMode)) == "local" {
					presentLocal[name] = true
				}
				continue
			}
			c.readerStatusPublishedSeq[name] = reqSeq
			clearReaderStateLocked(name, "")
			if vw, hasVW := activeByReader[name]; hasVW && vw.State != "" && vw.State != "stopped" {
				staleRuntimesToReconcile = append(staleRuntimesToReconcile, vw)
			}
		}
		for name := range c.observedSIMByReader {
			if !presentLocal[name] && reqSeq >= c.readerStatusPublishedSeq[name] {
				clearReaderStateLocked(name, "")
			}
		}
		cp := st
		cp.Readers = mergedReaders
		c.localStatus = &cp
		c.localStatusErr = ""
	}
	c.mu.Unlock()

	for _, vw := range staleRuntimesToReconcile {
		target := vw
		c.launchBG(func(context.Context) {
			c.reconcileMismatchedRuntime(target)
		})
	}

	for _, r := range readersNeedingIdentity {
		reader := r
		c.launchBG(func(bg context.Context) {
			defer func() {
				c.mu.Lock()
				delete(c.simReadInFlight, reader.ReaderName)
				c.mu.Unlock()
			}()
			idCtx, idCancel := context.WithTimeout(bg, 10*time.Second)
			defer idCancel()
			_, _ = c.ReadLocalSIMIdentity(idCtx, reader.ReaderName)
		})
	}
	c.MaybeAutoStartLocalReaders(false)
	if err == nil {
		c.StartESIMDownloadRecovery()
	}
	c.scheduleRender()
}

// localReaderSessionKey uniquely identifies one owner attachment & card session
// without depending on mutable ICCID discovery, so stopping VoWiFi while an
// identity read is pending cannot be overridden once the ICCID is learned.
func localReaderSessionKey(r localReaderStatus) string {
	return fmt.Sprintf("%d:%s", r.OwnershipGeneration, strings.TrimSpace(r.SessionGeneration))
}

const maxAutoStartTransientRetries = 4

// verifyLiveLocalReader fetches authoritative owner status and SIM identity for
// readerName BEFORE teardown, retry wake, or start admission. Caller holds
// readerOpMu(readerName) and MUST NOT hold c.mu.
func (c *desktopAppCore) verifyLiveLocalReader(ctx context.Context, readerName string) (localReaderStatus, agentsim.LocalSIMIdentity, error) {
	ops := c.getLocalOps()
	if ops == nil {
		return localReaderStatus{}, agentsim.LocalSIMIdentity{}, errors.New("本机硬件通道不可用")
	}
	// Capture a monotonic status sequence BEFORE owner I/O so a delayed live
	// verification can never overwrite a newer RefreshLocalStatus snapshot or
	// admit an operation on an obsolete SIM.
	c.mu.Lock()
	c.localStatusSeq++
	reqSeq := c.localStatusSeq
	c.mu.Unlock()

	reqCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	st, err := ops.LocalStatus(reqCtx)
	if err != nil {
		return localReaderStatus{}, agentsim.LocalSIMIdentity{}, err
	}
	var liveReader localReaderStatus
	found := false
	for _, r := range st.Readers {
		if r.ReaderName == readerName {
			liveReader = r
			found = true
			break
		}
	}
	if !found || strings.ToLower(strings.TrimSpace(liveReader.SharingMode)) != "local" || !liveReader.CardPresent {
		return liveReader, agentsim.LocalSIMIdentity{}, errors.New("读卡器当前未处于在位本机独占模式")
	}
	id, err := ops.ReadSIMIdentity(reqCtx, localSIMIdentityRequest{
		ReaderName:          readerName,
		OwnershipGeneration: liveReader.OwnershipGeneration,
	})
	if err != nil {
		return liveReader, agentsim.LocalSIMIdentity{}, err
	}
	if strings.TrimSpace(id.SessionGeneration) != "" && strings.TrimSpace(liveReader.SessionGeneration) != "" &&
		strings.TrimSpace(id.SessionGeneration) != strings.TrimSpace(liveReader.SessionGeneration) {
		return liveReader, id, errors.New("SIM 卡会话代次在实时核验期间发生变更")
	}
	if strings.TrimSpace(id.SessionGeneration) != "" {
		liveReader.SessionGeneration = strings.TrimSpace(id.SessionGeneration)
	}
	if strings.TrimSpace(id.ICCID) != "" {
		liveReader.CardID = strings.TrimSpace(id.ICCID)
	}
	liveSess := strings.TrimSpace(liveReader.SessionGeneration)
	liveCard := strings.TrimSpace(liveReader.CardID)

	c.mu.Lock()
	if c.readerStatusPublishedSeq == nil {
		c.readerStatusPublishedSeq = make(map[string]uint64)
	}
	var curReader localReaderStatus
	hasCur := false
	if c.localStatus != nil {
		for _, cur := range c.localStatus.Readers {
			if cur.ReaderName == readerName {
				curReader = cur
				hasCur = true
				break
			}
		}
	}
	effectivePubSeq := c.readerStatusPublishedSeq[readerName]
	if c.localStatusPublishedSeq > effectivePubSeq {
		// A newer full scan is authoritative even for a newly attached reader
		// that was unplugged before this delayed verification finished (absent
		// from c.localStatus -> hasCur == false -> fails closed).
		effectivePubSeq = c.localStatusPublishedSeq
	}
	if reqSeq < effectivePubSeq {
		// A newer status snapshot for readerName arrived while this verification was
		// in flight. Fail closed unless the newer snapshot provably reflects the exact
		// same live local reader generation & card session, and NEVER overwrite c.localStatus.
		curSess := strings.TrimSpace(curReader.SessionGeneration)
		curCard := strings.TrimSpace(curReader.CardID)
		sameLiveSession := hasCur &&
			strings.ToLower(strings.TrimSpace(curReader.SharingMode)) == "local" &&
			curReader.CardPresent &&
			curReader.OwnershipGeneration == liveReader.OwnershipGeneration &&
			curSess != "" && liveSess != "" && curSess == liveSess &&
			(curCard == "" || liveCard == "" || curCard == liveCard)
		if sameLiveSession {
			if obs, ok := c.observedSIMByReader[readerName]; ok && obs.matchesReader(curReader) {
				if obsCard := strings.TrimSpace(obs.Identity.ICCID); obsCard != "" && liveCard != "" && obsCard != liveCard {
					sameLiveSession = false
				}
			}
		}
		if !sameLiveSession {
			c.mu.Unlock()
			return liveReader, id, errors.New("读卡器实时核验结果已过期，期间硬件或 SIM 状态已更新")
		}
		c.observedSIMByReader[readerName] = observedLocalSIM{
			Identity:            id,
			OwnershipGeneration: liveReader.OwnershipGeneration,
			SessionGeneration:   liveSess,
		}
		c.mu.Unlock()
		return liveReader, id, nil
	}
	if hasCur && curReader.OwnershipGeneration > liveReader.OwnershipGeneration {
		c.mu.Unlock()
		return liveReader, id, errors.New("读卡器实时核验结果代次落后于当前硬件状态")
	}
	// Advance ONLY this reader's publication sequence so a concurrent full
	// RefreshLocalStatus carrying a swap on another reader is never discarded.
	c.readerStatusPublishedSeq[readerName] = reqSeq
	c.observedSIMByReader[readerName] = observedLocalSIM{
		Identity:            id,
		OwnershipGeneration: liveReader.OwnershipGeneration,
		SessionGeneration:   liveSess,
	}
	if c.localStatus != nil {
		updated := false
		for i := range c.localStatus.Readers {
			if c.localStatus.Readers[i].ReaderName == readerName {
				c.localStatus.Readers[i] = liveReader
				updated = true
				break
			}
		}
		if !updated {
			c.localStatus.Readers = append(c.localStatus.Readers, liveReader)
		}
	}
	c.mu.Unlock()
	return liveReader, id, nil
}

// verifyLiveLocalReaderForRuntime enforces the same pre-I/O per-reader
// generation fence as StartLocalVoWiFi before admitting a paid local SMS send.
// Caller holds readerOpMu(readerName) and MUST NOT hold c.mu.
func (c *desktopAppCore) verifyLiveLocalReaderForRuntime(ctx context.Context, readerName, expectedICCID, expectedSessGen string, expectedOwnGen uint64) error {
	liveReader, liveID, err := c.verifyLiveLocalReader(ctx, readerName)
	if err != nil {
		return fmt.Errorf("实时核验读卡器 SIM 状态失败，已拒绝发送短信：%w", err)
	}
	if liveID.PINRequired {
		return errors.New("本机 SIM 卡当前需要 PIN 解锁，已拒绝发送短信")
	}
	liveCard := firstNonEmpty(liveID.ICCID, liveReader.CardID)
	liveSess := firstNonEmpty(liveID.SessionGeneration, liveReader.SessionGeneration)
	if liveCard == "" || liveCard != strings.TrimSpace(expectedICCID) {
		return errors.New("本机读卡器当前 SIM 卡与所选 VoWiFi 线路不一致（旧卡会话），已拒绝发送短信")
	}
	if liveSess == "" || liveSess != strings.TrimSpace(expectedSessGen) {
		return errors.New("本机读卡器 SIM 会话代次已变更（旧卡会话），已拒绝发送短信")
	}
	if liveReader.OwnershipGeneration != 0 && expectedOwnGen != 0 && liveReader.OwnershipGeneration != expectedOwnGen {
		return errors.New("本机读卡器独占归属代次已变更（旧卡会话），已拒绝发送短信")
	}
	return nil
}

// withPublishedReaderGate atomically validates under c.mu that no newer
// RefreshLocalStatus / mode switch has replaced, removed, or changed the live
// SIM on readerName AND invokes fn (a nonblocking helper ctrlQueue enqueue)
// before releasing c.mu.
func (c *desktopAppCore) withPublishedReaderGate(readerName, expectedICCID, expectedSessGen string, expectedOwnGen uint64, fn func() (bool, error)) (bool, error) {
	if c == nil {
		return false, errors.New("桌面核心不可用")
	}
	name := strings.TrimSpace(readerName)
	expectedICCID = strings.TrimSpace(expectedICCID)
	expectedSessGen = strings.TrimSpace(expectedSessGen)
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.localStatus == nil {
		return false, errors.New("缺少当前读卡器状态快照，已拦截发送")
	}
	var cur localReaderStatus
	found := false
	for _, r := range c.localStatus.Readers {
		if r.ReaderName == name {
			cur = r
			found = true
			break
		}
	}
	if !found || strings.ToLower(strings.TrimSpace(cur.SharingMode)) != "local" || !cur.CardPresent {
		return false, errors.New("读卡器当前已不在在位本机独占模式，已拦截发送")
	}
	curSess := strings.TrimSpace(cur.SessionGeneration)
	if curSess == "" || curSess != expectedSessGen {
		return false, errors.New("读卡器 SIM 会话代次在提交期间已变更，已拦截发送")
	}
	if cur.OwnershipGeneration != 0 && expectedOwnGen != 0 && cur.OwnershipGeneration != expectedOwnGen {
		return false, errors.New("读卡器独占归属代次在提交期间已变更，已拦截发送")
	}
	if curCard := strings.TrimSpace(cur.CardID); curCard != "" && expectedICCID != "" && curCard != expectedICCID {
		return false, errors.New("读卡器当前 SIM ICCID 在提交期间已变更，已拦截发送")
	}
	if obs, ok := c.observedSIMByReader[name]; ok && obs.matchesReader(cur) {
		if obsCard := strings.TrimSpace(obs.Identity.ICCID); obsCard != "" && expectedICCID != "" && obsCard != expectedICCID {
			return false, errors.New("读卡器已观测 SIM ICCID 在提交期间已变更，已拦截发送")
		}
	}
	if fn == nil {
		return true, nil
	}
	return fn()
}

// onLocalCallLeaseCleared resumes any previously blocked stale-runtime cleanup
// for readerName once an active/uncertain call lease has been confirmed ended.
func (c *desktopAppCore) onLocalCallLeaseCleared(readerName string) {
	if c == nil {
		return
	}
	name := strings.TrimSpace(readerName)
	if name == "" {
		return
	}
	c.mu.Lock()
	if c.reconcileLeaseWakeSeq == nil {
		c.reconcileLeaseWakeSeq = make(map[string]uint64)
	}
	c.reconcileLeaseWakeSeq[name]++
	pending, ok := c.pendingReconcileByReader[name]
	c.mu.Unlock()
	if !ok {
		return
	}
	c.launchBG(func(context.Context) {
		c.reconcileMismatchedRuntime(pending)
	})
}

// reconcileMismatchedRuntime tears down the exact outdated VoWiFi runtime
// instance staleVW if it is still installed and still mismatches the current
// reader generation under readerOpMu, then triggers single-reader auto-start
// for the current replacement SIM.
func (c *desktopAppCore) reconcileMismatchedRuntime(staleVW localVoWiFiSessionState) {
	if c == nil || c.localVoWiFi == nil {
		return
	}
	name := strings.TrimSpace(staleVW.ReaderName)
	if name == "" {
		return
	}
	c.mu.Lock()
	beforeHook := c.testBeforeReconcileRuntime
	afterHook := c.testAfterReconcileRuntime
	c.mu.Unlock()
	if afterHook != nil {
		defer afterHook(name, staleVW)
	}
	if beforeHook != nil {
		beforeHook(name, staleVW)
	}

	clearPendingIfMatchesLocked := func() {
		if pending, ok := c.pendingReconcileByReader[name]; ok && sameRuntimeInstance(pending, staleVW) {
			delete(c.pendingReconcileByReader, name)
		}
	}

	for {
		opMu := c.localVoWiFi.readerOpMu(name)
		opMu.Lock()
		vw, hasVW := c.localVoWiFi.SessionStateForReader(name)
		if !hasVW || vw.State == "" || vw.State == "stopped" || !sameRuntimeInstance(vw, staleVW) {
			opMu.Unlock()
			c.mu.Lock()
			clearPendingIfMatchesLocked()
			c.mu.Unlock()
			return
		}
		c.mu.Lock()
		var curReader localReaderStatus
		hasCurReader := false
		if c.localStatus != nil {
			for _, r := range c.localStatus.Readers {
				if r.ReaderName == name {
					curReader = r
					if obs, ok := c.observedSIMByReader[name]; ok && obs.matchesReader(r) {
						curReader.CardID = firstNonEmpty(r.CardID, obs.Identity.ICCID)
						curReader.SessionGeneration = firstNonEmpty(r.SessionGeneration, obs.SessionGeneration)
					}
					hasCurReader = true
					break
				}
			}
		}
		if hasCurReader && strings.ToLower(strings.TrimSpace(curReader.SharingMode)) == "local" && curReader.CardPresent && runtimeMatchesReader(vw, curReader) {
			clearPendingIfMatchesLocked()
			c.mu.Unlock()
			opMu.Unlock()
			return
		}
		// Publish exact-runtime cleanup claim and capture lease wakeup sequence
		// BEFORE checking teardown eligibility so a concurrent call-lease clearance
		// can never miss this pending cleanup.
		if c.pendingReconcileByReader == nil {
			c.pendingReconcileByReader = make(map[string]localVoWiFiSessionState)
		}
		c.pendingReconcileByReader[name] = staleVW
		wakeBefore := c.reconcileLeaseWakeSeq[name]
		stopErrHook := c.testAfterReconcileStopErr
		c.mu.Unlock()

		err := c.localVoWiFi.stopReaderLocked(name)
		opMu.Unlock()
		if err != nil {
			if stopErrHook != nil {
				stopErrHook(name, err)
			}
			c.mu.Lock()
			wakeChanged := c.reconcileLeaseWakeSeq[name] != wakeBefore
			if !wakeChanged {
				c.lastAutoStartErr[name] = err.Error()
			}
			c.mu.Unlock()
			if wakeChanged {
				// Call lease cleared during refusal window; immediately retry under readerOpMu.
				continue
			}
			c.scheduleRender()
			return
		}
		var nextAutoKey string
		c.mu.Lock()
		clearPendingIfMatchesLocked()
		delete(c.lastAutoStartErr, name)
		// Give the replacement SIM a fresh auto-start budget now that the blocking
		// stale runtime has been torn down (even if earlier retries expired while blocked).
		delete(c.autoStartRetries, name)
		delete(c.autoStartRetryKey, name)
		delete(c.autoStartRetryUntil, name)
		if c.localStatus != nil {
			for _, r := range c.localStatus.Readers {
				if r.ReaderName == name && strings.ToLower(strings.TrimSpace(r.SharingMode)) == "local" && r.CardPresent {
					nextAutoKey = localReaderSessionKey(r)
					break
				}
			}
		}
		c.mu.Unlock()
		c.scheduleRender()
		if nextAutoKey != "" {
			c.maybeAutoStartSingleReader(name, nextAutoKey)
		}
		return
	}
}

// MaybeAutoStartLocalReaders queues serialized auto-start admission for any
// attached local-exclusive reader whose SIM is ready when AutoRegisterOnLocal
// is enabled. Admission respects per-reader retry deadlines, revalidates live
// card identity, auto-register toggle, and manual-stop intent under readerOpMu,
// and schedules a per-reader bounded retry on transient refusals.
func (c *desktopAppCore) MaybeAutoStartLocalReaders(clearManualStops bool) {
	if c == nil || c.localVoWiFi == nil || c.vowifiOverrides == nil {
		return
	}
	if !c.vowifiOverrides.Snapshot().AutoRegisterOnLocal {
		return
	}
	activeStates := make(map[string]localVoWiFiSessionState)
	for _, s := range c.localVoWiFi.SnapshotStates() {
		activeStates[s.ReaderName] = s
	}

	type autoCandidate struct {
		readerName string
		key        string
	}
	var toStart []autoCandidate
	now := time.Now()
	c.mu.Lock()
	if clearManualStops {
		clear(c.manualStoppedGen)
		clear(c.autoStartedGen)
		clear(c.autoStartRetries)
		clear(c.autoStartRetryKey)
		clear(c.autoStartRetryUntil)
		clear(c.lastAutoStartErr)
	}
	if c.localStatus != nil {
		for _, r := range c.localStatus.Readers {
			if strings.ToLower(strings.TrimSpace(r.SharingMode)) != "local" || !r.CardPresent {
				continue
			}
			obs, hasObs := c.observedSIMByReader[r.ReaderName]
			if hasObs && !obs.matchesReader(r) {
				hasObs = false
			}
			rCheck := r
			if hasObs {
				rCheck.CardID = firstNonEmpty(r.CardID, obs.Identity.ICCID)
				rCheck.SessionGeneration = firstNonEmpty(r.SessionGeneration, obs.SessionGeneration)
			}
			if vw, ok := activeStates[r.ReaderName]; ok && vw.State != "" && vw.State != "stopped" && runtimeMatchesReader(vw, rCheck) {
				continue
			}
			if hasObs && obs.Identity.PINRequired {
				continue
			}
			iccid := rCheck.CardID
			if iccid == "" {
				// Wait for ReadLocalSIMIdentity to populate ICCID so ICCID->proxy/IMEI binding applies.
				continue
			}
			key := localReaderSessionKey(r)
			if c.manualStoppedGen[r.ReaderName] == key || c.autoStartedGen[r.ReaderName] == key || c.autoStartInFlight[r.ReaderName] == key {
				continue
			}
			if c.autoStartRetryKey[r.ReaderName] == key && now.Before(c.autoStartRetryUntil[r.ReaderName]) {
				continue
			}
			c.autoStartInFlight[r.ReaderName] = key
			toStart = append(toStart, autoCandidate{readerName: r.ReaderName, key: key})
		}
	}
	c.mu.Unlock()

	for _, cand := range toStart {
		candidate := cand
		c.launchBG(func(context.Context) {
			c.tryAutoStartReader(candidate.readerName, candidate.key)
		})
	}
}

// maybeAutoStartSingleReader claims and admits auto-start for ONLY readerName
// & expectedKey so one reader's backoff timer never retries another reader early.
func (c *desktopAppCore) maybeAutoStartSingleReader(readerName, expectedKey string) {
	if c == nil || c.localVoWiFi == nil || c.vowifiOverrides == nil {
		return
	}
	if !c.vowifiOverrides.Snapshot().AutoRegisterOnLocal {
		return
	}
	now := time.Now()
	c.mu.Lock()
	var matched bool
	if c.localStatus != nil {
		for _, r := range c.localStatus.Readers {
			if r.ReaderName == readerName && strings.ToLower(strings.TrimSpace(r.SharingMode)) == "local" && r.CardPresent {
				key := localReaderSessionKey(r)
				if key != expectedKey {
					break
				}
				if c.manualStoppedGen[readerName] == key || c.autoStartedGen[readerName] == key || c.autoStartInFlight[readerName] == key {
					break
				}
				if c.autoStartRetryKey[readerName] == key && now.Before(c.autoStartRetryUntil[readerName]) {
					break
				}
				c.autoStartInFlight[readerName] = key
				matched = true
				break
			}
		}
	}
	c.mu.Unlock()
	if matched {
		c.launchBG(func(context.Context) {
			c.tryAutoStartReader(readerName, expectedKey)
		})
	}
}

func (c *desktopAppCore) tryAutoStartReader(readerName, expectedKey string) {
	if c == nil || c.localVoWiFi == nil || c.vowifiOverrides == nil {
		return
	}
	c.mu.Lock()
	beforeHook := c.testBeforeAutoStartAdmit
	afterHook := c.testAfterAutoStartAdmit
	c.mu.Unlock()
	if afterHook != nil {
		defer afterHook(readerName)
	}
	if beforeHook != nil {
		beforeHook(readerName)
	}

	// Strict lock order: readerOpMu(readerName) -> c.mu (never reversed).
	opMu := c.localVoWiFi.readerOpMu(readerName)
	opMu.Lock()
	defer opMu.Unlock()

	clearInFlightLocked := func() {
		if c.autoStartInFlight[readerName] == expectedKey {
			delete(c.autoStartInFlight, readerName)
		}
	}

	if !c.vowifiOverrides.Snapshot().AutoRegisterOnLocal {
		c.mu.Lock()
		clearInFlightLocked()
		c.mu.Unlock()
		return
	}

	var cachedReader localReaderStatus
	eligible := false
	c.mu.Lock()
	if c.localStatus != nil {
		for _, r := range c.localStatus.Readers {
			if r.ReaderName == readerName && strings.ToLower(strings.TrimSpace(r.SharingMode)) == "local" && r.CardPresent {
				key := localReaderSessionKey(r)
				if key == expectedKey && c.manualStoppedGen[readerName] != key && c.autoStartedGen[readerName] != key {
					cachedReader = r
					eligible = true
				}
				break
			}
		}
	}
	if !eligible {
		clearInFlightLocked()
		c.mu.Unlock()
		return
	}
	c.mu.Unlock()

	if st, ok := c.localVoWiFi.SessionStateForReader(readerName); ok && st.State != "" && st.State != "stopped" && runtimeMatchesReader(st, cachedReader) {
		c.mu.Lock()
		clearInFlightLocked()
		c.autoStartedGen[readerName] = expectedKey
		delete(c.autoStartRetries, readerName)
		delete(c.autoStartRetryKey, readerName)
		delete(c.autoStartRetryUntil, readerName)
		delete(c.lastAutoStartErr, readerName)
		c.mu.Unlock()
		return
	}

	// Validate live SIM identity & card session generation BEFORE admitting start.
	liveReader, liveID, liveErr := c.verifyLiveLocalReader(c.baseCtx(), readerName)
	if liveErr != nil {
		c.scheduleAutoStartRetryLockedOrRecord(readerName, expectedKey, clearInFlightLocked, liveErr.Error())
		return
	}
	liveKey := localReaderSessionKey(liveReader)
	liveCard := firstNonEmpty(liveID.ICCID, liveReader.CardID)
	if liveID.PINRequired || liveCard == "" || strings.TrimSpace(liveReader.SessionGeneration) == "" {
		c.mu.Lock()
		clearInFlightLocked()
		c.mu.Unlock()
		return
	}
	c.mu.Lock()
	stoppedNow := c.manualStoppedGen[readerName] == expectedKey || c.manualStoppedGen[readerName] == liveKey
	alreadyStarted := c.autoStartedGen[readerName] == liveKey
	c.mu.Unlock()
	if stoppedNow || alreadyStarted || !c.vowifiOverrides.Snapshot().AutoRegisterOnLocal {
		c.mu.Lock()
		clearInFlightLocked()
		c.mu.Unlock()
		return
	}
	if st, ok := c.localVoWiFi.SessionStateForReader(readerName); ok && st.State != "" && st.State != "stopped" && runtimeMatchesReader(st, liveReader) {
		c.mu.Lock()
		clearInFlightLocked()
		c.autoStartedGen[readerName] = liveKey
		delete(c.autoStartRetries, readerName)
		delete(c.autoStartRetryKey, readerName)
		delete(c.autoStartRetryUntil, readerName)
		delete(c.lastAutoStartErr, readerName)
		c.mu.Unlock()
		return
	}

	err := c.localVoWiFi.startReaderLocked(liveReader, liveCard)
	if err == nil {
		c.mu.Lock()
		clearInFlightLocked()
		c.autoStartedGen[readerName] = liveKey
		delete(c.autoStartRetries, readerName)
		delete(c.autoStartRetryKey, readerName)
		delete(c.autoStartRetryUntil, readerName)
		delete(c.lastAutoStartErr, readerName)
		c.mu.Unlock()
		c.scheduleRender()
		return
	}
	c.scheduleAutoStartRetryLockedOrRecord(readerName, liveKey, clearInFlightLocked, err.Error())
}

func (c *desktopAppCore) scheduleAutoStartRetryLockedOrRecord(readerName, sessionKey string, clearInFlightLocked func(), errMsg string) {
	var retryDelay time.Duration
	c.mu.Lock()
	clearInFlightLocked()
	c.lastAutoStartErr[readerName] = errMsg
	if c.autoStartRetryKey[readerName] != sessionKey {
		c.autoStartRetryKey[readerName] = sessionKey
		c.autoStartRetries[readerName] = 0
		delete(c.autoStartRetryUntil, readerName)
	}
	attempt := c.autoStartRetries[readerName]
	if attempt < maxAutoStartTransientRetries && c.manualStoppedGen[readerName] != sessionKey {
		c.autoStartRetries[readerName] = attempt + 1
		base := c.autoStartRetryDelay
		if base <= 0 {
			base = 3 * time.Second
		}
		retryDelay = base << uint(attempt)
		c.autoStartRetryUntil[readerName] = time.Now().Add(retryDelay)
	}
	c.mu.Unlock()
	c.scheduleRender()
	if retryDelay > 0 {
		c.launchBG(func(bg context.Context) {
			timer := time.NewTimer(retryDelay)
			defer timer.Stop()
			select {
			case <-bg.Done():
				return
			case <-timer.C:
				c.maybeAutoStartSingleReader(readerName, sessionKey)
			}
		})
	}
}

// FindLocalReaderForCard returns the reader name and whether it currently has an
// active/non-stopped local VoWiFi runtime for a present local-mode reader holding cardID.
func (c *desktopAppCore) FindLocalReaderForCard(cardID string) (readerName string, active bool) {
	cardID = strings.TrimSpace(cardID)
	if cardID == "" {
		return "", false
	}
	vwByReader := make(map[string]localVoWiFiSessionState)
	if c.localVoWiFi != nil {
		for _, s := range c.localVoWiFi.SnapshotStates() {
			vwByReader[s.ReaderName] = s
		}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.localStatus == nil {
		return "", false
	}
	for _, r := range c.localStatus.Readers {
		if strings.ToLower(strings.TrimSpace(r.SharingMode)) != "local" || !r.CardPresent {
			continue
		}
		obs, hasObs := c.observedSIMByReader[r.ReaderName]
		obsICCID := ""
		if hasObs && obs.matchesReader(r) {
			obsICCID = obs.Identity.ICCID
		}
		vw := vwByReader[r.ReaderName]
		effCard := firstNonEmpty(r.CardID, obsICCID, vw.ICCID)
		if effCard == cardID {
			isRunning := vw.State != "" && vw.State != "stopped"
			return r.ReaderName, isRunning
		}
	}
	return "", false
}

func (c *desktopAppCore) ReadLocalSIMIdentity(ctx context.Context, readerName string) (agentsim.LocalSIMIdentity, error) {
	ops := c.getLocalOps()
	if ops == nil {
		return agentsim.LocalSIMIdentity{}, errors.New("本机硬件通道不可用")
	}
	readerName = strings.TrimSpace(readerName)
	if readerName == "" {
		return agentsim.LocalSIMIdentity{}, errors.New("reader_name is required")
	}
	var ownGen uint64
	var sessGen string
	c.mu.Lock()
	if c.localStatus != nil {
		for _, r := range c.localStatus.Readers {
			if r.ReaderName == readerName {
				ownGen = r.OwnershipGeneration
				sessGen = strings.TrimSpace(r.SessionGeneration)
				break
			}
		}
	}
	c.mu.Unlock()

	id, err := ops.ReadSIMIdentity(ctx, localSIMIdentityRequest{
		ReaderName:          readerName,
		OwnershipGeneration: ownGen,
	})
	if err != nil {
		return agentsim.LocalSIMIdentity{}, err
	}

	accepted := false
	var reconcileTarget *localReaderStatus
	c.mu.Lock()
	if c.localStatus == nil {
		// Standalone/early read before first LocalStatus: accept with captured generation.
		c.observedSIMByReader[readerName] = observedLocalSIM{
			Identity:            id,
			OwnershipGeneration: ownGen,
			SessionGeneration:   firstNonEmpty(id.SessionGeneration, sessGen),
		}
		accepted = true
	} else {
		for _, r := range c.localStatus.Readers {
			if r.ReaderName != readerName {
				continue
			}
			curMode := strings.ToLower(strings.TrimSpace(r.SharingMode))
			curSess := strings.TrimSpace(r.SessionGeneration)
			idSess := strings.TrimSpace(id.SessionGeneration)
			sameOwn := r.OwnershipGeneration == ownGen
			sameSess := (curSess == "" || sessGen == "" || curSess == sessGen) &&
				(curSess == "" || idSess == "" || curSess == idSess)
			sameCard := strings.TrimSpace(r.CardID) == "" || strings.TrimSpace(id.ICCID) == "" ||
				strings.TrimSpace(r.CardID) == strings.TrimSpace(id.ICCID)
			if curMode == "local" && r.CardPresent && sameOwn && sameSess && sameCard {
				c.observedSIMByReader[readerName] = observedLocalSIM{
					Identity:            id,
					OwnershipGeneration: r.OwnershipGeneration,
					SessionGeneration:   firstNonEmpty(idSess, curSess, sessGen),
				}
				accepted = true
				rSync := r
				rSync.CardID = firstNonEmpty(r.CardID, id.ICCID)
				rSync.SessionGeneration = firstNonEmpty(idSess, curSess, sessGen)
				reconcileTarget = &rSync
			}
			break
		}
	}
	c.mu.Unlock()
	if reconcileTarget != nil && c.localVoWiFi != nil {
		if st, ok := c.localVoWiFi.SessionStateForReader(readerName); ok && st.State != "" && st.State != "stopped" && !runtimeMatchesReader(st, *reconcileTarget) {
			staleVW := st
			c.launchBG(func(context.Context) {
				c.reconcileMismatchedRuntime(staleVW)
			})
		}
	}
	if accepted && !id.PINRequired && strings.TrimSpace(id.ICCID) != "" {
		c.MaybeAutoStartLocalReaders(false)
	}
	c.scheduleRender()
	return id, nil
}

func (c *desktopAppCore) SetReaderMode(ctx context.Context, readerName, mode string) (readerModeSwitchResponse, error) {
	ops := c.getLocalOps()
	if ops == nil {
		return readerModeSwitchResponse{}, errors.New("本机硬件通道不可用")
	}
	readerName = strings.TrimSpace(readerName)
	mode = strings.ToLower(strings.TrimSpace(mode))
	if readerName == "" || (mode != "shared" && mode != "local") {
		return readerModeSwitchResponse{}, errors.New("reader_name 与 mode (shared/local) 必填")
	}

	// Hold per-reader lock across stop, owner handoff, and publication of the
	// new mode so a queued auto-start cannot race the handoff and cause reader_busy.
	var resp readerModeSwitchResponse
	var err error
	func() {
		if c.localVoWiFi != nil {
			opMu := c.localVoWiFi.readerOpMu(readerName)
			opMu.Lock()
			defer opMu.Unlock()
			if mode == "shared" {
				if stopErr := c.localVoWiFi.stopReaderLocked(readerName); stopErr != nil {
					err = stopErr
					return
				}
			}
		}
		resp, err = ops.SetReaderMode(ctx, readerModeSwitchRequest{
			ReaderName: readerName,
			Mode:       mode,
		})
		if err != nil {
			return
		}
		c.mu.Lock()
		c.localStatusSeq++
		if c.readerStatusPublishedSeq == nil {
			c.readerStatusPublishedSeq = make(map[string]uint64)
		}
		c.readerStatusPublishedSeq[readerName] = c.localStatusSeq
		delete(c.pendingReconcileByReader, readerName)
		delete(c.observedSIMByReader, readerName)
		delete(c.manualStoppedGen, readerName)
		delete(c.autoStartedGen, readerName)
		delete(c.autoStartInFlight, readerName)
		delete(c.autoStartRetries, readerName)
		delete(c.autoStartRetryKey, readerName)
		delete(c.autoStartRetryUntil, readerName)
		delete(c.lastAutoStartErr, readerName)
		if c.localStatus != nil && len(resp.Readers) > 0 {
			for _, nr := range resp.Readers {
				if nr.ReaderName != readerName {
					continue
				}
				replaced := false
				for i := range c.localStatus.Readers {
					if c.localStatus.Readers[i].ReaderName == readerName {
						c.localStatus.Readers[i] = nr
						replaced = true
						break
					}
				}
				if !replaced {
					c.localStatus.Readers = append(c.localStatus.Readers, nr)
				}
				break
			}
		}
		c.mu.Unlock()
	}()
	if err != nil {
		return resp, err
	}

	// Immediately read live SIM identity after switching to Local Exclusive mode
	// so ICCID, MSISDN, and inline Proxy/IMEI bindings appear right away!
	if mode == "local" {
		idCtx, idCancel := context.WithTimeout(ctx, 10*time.Second)
		_, _ = c.ReadLocalSIMIdentity(idCtx, readerName)
		idCancel()
	}
	c.RefreshLocalStatus(ctx)
	return resp, nil
}

func (c *desktopAppCore) RescanReaders(ctx context.Context) ([]localReaderStatus, error) {
	ops := c.getLocalOps()
	if ops == nil {
		return nil, errors.New("本机硬件通道不可用")
	}
	readers, err := ops.RescanReaders(ctx)
	if err != nil {
		return nil, err
	}
	c.RefreshLocalStatus(ctx)
	return readers, nil
}

func (c *desktopAppCore) VerifyLocalSIMPIN(ctx context.Context, readerName, pin string) (agentlink.SIMPINResponse, error) {
	ops := c.getLocalOps()
	if ops == nil {
		return agentlink.SIMPINResponse{}, errors.New("本机硬件通道不可用")
	}
	readerName = strings.TrimSpace(readerName)
	var ownGen uint64
	var cardID string
	var matchedReader localReaderStatus
	foundReader := false
	c.mu.Lock()
	if c.localStatus != nil {
		for _, r := range c.localStatus.Readers {
			if r.ReaderName == readerName {
				ownGen = r.OwnershipGeneration
				cardID = r.CardID
				matchedReader = r
				foundReader = true
				break
			}
		}
	}
	if cardID == "" && foundReader {
		if obs, ok := c.observedSIMByReader[readerName]; ok && obs.matchesReader(matchedReader) && strings.TrimSpace(obs.Identity.ICCID) != "" {
			cardID = obs.Identity.ICCID
		}
	}
	c.mu.Unlock()
	resp, err := ops.VerifySIMPIN(ctx, localSIMPINVerifyRequest{
		OperationID:         newDesktopOpID("local-pin"),
		ReaderName:          readerName,
		OwnershipGeneration: ownGen,
		CardID:              cardID,
		Action:              "verify",
		PIN:                 strings.TrimSpace(pin),
	})
	if err == nil {
		_, _ = c.ReadLocalSIMIdentity(ctx, readerName)
	}
	return resp, err
}

func (c *desktopAppCore) StartLocalVoWiFi(readerName string) error {
	readerName = strings.TrimSpace(readerName)
	if readerName == "" {
		return errors.New("未指定有效的本机读卡器")
	}
	opMu := c.localVoWiFi.readerOpMu(readerName)
	opMu.Lock()
	defer opMu.Unlock()

	liveReader, liveID, liveErr := c.verifyLiveLocalReader(c.baseCtx(), readerName)
	if liveErr != nil {
		return fmt.Errorf("实时核验读卡器 SIM 状态失败，未变更当前 VoWiFi 会话：%w", liveErr)
	}
	if liveID.PINRequired {
		return errors.New("SIM 卡需要 PIN 解锁后才能启动本机 VoWiFi")
	}
	effCard := firstNonEmpty(liveID.ICCID, liveReader.CardID)
	sessGen := firstNonEmpty(liveID.SessionGeneration, liveReader.SessionGeneration)
	if effCard == "" || sessGen == "" {
		return errors.New("未读取到有效的 SIM ICCID 或会话代次，请先重新读取 SIM 身份")
	}
	liveReader.CardID = effCard
	liveReader.SessionGeneration = sessGen
	autoKey := localReaderSessionKey(liveReader)

	err := c.localVoWiFi.startReaderLocked(liveReader, effCard)
	if err == nil {
		c.mu.Lock()
		delete(c.manualStoppedGen, readerName)
		delete(c.autoStartInFlight, readerName)
		delete(c.autoStartRetries, readerName)
		delete(c.autoStartRetryKey, readerName)
		delete(c.autoStartRetryUntil, readerName)
		delete(c.lastAutoStartErr, readerName)
		c.autoStartedGen[readerName] = autoKey
		c.mu.Unlock()
	}
	c.scheduleRender()
	return err
}

func (c *desktopAppCore) StopLocalVoWiFi(readerName string) error {
	readerName = strings.TrimSpace(readerName)
	if readerName == "" {
		return nil
	}
	opMu := c.localVoWiFi.readerOpMu(readerName)
	opMu.Lock()
	defer opMu.Unlock()

	c.mu.Lock()
	var target localReaderStatus
	if c.localStatus != nil {
		for _, r := range c.localStatus.Readers {
			if r.ReaderName == readerName {
				target = r
				break
			}
		}
	}
	stopKey := localReaderSessionKey(target)
	c.mu.Unlock()

	err := c.localVoWiFi.stopReaderLocked(readerName)
	if err == nil {
		c.mu.Lock()
		c.localStatusSeq++
		if c.readerStatusPublishedSeq == nil {
			c.readerStatusPublishedSeq = make(map[string]uint64)
		}
		c.readerStatusPublishedSeq[readerName] = c.localStatusSeq
		delete(c.pendingReconcileByReader, readerName)
		c.manualStoppedGen[readerName] = stopKey
		delete(c.autoStartInFlight, readerName)
		delete(c.autoStartRetries, readerName)
		delete(c.autoStartRetryKey, readerName)
		delete(c.autoStartRetryUntil, readerName)
		delete(c.lastAutoStartErr, readerName)
		c.mu.Unlock()
	}
	c.scheduleRender()
	return err
}

func (c *desktopAppCore) ReconnectLocalVoWiFi(readerName string) error {
	readerName = strings.TrimSpace(readerName)
	if c.localVoWiFi.RetryNow(readerName) {
		c.scheduleRender()
		return nil
	}
	return c.StartLocalVoWiFi(readerName)
}

// ApplyLocalVoWiFiConfig applies newly persisted proxy/IMEI or carrier override
// settings to a matching local reader WITHOUT deleting or bypassing active
// carrier Retry-After deadlines, permanent carrier rejections, or call-lease
// guards. Live SIM ICCID, ownership generation, and session generation are
// verified against the owner BEFORE any teardown or retry wake.
func (c *desktopAppCore) ApplyLocalVoWiFiConfig(expectedCardID, targetReader string, startIfStopped bool) (applied bool, warning string) {
	if c == nil || c.localVoWiFi == nil {
		return false, ""
	}
	expectedCardID = strings.TrimSpace(expectedCardID)
	readerName := strings.TrimSpace(targetReader)
	if readerName == "" && expectedCardID != "" {
		matched, _ := c.FindLocalReaderForCard(expectedCardID)
		readerName = matched
	}
	if readerName == "" {
		return false, ""
	}

	opMu := c.localVoWiFi.readerOpMu(readerName)
	opMu.Lock()
	defer opMu.Unlock()

	rtState, hasRT := c.localVoWiFi.SessionStateForReader(readerName)

	// Verify live owner status & SIM identity BEFORE tearing down an existing
	// runtime or waking a retry loop (prevents acting on stale cached ICCID).
	liveReader, liveID, liveErr := c.verifyLiveLocalReader(c.baseCtx(), readerName)
	if liveErr != nil {
		return false, fmt.Sprintf("无法实时核验读卡器当前 SIM 卡状态，已仅保存配置：%v", liveErr)
	}
	if liveID.PINRequired {
		return false, "配置已保存；请先解锁 SIM PIN 后再启动 VoWiFi"
	}
	effCard := firstNonEmpty(liveID.ICCID, liveReader.CardID)
	sessGen := firstNonEmpty(liveID.SessionGeneration, liveReader.SessionGeneration)
	if effCard == "" || sessGen == "" {
		return false, "未读取到有效的 SIM ICCID 或会话代次，已仅保存配置"
	}
	if expectedCardID != "" && effCard != expectedCardID {
		return false, "读卡器当前 SIM 卡与保存目标 ICCID 不一致，已仅保存配置未切换运行状态"
	}

	// Stopped / no active runtime (or stale mismatched runtime from another SIM):
	// strictly honor startIfStopped for BOTH explicit apply_reader and auto-matched lookups.
	if !hasRT || rtState.State == "" || rtState.State == "stopped" || !runtimeMatchesReader(rtState, liveReader) {
		if !startIfStopped {
			return false, ""
		}
		if h, active := c.localVoWiFi.ActiveCarrierHoldoff(effCard, sessGen); active {
			if h.Permanent {
				return false, "配置已保存；该卡处于运营商永久拒绝保护状态"
			}
			remSec := int((time.Until(h.Until) + time.Second - 1) / time.Second)
			if remSec < 1 {
				remSec = 1
			}
			return false, fmt.Sprintf("配置已保存；当前遵循运营商 Retry-After 退避窗口，将在 %ds 后允许重试", remSec)
		}
		if err := c.localVoWiFi.startReaderLocked(liveReader, effCard); err != nil {
			return false, err.Error()
		}
		autoKey := localReaderSessionKey(liveReader)
		c.mu.Lock()
		delete(c.manualStoppedGen, readerName)
		delete(c.autoStartInFlight, readerName)
		delete(c.autoStartRetries, readerName)
		delete(c.autoStartRetryKey, readerName)
		delete(c.autoStartRetryUntil, readerName)
		delete(c.lastAutoStartErr, readerName)
		c.autoStartedGen[readerName] = autoKey
		c.mu.Unlock()
		c.scheduleRender()
		return true, ""
	}

	switch rtState.State {
	case "retrying":
		woken, _, reason := c.localVoWiFi.WakeLocalBackoffPreservingHoldoff(readerName)
		if woken {
			c.scheduleRender()
			return true, ""
		}
		return false, reason

	case "permanent_failed":
		if h, active := c.localVoWiFi.ActiveCarrierHoldoff(effCard, sessGen); active && h.Permanent {
			return false, "配置已保存；该卡处于运营商永久拒绝保护状态"
		}
		if !startIfStopped && rtState.Code != "proxy_pool_unreadable" {
			return false, "配置已保存；该卡当前处于停机保护状态"
		}
		if err := c.localVoWiFi.startReaderLocked(liveReader, effCard); err != nil {
			return false, err.Error()
		}
		c.scheduleRender()
		return true, ""

	case "pin_required":
		return false, "配置已保存；请先解锁 SIM PIN 后再启动 VoWiFi"

	default:
		// "registered" or "starting": restart helper so new proxy/IMEI/override takes effect,
		// preserving any carrier holdoff and enforcing active-call teardown guards.
		if h, active := c.localVoWiFi.ActiveCarrierHoldoff(effCard, sessGen); active {
			if h.Permanent {
				return false, "配置已保存；该卡处于运营商永久拒绝保护状态"
			}
			remSec := int((time.Until(h.Until) + time.Second - 1) / time.Second)
			if remSec < 1 {
				remSec = 1
			}
			return false, fmt.Sprintf("配置已保存；当前遵循运营商 Retry-After 退避窗口，将在 %ds 后自动按新配置重试", remSec)
		}
		if err := c.localVoWiFi.startReaderLocked(liveReader, effCard); err != nil {
			return false, err.Error()
		}
		c.scheduleRender()
		return true, ""
	}
}

// ApplyDefaultVoWiFiOverridesToRunning applies updated global default carrier
// overrides to all currently running local readers that do not have a per-card
// override, honoring call-lease and carrier holdoff guards.
func (c *desktopAppCore) ApplyDefaultVoWiFiOverridesToRunning() (appliedCount int, warnings []string) {
	if c == nil || c.localVoWiFi == nil || c.vowifiOverrides == nil {
		return 0, nil
	}
	ovSnap := c.vowifiOverrides.Snapshot()
	activeStates := c.localVoWiFi.SnapshotStates()
	activeByReader := make(map[string]localVoWiFiSessionState, len(activeStates))
	for _, s := range activeStates {
		if s.State != "" && s.State != "stopped" {
			activeByReader[s.ReaderName] = s
		}
	}

	type targetPair struct {
		readerName string
		cardID     string
	}
	var targets []targetPair
	c.mu.Lock()
	if c.localStatus != nil {
		for _, r := range c.localStatus.Readers {
			if strings.ToLower(strings.TrimSpace(r.SharingMode)) != "local" || !r.CardPresent {
				continue
			}
			st, running := activeByReader[r.ReaderName]
			if !running {
				continue
			}
			obs, hasObs := c.observedSIMByReader[r.ReaderName]
			obsICCID := ""
			if hasObs && obs.matchesReader(r) {
				obsICCID = obs.Identity.ICCID
			}
			effCard := firstNonEmpty(r.CardID, obsICCID, st.ICCID)
			if effCard != "" {
				if _, hasPerCard := ovSnap.CardOverrides[effCard]; hasPerCard {
					continue
				}
			}
			targets = append(targets, targetPair{readerName: r.ReaderName, cardID: effCard})
		}
	}
	c.mu.Unlock()

	for _, t := range targets {
		applied, warn := c.ApplyLocalVoWiFiConfig(t.cardID, t.readerName, false)
		if applied {
			appliedCount++
		}
		if warn != "" {
			warnings = append(warnings, fmt.Sprintf("%s: %s", t.readerName, warn))
		}
	}
	return appliedCount, warnings
}

// --- Audio endpoints & 500ms self-test ---

func (c *desktopAppCore) RefreshAudioEndpoints() {
	if c.comms == nil {
		return
	}
	factory := c.comms.getAudioFactory()
	if factory == nil {
		return
	}
	play, capDev, err := factory.ListEndpoints()
	c.mu.Lock()
	if err != nil {
		c.audioErr = err.Error()
	} else {
		c.playbackDevices = play
		c.captureDevices = capDev
		c.audioErr = ""
	}
	c.mu.Unlock()
	c.scheduleRender()
}

func (c *desktopAppCore) SelectAudioEndpoints(playbackID, captureID string) {
	c.mu.Lock()
	c.selectedPlayID = strings.TrimSpace(playbackID)
	c.selectedCapID = strings.TrimSpace(captureID)
	c.mu.Unlock()
	if c.comms != nil {
		c.comms.SetAudioEndpoints(playbackID, captureID)
	}
	c.saveUIPrefs()
	c.scheduleRender()
}

func (c *desktopAppCore) ProbeAudio(ctx context.Context) (AudioProbeResult, error) {
	if c.comms == nil {
		return AudioProbeResult{}, errors.New("音频引擎未初始化")
	}
	c.mu.Lock()
	playID := c.selectedPlayID
	capID := c.selectedCapID
	c.mu.Unlock()
	return ProbeAudioEndpoints(ctx, c.comms.getAudioFactory(), playID, capID, 500*time.Millisecond)
}

// --- Local & Remote eSIM orchestration (ESIM_FINAL) ---

func (c *desktopAppCore) registerDownloadBridge(opID string, closeFn func()) {
	if strings.TrimSpace(opID) == "" || closeFn == nil {
		return
	}
	c.mu.Lock()
	if c.closed.Load() {
		c.mu.Unlock()
		closeFn()
		return
	}
	prev := c.activeDownloadBridges[opID]
	c.activeDownloadBridges[opID] = closeFn
	c.mu.Unlock()
	if prev != nil {
		prev()
	}
}

func (c *desktopAppCore) closeDownloadBridge(opID string) {
	if strings.TrimSpace(opID) == "" {
		return
	}
	c.mu.Lock()
	fn := c.activeDownloadBridges[opID]
	delete(c.activeDownloadBridges, opID)
	c.mu.Unlock()
	if fn != nil {
		fn()
	}
}

func (c *desktopAppCore) LoadLocalESIMInventory(ctx context.Context, readerName, preferredEID string, refresh bool) (localESIMState, error) {
	ops := c.getLocalOps()
	if ops == nil {
		return localESIMState{}, errors.New("本机硬件通道不可用")
	}
	readerName = strings.TrimSpace(readerName)
	preferredEID = strings.TrimSpace(preferredEID)
	if readerName == "" {
		return localESIMState{}, errors.New("请先选择一个本机读卡器")
	}

	c.mu.Lock()
	c.localESIMLoading = true
	c.localESIMErr = ""
	var hintOwnGen uint64
	if c.localStatus != nil {
		for _, r := range c.localStatus.Readers {
			if r.ReaderName == readerName {
				hintOwnGen = r.OwnershipGeneration
				break
			}
		}
	}
	c.mu.Unlock()
	c.scheduleRender()

	defer func() {
		c.mu.Lock()
		c.localESIMLoading = false
		c.mu.Unlock()
		c.scheduleRender()
	}()

	inv, err := ops.ESIMInventory(ctx, localESIMInventoryRequest{
		ReaderName:          readerName,
		OwnershipGeneration: hintOwnGen,
		EID:                 preferredEID,
		Refresh:             refresh,
	})
	if err != nil && preferredEID != "" {
		inv, err = ops.ESIMInventory(ctx, localESIMInventoryRequest{
			ReaderName:          readerName,
			OwnershipGeneration: hintOwnGen,
			Refresh:             refresh,
		})
		preferredEID = ""
	}
	if err != nil {
		c.mu.Lock()
		c.localESIMErr = err.Error()
		c.mu.Unlock()
		return localESIMState{ReaderName: readerName, LastError: err.Error()}, err
	}

	var euicc *agentlink.EUICCFact
	if preferredEID != "" {
		for i := range inv.SecureElements {
			if strings.EqualFold(strings.TrimSpace(inv.SecureElements[i].EUICC.EID), preferredEID) {
				cp := inv.SecureElements[i].EUICC
				euicc = &cp
				break
			}
		}
	}
	if euicc == nil {
		euicc = inv.EUICC
	}
	if euicc == nil && len(inv.SecureElements) > 0 {
		cp := inv.SecureElements[0].EUICC
		euicc = &cp
	}
	eid := ""
	if euicc != nil {
		eid = strings.TrimSpace(euicc.EID)
	}
	ownGen := inv.OwnershipGeneration
	if ownGen == 0 {
		ownGen = hintOwnGen
	}
	st := localESIMState{
		ReaderName:          inv.ReaderName,
		SessionGeneration:   inv.SessionGeneration,
		OwnershipGeneration: ownGen,
		CardID:              inv.CardID,
		EID:                 eid,
		EUICC:               euicc,
		SecureElements:      append([]agentlink.EUICCSlotFact(nil), inv.SecureElements...),
		Deletions:           append([]localESIMDeletionRecord(nil), inv.Deletions...),
		ReplayIntents:       append([]localESIMReplayIntentRecord(nil), inv.ReplayIntents...),
		UpdatedAt:           time.Now(),
	}
	if eid != "" {
		var storeErrs []string
		for _, svcArch := range inv.ArchivedNotifs {
			if err := c.esimStore.UpsertNotification(archiveRecordToDPAPI(svcArch)); err != nil {
				storeErrs = append(storeErrs, err.Error())
			}
		}
		if notifResp, notifErr := ops.ESIMNotifications(ctx, localESIMNotificationRequest{
			OperationID:         newDesktopOpID("esim-notif-list"),
			ReaderName:          readerName,
			SessionGeneration:   inv.SessionGeneration,
			OwnershipGeneration: ownGen,
			EID:                 eid,
		}); notifErr == nil && notifResp.Failure == nil {
			st.CardNotifications = notifResp.Entries
			for _, n := range notifResp.Entries {
				entry := localESIMArchivedNotification{
					EID:               eid,
					SeqNumber:         n.SequenceNumber,
					Operation:         n.Event,
					Address:           n.Address,
					ICCID:             n.ICCID,
					RetainPermanently: strings.EqualFold(n.Event, "delete"),
					RetainedOnCard:    true,
				}
				if strings.EqualFold(n.Event, "delete") {
					expected := n
					if archResp, archErr := ops.ESIMNotifications(ctx, localESIMNotificationRequest{
						OperationID:         newDesktopOpID("esim-notif-arch"),
						ReaderName:          readerName,
						SessionGeneration:   inv.SessionGeneration,
						OwnershipGeneration: ownGen,
						EID:                 eid,
						Action:              agentlink.EUICCNotificationArchive,
						Expected:            &expected,
					}); archErr == nil && archResp.Failure == nil && len(archResp.Payload) > 0 {
						sum := sha256.Sum256(archResp.Payload)
						entry.PayloadB64 = base64.StdEncoding.EncodeToString(archResp.Payload)
						entry.PayloadSHA256 = hex.EncodeToString(sum[:])
					}
				}
				if err := c.esimStore.UpsertNotification(entry); err != nil {
					storeErrs = append(storeErrs, err.Error())
				}
			}
		}
		if archived, listErr := c.esimStore.ListByEID(eid); listErr == nil {
			st.ArchivedNotifs = archived
		} else {
			storeErrs = append(storeErrs, listErr.Error())
		}
		if flushErr := c.flushPendingDownloadReceipts(); flushErr != nil {
			storeErrs = append(storeErrs, flushErr.Error())
		}
		if receipts, recErr := c.esimStore.ListDownloadReceiptsByEID(eid); recErr == nil {
			for _, rec := range receipts {
				if !isUnresolvedESIMDownloadReceiptState(rec.State) {
					continue
				}
				pCtx, pCancel := context.WithTimeout(ctx, 8*time.Second)
				pResp, pErr := ops.ESIMDownload(pCtx, localESIMDownloadRequest{
					OperationID:         rec.OperationID,
					ReaderName:          readerName,
					SessionGeneration:   inv.SessionGeneration,
					OwnershipGeneration: ownGen,
					EID:                 eid,
					Action:              agentlink.EUICCDownloadStatus,
				})
				pCancel()
				if pErr == nil && pResp.Failure == nil && pResp.Job != nil {
					updated := localESIMDownloadReceiptFromJob(rec.OperationID, readerName, eid, rec.SMDPAddress, ownGen, pResp.Job)
					if upErr := c.esimStore.UpsertDownloadReceipt(updated); upErr != nil {
						c.recordPendingDownloadReceipt(updated, fmt.Sprintf("eSIM 下载结果未知/回执落盘失败 (operation_id=%s，观察状态=%s)：%v", rec.OperationID, updated.State, upErr))
						storeErrs = append(storeErrs, upErr.Error())
						c.reconcileLocalESIMDownloadAsync(rec.OperationID, readerName, eid, ownGen, rec.SMDPAddress)
					} else if isESIMDownloadTerminal(pResp.Job.State) {
						c.clearResolvedDownloadOp(rec.OperationID)
					} else {
						c.reconcileLocalESIMDownloadAsync(rec.OperationID, readerName, eid, ownGen, rec.SMDPAddress)
					}
				} else {
					c.reconcileLocalESIMDownloadAsync(rec.OperationID, readerName, eid, ownGen, rec.SMDPAddress)
				}
			}
			if refreshedReceipts, rErr := c.esimStore.ListDownloadReceiptsByEID(eid); rErr == nil {
				st.DownloadReceipts = refreshedReceipts
			} else {
				st.DownloadReceipts = receipts
			}
		} else {
			storeErrs = append(storeErrs, recErr.Error())
		}
		if len(storeErrs) > 0 {
			st.LastError = storeErrs[0]
		}
	}

	cp := st
	c.mu.Lock()
	c.localESIMState = &cp
	c.localESIMErr = st.LastError
	c.mu.Unlock()
	return st, nil
}

func (c *desktopAppCore) DeleteLocalESIMProfile(ctx context.Context, iccid, confirmICCID, confirmLast4 string, recoverOpID string) (localESIMDeleteResponse, error) {
	ops := c.getLocalOps()
	if ops == nil {
		return localESIMDeleteResponse{}, errors.New("本机硬件通道不可用")
	}
	if err := c.esimStore.HealthError(); err != nil {
		return localESIMDeleteResponse{}, fmt.Errorf("本地 DPAPI eSIM 归档库不可读，已 fail-closed 拒绝：%w", err)
	}
	c.mu.Lock()
	st := c.localESIMState
	c.mu.Unlock()
	if st == nil || st.ReaderName == "" || st.EID == "" {
		return localESIMDeleteResponse{}, errors.New("请先加载本机 eUICC 库存")
	}
	var req localESIMDeleteRequest
	if strings.TrimSpace(recoverOpID) != "" {
		req = localESIMDeleteRequest{
			OperationID:         strings.TrimSpace(recoverOpID),
			ReaderName:          st.ReaderName,
			SessionGeneration:   st.SessionGeneration,
			OwnershipGeneration: st.OwnershipGeneration,
			EID:                 st.EID,
			ICCID:               strings.TrimSpace(iccid),
			RecoverOnly:         true,
		}
	} else {
		iccid = strings.TrimSpace(iccid)
		if confirmICCID != "" && confirmICCID != iccid {
			return localESIMDeleteResponse{}, errors.New("ESIM_FINAL：确认 ICCID 与目标 Profile 不一致")
		}
		req = localESIMDeleteRequest{
			OperationID:                 newDesktopOpID("esim-del"),
			ReaderName:                  st.ReaderName,
			SessionGeneration:           st.SessionGeneration,
			OwnershipGeneration:         st.OwnershipGeneration,
			EID:                         st.EID,
			ICCID:                       iccid,
			ConfirmICCID:                iccid,
			ConfirmLast4:                strings.TrimSpace(confirmLast4),
			ConfirmPermanentDelete:      true,
			ConfirmDeliveryMayBePending: true,
		}
	}
	resp, err := ops.DeleteESIMProfile(ctx, req)
	var persistErrs []error
	for _, arch := range resp.Archives {
		if upErr := c.esimStore.UpsertNotification(archiveRecordToDPAPI(arch)); upErr != nil {
			persistErrs = append(persistErrs, upErr)
		}
	}
	if err != nil {
		joined := errors.Join(append([]error{err}, persistErrs...)...)
		c.mu.Lock()
		c.localESIMErr = joined.Error()
		c.mu.Unlock()
		c.scheduleRender()
		if resp.NeedsRecover {
			return resp, fmt.Errorf("物理删除进入待恢复状态 (%s，operation_id=%s)，请刷新库存并核对删除通知：%w", firstNonEmpty(resp.Code, "needs_recover"), req.OperationID, joined)
		}
		return resp, joined
	}
	if !resp.OK || resp.NeedsRecover {
		recErr := fmt.Errorf("物理删除未完成通知归档 (%s，operation_id=%s)，需要恢复核对", firstNonEmpty(resp.Code, resp.Operation.Code, "needs_recover"), req.OperationID)
		c.mu.Lock()
		c.localESIMErr = recErr.Error()
		c.mu.Unlock()
		c.scheduleRender()
		return resp, errors.Join(append([]error{recErr}, persistErrs...)...)
	}
	if len(persistErrs) > 0 {
		pErr := fmt.Errorf("服务端已完成物理删除 (operation_id=%s)，但同步本地 DPAPI 归档失败（需要恢复核对）：%w", req.OperationID, errors.Join(persistErrs...))
		c.mu.Lock()
		c.localESIMErr = pErr.Error()
		c.mu.Unlock()
		c.scheduleRender()
		return resp, pErr
	}
	_, _ = c.LoadLocalESIMInventory(ctx, st.ReaderName, st.EID, true)
	return resp, nil
}

func localESIMDownloadReceiptFromJob(opID, readerName, eid, smdpAddr string, ownGen uint64, job *agentlink.EUICCDownloadJob) localESIMDownloadReceipt {
	rec := localESIMDownloadReceipt{
		OperationID:         opID,
		ReaderName:          readerName,
		OwnershipGeneration: ownGen,
		EID:                 eid,
		SMDPAddress:         smdpAddr,
		UpdatedAt:           time.Now().UTC(),
	}
	if job != nil {
		rec.State = string(job.State)
		rec.Stage = string(job.Stage)
		rec.Code = job.Code
		if job.Metadata != nil {
			rec.ICCID = job.Metadata.ICCID
			rec.ProfileName = job.Metadata.ProfileName
			rec.ServiceProviderName = job.Metadata.ServiceProviderName
		}
	}
	return rec
}

func (c *desktopAppCore) cachedReaderOwnershipGeneration(readerName string, fallback uint64) uint64 {
	readerName = strings.TrimSpace(readerName)
	c.mu.Lock()
	defer c.mu.Unlock()
	if readerName != "" && c.localStatus != nil {
		for _, r := range c.localStatus.Readers {
			if r.ReaderName == readerName && r.OwnershipGeneration > 0 {
				return r.OwnershipGeneration
			}
		}
	}
	if readerName != "" && c.localESIMState != nil && c.localESIMState.ReaderName == readerName && c.localESIMState.OwnershipGeneration > 0 {
		return c.localESIMState.OwnershipGeneration
	}
	return fallback
}

func (c *desktopAppCore) recordPendingDownloadReceipt(rec localESIMDownloadReceipt, errMsg string) {
	c.mu.Lock()
	if c.pendingDownloadReceipts == nil {
		c.pendingDownloadReceipts = make(map[string]localESIMDownloadReceipt)
	}
	c.pendingDownloadReceipts[rec.OperationID] = rec
	c.activeDownloadOp = rec.OperationID
	if strings.TrimSpace(errMsg) != "" {
		c.localESIMErr = errMsg
	}
	c.mu.Unlock()
	c.scheduleRender()
}

func (c *desktopAppCore) clearResolvedDownloadOp(opID string) {
	c.closeDownloadBridge(opID)
	c.mu.Lock()
	delete(c.pendingDownloadReceipts, opID)
	if c.activeDownloadOp == opID {
		c.activeDownloadOp = ""
	}
	c.mu.Unlock()
	c.scheduleRender()
}

func isESIMOwnershipGenerationRefreshError(resp agentlink.EUICCDownloadResponse, err error) bool {
	code := ""
	if resp.Failure != nil && strings.TrimSpace(resp.Failure.Code) != "" {
		code = strings.TrimSpace(resp.Failure.Code)
	} else if err != nil {
		var apiErr *coreAPIError
		if errors.As(err, &apiErr) && apiErr != nil {
			code = strings.TrimSpace(apiErr.Code)
		}
	}
	return code == "ownership_generation_required" || code == "ownership_generation_mismatch"
}

func (c *desktopAppCore) invalidateCachedReaderOwnershipGeneration(readerName string) {
	readerName = strings.TrimSpace(readerName)
	if readerName == "" {
		return
	}
	c.mu.Lock()
	if c.localStatus != nil {
		for i := range c.localStatus.Readers {
			if c.localStatus.Readers[i].ReaderName == readerName {
				c.localStatus.Readers[i].OwnershipGeneration = 0
			}
		}
	}
	if c.localESIMState != nil && c.localESIMState.ReaderName == readerName {
		c.localESIMState.OwnershipGeneration = 0
	}
	c.mu.Unlock()
}

func (c *desktopAppCore) flushPendingDownloadReceipts() error {
	c.mu.Lock()
	pending := make([]localESIMDownloadReceipt, 0, len(c.pendingDownloadReceipts))
	for _, rec := range c.pendingDownloadReceipts {
		pending = append(pending, rec)
	}
	c.mu.Unlock()
	var firstErr error
	for _, rec := range pending {
		if err := c.esimStore.UpsertDownloadReceipt(rec); err != nil {
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		c.mu.Lock()
		delete(c.pendingDownloadReceipts, rec.OperationID)
		if !isUnresolvedESIMDownloadReceiptState(rec.State) && c.activeDownloadOp == rec.OperationID {
			c.activeDownloadOp = ""
		}
		c.mu.Unlock()
		if !isUnresolvedESIMDownloadReceiptState(rec.State) {
			c.closeDownloadBridge(rec.OperationID)
		}
	}
	if len(pending) > 0 && firstErr == nil {
		c.scheduleRender()
	}
	return firstErr
}

// StartESIMDownloadRecovery scans DPAPI-retained download receipts on startup or
// hardware attachment and launches background status reconciliation for any
// queued/running/uncertain operation so interrupted or receipt-write-failed
// downloads recover automatically and block duplicate retries until settled.
// If the reader's ownership generation is not yet available (e.g. before local
// status has loaded), reconciliation is deferred without permanently wedging
// activeDownloadOp; RefreshLocalStatus re-triggers recovery once status arrives.
func (c *desktopAppCore) StartESIMDownloadRecovery() {
	if c == nil || c.closed.Load() || c.getLocalOps() == nil || c.esimStore == nil {
		return
	}
	_, receipts, err := c.esimStore.ListAllSummary()
	if err != nil {
		return
	}

	for _, rec := range receipts {
		if !isUnresolvedESIMDownloadReceiptState(rec.State) {
			continue
		}
		ownGen := c.cachedReaderOwnershipGeneration(rec.ReaderName, rec.OwnershipGeneration)
		if ownGen == 0 {
			// Defer until RefreshLocalStatus or LoadLocalESIMInventory observes a valid
			// non-zero OwnershipGeneration; duplicate starts remain blocked by the
			// durable unresolved receipt check in StartLocalESIMDownload.
			continue
		}
		c.mu.Lock()
		if c.activeDownloadOp == "" {
			c.activeDownloadOp = rec.OperationID
		}
		c.mu.Unlock()
		c.reconcileLocalESIMDownloadAsync(rec.OperationID, rec.ReaderName, rec.EID, ownGen, rec.SMDPAddress)
	}
}

func (c *desktopAppCore) reconcileLocalESIMDownloadAsync(opID, readerName, eid string, ownGen uint64, smdpAddr string) {
	opID = strings.TrimSpace(opID)
	if c == nil || c.closed.Load() || opID == "" {
		return
	}
	c.mu.Lock()
	if c.reconcilingDownloadOps == nil {
		c.reconcilingDownloadOps = make(map[string]bool)
	}
	if c.reconcilingDownloadOps[opID] {
		c.mu.Unlock()
		return
	}
	c.reconcilingDownloadOps[opID] = true
	if c.activeDownloadOp == "" {
		c.activeDownloadOp = opID
	}
	pollInterval := c.downloadPollInterval
	c.mu.Unlock()
	if pollInterval <= 0 {
		pollInterval = 1500 * time.Millisecond
	}

	c.launchBG(func(bg context.Context) {
		defer func() {
			c.mu.Lock()
			delete(c.reconcilingDownloadOps, opID)
			c.mu.Unlock()
			c.scheduleRender()
		}()
		backoff := pollInterval
		curOwnGen := ownGen
		for {
			if bg.Err() != nil || c.closed.Load() {
				c.closeDownloadBridge(opID)
				return
			}
			_ = c.flushPendingDownloadReceipts()
			ops := c.getLocalOps()
			if ops != nil {
				effOwnGen := c.cachedReaderOwnershipGeneration(readerName, curOwnGen)
				if effOwnGen == 0 {
					c.RefreshLocalStatus(bg)
					effOwnGen = c.cachedReaderOwnershipGeneration(readerName, curOwnGen)
				}
				if effOwnGen > 0 {
					curOwnGen = effOwnGen
					pCtx, pCancel := context.WithTimeout(bg, 8*time.Second)
					pResp, pErr := ops.ESIMDownload(pCtx, localESIMDownloadRequest{
						OperationID:         opID,
						ReaderName:          readerName,
						OwnershipGeneration: effOwnGen,
						EID:                 eid,
						Action:              agentlink.EUICCDownloadStatus,
					})
					pCancel()
					if pErr == nil && pResp.Failure == nil && pResp.Job != nil {
						rec := localESIMDownloadReceiptFromJob(opID, readerName, eid, smdpAddr, effOwnGen, pResp.Job)
						upErr := c.esimStore.UpsertDownloadReceipt(rec)
						if upErr != nil {
							c.recordPendingDownloadReceipt(rec, fmt.Sprintf("eSIM 下载结果未知/回执落盘失败 (operation_id=%s，观察状态=%s)：%v", opID, rec.State, upErr))
						} else {
							c.mu.Lock()
							delete(c.pendingDownloadReceipts, opID)
							c.mu.Unlock()
							c.scheduleRender()
							if isESIMDownloadTerminal(pResp.Job.State) {
								c.clearResolvedDownloadOp(opID)
								c.mu.Lock()
								if strings.Contains(c.localESIMErr, opID) {
									c.localESIMErr = ""
								}
								c.mu.Unlock()
								if strings.TrimSpace(readerName) != "" {
									invCtx, invCancel := context.WithTimeout(bg, 12*time.Second)
									_, _ = c.LoadLocalESIMInventory(invCtx, readerName, eid, true)
									invCancel()
								}
								return
							}
							backoff = pollInterval
						}
					} else {
						if isESIMOwnershipGenerationRefreshError(pResp, pErr) {
							curOwnGen = 0
							c.invalidateCachedReaderOwnershipGeneration(readerName)
							c.RefreshLocalStatus(bg)
						}
						backoff *= 2
						if backoff > 5*time.Second {
							backoff = 5 * time.Second
						}
					}
				} else {
					backoff *= 2
					if backoff > 5*time.Second {
						backoff = 5 * time.Second
					}
				}
			}
			select {
			case <-bg.Done():
				c.closeDownloadBridge(opID)
				return
			case <-time.After(backoff):
			}
		}
	})
}

func (c *desktopAppCore) StartLocalESIMDownload(ctx context.Context, activationCode, confirmationCode, imei, proxyID string) (agentlink.EUICCDownloadResponse, error) {
	ops := c.getLocalOps()
	if ops == nil {
		return agentlink.EUICCDownloadResponse{}, errors.New("本机硬件通道不可用")
	}
	parsedCode, err := parseLPAActivationCode(activationCode)
	if err != nil {
		return agentlink.EUICCDownloadResponse{}, err
	}
	if err := c.esimStore.HealthError(); err != nil {
		return agentlink.EUICCDownloadResponse{}, fmt.Errorf("本地 DPAPI eSIM 存储不可读：%w", err)
	}
	_ = c.flushPendingDownloadReceipts()

	c.mu.Lock()
	st := c.localESIMState
	activeOp := c.activeDownloadOp
	pendingCount := len(c.pendingDownloadReceipts)
	c.mu.Unlock()
	if st == nil || st.ReaderName == "" || st.EID == "" {
		return agentlink.EUICCDownloadResponse{}, errors.New("请先加载本机 eUICC 库存")
	}
	if activeOp != "" || pendingCount > 0 {
		c.StartESIMDownloadRecovery()
		return agentlink.EUICCDownloadResponse{}, fmt.Errorf("存在未确认或尚未落盘的本机 eSIM 下载任务 (%s)，已 fail-closed 拒绝重复启动，请等待状态对账完成", firstNonEmpty(activeOp, "pending_receipt"))
	}
	if existingOp, hasUnresolved, uErr := c.esimStore.HasUnresolvedDownloadReceipt(st.EID); uErr != nil {
		return agentlink.EUICCDownloadResponse{}, fmt.Errorf("校验本机 eSIM 下载回执失败（已 fail-closed 拒绝启动）：%w", uErr)
	} else if hasUnresolved {
		c.StartESIMDownloadRecovery()
		return agentlink.EUICCDownloadResponse{}, fmt.Errorf("eUICC %s 存在未终态下载记录 (%s)，已 fail-closed 拒绝重复发起下载，正在自动对账", st.EID, existingOp)
	}

	var proxyProfile *clientproxy.Profile
	if strings.TrimSpace(proxyID) != "" {
		snap, snapErr := c.proxyPool.Snapshot()
		if snapErr != nil {
			return agentlink.EUICCDownloadResponse{}, snapErr
		}
		p, ok := snap.FindProfile(proxyID)
		if !ok || p == nil {
			return agentlink.EUICCDownloadResponse{}, fmt.Errorf("未找到代理节点：%s", proxyID)
		}
		proxyProfile = p
	}
	rawProxyProfile, marshalErr := marshalESIMProxyProfile(proxyProfile)
	if marshalErr != nil {
		return agentlink.EUICCDownloadResponse{}, marshalErr
	}
	proxySpec, closeBridge, err := startESIMProxyBridge(ctx, proxyProfile)
	if err != nil {
		return agentlink.EUICCDownloadResponse{}, err
	}
	opID := newDesktopOpID("esim-dl")
	if recErr := c.esimStore.UpsertDownloadReceipt(localESIMDownloadReceipt{
		OperationID:         opID,
		ReaderName:          st.ReaderName,
		OwnershipGeneration: st.OwnershipGeneration,
		EID:                 st.EID,
		SMDPAddress:         parsedCode.SMDPAddress,
		State:               string(agentlink.EUICCDownloadQueued),
		StartedAt:           time.Now().UTC(),
		UpdatedAt:           time.Now().UTC(),
	}); recErr != nil {
		closeBridge()
		err := fmt.Errorf("持久化 eSIM 下载意图回执失败（已 fail-closed 拒绝启动下载）：%w", recErr)
		c.mu.Lock()
		c.localESIMErr = err.Error()
		c.mu.Unlock()
		c.scheduleRender()
		return agentlink.EUICCDownloadResponse{}, err
	}
	c.registerDownloadBridge(opID, closeBridge)
	c.mu.Lock()
	c.activeDownloadOp = opID
	c.mu.Unlock()
	c.scheduleRender()

	resp, err := ops.ESIMDownload(ctx, localESIMDownloadRequest{
		OperationID:         opID,
		ReaderName:          st.ReaderName,
		SessionGeneration:   st.SessionGeneration,
		OwnershipGeneration: st.OwnershipGeneration,
		EID:                 st.EID,
		Action:              agentlink.EUICCDownloadStart,
		ActivationCode:      parsedCode.Raw,
		ConfirmationCode:    strings.TrimSpace(confirmationCode),
		IMEI:                strings.TrimSpace(imei),
		Proxy:               proxySpec,
		ProxyProfile:        rawProxyProfile,
	})
	if err != nil || resp.Failure != nil {
		failCode := "download_start_rpc_error"
		if resp.Failure != nil {
			failCode = firstNonEmpty(resp.Failure.Code, resp.Failure.Kind, failCode)
		}
		failRec := localESIMDownloadReceipt{
			OperationID:         opID,
			ReaderName:          st.ReaderName,
			OwnershipGeneration: st.OwnershipGeneration,
			EID:                 st.EID,
			SMDPAddress:         parsedCode.SMDPAddress,
			State:               string(agentlink.EUICCDownloadUncertain),
			Code:                failCode,
			StartedAt:           time.Now().UTC(),
			UpdatedAt:           time.Now().UTC(),
		}
		isAuthoritativeTerminal := err == nil && resp.Failure != nil && resp.Job != nil && isESIMDownloadTerminal(resp.Job.State)
		if isAuthoritativeTerminal {
			failRec = localESIMDownloadReceiptFromJob(opID, st.ReaderName, st.EID, parsedCode.SMDPAddress, st.OwnershipGeneration, resp.Job)
			if failRec.Code == "" {
				failRec.Code = failCode
			}
		}
		upErr := c.esimStore.UpsertDownloadReceipt(failRec)
		if err == nil && resp.Failure != nil {
			err = fmt.Errorf("启动 eSIM 下载失败 (%s)", failCode)
		}
		if upErr != nil {
			err = errors.Join(err, fmt.Errorf("保存 eSIM 下载状态回执失败，结果未知 (operation_id=%s)：%w", opID, upErr))
			c.recordPendingDownloadReceipt(failRec, err.Error())
			c.reconcileLocalESIMDownloadAsync(opID, st.ReaderName, st.EID, st.OwnershipGeneration, parsedCode.SMDPAddress)
			return resp, err
		}
		if !isAuthoritativeTerminal {
			// Ambiguous start RPC outcome: keep proxy bridge & active op and reconcile via owner status.
			c.mu.Lock()
			c.localESIMErr = fmt.Sprintf("eSIM 下载启动结果未知 (operation_id=%s)，正在后台对账：%v", opID, err)
			c.mu.Unlock()
			c.scheduleRender()
			c.reconcileLocalESIMDownloadAsync(opID, st.ReaderName, st.EID, st.OwnershipGeneration, parsedCode.SMDPAddress)
			return resp, err
		}
		c.clearResolvedDownloadOp(opID)
		c.mu.Lock()
		c.localESIMErr = err.Error()
		c.mu.Unlock()
		c.scheduleRender()
		return resp, err
	}

	c.reconcileLocalESIMDownloadAsync(opID, st.ReaderName, st.EID, st.OwnershipGeneration, parsedCode.SMDPAddress)
	return resp, nil
}

func (c *desktopAppCore) ReplayLocalESIMNotification(ctx context.Context, seq int64, confirmICCID, expectedSHA, proxyID, existingOpID string, forceRetry bool) (agentlink.EUICCNotificationResponse, error) {
	ops := c.getLocalOps()
	if ops == nil {
		return agentlink.EUICCNotificationResponse{}, errors.New("本机硬件通道不可用")
	}
	if err := c.esimStore.HealthError(); err != nil {
		return agentlink.EUICCNotificationResponse{}, err
	}
	c.mu.Lock()
	st := c.localESIMState
	c.mu.Unlock()
	if st == nil || st.ReaderName == "" || st.EID == "" {
		return agentlink.EUICCNotificationResponse{}, errors.New("请先加载本机 eUICC 库存")
	}
	var target *localESIMArchivedNotification
	for i := range st.ArchivedNotifs {
		if st.ArchivedNotifs[i].SeqNumber == seq {
			cp := st.ArchivedNotifs[i]
			target = &cp
			break
		}
	}
	if target == nil {
		return agentlink.EUICCNotificationResponse{}, fmt.Errorf("未找到归档通知 #%d", seq)
	}
	confirmICCID = strings.TrimSpace(confirmICCID)
	if !isValidFullICCIDDigits(confirmICCID) || confirmICCID != strings.TrimSpace(target.ICCID) {
		return agentlink.EUICCNotificationResponse{}, errors.New("ESIM_FINAL：确认 ICCID 必须为与归档通知完全匹配的 18-22 位完整卡号")
	}
	expectedSHA = strings.ToLower(strings.TrimSpace(expectedSHA))
	targetSHA := strings.ToLower(strings.TrimSpace(target.PayloadSHA256))
	if !isValidExactHexSHA256(expectedSHA) || !isValidExactHexSHA256(targetSHA) || expectedSHA != targetSHA {
		return agentlink.EUICCNotificationResponse{}, errors.New("ESIM_FINAL：必须提供匹配的 64 位归档载荷 SHA-256 校验值")
	}
	var proxyProfile *clientproxy.Profile
	if strings.TrimSpace(proxyID) != "" {
		snap, err := c.proxyPool.Snapshot()
		if err != nil {
			return agentlink.EUICCNotificationResponse{}, err
		}
		p, ok := snap.FindProfile(proxyID)
		if !ok || p == nil {
			return agentlink.EUICCNotificationResponse{}, fmt.Errorf("未找到代理节点：%s", proxyID)
		}
		proxyProfile = p
	}
	proxySpec, closeBridge, err := startESIMProxyBridge(ctx, proxyProfile)
	if err != nil {
		return agentlink.EUICCNotificationResponse{}, err
	}
	defer closeBridge()

	opID := firstNonEmpty(existingOpID, newDesktopOpID("esim-replay"))
	if !forceRetry {
		for _, ri := range st.ReplayIntents {
			if ri.SequenceNumber == target.SeqNumber && (ri.State == "dispatched_uncertain" || ri.State == "unknown") {
				return agentlink.EUICCNotificationResponse{}, fmt.Errorf("通知 #%d 存在未确认重放 (%s)，请先刷新库存并显式强制重试", target.SeqNumber, ri.OperationID)
			}
		}
		if c.esimStore.HasUnresolvedReplayIntent(st.EID, target.SeqNumber, target.PayloadSHA256, target.Address) {
			return agentlink.EUICCNotificationResponse{}, fmt.Errorf("通知 #%d 在本地归档存在未确认重放，请先刷新库存并显式强制重试", target.SeqNumber)
		}
	}
	intent := localESIMReplayIntent{
		OperationID:    opID,
		EID:            st.EID,
		SequenceNumber: target.SeqNumber,
		PayloadSHA256:  target.PayloadSHA256,
		Receiver:       target.Address,
		State:          "dispatched_uncertain",
		CreatedAt:      time.Now().UTC(),
	}
	if err := c.esimStore.UpsertReplayIntent(intent); err != nil {
		return agentlink.EUICCNotificationResponse{}, fmt.Errorf("持久化通知重放意图失败（已 fail-closed 拒绝发送）：%w", err)
	}

	expected := &agentlink.EUICCNotificationEntry{
		SequenceNumber: target.SeqNumber,
		Event:          target.Operation,
		Address:        target.Address,
		ICCID:          target.ICCID,
	}
	resp, replayErr := ops.ESIMNotifications(ctx, localESIMNotificationRequest{
		OperationID:           opID,
		ReaderName:            st.ReaderName,
		SessionGeneration:     st.SessionGeneration,
		OwnershipGeneration:   st.OwnershipGeneration,
		EID:                   st.EID,
		Action:                agentlink.EUICCNotificationReplay,
		Expected:              expected,
		PayloadB64:            target.PayloadB64,
		ConfirmReplay:         true,
		ConfirmSequenceNumber: target.SeqNumber,
		ExpectedPayloadSHA256: target.PayloadSHA256,
		ForceRetryUncertain:   forceRetry,
		Proxy:                 proxySpec,
	})
	outcome := "acknowledged"
	detail := ""
	preDispatchRejected := false
	if replayErr != nil || resp.Failure != nil || !resp.Acknowledged {
		outcome = "failed"
		if replayErr != nil {
			detail = replayErr.Error()
		} else if resp.Failure != nil {
			detail = resp.Failure.Code
		} else {
			detail = "notification_replay_unacknowledged"
		}
		if rejCode, isPreReject := isAuthoritativePreDispatchReplayReject(replayErr); isPreReject {
			preDispatchRejected = true
			detail = rejCode
			outcome = "rejected_pre_dispatch"
		} else if (resp.Failure != nil && strings.Contains(resp.Failure.Code, "unknown")) || replayErr != nil {
			outcome = "unknown"
		}
	}
	intent.State = outcome
	intent.Detail = detail
	intentSaveErr := c.esimStore.UpsertReplayIntent(intent)
	var receiptSaveErr error
	if !preDispatchRejected {
		receiptSaveErr = c.esimStore.AppendReplayReceipt(st.EID, target.SeqNumber, localESIMReplayReceipt{
			OperationID:    opID,
			SequenceNumber: target.SeqNumber,
			PayloadSHA256:  target.PayloadSHA256,
			ReplayedAt:     time.Now().UTC(),
			Outcome:        outcome,
			Detail:         detail,
		})
	}
	if replayErr == nil && resp.Failure != nil {
		replayErr = errors.New(firstNonEmpty(resp.Failure.Code, "notification_replay_failed"))
	}
	if replayErr == nil && !resp.Acknowledged {
		replayErr = errors.New("通知重放未获得接收方确认 (Acknowledged=false)")
	}
	if persistErr := errors.Join(intentSaveErr, receiptSaveErr); persistErr != nil {
		wrapped := fmt.Errorf("通知重放本地审计回执持久化失败 (operation_id=%s，结果=%s，请刷新核对)：%w", opID, outcome, persistErr)
		if replayErr != nil {
			wrapped = errors.Join(replayErr, wrapped)
		}
		c.mu.Lock()
		c.localESIMErr = wrapped.Error()
		c.mu.Unlock()
		c.scheduleRender()
		return resp, wrapped
	}
	_, _ = c.LoadLocalESIMInventory(ctx, st.ReaderName, st.EID, false)
	return resp, replayErr
}

func (c *desktopAppCore) RefreshRemoteEUICCs(ctx context.Context, detailEID string) error {
	if c.comms == nil {
		return errors.New("Core 客户端未初始化")
	}
	c.mu.Lock()
	c.remoteESIMLoading = true
	c.remoteESIMErr = ""
	c.mu.Unlock()
	c.scheduleRender()
	defer func() {
		c.mu.Lock()
		c.remoteESIMLoading = false
		c.mu.Unlock()
		c.scheduleRender()
	}()

	list, err := c.comms.ListCoreEUICCs(ctx)
	if err != nil {
		c.mu.Lock()
		c.remoteESIMErr = err.Error()
		c.mu.Unlock()
		return err
	}
	c.mu.Lock()
	c.remoteEUICCs = list
	c.mu.Unlock()

	targetEID := strings.TrimSpace(detailEID)
	if targetEID == "" && len(list) > 0 {
		targetEID = list[0].EUICC.EID
	}
	if targetEID != "" {
		c.LoadRemoteEIDDetails(ctx, targetEID)
	}
	return nil
}

func (c *desktopAppCore) LoadRemoteEIDDetails(ctx context.Context, eid string) *desktopRemoteEID {
	eid = strings.TrimSpace(eid)
	if eid == "" || c.comms == nil {
		return nil
	}
	detail := &desktopRemoteEID{EID: eid, UpdatedAt: time.Now()}
	var errs []string
	if notifs, err := c.comms.ListCoreEUICCNotifications(ctx, eid); err == nil {
		detail.Notifications = notifs
	} else {
		errs = append(errs, err.Error())
	}
	if archives, err := c.comms.ListCoreEUICCNotificationArchives(ctx, eid); err == nil {
		detail.Archives = archives
	} else {
		errs = append(errs, err.Error())
	}
	if dels, err := c.comms.ListCoreEUICCDeletions(ctx, eid); err == nil {
		detail.Deletions = dels
	} else {
		errs = append(errs, err.Error())
	}
	if len(errs) > 0 {
		detail.LastError = errs[0]
	}
	c.mu.Lock()
	c.remoteDetails[eid] = detail
	c.mu.Unlock()
	c.scheduleRender()
	return detail
}

// --- Diagnostics export (.zip) ---

func (c *desktopAppCore) BuildRedactedDiagnosticsZip(ctx context.Context) ([]byte, error) {
	snap := c.BuildSnapshot()
	diagPayload := map[string]any{
		"gate":            snap.Gate.State,
		"agent_id":        snap.Gate.AgentID,
		"local_version":   snap.Gate.LocalVersion,
		"service_version": snap.Gate.ServiceVersion,
		"standalone":      snap.Gate.StandaloneMode,
		"core_auth":       snap.Core.Authenticated,
		"core_ws":         snap.Core.WSState,
		"runtime": map[string]any{
			"webview2_active":           snap.Runtime.WebView2Active,
			"webview2_load_count":       snap.Runtime.WebView2LoadCount,
			"webview2_release_count":    snap.Runtime.WebView2ReleaseCount,
			"last_release_reason":       snap.Runtime.LastReleaseReason,
			"auto_release_idle_minutes": snap.Runtime.AutoReleaseIdleMinutes,
			"active_ui_subscribers":     snap.Runtime.ActiveUISubscribers,
			"goroutine_count":           snap.Runtime.GoroutineCount,
			"go_heap_mb":                snap.Runtime.GoHeapMB,
			"runtime_version":           snap.Runtime.RuntimeVersion,
		},
		"local_readers_count":  len(snap.LocalHardware.Readers),
		"proxy_profiles_count": len(snap.ProxyPool.Config.Profiles),
		"subscriptions_count":  len(snap.ProxyPool.Config.Subscriptions),
	}
	if c.comms != nil {
		diagPayload["comms"] = c.comms.DiagnosticExtras()
	}
	diagText := guiDiagnostic(diagPayload)

	var serviceLogs []string
	var serviceVer string
	if ops := c.getLocalOps(); ops != nil {
		dCtx, cancel := context.WithTimeout(ctx, 4*time.Second)
		if diag, err := ops.Diagnostics(dCtx); err == nil {
			serviceLogs = diag.Logs
			serviceVer = diag.BuildVersion
		}
		cancel()
	}
	guiLogs := redactedlog.Default().Lines(redactedlog.DefaultCapacity)
	return buildRedactedDiagnosticsZip(diagText, guiLogs, serviceLogs, buildidentity.Read().DisplayVersion(), serviceVer)
}

// --- Full Snapshot DTO Builder ---

func (c *desktopAppCore) buildServiceAccessDTO() desktopSvcAccessDTO {
	elevated := windows.GetCurrentProcessToken().IsElevated()
	_, svcErr := installedManagementService()
	if svcErr != nil {
		return desktopSvcAccessDTO{
			Installed:  false,
			Elevated:   elevated,
			StatusText: "未检测到已安装的 MDDAgent Windows 服务（独立模式或未安装服务）。",
		}
	}
	grant, grantErr := readManagementGrant()
	if grantErr != nil {
		return desktopSvcAccessDTO{
			Installed:  true,
			Elevated:   elevated,
			Granted:    false,
			StatusText: "未配置普通桌面账户免提权授权（普通账户管理本机服务管道需管理员提权）。",
		}
	}
	acctLabel := grant.OperatorSID
	if sid, err := windows.StringToSid(grant.OperatorSID); err == nil {
		if acct, dom, _, lErr := sid.LookupAccount(""); lErr == nil && acct != "" {
			if dom != "" {
				acctLabel = dom + `\` + acct
			} else {
				acctLabel = acct
			}
		}
	}
	return desktopSvcAccessDTO{
		Installed:           true,
		Elevated:            elevated,
		Granted:             true,
		OperatorSID:         grant.OperatorSID,
		AccountLabel:        acctLabel,
		ConnectionAuthority: grant.allowsConnectionAuthority(),
		HardwareControl:     grant.allowsHardwareControl(),
		StatusText:          fmt.Sprintf("已授权：%s（连接配置：%v · 硬件/eSIM：%v）", acctLabel, grant.allowsConnectionAuthority(), grant.allowsHardwareControl()),
	}
}

func (c *desktopAppCore) BuildSnapshot() desktopSnapshotDTO {
	localVersion := buildidentity.Read().DisplayVersion()

	var commsSnap desktopCommsState
	var defURL, defTLSMode, defTLSPin, defUser string
	var defRemember bool
	if c.comms != nil {
		commsSnap = c.comms.Snapshot()
	}

	c.mu.Lock()
	settingsCopy := c.settings
	gateState := c.gateState
	gateMessage := c.gateMessage
	svcInstalled := c.serviceInstalled
	svcRunning := c.serviceRunning
	svcConfigPath := c.serviceConfigPath
	elevated := c.isElevatedAdmin
	standalone := c.standaloneMode
	remoteOnly := c.remoteOnlyMode
	var svcStateCopy *localManagementState
	if c.serviceState != nil {
		cp := *c.serviceState
		svcStateCopy = &cp
	}
	var localStCopy *localStatusResponse
	if c.localStatus != nil {
		cp := *c.localStatus
		cp.Readers = append([]localReaderStatus(nil), c.localStatus.Readers...)
		cp.Modems = append([]localModemStatus(nil), c.localStatus.Modems...)
		localStCopy = &cp
	}
	localStErr := c.localStatusErr
	obsSIMs := make(map[string]observedLocalSIM, len(c.observedSIMByReader))
	for k, v := range c.observedSIMByReader {
		obsSIMs[k] = v
	}
	playDevs := append([]AudioEndpoint(nil), c.playbackDevices...)
	capDevs := append([]AudioEndpoint(nil), c.captureDevices...)
	selPlay := c.selectedPlayID
	selCap := c.selectedCapID
	audioErr := c.audioErr
	var localESIMCopy *localESIMState
	if c.localESIMState != nil {
		cp := *c.localESIMState
		localESIMCopy = &cp
	}
	localESIMLoading := c.localESIMLoading
	localESIMErr := c.localESIMErr
	activeDlOp := c.activeDownloadOp
	remoteEUICCs := append([]coreEUICCInventoryEntry(nil), c.remoteEUICCs...)
	remoteESIMLoading := c.remoteESIMLoading
	remoteESIMErr := c.remoteESIMErr
	remoteDetails := make(map[string]*desktopRemoteEID, len(c.remoteDetails))
	for k, v := range c.remoteDetails {
		cp := *v
		remoteDetails[k] = &cp
	}
	wvActive := c.webview2Active
	wvLoads := c.webview2LoadCount
	wvReleases := c.webview2ReleaseCount
	lastReleaseReason := c.lastReleaseReason
	lastRoute := c.lastActiveRoute
	idleMins := c.autoReleaseIdleMinutes
	publishLocalLines := c.publishLocalLines
	uiBusy := c.uiBusy
	runtimeVer := c.runtimeVersion
	lastCallStatus := c.lastCallStatus
	lastAutoErrs := make(map[string]string, len(c.lastAutoStartErr))
	for k, v := range c.lastAutoStartErr {
		lastAutoErrs[k] = v
	}
	c.mu.Unlock()

	if c.comms != nil {
		defURL, defTLSMode, defTLSPin, defUser, defRemember = c.comms.OperatorConnectionDefaults(settingsCopy)
	}

	poolCfg, poolErr := c.proxyPool.Snapshot()
	poolErrStr := ""
	if poolErr != nil {
		poolErrStr = poolErr.Error()
	}

	localVoWiFiStates := c.localVoWiFi.SnapshotStates()
	localVoWiFiByReader := make(map[string]localVoWiFiSessionState, len(localVoWiFiStates))
	for _, s := range localVoWiFiStates {
		localVoWiFiByReader[s.ReaderName] = s
	}

	// Enrich local readers with observed SIM identity + resolved IMEI & Proxy + Local VoWiFi state
	var enrichedReaders []desktopLocalReaderDTO
	var pipeCaps localPipeCapabilities
	agentState, connState, svcVer := "", "", ""
	var modems []localModemStatus
	var dg localDataGuardStatus
	if localStCopy != nil {
		pipeCaps = localStCopy.PipeCapabilities
		agentState = localStCopy.AgentState
		connState = localStCopy.ConnectionState
		svcVer = localStCopy.BuildVersion
		modems = localStCopy.Modems
		dg = localStCopy.DataGuard
		for _, r := range localStCopy.Readers {
			dto := desktopLocalReaderDTO{localReaderStatus: r}
			rCheck := r
			if obs, ok := obsSIMs[r.ReaderName]; ok && obs.matchesReader(r) {
				dto.ObservedICCID = obs.Identity.ICCID
				dto.ObservedIMSI = obs.Identity.IMSI
				dto.ObservedMSISDN = obs.Identity.MSISDN
				dto.ObservedSPN = obs.Identity.SPN
				rCheck.CardID = firstNonEmpty(r.CardID, obs.Identity.ICCID)
				rCheck.SessionGeneration = firstNonEmpty(r.SessionGeneration, obs.SessionGeneration)
				if obs.Identity.PINRequired {
					dto.ObservedPINState = "pin_required"
				} else if obs.Identity.ErrorCode != "" {
					dto.ObservedPINState = obs.Identity.ErrorCode
				} else {
					dto.ObservedPINState = "ready"
				}
			}
			vw, hasVW := localVoWiFiByReader[r.ReaderName]
			vwMatches := hasVW && runtimeMatchesReader(vw, rCheck)
			if vwMatches {
				dto.VoWiFiState = vw.State
				dto.VoWiFiStage = vw.Stage
				dto.VoWiFiErrorLayer = vw.ErrorLayer
				dto.VoWiFiTunnelIP = vw.TunnelIP
				dto.VoWiFiPDNFamily = vw.PDNFamily
				dto.VoWiFiSIPCode = vw.SIPCode
				dto.VoWiFiCode = vw.Code
				dto.VoWiFiDetail = vw.Detail
				dto.VoWiFiAttempt = vw.Attempt
				if !vw.NextRetryAt.IsZero() {
					t := vw.NextRetryAt
					dto.VoWiFiNextRetryAt = &t
				}
				dto.VoWiFiAssociatedURIs = append([]string(nil), vw.AssociatedURIs...)
				dto.VoWiFiEndingUnknown = vw.EndingUnknown
				dto.VoWiFiUncertainCallID = vw.UncertainCallID
				dto.PendingLeaseConfirmInstID = vw.PendingLeaseConfirmInstID
				dto.PendingLeaseConfirmCallID = vw.PendingLeaseConfirmCallID
				dto.PendingLeaseConfirmErr = vw.PendingLeaseConfirmErr
			} else if hasVW && vw.State != "" && vw.State != "stopped" {
				dto.VoWiFiState = "stopped"
				dto.VoWiFiCode = "stale_runtime_switching"
				if autoErr := lastAutoErrs[r.ReaderName]; autoErr != "" {
					dto.VoWiFiDetail = "旧 SIM 会话尚未释放：" + autoErr
					lowerErr := strings.ToLower(autoErr)
					if strings.Contains(autoErr, "通话") || strings.Contains(autoErr, "租约") || strings.Contains(lowerErr, "lease") || strings.Contains(lowerErr, "call") {
						dto.VoWiFiErrorLayer = "call_lease"
					} else {
						dto.VoWiFiErrorLayer = "system"
					}
				} else {
					dto.VoWiFiDetail = "正在清理上一张 SIM 卡的旧 VoWiFi 会话…"
				}
			} else if autoErr := lastAutoErrs[r.ReaderName]; autoErr != "" {
				dto.VoWiFiCode = "autostart_refused"
				dto.VoWiFiDetail = autoErr
			}
			vwCard := ""
			if vwMatches {
				vwCard = vw.ICCID
			}
			effCard := firstNonEmpty(r.CardID, dto.ObservedICCID, vwCard)
			dto.EffectiveCardID = effCard
			if effCard != "" {
				if binding, ok := poolCfg.CardBindings[effCard]; ok {
					dto.BoundIMEI = binding.IMEI
					dto.BoundProxyID = binding.ProxyID
				}
				resolvedIMEI, resolvedProxyID, prof, resolveErr := poolCfg.ResolveForCard(effCard, "")
				if resolveErr == nil {
					dto.EffectiveIMEI = resolvedIMEI
					dto.UsingDefaultIMEI = dto.BoundIMEI == ""
					if resolvedProxyID == "" {
						dto.EffectiveProxyLabel = "直连（本机网络 / 本机 VPN）"
					} else if prof != nil {
						dto.EffectiveProxyLabel = firstNonEmpty(prof.Name, prof.ID)
					}
				} else {
					dto.EffectiveIMEI = firstNonEmpty(dto.BoundIMEI, poolCfg.DefaultIMEI, clientproxy.PresetDefaultIMEI)
					dto.EffectiveProxyLabel = "配置异常: " + resolveErr.Error()
				}
			} else {
				dto.EffectiveIMEI = firstNonEmpty(poolCfg.DefaultIMEI, clientproxy.PresetDefaultIMEI)
				dto.UsingDefaultIMEI = true
				dto.EffectiveProxyLabel = "直连（本机网络 / 本机 VPN）"
			}
			enrichedReaders = append(enrichedReaders, dto)
		}
	}
	if svcVer == "" && svcStateCopy != nil {
		svcVer = svcStateCopy.BuildVersion
	}

	// Merge Core + Local lines
	type cardPresenceInfo struct {
		state, agentID, previousAgentID string
	}
	cardPresence := make(map[string]cardPresenceInfo, len(commsSnap.Devices))
	for _, dev := range commsSnap.Devices {
		state := dev.PresenceState
		if state == "" {
			if dev.ObservedOnly {
				state = "offline"
			} else {
				state = "active"
			}
		}
		recordCard := func(cid string) {
			cid = strings.TrimSpace(cid)
			if cid == "" {
				return
			}
			// Live device always takes priority over offline projection.
			if prev, exists := cardPresence[cid]; exists && prev.state != "offline" && state == "offline" {
				return
			}
			cardPresence[cid] = cardPresenceInfo{
				state:           state,
				agentID:         dev.AgentID,
				previousAgentID: dev.PreviousAgentID,
			}
		}
		if dev.Reader != nil && dev.Reader.CardID != "" {
			recordCard(dev.Reader.CardID)
		}
		if dev.Modem != nil && dev.Modem.SIM.ICCID != "" {
			recordCard(dev.Modem.SIM.ICCID)
		}
		for _, ep := range dev.Endpoints {
			for _, cid := range ep.CardIDs {
				recordCard(cid)
			}
		}
	}

	removedCards := make(map[string]struct{}, len(commsSnap.ConfirmedRemovedCards))
	for _, cid := range commsSnap.ConfirmedRemovedCards {
		if trimmed := strings.TrimSpace(cid); trimmed != "" {
			removedCards[trimmed] = struct{}{}
		}
	}

	agentLabelByID := make(map[string]string, len(commsSnap.Agents))
	for _, ag := range commsSnap.Agents {
		if ag.AgentID != "" {
			agentLabelByID[ag.AgentID] = compactAgentDisplayLabel(ag.Label, agentTopologyHostname(ag), ag.AgentID)
		}
	}

	coreMetaByCard := make(map[string]desktopLineOption, len(commsSnap.Lines))
	lines := make([]desktopLineDTO, 0, len(commsSnap.Lines)+len(localVoWiFiStates))
	for _, l := range commsSnap.Lines {
		cid := strings.TrimSpace(l.CardID)
		if cid != "" {
			if _, exists := coreMetaByCard[cid]; !exists || (coreMetaByCard[cid].MSISDN == "" && l.MSISDN != "") {
				coreMetaByCard[cid] = l
			}
		}
		if _, removed := removedCards[cid]; removed {
			continue
		}
		pres := cardPresence[cid]
		presenceState := firstNonEmpty(l.PresenceState, pres.state)
		agentID := firstNonEmpty(l.HostAgentID, pres.agentID)
		agentLabel := l.AgentLabel
		if agentID != "" {
			agentLabel = firstNonEmpty(agentLabelByID[agentID], compactAgentDisplayLabel("", "", agentID))
		}
		lines = append(lines, desktopLineDTO{
			Source:             "core",
			LineID:             l.LineID,
			Name:               l.Name,
			CardID:             l.CardID,
			MSISDN:             l.MSISDN,
			EgressCountry:      l.EgressCountry,
			BlockedSummary:     l.BlockedSummary,
			Enabled:            l.Enabled,
			PresenceState:      presenceState,
			AgentID:            agentID,
			PreviousAgentID:    pres.previousAgentID,
			VoWiFiReady:        l.VoWiFiReady,
			VoWiFiSMS:          l.VoWiFiSMS,
			CellularCall:       l.CellularCall,
			CellularSMS:        l.CellularSMS,
			Carrier:            l.Carrier,
			ServingNetwork:     l.ServingNetwork,
			ProfileName:        l.ProfileName,
			MCCMNC:             l.MCCMNC,
			DeviceLabel:        l.DeviceLabel,
			AgentLabel:         agentLabel,
			ExecutionMode:      l.ExecutionMode,
			Management:         l.Management,
			ProviderKind:       l.ProviderKind,
			HostAgentID:        l.HostAgentID,
			HostLabel:          l.HostLabel,
			SMSReady:           l.SMSReady,
			BlockingReason:     l.BlockingReason,
			ExecutionRevision:  l.ExecutionRevision,
			GrantID:            l.GrantID,
			Capabilities:       l.Capabilities,
			MediaPrivacyPolicy: l.MediaPrivacyPolicy,
		})
	}
	liveReaderByName := make(map[string]localReaderStatus)
	if localStCopy != nil {
		for _, r := range localStCopy.Readers {
			rCheck := r
			if obs, ok := obsSIMs[r.ReaderName]; ok && obs.matchesReader(r) {
				rCheck.CardID = firstNonEmpty(r.CardID, obs.Identity.ICCID)
				rCheck.SessionGeneration = firstNonEmpty(r.SessionGeneration, obs.SessionGeneration)
			}
			liveReaderByName[r.ReaderName] = rCheck
		}
	}
	findLocalEUICCProfile := func(cardID string) (nickname, profileName, spn string) {
		cardID = strings.TrimSpace(cardID)
		if localESIMCopy == nil || cardID == "" {
			return "", "", ""
		}
		check := func(eu *agentlink.EUICCFact) bool {
			if eu == nil {
				return false
			}
			for _, p := range eu.Profiles {
				if strings.TrimSpace(p.ICCID) == cardID {
					nickname = strings.TrimSpace(p.Nickname)
					profileName = strings.TrimSpace(p.ProfileName)
					spn = strings.TrimSpace(p.ServiceProviderName)
					return true
				}
			}
			return false
		}
		if check(localESIMCopy.EUICC) {
			return nickname, profileName, spn
		}
		for i := range localESIMCopy.SecureElements {
			if check(&localESIMCopy.SecureElements[i].EUICC) {
				return nickname, profileName, spn
			}
		}
		return "", "", ""
	}
	for _, vw := range localVoWiFiStates {
		effCard := vw.ICCID
		obsMatched := false
		var obsID agentsim.LocalSIMIdentity
		if obs, ok := obsSIMs[vw.ReaderName]; ok && obs.matchesRuntime(vw) {
			obsMatched = true
			obsID = obs.Identity
			if effCard == "" {
				effCard = obsID.ICCID
			}
		}
		coreMatch := coreMetaByCard[strings.TrimSpace(effCard)]
		euNick, euProf, euSPN := findLocalEUICCProfile(effCard)
		msisdn := vw.MSISDN
		if msisdn == "" && obsMatched {
			msisdn = firstNonEmpty(obsID.MSISDN, extractE164FromURIs(obsID.IMPU))
		}
		if msisdn == "" {
			msisdn = firstNonEmpty(extractE164FromURIs(vw.AssociatedURIs), coreMatch.MSISDN)
		}
		mccMNC := ""
		if obsMatched && obsID.MCC != "" && obsID.MNC != "" {
			mccMNC = obsID.MCC + "-" + obsID.MNC
		} else {
			mccMNC = coreMatch.MCCMNC
		}
		obsCarrier := ""
		if obsMatched {
			obsCarrier = firstNonEmpty(obsID.SPN, knownCarrierFromMCCMNC(obsID.MCC, obsID.MNC))
		}
		carrier := firstNonEmpty(obsCarrier, euSPN, coreMatch.Carrier)
		profileName := firstNonEmpty(euNick, euProf, coreMatch.ProfileName)
		matchesLive := true
		if localStCopy != nil {
			liveR, exists := liveReaderByName[vw.ReaderName]
			matchesLive = exists && runtimeMatchesReader(vw, liveR)
		}
		voiceReady := localVoWiFiVoiceReady(vw.State, matchesLive, vw.VoiceAvailable, vw.StatusCapabilitiesReported)
		smsReady := localVoWiFiMessagingReady(vw.State, matchesLive, vw.MessagingAvailable)
		baseLabel := firstNonEmpty(profileName, vw.ReaderName)
		lineName := "[本机] " + baseLabel
		if !matchesLive {
			lineName = "[本机·旧卡会话] " + baseLabel
		}
		lines = append(lines, desktopLineDTO{
			Source:            "local",
			ReaderName:        vw.ReaderName,
			LineID:            vw.LineID,
			Name:              lineName,
			CardID:            effCard,
			MSISDN:            msisdn,
			Enabled:           matchesLive,
			VoWiFiReady:       voiceReady,
			VoWiFiSMS:         smsReady,
			SMSReady:          smsReady,
			LocalState:        vw.State,
			LocalCode:         vw.Code,
			LocalDetail:       vw.Detail,
			Carrier:           carrier,
			ProfileName:       profileName,
			MCCMNC:            mccMNC,
			DeviceLabel:       vw.ReaderName,
			IMEI:              vw.IMEI,
			ProxyLabel:        firstNonEmpty(vw.ProxyLabel, "直连"),
			SessionGeneration: vw.SessionGeneration,
		})
	}

	// Merge Incoming Calls + Active Calls (suppress duplicate remote hosted echo
	// on the exact hosting machine when localVoWiFi already shows the local ring).
	localIncomingIDs := make(map[string]bool)
	for _, vw := range localVoWiFiStates {
		if vw.IncomingCall != nil && vw.IncomingCall.CallID != "" {
			localIncomingIDs[vw.IncomingCall.CallID] = true
		}
	}
	localAgentID := strings.TrimSpace(settingsCopy.Agent.ID)
	incoming := make([]incomingCallItem, 0, len(commsSnap.IncomingCalls)+len(localVoWiFiStates))
	for _, item := range commsSnap.IncomingCalls {
		if item.Mode == "hosted" && localAgentID != "" && item.HostAgentID == localAgentID && localIncomingIDs[item.CallID] {
			continue
		}
		incoming = append(incoming, item)
	}
	var activeCalls []desktopActiveCallDTO
	if commsSnap.CoreActiveCall != nil {
		ac := commsSnap.CoreActiveCall
		activeCalls = append(activeCalls, desktopActiveCallDTO{
			Source:         "core",
			Mode:           ac.Mode,
			LineID:         ac.LineID,
			ExpectedCardID: ac.ExpectedCardID,
			CallID:         ac.CallID,
			Direction:      ac.Direction,
			Peer:           ac.Peer,
			Phase:          ac.Phase,
			TransportTier:  ac.TransportTier,
			Message:        ac.Message,
			Muted:          ac.Muted,
			StartedAt:      ac.StartedAt,
			TxFrames:       ac.MediaStats.CaptureCallbacks,
			RxFrames:       ac.MediaStats.PlayedFrames,
		})
	}
	for _, vw := range localVoWiFiStates {
		if vw.IncomingCall != nil {
			localInc := *vw.IncomingCall
			localInc.CanAnswer = true
			localInc.CanReject = true
			incoming = append(incoming, localInc)
		}
		if vw.ActiveCall != nil || vw.EndingUnknown || vw.PendingLeaseConfirmCallID != "" {
			dto := desktopActiveCallDTO{
				Source:                    "local",
				Mode:                      "vowifi",
				LineID:                    vw.LineID,
				ReaderName:                vw.ReaderName,
				ExpectedCardID:            vw.ICCID,
				EndingUnknown:             vw.EndingUnknown,
				UncertainCallID:           vw.UncertainCallID,
				PendingLeaseConfirmInstID: vw.PendingLeaseConfirmInstID,
				PendingLeaseConfirmCallID: vw.PendingLeaseConfirmCallID,
				PendingLeaseConfirmErr:    vw.PendingLeaseConfirmErr,
			}
			if vw.ActiveCall != nil {
				dto.CallID = vw.ActiveCall.CallID
				dto.Direction = vw.ActiveCall.Direction
				dto.Peer = vw.ActiveCall.Peer
				dto.Phase = vw.ActiveCall.Phase
				dto.Message = vw.ActiveCall.Message
				dto.Muted = vw.ActiveCall.Muted
				dto.StartedAt = vw.ActiveCall.StartedAt
				dto.TxFrames = vw.ActiveCall.MediaStats.CaptureCallbacks
				dto.RxFrames = vw.ActiveCall.MediaStats.PlayedFrames
			} else {
				dto.CallID = firstNonEmpty(vw.UncertainCallID, vw.PendingLeaseConfirmCallID)
				dto.Phase = "ending"
				dto.Message = firstNonEmpty(vw.PendingLeaseConfirmErr, "挂断未确认 — 请核销通话锁")
			}
			activeCalls = append(activeCalls, dto)
		}
	}

	// Merge Core + Local Messages & Call History (retaining authoritative source identity)
	localMsgs, localCalls, _ := c.localJournals.Snapshot()
	localCallCards := c.localJournals.CallCardsSnapshot()
	var outboxEntries []hostedInboundSMSOutboxEntry
	pendingOutboxCount := 0
	if c.hostedOutbox != nil {
		if entries, outErr := c.hostedOutbox.SnapshotEntries(); outErr == nil {
			outboxEntries = entries
			for _, entry := range entries {
				if !entry.Acked {
					pendingOutboxCount++
				}
			}
		}
	}
	var coreOrigins map[string]string
	if c.comms != nil {
		coreOrigins = c.comms.CoreMessageOriginsSnapshot()
	}
	localMsgs = filterEchoedLocalMessages(localMsgs, commsSnap.Messages, coreOrigins, outboxEntries)
	localConvs := buildConversations(localMsgs)

	unreadSMS, unreadMissed, perThread, visibleMissedKeys := c.attentionStore.ProjectAndPrune(
		buildCoreAttentionHydration(commsSnap),
	)
	attHealth := ""
	if err := c.attentionStore.HealthError(); err != nil {
		attHealth = err.Error()
	}

	isCallUnreadMissed := func(src string, rec callhistory.Record) bool {
		if cid := strings.TrimSpace(rec.CallID); cid != "" && visibleMissedKeys["missed:"+src+":"+cid] {
			return true
		}
		if rid := strings.TrimSpace(rec.ID); rid != "" && visibleMissedKeys["missed:"+src+":"+rid] {
			return true
		}
		return false
	}
	allCalls := make([]desktopCallHistoryDTO, 0, len(commsSnap.Calls)+len(localCalls))
	for _, rec := range commsSnap.Calls {
		allCalls = append(allCalls, desktopCallHistoryDTO{
			Record:       rec,
			Source:       "core",
			UnreadMissed: isCallUnreadMissed("core", rec),
		})
	}
	for _, rec := range localCalls {
		cardID := ""
		if localCallCards != nil {
			cardID = firstNonEmpty(localCallCards[strings.TrimSpace(rec.CallID)], localCallCards[strings.TrimSpace(rec.ID)])
		}
		allCalls = append(allCalls, desktopCallHistoryDTO{
			Record:       rec,
			Source:       "local",
			CardID:       cardID,
			UnreadMissed: isCallUnreadMissed("local", rec),
		})
	}
	sort.Slice(allCalls, func(i, j int) bool {
		return allCalls[i].StartedAt.After(allCalls[j].StartedAt)
	})

	mergedConvs := make([]desktopConversationDTO, 0, len(commsSnap.Conversations)+len(localConvs))
	appendConv := func(cv smsConversation) {
		u := perThread[cv.Key]
		mergedConvs = append(mergedConvs, desktopConversationDTO{
			Key:         cv.Key,
			Source:      firstNonEmpty(cv.Source, "core"),
			CardID:      cv.CardID,
			LineID:      cv.LineID,
			Transport:   cv.Transport,
			Peer:        cv.Peer,
			LastAt:      cv.LastAt,
			Preview:     cv.Preview,
			Unread:      u,
			TotalCount:  cv.TotalCount,
			SummaryOnly: cv.SummaryOnly,
			NextBefore:  commsSnap.ConvoNextBefore[cv.Key],
			Messages:    cv.Messages,
		})
	}
	for _, cv := range commsSnap.Conversations {
		appendConv(cv)
	}
	for _, cv := range localConvs {
		cv.Source = "local"
		appendConv(cv)
	}
	sort.Slice(mergedConvs, func(i, j int) bool {
		if !mergedConvs[i].LastAt.Equal(mergedConvs[j].LastAt) {
			return mergedConvs[i].LastAt.After(mergedConvs[j].LastAt)
		}
		return mergedConvs[i].Key < mergedConvs[j].Key
	})

	// Notifications DTO (never leaks raw BotToken or SMTP password into DOM JSON)
	notifyCfg, fwdRemote, notifyErr := c.notifyEngine.Config()
	droppedNotify, notifyPersistErr := c.notifyEngine.HealthStatus()
	notifyHealthStr := ""
	if notifyErr != nil {
		notifyHealthStr = notifyErr.Error()
	} else if notifyPersistErr != nil {
		notifyHealthStr = notifyPersistErr.Error()
	}

	var mem runtime.MemStats
	runtime.ReadMemStats(&mem)
	var lastSnapPtr, lastRefPtr *time.Time
	if !commsSnap.LastSnapshotAt.IsZero() {
		t := commsSnap.LastSnapshotAt
		lastSnapPtr = &t
	}
	if !commsSnap.LastRefreshAt.IsZero() {
		t := commsSnap.LastRefreshAt
		lastRefPtr = &t
	}

	pendingSetup := 0
	for _, r := range enrichedReaders {
		mode := strings.ToLower(strings.TrimSpace(r.SharingMode))
		if mode == "local" {
			if r.CardPresent && r.VoWiFiState != "registered" {
				pendingSetup++
			}
		} else if r.CardPresent && connState != "connected" && !commsSnap.Authenticated {
			pendingSetup++
		}
	}
	for _, m := range modems {
		if m.RawSourceActive {
			continue
		}
		reg := strings.ToLower(strings.TrimSpace(m.Registration))
		simSt := strings.ToLower(strings.TrimSpace(m.SIMState))
		pinSt := strings.ToLower(strings.TrimSpace(m.PINState))
		if simSt == "locked" || pinSt == "pin_required" || pinSt == "puk_required" || pinSt == "other_lock" || (simSt == "ready" && reg != "home" && reg != "roaming" && reg != "registered") {
			pendingSetup++
		}
	}

	svcAccessDTO := c.buildServiceAccessDTO()
	coreConfigured := strings.TrimSpace(settingsCopy.Agent.ServerURL) != ""
	canPublishLocalLines, publishBlockedReason := evaluateLocalLinePublishEligibility(
		standalone,
		remoteOnly,
		svcInstalled,
		svcRunning,
		elevated,
		svcAccessDTO.HardwareControl,
		coreConfigured,
	)
	c.mu.Lock()
	pubRef := c.hostedPublisher
	c.mu.Unlock()
	if pubRef != nil && publishLocalLines && publishBlockedReason == "" {
		pubSt := pubRef.StatusSnapshot()
		if pubSt.LastError != "" {
			publishBlockedReason = pubSt.LastError
		} else if pubSt.LastAck != nil {
			for _, item := range pubSt.LastAck.Lines {
				if item.PresenceState == string(hosted.PresenceConflict) || item.PresenceState == "rejected" || !item.Accepted {
					publishBlockedReason = firstNonEmpty(item.Code, item.PresenceState)
					break
				}
			}
		}
	}

	return desktopSnapshotDTO{
		Revision:    c.revision.Load(),
		GeneratedAt: time.Now().UTC(),
		Gate: desktopGateDTO{
			State:             gateState,
			Message:           gateMessage,
			ServiceInstalled:  svcInstalled,
			ServiceRunning:    svcRunning,
			ServiceConfigPath: svcConfigPath,
			IsElevatedAdmin:   elevated,
			StandaloneMode:    standalone,
			RemoteOnlyMode:    remoteOnly,
			AgentID:           settingsCopy.Agent.ID,
			LocalVersion:      localVersion,
			ServiceVersion:    svcVer,
			VersionSkew:       svcVer != "" && localVersion != "" && svcVer != localVersion,
			PipeCapabilities:  pipeCaps,
			ServiceState:      svcStateCopy,
			ServiceAccess:     svcAccessDTO,
		},
		Core: desktopCoreAuthDTO{
			Authenticated:   commsSnap.Authenticated,
			Username:        commsSnap.Username,
			AccountID:       commsSnap.AccountID,
			PrincipalID:     commsSnap.PrincipalID,
			Role:            commsSnap.Role,
			GrantRevision:   commsSnap.GrantRevision,
			AuthSessionGen:  commsSnap.AuthSessionGen,
			BaseURL:         commsSnap.BaseURL,
			TLSMode:         commsSnap.TLSMode,
			TLSPin:          commsSnap.TLSPin,
			DefaultURL:      defURL,
			DefaultTLSMode:  defTLSMode,
			DefaultTLSPin:   defTLSPin,
			DefaultUsername: defUser,
			DefaultRemember: defRemember,
			RememberSession: commsSnap.RememberSession,
			PersistWarning:  commsSnap.PersistWarning,
			StreamPaused:    commsSnap.StreamPaused,
			SessionExpired:  commsSnap.SessionExpired,
			StatusBanner:    commsSnap.StatusBanner,
			WSState:         commsSnap.WSState,
			WSSReconnects:   commsSnap.WSSReconnects,
			LastSnapshotAt:  lastSnapPtr,
			LastRefreshAt:   lastRefPtr,
			LastRefreshErr:  commsSnap.LastRefreshErr,
		},
		Attention: desktopAttentionDTO{
			UnreadSMS:         unreadSMS,
			UnreadMissed:      unreadMissed,
			PendingSetupCount: pendingSetup,
			PerThread:         perThread,
			HealthError:       attHealth,
		},
		Lines:         lines,
		IncomingCalls: incoming,
		ActiveCalls:   activeCalls,
		Calls:         allCalls,
		Conversations: mergedConvs,
		PendingSMS:    commsSnap.PendingSMS,
		Audio: desktopAudioDTO{
			PlaybackDevices:  playDevs,
			CaptureDevices:   capDevs,
			SelectedPlayback: selPlay,
			SelectedCapture:  selCap,
			LastError:        audioErr,
		},
		LocalHardware: desktopLocalHardwareDTO{
			StatusError:               localStErr,
			AgentState:                agentState,
			ConnectionState:           connState,
			Readers:                   enrichedReaders,
			Modems:                    modems,
			DataGuard:                 dg,
			DataGuardSummary:          dataGuardSummaryText(dg),
			VoWiFiOverrides:           c.vowifiOverrides.Snapshot(),
			PublishLocalLines:         publishLocalLines,
			CanPublishLocalLines:      canPublishLocalLines,
			PublishBlockedReason:      publishBlockedReason,
			PendingInboundOutboxCount: pendingOutboxCount,
		},
		ProxyPool: desktopProxyPoolDTO{
			Config:            redactProxyPoolConfig(poolCfg),
			HealthError:       poolErrStr,
			PresetDefaultIMEI: clientproxy.PresetDefaultIMEI,
		},
		Fleet: desktopFleetDTO{
			Agents:          commsSnap.Agents,
			Devices:         commsSnap.Devices,
			LineProjections: commsSnap.LineProjections,
			VoWiFiStatuses:  commsSnap.VoWiFiStatuses,
		},
		ESIM: desktopESIMDTO{
			LocalState:       localESIMCopy,
			LocalLoading:     localESIMLoading,
			LocalError:       localESIMErr,
			ActiveDownloadOp: activeDlOp,
			RemoteEUICCs:     remoteEUICCs,
			RemoteLoading:    remoteESIMLoading,
			RemoteError:      remoteESIMErr,
			RemoteDetails:    remoteDetails,
		},
		Notify: desktopNotifyDTO{
			Enabled:             notifyCfg.Enabled,
			TelegramEnabled:     notifyCfg.TelegramEnabled,
			TelegramBotTokenSet: strings.TrimSpace(notifyCfg.Telegram.BotToken) != "",
			TelegramChatID:      notifyCfg.Telegram.ChatID,
			TelegramProxyID:     notifyCfg.TelegramProxyID,
			EmailEnabled:        notifyCfg.EmailEnabled,
			EmailHost:           notifyCfg.Email.Host,
			EmailPort:           notifyCfg.Email.Port,
			EmailSecurity:       notifyCfg.Email.Security,
			EmailUsername:       notifyCfg.Email.Username,
			EmailPasswordSet:    strings.TrimSpace(notifyCfg.Email.Password) != "",
			EmailFrom:           notifyCfg.Email.From,
			EmailTo:             notifyCfg.Email.To,
			EmailProxyID:        notifyCfg.EmailProxyID,
			NotifyIncomingSMS:   notifyCfg.NotifyIncomingSMS,
			NotifyMissedCall:    notifyCfg.NotifyMissedCall,
			NotifyFaultAlert:    notifyCfg.NotifyFaultAlert,
			ForwardRemoteEvents: fwdRemote,
			Receipts:            c.notifyEngine.Receipts(),
			DroppedCount:        droppedNotify,
			HealthError:         notifyHealthStr,
		},
		Runtime: desktopRuntimeTelemetryDTO{
			WebView2Active:         wvActive,
			WebView2LoadCount:      wvLoads,
			WebView2ReleaseCount:   wvReleases,
			LastReleaseReason:      lastReleaseReason,
			LastActiveRoute:        lastRoute,
			AutoReleaseIdleMinutes: idleMins,
			UIBusy:                 uiBusy,
			ActiveUISubscribers:    c.activeSubscribers.Load(),
			RuntimeVersion:         runtimeVer,
			GoroutineCount:         runtime.NumGoroutine(),
			GoHeapMB:               float64(mem.HeapAlloc) / (1024 * 1024),
			GUILogsTail:            redactedlog.Default().Lines(80),
			LastCallStatus:         lastCallStatus,
		},
	}
}

// SaveNotifyConfig updates DPAPI notification settings while preserving stored
// secrets (BotToken / SMTP password) when the operator leaves those password
// inputs blank.
func (c *desktopAppCore) SaveNotifyConfig(in desktopNotifySaveInput) error {
	cur, _, err := c.notifyEngine.Config()
	if err != nil {
		cur = defaultDesktopNotifyConfig()
	}
	cur.Enabled = in.Enabled
	cur.TelegramEnabled = in.TelegramEnabled
	if strings.TrimSpace(in.TelegramBotToken) != "" {
		cur.Telegram.BotToken = strings.TrimSpace(in.TelegramBotToken)
	} else if in.ClearTelegramBotToken {
		cur.Telegram.BotToken = ""
	}
	cur.Telegram.ChatID = strings.TrimSpace(in.TelegramChatID)
	cur.TelegramProxyID = strings.TrimSpace(in.TelegramProxyID)

	cur.EmailEnabled = in.EmailEnabled
	cur.Email.Host = strings.TrimSpace(in.EmailHost)
	if in.EmailPort > 0 {
		cur.Email.Port = in.EmailPort
	}
	cur.Email.Security = firstNonEmpty(in.EmailSecurity, clientnotify.SecurityAuto)
	cur.Email.Username = strings.TrimSpace(in.EmailUsername)
	if strings.TrimSpace(in.EmailPassword) != "" {
		cur.Email.Password = in.EmailPassword
	} else if in.ClearEmailPassword {
		cur.Email.Password = ""
	}
	cur.Email.From = strings.TrimSpace(in.EmailFrom)
	cur.Email.To = strings.TrimSpace(in.EmailTo)
	cur.EmailProxyID = strings.TrimSpace(in.EmailProxyID)
	cur.NotifyIncomingSMS = in.NotifyIncomingSMS
	cur.NotifyMissedCall = in.NotifyMissedCall
	cur.NotifyFaultAlert = in.NotifyFaultAlert

	if err := c.notifyEngine.SaveConfig(cur); err != nil {
		return err
	}
	c.scheduleRender()
	return nil
}

type desktopNotifySaveInput struct {
	Enabled               bool   `json:"enabled"`
	TelegramEnabled       bool   `json:"telegram_enabled"`
	TelegramBotToken      string `json:"telegram_bot_token,omitempty"`
	ClearTelegramBotToken bool   `json:"clear_telegram_bot_token,omitempty"`
	TelegramChatID        string `json:"telegram_chat_id,omitempty"`
	TelegramProxyID       string `json:"telegram_proxy_id,omitempty"`
	EmailEnabled          bool   `json:"email_enabled"`
	EmailHost             string `json:"email_host,omitempty"`
	EmailPort             int    `json:"email_port"`
	EmailSecurity         string `json:"email_security,omitempty"`
	EmailUsername         string `json:"email_username,omitempty"`
	EmailPassword         string `json:"email_password,omitempty"`
	ClearEmailPassword    bool   `json:"clear_email_password,omitempty"`
	EmailFrom             string `json:"email_from,omitempty"`
	EmailTo               string `json:"email_to,omitempty"`
	EmailProxyID          string `json:"email_proxy_id,omitempty"`
	NotifyIncomingSMS     bool   `json:"notify_incoming_sms"`
	NotifyMissedCall      bool   `json:"notify_missed_call"`
	NotifyFaultAlert      bool   `json:"notify_fault_alert"`
}
