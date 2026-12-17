package agentlink

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	ReaderDetachFeature      = "reader-detach-v1"
	kindReaderDetachRequest  = "reader_detach_request"
	kindReaderDetachResponse = "reader_detach_response"
)

var (
	ErrReaderDetachUnsupported  = errors.New("Core does not support authoritative reader detach (reader-detach-v1)")
	ErrReaderDetachNotConnected = errors.New("Agent WebSocket is not connected to Core")
)

type ReaderDetachRequest struct {
	OperationID          string `json:"operation_id"`
	ProcessGeneration    string `json:"process_generation"`
	ReaderName           string `json:"reader_name"`
	SessionGeneration    string `json:"session_generation"`
	CardID               string `json:"card_id,omitempty"`
	EID                  string `json:"eid,omitempty"`
	ReconcilePriorDetach bool   `json:"reconcile_prior_detach,omitempty"`
}

func (request ReaderDetachRequest) Validate() error {
	if !validIdentifier(request.OperationID) || !validIdentifier(request.ProcessGeneration) ||
		strings.TrimSpace(request.ReaderName) == "" || len(request.ReaderName) > 256 ||
		!validIdentifier(request.SessionGeneration) {
		return errors.New("invalid reader detach request")
	}
	if request.CardID != "" && !validCardID(request.CardID) {
		return errors.New("invalid reader detach card identity")
	}
	if request.EID != "" && !validEID(request.EID) {
		return errors.New("invalid reader detach EID")
	}
	return nil
}

type ReaderDetachResponse struct {
	OperationID       string       `json:"operation_id"`
	ProcessGeneration string       `json:"process_generation"`
	ReaderName        string       `json:"reader_name"`
	SessionGeneration string       `json:"session_generation"`
	Accepted          bool         `json:"accepted"`
	ReleaseToken      string       `json:"release_token,omitempty"`
	Failure           *RemoteError `json:"failure,omitempty"`
}

func (response ReaderDetachResponse) ValidateFor(request ReaderDetachRequest) error {
	if response.OperationID != request.OperationID ||
		response.ProcessGeneration != request.ProcessGeneration ||
		response.ReaderName != request.ReaderName ||
		response.SessionGeneration != request.SessionGeneration ||
		response.Accepted == (response.Failure != nil) {
		return errors.New("reader detach response does not match request")
	}
	if response.Accepted && !validIdentifier(response.ReleaseToken) {
		return errors.New("accepted reader detach response missing release token")
	}
	if !response.Accepted && response.ReleaseToken != "" {
		return errors.New("rejected reader detach response must not include release token")
	}
	if response.Failure != nil {
		return response.Failure.Validate()
	}
	return nil
}

func validateReaderDetachEnvelope(message envelope) error {
	payload, err := json.Marshal(message)
	if err != nil {
		return err
	}
	var fields map[string]json.RawMessage
	if json.Unmarshal(payload, &fields) != nil || len(fields) != 3 || !validIdentifier(message.RequestID) {
		return errors.New("invalid reader detach envelope")
	}
	if message.Kind == kindReaderDetachRequest && message.ReaderDetachRequest != nil && message.ReaderDetachResult == nil {
		return message.ReaderDetachRequest.Validate()
	}
	if message.Kind == kindReaderDetachResponse && message.ReaderDetachResult != nil && message.ReaderDetachRequest == nil {
		result := message.ReaderDetachResult
		req := ReaderDetachRequest{
			OperationID:       result.OperationID,
			ProcessGeneration: result.ProcessGeneration,
			ReaderName:        result.ReaderName,
			SessionGeneration: result.SessionGeneration,
		}
		if err := req.Validate(); err != nil {
			return err
		}
		return result.ValidateFor(req)
	}
	return errors.New("missing reader detach payload")
}

// ReaderDetachAuthorizer validates that Core has no active paid calls, SMS,
// eSIM operations, or maintenance on the reader's bound cards/lines, drains
// affected providers while the detach fence is held, and returns an opaque
// release token plus an optional cleanup callback invoked after topology pruning.
type ReaderDetachAuthorizer func(ctx context.Context, status ConnectionStatus, req ReaderDetachRequest) (releaseToken string, releaseAfter func(context.Context) error, err error)

