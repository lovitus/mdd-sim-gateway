// Package turnrelay implements MDD's controlled TURN REST HMAC-SHA1
// credential minting and supervised pion/turn/v5 relay server with
// allocation-level revocation, per-endpoint/call/account allocation and
// bandwidth quotas, and multi-layer private/infrastructure IP blocking.
package turnrelay

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha1"
	"encoding/base64"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/pion/turn/v5"
)

const (
	// MaxCredentialTTL caps ephemeral TURN REST credentials at 10 minutes.
	MaxCredentialTTL = 10 * time.Minute
	// DefaultCredentialTTL is the standard call-scoped TURN credential lifetime.
	DefaultCredentialTTL = 10 * time.Minute
	// DefaultRealm is the TURN authentication realm.
	DefaultRealm = "mdd-relay"
)

// ICEServerDescriptor is the browser/Agent-compatible ICE server config
// delivered ONLY in private per-call admission/signaling responses (NEVER in
// /v1/browser/ws or /v1/mobile/ws).
type ICEServerDescriptor struct {
	URLs       []string  `json:"urls"`
	Username   string    `json:"username,omitempty"`
	Credential string    `json:"credential,omitempty"`
	ExpiresAt  time.Time `json:"expires_at,omitempty"`
}

// CredentialGrant tracks one minted per-call, per-endpoint TURN credential.
// OpaqueEndpointID contains zero PII, ICCID, phone number, or IP address.
type CredentialGrant struct {
	OpaqueEndpointID string
	Username         string
	CallID           string
	AccountID        string
	EndpointRole     string // "caller" or "host"
	MediaSessionID   string
	ExpiresAt        time.Time
	Revoked          bool
}

// CredentialMinter mints coturn- and pion/turn/v5-compatible TURN REST
// HMAC-SHA1 credentials (<unix_expires>:<opaque_per_call_endpoint_id>) and
// tracks active call-scoped grants for immediate server-side revocation.
type CredentialMinter struct {
	secret []byte
	realm  string
	urls   []string
	now    func() time.Time

	mu     sync.RWMutex
	grants map[string]*CredentialGrant // OpaqueEndpointID -> *CredentialGrant
}

// NewCredentialMinter creates a CredentialMinter backed by a >=32-byte shared
// secret. If urls is empty, credentials can still be minted for embedded tests.
func NewCredentialMinter(sharedSecret, realm string, urls []string, now func() time.Time) (*CredentialMinter, error) {
	if len(sharedSecret) < 32 {
		return nil, errors.New("TURN shared secret must be at least 32 bytes")
	}
	if strings.TrimSpace(realm) == "" {
		realm = DefaultRealm
	}
	if now == nil {
		now = time.Now
	}
	cpURLs := append([]string(nil), urls...)
	return &CredentialMinter{
		secret: []byte(sharedSecret),
		realm:  strings.TrimSpace(realm),
		urls:   cpURLs,
		now:    now,
		grants: make(map[string]*CredentialGrant),
	}, nil
}

// Realm returns the configured TURN realm.
func (m *CredentialMinter) Realm() string { return m.realm }

// URLs returns a copy of the configured TURN/TURNS URLs.
func (m *CredentialMinter) URLs() []string { return append([]string(nil), m.urls...) }

// SetURLs updates advertised TURN URLs (e.g. after binding ephemeral test ports).
func (m *CredentialMinter) SetURLs(urls []string) {
	m.mu.Lock()
	m.urls = append([]string(nil), urls...)
	m.mu.Unlock()
}

