//go:build gui && windows

package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/callhistory"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/desktopmedia"
)

// --- Outbound / Incoming Call & Media Lifecycle ---

func (e *desktopCommsEngine) StartCall(ctx context.Context, lineID, mode, rawCallee string) error {
	callee, err := normalizeDialTarget(rawCallee)
	if err != nil {
		return err
	}
	mode = strings.ToLower(strings.TrimSpace(mode))
	if mode != "vowifi" && mode != "cellular" {
		return errors.New("call mode must be vowifi or cellular")
	}

	e.mu.Lock()
	if !e.authenticated {
		e.mu.Unlock()
		return errors.New("请先登录 Core 操作员会话")
	}
	if e.activeCall != nil {
		e.mu.Unlock()
		return errors.New("已有通话在进行中")
	}
	line, ok := e.findCatalogLineLocked(lineID)
	if !ok {
		e.mu.Unlock()
		return errors.New("未找到所选线路")
	}
	playbackID, captureID := e.selectedPlayback, e.selectedCapture
	callID := newDesktopOpID("desktop-call")
	startOpID := newDesktopOpID("desktop-call-start")
	session := &activeCallSession{
		Source:         "core",
		Mode:           mode,
		LineID:         line.ID,
		ExpectedCardID: line.CardID,
		CallID:         callID,
		Direction:      "out",
		Peer:           callee,
		StartOpID:      startOpID,
		Phase:          "preparing",
		Message:        "正在打开音频设备并校验双向媒体",
	}
	e.activeCall = session
	e.mu.Unlock()
	e.emitChange()

	return e.beginCallWithSession(ctx, session, playbackID, captureID, nil)
}

func (e *desktopCommsEngine) AnswerIncoming(ctx context.Context, incoming incomingCallItem) error {
	if incoming.Mode == "cellular" && !incoming.Actionable {
		return errors.New(firstNonEmpty(incoming.Blocked, "incoming cellular call is not actionable"))
	}
	e.mu.Lock()
	if !e.authenticated {
		e.mu.Unlock()
		return errors.New("请先登录 Core 操作员会话")
	}
	if e.activeCall != nil {
		e.mu.Unlock()
		return errors.New("已有通话在进行中")
	}
	playbackID, captureID := e.selectedPlayback, e.selectedCapture
	e.markCallHandledLocked(incoming.CallID, incoming.EventKey)
	session := &activeCallSession{
		Source:         "core",
		Mode:           incoming.Mode,
		LineID:         incoming.LineID,
		ExpectedCardID: incoming.ExpectedCardID,
		CallID:         incoming.CallID,
		Direction:      "in",
		Peer:           incoming.Caller,
		StartOpID:      newDesktopOpID("desktop-call-answer"),
		Phase:          "preparing",
		Message:        "正在建立来电双向语音",
	}
	e.activeCall = session
	e.mu.Unlock()
	e.emitChange()

	return e.beginCallWithSession(ctx, session, playbackID, captureID, &incoming)
}

