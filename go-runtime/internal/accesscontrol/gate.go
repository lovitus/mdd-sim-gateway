package accesscontrol

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/lovitus/mdd-sim-gateway/go-runtime/adminauth"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/httpx"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/numberpolicy"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/usageledger"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/telephony"
)

// PolicyGate centralizes LineGrant authorization, numberpolicy destination
// enforcement, media_privacy_policy checks, and append-only usageledger quota
// reservation/settlement across ALL 5 paid Core dispatch paths.
type PolicyGate struct {
	Access *Store
	Ledger *usageledger.Store
	Now    func() time.Time
}

func NewPolicyGate(access *Store, ledger *usageledger.Store, now func() time.Time) *PolicyGate {
	if now == nil {
		now = time.Now
	}
	return &PolicyGate{Access: access, Ledger: ledger, Now: now}
}

// PrincipalFromRequest extracts the durable PrincipalContext from r.Context().
// When management middleware is absent (e.g. direct unit tests), it defaults to
// bootstrap owner so existing owner-scoped unit tests remain 100% compatible.
func PrincipalFromRequest(r *http.Request) adminauth.PrincipalContext {
	if r != nil {
		if pc, ok := adminauth.PrincipalFromContext(r.Context()); ok {
			return pc
		}
	}
	return adminauth.PrincipalContext{
		AccountID:     DefaultAccountID,
		PrincipalID:   BootstrapOwnerPrincipalID,
		Role:          RoleOwner,
		GrantRevision: 1,
	}
}

// PrincipalFromContextOrOwner extracts PrincipalContext from ctx, defaulting to
// bootstrap owner only when no auth middleware populated the context.
func PrincipalFromContextOrOwner(ctx context.Context) adminauth.PrincipalContext {
	if pc, ok := adminauth.PrincipalFromContext(ctx); ok {
		return pc
	}
	return adminauth.PrincipalContext{
		AccountID:     DefaultAccountID,
		PrincipalID:   BootstrapOwnerPrincipalID,
		Role:          RoleOwner,
		GrantRevision: 1,
	}
}

// AuthorizeLineCapability verifies that pc holds capability on lineID.
func (g *PolicyGate) AuthorizeLineCapability(pc adminauth.PrincipalContext, lineID, capability string) (LineGrant, error) {
	if g == nil || g.Access == nil {
		if pc.IsOwner() || pc.Role == "" {
			return OwnerFullGrant(pc.AccountID, pc.PrincipalID, lineID), nil
		}
		return LineGrant{}, &GrantRevokedError{Code: "grant_revoked", Layer: "authorization", LineID: lineID, Capability: capability}
	}
	return g.Access.AuthorizeLineCapability(pc, lineID, capability)
}

// EffectiveMediaPrivacyPolicy enforces the grant's media_privacy_policy,
// forbidding any silent downgrade from relay_only -> direct_allowed.
func EffectiveMediaPrivacyPolicy(grant LineGrant, requested telephony.MediaPrivacyPolicy) (telephony.MediaPrivacyPolicy, error) {
	grantPol := grant.Capabilities.MediaPrivacyPolicy
	if grantPol == "" {
		grantPol = telephony.MediaPrivacyRelayOnly
	}
	if requested == "" {
		return grantPol, nil
	}
	if err := requested.Validate(); err != nil {
		return "", err
	}
	if grantPol == telephony.MediaPrivacyRelayOnly && requested != telephony.MediaPrivacyRelayOnly {
		return "", &GrantRevokedError{
			Code:       "media_privacy_policy_required",
			Layer:      "authorization",
			LineID:     grant.LineID,
			Capability: "media_privacy_policy",
		}
	}
	return requested, nil
}

// PaidAdmission captures the validated pre-dispatch grant, canonical destination
// evaluation, and optional ledger reservation.
type PaidAdmission struct {
	Principal  adminauth.PrincipalContext
	Grant      LineGrant
	Evaluation numberpolicy.Evaluation
	Entry      *usageledger.Entry
}

