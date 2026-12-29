// Package euiccprofiles exposes current multi-reader eUICC inventory and the
// reversible ES10c profile operations through Core's existing
// authenticated HTTPS listener. Physical ownership remains in the Agent.
package euiccprofiles

import (
	"context"
	"errors"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/lovitus/mdd-sim-gateway/go-runtime/agentlink"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/events"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/httpx"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/linecatalog"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/vowifiipc"
)

const maximumRequestBytes = 4096

type AgentRuntime interface {
	Statuses() []agentlink.ConnectionStatus
	ExecuteEUICCProfileCommand(context.Context, agentlink.EUICCProfileCommand) (agentlink.EUICCProfileResponse, error)
	ExecuteEUICCDownloadCommand(context.Context, agentlink.EUICCDownloadCommand) (agentlink.EUICCDownloadResponse, error)
	ExecuteEUICCDiscoveryCommand(context.Context, agentlink.EUICCDiscoveryCommand) (agentlink.EUICCDiscoveryResponse, error)
	ExecuteEUICCNotificationCommand(context.Context, agentlink.EUICCNotificationCommand) (agentlink.EUICCNotificationResponse, error)
}

type EUICCLifecycleEntry struct {
	EID              string
	Label            string
	AgentID          string
	PreviousAgentID  string
	MigratedAt       *time.Time
	MigrationAcked   bool
	ReaderName       string
	USBPortPath      string
	SlotID           string
	SlotLabel        string
	CardID           string
	LastSeenAt       time.Time
	ConfirmedRemoved bool
	EUICC            agentlink.EUICCFact
}

type LifecycleSource interface {
	ObserveLiveEUICCs(at time.Time, statuses []agentlink.ConnectionStatus)
	ListEUICCLifecycles() []EUICCLifecycleEntry
}

type Service struct {
	mutationMu       sync.Mutex
	mutationGuard    func(context.Context, agentlink.ConnectionStatus, []string, string) (func(context.Context) error, error)
	pendingMutations map[string]*pendingMutation
	activeOps        atomic.Int32
	deleteMu         sync.Mutex
	replayMu         sync.Mutex
	deletions        *events.BoltStore
	lifecycle        LifecycleSource
	agents           AgentRuntime
	catalog          LineCatalog
	providers        ProviderStatus
	now              func() time.Time
}

type LineCatalog interface {
	Snapshot() (linecatalog.Snapshot, error)
}

type ProviderStatus interface {
	Status(context.Context, string) (vowifiipc.Snapshot, error)
}

type Option func(*Service) error

func WithDownloadSafety(catalog LineCatalog, providers ProviderStatus) Option {
	return func(service *Service) error {
		if catalog == nil || providers == nil {
			return errors.New("eUICC download safety requires catalog and provider status")
		}
		service.catalog, service.providers = catalog, providers
		return nil
	}
}

func WithLifecycleSource(source LifecycleSource) Option {
	return func(service *Service) error {
		service.lifecycle = source
		return nil
	}
}

type InventoryEntry struct {
	ObservedOnly      bool                `json:"observed_only,omitempty"`
	PresenceState     string              `json:"presence_state,omitempty"`
	PreviousAgentID   string              `json:"previous_agent_id,omitempty"`
	MigratedAt        *time.Time          `json:"migrated_at,omitempty"`
	ChipLabel         string              `json:"chip_label,omitempty"`
	USBPortPath       string              `json:"usb_port_path,omitempty"`
	AgentID           string              `json:"agent_id"`
	ProcessGeneration string              `json:"process_generation"`
	LastSeen          time.Time           `json:"last_seen"`
	ReaderName        string              `json:"reader_name"`
	SessionGeneration string              `json:"session_generation"`
	CardID            string              `json:"card_id,omitempty"`
	SlotID            string              `json:"slot_id,omitempty"`
	SlotLabel         string              `json:"slot_label,omitempty"`
	EUICC             agentlink.EUICCFact `json:"euicc"`
}

type mutationRequest struct {
	OperationID      string                      `json:"operation_id"`
	ExpectedState    agentlink.EUICCProfileState `json:"expected_state"`
	Nickname         *string                     `json:"nickname,omitempty"`
	ExpectedNickname *string                     `json:"expected_nickname,omitempty"`
}

