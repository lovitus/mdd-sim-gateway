package agentlink

import (
	"errors"
	"strconv"
	"strings"
	"time"
)

type EUICCProfileAction string

const (
	EUICCProfileEnable   EUICCProfileAction = "enable"
	EUICCProfileDelete   EUICCProfileAction = "delete"
	EUICCProfileDisable  EUICCProfileAction = "disable"
	EUICCProfileNickname EUICCProfileAction = "nickname"
	EUICCProfileRefresh  EUICCProfileAction = "refresh"
)

type EUICCProfileOutcome string

const (
	EUICCProfileAlreadyApplied EUICCProfileOutcome = "already_applied"
	EUICCProfileRefreshPending EUICCProfileOutcome = "refresh_pending"
	EUICCProfileUncertain      EUICCProfileOutcome = "uncertain"
	EUICCProfileRefreshed      EUICCProfileOutcome = "refreshed"
)

// EUICCProfileCommand is the stable browser/Core intent. Core resolves the
// exact live Agent process and insertion generation from current topology.
type EUICCProfileCommand struct {
	OperationID      string             `json:"operation_id"`
	EID              string             `json:"eid"`
	ICCID            string             `json:"iccid"`
	Action           EUICCProfileAction `json:"action"`
	ExpectedState    EUICCProfileState  `json:"expected_state"`
	Nickname         string             `json:"nickname,omitempty"`
	ExpectedNickname string             `json:"expected_nickname,omitempty"`
}

// EUICCProfileRequest adds the current card insertion fence selected by Core.
// Reader names are intentionally absent: they are attachment labels, not card
// identity, and the Agent routes only by its opaque insertion generation.
type EUICCProfileRequest struct {
	OperationID       string             `json:"operation_id"`
	SessionGeneration string             `json:"session_generation"`
	EID               string             `json:"eid"`
	ICCID             string             `json:"iccid"`
	Action            EUICCProfileAction `json:"action"`
	ExpectedState     EUICCProfileState  `json:"expected_state"`
	Nickname          string             `json:"nickname,omitempty"`
	ExpectedNickname  string             `json:"expected_nickname,omitempty"`
}

// EUICCProfileResponse never claims the post-refresh state before the card is
// re-read. A successful ES10c response is refresh_pending; a transport loss
// after submission is uncertain. Both cause only the matching card session to
// reconnect and republish authoritative topology.
type EUICCProfileResponse struct {
	Code              string              `json:"code,omitempty"`
	Inventory         *EUICCFact          `json:"inventory,omitempty"`
	OperationID       string              `json:"operation_id"`
	SessionGeneration string              `json:"session_generation"`
	EID               string              `json:"eid"`
	ICCID             string              `json:"iccid"`
	Action            EUICCProfileAction  `json:"action"`
	Outcome           EUICCProfileOutcome `json:"outcome,omitempty"`
	State             EUICCProfileState   `json:"state,omitempty"`
	Nickname          string              `json:"nickname,omitempty"`
	Changed           bool                `json:"changed"`
	Failure           *RemoteError        `json:"failure,omitempty"`
}

type EUICCDownloadAction string

type EUICCDownloadState string

type EUICCDownloadStage string

const (
	EUICCDownloadStart  EUICCDownloadAction = "start"
	EUICCDownloadStatus EUICCDownloadAction = "status"
	EUICCDownloadCancel EUICCDownloadAction = "cancel"
)

const (
	EUICCDownloadQueued     EUICCDownloadState = "queued"
	EUICCDownloadRunning    EUICCDownloadState = "running"
	EUICCDownloadCancelling EUICCDownloadState = "cancelling"
	EUICCDownloadCompleted  EUICCDownloadState = "completed"
	EUICCDownloadFailed     EUICCDownloadState = "failed"
	EUICCDownloadCanceled   EUICCDownloadState = "canceled"
	EUICCDownloadUncertain  EUICCDownloadState = "uncertain"
)

const (
	EUICCDownloadStageQueued             EUICCDownloadStage = "queued"
	EUICCDownloadStageAuthenticateClient EUICCDownloadStage = "authenticate_client"
	EUICCDownloadStageAuthenticateServer EUICCDownloadStage = "authenticate_server"
	EUICCDownloadStageInstall            EUICCDownloadStage = "install"
	EUICCDownloadStageCompleted          EUICCDownloadStage = "completed"
)

