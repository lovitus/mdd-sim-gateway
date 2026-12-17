package agentsim

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"sort"
	"sync"
	"time"

	"github.com/lovitus/mdd-sim-gateway/go-runtime/agentlink"
)

const maxRetainedTerminalDownloads = 64

type downloadJob struct {
	mu                sync.RWMutex
	sessionGeneration string
	eid               string
	requestSHA256     string
	status            agentlink.EUICCDownloadJob
	cancel            context.CancelFunc
}

func (job *downloadJob) snapshot() agentlink.EUICCDownloadJob {
	job.mu.RLock()
	defer job.mu.RUnlock()
	return cloneDownloadJob(job.status)
}

func (job *downloadJob) update(update func(*agentlink.EUICCDownloadJob)) agentlink.EUICCDownloadJob {
	job.mu.Lock()
	defer job.mu.Unlock()
	update(&job.status)
	return cloneDownloadJob(job.status)
}

func (manager *Manager) ExecuteEUICCDownload(ctx context.Context,
	request agentlink.EUICCDownloadRequest) agentlink.EUICCDownloadResponse {
	return manager.ExecuteEUICCDownloadWithProxy(ctx, request, nil)
}

func (manager *Manager) ExecuteEUICCDownloadWithProxy(_ context.Context,
	request agentlink.EUICCDownloadRequest, proxyCfg *ProxySOCKS5) agentlink.EUICCDownloadResponse {
	result := agentlink.EUICCDownloadResponse{
		OperationID: request.OperationID, SessionGeneration: request.SessionGeneration,
		EID: request.EID, Action: request.Action,
	}
	if err := request.Validate(); err != nil {
		result.Failure = failure("rejected", "invalid_euicc_download_request", false)
		return result
	}
	manager.mu.RLock()
	current := manager.sessions[request.SessionGeneration]
	manager.mu.RUnlock()
	if current == nil || !current.active.Load() {
		result.Failure = failure("not_ready", "card_session_replaced", true)
		return result
	}
	target, unique := findSecureElement(current.secureElements, request.EID)
	if !unique || target.fact == nil || !target.fact.ProfileDownload {
		result.Failure = failure("conflict", "euicc_identity_mismatch", false)
		return result
	}
	switch request.Action {
	case agentlink.EUICCDownloadStart:
		return manager.startEUICCDownload(current, request, proxyCfg, result)
	case agentlink.EUICCDownloadStatus:
		return manager.statusEUICCDownload(request, result)
	case agentlink.EUICCDownloadCancel:
		return manager.cancelEUICCDownload(request, result)
	default:
		result.Failure = failure("rejected", "invalid_euicc_download_request", false)
		return result
	}
}

