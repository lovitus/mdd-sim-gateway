package agentlink

import (
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/lovitus/mdd-sim-gateway/go-runtime/clientcore/hosted"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/telephony"
)

const (
	// HostedTelephonyFeature is negotiated strictly via HTTP upgrade headers
	// (X-MDD-Agent-Capabilities / X-MDD-Agent-Features) so Hello JSON and
	// hello_ack remain 100% backward-compatible with DisallowUnknownFields().
	HostedTelephonyFeature = "hosted-telephony-v1"

	// DefaultHostedLineTTL is Core's server-measured expiry window for live
	// hosted-line claims. Core never trusts the Agent's wall clock. Disconnects
	// still withdraw hosted claims immediately; 45s prevents false offline flaps
	// when a sleeping mobile host's 5s refresh timer experiences Doze jitter.
	DefaultHostedLineTTL = 45 * time.Second

	// DefaultHostedLineRefreshEvery is the recommended Agent heartbeat cadence.
	DefaultHostedLineRefreshEvery = 5 * time.Second

	maxHostedLinesPerReport = 64
)

var (
	// ErrHostOnly signals that a card is exclusively hosted by an Agent
	// (management="host_only") and remote hardware/AKA/modem operations are forbidden.
	ErrHostOnly = errors.New("card is hosted host_only by an Agent")

	// ErrHostedTelephonyUnsupported signals the connected Agent did not
	// negotiate hosted-telephony-v1.
	ErrHostedTelephonyUnsupported = errors.New("Agent does not support hosted-telephony-v1")

	// ErrTelephonyUncertain indicates transport or timeout failure after a
	// paid hosted telephony command may already have been dispatched.
	ErrTelephonyUncertain = errors.New("hosted telephony command outcome is uncertain")
)

// HostedLineFact is one fenced hosted-line publication reported by an Agent
// over hosted-telephony-v1. It never synthesizes a hardware ReaderFact.
type HostedLineFact struct {
	LineID                    string `json:"line_id"`
	CardID                    string `json:"card_id"`
	ProviderKind              string `json:"provider_kind"`
	RuntimeID                 string `json:"runtime_id"`
	RuntimeGeneration         string `json:"runtime_generation"`
	ReaderOwnershipGeneration uint64 `json:"reader_ownership_generation"`
	SIMSessionGeneration      uint64 `json:"sim_session_generation"`
	PublicationRevision       uint64 `json:"publication_revision"`
	DisplayName               string `json:"display_name,omitempty"`
	MSISDN                    string `json:"msisdn,omitempty"`
	HostLabel                 string `json:"host_label,omitempty"`
	PresenceState             string `json:"presence_state"`
	SMSReady                  bool   `json:"sms_ready"`
	VoiceReady                bool   `json:"voice_ready,omitempty"`
	BlockingReason            string `json:"blocking_reason,omitempty"`
	TTLSeconds                int    `json:"ttl_seconds,omitempty"`
}

// Validate checks canonical decimal ICCID, canonical hosted-<ICCID> line_id,
// provider kind, and generation fence fields.
func (fact HostedLineFact) Validate() error {
	if err := telephony.ValidateDecimalICCID(fact.CardID); err != nil {
		return fmt.Errorf("hosted line card_id is invalid: %w", err)
	}
	wantLineID, err := hosted.CanonicalLineID(fact.CardID)
	if err != nil || fact.LineID != wantLineID {
		return errors.New("hosted line_id must be canonical hosted-<ICCID>")
	}
	pk := telephony.ProviderKind(fact.ProviderKind)
	if err := pk.Validate(); err != nil || pk.ExecutionKind() != telephony.ExecutionAgentHosted {
		return errors.New("hosted line provider_kind is invalid")
	}
	if !validIdentifier(fact.RuntimeID) || !validIdentifier(fact.RuntimeGeneration) {
		return errors.New("hosted line runtime identity is invalid")
	}
	if fact.PublicationRevision == 0 {
		return errors.New("hosted line publication_revision must be > 0")
	}
	if !validDisplayText(fact.DisplayName, 256) || !validDisplayText(fact.HostLabel, 128) ||
		!validDisplayText(fact.BlockingReason, 128) {
		return errors.New("hosted line display metadata is invalid")
	}
	if fact.MSISDN != "" && (len(fact.MSISDN) > 36 || !validTelephone(fact.MSISDN)) {
		return errors.New("hosted line msisdn is invalid")
	}
	switch fact.PresenceState {
	case string(hosted.PresenceReady), string(hosted.PresenceDegraded), string(hosted.PresenceConflict):
	default:
		return errors.New("hosted line presence_state is invalid")
	}
	if fact.TTLSeconds < 0 || fact.TTLSeconds > 300 {
		return errors.New("hosted line ttl_seconds is invalid")
	}
	return nil
}

