package hosted

import (
	"fmt"
	"sort"
	"sync"
	"time"

	"github.com/lovitus/mdd-sim-gateway/go-runtime/telephony"
)

// PresenceState reflects the actionable live state of an Agent-hosted line.
type PresenceState string

const (
	PresenceReady    PresenceState = "ready"
	PresenceDegraded PresenceState = "degraded"
	PresenceOffline  PresenceState = "offline"
	PresenceConflict PresenceState = "conflict"
)

// Valid reports whether PresenceState is a recognized value.
func (p PresenceState) Valid() bool {
	switch p {
	case PresenceReady, PresenceDegraded, PresenceOffline, PresenceConflict:
		return true
	default:
		return false
	}
}

// LocalRuntimeInput describes one locally owned runtime observed on a hosting
// Agent before publication fencing and local duplicate-ICCID arbitration.
type LocalRuntimeInput struct {
	RuntimeID                 string
	RuntimeGeneration         string
	ReaderOwnershipGeneration uint64
	SIMSessionGeneration      uint64
	CardID                    string
	ProviderKind              telephony.ProviderKind
	DisplayName               string
	MSISDN                    string
	HostLabel                 string
	SMSReady                  bool
	VoiceReady                bool
	BlockingReason            string
}

// PublishedLine is one fenced hosted-line entry ready to be emitted in
// agentlink's hosted_line_report envelope.
type PublishedLine struct {
	LineID         string                 `json:"line_id"`
	CardID         string                 `json:"card_id"`
	ProviderKind   telephony.ProviderKind `json:"provider_kind"`
	DisplayName    string                 `json:"display_name,omitempty"`
	MSISDN         string                 `json:"msisdn,omitempty"`
	HostLabel      string                 `json:"host_label,omitempty"`
	PresenceState  PresenceState          `json:"presence_state"`
	SMSReady       bool                   `json:"sms_ready"`
	VoiceReady     bool                   `json:"voice_ready"`
	BlockingReason string                 `json:"blocking_reason,omitempty"`
	Fence          ExecutionFence         `json:"fence"`
}

// PublicationController manages one Agent's opt-in local-line publication
// state, monotonic publication revisions, local duplicate-ICCID conflict
// quarantine, and dispatch fence validation.
type PublicationController struct {
	mu                sync.Mutex
	agentID           string
	processGeneration string
	publishEnabled    bool
	revision          uint64
	runtimes          map[string]LocalRuntimeInput // keyed by RuntimeID
	published         map[string]PublishedLine     // keyed by RuntimeID
	updatedAt         time.Time
}

// NewPublicationController constructs a controller with publish_local_lines
// disabled by default (preserving stored local-only intent until opted in).
func NewPublicationController(agentID, processGeneration string) (*PublicationController, error) {
	if !telephony.IsValidIdentifier(agentID) {
		return nil, fmt.Errorf("%w: invalid agent_id", ErrInvalidFence)
	}
	if !telephony.IsValidIdentifier(processGeneration) {
		return nil, fmt.Errorf("%w: invalid process_generation", ErrInvalidFence)
	}
	return &PublicationController{
		agentID:           agentID,
		processGeneration: processGeneration,
		publishEnabled:    false,
		runtimes:          make(map[string]LocalRuntimeInput),
		published:         make(map[string]PublishedLine),
	}, nil
}

// SetPublishEnabled toggles opt-in hosted line publishing without mutating any
// hardware reader share policy.
func (c *PublicationController) SetPublishEnabled(enabled bool, now time.Time) uint64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.publishEnabled != enabled {
		c.publishEnabled = enabled
		c.revision++
		c.updatedAt = now
		c.recomputeLocked()
	}
	return c.revision
}

// PublishEnabled reports whether opt-in hosted line publishing is enabled.
func (c *PublicationController) PublishEnabled() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.publishEnabled
}