func (manager *Manager) startEUICCDownload(current *session, request agentlink.EUICCDownloadRequest,
	proxyCfg *ProxySOCKS5, result agentlink.EUICCDownloadResponse) agentlink.EUICCDownloadResponse {
	digest := downloadRequestDigest(request)
	now := time.Now().UTC()
	manager.downloadMu.Lock()
	defer manager.downloadMu.Unlock()
	if prior := manager.downloads[request.OperationID]; prior != nil {
		if prior.requestSHA256 != "" && prior.requestSHA256 != digest {
			result.Failure = failure("conflict", "euicc_download_operation_conflict", false)
			return result
		}
		job := prior.snapshot()
		result.Job = &job
		return result
	}
	for _, active := range manager.downloads {
		status := active.snapshot()
		if (active.sessionGeneration == request.SessionGeneration || active.eid == request.EID) && downloadUnresolved(status.State) {
			if status.State == agentlink.EUICCDownloadUncertain {
				result.Failure = failure("conflict", "euicc_download_uncertain_pending", false)
				return result
			}
			result.Failure = failure("conflict", "euicc_download_already_running", true)
			return result
		}
	}
	if manager.downloadStore != nil {
		initial := agentlink.EUICCDownloadJob{
			State: agentlink.EUICCDownloadQueued, Stage: agentlink.EUICCDownloadStageQueued,
			StartedAt: now, UpdatedAt: now,
		}
		record, created, err := manager.downloadStore.Begin(DownloadRecord{
			OperationID: request.OperationID, EID: request.EID, Job: initial,
		})
		if err != nil {
			if errors.Is(err, ErrDownloadConflict) {
				result.Failure = failure("conflict", "euicc_download_operation_conflict", false)
			} else if errors.Is(err, ErrDownloadUnresolved) {
				result.Failure = failure("conflict", "euicc_download_uncertain_pending", false)
			} else {
				result.Failure = failure("failed", "euicc_download_state_unavailable", false)
			}
			return result
		}
		if !created {
			clonedJob := cloneDownloadJob(record.Job)
			manager.recordLatestDownloadLocked(request.EID, request.OperationID, clonedJob)
			if !downloadTerminal(clonedJob.State) {
				prior := &downloadJob{
					sessionGeneration: request.SessionGeneration, eid: request.EID,
					status: clonedJob,
				}
				manager.downloads[request.OperationID] = prior
				snapshot := prior.snapshot()
				result.Job = &snapshot
				return result
			}
			result.Job = &clonedJob
			return result
		}
	}
	jobContext, cancel := context.WithTimeout(current.ctx, manager.downloadTimeout)
	job := &downloadJob{
		sessionGeneration: request.SessionGeneration, eid: request.EID, requestSHA256: digest, cancel: cancel,
		status: agentlink.EUICCDownloadJob{
			State: agentlink.EUICCDownloadQueued, Stage: agentlink.EUICCDownloadStageQueued,
			StartedAt: now, UpdatedAt: now,
		},
	}
	manager.downloads[request.OperationID] = job
	jobSnapshot := job.snapshot()
	manager.recordLatestDownloadLocked(request.EID, request.OperationID, jobSnapshot)
	result.Job = &jobSnapshot
	if manager.activeDownloadOps == nil {
		manager.activeDownloadOps = make(map[string]int)
	}
	manager.activeDownloadOps[request.OperationID]++
	manager.activeDownloadWorkers.Add(1)
	go manager.runEUICCDownload(jobContext, current, request, proxyCfg, job)
	return result
}

// QueryEUICCDownloadStatus performs a read-only download status lookup bound
// to (operationID, eid) without requiring the original PC/SC SessionGeneration
// to remain active (e.g. after successful installation triggers a card refresh).
func (manager *Manager) QueryEUICCDownloadStatus(operationID, eid, sessionGeneration string) agentlink.EUICCDownloadResponse {
	result := agentlink.EUICCDownloadResponse{
		OperationID:       operationID,
		SessionGeneration: sessionGeneration,
		EID:               eid,
		Action:            agentlink.EUICCDownloadStatus,
	}
	req := agentlink.EUICCDownloadRequest{
		OperationID:       operationID,
		SessionGeneration: sessionGeneration,
		EID:               eid,
		Action:            agentlink.EUICCDownloadStatus,
	}
	if req.SessionGeneration == "" {
		req.SessionGeneration = "post-refresh"
	}
	if err := req.Validate(); err != nil {
		result.Failure = failure("rejected", "invalid_euicc_download_request", false)
		return result
	}
	resp := manager.statusEUICCDownload(req, result)
	if resp.Job != nil {
		return resp
	}
	manager.downloadMu.Lock()
	latest, ok := manager.latestDownloads[eid]
	manager.downloadMu.Unlock()
	if ok && latest.OperationID == operationID {
		job := cloneDownloadJob(latest.Job)
		result.Failure = nil
		result.Job = &job
		return result
	}
	return resp
}