// HostedLineReport is sent by an Agent over /v1/agent/ws to publish or refresh
// its currently active Agent-hosted lines. Sending an empty Lines slice
// withdraws all hosted lines for the Agent.
type HostedLineReport struct {
	SchemaVersion       int              `json:"schema_version"`
	ProcessGeneration   string           `json:"process_generation"`
	PublicationRevision uint64           `json:"publication_revision"`
	Lines               []HostedLineFact `json:"lines"`
}

func (report HostedLineReport) Validate() error {
	if report.SchemaVersion != SchemaVersion || !validIdentifier(report.ProcessGeneration) ||
		report.PublicationRevision == 0 || len(report.Lines) > maxHostedLinesPerReport {
		return errors.New("invalid hosted_line_report header")
	}
	seenRuntime := make(map[string]struct{}, len(report.Lines))
	for _, line := range report.Lines {
		if err := line.Validate(); err != nil {
			return err
		}
		if _, dup := seenRuntime[line.RuntimeID]; dup {
			return errors.New("hosted_line_report contains duplicate runtime_id")
		}
		seenRuntime[line.RuntimeID] = struct{}{}
	}
	return nil
}

// HostedLineAckItem reports Core's per-line admission verdict for one
// HostedLineFact in a HostedLineReport.
type HostedLineAckItem struct {
	LineID        string `json:"line_id"`
	CardID        string `json:"card_id"`
	RuntimeID     string `json:"runtime_id"`
	Accepted      bool   `json:"accepted"`
	PresenceState string `json:"presence_state"`
	Code          string `json:"code,omitempty"`
	TTLSeconds    int    `json:"ttl_seconds,omitempty"`
}

func (item HostedLineAckItem) Validate() error {
	if !validIdentifier(item.LineID) || !validCardID(item.CardID) || !validIdentifier(item.RuntimeID) {
		return errors.New("invalid hosted_line_ack item identity")
	}
	switch item.PresenceState {
	case string(hosted.PresenceReady), string(hosted.PresenceDegraded),
		string(hosted.PresenceConflict), "rejected":
	default:
		return errors.New("invalid hosted_line_ack item presence_state")
	}
	if item.Code != "" && !validIdentifier(item.Code) {
		return errors.New("invalid hosted_line_ack item code")
	}
	if item.TTLSeconds < 0 || item.TTLSeconds > 300 {
		return errors.New("invalid hosted_line_ack item ttl_seconds")
	}
	return nil
}

// HostedLineAck acknowledges one HostedLineReport and conveys Core's
// server-measured lease TTL and any conflict/rejection codes.
type HostedLineAck struct {
	SchemaVersion       int                 `json:"schema_version"`
	ProcessGeneration   string              `json:"process_generation"`
	PublicationRevision uint64              `json:"publication_revision"`
	Accepted            bool                `json:"accepted"`
	TTLSeconds          int                 `json:"ttl_seconds"`
	Code                string              `json:"code,omitempty"`
	Lines               []HostedLineAckItem `json:"lines,omitempty"`
}