type EUICCDownloadMetadata struct {
	ICCID               string `json:"iccid,omitempty"`
	ServiceProviderName string `json:"service_provider_name,omitempty"`
	ProfileName         string `json:"profile_name,omitempty"`
}

// EUICCDownloadJob is the observable, secret-free state of one download.
// Activation and confirmation codes are never echoed into status/topology.
type EUICCDownloadJob struct {
	State     EUICCDownloadState     `json:"state"`
	Stage     EUICCDownloadStage     `json:"stage"`
	Code      string                 `json:"code,omitempty"`
	StartedAt time.Time              `json:"started_at"`
	UpdatedAt time.Time              `json:"updated_at"`
	Metadata  *EUICCDownloadMetadata `json:"metadata,omitempty"`
}

type EUICCDownloadFact struct {
	OperationID string           `json:"operation_id"`
	Job         EUICCDownloadJob `json:"job"`
}

// EUICCDownloadCommand is a Core intent. Only start carries one-use secrets;
// status and cancel carry only the durable operation identity.
type EUICCDownloadCommand struct {
	OperationID      string              `json:"operation_id"`
	EID              string              `json:"eid"`
	Action           EUICCDownloadAction `json:"action"`
	ActivationCode   string              `json:"activation_code,omitempty"`
	ConfirmationCode string              `json:"confirmation_code,omitempty"`
	IMEI             string              `json:"imei,omitempty"`
}

// EUICCDownloadRequest adds the insertion fence selected from current Agent
// topology. Reader names remain attachment labels and are never routed on.
type EUICCDownloadRequest struct {
	OperationID       string              `json:"operation_id"`
	SessionGeneration string              `json:"session_generation"`
	EID               string              `json:"eid"`
	Action            EUICCDownloadAction `json:"action"`
	ActivationCode    string              `json:"activation_code,omitempty"`
	ConfirmationCode  string              `json:"confirmation_code,omitempty"`
	IMEI              string              `json:"imei,omitempty"`
}

type EUICCDownloadResponse struct {
	OperationID       string              `json:"operation_id"`
	SessionGeneration string              `json:"session_generation"`
	EID               string              `json:"eid"`
	Action            EUICCDownloadAction `json:"action"`
	Job               *EUICCDownloadJob   `json:"job,omitempty"`
	Failure           *RemoteError        `json:"failure,omitempty"`
}

// EUICCDiscoveryCommand is one manual, read-only SM-DS query. It is not a
// download job and is never retried or persisted by Core.
type EUICCDiscoveryCommand struct {
	OperationID string `json:"operation_id"`
	EID         string `json:"eid"`
	SMDS        string `json:"smds,omitempty"`
	IMEI        string `json:"imei,omitempty"`
}

// EUICCDiscoveryRequest adds the exact live insertion selected by Core.
type EUICCDiscoveryRequest struct {
	OperationID       string `json:"operation_id"`
	SessionGeneration string `json:"session_generation"`
	EID               string `json:"eid"`
	SMDS              string `json:"smds,omitempty"`
	IMEI              string `json:"imei,omitempty"`
}

type EUICCDiscoveryEntry struct {
	EventID          string `json:"event_id"`
	RSPServerAddress string `json:"rsp_server_address"`
}

type EUICCDiscoveryResponse struct {
	OperationID       string                `json:"operation_id"`
	SessionGeneration string                `json:"session_generation"`
	EID               string                `json:"eid"`
	SMDS              string                `json:"smds,omitempty"`
	Entries           []EUICCDiscoveryEntry `json:"entries,omitempty"`
	Failure           *RemoteError          `json:"failure,omitempty"`
}

type EUICCNotificationAction string

const (
	EUICCNotificationDeliver EUICCNotificationAction = "deliver"
	EUICCNotificationRemove  EUICCNotificationAction = "remove"
	EUICCNotificationArchive EUICCNotificationAction = "archive"
	EUICCNotificationReplay  EUICCNotificationAction = "replay"
)

// EUICCNotificationCommand is one manual inventory, one explicitly confirmed
// delivery, or the removal half of a delivery already acknowledged by the
// receiver. All mutations carry the complete expected card entry.
type EUICCNotificationCommand struct {
	Payload     []byte                  `json:"payload,omitempty"`
	OperationID string                  `json:"operation_id"`
	EID         string                  `json:"eid"`
	Action      EUICCNotificationAction `json:"action,omitempty"`
	Expected    *EUICCNotificationEntry `json:"expected,omitempty"`
}