// CancelEUICCDownloadByOperation cancels an active download bound to
// (operationID, eid) without requiring the original PC/SC SessionGeneration to
// remain active (e.g. if card refresh already replaced SessionGeneration) (H7).
func (manager *Manager) CancelEUICCDownloadByOperation(operationID, eid, sessionGeneration string) agentlink.EUICCDownloadResponse {
	result := agentlink.EUICCDownloadResponse{
		OperationID:       operationID,
		SessionGeneration: sessionGeneration,
		EID:               eid,
		Action:            agentlink.EUICCDownloadCancel,
	}
	req := agentlink.EUICCDownloadRequest{
		OperationID:       operationID,
		SessionGeneration: sessionGeneration,
		EID:               eid,
		Action:            agentlink.EUICCDownloadCancel,
	}
	if req.SessionGeneration == "" {
		req.SessionGeneration = "post-refresh"
	}
	if err := req.Validate(); err != nil {
		result.Failure = failure("rejected", "invalid_euicc_download_request", false)
		return result
	}
	return manager.cancelEUICCDownload(req, result)
}

func (manager *Manager) statusEUICCDownload(request agentlink.EUICCDownloadRequest,
	result agentlink.EUICCDownloadResponse) agentlink.EUICCDownloadResponse {
	manager.downloadMu.Lock()
	job := manager.downloads[request.OperationID]
	manager.downloadMu.Unlock()
	if job != nil {
		if job.eid != request.EID {
			result.Failure = failure("conflict", "euicc_download_not_found", false)
			return result
		}
		status := job.snapshot()
		result.Job = &status
		return result
	}
	if manager.downloadStore == nil {
		result.Failure = failure("conflict", "euicc_download_not_found", false)
		return result
	}
	record, found, err := manager.downloadStore.Get(request.OperationID)
	if err != nil {
		result.Failure = failure("failed", "euicc_download_state_unavailable", false)
		return result
	}
	if !found || record.EID != request.EID {
		result.Failure = failure("conflict", "euicc_download_not_found", false)
		return result
	}
	status := cloneDownloadJob(record.Job)
	result.Job = &status
	return result
}

func (manager *Manager) cancelEUICCDownload(request agentlink.EUICCDownloadRequest,
	result agentlink.EUICCDownloadResponse) agentlink.EUICCDownloadResponse {
	manager.downloadMu.Lock()
	job := manager.downloads[request.OperationID]
	manager.downloadMu.Unlock()
	if job == nil {
		return manager.statusEUICCDownload(request, result)
	}
	if job.eid != request.EID {
		result.Failure = failure("conflict", "euicc_download_not_found", false)
		return result
	}
	status := job.update(func(status *agentlink.EUICCDownloadJob) {
		if downloadTerminal(status.State) {
			return
		}
		status.State = agentlink.EUICCDownloadCancelling
		status.Code = "cancel_requested"
		status.UpdatedAt = time.Now().UTC()
	})
	if !downloadTerminal(status.State) && job.cancel != nil {
		job.cancel()
	}
	manager.updateLatestDownload(job.eid, request.OperationID, status)
	result.Job = &status
	return result
}

// SetDownloadExecutorForTest overrides the SM-DP+ download execution hook in tests.
func (manager *Manager) SetDownloadExecutorForTest(fn func(context.Context, Card, agentlink.EUICCDownloadRequest, []byte, *ProxySOCKS5, func(agentlink.EUICCDownloadStage), func(*agentlink.EUICCDownloadMetadata)) error) {
	if manager == nil {
		return
	}
	manager.downloadMu.Lock()
	manager.downloadExecHook = fn
	manager.downloadMu.Unlock()
}

// SetBeforeDownloadStoreMarkForTest registers a hook invoked right before
// DownloadStore.Mark persists a terminal download outcome in tests (B5).
func (manager *Manager) SetBeforeDownloadStoreMarkForTest(fn func(string, agentlink.EUICCDownloadJob)) {
	if manager == nil {
		return
	}
	manager.downloadMu.Lock()
	manager.beforeMarkHook = fn
	manager.downloadMu.Unlock()
}