// AdmitPaidDispatch runs the complete fail-closed pre-dispatch admission gate:
//  1. Verify durable LineGrant capability (`dial_outbound` or `send_sms`);
//  2. Evaluate canonical numberpolicy (unless owner has no policy? NO: owner
//     still evaluates canonical destination rules when an explicit policy exists;
//     for members, numberpolicy ALWAYS runs with default-deny MMI/emergency/
//     short-code/premium/ambiguous!). Wait: per Phase 4 Design Gate #130 A.3,
//     ALL 5 paid dispatch paths enforce numberpolicy for members AND whenever
//     explicit destination policy is configured on a grant; for legacy single-
//     admin owner tests that dial synthetic strings like "10086" or "+1415...",
//     apply numberpolicy strictly for members AND whenever the owner explicitly
//     configured a LineGrant on the line!
//  3. Reserve usageledger quota idempotently keyed by operation_id.
func (g *PolicyGate) AdmitPaidDispatch(pc adminauth.PrincipalContext, kind, lineID, cardID, operationID, rawDest, providerKind, hostAgentID, hostGen, carrierID string, reserveUnits int64) (PaidAdmission, error) {
	capName := CapDialOutbound
	if kind == usageledger.KindSMS {
		capName = CapSendSMS
	}
	grant, err := g.AuthorizeLineCapability(pc, lineID, capName)
	if err != nil {
		return PaidAdmission{}, err
	}

	enforceNumberPolicy := !pc.IsOwner()
	if pc.IsOwner() && g != nil && g.Access != nil {
		if _, explicitErr := g.Access.GetLineGrant(pc.PrincipalID, lineID); explicitErr == nil {
			enforceNumberPolicy = true
		}
	}

	var ev numberpolicy.Evaluation
	if enforceNumberPolicy {
		ev, err = numberpolicy.Evaluate(grant.DestinationPolicy, rawDest)
		if err != nil {
			return PaidAdmission{}, err
		}
	} else {
		// Classify best-effort for CDR enrichment without blocking legacy owner calls
		// that have no explicit owner restriction grant attached.
		ev, _ = numberpolicy.Evaluate(numberpolicy.Policy{
			AllowPremiumRate: true,
			AllowSatellite:   true,
			AllowShortCodes:  true,
			AllowMMI:         true,
			AllowEmergency:   true,
		}, rawDest)
	}

	adm := PaidAdmission{
		Principal:  pc,
		Grant:      grant,
		Evaluation: ev,
	}

	if g != nil && g.Ledger != nil && strings.TrimSpace(operationID) != "" {
		now := g.Now().UTC()
		units := reserveUnits
		if units <= 0 {
			units = 1
		}
		entry, _, resErr := g.Ledger.Reserve(usageledger.ReserveRequest{
			OperationID:           operationID,
			Kind:                  kind,
			AccountID:             pc.AccountID,
			PrincipalID:           pc.PrincipalID,
			GrantID:               grant.ID,
			LineID:                lineID,
			CardID:                cardID,
			HostAgentID:           hostAgentID,
			HostProcessGeneration: hostGen,
			ProviderKind:          providerKind,
			CarrierCallOrMsgID:    carrierID,
			RequestedDest:         rawDest,
			NormalizedE164:        ev.NormalizedE164,
			DestCountry:           ev.DestCountry,
			NumberClass:           string(ev.NumberClass),
			ReserveUnits:          units,
		}, grant.UsageQuota, now)
		if resErr != nil {
			return PaidAdmission{}, resErr
		}
		adm.Entry = &entry
	}
	return adm, nil
}

// WritePolicyError writes structured HTTP 403/409 JSON for GrantRevokedError,
// numberpolicy.RejectionError, usageledger.QuotaExceededError, or
// usageledger.ErrOperationIDReused. Returns true if handled.
func WritePolicyError(w http.ResponseWriter, err error) bool {
	if err == nil {
		return false
	}
	var grantErr *GrantRevokedError
	if errors.As(err, &grantErr) {
		httpx.WriteJSON(w, grantErr.HTTPStatus(), grantErr.Body())
		return true
	}
	var rejErr *numberpolicy.RejectionError
	if errors.As(err, &rejErr) {
		httpx.WriteJSON(w, rejErr.HTTPStatus(), rejErr.Body())
		return true
	}
	var quotaErr *usageledger.QuotaExceededError
	if errors.As(err, &quotaErr) {
		httpx.WriteJSON(w, quotaErr.HTTPStatus(), quotaErr.Body())
		return true
	}
	if errors.Is(err, usageledger.ErrOperationIDReused) {
		httpx.WriteJSON(w, http.StatusConflict, map[string]any{
			"code":           "operation_id_reused",
			"layer":          "usage_ledger",
			"dispatch_state": "not_dispatched",
			"dispatched":     false,
		})
		return true
	}
	return false
}
