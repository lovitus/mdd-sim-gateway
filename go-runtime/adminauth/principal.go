package adminauth

import (
	"context"
	"errors"
)

const (
	RoleOwner  = "owner"
	RoleMember = "member"

	DefaultAccountID          = "default"
	BootstrapOwnerPrincipalID = "owner"
)

// ErrOwnerRequired indicates an authenticated non-owner principal attempted an
// owner-only endpoint or mutation.
var ErrOwnerRequired = errors.New("owner role required")

// PrincipalContext carries durable authorization identity alongside the
// ephemeral per-login Subject (which remains the single-session media owner).
type PrincipalContext struct {
	Subject       string `json:"-"`
	AccountID     string `json:"account_id"`
	PrincipalID   string `json:"principal_id"`
	Username      string `json:"username"`
	Role          string `json:"role"`
	GrantRevision uint64 `json:"grant_revision"`
}

// IsOwner reports whether this principal holds the durable owner role.
func (p PrincipalContext) IsOwner() bool {
	return p.Role == RoleOwner
}

// PrincipalDirectory backs multi-user principal lookup, member authentication,
// live grant_revision queries, and per-principal password updates while keeping
// auth.json 100% backward-compatible for the bootstrap owner.
type PrincipalDirectory interface {
	BootstrapOwnerIdentity() (accountID, principalID string, grantRevision uint64)
	AuthenticateMember(username, password string) (PrincipalContext, bool, error)
	LookupPrincipal(principalID string) (PrincipalContext, bool, error)
	ChangeMemberPassword(principalID, current, next string) error
}

type principalContextKey struct{}

// WithPrincipal attaches PrincipalContext to a request context.
func WithPrincipal(ctx context.Context, principal PrincipalContext) context.Context {
	return context.WithValue(ctx, principalContextKey{}, principal)
}

// PrincipalFromContext retrieves the authenticated PrincipalContext attached
// by adminauth middleware or browser session verification.
func PrincipalFromContext(ctx context.Context) (PrincipalContext, bool) {
	if ctx == nil {
		return PrincipalContext{}, false
	}
	pc, ok := ctx.Value(principalContextKey{}).(PrincipalContext)
	if !ok || pc.PrincipalID == "" || pc.Role == "" {
		return PrincipalContext{}, false
	}
	return pc, true
}

// PrincipalFromSession constructs a PrincipalContext from a validated Session.
func PrincipalFromSession(session Session) PrincipalContext {
	accountID := session.AccountID
	if accountID == "" {
		accountID = DefaultAccountID
	}
	principalID := session.PrincipalID
	if principalID == "" {
		principalID = BootstrapOwnerPrincipalID
	}
	role := session.Role
	if role == "" {
		role = RoleOwner
	}
	rev := session.GrantRevision
	if rev == 0 {
		rev = 1
	}
	return PrincipalContext{
		Subject:       session.Subject,
		AccountID:     accountID,
		PrincipalID:   principalID,
		Username:      session.Username,
		Role:          role,
		GrantRevision: rev,
	}
}