func (ack HostedLineAck) Validate() error {
	if ack.SchemaVersion != SchemaVersion || !validIdentifier(ack.ProcessGeneration) ||
		ack.PublicationRevision == 0 || ack.TTLSeconds < 0 || ack.TTLSeconds > 300 {
		return errors.New("invalid hosted_line_ack")
	}
	if ack.Code != "" && !validIdentifier(ack.Code) {
		return errors.New("invalid hosted_line_ack code")
	}
	for _, item := range ack.Lines {
		if err := item.Validate(); err != nil {
			return err
		}
	}
	return nil
}

// HostedLineAcceptor lets Core reconcile durable linecatalog ownership when an
// Agent publishes a hosted_line_report (rejecting managed line takeovers).
type HostedLineAcceptor interface {
	AcceptHostedLine(agentID, processGeneration string, fact HostedLineFact) (accepted bool, code string)
}

// HostedLineAcceptorFunc adapts a function into HostedLineAcceptor.
type HostedLineAcceptorFunc func(agentID, processGeneration string, fact HostedLineFact) (accepted bool, code string)

func (fn HostedLineAcceptorFunc) AcceptHostedLine(agentID, processGeneration string, fact HostedLineFact) (bool, string) {
	return fn(agentID, processGeneration, fact)
}

// HostedLineSource is implemented by Agents that periodically publish local
// hosted lines over hosted-telephony-v1.
type HostedLineSource interface {
	HostedLineSnapshot(processGeneration string) (HostedLineReport, bool)
	HostedLineWake() <-chan struct{}
	HandleHostedLineAck(ack HostedLineAck)
}

// HostedLinePresence is Core's synchronized server-side view of one live
// Agent-hosted line publication with server-measured expiry and cross-transport
// conflict status.
type HostedLinePresence struct {
	AgentID           string
	ProcessGeneration string
	ConnectionEpoch   uint64
	LineID            string
	CardID            string
	ProviderKind      string
	HostLabel         string
	DisplayName       string
	MSISDN            string
	PresenceState     string
	SMSReady          bool
	VoiceReady        bool
	BlockingReason    string
	Conflict          bool
	Fence             TelephonyExecutionFence
	ReportedAt        time.Time
	ExpiresAt         time.Time
}

// LiveCardClaimKind identifies which transport holds a live claim on an ICCID.
type LiveCardClaimKind string

const (
	ClaimHosted       LiveCardClaimKind = "hosted"
	ClaimReader       LiveCardClaimKind = "reader"
	ClaimEUICCProfile LiveCardClaimKind = "euicc_profile"
	ClaimModem        LiveCardClaimKind = "modem"
	ClaimRawUSB       LiveCardClaimKind = "raw_usb"
)

// LiveCardClaim is one live transport claim for a canonical ICCID inside the
// unified cross-transport claim registry.
type LiveCardClaim struct {
	Kind              LiveCardClaimKind
	AgentID           string
	ProcessGeneration string
	RuntimeID         string
	RuntimeGeneration string
	ReaderName        string
	EquipmentID       string
	CardID            string
	LineID            string
	ExpiresAt         time.Time
}

// CardClaimSummary summarizes all live claims for a single ICCID across
// Agent-hosted lines, shared readers, enabled eUICC profiles, modems, and raw
// USB capture sessions.
type CardClaimSummary struct {
	CardID       string
	Claims       []LiveCardClaim
	HostedClaims []HostedLinePresence
	SharedClaims []LiveCardClaim
	Conflict     bool
	HostedOnly   bool
	ActiveHosted *HostedLinePresence
}

type storedHostedLine struct {
	fact       HostedLineFact
	reportedAt time.Time
	expiresAt  time.Time
}

func (server *Server) nowUTC() time.Time {
	if server != nil && server.now != nil {
		return server.now().UTC()
	}
	return time.Now().UTC()
}

func (server *Server) hostedLineTTL() time.Duration {
	if server != nil && server.hostedTTL > 0 {
		return server.hostedTTL
	}
	return DefaultHostedLineTTL
}

// SetHostedLineAcceptor registers the Core catalog hook invoked when an Agent
// publishes hosted_line_report entries.
func (server *Server) SetHostedLineAcceptor(acceptor HostedLineAcceptor) {
	if server == nil {
		return
	}
	server.mu.Lock()
	server.hostedAcceptor = acceptor
	server.mu.Unlock()
}