// EUICCNotificationRequest adds the exact live insertion selected by Core.
type EUICCNotificationRequest struct {
	Payload           []byte                  `json:"payload,omitempty"`
	OperationID       string                  `json:"operation_id"`
	SessionGeneration string                  `json:"session_generation"`
	EID               string                  `json:"eid"`
	Action            EUICCNotificationAction `json:"action,omitempty"`
	Expected          *EUICCNotificationEntry `json:"expected,omitempty"`
}

type EUICCNotificationEntry struct {
	SequenceNumber int64  `json:"sequence_number"`
	Event          string `json:"event"`
	ICCID          string `json:"iccid,omitempty"`
	Address        string `json:"address"`
}

func (entry EUICCNotificationEntry) Validate() error {
	if entry.SequenceNumber < 0 || !validEUICCNotificationEvent(entry.Event) ||
		entry.Address == "" || !validSecretText(entry.Address, 512) ||
		(entry.ICCID != "" && !validCardID(entry.ICCID)) {
		return errors.New("invalid eUICC notification entry")
	}
	return nil
}

func validEUICCNotificationEvent(value string) bool {
	if value == "install" || value == "enable" || value == "disable" || value == "delete" || value == "rpm" {
		return true
	}
	number, err := strconv.Atoi(strings.TrimPrefix(value, "event-"))
	return err == nil && strings.HasPrefix(value, "event-") && number >= 8 && number < 255
}

type EUICCNotificationResponse struct {
	Payload           []byte                   `json:"payload,omitempty"`
	OperationID       string                   `json:"operation_id"`
	SessionGeneration string                   `json:"session_generation"`
	EID               string                   `json:"eid"`
	Entries           []EUICCNotificationEntry `json:"entries,omitempty"`
	Acknowledged      bool                     `json:"acknowledged,omitempty"`
	Removed           bool                     `json:"removed,omitempty"`
	Failure           *RemoteError             `json:"failure,omitempty"`
}

func (command EUICCProfileCommand) Validate() error {
	if !validIdentifier(command.OperationID) || !validEID(command.EID) ||
		!validEUICCProfileAction(command.Action) {
		return errors.New("invalid eUICC profile command identity or action")
	}
	if command.Action == EUICCProfileRefresh {
		if command.ICCID != "" || command.ExpectedState != "" || command.Nickname != "" || command.ExpectedNickname != "" {
			return errors.New("inventory refresh contains profile mutation fields")
		}
		return nil
	}
	if !validCardID(command.ICCID) {
		return errors.New("invalid profile ICCID")
	}
	if command.Action == EUICCProfileNickname {
		if command.ExpectedState != "" || !validProfileNickname(command.Nickname) ||
			!validProfileNickname(command.ExpectedNickname) {
			return errors.New("invalid eUICC profile nickname command")
		}
		return nil
	}
	if command.Nickname != "" || command.ExpectedNickname != "" {
		return errors.New("eUICC profile state command contains nickname fields")
	}
	want := EUICCProfileDisabled
	if command.Action == EUICCProfileDisable {
		want = EUICCProfileEnabled
	}
	if command.ExpectedState != want {
		return errors.New("eUICC profile command has an inconsistent expected state")
	}
	return nil
}

func (command EUICCProfileCommand) requestFor(sessionGeneration string) EUICCProfileRequest {
	return EUICCProfileRequest{
		OperationID: command.OperationID, SessionGeneration: sessionGeneration,
		EID: command.EID, ICCID: command.ICCID, Action: command.Action,
		ExpectedState: command.ExpectedState, Nickname: command.Nickname,
		ExpectedNickname: command.ExpectedNickname,
	}
}

func (request EUICCProfileRequest) Validate() error {
	command := EUICCProfileCommand{
		OperationID: request.OperationID, EID: request.EID, ICCID: request.ICCID,
		Action: request.Action, ExpectedState: request.ExpectedState,
		Nickname: request.Nickname, ExpectedNickname: request.ExpectedNickname,
	}
	if !validIdentifier(request.SessionGeneration) || command.Validate() != nil {
		return errors.New("invalid eUICC profile request")
	}
	return nil
}

