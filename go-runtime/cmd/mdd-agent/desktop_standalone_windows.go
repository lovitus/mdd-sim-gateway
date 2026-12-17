//go:build gui && windows

package main

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/lovitus/mdd-sim-gateway/go-runtime/agentlink"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/buildidentity"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/agentreader"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/agentsim"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/pcscmonitor"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/recovery"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/redactedlog"
	"golang.org/x/sys/windows"
)

const standaloneServiceSession = "standalone-local-only"

// standaloneInProcessLocalOpsClient owns an in-process PC/SC agentsim.Manager
// exclusively when no Windows SCM mdd-agent service is installed (genuine
// Local-Only mode). It acquires the machine-wide Global\MDDAgentLocalSimOwner
// mutex before opening WinSCard so neither another session nor service startup
// can race on the same smart card, enforces exclusive-only WinSCard handles,
// and reuses the same unified admission and ESIM_FINAL coordinator as the service.
type standaloneInProcessLocalOpsClient struct {
	mu            sync.Mutex
	mutexHandle   windows.Handle
	closeHandleFn func(windows.Handle) error
	mgr           *agentsim.Manager
	dlStore       *agentsim.DownloadStore
	coord         *localReaderCoordinator
	rescanner     *rescanMonitorFactory
	caller        localManagementCaller
	cancel        context.CancelFunc
	workerDone    chan error
	closeOnce     sync.Once
	shutdownDone  chan struct{}
	closed        bool
	obsMu         sync.RWMutex
	lastObserved  []agentreader.Reader
}

func acquireStandaloneSimMutex() (windows.Handle, error) {
	return acquireMachineWideSimOwnerMutex()
}

func newStandaloneInProcessLocalOpsClient(parentCtx context.Context) (*standaloneInProcessLocalOpsClient, error) {
	if _, svcErr := installedManagementService(); svcErr == nil {
		return nil, errors.New("检测到已安装的 MDD Agent Windows 服务，禁止直接绕过服务访问读卡器")
	} else if !errors.Is(svcErr, windows.ERROR_SERVICE_DOES_NOT_EXIST) {
		return nil, fmt.Errorf("无法确认 Windows 服务状态：%w", svcErr)
	}

	baseDir, err := os.UserConfigDir()
	if err != nil || strings.TrimSpace(baseDir) == "" {
		return nil, fmt.Errorf("无法确定用户配置目录：%w", err)
	}
	stateDir := filepath.Join(baseDir, "MDD", "standalone-state")
	return newStandaloneClientWithDeps(
		parentCtx,
		stateDir,
		pcscmonitor.Factory{},
		agentsim.ExclusivePCSCConnector{},
		acquireStandaloneSimMutex,
	)
}

func newStandaloneClientWithDeps(
	parentCtx context.Context,
	stateDir string,
	monitorFactory agentreader.MonitorFactory,
	connector agentsim.Connector,
	acquireMutex func() (windows.Handle, error),
) (*standaloneInProcessLocalOpsClient, error) {
	var h windows.Handle
	if acquireMutex != nil {
		var err error
		h, err = acquireMutex()
		if err != nil {
			return nil, err
		}
	}
	releaseMutex := func() {
		if h != 0 {
			_ = windows.CloseHandle(h)
			h = 0
		}
	}

	if err := os.MkdirAll(stateDir, 0o700); err != nil {
		releaseMutex()
		return nil, fmt.Errorf("创建独立本机状态目录失败：%w", err)
	}

	dlStore, err := agentsim.OpenDownloadStore(filepath.Join(stateDir, "euicc-downloads.db"), time.Second)
	if err != nil {
		releaseMutex()
		return nil, fmt.Errorf("打开本机 eUICC 下载状态库失败：%w", err)
	}

	rescanner := newRescanMonitorFactory(monitorFactory)
	coord := newLocalReaderCoordinator(stateDir, false, "", rescanner)
	mgr, err := agentsim.NewManagerWithDownloadStore(connector, nil, dlStore)
	if err != nil {
		_ = dlStore.Close()
		releaseMutex()
		return nil, fmt.Errorf("初始化本机 SIM 会话管理器失败：%w", err)
	}
	mgr.SetExclusiveReaderPolicy(func(string) bool { return true })
	coord.handoffMu.Lock()
	coord.standalone = mgr
	coord.handoffMu.Unlock()

	if parentCtx == nil {
		parentCtx = context.Background()
	}
	ctx, cancel := context.WithCancel(parentCtx)
	readyCh := make(chan struct{})
	var readyOnce sync.Once
	readyFn := func() {
		readyOnce.Do(func() {
			close(readyCh)
		})
	}
	workerDone := make(chan error, 1)
	client := &standaloneInProcessLocalOpsClient{
		mutexHandle:   h,
		closeHandleFn: windows.CloseHandle,
		mgr:           mgr,
		dlStore:       dlStore,
		coord:         coord,
		rescanner:     rescanner,
		caller: localManagementCaller{
			UserSID:             "standalone",
			IsElevatedAdmin:     true,
			ConnectionAuthority: true,
			HardwareControl:     true,
			GrantRevision:       "standalone",
			ServiceSession:      standaloneServiceSession,
		},
		cancel:       cancel,
		workerDone:   workerDone,
		shutdownDone: make(chan struct{}),
	}
	worker := agentreader.Worker{
		Monitors:     rescanner,
		Sessions:     mgr,
		ScanInterval: 2 * time.Second,
		Recovery:     recovery.Policy{Base: time.Second, Cap: 30 * time.Second},
		Observed: func(obs agentreader.Observation) {
			client.obsMu.Lock()
			client.lastObserved = append([]agentreader.Reader(nil), obs.Readers...)
			client.obsMu.Unlock()
		},
	}
	go func() {
		workerDone <- worker.Run(ctx, readyFn)
	}()

	// Wait boundedly for initial PC/SC monitor scan readiness (B1) or early worker
	// startup error so standalone mode never panics on nil callback or returns a
	// failed worker silently.
	timer := time.NewTimer(5 * time.Second)
	defer timer.Stop()
	select {
	case <-readyCh:
	case runErr := <-workerDone:
		cancel()
		_ = dlStore.Close()
		releaseMutex()
		if runErr == nil {
			runErr = errors.New("standalone reader worker exited prematurely")
		}
		return nil, fmt.Errorf("启动本机读卡器监视器失败：%w", runErr)
	case <-parentCtx.Done():
		client.Close()
		return nil, parentCtx.Err()
	case <-timer.C:
		// If Windows Smart Card service is transiently unavailable, keep worker
		// running in background recovery rather than blocking offline startup.
	}

	return client, nil
}