// SetReaderDetachAuthorizer registers Core's authoritative reader-detach gate
// and enables negotiation of ReaderDetachFeature ("reader-detach-v1").
func (server *Server) SetReaderDetachAuthorizer(authorizer ReaderDetachAuthorizer) {
	if server == nil {
		return
	}
	server.mu.Lock()
	server.readerDetachAuthorizer = authorizer
	server.mu.Unlock()
}

func newReleaseToken() (string, error) {
	raw := make([]byte, 24)
	if _, err := rand.Read(raw); err != nil {
		return "", err
	}
	return "detach-" + hex.EncodeToString(raw), nil
}

type pendingDetachRecord struct {
	agentID           string
	operationID       string
	readerName        string
	sessionGeneration string
	processGeneration string
	token             string
	releaseAfter      func(context.Context) error
	released          bool
	releasing         bool
}

func detachRecordKey(agentID, processGen, readerName, sessionGen string) string {
	return agentID + "\x00" + processGen + "\x00" + readerName + "\x00" + sessionGen
}

// restoreDetachedSessionsForConnection performs a read-only copy of Core-scoped
// detached session fences for the same (AgentID, ProcessGeneration) onto a
// replacement WebSocket without mutating or retiring any detach records (H12).
func (server *Server) restoreDetachedSessionsForConnection(connection *serverConnection) {
	if server == nil || connection == nil {
		return
	}
	agentID := connection.hello.AgentID
	procGen := connection.hello.ProcessGeneration
	server.detachMu.Lock()
	defer server.detachMu.Unlock()
	for _, rec := range server.detachRecords {
		if rec == nil || rec.agentID != agentID || rec.processGeneration != procGen {
			continue
		}
		connection.healthMu.Lock()
		if connection.detachedSessions == nil {
			connection.detachedSessions = make(map[string]bool)
		}
		connection.detachedSessions[rec.sessionGeneration] = true
		connection.healthMu.Unlock()
	}
}

// reconcilePriorProcessDetachRecords attempts provider release cleanup for any
// detach records belonging to an earlier ProcessGeneration AFTER an Agent
// connection has been admitted. Records whose release fails remain persisted in
// server.detachRecords and stay retryable until provider release succeeds (H12).
func (server *Server) reconcilePriorProcessDetachRecords(ctx context.Context, agentID, currentProcGen string) error {
	if server == nil || agentID == "" {
		return nil
	}
	type pendingCleanup struct {
		key string
		rec *pendingDetachRecord
		fn  func(context.Context) error
	}
	var toRelease []pendingCleanup
	server.detachMu.Lock()
	for k, rec := range server.detachRecords {
		if rec == nil || rec.agentID != agentID || rec.processGeneration == currentProcGen {
			continue
		}
		if rec.released || rec.releaseAfter == nil {
			continue
		}
		if rec.releasing {
			continue
		}
		rec.releasing = true
		toRelease = append(toRelease, pendingCleanup{key: k, rec: rec, fn: rec.releaseAfter})
	}
	server.detachMu.Unlock()

	var firstErr error
	for _, item := range toRelease {
		relCtx, relCancel := context.WithTimeout(ctx, 15*time.Second)
		err := item.fn(relCtx)
		relCancel()
		server.detachMu.Lock()
		if err == nil {
			item.rec.released = true
			item.rec.releaseAfter = nil
			item.rec.releasing = false
			server.pruneReleasedDetachRecordsLocked(agentID, 64)
		} else {
			item.rec.releasing = false
			if firstErr == nil {
				firstErr = err
			}
		}
		server.detachMu.Unlock()
	}
	return firstErr
}

func (server *Server) pruneReleasedDetachRecordsLocked(agentID string, keepMax int) {
	if keepMax <= 0 {
		return
	}
	var releasedKeys []string
	for k, rec := range server.detachRecords {
		if rec != nil && rec.agentID == agentID && rec.released && rec.releaseAfter == nil {
			releasedKeys = append(releasedKeys, k)
		}
	}
	if len(releasedKeys) <= keepMax {
		return
	}
	for i := 0; i < len(releasedKeys)-keepMax; i++ {
		delete(server.detachRecords, releasedKeys[i])
	}
}