func (e *desktopCommsEngine) beginCallWithSession(ctx context.Context, session *activeCallSession, playbackID, captureID string, incoming *incomingCallItem) error {
	dev, err := e.getAudioFactory().OpenDuplex(playbackID, captureID)
	if err != nil {
		e.retireActiveCall(ctx, session)
		return fmt.Errorf("打开本机音频失败：%w", err)
	}

	var leasePath string
	var leaseReq any
	if session.Mode == "cellular" {
		leasePath = "/v1/cellular/media/leases"
		req := map[string]any{
			"line_id":          session.LineID,
			"call_id":          session.CallID,
			"expected_card_id": session.ExpectedCardID,
		}
		if incoming != nil {
			req["operation_id"] = session.StartOpID
			req["incoming_event_id"] = incoming.CallID
			req["sim_session_generation"] = incoming.SIMSessionGeneration
			req["native_call_index"] = incoming.NativeCallIndex
			req["call_occurrence"] = incoming.CallOccurrence
		}
		leaseReq = req
	} else {
		leasePath = "/v1/media/leases"
		leaseReq = map[string]any{
			"line_id": session.LineID,
			"call_id": session.CallID,
		}
	}

	var lease mediaLeaseResponse
	if err := e.doCoreJSON(ctx, http.MethodPost, leasePath, leaseReq, &lease, nil); err != nil {
		_ = dev.Close()
		e.retireActiveCall(ctx, session)
		return fmt.Errorf("申请媒体租约失败：%w", err)
	}

	e.mu.Lock()
	baseURL := e.baseURL
	tlsMode := e.tlsMode
	tlsPin := e.tlsPin
	httpClient := e.httpClient
	cookie := e.sessionToken
	if e.activeCall != session {
		e.mu.Unlock()
		_ = dev.Close()
		_ = e.releaseLease(context.Background(), session.Mode, lease.SessionID)
		return errors.New("call cancelled")
	}
	session.SessionID = lease.SessionID
	session.WSPath = lease.WSPath
	e.mu.Unlock()

	mediaClient, err := desktopmedia.NewClient(desktopmedia.Config{
		BaseURL:       baseURL,
		WSPath:        lease.WSPath,
		SessionID:     lease.SessionID,
		Ticket:        session.CallID,
		SessionCookie: cookie,
		TLSMode:       tlsMode,
		TLSPin:        tlsPin,
		HTTPClient:    httpClient,
		Device:        dev,
		OnEvent: func(ev desktopmedia.Event) {
			e.handleMediaEvent(session, ev)
		},
	})
	if err != nil {
		_ = dev.Close()
		e.retireActiveCall(ctx, session)
		return err
	}

	e.mu.Lock()
	if e.activeCall != session {
		e.mu.Unlock()
		_ = mediaClient.Close()
		_ = e.releaseLease(context.Background(), session.Mode, lease.SessionID)
		return errors.New("call cancelled")
	}
	session.Media = mediaClient
	e.mu.Unlock()

	if err := mediaClient.Start(ctx); err != nil {
		stats := mediaClient.Stats()
		e.retireActiveCall(ctx, session)
		return formatMediaStartError(err, stats)
	}

	e.mu.Lock()
	if e.activeCall != session {
		e.mu.Unlock()
		e.retireActiveCall(ctx, session)
		return errors.New("call cancelled")
	}
	session.Phase = "signalling"
	session.Message = "语音就绪，正在发起呼叫信令"
	e.mu.Unlock()
	e.emitChange()

	var callPath string
	var callBody any
	if session.Mode == "cellular" {
		if incoming != nil {
			callPath = "/v1/lines/" + url.PathEscape(session.LineID) + "/cellular/calls/answer"
			callBody = map[string]any{
				"operation_id":           session.StartOpID,
				"session_id":             session.SessionID,
				"incoming_event_id":      incoming.CallID,
				"expected_card_id":       session.ExpectedCardID,
				"sim_session_generation": incoming.SIMSessionGeneration,
				"native_call_index":      incoming.NativeCallIndex,
				"call_occurrence":        incoming.CallOccurrence,
			}
		} else {
			callPath = "/v1/lines/" + url.PathEscape(session.LineID) + "/cellular/calls/start"
			callBody = map[string]any{
				"operation_id":     session.StartOpID,
				"session_id":       session.SessionID,
				"expected_card_id": session.ExpectedCardID,
				"callee":           session.Peer,
			}
		}
	} else {
		if incoming != nil {
			callPath = "/v1/lines/" + url.PathEscape(session.LineID) + "/vowifi/calls/incoming/answer"
			callBody = map[string]any{
				"operation_id":     session.StartOpID,
				"call_id":          session.CallID,
				"media_session_id": session.SessionID,
				"media_buffer_ms":  200,
			}
		} else {
			callPath = "/v1/lines/" + url.PathEscape(session.LineID) + "/vowifi/calls/start"
			callBody = map[string]any{
				"operation_id":     session.StartOpID,
				"call_id":          session.CallID,
				"media_session_id": session.SessionID,
				"callee":           session.Peer,
				"media_buffer_ms":  200,
				"expected_card_id": session.ExpectedCardID,
			}
		}
	}

	var result map[string]any
	if err := e.doCoreJSON(ctx, http.MethodPost, callPath, callBody, &result, nil); err != nil {
		if isAmbiguousCallStartError(err) {
			e.mu.Lock()
			if e.activeCall == session {
				session.Phase = "start_unknown"
				session.Message = "Call status uncertain — verifying"
			}
			e.mu.Unlock()
			e.emitChange()
			e.reconcileAmbiguousCall(ctx, session)
			return err
		}
		e.retireActiveCall(ctx, session)
		return err
	}

	mediaClient.MarkActive()
	e.mu.Lock()
	if e.activeCall == session {
		session.Phase = "active"
		session.AdmissionOK = true
		session.StartedAt = time.Now()
		session.Message = "通话中"
	}
	e.mu.Unlock()
	e.emitChange()
	e.triggerDeltaRefresh()
	return nil
}