// SetTelephonyEventSink registers the Core sink for durable hosted inbound SMS
// and delivery report telephony_event envelopes.
func (server *Server) SetTelephonyEventSink(sink TelephonyEventSink) {
	if server == nil {
		return
	}
	server.mu.Lock()
	server.telephonyEvents = sink
	server.mu.Unlock()
}

// SetClockForTesting overrides Server's wall clock and optional hosted TTL in
// deterministic unit tests.
func (server *Server) SetClockForTesting(now func() time.Time, hostedTTL time.Duration) {
	if server == nil {
		return
	}
	server.mu.Lock()
	server.now = now
	if hostedTTL > 0 {
		server.hostedTTL = hostedTTL
	}
	server.mu.Unlock()
}

func (server *Server) applyHostedLineReport(connection *serverConnection, report HostedLineReport) (HostedLineAck, bool) {
	now := server.nowUTC()
	ttl := server.hostedLineTTL()
	ttlSec := int(ttl / time.Second)
	if ttlSec < 1 {
		ttlSec = 1
	}

	if report.ProcessGeneration != connection.hello.ProcessGeneration {
		return HostedLineAck{
			SchemaVersion:       SchemaVersion,
			ProcessGeneration:   connection.hello.ProcessGeneration,
			PublicationRevision: report.PublicationRevision,
			Accepted:            false,
			TTLSeconds:          ttlSec,
			Code:                "generation_mismatch",
		}, false
	}

	server.mu.RLock()
	acceptor := server.hostedAcceptor
	server.mu.RUnlock()

	connection.healthMu.RLock()
	staleRev := report.PublicationRevision < connection.hostedRev
	connection.healthMu.RUnlock()
	if staleRev {
		return HostedLineAck{
			SchemaVersion:       SchemaVersion,
			ProcessGeneration:   connection.hello.ProcessGeneration,
			PublicationRevision: report.PublicationRevision,
			Accepted:            false,
			TTLSeconds:          ttlSec,
			Code:                "stale_publication_revision",
		}, false
	}

	next := make(map[string]storedHostedLine, len(report.Lines))
	rejectedByRuntime := make(map[string]string)
	for _, fact := range report.Lines {
		if acceptor != nil {
			ok, code := acceptor.AcceptHostedLine(connection.hello.AgentID, connection.hello.ProcessGeneration, fact)
			if !ok {
				if code == "" {
					code = "hosted_line_rejected"
				}
				rejectedByRuntime[fact.RuntimeID] = code
				continue
			}
		}
		next[fact.RuntimeID] = storedHostedLine{
			fact:       fact,
			reportedAt: now,
			expiresAt:  now.Add(ttl),
		}
	}

	connection.healthMu.Lock()
	if report.PublicationRevision < connection.hostedRev {
		connection.healthMu.Unlock()
		return HostedLineAck{
			SchemaVersion:       SchemaVersion,
			ProcessGeneration:   connection.hello.ProcessGeneration,
			PublicationRevision: report.PublicationRevision,
			Accepted:            false,
			TTLSeconds:          ttlSec,
			Code:                "stale_publication_revision",
		}, false
	}
	changed := !hostedMapsEquivalent(connection.hostedLines, next)
	connection.hostedRev = report.PublicationRevision
	connection.hostedLines = next
	connection.healthMu.Unlock()

	// Evaluate cross-transport conflicts across the unified claim registry so
	// the ack immediately tells the Agent whether any published ICCID is quarantined.
	claims := server.LiveCardClaimsAt(now)
	items := make([]HostedLineAckItem, 0, len(report.Lines))
	for _, fact := range report.Lines {
		if rejectCode, rejected := rejectedByRuntime[fact.RuntimeID]; rejected {
			items = append(items, HostedLineAckItem{
				LineID:        fact.LineID,
				CardID:        fact.CardID,
				RuntimeID:     fact.RuntimeID,
				Accepted:      false,
				PresenceState: "rejected",
				Code:          rejectCode,
				TTLSeconds:    ttlSec,
			})
			continue
		}
		summary := claims[fact.CardID]
		if summary.Conflict {
			items = append(items, HostedLineAckItem{
				LineID:        fact.LineID,
				CardID:        fact.CardID,
				RuntimeID:     fact.RuntimeID,
				Accepted:      true,
				PresenceState: string(hosted.PresenceConflict),
				Code:          "card_identity_ambiguous",
				TTLSeconds:    ttlSec,
			})
			continue
		}
		items = append(items, HostedLineAckItem{
			LineID:        fact.LineID,
			CardID:        fact.CardID,
			RuntimeID:     fact.RuntimeID,
			Accepted:      true,
			PresenceState: fact.PresenceState,
			TTLSeconds:    ttlSec,
		})
	}

	return HostedLineAck{
		SchemaVersion:       SchemaVersion,
		ProcessGeneration:   connection.hello.ProcessGeneration,
		PublicationRevision: report.PublicationRevision,
		Accepted:            true,
		TTLSeconds:          ttlSec,
		Lines:               items,
	}, changed
}