// runPendingDetachRelease attempts to execute rec.releaseAfter outside
// server.detachMu (waiting briefly if a concurrent handshake cleanup is already
// running for rec) and returns nil only once rec.released is confirmed true (H12).
func (server *Server) runPendingDetachRelease(ctx context.Context, rec *pendingDetachRecord) error {
	for {
		server.detachMu.Lock()
		if rec.released || rec.releaseAfter == nil {
			rec.released = true
			rec.releaseAfter = nil
			server.detachMu.Unlock()
			return nil
		}
		if rec.releasing {
			server.detachMu.Unlock()
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(20 * time.Millisecond):
			}
			continue
		}
		rec.releasing = true
		fn := rec.releaseAfter
		agentID := rec.agentID
		server.detachMu.Unlock()

		relCtx, relCancel := context.WithTimeout(context.Background(), 15*time.Second)
		relErr := fn(relCtx)
		relCancel()

		server.detachMu.Lock()
		rec.releasing = false
		if relErr == nil {
			rec.released = true
			rec.releaseAfter = nil
			server.pruneReleasedDetachRecordsLocked(agentID, 64)
			server.detachMu.Unlock()
			return nil
		}
		server.detachMu.Unlock()
		return relErr
	}
}

func (server *Server) handleReaderDetachRequest(ctx context.Context, connection *serverConnection, requestID string, req ReaderDetachRequest) {
	result := ReaderDetachResponse{
		OperationID:       req.OperationID,
		ProcessGeneration: req.ProcessGeneration,
		ReaderName:        req.ReaderName,
		SessionGeneration: req.SessionGeneration,
	}
	send := func(resp ReaderDetachResponse) {
		writeCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		connection.writeMu.Lock()
		_ = writeEnvelope(writeCtx, connection.socket, envelope{
			Kind:               kindReaderDetachResponse,
			RequestID:          requestID,
			ReaderDetachResult: &resp,
		})
		connection.writeMu.Unlock()
	}

	server.mu.RLock()
	authorizer := server.readerDetachAuthorizer
	server.mu.RUnlock()

	if authorizer == nil || !featureEnabled(strings.Join(connection.capabilities, ","), ReaderDetachFeature) {
		result.Failure = &RemoteError{Kind: "not_ready", Code: "core_detach_unsupported"}
		send(result)
		return
	}
	if req.ProcessGeneration != connection.hello.ProcessGeneration {
		result.Failure = &RemoteError{Kind: "conflict", Code: "agent_generation_changed"}
		send(result)
		return
	}

	// H12: Inspect Core-scoped detach records across BOTH same-process and
	// prior-process generations so live WebSocket retries of a persisted
	// OperationID execute pending provider release cleanup directly and confirm
	// release before returning Accepted=true!
	recKey := detachRecordKey(connection.hello.AgentID, req.ProcessGeneration, req.ReaderName, req.SessionGeneration)
	// H12: Claim (agent, reader, session) under detachMu BEFORE authorization so
	// a retry arriving while the first authorization is still running waits and
	// then joins the single published record/token instead of draining and
	// recording a second time.
	claimKey := connection.hello.AgentID + "\x00" + req.ReaderName + "\x00" + req.SessionGeneration
	var exactOpRec *pendingDetachRecord
	var sameProcRec *pendingDetachRecord
	var otherUnreleased []*pendingDetachRecord
	var claim chan struct{}
	for {
		exactOpRec, sameProcRec, otherUnreleased = nil, nil, nil
		server.detachMu.Lock()
		for _, rec := range server.detachRecords {
			if rec == nil || rec.agentID != connection.hello.AgentID {
				continue
			}
			if rec.processGeneration == req.ProcessGeneration && rec.readerName == req.ReaderName && rec.sessionGeneration == req.SessionGeneration {
				sameProcRec = rec
			}
			if rec.operationID == req.OperationID && rec.readerName == req.ReaderName && rec.sessionGeneration == req.SessionGeneration {
				exactOpRec = rec
			} else if rec.readerName == req.ReaderName && !rec.released && rec.releaseAfter != nil {
				otherUnreleased = append(otherUnreleased, rec)
			}
		}
		if exactOpRec != nil {
			server.detachMu.Unlock()
			break
		}
		if wait, busy := server.detachInFlight[claimKey]; busy {
			server.detachMu.Unlock()
			select {
			case <-wait:
				continue
			case <-ctx.Done():
				result.Failure = &RemoteError{Kind: "conflict", Code: "core_detach_in_progress"}
				send(result)
				return
			}
		}
		if server.detachInFlight == nil {
			server.detachInFlight = make(map[string]chan struct{})
		}
		claim = make(chan struct{})
		server.detachInFlight[claimKey] = claim
		server.detachMu.Unlock()
		break
	}
	if claim != nil {
		defer func() {
			server.detachMu.Lock()
			if server.detachInFlight[claimKey] == claim {
				delete(server.detachInFlight, claimKey)
			}
			server.detachMu.Unlock()
			close(claim)
		}()
	}

	if sameProcRec != nil && sameProcRec.operationID != req.OperationID {
		result.Failure = &RemoteError{Kind: "conflict", Code: "core_reader_busy"}
		send(result)
		return
	}
	for _, other := range otherUnreleased {
		if relErr := server.runPendingDetachRelease(ctx, other); relErr != nil {
			var remote *RemoteError
			if errors.As(relErr, &remote) && remote != nil && remote.Validate() == nil {
				result.Failure = remote
			} else {
				result.Failure = &RemoteError{Kind: "failed", Code: "core_detach_release_failed"}
			}
			send(result)
			return
		}
	}
	if exactOpRec != nil {
		connection.healthMu.Lock()
		if connection.detachedSessions == nil {
			connection.detachedSessions = make(map[string]bool)
		}
		connection.detachedSessions[req.SessionGeneration] = true
		connection.healthMu.Unlock()
		if connection.pruneDetachedReader(req.ReaderName, req.SessionGeneration) {
			server.notifyChanged()
		}
		if relErr := server.runPendingDetachRelease(ctx, exactOpRec); relErr != nil {
			// The detach is already committed: every release failure must stay
			// the retryable core_detach_release_failed so the Agent keeps the
			// original OperationID and fence (H12).
			log.Printf("reader detach release pending agent=%s op=%s: %v", connection.hello.AgentID, req.OperationID, relErr)
			result.Failure = &RemoteError{Kind: "failed", Code: "core_detach_release_failed"}
			send(result)
			return
		}
		result.Accepted = true
		result.ReleaseToken = exactOpRec.token
		send(result)
		return
	}

	// Atomically raise the server-side admission fence for this session generation
	// BEFORE checking active business so no new Core AKA/eSIM/readback can race in.
	connection.healthMu.Lock()
	if connection.detachedSessions == nil {
		connection.detachedSessions = make(map[string]bool)
	}
	alreadyDetached := connection.detachedSessions[req.SessionGeneration]
	connection.detachedSessions[req.SessionGeneration] = true
	connection.healthMu.Unlock()

	status, ok := server.Status(connection.hello.AgentID)
	if !ok || status.ProcessGeneration != req.ProcessGeneration {
		if !alreadyDetached {
			connection.healthMu.Lock()
			delete(connection.detachedSessions, req.SessionGeneration)
			connection.healthMu.Unlock()
		}
		result.Failure = &RemoteError{Kind: "conflict", Code: "agent_generation_changed"}
		send(result)
		return
	}

	authCtx, cancelAuth := context.WithTimeout(ctx, 25*time.Second)
	token, releaseAfter, authErr := authorizer(authCtx, status, req)
	cancelAuth()
	if authErr != nil {
		if !alreadyDetached {
			connection.healthMu.Lock()
			delete(connection.detachedSessions, req.SessionGeneration)
			connection.healthMu.Unlock()
		}
		var remote *RemoteError
		if errors.As(authErr, &remote) && remote != nil && remote.Validate() == nil {
			result.Failure = remote
		} else {
			result.Failure = &RemoteError{Kind: "conflict", Code: "core_reader_busy"}
		}
		send(result)
		return
	}
	if token == "" {
		generated, err := newReleaseToken()
		if err != nil {
			if releaseAfter != nil {
				relCtx, relCancel := context.WithTimeout(context.Background(), 15*time.Second)
				_ = releaseAfter(relCtx)
				relCancel()
			}
			if !alreadyDetached {
				connection.healthMu.Lock()
				delete(connection.detachedSessions, req.SessionGeneration)
				connection.healthMu.Unlock()
			}
			result.Failure = &RemoteError{Kind: "failed", Code: "core_release_token_unavailable"}
			send(result)
			return
		}
		token = generated
	}

	// H12: Persist the recoverable detach record at Core Server scope (including
	// releaseAfter and exact OperationID) BEFORE pruning topology and releasing
	// providers so a transient release error survives even a WebSocket reconnect!
	rec := &pendingDetachRecord{
		agentID:           connection.hello.AgentID,
		operationID:       req.OperationID,
		readerName:        req.ReaderName,
		sessionGeneration: req.SessionGeneration,
		processGeneration: req.ProcessGeneration,
		token:             token,
		releaseAfter:      releaseAfter,
		released:          releaseAfter == nil,
	}
	server.detachMu.Lock()
	if server.detachRecords == nil {
		server.detachRecords = make(map[string]*pendingDetachRecord)
	}
	server.detachRecords[recKey] = rec
	server.detachMu.Unlock()

	// Keep the session generation permanently fenced and prune the reader from
	// Core's cached topology immediately before notifying Core consumers.
	pruned := connection.pruneDetachedReader(req.ReaderName, req.SessionGeneration)
	if pruned {
		server.notifyChanged()
	}
	if relErr := server.runPendingDetachRelease(ctx, rec); relErr != nil {
		// Retain the detached session fence AND pendingDetachRecord fail-closed
		// so a retry of the same (ReaderName, SessionGeneration) completes release
		// before issuing Accepted=true. The detach is committed, so the Agent
		// must always see the retryable core_detach_release_failed (H12).
		log.Printf("reader detach release pending agent=%s op=%s: %v", connection.hello.AgentID, req.OperationID, relErr)
		result.Failure = &RemoteError{Kind: "failed", Code: "core_detach_release_failed"}
		send(result)
		return
	}
	result.Accepted = true
	result.ReleaseToken = token
	send(result)
}