type downloadStartRequest struct {
	RetainRecoveryCodes bool   `json:"retain_recovery_codes,omitempty"`
	OperationID         string `json:"operation_id"`
	ActivationCode      string `json:"activation_code"`
	ConfirmationCode    string `json:"confirmation_code,omitempty"`
	IMEI                string `json:"imei"`
}

type discoveryRequest struct {
	OperationID string `json:"operation_id"`
	SMDS        string `json:"smds,omitempty"`
	IMEI        string `json:"imei,omitempty"`
}

type notificationDeliveryRequest struct {
	Confirmed bool   `json:"confirmed"`
	Event     string `json:"event"`
	ICCID     string `json:"iccid,omitempty"`
	Address   string `json:"address"`
}

type notificationRemovalRequest struct {
	Confirmed            bool   `json:"confirmed"`
	ReceiverAcknowledged bool   `json:"receiver_acknowledged"`
	Event                string `json:"event"`
	ICCID                string `json:"iccid,omitempty"`
	Address              string `json:"address"`
}

func New(agents AgentRuntime, options ...Option) (*Service, error) {
	if agents == nil {
		return nil, errors.New("eUICC profile service requires an Agent runtime")
	}
	service := &Service{agents: agents, now: time.Now}
	for _, option := range options {
		if option == nil {
			return nil, errors.New("eUICC profile service option is nil")
		}
		if err := option(service); err != nil {
			return nil, err
		}
	}
	return service, nil
}

func (service *Service) ServeHTTP(response http.ResponseWriter, request *http.Request) {
	response.Header().Set("Cache-Control", "no-store")
	if request.Method != http.MethodGet {
		service.activeOps.Add(1)
		defer service.activeOps.Add(-1)
	}
	if eid, iccid := strings.TrimSpace(request.PathValue("eid")), strings.TrimSpace(request.PathValue("iccid")); eid != "" || iccid != "" {
		if service.isHostOnlyTarget(eid, iccid) {
			writeJSON(response, http.StatusForbidden, map[string]string{"code": "host_only"})
			return
		}
	}
	if strings.HasSuffix(request.URL.Path, "/recovery-codes") {
		service.recoveryCodes(response, request)
		return
	}
	if request.PathValue("action") == "delete" || strings.Contains(request.URL.Path, "/deletions") {
		service.standardDeletion(response, request)
		return
	}
	if strings.HasSuffix(request.URL.Path, "/notification-archives") || strings.HasSuffix(request.URL.Path, "/replay") {
		service.archivedNotifications(response, request)
		return
	}
	if strings.HasSuffix(request.URL.Path, "/soft-delete") {
		if request.Method != http.MethodGet {
			writeJSON(response, http.StatusGone, map[string]string{"code": "soft_delete_retired_use_standard_delete"})
			return
		}
		service.softDelete(response, request)
		return
	}
	if strings.HasSuffix(request.URL.Path, "/refresh") {
		service.refreshInventory(response, request)
		return
	}
	if strings.HasSuffix(request.URL.Path, "/deliver") && strings.Contains(request.URL.Path, "/notifications/") {
		service.deliverNotification(response, request)
		return
	}
	if strings.HasSuffix(request.URL.Path, "/remove") && strings.Contains(request.URL.Path, "/notifications/") {
		service.removeAcknowledgedNotification(response, request)
		return
	}
	if strings.HasSuffix(request.URL.Path, "/notifications") {
		service.notifications(response, request)
		return
	}
	if strings.HasSuffix(request.URL.Path, "/discovery") {
		service.discovery(response, request)
		return
	}
	if strings.Contains(request.URL.Path, "/downloads") {
		service.download(response, request)
		return
	}
	if request.Method == http.MethodGet {
		service.inventory(response)
		return
	}
	if request.Method != http.MethodPost {
		writeJSON(response, http.StatusMethodNotAllowed, map[string]string{"code": "method_not_allowed"})
		return
	}
	service.mutate(response, request)
}