func (c *standaloneInProcessLocalOpsClient) Close() {
	if c == nil {
		return
	}
	c.closeOnce.Do(func() {
		defer func() {
			if c.shutdownDone != nil {
				close(c.shutdownDone)
			}
		}()
		c.mu.Lock()
		c.closed = true
		cancel := c.cancel
		workerDone := c.workerDone
		mgr := c.mgr
		coord := c.coord
		dlStore := c.dlStore
		h := c.mutexHandle
		c.mutexHandle = 0
		closeFn := c.closeHandleFn
		if closeFn == nil {
			closeFn = windows.CloseHandle
		}
		c.mu.Unlock()

		if cancel != nil {
			cancel()
		}
		// H13: Synchronously wait for the PC/SC worker AND all live in-process
		// sessions/downloads to exit (without blocking on already-persisted
		// uncertain download records) BEFORE closing owner-managed proxy bridges,
		// closing Bolt, or releasing Global\MDDAgentLocalSimOwner!
		if workerDone != nil {
			<-workerDone
		}
		if mgr != nil {
			_ = mgr.WaitLiveWork(context.Background())
		}
		if coord != nil {
			coord.CloseAllDownloadBridges()
		}
		if dlStore != nil {
			_ = dlStore.Close()
		}
		if h != 0 {
			_ = closeFn(h)
		}
	})
	if c.shutdownDone != nil {
		<-c.shutdownDone
	}
}

func (c *standaloneInProcessLocalOpsClient) LocalStatus(_ context.Context) (localStatusResponse, error) {
	topo := agentlink.TopologySnapshot{
		ReaderCondition: agentlink.ReaderReady,
		ModemCondition:  agentlink.ModemDisabled,
	}
	byName := make(map[string]agentlink.ReaderFact)
	order := make([]string, 0)
	c.obsMu.RLock()
	observed := append([]agentreader.Reader(nil), c.lastObserved...)
	c.obsMu.RUnlock()
	for _, r := range observed {
		byName[r.Name] = agentlink.ReaderFact{
			ReaderName:        r.Name,
			CardPresent:       r.CardPresent,
			SessionGeneration: r.SessionGeneration,
		}
		order = append(order, r.Name)
	}
	if c.mgr != nil {
		for _, sess := range c.mgr.Sessions() {
			fact, existed := byName[sess.ReaderName]
			if !existed {
				order = append(order, sess.ReaderName)
			}
			fact.ReaderName = sess.ReaderName
			fact.CardPresent = true
			fact.SessionGeneration = sess.SessionGeneration
			fact.CardID = sess.CardID
			fact.SIM = sess.SIM
			fact.EUICC = sess.EUICC
			fact.SecureElements = sess.SecureElements
			if sess.CardID != "" {
				fact.IdentityState = agentlink.CardIdentified
			}
			byName[sess.ReaderName] = fact
		}
	}
	for _, name := range order {
		topo.Readers = append(topo.Readers, byName[name])
	}
	readers := buildLocalReaders(topo)
	if c.coord != nil {
		readers = c.coord.EnrichLocalReaders(readers)
	}
	return localStatusResponse{
		Version:         localManagementVersion,
		BuildVersion:    buildidentity.Read().DisplayVersion(),
		AgentState:      "standalone_local",
		ConnectionState: "local_only",
		Readers:         readers,
		PipeCapabilities: localPipeCapabilities{
			ConnectionAuthority: false,
			HardwareControl:     true,
		},
	}, nil
}