func (connection *serverConnection) isSessionDetached(sessionGeneration string) bool {
	if connection == nil || sessionGeneration == "" {
		return false
	}
	connection.healthMu.RLock()
	detached := connection.detachedSessions[sessionGeneration]
	connection.healthMu.RUnlock()
	return detached
}

func (connection *serverConnection) filterDetachedTopologyLocked(topo *TopologySnapshot) {
	if topo == nil || len(connection.detachedSessions) == 0 || len(topo.Readers) == 0 {
		return
	}
	kept := topo.Readers[:0]
	for _, r := range topo.Readers {
		if connection.detachedSessions[r.SessionGeneration] {
			continue
		}
		kept = append(kept, r)
	}
	topo.Readers = kept
}

func (connection *serverConnection) pruneDetachedReader(readerName, sessionGeneration string) bool {
	connection.healthMu.Lock()
	defer connection.healthMu.Unlock()
	if connection.topology == nil || len(connection.topology.Readers) == 0 {
		return false
	}
	kept := make([]ReaderFact, 0, len(connection.topology.Readers))
	removed := false
	for _, r := range connection.topology.Readers {
		if r.SessionGeneration == sessionGeneration || (readerName != "" && r.ReaderName == readerName && connection.detachedSessions[r.SessionGeneration]) {
			removed = true
			continue
		}
		kept = append(kept, r)
	}
	if !removed {
		return false
	}
	updated := cloneTopology(connection.topology)
	updated.Readers = kept
	if rev, err := updated.Revision(); err == nil {
		connection.topologyRev = rev
	}
	connection.topology = updated
	return true
}