func hostedMapsEquivalent(a, b map[string]storedHostedLine) bool {
	if len(a) != len(b) {
		return false
	}
	for k, va := range a {
		vb, ok := b[k]
		if !ok || va.fact != vb.fact {
			return false
		}
	}
	return true
}

// LiveCardClaims returns the synchronized cross-transport live ICCID claim
// registry evaluated at the server's current UTC time.
func (server *Server) LiveCardClaims() map[string]CardClaimSummary {
	return server.LiveCardClaimsAt(server.nowUTC())
}

// LiveCardClaimsAt computes the synchronized cross-transport live ICCID claim
// registry across ALL connected Agents at time now, enforcing server-measured
// TTL expiry and fail-closed conflict quarantine across hosted<->hosted,
// hosted<->reader/enabled eUICC, hosted<->modem (even non-SMS/non-APDU), and
// raw-USB capture sessions.
func (server *Server) LiveCardClaimsAt(now time.Time) map[string]CardClaimSummary {
	result := make(map[string]CardClaimSummary)
	if server == nil {
		return result
	}

	server.mu.RLock()
	conns := make([]*serverConnection, 0, len(server.agents))
	for _, conn := range server.agents {
		conns = append(conns, conn)
	}
	server.mu.RUnlock()

	sort.Slice(conns, func(i, j int) bool { return conns[i].hello.AgentID < conns[j].hello.AgentID })

	addClaim := func(cardID string, claim LiveCardClaim, hostedEntry *HostedLinePresence) {
		if cardID == "" {
			return
		}
		summary := result[cardID]
		summary.CardID = cardID
		summary.Claims = append(summary.Claims, claim)
		if hostedEntry != nil {
			summary.HostedClaims = append(summary.HostedClaims, *hostedEntry)
		} else {
			summary.SharedClaims = append(summary.SharedClaims, claim)
		}
		result[cardID] = summary
	}

	for _, conn := range conns {
		agentID := conn.hello.AgentID
		procGen := conn.hello.ProcessGeneration

		conn.healthMu.RLock()
		topo := conn.topology
		hostedCopy := make([]storedHostedLine, 0, len(conn.hostedLines))
		for _, item := range conn.hostedLines {
			if now.Before(item.expiresAt) {
				hostedCopy = append(hostedCopy, item)
			}
		}
		conn.healthMu.RUnlock()

		sort.Slice(hostedCopy, func(i, j int) bool {
			if hostedCopy[i].fact.LineID != hostedCopy[j].fact.LineID {
				return hostedCopy[i].fact.LineID < hostedCopy[j].fact.LineID
			}
			return hostedCopy[i].fact.RuntimeID < hostedCopy[j].fact.RuntimeID
		})

		for _, item := range hostedCopy {
			f := item.fact
			pres := HostedLinePresence{
				AgentID:           agentID,
				ProcessGeneration: procGen,
				ConnectionEpoch:   conn.connectionEpoch,
				LineID:            f.LineID,
				CardID:            f.CardID,
				ProviderKind:      f.ProviderKind,
				HostLabel:         f.HostLabel,
				DisplayName:       f.DisplayName,
				MSISDN:            f.MSISDN,
				PresenceState:     f.PresenceState,
				SMSReady:          f.SMSReady,
				VoiceReady:        f.VoiceReady,
				BlockingReason:    f.BlockingReason,
				Fence: TelephonyExecutionFence{
					AgentID:                   agentID,
					ProcessGeneration:         procGen,
					RuntimeID:                 f.RuntimeID,
					RuntimeGeneration:         f.RuntimeGeneration,
					ReaderOwnershipGeneration: f.ReaderOwnershipGeneration,
					SIMSessionGeneration:      f.SIMSessionGeneration,
					CardID:                    f.CardID,
					PublicationRevision:       f.PublicationRevision,
				},
				ReportedAt: item.reportedAt,
				ExpiresAt:  item.expiresAt,
			}
			addClaim(f.CardID, LiveCardClaim{
				Kind:              ClaimHosted,
				AgentID:           agentID,
				ProcessGeneration: procGen,
				RuntimeID:         f.RuntimeID,
				RuntimeGeneration: f.RuntimeGeneration,
				CardID:            f.CardID,
				LineID:            f.LineID,
				ExpiresAt:         item.expiresAt,
			}, &pres)
		}

		if topo == nil {
			continue
		}

		// Shared readers and enabled eUICC profiles.
		for _, reader := range topo.Readers {
			if !reader.CardPresent || reader.IdentityState != CardIdentified {
				continue
			}
			slots := ReaderEUICCs(reader)
			if len(slots) == 0 {
				if reader.CardID != "" {
					addClaim(reader.CardID, LiveCardClaim{
						Kind:              ClaimReader,
						AgentID:           agentID,
						ProcessGeneration: procGen,
						ReaderName:        reader.ReaderName,
						CardID:            reader.CardID,
					}, nil)
				}
				continue
			}
			for _, slot := range slots {
				for _, profile := range slot.EUICC.Profiles {
					if profile.State == EUICCProfileEnabled && profile.ICCID != "" {
						addClaim(profile.ICCID, LiveCardClaim{
							Kind:              ClaimEUICCProfile,
							AgentID:           agentID,
							ProcessGeneration: procGen,
							ReaderName:        reader.ReaderName,
							CardID:            profile.ICCID,
						}, nil)
						break
					}
				}
			}
		}

		// Shared modems (even non-SMS / non-APDU modems carrying the ICCID).
		for _, modem := range topo.Modems {
			if modem.SIM.ICCID != "" && modem.SIM.State != "absent" {
				addClaim(modem.SIM.ICCID, LiveCardClaim{
					Kind:              ClaimModem,
					AgentID:           agentID,
					ProcessGeneration: procGen,
					EquipmentID:       modem.EquipmentID,
					CardID:            modem.SIM.ICCID,
				}, nil)
			}
		}

		// Raw USB active sessions and reserved capture recoveries.
		rawSeen := make(map[string]struct{})
		for _, sess := range topo.RawUSBSessions {
			if sess.CardID != "" {
				key := sess.EquipmentID + "\x00" + sess.CardID
				if _, dup := rawSeen[key]; dup {
					continue
				}
				rawSeen[key] = struct{}{}
				addClaim(sess.CardID, LiveCardClaim{
					Kind:              ClaimRawUSB,
					AgentID:           agentID,
					ProcessGeneration: procGen,
					EquipmentID:       sess.EquipmentID,
					CardID:            sess.CardID,
				}, nil)
			}
		}
		for _, rec := range topo.RawUSBRecoveries {
			if rec.State == "capture_reserved" && rec.CardID != "" {
				key := rec.EquipmentID + "\x00" + rec.CardID
				if _, dup := rawSeen[key]; dup {
					continue
				}
				rawSeen[key] = struct{}{}
				addClaim(rec.CardID, LiveCardClaim{
					Kind:              ClaimRawUSB,
					AgentID:           agentID,
					ProcessGeneration: procGen,
					EquipmentID:       rec.EquipmentID,
					CardID:            rec.CardID,
				}, nil)
			}
		}
	}

	// Finalize conflict and HostedOnly flags fail-closed.
	for cardID, summary := range result {
		if len(summary.HostedClaims) > 0 {
			if len(summary.Claims) > 1 {
				summary.Conflict = true
				for i := range summary.HostedClaims {
					summary.HostedClaims[i].Conflict = true
					summary.HostedClaims[i].PresenceState = string(hosted.PresenceConflict)
					summary.HostedClaims[i].SMSReady = false
					summary.HostedClaims[i].VoiceReady = false
					summary.HostedClaims[i].BlockingReason = "card_identity_ambiguous"
				}
			} else {
				summary.HostedOnly = true
				if summary.HostedClaims[0].PresenceState == string(hosted.PresenceConflict) {
					summary.Conflict = true
					summary.HostedClaims[0].Conflict = true
					summary.HostedClaims[0].SMSReady = false
					summary.HostedClaims[0].VoiceReady = false
					if summary.HostedClaims[0].BlockingReason == "" {
						summary.HostedClaims[0].BlockingReason = "card_identity_ambiguous"
					}
				} else {
					active := summary.HostedClaims[0]
					summary.ActiveHosted = &active
				}
			}
		} else if len(summary.Claims) > 1 {
			summary.Conflict = true
		}
		result[cardID] = summary
	}
	return result
}