// UpsertRuntime updates one locally owned runtime and recomputes fenced
// publications (quarantining duplicate ICCIDs across local runtimes fail-closed).
func (c *PublicationController) UpsertRuntime(input LocalRuntimeInput, now time.Time) (uint64, error) {
	if !telephony.IsValidIdentifier(input.RuntimeID) {
		return 0, fmt.Errorf("%w: invalid runtime_id", ErrInvalidFence)
	}
	if !telephony.IsValidIdentifier(input.RuntimeGeneration) {
		return 0, fmt.Errorf("%w: invalid runtime_generation", ErrInvalidFence)
	}
	if err := telephony.ValidateDecimalICCID(input.CardID); err != nil {
		return 0, fmt.Errorf("%w: %w", ErrInvalidFence, err)
	}
	if err := input.ProviderKind.Validate(); err != nil {
		return 0, err
	}
	if input.ProviderKind.ExecutionKind() != telephony.ExecutionAgentHosted {
		return 0, fmt.Errorf("%w: provider_kind %q is not agent_hosted", ErrInvalidFence, input.ProviderKind)
	}

	c.mu.Lock()
	defer c.mu.Unlock()
	c.runtimes[input.RuntimeID] = input
	c.revision++
	c.updatedAt = now
	c.recomputeLocked()
	return c.revision, nil
}

// RemoveRuntime withdraws one local runtime from publication.
func (c *PublicationController) RemoveRuntime(runtimeID string, now time.Time) uint64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	if _, ok := c.runtimes[runtimeID]; !ok {
		return c.revision
	}
	delete(c.runtimes, runtimeID)
	c.revision++
	c.updatedAt = now
	c.recomputeLocked()
	return c.revision
}

// Snapshot returns the deterministic sorted list of published hosted lines and
// the current publication revision. When publish_local_lines is disabled, it
// returns an empty slice so zero hosted lines are advertised.
func (c *PublicationController) Snapshot() ([]PublishedLine, uint64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.publishEnabled || len(c.published) == 0 {
		return nil, c.revision
	}
	out := make([]PublishedLine, 0, len(c.published))
	for _, line := range c.published {
		out = append(out, line)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].LineID != out[j].LineID {
			return out[i].LineID < out[j].LineID
		}
		return out[i].Fence.RuntimeID < out[j].Fence.RuntimeID
	})
	return out, c.revision
}

// ValidateSMSDispatch checks whether an incoming remote SMS dispatch fenced by
// target may execute right now on this host.
func (c *PublicationController) ValidateSMSDispatch(target ExecutionFence) (PublishedLine, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.publishEnabled {
		return PublishedLine{}, ErrHostOffline
	}
	line, ok := c.published[target.RuntimeID]
	if !ok {
		if target.AgentID == c.agentID && target.ProcessGeneration != c.processGeneration {
			return PublishedLine{}, ErrGenerationMismatch
		}
		return PublishedLine{}, ErrHostOffline
	}
	if line.PresenceState == PresenceConflict {
		return line, ErrCardConflict
	}
	if !line.Fence.MatchesDispatch(target) {
		return line, ErrGenerationMismatch
	}
	if !line.SMSReady || line.PresenceState != PresenceReady {
		return line, ErrHostOffline
	}
	return line, nil
}

func (c *PublicationController) recomputeLocked() {
	clear(c.published)
	if !c.publishEnabled {
		return
	}

	// Count live runtimes per canonical decimal ICCID to quarantine local duplicates fail-closed.
	cardCounts := make(map[string]int, len(c.runtimes))
	for _, rt := range c.runtimes {
		cardCounts[rt.CardID]++
	}

	for rtID, rt := range c.runtimes {
		lineID := LineIDPrefix + rt.CardID
		fence := ExecutionFence{
			AgentID:                   c.agentID,
			ProcessGeneration:         c.processGeneration,
			RuntimeID:                 rt.RuntimeID,
			RuntimeGeneration:         rt.RuntimeGeneration,
			ReaderOwnershipGeneration: rt.ReaderOwnershipGeneration,
			SIMSessionGeneration:      rt.SIMSessionGeneration,
			CardID:                    rt.CardID,
			PublicationRevision:       c.revision,
		}
		pub := PublishedLine{
			LineID:         lineID,
			CardID:         rt.CardID,
			ProviderKind:   rt.ProviderKind,
			DisplayName:    rt.DisplayName,
			MSISDN:         rt.MSISDN,
			HostLabel:      rt.HostLabel,
			PresenceState:  PresenceReady,
			SMSReady:       rt.SMSReady,
			VoiceReady:     rt.VoiceReady,
			BlockingReason: rt.BlockingReason,
			Fence:          fence,
		}
		if cardCounts[rt.CardID] > 1 {
			pub.PresenceState = PresenceConflict
			pub.SMSReady = false
			pub.VoiceReady = false
			pub.BlockingReason = string(ErrCardConflict.Error())
		} else if !rt.SMSReady && !rt.VoiceReady {
			pub.PresenceState = PresenceDegraded
		}
		c.published[rtID] = pub
	}
}