// ClientSessionController bridges an active agentlink.Client WebSocket session
// with Agent-local callers (e.g. reader mode switching) to invoke Core-owned
// transactions and immediate topology updates without touching Core HTTP.
type ClientSessionController struct {
	mu         sync.Mutex
	active     *activeClientSession
	healthWake chan struct{}
	nextReqID  atomic.Uint64
}

type activeClientSession struct {
	processGeneration string
	detachEnabled     bool
	send              func(context.Context, envelope) error
	closed            chan struct{}
	pendingMu         sync.Mutex
	pending           map[string]chan envelope
}

func NewClientSessionController() *ClientSessionController {
	return &ClientSessionController{
		healthWake: make(chan struct{}, 1),
	}
}

func (c *ClientSessionController) attach(sess *activeClientSession) {
	if c == nil {
		return
	}
	c.mu.Lock()
	c.active = sess
	c.mu.Unlock()
}

func (c *ClientSessionController) detach(sess *activeClientSession) {
	if c == nil {
		return
	}
	c.mu.Lock()
	if c.active == sess {
		c.active = nil
	}
	c.mu.Unlock()
	if sess != nil {
		select {
		case <-sess.closed:
		default:
			close(sess.closed)
		}
	}
}

func (c *ClientSessionController) TriggerHealthReport() {
	if c == nil {
		return
	}
	select {
	case c.healthWake <- struct{}{}:
	default:
	}
}