func (e *desktopCommsEngine) reconcileAmbiguousCall(ctx context.Context, session *activeCallSession) {
	baseCtx := e.ctx
	if baseCtx == nil {
		baseCtx = context.WithoutCancel(ctx)
	}
	recCtx, cancel := context.WithTimeout(baseCtx, 10*time.Second)
	defer cancel()

	statusPath := "/v1/lines/" + url.PathEscape(session.LineID) + "/vowifi/status"
	if session.Mode == "cellular" {
		statusPath = "/v1/lines/" + url.PathEscape(session.LineID) + "/cellular/calls/status"
	}
	var statusPayload map[string]any
	if err := e.doCoreJSON(recCtx, http.MethodGet, statusPath, nil, &statusPayload, nil); err == nil {
		if session.Mode == "vowifi" {
			if active, ok := statusPayload["active_call"].(map[string]any); ok {
				if cid, _ := active["call_id"].(string); cid == session.CallID {
					if session.Media != nil {
						session.Media.MarkActive()
					}
					e.mu.Lock()
					if e.activeCall == session {
						session.Phase = "active"
						session.AdmissionOK = true
						session.StartedAt = time.Now()
						session.Message = "已对账确认通话进行中"
					}
					e.mu.Unlock()
					e.emitChange()
					return
				}
			}
		} else {
			if sessions, ok := statusPayload["sessions"].([]any); ok {
				for _, raw := range sessions {
					if m, ok := raw.(map[string]any); ok && m["session_id"] == session.SessionID && m["phase"] == "active" {
						if session.Media != nil {
							session.Media.MarkActive()
						}
						e.mu.Lock()
						if e.activeCall == session {
							session.Phase = "active"
							session.AdmissionOK = true
							session.StartedAt = time.Now()
							session.Message = "已对账确认蜂窝通话进行中"
						}
						e.mu.Unlock()
						e.emitChange()
						return
					}
				}
			}
		}
	}

	var callsOut struct {
		Calls []callhistory.Record `json:"calls"`
	}
	if err := e.doCoreJSON(recCtx, http.MethodGet, "/v1/calls?limit=50", nil, &callsOut, nil); err == nil {
		for _, rec := range callsOut.Calls {
			if rec.CallID == session.CallID && rec.EndedAt != nil {
				e.retireActiveCall(recCtx, session)
				return
			}
		}
	}
}

func (e *desktopCommsEngine) RejectIncoming(ctx context.Context, incoming incomingCallItem) error {
	e.MarkCallHandled(incoming.CallID, incoming.EventKey)
	e.mu.Lock()
	auth := e.authenticated
	e.mu.Unlock()
	if !auth {
		return errors.New("请先登录 Core 操作员会话")
	}

	var path string
	var body any
	if incoming.Mode == "cellular" {
		path = "/v1/lines/" + url.PathEscape(incoming.LineID) + "/cellular/calls/reject"
		body = map[string]any{
			"operation_id":           newDesktopOpID("desktop-reject"),
			"incoming_event_id":      incoming.CallID,
			"expected_card_id":       incoming.ExpectedCardID,
			"sim_session_generation": incoming.SIMSessionGeneration,
			"native_call_index":      incoming.NativeCallIndex,
			"call_occurrence":        incoming.CallOccurrence,
		}
	} else {
		path = "/v1/lines/" + url.PathEscape(incoming.LineID) + "/vowifi/calls/incoming/reject"
		body = map[string]any{
			"operation_id": newDesktopOpID("desktop-reject"),
			"call_id":      incoming.CallID,
			"reason_code":  "user_rejected",
		}
	}
	var out map[string]any
	if err := e.doCoreJSON(ctx, http.MethodPost, path, body, &out, nil); err != nil {
		return err
	}
	e.triggerDeltaRefresh()
	return nil
}