func (service *Service) refreshInventory(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, 405, map[string]string{"code": "method_not_allowed"})
		return
	}
	var input struct {
		OperationID string `json:"operation_id"`
	}
	if !decodeJSON415(w, r, &input, "invalid_euicc_refresh") {
		return
	}
	command := agentlink.EUICCProfileCommand{OperationID: input.OperationID, EID: r.PathValue("eid"), Action: agentlink.EUICCProfileRefresh}
	if command.Validate() != nil {
		writeJSON(w, 400, map[string]string{"code": "invalid_euicc_refresh"})
		return
	}
	result, err := service.refreshProfile(r.Context(), command)
	if err != nil {
		writeOperationError(w, err)
		return
	}
	if result.Outcome != agentlink.EUICCProfileRefreshed || result.Inventory == nil || result.Inventory.EID != command.EID || result.Changed {
		writeJSON(w, 502, map[string]string{"code": "euicc_refresh_unconfirmed"})
		return
	}
	writeJSON(w, 200, result)
}

func (service *Service) removeAcknowledgedNotification(response http.ResponseWriter, request *http.Request) {
	if request.Method != http.MethodPost {
		writeJSON(response, http.StatusMethodNotAllowed, map[string]string{"code": "method_not_allowed"})
		return
	}
	var input notificationRemovalRequest
	if !decodeJSON415(response, request, &input, "notification_removal_confirmation_required") {
		return
	}
	if !input.Confirmed || !input.ReceiverAcknowledged {
		writeJSON(response, http.StatusBadRequest, map[string]string{"code": "notification_removal_confirmation_required"})
		return
	}
	if input.Event == "delete" {
		writeJSON(response, 403, map[string]string{"code": "deletion_notification_must_be_retained"})
		return
	}
	sequence, err := strconv.ParseInt(request.PathValue("sequence"), 10, 64)
	if err != nil || sequence < 0 {
		writeJSON(response, http.StatusBadRequest, map[string]string{"code": "invalid_euicc_notification_removal_request"})
		return
	}
	operationID, err := notificationOperationID()
	if err != nil {
		writeJSON(response, http.StatusInternalServerError, map[string]string{"code": "operation_identity_unavailable"})
		return
	}
	command := agentlink.EUICCNotificationCommand{
		OperationID: operationID, EID: strings.TrimSpace(request.PathValue("eid")),
		Action: agentlink.EUICCNotificationRemove,
		Expected: &agentlink.EUICCNotificationEntry{
			SequenceNumber: sequence, Event: strings.TrimSpace(input.Event),
			ICCID: strings.TrimSpace(input.ICCID), Address: strings.TrimSpace(input.Address),
		},
	}
	if command.Validate() != nil {
		writeJSON(response, http.StatusBadRequest, map[string]string{"code": "invalid_euicc_notification_removal_request"})
		return
	}
	result, err := service.agents.ExecuteEUICCNotificationCommand(request.Context(), command)
	if err != nil {
		writeEUICCError(response, err, "euicc_notification_removal_failed")
		return
	}
	writeJSON(response, http.StatusOK, result)
}

func (service *Service) deliverNotification(response http.ResponseWriter, request *http.Request) {
	if request.Method != http.MethodPost {
		writeJSON(response, http.StatusMethodNotAllowed, map[string]string{"code": "method_not_allowed"})
		return
	}
	var input notificationDeliveryRequest
	if !decodeJSON415(response, request, &input, "notification_delivery_confirmation_required") {
		return
	}
	if !input.Confirmed {
		writeJSON(response, http.StatusBadRequest, map[string]string{"code": "notification_delivery_confirmation_required"})
		return
	}
	if input.Event == "delete" {
		writeJSON(response, 403, map[string]string{"code": "use_archived_notification_replay"})
		return
	}
	sequence, err := strconv.ParseInt(request.PathValue("sequence"), 10, 64)
	if err != nil || sequence < 0 {
		writeJSON(response, http.StatusBadRequest, map[string]string{"code": "invalid_euicc_notification_delivery_request"})
		return
	}
	operationID, err := notificationOperationID()
	if err != nil {
		writeJSON(response, http.StatusInternalServerError, map[string]string{"code": "operation_identity_unavailable"})
		return
	}
	command := agentlink.EUICCNotificationCommand{
		OperationID: operationID, EID: strings.TrimSpace(request.PathValue("eid")),
		Action: agentlink.EUICCNotificationDeliver,
		Expected: &agentlink.EUICCNotificationEntry{
			SequenceNumber: sequence, Event: strings.TrimSpace(input.Event),
			ICCID: strings.TrimSpace(input.ICCID), Address: strings.TrimSpace(input.Address),
		},
	}
	if command.Validate() != nil {
		writeJSON(response, http.StatusBadRequest, map[string]string{"code": "invalid_euicc_notification_delivery_request"})
		return
	}
	result, err := service.agents.ExecuteEUICCNotificationCommand(request.Context(), command)
	if err != nil {
		if result.Acknowledged && !result.Removed {
			writeJSON(response, http.StatusBadGateway, map[string]any{
				"code":         "euicc_notification_acknowledged_not_removed",
				"operation_id": operationID, "acknowledged": true, "removed": false,
			})
			return
		}
		writeEUICCError(response, err, "euicc_notification_delivery_failed")
		return
	}
	writeJSON(response, http.StatusOK, result)
}