func (c *ClientSessionController) ProcessGeneration() string {
	if c == nil {
		return ""
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.active == nil {
		return ""
	}
	return c.active.processGeneration
}

func (c *ClientSessionController) SupportsReaderDetach() bool {
	if c == nil {
		return false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.active != nil && c.active.detachEnabled
}

func (c *ClientSessionController) RequestReaderDetach(ctx context.Context, req ReaderDetachRequest) (ReaderDetachResponse, error) {
	if c == nil {
		return ReaderDetachResponse{}, ErrReaderDetachNotConnected
	}
	c.mu.Lock()
	sess := c.active
	c.mu.Unlock()
	if sess == nil {
		return ReaderDetachResponse{}, ErrReaderDetachNotConnected
	}
	if !sess.detachEnabled {
		return ReaderDetachResponse{}, ErrReaderDetachUnsupported
	}
	if req.ProcessGeneration == "" {
		req.ProcessGeneration = sess.processGeneration
	}
	if err := req.Validate(); err != nil {
		return ReaderDetachResponse{}, err
	}
	reqID := fmt.Sprintf("detach-%d", c.nextReqID.Add(1))
	ch := make(chan envelope, 1)
	sess.pendingMu.Lock()
	sess.pending[reqID] = ch
	sess.pendingMu.Unlock()
	defer func() {
		sess.pendingMu.Lock()
		delete(sess.pending, reqID)
		sess.pendingMu.Unlock()
	}()
	if err := sess.send(ctx, envelope{
		Kind:                kindReaderDetachRequest,
		RequestID:           reqID,
		ReaderDetachRequest: &req,
	}); err != nil {
		return ReaderDetachResponse{}, err
	}
	select {
	case msg := <-ch:
		if msg.ReaderDetachResult == nil {
			return ReaderDetachResponse{}, errors.New("empty reader detach response")
		}
		res := *msg.ReaderDetachResult
		if err := res.ValidateFor(req); err != nil {
			return ReaderDetachResponse{}, err
		}
		if res.Failure != nil {
			return res, res.Failure
		}
		return res, nil
	case <-sess.closed:
		return ReaderDetachResponse{}, ErrReaderDetachNotConnected
	case <-ctx.Done():
		return ReaderDetachResponse{}, ctx.Err()
	}
}

func (sess *activeClientSession) deliverResponse(msg envelope) {
	if sess == nil {
		return
	}
	sess.pendingMu.Lock()
	ch := sess.pending[msg.RequestID]
	sess.pendingMu.Unlock()
	if ch != nil {
		select {
		case ch <- msg:
		default:
		}
	}
}