// HostedLines returns a deterministic sorted view of all live Agent-hosted line
// publications (including quarantined conflicts) at the current server time.
func (server *Server) HostedLines() []HostedLinePresence {
	claims := server.LiveCardClaims()
	var out []HostedLinePresence
	for _, summary := range claims {
		out = append(out, summary.HostedClaims...)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].LineID != out[j].LineID {
			return out[i].LineID < out[j].LineID
		}
		if out[i].AgentID != out[j].AgentID {
			return out[i].AgentID < out[j].AgentID
		}
		return out[i].Fence.RuntimeID < out[j].Fence.RuntimeID
	})
	return out
}

// ResolveHostedLine resolves one live, non-conflicted Agent-hosted line for
// canonical lineID and cardID. Returns ErrCardAmbiguous on any cross-transport
// or duplicate-runtime overlap, and ErrAgentOffline when not currently hosted.
func (server *Server) ResolveHostedLine(lineID, cardID string) (HostedLinePresence, error) {
	if err := telephony.ValidateDecimalICCID(cardID); err != nil {
		return HostedLinePresence{}, errors.New("invalid hosted card_id")
	}
	wantLineID, _ := hosted.CanonicalLineID(cardID)
	if strings.TrimSpace(lineID) != wantLineID {
		return HostedLinePresence{}, errors.New("hosted line_id does not match card_id")
	}
	summary, ok := server.LiveCardClaims()[cardID]
	if !ok || len(summary.HostedClaims) == 0 {
		return HostedLinePresence{}, ErrAgentOffline
	}
	if summary.Conflict {
		return summary.HostedClaims[0], ErrCardAmbiguous
	}
	if summary.ActiveHosted == nil {
		return HostedLinePresence{}, ErrAgentOffline
	}
	return *summary.ActiveHosted, nil
}

// checkHostedCardConflictOrHostOnly returns ErrCardAmbiguous if cardID has a
// hosted claim overlapping with any other claim, or ErrHostOnly if cardID is
// exclusively claimed by a host_only Agent-hosted line. Returns nil if cardID
// has no live hosted claim.
func (server *Server) checkHostedCardConflictOrHostOnly(cardID string) error {
	if server == nil || cardID == "" {
		return nil
	}
	summary, ok := server.LiveCardClaims()[cardID]
	if !ok || len(summary.HostedClaims) == 0 {
		return nil
	}
	if summary.Conflict {
		return ErrCardAmbiguous
	}
	if summary.HostedOnly {
		return ErrHostOnly
	}
	return nil
}