func (service *Service) notifications(response http.ResponseWriter, request *http.Request) {
	if request.Method != http.MethodGet {
		writeJSON(response, http.StatusMethodNotAllowed, map[string]string{"code": "method_not_allowed"})
		return
	}
	operationID, err := notificationOperationID()
	if err != nil {
		writeJSON(response, http.StatusInternalServerError, map[string]string{"code": "operation_identity_unavailable"})
		return
	}
	command := agentlink.EUICCNotificationCommand{
		OperationID: operationID, EID: strings.TrimSpace(request.PathValue("eid")),
	}
	if err := command.Validate(); err != nil {
		writeJSON(response, http.StatusBadRequest, map[string]string{"code": "invalid_euicc_notification_request"})
		return
	}
	result, err := service.agents.ExecuteEUICCNotificationCommand(request.Context(), command)
	if err != nil {
		writeEUICCError(response, err, "euicc_notification_operation_failed")
		return
	}
	for _, entry := range result.Entries {
		if entry.Event == "delete" {
			if err := service.archiveDeletionNotification(request, command.EID, entry); err != nil {
				writeJSON(response, 502, map[string]string{"code": "deletion_notification_archive_failed"})
				return
			}
		}
	}
	writeJSON(response, http.StatusOK, result)
}

func notificationOperationID() (string, error) {
	return httpx.RandomHexID("notification-", 12)
}

func (service *Service) discovery(response http.ResponseWriter, request *http.Request) {
	if request.Method != http.MethodPost {
		writeJSON(response, http.StatusMethodNotAllowed, map[string]string{"code": "method_not_allowed"})
		return
	}
	var input discoveryRequest
	if !decodeJSON415(response, request, &input, "invalid_euicc_discovery_request") {
		return
	}
	command := agentlink.EUICCDiscoveryCommand{
		OperationID: strings.TrimSpace(input.OperationID), EID: strings.TrimSpace(request.PathValue("eid")),
		SMDS: strings.TrimSpace(input.SMDS), IMEI: strings.TrimSpace(input.IMEI),
	}
	if err := command.Validate(); err != nil {
		writeJSON(response, http.StatusBadRequest, map[string]string{"code": "invalid_euicc_discovery_request"})
		return
	}
	result, err := service.agents.ExecuteEUICCDiscoveryCommand(request.Context(), command)
	if err != nil {
		writeEUICCError(response, err, "euicc_discovery_operation_failed")
		return
	}
	writeJSON(response, http.StatusOK, result)
}