func (response EUICCProfileResponse) ValidateFor(request EUICCProfileRequest) error {
	if response.Code != "" && (response.Outcome != EUICCProfileUncertain || response.Failure != nil || !validIdentifier(response.Code)) {
		return errors.New("invalid profile uncertainty code")
	}
	if response.OperationID != request.OperationID || response.SessionGeneration != request.SessionGeneration ||
		response.EID != request.EID || response.ICCID != request.ICCID || response.Action != request.Action {
		return errors.New("eUICC profile response identity does not match request")
	}
	if response.Inventory != nil && (request.Action != EUICCProfileRefresh || response.Failure != nil) {
		return errors.New("unexpected eUICC inventory")
	}
	if response.Failure != nil {
		if response.Failure.Validate() != nil || response.Outcome != "" || response.State != "" ||
			response.Nickname != "" || response.Changed {
			return errors.New("invalid failed eUICC profile response")
		}
		return nil
	}
	if request.Action == EUICCProfileRefresh {
		if response.Outcome != EUICCProfileRefreshed || response.Changed || response.State != "" || response.Nickname != "" || response.Inventory == nil || response.Inventory.EID != request.EID || !response.Inventory.ProfilesAvailable {
			return errors.New("invalid refreshed eUICC inventory")
		}
		return validateEUICC(response.Inventory)
	}
	if request.Action == EUICCProfileNickname {
		switch response.Outcome {
		case EUICCProfileAlreadyApplied:
			if response.State != "" || response.Nickname != request.Nickname || response.Changed {
				return errors.New("invalid already-applied eUICC profile nickname response")
			}
		case EUICCProfileRefreshPending:
			if response.State != "" || response.Nickname != "" || !response.Changed {
				return errors.New("invalid refresh-pending eUICC profile nickname response")
			}
		case EUICCProfileUncertain:
			if response.State != "" || response.Nickname != "" || response.Changed {
				return errors.New("invalid uncertain eUICC profile nickname response")
			}
		default:
			return errors.New("invalid eUICC profile nickname response outcome")
		}
		return nil
	}
	if response.Nickname != "" {
		return errors.New("eUICC profile state response contains nickname")
	}
	desired := EUICCProfileEnabled
	if request.Action == EUICCProfileDisable {
		desired = EUICCProfileDisabled
	}
	switch response.Outcome {
	case EUICCProfileAlreadyApplied:
		if request.Action == EUICCProfileDelete || response.State != desired || response.Changed {
			return errors.New("invalid already-applied eUICC profile response")
		}
	case EUICCProfileRefreshPending:
		if response.State != "" || !response.Changed {
			return errors.New("invalid refresh-pending eUICC profile response")
		}
	case EUICCProfileUncertain:
		if response.State != "" || response.Changed {
			return errors.New("invalid uncertain eUICC profile response")
		}
	default:
		return errors.New("invalid eUICC profile response outcome")
	}
	return nil
}

func (command EUICCDownloadCommand) Validate() error {
	if !validIdentifier(command.OperationID) || !validEID(command.EID) || !validEUICCDownloadAction(command.Action) {
		return errors.New("invalid eUICC download command identity or action")
	}
	if command.Action == EUICCDownloadStart {
		if !validActivationCode(command.ActivationCode) || (command.IMEI != "" && (len(command.IMEI) != 15 || !validCardID(command.IMEI))) ||
			!validSecretText(command.ConfirmationCode, 128) {
			return errors.New("invalid eUICC download start parameters")
		}
		return nil
	}
	if command.ActivationCode != "" || command.ConfirmationCode != "" || command.IMEI != "" {
		return errors.New("eUICC download status or cancel carries start parameters")
	}
	return nil
}

func (command EUICCDownloadCommand) requestFor(sessionGeneration string) EUICCDownloadRequest {
	return EUICCDownloadRequest{
		OperationID: command.OperationID, SessionGeneration: sessionGeneration, EID: command.EID,
		Action: command.Action, ActivationCode: command.ActivationCode,
		ConfirmationCode: command.ConfirmationCode, IMEI: command.IMEI,
	}
}

func (request EUICCDownloadRequest) Validate() error {
	command := EUICCDownloadCommand{
		OperationID: request.OperationID, EID: request.EID, Action: request.Action,
		ActivationCode: request.ActivationCode, ConfirmationCode: request.ConfirmationCode, IMEI: request.IMEI,
	}
	if !validIdentifier(request.SessionGeneration) || command.Validate() != nil {
		return errors.New("invalid eUICC download request")
	}
	return nil
}

func (response EUICCDownloadResponse) ValidateFor(request EUICCDownloadRequest) error {
	if response.OperationID != request.OperationID || response.SessionGeneration != request.SessionGeneration ||
		response.EID != request.EID || response.Action != request.Action {
		return errors.New("eUICC download response identity does not match request")
	}
	if response.Failure != nil {
		if response.Failure.Validate() != nil || response.Job != nil {
			return errors.New("invalid failed eUICC download response")
		}
		return nil
	}
	if response.Job == nil || response.Job.Validate() != nil {
		return errors.New("invalid eUICC download job response")
	}
	return nil
}