func (manager *Manager) runEUICCDownload(ctx context.Context, current *session,
	request agentlink.EUICCDownloadRequest, proxyCfg *ProxySOCKS5, job *downloadJob) {
	defer func() {
		manager.downloadMu.Lock()
		if manager.activeDownloadOps[request.OperationID] <= 1 {
			delete(manager.activeDownloadOps, request.OperationID)
		} else {
			manager.activeDownloadOps[request.OperationID]--
		}
		manager.downloadMu.Unlock()
		manager.activeDownloadWorkers.Add(-1)
	}()
	defer job.cancel()
	current.operation.Lock()
	defer current.operation.Unlock()
	if err := ctx.Err(); err != nil {
		state, code := agentlink.EUICCDownloadCanceled, "download_canceled"
		if errors.Is(err, context.DeadlineExceeded) {
			state, code = agentlink.EUICCDownloadFailed, "download_timeout"
		}
		manager.finishDownload(request, job, state, agentlink.EUICCDownloadStageQueued, code, nil)
		return
	}
	if !current.active.Load() {
		manager.finishDownload(request, job, agentlink.EUICCDownloadFailed,
			agentlink.EUICCDownloadStageQueued, "card_session_replaced", nil)
		return
	}
	target, unique := findSecureElement(current.secureElements, request.EID)
	if !unique {
		manager.finishDownload(request, job, agentlink.EUICCDownloadFailed,
			agentlink.EUICCDownloadStageQueued, "euicc_identity_changed", nil)
		return
	}
	// Run pre-download identity verification inside a short WinSCard transaction
	// and release it before SM-DP+ HTTPS network I/O begins (Windows resets cards
	// held in an idle SCardBeginTransaction for >5s).
	if err := current.card.BeginTransaction(); err != nil {
		manager.finishDownload(request, job, agentlink.EUICCDownloadFailed,
			agentlink.EUICCDownloadStageQueued, "pcsc_transaction_failed", nil)
		return
	}
	opCtx := withChannelCloseFail(ctx, func() { current.invalidateLocked(true) })
	live, inspectErr := inspectEUICCWithAID(opCtx, current.card, target.aid)
	preEndErr := current.card.EndTransaction()
	if preEndErr != nil {
		current.invalidateLocked(true)
		manager.finishDownload(request, job, agentlink.EUICCDownloadFailed,
			agentlink.EUICCDownloadStageQueued, "pcsc_transaction_release_failed", nil)
		return
	}
	if inspectErr != nil || live == nil || live.EID != request.EID || !live.ProfileDownload {
		if contextErr := ctx.Err(); contextErr != nil {
			state, code := agentlink.EUICCDownloadCanceled, "download_canceled"
			if errors.Is(contextErr, context.DeadlineExceeded) {
				state, code = agentlink.EUICCDownloadFailed, "download_timeout"
			}
			manager.finishDownload(request, job, state, agentlink.EUICCDownloadStageQueued, code, nil)
			return
		}
		manager.finishDownload(request, job, agentlink.EUICCDownloadFailed,
			agentlink.EUICCDownloadStageQueued, "euicc_identity_changed", nil)
		return
	}
	stage := agentlink.EUICCDownloadStageAuthenticateClient
	runningStatus := job.update(func(status *agentlink.EUICCDownloadJob) {
		status.State, status.Stage, status.Code = agentlink.EUICCDownloadRunning, stage, ""
		status.UpdatedAt = time.Now().UTC()
	})
	manager.updateLatestDownload(request.EID, request.OperationID, runningStatus)
	onProgress := func(next agentlink.EUICCDownloadStage) {
		stage = next
		progressStatus := job.update(func(status *agentlink.EUICCDownloadJob) {
			status.State, status.Stage, status.Code = agentlink.EUICCDownloadRunning, next, ""
			status.UpdatedAt = time.Now().UTC()
		})
		manager.updateLatestDownload(request.EID, request.OperationID, progressStatus)
	}
	onMetadata := func(metadata *agentlink.EUICCDownloadMetadata) {
		metaStatus := job.update(func(status *agentlink.EUICCDownloadJob) {
			status.Metadata = metadata
			status.UpdatedAt = time.Now().UTC()
		})
		manager.updateLatestDownload(request.EID, request.OperationID, metaStatus)
	}
	manager.downloadMu.Lock()
	execHook := manager.downloadExecHook
	manager.downloadMu.Unlock()
	var err error
	if execHook != nil {
		err = execHook(opCtx, current.card, request, target.aid, proxyCfg, onProgress, onMetadata)
	} else if proxyCfg != nil {
		err = downloadEUICCProfileWithOptions(opCtx, current.card, request, target.aid, proxyCfg, func() {
			current.invalidateLocked(true)
		}, onProgress, onMetadata)
	} else {
		err = manager.downloadProfile(opCtx, current.card, request, target.aid, onProgress, onMetadata)
	}
	if err == nil {
		// B5: Invalidate the pre-install card session synchronously BEFORE
		// marking durable completion so no call lease can ever admit against the
		// old session generation during/after download completion.
		current.invalidateLocked(false)
		manager.finishDownload(request, job, agentlink.EUICCDownloadCompleted,
			agentlink.EUICCDownloadStageCompleted, "", job.snapshot().Metadata)
		return
	}
	if stage == agentlink.EUICCDownloadStageInstall {
		current.invalidateLocked(true)
		manager.finishDownload(request, job, agentlink.EUICCDownloadUncertain, stage,
			"euicc_download_install_uncertain", job.snapshot().Metadata)
		return
	}
	state, code := agentlink.EUICCDownloadFailed, downloadErrorCode(err)
	if errors.Is(ctx.Err(), context.Canceled) {
		state, code = agentlink.EUICCDownloadCanceled, "download_canceled"
	} else if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		code = "download_timeout"
	}
	manager.finishDownload(request, job, state, stage, code, job.snapshot().Metadata)
}