func (service *Service) download(response http.ResponseWriter, request *http.Request) {
	eid := strings.TrimSpace(request.PathValue("eid"))
	operationID := strings.TrimSpace(request.PathValue("operation_id"))
	var command agentlink.EUICCDownloadCommand
	retainCodes := false
	switch {
	case request.Method == http.MethodPost && operationID == "":
		var input downloadStartRequest
		if !decodeJSON415(response, request, &input, "invalid_euicc_download_request") {
			return
		}
		command = agentlink.EUICCDownloadCommand{
			OperationID: strings.TrimSpace(input.OperationID), EID: eid, Action: agentlink.EUICCDownloadStart,
			ActivationCode:   strings.TrimSpace(input.ActivationCode),
			ConfirmationCode: strings.TrimSpace(input.ConfirmationCode), IMEI: strings.TrimSpace(input.IMEI),
		}
		retainCodes = input.RetainRecoveryCodes
	case request.Method == http.MethodGet && operationID != "":
		command = agentlink.EUICCDownloadCommand{
			OperationID: operationID, EID: eid, Action: agentlink.EUICCDownloadStatus,
		}
	case request.Method == http.MethodPost && operationID != "" && strings.HasSuffix(request.URL.Path, "/cancel"):
		var empty struct{}
		if !decodeJSON415(response, request, &empty, "invalid_euicc_download_request") {
			return
		}
		command = agentlink.EUICCDownloadCommand{
			OperationID: operationID, EID: eid, Action: agentlink.EUICCDownloadCancel,
		}
	default:
		writeJSON(response, http.StatusMethodNotAllowed, map[string]string{"code": "method_not_allowed"})
		return
	}
	if err := command.Validate(); err != nil {
		writeJSON(response, http.StatusBadRequest, map[string]string{"code": "invalid_euicc_download_request"})
		return
	}
	if command.Action == agentlink.EUICCDownloadStart {
		if err := service.downloadSafe(request.Context(), command.EID); err != nil {
			writeDownloadError(response, err)
			return
		}
		if service.deletions != nil {
			if err := service.deletions.SaveEUICCDownloadRecovery(command, retainCodes); err != nil {
				writeJSON(response, 409, map[string]string{"code": "download_recovery_record_failed"})
				return
			}
		}
	}
	result, err := service.agents.ExecuteEUICCDownloadCommand(request.Context(), command)
	if err != nil {
		writeDownloadError(response, err)
		return
	}
	if service.deletions != nil && result.Job != nil && result.Job.State == agentlink.EUICCDownloadCompleted && result.Job.Metadata != nil {
		if err := service.deletions.BindEUICCDownloadRecovery(command.EID, command.OperationID, *result.Job.Metadata, result.Job.StartedAt); err != nil {
			writeJSON(response, 500, map[string]string{"code": "download_completed_recovery_record_unconfirmed"})
			return
		}
	}
	status := http.StatusOK
	if result.Job != nil && (result.Job.State == agentlink.EUICCDownloadQueued ||
		result.Job.State == agentlink.EUICCDownloadRunning || result.Job.State == agentlink.EUICCDownloadCancelling) {
		status = http.StatusAccepted
	}
	writeJSON(response, status, result)
}

func (service *Service) downloadSafe(ctx context.Context, eid string) error {
	if service.catalog == nil || service.providers == nil {
		return nil
	}
	cardIDs := make(map[string]struct{})
	for _, status := range service.agents.Statuses() {
		if status.Topology == nil || status.Topology.ReaderCondition != agentlink.ReaderReady {
			continue
		}
		for _, reader := range status.Topology.Readers {
			for _, slot := range agentlink.ReaderEUICCs(reader) {
				if slot.EUICC.EID != eid {
					continue
				}
				for _, profile := range slot.EUICC.Profiles {
					cardIDs[profile.ICCID] = struct{}{}
				}
			}
		}
	}
	snapshot, err := service.catalog.Snapshot()
	if err != nil {
		return &agentlink.RemoteError{Kind: "not_ready", Code: "euicc_download_line_state_unavailable", Retryable: true}
	}
	for _, line := range snapshot.Lines {
		if !line.Enabled {
			continue
		}
		if _, matches := cardIDs[line.CardID]; !matches {
			continue
		}
		status, err := service.providers.Status(ctx, line.ID)
		if err != nil {
			return &agentlink.RemoteError{Kind: "not_ready", Code: "euicc_download_line_state_unavailable", Retryable: true}
		}
		if status.ActiveCall != nil {
			return &agentlink.RemoteError{Kind: "conflict", Code: "euicc_download_call_active"}
		}
		if status.Runtime.Condition != vowifiipc.RuntimeStopped {
			return &agentlink.RemoteError{Kind: "conflict", Code: "euicc_download_line_active"}
		}
	}
	return nil
}

