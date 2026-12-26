// Package accesscontrol owns durable multi-user Accounts, Principals, and
// per-line LineGrants stored in access-control.db (0600), along with atomic
// grant_revision increments, synchronous revocation callbacks, and a redacted
// backup export that NEVER includes password salts or password hashes.
package accesscontrol

import (
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/lovitus/mdd-sim-gateway/go-runtime/adminauth"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/numberpolicy"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/usageledger"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/telephony"
	bolt "go.etcd.io/bbolt"
	"golang.org/x/crypto/scrypt"
)

const (
	SchemaVersion = 1

	RoleOwner  = adminauth.RoleOwner
	RoleMember = adminauth.RoleMember

	DefaultAccountID          = adminauth.DefaultAccountID
	BootstrapOwnerPrincipalID = adminauth.BootstrapOwnerPrincipalID

	HistoryScopeOwnOnly = "own_only"
	HistoryScopeLineAll = "line_all"

	CapViewAvailability    = "view_availability"
	CapDialOutbound        = "dial_outbound"
	CapReceiveIncomingRing = "receive_incoming_ring"
	CapAnswerIncoming      = "answer_incoming"
	CapSendSMS             = "send_sms"
	CapReadReceivedSMS     = "read_received_sms"
	CapViewHistory         = "view_history"
)

var (
	bucketAccounts   = []byte("accounts-v1")
	bucketPrincipals = []byte("principals-v1")
	bucketUsernames  = []byte("usernames-v1")
	bucketGrants     = []byte("line-grants-v1")

	ErrNotFound          = errors.New("access control record not found")
	ErrAlreadyExists     = errors.New("username or principal already exists")
	ErrInvalidInput      = errors.New("invalid access control input")
	ErrProtectedPrincipal = errors.New("bootstrap owner principal cannot be disabled or deleted")
	ErrGrantRevoked      = errors.New("line grant is missing or revoked")
)