func (e *desktopCommsEngine) SendDTMF(ctx context.Context, signal string) error {
	return e.SendCallDTMF(ctx, "", "", signal)
}

func (e *desktopCommsEngine) SendCallDTMF(ctx context.Context, expectedLineID, expectedCallID, signal string) error {
	signal = strings.ToUpper(strings.TrimSpace(signal))
	if signal == "" {
		return nil
	}
	expectedLineID = strings.TrimSpace(expectedLineID)
	expectedCallID = strings.TrimSpace(expectedCallID)
	e.mu.Lock()
	session := e.activeCall
	e.mu.Unlock()
	if session == nil || session.Phase != "active" {
		return errors.New("当前无进行中通话")
	}
	if (expectedLineID != "" && session.LineID != expectedLineID) ||
		(expectedCallID != "" && session.CallID != expectedCallID) {
		return errors.New("Core 通话标识不匹配，拒绝发送 DTMF")
	}
	var path string
	var body any
	if session.Mode == "cellular" {
		path = "/v1/lines/" + url.PathEscape(session.LineID) + "/cellular/calls/dtmf"
		body = map[string]any{
			"operation_id": newDesktopOpID("desktop-dtmf"),
			"session_id":   session.SessionID,
			"signal":       signal,
		}
	} else {
		path = "/v1/lines/" + url.PathEscape(session.LineID) + "/vowifi/calls/dtmf"
		body = map[string]any{
			"operation_id": newDesktopOpID("desktop-dtmf"),
			"call_id":      session.CallID,
			"signal":       signal,
			"duration_ms":  160,
		}
	}
	return e.doCoreJSON(ctx, http.MethodPost, path, body, nil, nil)
}

func (e *desktopCommsEngine) setMutedSilent(muted bool) {
	_ = e.SetCallMuted("", "", muted)
}

func (e *desktopCommsEngine) SetCallMuted(expectedLineID, expectedCallID string, muted bool) error {
	expectedLineID = strings.TrimSpace(expectedLineID)
	expectedCallID = strings.TrimSpace(expectedCallID)
	e.mu.Lock()
	defer e.mu.Unlock()
	session := e.activeCall
	if session == nil {
		return errors.New("当前无进行中的 Core 通话")
	}
	if (expectedLineID != "" && session.LineID != expectedLineID) ||
		(expectedCallID != "" && session.CallID != expectedCallID) {
		return errors.New("Core 通话标识不匹配，无法切换静音")
	}
	session.Muted = muted
	if session.Media != nil {
		session.Media.SetMuted(muted)
	}
	return nil
}

func (e *desktopCommsEngine) Hangup(ctx context.Context) error {
	return e.HangupCall(ctx, "", "")
}