func (service *Service) inventory(response http.ResponseWriter) {
	now := service.now().UTC()
	statuses := service.agents.Statuses()
	lifecycleByEID := make(map[string]EUICCLifecycleEntry)
	if service.lifecycle != nil {
		service.lifecycle.ObserveLiveEUICCs(now, statuses)
		for _, rec := range service.lifecycle.ListEUICCLifecycles() {
			lifecycleByEID[rec.EID] = rec
		}
	}

	entries := make([]InventoryEntry, 0)
	liveEIDs := make(map[string]struct{})
	for _, status := range statuses {
		if status.Topology == nil || status.Topology.ReaderCondition != agentlink.ReaderReady {
			continue
		}
		for _, reader := range status.Topology.Readers {
			if reader.IdentityState != agentlink.CardIdentified {
				continue
			}
			for _, slot := range agentlink.ReaderEUICCs(reader) {
				liveEIDs[slot.EUICC.EID] = struct{}{}
				entry := InventoryEntry{
					PresenceState:     "active",
					USBPortPath:       reader.USBPortPath,
					AgentID:           status.AgentID,
					ProcessGeneration: status.ProcessGeneration,
					LastSeen:          status.LastSeen,
					ReaderName:        reader.ReaderName,
					SessionGeneration: reader.SessionGeneration,
					CardID:            reader.CardID,
					SlotID:            slot.SlotID,
					SlotLabel:         slot.Label,
					EUICC:             *cloneEUICC(&slot.EUICC),
				}
				if meta, ok := lifecycleByEID[slot.EUICC.EID]; ok {
					entry.ChipLabel = meta.Label
					entry.PreviousAgentID = meta.PreviousAgentID
					if meta.MigratedAt != nil {
						t := *meta.MigratedAt
						entry.MigratedAt = &t
					}
					if meta.PreviousAgentID != "" && !meta.MigrationAcked {
						entry.PresenceState = "migrated"
					}
				}
				entries = append(entries, entry)
			}
		}
	}
	for _, meta := range lifecycleByEID {
		if _, isLive := liveEIDs[meta.EID]; isLive || meta.ConfirmedRemoved {
			continue
		}
		offlineEUICC := *cloneEUICC(&meta.EUICC)
		// Offline eUICC entries are strictly read-only snapshots.
		offlineEUICC.ProfileManagement = false
		offlineEUICC.ProfileDownload = false
		offlineEUICC.ProfileDiscovery = false
		offlineEUICC.ProfileDeletion = false
		offlineEUICC.SoftDelete = false
		offlineEUICC.InventoryRefresh = false
		offlineEUICC.NotificationInventory = false
		offlineEUICC.NotificationDelivery = false
		offlineEUICC.NotificationRemoval = false
		var migratedCopy *time.Time
		if meta.MigratedAt != nil {
			t := *meta.MigratedAt
			migratedCopy = &t
		}
		entries = append(entries, InventoryEntry{
			ObservedOnly:    true,
			PresenceState:   "offline",
			PreviousAgentID: meta.PreviousAgentID,
			MigratedAt:      migratedCopy,
			ChipLabel:       meta.Label,
			USBPortPath:     meta.USBPortPath,
			AgentID:         meta.AgentID,
			LastSeen:        meta.LastSeenAt,
			ReaderName:      meta.ReaderName,
			CardID:          meta.CardID,
			SlotID:          meta.SlotID,
			SlotLabel:       meta.SlotLabel,
			EUICC:           offlineEUICC,
		})
	}
	sort.Slice(entries, func(left, right int) bool {
		if entries[left].ObservedOnly != entries[right].ObservedOnly {
			return !entries[left].ObservedOnly
		}
		if entries[left].EUICC.EID != entries[right].EUICC.EID {
			return entries[left].EUICC.EID < entries[right].EUICC.EID
		}
		if entries[left].AgentID != entries[right].AgentID {
			return entries[left].AgentID < entries[right].AgentID
		}
		return entries[left].ReaderName < entries[right].ReaderName
	})
	writeJSON(response, http.StatusOK, map[string]any{"at": now, "euiccs": entries})
}