func (c *standaloneInProcessLocalOpsClient) Diagnostics(_ context.Context) (localDiagnosticsResponse, error) {
	return localDiagnosticsResponse{
		Version:      localManagementVersion,
		BuildVersion: buildidentity.Read().DisplayVersion(),
		Platform:     "windows-standalone",
		Logs:         redactedlog.Default().Lines(redactedlog.DefaultCapacity),
	}, nil
}

func (c *standaloneInProcessLocalOpsClient) RescanReaders(ctx context.Context) ([]localReaderStatus, error) {
	if c.rescanner != nil {
		_ = c.rescanner.RescanReaders(ctx)
	}
	select {
	case <-time.After(150 * time.Millisecond):
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	st, err := c.LocalStatus(ctx)
	return st.Readers, err
}

func (c *standaloneInProcessLocalOpsClient) ReconcileDataGuard(context.Context) (localDataGuardStatus, error) {
	return localDataGuardStatus{}, errors.New("独立本机模式不托管 4G WFP 隔离服务")
}

func (c *standaloneInProcessLocalOpsClient) ReleaseRawMode(context.Context, string, string) error {
	return errors.New("独立本机模式不托管 USB/IP Raw 模式")
}

func (c *standaloneInProcessLocalOpsClient) SetReaderMode(ctx context.Context, req readerModeSwitchRequest) (readerModeSwitchResponse, error) {
	if strings.EqualFold(strings.TrimSpace(req.Mode), readerModeShared) {
		return readerModeSwitchResponse{}, errors.New("独立本机模式未安装后台服务，无法共享给 Core")
	}
	resp, statusCode, errCode := c.coord.SetReaderMode(ctx, req)
	if errCode != "" {
		return resp, &coreAPIError{Status: statusCode, Code: errCode}
	}
	return resp, nil
}

func (c *standaloneInProcessLocalOpsClient) ReadSIMIdentity(ctx context.Context, req localSIMIdentityRequest) (agentsim.LocalSIMIdentity, error) {
	authz, releaseOp, statusCode, errCode := c.coord.BeginShortSIMOp(c.caller, true, standaloneServiceSession, localAuthzRequirements{
		ReaderName:          req.ReaderName,
		SessionGeneration:   req.SessionGeneration,
		OwnershipGeneration: req.OwnershipGeneration,
	})
	if errCode != "" {
		return agentsim.LocalSIMIdentity{}, &coreAPIError{Status: statusCode, Code: errCode}
	}
	defer releaseOp()
	return authz.Manager.ReadLocalSIMIdentity(ctx, authz.Session.ReaderName, authz.Session.SessionGeneration)
}

func (c *standaloneInProcessLocalOpsClient) RunSIMAKA(ctx context.Context, req localSIMAKARequest) (localSIMAKAResponse, error) {
	authz, releaseOp, statusCode, errCode := c.coord.BeginShortSIMOp(c.caller, true, standaloneServiceSession, localAuthzRequirements{
		ReaderName:          req.ReaderName,
		SessionGeneration:   req.SessionGeneration,
		RequireSessionGen:   true,
		OwnershipGeneration: req.OwnershipGeneration,
		RequireOwnershipGen: true,
		CardID:              req.CardID,
		RequireCardID:       true,
	})
	if errCode != "" {
		return localSIMAKAResponse{}, &coreAPIError{Status: statusCode, Code: errCode}
	}
	defer releaseOp()
	randBytes, err1 := base64.StdEncoding.DecodeString(strings.TrimSpace(req.RANDB64))
	autnBytes, err2 := base64.StdEncoding.DecodeString(strings.TrimSpace(req.AUTNB64))
	if err1 != nil || err2 != nil || len(randBytes) != 16 || len(autnBytes) != 16 {
		return localSIMAKAResponse{}, errors.New("invalid_aka_challenge")
	}
	app := agentlink.AKAApplicationUSIM
	if strings.EqualFold(strings.TrimSpace(req.Application), "isim") {
		app = agentlink.AKAApplicationISIM
	}
	akaResp := authz.Manager.AuthenticateAKA(ctx, agentlink.AKARequest{
		OperationID:       firstNonEmpty(req.OperationID, "local-aka"),
		DeviceKind:        agentlink.AKADeviceReader,
		SessionGeneration: authz.Session.SessionGeneration,
		CardID:            authz.Session.CardID,
		Application:       app,
		RAND:              randBytes,
		AUTN:              autnBytes,
	})
	out := localSIMAKAResponse{
		OK:      akaResp.Failure == nil,
		BodyB64: base64.StdEncoding.EncodeToString(akaResp.Body),
		SW1:     akaResp.SW1,
		SW2:     akaResp.SW2,
	}
	if akaResp.Failure != nil {
		out.Code = akaResp.Failure.Code
		out.Kind = akaResp.Failure.Kind
		return out, &coreAPIError{Status: 409, Code: akaResp.Failure.Code}
	}
	return out, nil
}

func (c *standaloneInProcessLocalOpsClient) VerifySIMPIN(ctx context.Context, req localSIMPINVerifyRequest) (agentlink.SIMPINResponse, error) {
	authz, releaseOp, statusCode, errCode := c.coord.BeginShortSIMOp(c.caller, true, standaloneServiceSession, localAuthzRequirements{
		ReaderName:          req.ReaderName,
		SessionGeneration:   req.SessionGeneration,
		RequireSessionGen:   true,
		OwnershipGeneration: req.OwnershipGeneration,
		RequireOwnershipGen: true,
		CardID:              req.CardID,
		RequireCardID:       true,
	})
	if errCode != "" {
		return agentlink.SIMPINResponse{}, &coreAPIError{Status: statusCode, Code: errCode}
	}
	defer releaseOp()
	action := agentlink.SIMPINStatus
	if strings.EqualFold(strings.TrimSpace(req.Action), "verify") {
		action = agentlink.SIMPINVerify
	}
	resp := authz.Manager.ExecuteSIMPIN(ctx, agentlink.SIMPINRequest{
		OperationID:          firstNonEmpty(req.OperationID, "local-pin"),
		ReaderName:           authz.Session.ReaderName,
		SIMSessionGeneration: authz.Session.SessionGeneration,
		CardID:               firstNonEmpty(req.CardID, authz.Session.CardID),
		Action:               action,
		PIN:                  req.PIN,
	})
	if resp.Failure != nil {
		return resp, &coreAPIError{Status: 409, Code: resp.Failure.Code}
	}
	return resp, nil
}

func (c *standaloneInProcessLocalOpsClient) UpdateCallLease(_ context.Context, req localCallLeaseRequest) (localCallLease, bool, error) {
	readerName := strings.TrimSpace(req.ReaderName)
	switch strings.ToLower(strings.TrimSpace(req.Action)) {
	case "get":
		return c.coord.leases.Get(readerName)
	case "acquire":
		ownGen, _ := strconv.ParseUint(strings.TrimSpace(req.OwnershipGeneration), 10, 64)
		lease, statusCode, errCode := c.coord.AcquireLocalCallLease(c.caller, true, standaloneServiceSession, localAuthzRequirements{
			ReaderName:          readerName,
			SessionGeneration:   req.SessionGeneration,
			RequireSessionGen:   true,
			OwnershipGeneration: ownGen,
			RequireOwnershipGen: true,
			CardID:              req.ICCID,
			RequireCardID:       true,
		}, req.OperationID, req.ICCID)
		if errCode != "" {
			return localCallLease{}, false, &coreAPIError{Status: statusCode, Code: errCode}
		}
		return lease, true, nil
	case "mark_uncertain":
		lease, err := c.coord.leases.MarkUncertainOwned(readerName, strings.TrimSpace(req.OperationID), c.caller, standaloneServiceSession)
		return lease, err == nil, err
	case "confirm_ended":
		err := c.coord.leases.ConfirmTerminatedOwned(readerName, strings.TrimSpace(req.OperationID), c.caller, standaloneServiceSession)
		return localCallLease{}, false, err
	case "release", "reconcile_clear":
		err := c.coord.leases.ReleaseOwned(readerName, strings.TrimSpace(req.OperationID), strings.EqualFold(req.Action, "reconcile_clear"), c.caller, standaloneServiceSession)
		return localCallLease{}, false, err
	default:
		return localCallLease{}, false, errors.New("invalid_call_lease_action")
	}
}

func (c *standaloneInProcessLocalOpsClient) ESIMInventory(ctx context.Context, req localESIMInventoryRequest) (localESIMInventoryResponse, error) {
	authz, releaseOp, statusCode, errCode := c.coord.BeginShortSIMOp(c.caller, true, standaloneServiceSession, localAuthzRequirements{
		ReaderName:          req.ReaderName,
		SessionGeneration:   req.SessionGeneration,
		OwnershipGeneration: req.OwnershipGeneration,
		EID:                 req.EID,
	})
	if errCode != "" {
		return localESIMInventoryResponse{}, &coreAPIError{Status: statusCode, Code: errCode}
	}
	defer releaseOp()
	sess := authz.Session
	eid := strings.TrimSpace(req.EID)
	if eid == "" && sess.EUICC != nil {
		eid = strings.TrimSpace(sess.EUICC.EID)
	}
	if eid == "" && len(sess.SecureElements) > 0 {
		eid = strings.TrimSpace(sess.SecureElements[0].EUICC.EID)
	}
	selectedEUICC := sess.EUICC
	if selectedEUICC == nil && eid != "" {
		for i := range sess.SecureElements {
			if sess.SecureElements[i].EUICC.EID == eid {
				copied := sess.SecureElements[i].EUICC
				selectedEUICC = &copied
				break
			}
		}
	}
	if req.Refresh && eid != "" {
		profResp := authz.Manager.ExecuteEUICCProfile(ctx, agentlink.EUICCProfileRequest{
			OperationID:       newDesktopOpID("standalone-refresh"),
			SessionGeneration: sess.SessionGeneration,
			EID:               eid,
			Action:            agentlink.EUICCProfileRefresh,
		})
		if profResp.Failure != nil {
			return localESIMInventoryResponse{
				OK:                  false,
				ReaderName:          sess.ReaderName,
				SessionGeneration:   sess.SessionGeneration,
				OwnershipGeneration: authz.Record.OwnershipGeneration,
				Code:                profResp.Failure.Code,
			}, &coreAPIError{Status: 409, Code: profResp.Failure.Code}
		}
		if profResp.Inventory != nil {
			selectedEUICC = profResp.Inventory
		}
		if refreshed, ok := authz.Manager.FindSessionByReader(sess.ReaderName); ok {
			sess = refreshed
		}
	}
	var dels []localESIMDeletionRecord
	var archs []localESIMNotificationArchive
	var intents []localESIMReplayIntentRecord
	if c.coord.esimDeletions != nil && eid != "" {
		dels, archs, _ = c.coord.esimDeletions.ListByEID(eid)
		intents, _ = c.coord.esimDeletions.ListReplayIntentsByEID(eid)
	}
	return localESIMInventoryResponse{
		OK:                  true,
		ReaderName:          sess.ReaderName,
		SessionGeneration:   sess.SessionGeneration,
		OwnershipGeneration: authz.Record.OwnershipGeneration,
		CardID:              sess.CardID,
		EUICC:               selectedEUICC,
		SecureElements:      sess.SecureElements,
		Deletions:           dels,
		ArchivedNotifs:      archs,
		ReplayIntents:       intents,
	}, nil
}

func (c *standaloneInProcessLocalOpsClient) ESIMProfileMutate(ctx context.Context, req localESIMProfileMutateRequest) (agentlink.EUICCProfileResponse, error) {
	if req.Action == agentlink.EUICCProfileDelete {
		return agentlink.EUICCProfileResponse{}, &coreAPIError{Status: 400, Code: "profile_delete_requires_retention_workflow"}
	}
	opKey := "profile:" + firstNonEmpty(strings.TrimSpace(req.OperationID), newDesktopOpID("prof"))
	authz, releaseMaint, statusCode, errCode := c.coord.BeginLocalMaintenance(c.caller, true, standaloneServiceSession, localAuthzRequirements{
		ReaderName:          req.ReaderName,
		SessionGeneration:   req.SessionGeneration,
		RequireSessionGen:   true,
		OwnershipGeneration: req.OwnershipGeneration,
		RequireOwnershipGen: true,
		EID:                 req.EID,
		RequireEID:          true,
	}, opKey, req.Action != agentlink.EUICCProfileRefresh)
	if errCode != "" {
		return agentlink.EUICCProfileResponse{}, &coreAPIError{Status: statusCode, Code: errCode}
	}
	defer releaseMaint()
	resp := authz.Manager.ExecuteEUICCProfile(ctx, agentlink.EUICCProfileRequest{
		OperationID:       strings.TrimSpace(req.OperationID),
		SessionGeneration: authz.Session.SessionGeneration,
		EID:               strings.TrimSpace(req.EID),
		ICCID:             strings.TrimSpace(req.ICCID),
		Action:            req.Action,
		ExpectedState:     req.ExpectedState,
		ExpectedNickname:  req.ExpectedNickname,
		Nickname:          req.Nickname,
	})
	if resp.Failure != nil {
		return resp, &coreAPIError{Status: 409, Code: resp.Failure.Code}
	}
	return resp, nil
}

func (c *standaloneInProcessLocalOpsClient) DeleteESIMProfile(ctx context.Context, req localESIMDeleteRequest) (localESIMDeleteResponse, error) {
	if c.coord == nil || c.coord.esimDeletions == nil {
		return localESIMDeleteResponse{}, &coreAPIError{Status: 503, Code: "esim_deletion_store_unavailable"}
	}
	resp, statusCode, errCode := executeLocalESIMDelete(ctx, c.coord, c.caller, true, standaloneServiceSession, req)
	if errCode != "" {
		return resp, &coreAPIError{Status: statusCode, Code: errCode}
	}
	return resp, nil
}

func (c *standaloneInProcessLocalOpsClient) ListESIMDeletions(_ context.Context) (localESIMDeletionsResponse, error) {
	if c.coord == nil || c.coord.esimDeletions == nil {
		return localESIMDeletionsResponse{}, &coreAPIError{Status: 503, Code: "esim_deletion_store_unavailable"}
	}
	dels, archs, err := c.coord.esimDeletions.ListByEID("")
	if err != nil {
		return localESIMDeletionsResponse{}, &coreAPIError{Status: 503, Code: "esim_deletion_store_corrupt"}
	}
	intents, intentErr := c.coord.esimDeletions.ListReplayIntentsByEID("")
	if intentErr != nil {
		return localESIMDeletionsResponse{}, &coreAPIError{Status: 503, Code: "esim_deletion_store_corrupt"}
	}
	return localESIMDeletionsResponse{
		OK:            true,
		Deletions:     dels,
		Archives:      archs,
		ReplayIntents: intents,
	}, nil
}

func (c *standaloneInProcessLocalOpsClient) ESIMNotifications(ctx context.Context, req localESIMNotificationRequest) (agentlink.EUICCNotificationResponse, error) {
	authzReq := localAuthzRequirements{
		ReaderName:          req.ReaderName,
		SessionGeneration:   req.SessionGeneration,
		RequireSessionGen:   true,
		OwnershipGeneration: req.OwnershipGeneration,
		RequireOwnershipGen: true,
		EID:                 req.EID,
		RequireEID:          true,
	}
	var authz localAuthorizedSession
	var releaseOp func()
	var statusCode int
	var errCode string
	if req.Action == "" || req.Action == agentlink.EUICCNotificationArchive {
		authz, releaseOp, statusCode, errCode = c.coord.BeginShortSIMOp(c.caller, true, standaloneServiceSession, authzReq)
	} else {
		opKey := "notif:" + firstNonEmpty(strings.TrimSpace(req.OperationID), newDesktopOpID("notif"))
		authz, releaseOp, statusCode, errCode = c.coord.BeginLocalMaintenance(c.caller, true, standaloneServiceSession, authzReq, opKey, false)
	}
	if errCode != "" {
		return agentlink.EUICCNotificationResponse{}, &coreAPIError{Status: statusCode, Code: errCode, PreDispatchRejected: true}
	}
	defer releaseOp()
	if req.Action == agentlink.EUICCNotificationRemove && req.Expected != nil && strings.EqualFold(req.Expected.Event, "delete") {
		return agentlink.EUICCNotificationResponse{}, &coreAPIError{Status: 409, Code: "deletion_notification_must_be_retained", PreDispatchRejected: true}
	}

	var payload []byte
	var reservedReplayAttempt int
	if req.Action == agentlink.EUICCNotificationReplay {
		if strings.TrimSpace(req.OperationID) == "" || req.Expected == nil || !req.ConfirmReplay || req.ConfirmSequenceNumber != req.Expected.SequenceNumber {
			return agentlink.EUICCNotificationResponse{}, &coreAPIError{Status: 400, Code: "notification_replay_confirmation_required", PreDispatchRejected: true}
		}
		if c.coord.esimDeletions == nil {
			return agentlink.EUICCNotificationResponse{}, &coreAPIError{Status: 503, Code: "esim_deletion_store_unavailable", PreDispatchRejected: true}
		}
		arch, found, archErr := c.coord.esimDeletions.GetArchive(strings.TrimSpace(req.EID), req.Expected.SequenceNumber)
		if archErr != nil {
			return agentlink.EUICCNotificationResponse{}, &coreAPIError{Status: 503, Code: "esim_deletion_store_corrupt", PreDispatchRejected: true}
		}
		if !found {
			return agentlink.EUICCNotificationResponse{}, &coreAPIError{Status: 404, Code: "archived_notification_not_found", PreDispatchRejected: true}
		}
		if !strings.EqualFold(strings.TrimSpace(req.Expected.Event), strings.TrimSpace(arch.Entry.Event)) ||
			strings.TrimSpace(req.Expected.Address) != strings.TrimSpace(arch.Entry.Address) ||
			strings.TrimSpace(req.Expected.ICCID) != strings.TrimSpace(arch.Entry.ICCID) {
			return agentlink.EUICCNotificationResponse{}, &coreAPIError{Status: 409, Code: "archived_notification_mismatch", PreDispatchRejected: true}
		}
		if strings.TrimSpace(req.ExpectedPayloadSHA256) == "" || !strings.EqualFold(strings.TrimSpace(req.ExpectedPayloadSHA256), arch.SHA256) {
			return agentlink.EUICCNotificationResponse{}, &coreAPIError{Status: 409, Code: "archived_notification_hash_mismatch", PreDispatchRejected: true}
		}
		decoded, decErr := base64.StdEncoding.DecodeString(arch.PayloadB64)
		if decErr != nil || len(decoded) == 0 {
			return agentlink.EUICCNotificationResponse{}, &coreAPIError{Status: 500, Code: "archived_notification_corrupt", PreDispatchRejected: true}
		}
		priorIntent, created, beginErr := c.coord.esimDeletions.BeginReplay(
			strings.TrimSpace(req.EID),
			req.Expected.SequenceNumber,
			strings.TrimSpace(req.OperationID),
			arch.SHA256,
			arch.Entry.Address,
			req.ForceRetryUncertain,
		)
		if beginErr != nil {
			if errors.Is(beginErr, errLocalESIMReplayUncertain) {
				return agentlink.EUICCNotificationResponse{}, &coreAPIError{Status: 409, Code: "replay_outcome_uncertain", PreDispatchRejected: true}
			}
			if errors.Is(beginErr, errLocalESIMReplayConflict) {
				return agentlink.EUICCNotificationResponse{}, &coreAPIError{Status: 409, Code: "replay_operation_identity_conflict", PreDispatchRejected: true}
			}
			return agentlink.EUICCNotificationResponse{}, &coreAPIError{Status: 500, Code: "esim_replay_intent_persist_failed", PreDispatchRejected: true}
		}
		reservedReplayAttempt = priorIntent.Attempt
		if !created {
			if priorIntent.Acknowledged || priorIntent.State == "acknowledged" {
				return agentlink.EUICCNotificationResponse{
					OperationID:       strings.TrimSpace(req.OperationID),
					SessionGeneration: authz.Session.SessionGeneration,
					EID:               strings.TrimSpace(req.EID),
					Acknowledged:      true,
				}, nil
			}
			if priorIntent.State == "dispatched_uncertain" || priorIntent.State == "unknown" {
				return agentlink.EUICCNotificationResponse{}, &coreAPIError{Status: 409, Code: "replay_outcome_uncertain", PreDispatchRejected: true}
			}
			// H9: Never re-dispatch to network for an existing recorded operation
			// that did NOT reserve a new attempt; return its recorded failure!
			code := strings.TrimSpace(priorIntent.Detail)
			if code == "" {
				code = "replay_already_failed"
			}
			return agentlink.EUICCNotificationResponse{}, &coreAPIError{Status: 409, Code: code, PreDispatchRejected: true}
		}
		payload = decoded
	} else if strings.TrimSpace(req.PayloadB64) != "" {
		var err error
		payload, err = base64.StdEncoding.DecodeString(strings.TrimSpace(req.PayloadB64))
		if err != nil {
			return agentlink.EUICCNotificationResponse{}, &coreAPIError{Status: 400, Code: "invalid_notification_payload", PreDispatchRejected: true}
		}
	}

	resp := authz.Manager.ExecuteEUICCNotificationWithProxy(ctx, agentlink.EUICCNotificationRequest{
		OperationID:       strings.TrimSpace(req.OperationID),
		SessionGeneration: authz.Session.SessionGeneration,
		EID:               strings.TrimSpace(req.EID),
		Action:            req.Action,
		Expected:          req.Expected,
		Payload:           payload,
	}, req.Proxy.toAgentSIMProxy())

	if req.Action == agentlink.EUICCNotificationArchive && resp.Failure == nil && len(resp.Payload) > 0 && req.Expected != nil && c.coord.esimDeletions != nil {
		if _, saveErr := c.coord.esimDeletions.SaveArchive(strings.TrimSpace(req.EID), *req.Expected, resp.Payload, "", ""); saveErr != nil {
			return resp, &coreAPIError{Status: 500, Code: "esim_archive_persist_failed"}
		}
	}
	if req.Action == agentlink.EUICCNotificationReplay && req.Expected != nil && c.coord.esimDeletions != nil {
		outcome := "failed"
		detail := ""
		acked := resp.Failure == nil && resp.Acknowledged
		if acked {
			outcome = "acknowledged"
		} else if resp.Failure != nil {
			detail = resp.Failure.Code
			if strings.Contains(resp.Failure.Code, "unknown") {
				outcome = "unknown"
			}
		}
		if _, recErr := c.coord.esimDeletions.CompleteReplayAttempt(
			strings.TrimSpace(req.EID),
			req.Expected.SequenceNumber,
			strings.TrimSpace(req.OperationID),
			reservedReplayAttempt,
			outcome,
			detail,
			acked,
		); recErr != nil {
			return resp, &coreAPIError{Status: 500, Code: "esim_replay_receipt_persist_failed"}
		}
	}
	if resp.Failure != nil {
		return resp, &coreAPIError{Status: 409, Code: resp.Failure.Code}
	}
	return resp, nil
}

func (c *standaloneInProcessLocalOpsClient) ESIMDownload(ctx context.Context, req localESIMDownloadRequest) (agentlink.EUICCDownloadResponse, error) {
	if req.Action == agentlink.EUICCDownloadStatus || req.Action == agentlink.EUICCDownloadCancel {
		mgr, sessionGen, statusCode, errCode := c.coord.AuthorizeLocalDownloadStatus(
			c.caller, true, standaloneServiceSession,
			req.ReaderName, req.OwnershipGeneration, req.EID, req.OperationID,
		)
		if errCode != "" {
			return agentlink.EUICCDownloadResponse{}, &coreAPIError{Status: statusCode, Code: errCode}
		}
		effGen := firstNonEmpty(sessionGen, strings.TrimSpace(req.SessionGeneration))
		var resp agentlink.EUICCDownloadResponse
		if req.Action == agentlink.EUICCDownloadCancel {
			resp = mgr.CancelEUICCDownloadByOperation(strings.TrimSpace(req.OperationID), strings.TrimSpace(req.EID), effGen)
		} else {
			resp = mgr.QueryEUICCDownloadStatus(strings.TrimSpace(req.OperationID), strings.TrimSpace(req.EID), effGen)
		}
		if resp.Failure != nil {
			return resp, &coreAPIError{Status: 409, Code: resp.Failure.Code}
		}
		return resp, nil
	}
	dlOpID := strings.TrimSpace(req.OperationID)
	opKey := "dl:" + firstNonEmpty(dlOpID, newDesktopOpID("dl"))
	if req.Action == agentlink.EUICCDownloadStart {
		authz, releaseMaint, statusCode, errCode := c.coord.BeginLocalMaintenance(c.caller, true, standaloneServiceSession, localAuthzRequirements{
			ReaderName:          req.ReaderName,
			SessionGeneration:   req.SessionGeneration,
			RequireSessionGen:   true,
			OwnershipGeneration: req.OwnershipGeneration,
			RequireOwnershipGen: true,
			EID:                 req.EID,
			RequireEID:          true,
		}, opKey, false)
		if errCode != "" {
			return agentlink.EUICCDownloadResponse{}, &coreAPIError{Status: statusCode, Code: errCode}
		}
		proxySpec := req.Proxy.toAgentSIMProxy()
		var closeOwnerBridge func()
		if hasRawProxyProfile(req.ProxyProfile) {
			var bridgeErr error
			proxySpec, closeOwnerBridge, bridgeErr = c.coord.startDownloadProxyBridge(context.Background(), req.ProxyProfile)
			if bridgeErr != nil {
				releaseMaint()
				return agentlink.EUICCDownloadResponse{}, &coreAPIError{Status: 502, Code: "esim_proxy_bridge_failed"}
			}
		}
		resp := authz.Manager.ExecuteEUICCDownloadWithProxy(ctx, agentlink.EUICCDownloadRequest{
			OperationID:       dlOpID,
			SessionGeneration: authz.Session.SessionGeneration,
			EID:               strings.TrimSpace(req.EID),
			Action:            req.Action,
			ActivationCode:    req.ActivationCode,
			ConfirmationCode:  req.ConfirmationCode,
			IMEI:              req.IMEI,
		}, proxySpec)
		if resp.Failure == nil && resp.Job != nil &&
			resp.Job.State != agentlink.EUICCDownloadCompleted &&
			resp.Job.State != agentlink.EUICCDownloadFailed &&
			resp.Job.State != agentlink.EUICCDownloadCanceled {
			c.coord.RetainAsyncDownloadMaintenance(authz.Session.ReaderName, authz.Record.OwnershipGeneration, strings.TrimSpace(req.EID), dlOpID, authz.MaintToken)
			if closeOwnerBridge != nil {
				c.coord.AttachDownloadBridge(dlOpID, closeOwnerBridge)
				c.coord.WatchDownloadBridge(authz.Manager, dlOpID, strings.TrimSpace(req.EID))
			}
		} else {
			if closeOwnerBridge != nil {
				closeOwnerBridge()
			}
			releaseMaint()
		}
		if resp.Failure != nil {
			return resp, &coreAPIError{Status: 409, Code: resp.Failure.Code}
		}
		return resp, nil
	}
	authz, statusCode, errCode := c.coord.AuthorizeLocalCardOperation(c.caller, true, standaloneServiceSession, localAuthzRequirements{
		ReaderName:          req.ReaderName,
		SessionGeneration:   req.SessionGeneration,
		RequireSessionGen:   true,
		OwnershipGeneration: req.OwnershipGeneration,
		RequireOwnershipGen: true,
		EID:                 req.EID,
		RequireEID:          true,
	})
	if errCode != "" {
		return agentlink.EUICCDownloadResponse{}, &coreAPIError{Status: statusCode, Code: errCode}
	}
	resp := authz.Manager.ExecuteEUICCDownloadWithProxy(ctx, agentlink.EUICCDownloadRequest{
		OperationID:       dlOpID,
		SessionGeneration: authz.Session.SessionGeneration,
		EID:               strings.TrimSpace(req.EID),
		Action:            req.Action,
		ActivationCode:    req.ActivationCode,
		ConfirmationCode:  req.ConfirmationCode,
		IMEI:              req.IMEI,
	}, req.Proxy.toAgentSIMProxy())
	if resp.Failure != nil {
		return resp, &coreAPIError{Status: 409, Code: resp.Failure.Code}
	}
	return resp, nil
}