func (e *desktopCommsEngine) HangupCall(ctx context.Context, expectedLineID, expectedCallID string) error {
	expectedLineID = strings.TrimSpace(expectedLineID)
	expectedCallID = strings.TrimSpace(expectedCallID)
	e.mu.Lock()
	session := e.activeCall
	if session == nil {
		e.mu.Unlock()
		return nil
	}
	if (expectedLineID != "" && session.LineID != expectedLineID) ||
		(expectedCallID != "" && session.CallID != expectedCallID) {
		e.mu.Unlock()
		return errors.New("Core 通话标识不匹配，拒绝挂断")
	}
	if session.EndOpID == "" {
		session.EndOpID = newDesktopOpID("desktop-call-end")
	}
	endOpID := session.EndOpID
	session.Phase = "ending"
	session.Message = "正在挂断并释放媒体租约"
	e.mu.Unlock()
	e.emitChange()

	if session.Media != nil {
		_ = session.Media.Close()
	}

	var path string
	var body any
	if session.Mode == "cellular" {
		path = "/v1/lines/" + url.PathEscape(session.LineID) + "/cellular/calls/hangup"
		body = map[string]any{
			"operation_id": endOpID,
			"session_id":   session.SessionID,
		}
	} else {
		path = "/v1/lines/" + url.PathEscape(session.LineID) + "/vowifi/calls/end"
		body = map[string]any{
			"operation_id": endOpID,
			"call_id":      session.CallID,
			"reason_code":  "user_hangup",
		}
	}

	var hangupErr error
	if session.SessionID != "" || session.Mode == "vowifi" {
		hangupErr = e.doCoreJSON(ctx, http.MethodPost, path, body, nil, nil)
		if hangupErr != nil {
			var apiErr *coreAPIError
			if errors.As(hangupErr, &apiErr) && (apiErr.Code == "call_not_found" || apiErr.Code == "cellular_call_not_found") {
				hangupErr = nil
			}
		}
	}
	e.retireActiveCall(ctx, session)
	e.triggerDeltaRefresh()
	return hangupErr
}

func (e *desktopCommsEngine) retireActiveCall(ctx context.Context, session *activeCallSession) {
	if session.Media != nil {
		_ = session.Media.Close()
	}
	if session.SessionID != "" {
		_ = e.releaseLease(ctx, session.Mode, session.SessionID)
	}
	e.mu.Lock()
	if e.activeCall == session {
		e.activeCall = nil
	}
	e.mu.Unlock()
	e.emitChange()
}

func (e *desktopCommsEngine) releaseLease(ctx context.Context, mode, sessionID string) error {
	if strings.TrimSpace(sessionID) == "" {
		return nil
	}
	path := "/v1/media/leases"
	if mode == "cellular" {
		path = "/v1/cellular/media/leases"
	}
	baseCtx := context.Background()
	if ctx != nil {
		baseCtx = context.WithoutCancel(ctx)
	}
	relCtx, cancel := context.WithTimeout(baseCtx, 5*time.Second)
	defer cancel()
	return e.doCoreJSON(relCtx, http.MethodDelete, path, map[string]string{"session_id": sessionID}, nil, nil)
}

func (e *desktopCommsEngine) handleMediaEvent(session *activeCallSession, ev desktopmedia.Event) {
	e.mu.Lock()
	if e.activeCall == session {
		session.LastMediaEvents = append(session.LastMediaEvents, string(ev.Kind))
		if len(session.LastMediaEvents) > 16 {
			session.LastMediaEvents = session.LastMediaEvents[len(session.LastMediaEvents)-16:]
		}
		if ev.Kind == desktopmedia.EventReconnecting {
			session.Message = "媒体重连中"
		} else if ev.Kind == desktopmedia.EventReconnected {
			session.Message = "媒体已恢复"
		}
	}
	if ev.Kind == desktopmedia.EventEnded {
		if e.closed {
			e.mu.Unlock()
			return
		}
		bgCtx := e.bgCtx
		if bgCtx == nil {
			bgCtx = context.Background()
		}
		e.bgWG.Add(1)
		e.mu.Unlock()
		go func() {
			defer e.bgWG.Done()
			e.retireActiveCall(bgCtx, session)
		}()
		return
	}
	e.mu.Unlock()
	e.emitChange()
}

func formatMediaStartError(err error, stats desktopmedia.AudioStats) error {
	if errors.Is(err, desktopmedia.ErrReadyTimeout) {
		if stats.CaptureCallbacks == 0 || stats.PlaybackCallbacks == 0 {
			return fmt.Errorf("双向语音探针未就绪（本机音频设备未产生采集/播放回调，请检查扬声器与麦克风设备）：%w", err)
		}
		if stats.UplinkSignalFrames == 0 {
			return fmt.Errorf("双向语音探针未就绪（未检测到麦克风有效输入信号，峰值 %d；请检查麦克风静音开关或输入设备）：%w", stats.InputPeak, err)
		}
	}
	return fmt.Errorf("双向语音探针未就绪：%w", err)
}