func (service *Service) mutate(response http.ResponseWriter, request *http.Request) {
	var input mutationRequest
	if !decodeJSON415(response, request, &input, "invalid_euicc_profile_request") {
		return
	}
	action := agentlink.EUICCProfileAction(strings.TrimSpace(request.PathValue("action")))
	if (action == agentlink.EUICCProfileNickname && (input.Nickname == nil || input.ExpectedNickname == nil)) ||
		(action != agentlink.EUICCProfileNickname && (input.Nickname != nil || input.ExpectedNickname != nil)) {
		writeJSON(response, http.StatusBadRequest, map[string]string{"code": "invalid_euicc_profile_request"})
		return
	}
	command := agentlink.EUICCProfileCommand{
		OperationID: input.OperationID, EID: strings.TrimSpace(request.PathValue("eid")),
		ICCID:         strings.TrimSpace(request.PathValue("iccid")),
		Action:        action,
		ExpectedState: input.ExpectedState,
	}
	if input.Nickname != nil {
		command.Nickname, command.ExpectedNickname = *input.Nickname, *input.ExpectedNickname
	}
	if err := command.Validate(); err != nil {
		writeJSON(response, http.StatusBadRequest, map[string]string{"code": "invalid_euicc_profile_request"})
		return
	}
	if action == agentlink.EUICCProfileEnable || action == agentlink.EUICCProfileDisable {
		if action == agentlink.EUICCProfileEnable {
			for _, status := range service.agents.Statuses() {
				if status.Topology != nil {
					for _, reader := range status.Topology.Readers {
						for _, slot := range agentlink.ReaderEUICCs(reader) {
							if slot.EUICC.EID == command.EID {
								for _, profile := range slot.EUICC.Profiles {
									if profile.ICCID == command.ICCID && agentlink.EUICCProfileSoftDeleted(profile.Nickname) {
										writeJSON(response, 409, map[string]string{"code": "euicc_profile_soft_deleted"})
										return
									}
								}
							}
						}
					}
				}
			}
		}
	}
	var result agentlink.EUICCProfileResponse
	var err error
	if action == agentlink.EUICCProfileEnable || action == agentlink.EUICCProfileDisable {
		result, err = service.mutateProfile(request.Context(), command)
	} else {
		result, err = service.agents.ExecuteEUICCProfileCommand(request.Context(), command)
	}
	if err != nil {
		writeOperationError(response, err)
		return
	}
	status := http.StatusOK
	if result.Outcome == agentlink.EUICCProfileRefreshPending || result.Outcome == agentlink.EUICCProfileUncertain {
		status = http.StatusAccepted
	}
	writeJSON(response, status, result)
}

// profileMutationSafe prevents an ES10c profile state change while the same
// ICCID still owns a live VoWiFi/provider or cellular operation. Nickname
// changes do not alter the active profile and intentionally bypass this gate.
func (service *Service) profileMutationSafe(ctx context.Context, iccid string) error {
	if service.catalog == nil || service.providers == nil {
		return nil
	}
	snapshot, err := service.catalog.Snapshot()
	if err != nil {
		return &agentlink.RemoteError{Kind: "not_ready", Code: "euicc_profile_line_state_unavailable", Retryable: true}
	}
	for _, line := range snapshot.Lines {
		if !line.Enabled || line.CardID != iccid {
			continue
		}
		status, err := service.providers.Status(ctx, line.ID)
		if err != nil {
			return &agentlink.RemoteError{Kind: "not_ready", Code: "euicc_profile_line_state_unavailable", Retryable: true}
		}
		if status.ActiveCall != nil {
			return &agentlink.RemoteError{Kind: "conflict", Code: "euicc_profile_call_active"}
		}
		if status.Runtime.Condition != vowifiipc.RuntimeStopped {
			return &agentlink.RemoteError{Kind: "conflict", Code: "euicc_profile_line_active"}
		}
	}
	return nil
}

func decodeStrict(request *http.Request, target any) error {
	return httpx.DecodeStrictJSON(nil, request, maximumRequestBytes, target)
}

func decodeJSON415(w http.ResponseWriter, r *http.Request, target any, invalidCode string) bool {
	if err := httpx.DecodeStrictJSONContentType(w, r, maximumRequestBytes, target); err != nil {
		if errors.Is(err, httpx.ErrUnsupportedMediaType) {
			writeJSON(w, http.StatusUnsupportedMediaType, map[string]string{"code": "json_required"})
			return false
		}
		writeJSON(w, http.StatusBadRequest, map[string]string{"code": invalidCode})
		return false
	}
	return true
}