// MintEndpointCredential issues one short-lived TURN REST HMAC-SHA1 credential
// bound to an opaque per-call, per-endpoint identifier (never containing PII).
func (m *CredentialMinter) MintEndpointCredential(callID, accountID, mediaSessionID, endpointRole string, ttl time.Duration) (CredentialGrant, ICEServerDescriptor, error) {
	if strings.TrimSpace(callID) == "" || (endpointRole != "caller" && endpointRole != "host") {
		return CredentialGrant{}, ICEServerDescriptor{}, errors.New("invalid TURN credential request")
	}
	if strings.TrimSpace(accountID) == "" {
		accountID = "default"
	}
	if ttl <= 0 {
		ttl = DefaultCredentialTTL
	}
	if ttl > MaxCredentialTTL {
		ttl = MaxCredentialTTL
	}

	opaqueID, err := randomOpaqueID()
	if err != nil {
		return CredentialGrant{}, ICEServerDescriptor{}, err
	}
	now := m.now().UTC()
	expiresAt := now.Add(ttl).Truncate(time.Second)
	if !expiresAt.After(now) {
		expiresAt = now.Add(time.Second).Truncate(time.Second)
	}
	username := fmt.Sprintf("%d:%s", expiresAt.Unix(), opaqueID)
	password := computeTURNRESTPassword(m.secret, username)

	grant := CredentialGrant{
		OpaqueEndpointID: opaqueID,
		Username:         username,
		CallID:           strings.TrimSpace(callID),
		AccountID:        strings.TrimSpace(accountID),
		EndpointRole:     endpointRole,
		MediaSessionID:   strings.TrimSpace(mediaSessionID),
		ExpiresAt:        expiresAt,
	}

	m.mu.Lock()
	m.purgeExpiredLocked(now)
	gCopy := grant
	m.grants[opaqueID] = &gCopy
	urls := append([]string(nil), m.urls...)
	m.mu.Unlock()

	desc := ICEServerDescriptor{
		URLs:       urls,
		Username:   username,
		Credential: password,
		ExpiresAt:  expiresAt,
	}
	return grant, desc, nil
}

// Lookup returns a copy of the grant for opaqueEndpointID.
func (m *CredentialMinter) Lookup(opaqueEndpointID string) (CredentialGrant, bool) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	g, ok := m.grants[opaqueEndpointID]
	if !ok {
		return CredentialGrant{}, false
	}
	return *g, true
}

// RevokeEndpoint marks one endpoint grant revoked.
func (m *CredentialMinter) RevokeEndpoint(opaqueEndpointID string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	g, ok := m.grants[opaqueEndpointID]
	if !ok {
		return false
	}
	g.Revoked = true
	return true
}

// RevokeCall marks all grants for callID revoked and returns their opaque IDs.
func (m *CredentialMinter) RevokeCall(callID string) []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	var revoked []string
	for id, g := range m.grants {
		if g.CallID == callID {
			g.Revoked = true
			revoked = append(revoked, id)
		}
	}
	return revoked
}

// RevokeAccount marks all grants for accountID revoked and returns their opaque IDs.
func (m *CredentialMinter) RevokeAccount(accountID string) []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	var revoked []string
	for id, g := range m.grants {
		if g.AccountID == accountID {
			g.Revoked = true
			revoked = append(revoked, id)
		}
	}
	return revoked
}

// AuthHandler returns a pion/turn/v5.AuthHandler that validates TURN REST
// HMAC-SHA1 timestamps, rejects revoked/expired grants, and returns the
// opaqueEndpointID as userID so RelayAddressGenerator tracks allocations cleanly.
func (m *CredentialMinter) AuthHandler() turn.AuthHandler {
	return func(ra *turn.RequestAttributes) (string, []byte, bool) {
		if ra == nil || ra.Username == "" || ra.Realm != m.realm {
			return "", nil, false
		}
		sep := strings.IndexByte(ra.Username, ':')
		if sep <= 0 || sep+1 >= len(ra.Username) {
			return "", nil, false
		}
		expUnix, err := strconv.ParseInt(ra.Username[:sep], 10, 64)
		if err != nil {
			return "", nil, false
		}
		opaqueID := ra.Username[sep+1:]
		now := m.now().UTC()
		if now.Unix() >= expUnix {
			return "", nil, false
		}

		m.mu.RLock()
		grant, ok := m.grants[opaqueID]
		valid := ok && !grant.Revoked && grant.Username == ra.Username && now.Before(grant.ExpiresAt)
		m.mu.RUnlock()
		if !valid {
			return "", nil, false
		}

		password := computeTURNRESTPassword(m.secret, ra.Username)
		key := turn.GenerateAuthKey(ra.Username, ra.Realm, password)
		return opaqueID, key, true
	}
}

func (m *CredentialMinter) purgeExpiredLocked(now time.Time) {
	cutoff := now.Add(-time.Minute)
	for id, g := range m.grants {
		if g.ExpiresAt.Before(cutoff) {
			delete(m.grants, id)
		}
	}
}

func computeTURNRESTPassword(secret []byte, username string) string {
	mac := hmac.New(sha1.New, secret)
	_, _ = mac.Write([]byte(username))
	return base64.StdEncoding.EncodeToString(mac.Sum(nil))
}

func randomOpaqueID() (string, error) {
	buf := make([]byte, 18)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return "ep" + base64.RawURLEncoding.EncodeToString(buf), nil
}