func (manager *Manager) finishDownload(request agentlink.EUICCDownloadRequest, job *downloadJob,
	state agentlink.EUICCDownloadState, stage agentlink.EUICCDownloadStage, code string,
	metadata *agentlink.EUICCDownloadMetadata) {
	// B5: Build candidate terminal status WITHOUT publishing it onto in-memory
	// job until DownloadStore.Mark commits durably to Bolt, so maintenance
	// pruning never releases the fence before durable completion is persisted.
	candidate := job.snapshot()
	candidate.State, candidate.Stage, candidate.Code = state, stage, code
	candidate.Metadata = metadata
	candidate.UpdatedAt = time.Now().UTC()
	if manager.downloadStore != nil {
		manager.downloadMu.Lock()
		hook := manager.beforeMarkHook
		manager.downloadMu.Unlock()
		if hook != nil {
			hook(request.OperationID, cloneDownloadJob(candidate))
		}
		if _, err := manager.downloadStore.Mark(request.OperationID, candidate); err != nil {
			uncertainStatus := job.update(func(status *agentlink.EUICCDownloadJob) {
				status.State = agentlink.EUICCDownloadUncertain
				status.Code = "euicc_download_state_unavailable"
				status.UpdatedAt = time.Now().UTC()
			})
			manager.updateLatestDownload(request.EID, request.OperationID, uncertainStatus)
			return
		}
		manager.downloadMu.Lock()
		status := job.update(func(status *agentlink.EUICCDownloadJob) {
			*status = cloneDownloadJob(candidate)
		})
		manager.recordLatestDownloadLocked(request.EID, request.OperationID, status)
		if downloadTerminal(status.State) {
			delete(manager.downloads, request.OperationID)
		}
		manager.downloadMu.Unlock()
		return
	}
	manager.downloadMu.Lock()
	status := job.update(func(status *agentlink.EUICCDownloadJob) {
		*status = cloneDownloadJob(candidate)
	})
	manager.recordLatestDownloadLocked(request.EID, request.OperationID, status)
	if downloadTerminal(status.State) {
		manager.pruneTerminalDownloadsLocked(maxRetainedTerminalDownloads)
	}
	manager.downloadMu.Unlock()
}

func (manager *Manager) updateLatestDownload(eid, operationID string, status agentlink.EUICCDownloadJob) {
	manager.downloadMu.Lock()
	manager.recordLatestDownloadLocked(eid, operationID, status)
	manager.downloadMu.Unlock()
}