func writeOperationError(response http.ResponseWriter, err error) {
	writeEUICCError(response, err, "euicc_profile_operation_failed")
}

func writeDownloadError(response http.ResponseWriter, err error) {
	writeEUICCError(response, err, "euicc_download_operation_failed")
}

func (service *Service) isHostOnlyTarget(eid, iccid string) bool {
	if service == nil {
		return false
	}
	hostOnlyCards := make(map[string]struct{})
	if service.catalog != nil {
		if snap, err := service.catalog.Snapshot(); err == nil {
			for _, line := range snap.Lines {
				if line.IsHostOnly() && line.CardID != "" {
					hostOnlyCards[line.CardID] = struct{}{}
				}
			}
		}
	}
	if claimsSource, ok := service.agents.(interface {
		LiveCardClaims() map[string]agentlink.CardClaimSummary
	}); ok {
		for cardID, summary := range claimsSource.LiveCardClaims() {
			if len(summary.HostedClaims) > 0 && cardID != "" {
				hostOnlyCards[cardID] = struct{}{}
			}
		}
	}
	if len(hostOnlyCards) == 0 {
		return false
	}
	if iccid != "" {
		if _, found := hostOnlyCards[iccid]; found {
			return true
		}
	}
	if eid == "" {
		return false
	}
	if service.agents != nil {
		for _, status := range service.agents.Statuses() {
			if status.Topology == nil {
				continue
			}
			for _, reader := range status.Topology.Readers {
				for _, slot := range agentlink.ReaderEUICCs(reader) {
					if slot.EUICC.EID != eid {
						continue
					}
					if _, found := hostOnlyCards[reader.CardID]; found {
						return true
					}
					for _, profile := range slot.EUICC.Profiles {
						if _, found := hostOnlyCards[profile.ICCID]; found {
							return true
						}
					}
				}
			}
		}
	}
	if service.lifecycle != nil {
		for _, entry := range service.lifecycle.ListEUICCLifecycles() {
			if entry.EID != eid {
				continue
			}
			if _, found := hostOnlyCards[entry.CardID]; found {
				return true
			}
			for _, profile := range entry.EUICC.Profiles {
				if _, found := hostOnlyCards[profile.ICCID]; found {
					return true
				}
			}
		}
	}
	return false
}

func writeEUICCError(response http.ResponseWriter, err error, fallback string) {
	status, code := http.StatusBadGateway, fallback
	switch {
	case errors.Is(err, agentlink.ErrHostOnly):
		status, code = http.StatusForbidden, "host_only"
	case errors.Is(err, agentlink.ErrCardOffline), errors.Is(err, agentlink.ErrAgentOffline):
		status, code = http.StatusServiceUnavailable, "euicc_offline"
	case errors.Is(err, agentlink.ErrCardAmbiguous):
		status, code = http.StatusConflict, "euicc_identity_ambiguous"
	case errors.Is(err, agentlink.ErrGenerationMismatch):
		status, code = http.StatusConflict, "euicc_generation_changed"
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		status, code = http.StatusGatewayTimeout, "euicc_operation_timeout"
	default:
		var remote *agentlink.RemoteError
		if errors.As(err, &remote) {
			code = remote.Code
			if remote.Code == "host_only" {
				status = http.StatusForbidden
			} else {
				switch remote.Kind {
				case "conflict":
					status = http.StatusConflict
				case "rejected":
					status = http.StatusUnprocessableEntity
				case "not_ready":
					status = http.StatusServiceUnavailable
				case "transport":
					status = http.StatusBadGateway
				default:
					status = http.StatusInternalServerError
				}
			}
		}
	}
	writeJSON(response, status, map[string]string{"code": code})
}

func cloneEUICC(source *agentlink.EUICCFact) *agentlink.EUICCFact {
	if source == nil {
		return nil
	}
	result := *source
	if source.Info != nil {
		info := *source.Info
		result.Info = &info
	}
	result.Profiles = make([]agentlink.EUICCProfileFact, len(source.Profiles))
	copy(result.Profiles, source.Profiles)
	return &result
}

func writeJSON(response http.ResponseWriter, status int, value any) {
	httpx.WriteJSON(response, status, value)
}