// Account groups principals (default family/owner group; ready for multi-tenant).
type Account struct {
	ID        string    `json:"id"`
	Name      string    `json:"name"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
}

// Principal is a durable user identity separate from ephemeral login sessions.
type Principal struct {
	ID             string    `json:"id"`
	AccountID      string    `json:"account_id"`
	Username       string    `json:"username"`
	DisplayName    string    `json:"display_name,omitempty"`
	Role           string    `json:"role"` // "owner" | "member"
	Disabled       bool      `json:"disabled"`
	BootstrapOwner bool      `json:"bootstrap_owner,omitempty"`
	GrantRevision  uint64    `json:"grant_revision"`
	PasswordEpoch  uint64    `json:"password_epoch,omitempty"`
	CreatedAt      time.Time `json:"created_at"`
	UpdatedAt      time.Time `json:"updated_at"`
}

// storedPrincipal is persisted in BoltDB; password credentials are NEVER
// marshaled onto Principal or RedactedBackup.
type storedPrincipal struct {
	Principal
	PasswordSalt string `json:"password_salt,omitempty"`
	PasswordHash string `json:"password_hash,omitempty"`
}

// LineCapabilities represents all 8 independent per-line grant capabilities.
// ReadReceivedSMS is strictly independent from SendSMS (default false) to
// prevent silent OTP exposure.
type LineCapabilities struct {
	ViewAvailability    bool                         `json:"view_availability"`
	DialOutbound        bool                         `json:"dial_outbound"`
	ReceiveIncomingRing bool                         `json:"receive_incoming_ring"`
	AnswerIncoming      bool                         `json:"answer_incoming"`
	SendSMS             bool                         `json:"send_sms"`
	ReadReceivedSMS     bool                         `json:"read_received_sms"`
	ViewHistory         string                       `json:"view_history"`         // "own_only" | "line_all"
	MediaPrivacyPolicy  telephony.MediaPrivacyPolicy `json:"media_privacy_policy"` // "relay_only" (default for member) | "direct_allowed"
}

// Normalize applies fail-closed defaults for member vs owner grants.
func (c *LineCapabilities) Normalize(role string) error {
	if c == nil {
		return nil
	}
	scope := strings.TrimSpace(c.ViewHistory)
	switch scope {
	case "", "own", HistoryScopeOwnOnly:
		c.ViewHistory = HistoryScopeOwnOnly
	case HistoryScopeLineAll:
		c.ViewHistory = HistoryScopeLineAll
	default:
		return fmt.Errorf("%w: invalid view_history %q", ErrInvalidInput, scope)
	}
	if c.MediaPrivacyPolicy == "" {
		if role == RoleOwner {
			c.MediaPrivacyPolicy = telephony.MediaPrivacyDirectAllowed
		} else {
			c.MediaPrivacyPolicy = telephony.MediaPrivacyRelayOnly
		}
	}
	if err := c.MediaPrivacyPolicy.Validate(); err != nil {
		return fmt.Errorf("%w: %v", ErrInvalidInput, err)
	}
	return nil
}

// Has reports whether a single named capability is enabled.
func (c LineCapabilities) Has(capName string) bool {
	switch capName {
	case CapViewAvailability:
		return c.ViewAvailability || c.DialOutbound || c.ReceiveIncomingRing || c.AnswerIncoming || c.SendSMS || c.ReadReceivedSMS
	case CapDialOutbound:
		return c.DialOutbound
	case CapReceiveIncomingRing:
		return c.ReceiveIncomingRing || c.AnswerIncoming
	case CapAnswerIncoming:
		return c.AnswerIncoming
	case CapSendSMS:
		return c.SendSMS
	case CapReadReceivedSMS:
		return c.ReadReceivedSMS
	case CapViewHistory:
		return c.ViewHistory == HistoryScopeOwnOnly || c.ViewHistory == HistoryScopeLineAll
	default:
		return false
	}
}

// LineGrant binds one Principal to one specific LineID with fine-grained
// capabilities, destination country policy, and usage quotas.
type LineGrant struct {
	ID                string                  `json:"id"`
	AccountID         string                  `json:"account_id"`
	PrincipalID       string                  `json:"principal_id"`
	LineID            string                  `json:"line_id"`
	Capabilities      LineCapabilities        `json:"capabilities"`
	DestinationPolicy numberpolicy.Policy     `json:"destination_policy"`
	UsageQuota        usageledger.QuotaLimits `json:"usage_quota"`
	CreatedAt         time.Time               `json:"created_at"`
	UpdatedAt         time.Time               `json:"updated_at"`
}

// OwnerFullGrant returns the authoritative synthetic full-capability grant
// applied to owner principals (direct_allowed, line_all, read_received_sms).
func OwnerFullGrant(accountID, principalID, lineID string) LineGrant {
	if accountID == "" {
		accountID = DefaultAccountID
	}
	if principalID == "" {
		principalID = BootstrapOwnerPrincipalID
	}
	return LineGrant{
		ID:          "owner-implicit-" + lineID,
		AccountID:   accountID,
		PrincipalID: principalID,
		LineID:      lineID,
		Capabilities: LineCapabilities{
			ViewAvailability:    true,
			DialOutbound:        true,
			ReceiveIncomingRing: true,
			AnswerIncoming:      true,
			SendSMS:             true,
			ReadReceivedSMS:     true,
			ViewHistory:         HistoryScopeLineAll,
			MediaPrivacyPolicy:  telephony.MediaPrivacyDirectAllowed,
		},
	}
}

// RevocationEvent notifies Core's WS/media/signaling/TURN/call layers
// synchronously whenever a principal is disabled or a grant is revoked/downgraded.
type RevocationEvent struct {
	AccountID         string
	PrincipalID       string
	LineID            string // empty if whole principal disabled/deleted
	GrantRevision     uint64
	PrincipalDisabled bool
	HangupActiveCalls bool
	RevokeMedia       bool
}

// GrantRevokedError produces the structured HTTP 403 JSON payload for member
// authorization denials.
type GrantRevokedError struct {
	Code       string `json:"code"`
	Layer      string `json:"layer"`
	LineID     string `json:"line_id,omitempty"`
	Capability string `json:"capability,omitempty"`
}

func (e *GrantRevokedError) Error() string {
	return fmt.Sprintf("%s (line=%s cap=%s)", e.Code, e.LineID, e.Capability)
}

func (e *GrantRevokedError) HTTPStatus() int { return http.StatusForbidden }

func (e *GrantRevokedError) Body() map[string]any {
	code := e.Code
	if code == "" {
		code = "grant_revoked"
	}
	body := map[string]any{
		"code":           code,
		"layer":          "authorization",
		"dispatch_state": "not_dispatched",
		"dispatched":     false,
		"retryable":      false,
	}
	if e.LineID != "" {
		body["line_id"] = e.LineID
	}
	if e.Capability != "" {
		body["capability"] = e.Capability
	}
	return body
}

// Store persists Accounts, Principals, and LineGrants in access-control.db (0600).
type Store struct {
	db        *bolt.DB
	now       func() time.Time
	closeOnce sync.Once
	closeErr  error

	cbMu         sync.RWMutex
	onRevocation []func(RevocationEvent)
}

// Open opens or initializes access-control.db with strict 0600 permissions.
func Open(path string, timeout time.Duration) (*Store, error) {
	path = strings.TrimSpace(path)
	if path == "" || timeout <= 0 {
		return nil, errors.New("invalid access control store configuration")
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, err
	}
	db, err := bolt.Open(path, 0o600, &bolt.Options{Timeout: timeout})
	if err != nil {
		return nil, err
	}
	if err := db.Update(func(tx *bolt.Tx) error {
		for _, b := range [][]byte{bucketAccounts, bucketPrincipals, bucketUsernames, bucketGrants} {
			if _, err := tx.CreateBucketIfNotExists(b); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		return nil, errors.Join(err, db.Close())
	}
	if err := os.Chmod(path, 0o600); err != nil {
		return nil, errors.Join(err, db.Close())
	}
	return &Store{db: db, now: time.Now}, nil
}

func (s *Store) Close() error {
	if s == nil {
		return nil
	}
	s.closeOnce.Do(func() {
		s.closeErr = s.db.Close()
	})
	return s.closeErr
}

// OnRevocation registers a synchronous callback invoked outside BoltDB locks
// whenever a principal is disabled/deleted or a grant is revoked/downgraded.
func (s *Store) OnRevocation(fn func(RevocationEvent)) {
	if s == nil || fn == nil {
		return
	}
	s.cbMu.Lock()
	s.onRevocation = append(s.onRevocation, fn)
	s.cbMu.Unlock()
}

func (s *Store) emitRevocation(ev RevocationEvent) {
	s.cbMu.RLock()
	cbs := append([]func(RevocationEvent){}, s.onRevocation...)
	s.cbMu.RUnlock()
	for _, fn := range cbs {
		fn(ev)
	}
}

// EnsureBootstrapOwner idempotently ensures the default Account and durable
// bootstrap owner Principal ("owner") matching auth.json's username.
func (s *Store) EnsureBootstrapOwner(username string) (Principal, error) {
	username = strings.TrimSpace(username)
	if username == "" {
		username = "admin"
	}
	now := s.now().UTC()
	var out Principal
	err := s.db.Update(func(tx *bolt.Tx) error {
		accBucket := tx.Bucket(bucketAccounts)
		if accBucket.Get([]byte(DefaultAccountID)) == nil {
			acc := Account{ID: DefaultAccountID, Name: "Default", CreatedAt: now, UpdatedAt: now}
			raw, err := json.Marshal(acc)
			if err != nil {
				return err
			}
			if err := accBucket.Put([]byte(DefaultAccountID), raw); err != nil {
				return err
			}
		}
		pBucket := tx.Bucket(bucketPrincipals)
		uBucket := tx.Bucket(bucketUsernames)
		if raw := pBucket.Get([]byte(BootstrapOwnerPrincipalID)); raw != nil {
			var sp storedPrincipal
			if err := json.Unmarshal(raw, &sp); err != nil {
				return err
			}
			if sp.Username != username {
				if sp.Username != "" {
					_ = uBucket.Delete([]byte(sp.Username))
				}
				sp.Username = username
				sp.UpdatedAt = now
			}
			sp.Role = RoleOwner
			sp.Disabled = false
			sp.BootstrapOwner = true
			if sp.GrantRevision == 0 {
				sp.GrantRevision = 1
			}
			if err := putStoredPrincipalTx(tx, sp); err != nil {
				return err
			}
			out = sp.Principal
			return nil
		}
		sp := storedPrincipal{
			Principal: Principal{
				ID:             BootstrapOwnerPrincipalID,
				AccountID:      DefaultAccountID,
				Username:       username,
				DisplayName:    username,
				Role:           RoleOwner,
				Disabled:       false,
				BootstrapOwner: true,
				GrantRevision:  1,
				CreatedAt:      now,
				UpdatedAt:      now,
			},
		}
		if err := putStoredPrincipalTx(tx, sp); err != nil {
			return err
		}
		out = sp.Principal
		return nil
	})
	return out, err
}

// BootstrapOwnerIdentity implements adminauth.PrincipalDirectory.
func (s *Store) BootstrapOwnerIdentity() (string, string, uint64) {
	if s == nil {
		return DefaultAccountID, BootstrapOwnerPrincipalID, 1
	}
	p, err := s.GetPrincipal(BootstrapOwnerPrincipalID)
	if err != nil {
		return DefaultAccountID, BootstrapOwnerPrincipalID, 1
	}
	rev := p.GrantRevision
	if rev == 0 {
		rev = 1
	}
	return p.AccountID, p.ID, rev
}

// AuthenticateMember implements adminauth.PrincipalDirectory using scrypt
// (N=1<<15, r=8, p=1) matching auth.json strength. Disabled members fail closed.
func (s *Store) AuthenticateMember(username, password string) (adminauth.PrincipalContext, bool, error) {
	if s == nil || !validUsername(username) || !validPassword(password) {
		return adminauth.PrincipalContext{}, false, nil
	}
	var sp storedPrincipal
	var found bool
	err := s.db.View(func(tx *bolt.Tx) error {
		id := tx.Bucket(bucketUsernames).Get([]byte(strings.TrimSpace(username)))
		if id == nil {
			return nil
		}
		raw := tx.Bucket(bucketPrincipals).Get(id)
		if raw == nil {
			return nil
		}
		if err := json.Unmarshal(raw, &sp); err != nil {
			return err
		}
		found = true
		return nil
	})
	if err != nil {
		return adminauth.PrincipalContext{}, false, err
	}
	if !found || sp.Disabled || sp.BootstrapOwner {
		return adminauth.PrincipalContext{}, false, nil
	}
	salt, err1 := hex.DecodeString(sp.PasswordSalt)
	hash, err2 := hex.DecodeString(sp.PasswordHash)
	if err1 != nil || err2 != nil || len(salt) != 16 || len(hash) != 32 {
		return adminauth.PrincipalContext{}, false, nil
	}
	derived, err := scrypt.Key([]byte(password), salt, 1<<15, 8, 1, 32)
	if err != nil {
		return adminauth.PrincipalContext{}, false, err
	}
	if subtle.ConstantTimeCompare(derived, hash) != 1 {
		return adminauth.PrincipalContext{}, false, nil
	}
	rev := sp.GrantRevision
	if rev == 0 {
		rev = 1
	}
	return adminauth.PrincipalContext{
		AccountID:     sp.AccountID,
		PrincipalID:   sp.ID,
		Username:      sp.Username,
		Role:          sp.Role,
		GrantRevision: rev,
	}, true, nil
}

// LookupPrincipal implements adminauth.PrincipalDirectory; disabled principals
// return found=false so active sessions terminate immediately.
func (s *Store) LookupPrincipal(principalID string) (adminauth.PrincipalContext, bool, error) {
	if s == nil || strings.TrimSpace(principalID) == "" {
		return adminauth.PrincipalContext{}, false, nil
	}
	p, err := s.GetPrincipal(principalID)
	if errors.Is(err, ErrNotFound) {
		return adminauth.PrincipalContext{}, false, nil
	}
	if err != nil {
		return adminauth.PrincipalContext{}, false, err
	}
	if p.Disabled {
		return adminauth.PrincipalContext{}, false, nil
	}
	rev := p.GrantRevision
	if rev == 0 {
		rev = 1
	}
	return adminauth.PrincipalContext{
		AccountID:     p.AccountID,
		PrincipalID:   p.ID,
		Username:      p.Username,
		Role:          p.Role,
		GrantRevision: rev,
	}, true, nil
}

// ChangeMemberPassword implements adminauth.PrincipalDirectory so a member
// updates ONLY their own password hash.
func (s *Store) ChangeMemberPassword(principalID, current, next string) error {
	if s == nil || !validPassword(current) || !validPassword(next) {
		return adminauth.ErrInvalidCredentials
	}
	principalID = strings.TrimSpace(principalID)
	if principalID == "" || principalID == BootstrapOwnerPrincipalID {
		return adminauth.ErrInvalidCredentials
	}
	var sp storedPrincipal
	err := s.db.View(func(tx *bolt.Tx) error {
		raw := tx.Bucket(bucketPrincipals).Get([]byte(principalID))
		if raw == nil {
			return ErrNotFound
		}
		return json.Unmarshal(raw, &sp)
	})
	if err != nil || sp.Disabled || sp.BootstrapOwner {
		return adminauth.ErrInvalidCredentials
	}
	oldSalt, err1 := hex.DecodeString(sp.PasswordSalt)
	oldHash, err2 := hex.DecodeString(sp.PasswordHash)
	if err1 != nil || err2 != nil || len(oldSalt) != 16 || len(oldHash) != 32 {
		return adminauth.ErrInvalidCredentials
	}
	derived, err := scrypt.Key([]byte(current), oldSalt, 1<<15, 8, 1, 32)
	if err != nil || subtle.ConstantTimeCompare(derived, oldHash) != 1 {
		return adminauth.ErrInvalidCredentials
	}
	newSalt, newHash, err := hashPassword(next)
	if err != nil {
		return err
	}
	now := s.now().UTC()
	return s.db.Update(func(tx *bolt.Tx) error {
		raw := tx.Bucket(bucketPrincipals).Get([]byte(principalID))
		if raw == nil {
			return ErrNotFound
		}
		var latest storedPrincipal
		if err := json.Unmarshal(raw, &latest); err != nil {
			return err
		}
		if latest.Disabled || latest.PasswordEpoch != sp.PasswordEpoch {
			return adminauth.ErrInvalidCredentials
		}
		latest.PasswordSalt = newSalt
		latest.PasswordHash = newHash
		latest.PasswordEpoch++
		latest.UpdatedAt = now
		return putStoredPrincipalTx(tx, latest)
	})
}

// CreatePrincipalRequest creates a new durable principal under Account("default").
type CreatePrincipalRequest struct {
	AccountID   string `json:"account_id,omitempty"`
	Username    string `json:"username"`
	DisplayName string `json:"display_name,omitempty"`
	Role        string `json:"role,omitempty"` // default "member"
	Password    string `json:"password"`
}

func (s *Store) CreatePrincipal(req CreatePrincipalRequest) (Principal, error) {
	username := strings.TrimSpace(req.Username)
	displayName := strings.TrimSpace(req.DisplayName)
	role := strings.TrimSpace(req.Role)
	if role == "" {
		role = RoleMember
	}
	accountID := strings.TrimSpace(req.AccountID)
	if accountID == "" {
		accountID = DefaultAccountID
	}
	if !validUsername(username) || !validPassword(req.Password) || (role != RoleMember && role != RoleOwner) || utf8.RuneCountInString(displayName) > 64 {
		return Principal{}, ErrInvalidInput
	}
	if displayName == "" {
		displayName = username
	}
	saltHex, hashHex, err := hashPassword(req.Password)
	if err != nil {
		return Principal{}, err
	}
	id, err := randomPrefixedID("usr-")
	if err != nil {
		return Principal{}, err
	}
	now := s.now().UTC()
	var out Principal
	err = s.db.Update(func(tx *bolt.Tx) error {
		if tx.Bucket(bucketUsernames).Get([]byte(username)) != nil {
			return ErrAlreadyExists
		}
		if tx.Bucket(bucketAccounts).Get([]byte(accountID)) == nil {
			acc := Account{ID: accountID, Name: accountID, CreatedAt: now, UpdatedAt: now}
			raw, err := json.Marshal(acc)
			if err != nil {
				return err
			}
			if err := tx.Bucket(bucketAccounts).Put([]byte(accountID), raw); err != nil {
				return err
			}
		}
		sp := storedPrincipal{
			Principal: Principal{
				ID:            id,
				AccountID:     accountID,
				Username:      username,
				DisplayName:   displayName,
				Role:          role,
				Disabled:      false,
				GrantRevision: 1,
				PasswordEpoch: 1,
				CreatedAt:     now,
				UpdatedAt:     now,
			},
			PasswordSalt: saltHex,
			PasswordHash: hashHex,
		}
		if err := putStoredPrincipalTx(tx, sp); err != nil {
			return err
		}
		out = sp.Principal
		return nil
	})
	return out, err
}

// UpdatePrincipalRequest modifies display_name, disabled state, or resets password.
type UpdatePrincipalRequest struct {
	DisplayName *string `json:"display_name,omitempty"`
	Disabled    *bool   `json:"disabled,omitempty"`
	NewPassword *string `json:"new_password,omitempty"`
}

func (s *Store) UpdatePrincipal(principalID string, req UpdatePrincipalRequest) (Principal, error) {
	principalID = strings.TrimSpace(principalID)
	if principalID == "" {
		return Principal{}, ErrInvalidInput
	}
	var newSalt, newHash string
	if req.NewPassword != nil {
		if !validPassword(*req.NewPassword) {
			return Principal{}, ErrInvalidInput
		}
		var err error
		newSalt, newHash, err = hashPassword(*req.NewPassword)
		if err != nil {
			return Principal{}, err
		}
	}
	if req.DisplayName != nil && utf8.RuneCountInString(strings.TrimSpace(*req.DisplayName)) > 64 {
		return Principal{}, ErrInvalidInput
	}
	now := s.now().UTC()
	var out Principal
	var revEvent *RevocationEvent
	err := s.db.Update(func(tx *bolt.Tx) error {
		raw := tx.Bucket(bucketPrincipals).Get([]byte(principalID))
		if raw == nil {
			return ErrNotFound
		}
		var sp storedPrincipal
		if err := json.Unmarshal(raw, &sp); err != nil {
			return err
		}
		if req.Disabled != nil && *req.Disabled && sp.BootstrapOwner {
			return ErrProtectedPrincipal
		}
		if req.NewPassword != nil && sp.BootstrapOwner {
			return ErrProtectedPrincipal
		}
		if req.DisplayName != nil {
			sp.DisplayName = strings.TrimSpace(*req.DisplayName)
		}
		becameDisabled := false
		if req.Disabled != nil && sp.Disabled != *req.Disabled {
			sp.Disabled = *req.Disabled
			sp.GrantRevision++
			if sp.Disabled {
				becameDisabled = true
			}
		}
		passwordReset := false
		if req.NewPassword != nil {
			sp.PasswordSalt = newSalt
			sp.PasswordHash = newHash
			sp.PasswordEpoch++
			passwordReset = true
		}
		sp.UpdatedAt = now
		if err := putStoredPrincipalTx(tx, sp); err != nil {
			return err
		}
		out = sp.Principal
		if becameDisabled || passwordReset {
			revEvent = &RevocationEvent{
				AccountID:         sp.AccountID,
				PrincipalID:       sp.ID,
				GrantRevision:     sp.GrantRevision,
				PrincipalDisabled: becameDisabled || passwordReset,
				HangupActiveCalls: becameDisabled,
				RevokeMedia:       becameDisabled,
			}
		}
		return nil
	})
	if err == nil && revEvent != nil {
		s.emitRevocation(*revEvent)
	}
	return out, err
}

// DeletePrincipal deletes a non-bootstrap principal and all of its LineGrants,
// firing a synchronous revocation event so sessions, WS, media, TURN, and
// active calls terminate immediately.
func (s *Store) DeletePrincipal(principalID string) error {
	principalID = strings.TrimSpace(principalID)
	if principalID == "" {
		return ErrInvalidInput
	}
	if principalID == BootstrapOwnerPrincipalID {
		return ErrProtectedPrincipal
	}
	var revEvent *RevocationEvent
	err := s.db.Update(func(tx *bolt.Tx) error {
		pBucket := tx.Bucket(bucketPrincipals)
		raw := pBucket.Get([]byte(principalID))
		if raw == nil {
			return ErrNotFound
		}
		var sp storedPrincipal
		if err := json.Unmarshal(raw, &sp); err != nil {
			return err
		}
		if sp.BootstrapOwner {
			return ErrProtectedPrincipal
		}
		_ = pBucket.Delete([]byte(principalID))
		_ = tx.Bucket(bucketUsernames).Delete([]byte(sp.Username))
		// Remove all grants for this principal.
		gBucket := tx.Bucket(bucketGrants)
		prefix := []byte(principalID + "\x00")
		cursor := gBucket.Cursor()
		var toDelete [][]byte
		for k, _ := cursor.Seek(prefix); k != nil && strings.HasPrefix(string(k), string(prefix)); k, _ = cursor.Next() {
			toDelete = append(toDelete, append([]byte(nil), k...))
		}
		for _, k := range toDelete {
			_ = gBucket.Delete(k)
		}
		revEvent = &RevocationEvent{
			AccountID:         sp.AccountID,
			PrincipalID:       sp.ID,
			GrantRevision:     sp.GrantRevision + 1,
			PrincipalDisabled: true,
			HangupActiveCalls: true,
			RevokeMedia:       true,
		}
		return nil
	})
	if err == nil && revEvent != nil {
		s.emitRevocation(*revEvent)
	}
	return err
}

func (s *Store) GetPrincipal(principalID string) (Principal, error) {
	var out Principal
	err := s.db.View(func(tx *bolt.Tx) error {
		raw := tx.Bucket(bucketPrincipals).Get([]byte(strings.TrimSpace(principalID)))
		if raw == nil {
			return ErrNotFound
		}
		var sp storedPrincipal
		if err := json.Unmarshal(raw, &sp); err != nil {
			return err
		}
		out = sp.Principal
		return nil
	})
	return out, err
}

func (s *Store) ListPrincipals() ([]Account, []Principal, error) {
	accounts := []Account{}
	principals := []Principal{}
	err := s.db.View(func(tx *bolt.Tx) error {
		if err := tx.Bucket(bucketAccounts).ForEach(func(_, v []byte) error {
			var acc Account
			if err := json.Unmarshal(v, &acc); err != nil {
				return err
			}
			accounts = append(accounts, acc)
			return nil
		}); err != nil {
			return err
		}
		return tx.Bucket(bucketPrincipals).ForEach(func(_, v []byte) error {
			var sp storedPrincipal
			if err := json.Unmarshal(v, &sp); err != nil {
				return err
			}
			principals = append(principals, sp.Principal)
			return nil
		})
	})
	sort.Slice(principals, func(i, j int) bool {
		if principals[i].BootstrapOwner != principals[j].BootstrapOwner {
			return principals[i].BootstrapOwner
		}
		return principals[i].Username < principals[j].Username
	})
	return accounts, principals, err
}

// UpsertLineGrantRequest creates or updates a principal's grant on one line.
type UpsertLineGrantRequest struct {
	PrincipalID       string                  `json:"principal_id"`
	LineID            string                  `json:"line_id"`
	Capabilities      LineCapabilities        `json:"capabilities"`
	DestinationPolicy numberpolicy.Policy     `json:"destination_policy"`
	UsageQuota        usageledger.QuotaLimits `json:"usage_quota"`
}

func (s *Store) UpsertLineGrant(req UpsertLineGrantRequest) (LineGrant, uint64, error) {
	principalID := strings.TrimSpace(req.PrincipalID)
	lineID := strings.TrimSpace(req.LineID)
	if principalID == "" || lineID == "" || strings.ContainsRune(principalID, '\x00') || strings.ContainsRune(lineID, '\x00') {
		return LineGrant{}, 0, ErrInvalidInput
	}
	if err := req.DestinationPolicy.Validate(); err != nil {
		return LineGrant{}, 0, fmt.Errorf("%w: %v", ErrInvalidInput, err)
	}
	if err := req.UsageQuota.Validate(); err != nil {
		return LineGrant{}, 0, fmt.Errorf("%w: %v", ErrInvalidInput, err)
	}

	now := s.now().UTC()
	var out LineGrant
	var newRev uint64
	var revEvent *RevocationEvent
	newGrantID, err := randomPrefixedID("grt-")
	if err != nil {
		return LineGrant{}, 0, err
	}

	err = s.db.Update(func(tx *bolt.Tx) error {
		pRaw := tx.Bucket(bucketPrincipals).Get([]byte(principalID))
		if pRaw == nil {
			return ErrNotFound
		}
		var sp storedPrincipal
		if err := json.Unmarshal(pRaw, &sp); err != nil {
			return err
		}
		caps := req.Capabilities
		if err := caps.Normalize(sp.Role); err != nil {
			return err
		}

		gBucket := tx.Bucket(bucketGrants)
		gKey := grantKey(principalID, lineID)
		var prev *LineGrant
		if existingRaw := gBucket.Get(gKey); existingRaw != nil {
			var g LineGrant
			if err := json.Unmarshal(existingRaw, &g); err == nil {
				prev = &g
			}
		}

		grant := LineGrant{
			ID:                newGrantID,
			AccountID:         sp.AccountID,
			PrincipalID:       principalID,
			LineID:            lineID,
			Capabilities:      caps,
			DestinationPolicy: req.DestinationPolicy,
			UsageQuota:        req.UsageQuota,
			CreatedAt:         now,
			UpdatedAt:         now,
		}
		if prev != nil {
			grant.ID = prev.ID
			grant.CreatedAt = prev.CreatedAt
		}
		rawGrant, err := json.Marshal(grant)
		if err != nil {
			return err
		}
		if err := gBucket.Put(gKey, rawGrant); err != nil {
			return err
		}
		sp.GrantRevision++
		sp.UpdatedAt = now
		if err := putStoredPrincipalTx(tx, sp); err != nil {
			return err
		}
		out = grant
		newRev = sp.GrantRevision

		voiceDowngraded := prev != nil &&
			((prev.Capabilities.DialOutbound && !caps.DialOutbound) ||
				(prev.Capabilities.AnswerIncoming && !caps.AnswerIncoming) ||
				(prev.Capabilities.MediaPrivacyPolicy == telephony.MediaPrivacyDirectAllowed && caps.MediaPrivacyPolicy == telephony.MediaPrivacyRelayOnly))
		revEvent = &RevocationEvent{
			AccountID:         sp.AccountID,
			PrincipalID:       sp.ID,
			LineID:            lineID,
			GrantRevision:     sp.GrantRevision,
			HangupActiveCalls: voiceDowngraded && !caps.DialOutbound && !caps.AnswerIncoming,
			RevokeMedia:       voiceDowngraded,
		}
		return nil
	})
	if err == nil && revEvent != nil {
		s.emitRevocation(*revEvent)
	}
	return out, newRev, err
}

// DeleteLineGrant removes a principal's LineGrant on lineID, bumps grant_revision,
// and synchronously fires revocation (WS push, media/signaling/TURN close, own-call hangup).
func (s *Store) DeleteLineGrant(principalID, lineID string) (uint64, error) {
	principalID = strings.TrimSpace(principalID)
	lineID = strings.TrimSpace(lineID)
	if principalID == "" || lineID == "" {
		return 0, ErrInvalidInput
	}
	now := s.now().UTC()
	var newRev uint64
	var revEvent *RevocationEvent
	err := s.db.Update(func(tx *bolt.Tx) error {
		pRaw := tx.Bucket(bucketPrincipals).Get([]byte(principalID))
		if pRaw == nil {
			return ErrNotFound
		}
		var sp storedPrincipal
		if err := json.Unmarshal(pRaw, &sp); err != nil {
			return err
		}
		gBucket := tx.Bucket(bucketGrants)
		gKey := grantKey(principalID, lineID)
		if gBucket.Get(gKey) == nil {
			return ErrNotFound
		}
		if err := gBucket.Delete(gKey); err != nil {
			return err
		}
		sp.GrantRevision++
		sp.UpdatedAt = now
		if err := putStoredPrincipalTx(tx, sp); err != nil {
			return err
		}
		newRev = sp.GrantRevision
		revEvent = &RevocationEvent{
			AccountID:         sp.AccountID,
			PrincipalID:       sp.ID,
			LineID:            lineID,
			GrantRevision:     sp.GrantRevision,
			HangupActiveCalls: true,
			RevokeMedia:       true,
		}
		return nil
	})
	if err == nil && revEvent != nil {
		s.emitRevocation(*revEvent)
	}
	return newRev, err
}

// GetLineGrant returns a principal's explicit grant on lineID (ErrNotFound if none).
func (s *Store) GetLineGrant(principalID, lineID string) (LineGrant, error) {
	var out LineGrant
	err := s.db.View(func(tx *bolt.Tx) error {
		raw := tx.Bucket(bucketGrants).Get(grantKey(strings.TrimSpace(principalID), strings.TrimSpace(lineID)))
		if raw == nil {
			return ErrNotFound
		}
		return json.Unmarshal(raw, &out)
	})
	return out, err
}

// ListLineGrants lists LineGrants filtered optionally by principalID and/or lineID.
func (s *Store) ListLineGrants(principalID, lineID string) ([]LineGrant, error) {
	principalID = strings.TrimSpace(principalID)
	lineID = strings.TrimSpace(lineID)
	grants := []LineGrant{}
	err := s.db.View(func(tx *bolt.Tx) error {
		return tx.Bucket(bucketGrants).ForEach(func(_, v []byte) error {
			var g LineGrant
			if err := json.Unmarshal(v, &g); err != nil {
				return err
			}
			if principalID != "" && g.PrincipalID != principalID {
				return nil
			}
			if lineID != "" && g.LineID != lineID {
				return nil
			}
			grants = append(grants, g)
			return nil
		})
	})
	sort.Slice(grants, func(i, j int) bool {
		if grants[i].PrincipalID != grants[j].PrincipalID {
			return grants[i].PrincipalID < grants[j].PrincipalID
		}
		return grants[i].LineID < grants[j].LineID
	})
	return grants, err
}

// EffectiveGrants returns the authorized line_id -> LineGrant map and live
// grant_revision for a principal. Disabled principals return an empty map.
func (s *Store) EffectiveGrants(principalID string) (map[string]LineGrant, uint64, bool, error) {
	principalID = strings.TrimSpace(principalID)
	out := make(map[string]LineGrant)
	var rev uint64
	var active bool
	err := s.db.View(func(tx *bolt.Tx) error {
		pRaw := tx.Bucket(bucketPrincipals).Get([]byte(principalID))
		if pRaw == nil {
			return nil
		}
		var sp storedPrincipal
		if err := json.Unmarshal(pRaw, &sp); err != nil {
			return err
		}
		rev = sp.GrantRevision
		if rev == 0 {
			rev = 1
		}
		if sp.Disabled {
			return nil
		}
		active = true
		prefix := []byte(principalID + "\x00")
		cursor := tx.Bucket(bucketGrants).Cursor()
		for k, v := cursor.Seek(prefix); k != nil && strings.HasPrefix(string(k), string(prefix)); k, v = cursor.Next() {
			var g LineGrant
			if err := json.Unmarshal(v, &g); err != nil {
				return err
			}
			out[g.LineID] = g
		}
		return nil
	})
	return out, rev, active, err
}

// AuthorizeLineCapability verifies that pc holds the requested capability on
// lineID. Owners automatically receive OwnerFullGrant (optionally overlaying an
// explicit owner policy if one was configured). Members fail closed with
// *GrantRevokedError if disabled, ungranted, or lacking the capability.
func (s *Store) AuthorizeLineCapability(pc adminauth.PrincipalContext, lineID, capability string) (LineGrant, error) {
	lineID = strings.TrimSpace(lineID)
	if lineID == "" {
		return LineGrant{}, &GrantRevokedError{Code: "grant_revoked", Layer: "authorization", Capability: capability}
	}
	if pc.IsOwner() {
		grant := OwnerFullGrant(pc.AccountID, pc.PrincipalID, lineID)
		// If owner explicitly attached a line grant (e.g. destination policy / quota), inherit its policy/quota while preserving owner capabilities.
		if s != nil {
			if explicit, err := s.GetLineGrant(pc.PrincipalID, lineID); err == nil {
				grant.ID = explicit.ID
				grant.DestinationPolicy = explicit.DestinationPolicy
				grant.UsageQuota = explicit.UsageQuota
			}
		}
		return grant, nil
	}
	if s == nil || pc.PrincipalID == "" {
		return LineGrant{}, &GrantRevokedError{Code: "grant_revoked", Layer: "authorization", LineID: lineID, Capability: capability}
	}
	p, err := s.GetPrincipal(pc.PrincipalID)
	if err != nil || p.Disabled {
		return LineGrant{}, &GrantRevokedError{Code: "grant_revoked", Layer: "authorization", LineID: lineID, Capability: capability}
	}
	grant, err := s.GetLineGrant(pc.PrincipalID, lineID)
	if err != nil {
		return LineGrant{}, &GrantRevokedError{Code: "grant_revoked", Layer: "authorization", LineID: lineID, Capability: capability}
	}
	if capability != "" && !grant.Capabilities.Has(capability) {
		return LineGrant{}, &GrantRevokedError{Code: "grant_revoked", Layer: "authorization", LineID: lineID, Capability: capability}
	}
	return grant, nil
}

// BackupRedacted exports a consistent redacted JSON document suitable for
// systembackup zips. Password salts and password hashes are strictly EXCLUDED.
func (s *Store) BackupRedacted() ([]byte, error) {
	if s == nil {
		return nil, errors.New("access control store is nil")
	}
	accounts, principals, err := s.ListPrincipals()
	if err != nil {
		return nil, err
	}
	grants, err := s.ListLineGrants("", "")
	if err != nil {
		return nil, err
	}
	doc := struct {
		SchemaVersion int         `json:"schema_version"`
		ExportedAt    time.Time   `json:"exported_at"`
		Redacted      bool        `json:"redacted"`
		Accounts      []Account   `json:"accounts"`
		Principals    []Principal `json:"principals"`
		Grants        []LineGrant `json:"grants"`
	}{
		SchemaVersion: SchemaVersion,
		ExportedAt:    s.now().UTC(),
		Redacted:      true,
		Accounts:      accounts,
		Principals:    principals,
		Grants:        grants,
	}
	return json.MarshalIndent(doc, "", "  ")
}

func grantKey(principalID, lineID string) []byte {
	return []byte(principalID + "\x00" + lineID)
}

func putStoredPrincipalTx(tx *bolt.Tx, sp storedPrincipal) error {
	raw, err := json.Marshal(sp)
	if err != nil {
		return err
	}
	if err := tx.Bucket(bucketPrincipals).Put([]byte(sp.ID), raw); err != nil {
		return err
	}
	return tx.Bucket(bucketUsernames).Put([]byte(sp.Username), []byte(sp.ID))
}

func hashPassword(password string) (string, string, error) {
	salt := make([]byte, 16)
	if _, err := rand.Read(salt); err != nil {
		return "", "", err
	}
	hash, err := scrypt.Key([]byte(password), salt, 1<<15, 8, 1, 32)
	if err != nil {
		return "", "", err
	}
	return hex.EncodeToString(salt), hex.EncodeToString(hash), nil
}

func randomPrefixedID(prefix string) (string, error) {
	buf := make([]byte, 12)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return prefix + hex.EncodeToString(buf), nil
}

func validUsername(u string) bool {
	u = strings.TrimSpace(u)
	if u == "" || !utf8.ValidString(u) || utf8.RuneCountInString(u) > 64 {
		return false
	}
	for _, r := range u {
		if r <= 0x20 || r == 0x7f {
			return false
		}
	}
	return true
}

func validPassword(p string) bool {
	return utf8.ValidString(p) && utf8.RuneCountInString(p) > 0 && utf8.RuneCountInString(p) <= 256
}