func (command EUICCDiscoveryCommand) Validate() error {
	if !validIdentifier(command.OperationID) || !validEID(command.EID) || !validSMDSAddress(command.SMDS) ||
		(command.IMEI != "" && (len(command.IMEI) != 15 || !validCardID(command.IMEI))) {
		return errors.New("invalid eUICC discovery command")
	}
	return nil
}

func (command EUICCDiscoveryCommand) requestFor(sessionGeneration string) EUICCDiscoveryRequest {
	return EUICCDiscoveryRequest{
		OperationID: command.OperationID, SessionGeneration: sessionGeneration,
		EID: command.EID, SMDS: command.SMDS, IMEI: command.IMEI,
	}
}

func (request EUICCDiscoveryRequest) Validate() error {
	command := EUICCDiscoveryCommand{
		OperationID: request.OperationID, EID: request.EID, SMDS: request.SMDS, IMEI: request.IMEI,
	}
	if !validIdentifier(request.SessionGeneration) || command.Validate() != nil {
		return errors.New("invalid eUICC discovery request")
	}
	return nil
}

func (response EUICCDiscoveryResponse) ValidateFor(request EUICCDiscoveryRequest) error {
	if response.OperationID != request.OperationID || response.SessionGeneration != request.SessionGeneration ||
		response.EID != request.EID {
		return errors.New("eUICC discovery response identity does not match request")
	}
	if response.Failure != nil {
		if response.Failure.Validate() != nil || response.SMDS != "" || len(response.Entries) != 0 {
			return errors.New("invalid failed eUICC discovery response")
		}
		return nil
	}
	if response.SMDS == "" || !validSMDSAddress(response.SMDS) || len(response.Entries) > 64 {
		return errors.New("invalid eUICC discovery response")
	}
	for _, entry := range response.Entries {
		if entry.EventID == "" || !validSecretText(entry.EventID, 512) ||
			entry.RSPServerAddress == "" || !validSMDSAddress(entry.RSPServerAddress) {
			return errors.New("invalid eUICC discovery entry")
		}
	}
	return nil
}

func (command EUICCNotificationCommand) Validate() error {
	if !validIdentifier(command.OperationID) || !validEID(command.EID) {
		return errors.New("invalid eUICC notification command")
	}
	if command.Action == "" {
		if command.Expected != nil || len(command.Payload) != 0 {
			return errors.New("eUICC notification inventory contains delivery fields")
		}
		return nil
	}
	if (command.Action != EUICCNotificationDeliver && command.Action != EUICCNotificationRemove && command.Action != EUICCNotificationArchive && command.Action != EUICCNotificationReplay) ||
		command.Expected == nil || command.Expected.Validate() != nil {
		return errors.New("invalid eUICC notification command")
	}
	if command.Action == EUICCNotificationReplay {
		if command.Expected.Event != "delete" || len(command.Payload) == 0 || len(command.Payload) > 65536 {
			return errors.New("invalid archived notification replay")
		}
	} else if len(command.Payload) != 0 {
		return errors.New("unexpected notification payload")
	}
	if command.Action == EUICCNotificationArchive && command.Expected.Event != "delete" {
		return errors.New("only deletion notifications are archived")
	}
	return nil
}

func (command EUICCNotificationCommand) requestFor(sessionGeneration string) EUICCNotificationRequest {
	return EUICCNotificationRequest{
		OperationID: command.OperationID, SessionGeneration: sessionGeneration, EID: command.EID,
		Action: command.Action, Expected: cloneEUICCNotificationEntry(command.Expected),
		Payload: append([]byte(nil), command.Payload...),
	}
}

func (request EUICCNotificationRequest) Validate() error {
	command := EUICCNotificationCommand{
		OperationID: request.OperationID, EID: request.EID, Action: request.Action,
		Expected: cloneEUICCNotificationEntry(request.Expected),
		Payload:  append([]byte(nil), request.Payload...),
	}
	if !validIdentifier(request.SessionGeneration) || command.Validate() != nil {
		return errors.New("invalid eUICC notification request")
	}
	return nil
}