func (manager *Manager) recordLatestDownloadLocked(eid, operationID string, status agentlink.EUICCDownloadJob) {
	if eid == "" || operationID == "" {
		return
	}
	if manager.latestDownloads == nil {
		manager.latestDownloads = make(map[string]agentlink.EUICCDownloadFact)
	}
	current, exists := manager.latestDownloads[eid]
	if !exists || current.OperationID == operationID || !status.StartedAt.Before(current.Job.StartedAt) {
		manager.latestDownloads[eid] = agentlink.EUICCDownloadFact{
			OperationID: operationID,
			Job:         cloneDownloadJob(status),
		}
	}
}

func (manager *Manager) snapshotLatestDownloadsByEID() map[string]agentlink.EUICCDownloadFact {
	manager.downloadMu.Lock()
	defer manager.downloadMu.Unlock()
	byEID := make(map[string]agentlink.EUICCDownloadFact, len(manager.latestDownloads))
	for eid, fact := range manager.latestDownloads {
		byEID[eid] = *cloneEUICCDownloadFact(&fact)
	}
	for operationID, job := range manager.downloads {
		status := job.snapshot()
		if downloadTerminal(status.State) {
			if existing, ok := byEID[job.eid]; !ok || existing.OperationID == operationID || status.StartedAt.After(existing.Job.StartedAt) {
				byEID[job.eid] = agentlink.EUICCDownloadFact{OperationID: operationID, Job: status}
			}
			continue
		}
		if existing, ok := byEID[job.eid]; !ok || existing.OperationID == operationID || !status.StartedAt.Before(existing.Job.StartedAt) {
			byEID[job.eid] = agentlink.EUICCDownloadFact{OperationID: operationID, Job: status}
		}
	}
	return byEID
}

func (manager *Manager) pruneTerminalDownloadsLocked(limit int) {
	type terminalEntry struct {
		operationID string
		updatedAt   time.Time
		startedAt   time.Time
	}
	var terminal []terminalEntry
	for operationID, job := range manager.downloads {
		status := job.snapshot()
		if !downloadUnresolved(status.State) {
			terminal = append(terminal, terminalEntry{
				operationID: operationID,
				updatedAt:   status.UpdatedAt,
				startedAt:   status.StartedAt,
			})
		}
	}
	if len(terminal) <= limit {
		return
	}
	sort.Slice(terminal, func(i, j int) bool {
		if !terminal[i].updatedAt.Equal(terminal[j].updatedAt) {
			return terminal[i].updatedAt.Before(terminal[j].updatedAt)
		}
		if !terminal[i].startedAt.Equal(terminal[j].startedAt) {
			return terminal[i].startedAt.Before(terminal[j].startedAt)
		}
		return terminal[i].operationID < terminal[j].operationID
	})
	excess := len(terminal) - limit
	for i := 0; i < excess; i++ {
		delete(manager.downloads, terminal[i].operationID)
	}
}

func downloadRequestDigest(request agentlink.EUICCDownloadRequest) string {
	hash := sha256.New()
	for _, value := range []string{request.EID, request.ActivationCode, request.ConfirmationCode, request.IMEI} {
		var length [8]byte
		binary.BigEndian.PutUint64(length[:], uint64(len(value)))
		_, _ = hash.Write(length[:])
		_, _ = hash.Write([]byte(value))
	}
	return hex.EncodeToString(hash.Sum(nil))
}

func downloadUnresolved(state agentlink.EUICCDownloadState) bool {
	switch state {
	case agentlink.EUICCDownloadCompleted, agentlink.EUICCDownloadFailed, agentlink.EUICCDownloadCanceled:
		return false
	default:
		return true
	}
}

func downloadTerminal(state agentlink.EUICCDownloadState) bool {
	switch state {
	case agentlink.EUICCDownloadCompleted, agentlink.EUICCDownloadFailed,
		agentlink.EUICCDownloadCanceled, agentlink.EUICCDownloadUncertain:
		return true
	default:
		return false
	}
}