func (response EUICCNotificationResponse) ValidateFor(request EUICCNotificationRequest) error {
	if response.OperationID != request.OperationID || response.SessionGeneration != request.SessionGeneration ||
		response.EID != request.EID {
		return errors.New("eUICC notification response identity does not match request")
	}
	if response.Failure != nil {
		invalidOutcome := response.Removed ||
			request.Action == EUICCNotificationRemove && response.Acknowledged ||
			request.Action == "" && (response.Acknowledged || response.Removed)
		if response.Failure.Validate() != nil || len(response.Payload) != 0 || len(response.Entries) != 0 || invalidOutcome {
			return errors.New("invalid failed eUICC notification response")
		}
		return nil
	}
	if request.Action == EUICCNotificationArchive {
		if len(response.Payload) == 0 || len(response.Payload) > 65536 || response.Acknowledged || response.Removed || len(response.Entries) != 0 {
			return errors.New("invalid notification archive response")
		}
		return nil
	}
	if len(response.Payload) != 0 {
		return errors.New("unexpected notification response payload")
	}
	if request.Action == EUICCNotificationReplay {
		if !response.Acknowledged || response.Removed || len(response.Entries) != 0 {
			return errors.New("invalid retained replay response")
		}
		return nil
	}
	if request.Action == EUICCNotificationDeliver {
		if len(response.Entries) != 0 || !response.Acknowledged || !response.Removed {
			return errors.New("invalid successful eUICC notification delivery response")
		}
		return nil
	}
	if request.Action == EUICCNotificationRemove {
		if len(response.Entries) != 0 || response.Acknowledged || !response.Removed {
			return errors.New("invalid successful eUICC notification removal response")
		}
		return nil
	}
	if response.Acknowledged || response.Removed {
		return errors.New("eUICC notification inventory contains delivery outcome")
	}
	if len(response.Entries) > 128 {
		return errors.New("invalid eUICC notification response")
	}
	seen := make(map[int64]struct{}, len(response.Entries))
	for _, entry := range response.Entries {
		if entry.Validate() != nil {
			return errors.New("invalid eUICC notification entry")
		}
		if _, duplicate := seen[entry.SequenceNumber]; duplicate {
			return errors.New("duplicate eUICC notification sequence number")
		}
		seen[entry.SequenceNumber] = struct{}{}
	}
	return nil
}

func cloneEUICCNotificationEntry(source *EUICCNotificationEntry) *EUICCNotificationEntry {
	if source == nil {
		return nil
	}
	copy := *source
	return &copy
}

func (job EUICCDownloadJob) Validate() error {
	if !validEUICCDownloadState(job.State) || !validEUICCDownloadStage(job.Stage) ||
		job.StartedAt.IsZero() || job.UpdatedAt.Before(job.StartedAt) ||
		(job.Code != "" && !validIdentifier(job.Code)) {
		return errors.New("invalid eUICC download job state")
	}
	switch job.State {
	case EUICCDownloadQueued:
		if job.Stage != EUICCDownloadStageQueued || job.Code != "" {
			return errors.New("queued eUICC download has inconsistent stage or code")
		}
	case EUICCDownloadRunning:
		if job.Stage != EUICCDownloadStageAuthenticateClient && job.Stage != EUICCDownloadStageAuthenticateServer &&
			job.Stage != EUICCDownloadStageInstall || job.Code != "" {
			return errors.New("running eUICC download has inconsistent stage or code")
		}
	case EUICCDownloadCancelling:
		if job.Stage == EUICCDownloadStageCompleted || job.Code != "cancel_requested" {
			return errors.New("cancelling eUICC download has inconsistent stage or code")
		}
	case EUICCDownloadCompleted:
		if job.Stage != EUICCDownloadStageCompleted || job.Code != "" {
			return errors.New("completed eUICC download has inconsistent stage or code")
		}
	case EUICCDownloadFailed, EUICCDownloadCanceled:
		if job.Stage == EUICCDownloadStageCompleted || job.Code == "" {
			return errors.New("terminal eUICC download has inconsistent stage or code")
		}
	case EUICCDownloadUncertain:
		if job.Code == "" {
			return errors.New("uncertain eUICC download is missing its reason")
		}
	}
	if job.Metadata != nil && ((!validCardID(job.Metadata.ICCID) && job.Metadata.ICCID != "") ||
		!validDisplayText(job.Metadata.ServiceProviderName, 256) || !validDisplayText(job.Metadata.ProfileName, 256)) {
		return errors.New("invalid eUICC download metadata")
	}
	return nil
}
