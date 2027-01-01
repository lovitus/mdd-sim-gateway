// Package adminauth provides the single-administrator authentication contract
// used by the MDD browser and CLI. It reads the existing auth.json scrypt
// credential format and keeps sessions in memory only.
package adminauth

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"runtime"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/httpx"
	"golang.org/x/crypto/scrypt"
)

const (
	SessionCookie       = "mdd_session"
	SessionTTL          = 12 * time.Hour
	maxSessions         = 1024
	maxAuthBytes        = 64 << 10
	maxAgentCredentials = 64
	maxLoginDerivations = 2
)

var (
	ErrInvalidCredentials = errors.New("invalid username or password")
	ErrSessionCapacity    = errors.New("administrator session capacity is exhausted")
	ErrAuthentication     = errors.New("authentication required")
	ErrCSRF               = errors.New("invalid CSRF token")
	ErrAgentCredential    = errors.New("Agent credential unavailable")
	ErrEnrollmentConflict = errors.New("Agent enrollment conflicts with an existing identity or retired request")
	ErrCredentialPending  = errors.New("credential publication is unconfirmed; retry the original credential operation")
)

const (
	AgentCredentialTransition = "transition"
	AgentCredentialScoped     = "scoped"
)

type ThrottleError struct{ RetryAfter int }

func (failure *ThrottleError) Error() string { return "too many login attempts" }

type credentialFile struct {
	Version          int                        `json:"version"`
	Username         string                     `json:"username"`
	Salt             string                     `json:"salt"`
	PasswordHash     string                     `json:"password_hash"`
	AgentToken       string                     `json:"agent_token"`
	AgentTokenMode   string                     `json:"agent_token_mode,omitempty"`
	AgentTokens      map[string]string          `json:"agent_tokens,omitempty"`
	AgentEnrollments map[string]agentEnrollment `json:"agent_enrollments,omitempty"`
	AgentMetadata    map[string]AgentMetadata   `json:"agent_metadata,omitempty"`
}

type AgentMetadata struct {
	Label     string    `json:"label,omitempty"`
	Region    string    `json:"region,omitempty"`
	Notes     string    `json:"notes,omitempty"`
	UpdatedAt time.Time `json:"updated_at,omitempty"`
}

type agentEnrollment struct {
	Request   string `json:"request"`
	TokenHash string `json:"token_hash"`
}

type Manager struct {
	mu                sync.Mutex
	credentialPath    string
	username          string
	salt              []byte
	passwordHash      []byte
	agentToken        string
	agentTokenMode    string
	agentTokens       map[string]string
	agentEnrollments  map[string]agentEnrollment
	agentMetadata     map[string]AgentMetadata
	pendingEnrollment *credentialFile
	pendingMutation   *credentialFile
	pendingOperation  string
	secureCookies     bool
	now               func() time.Time
	sessions          map[[32]byte]sessionRecord
	failures          map[string][]time.Time
	persister         CredentialPersister
	passwordEpoch     uint64
	loginInFlight     map[string]bool
	derivePassword    func(password, salt []byte) ([]byte, error)
	lastFailureSweep  time.Time
	directory         PrincipalDirectory
}

type CredentialPersister interface {
	PersistCredential([]byte) error
}

type ManagerOption func(*Manager) error

func WithCredentialPersister(persister CredentialPersister) ManagerOption {
	return func(manager *Manager) error {
		if persister == nil {
			return errors.New("administrator credential persister is required")
		}
		manager.persister = persister
		return nil
	}
}

// WithPrincipalDirectory attaches the durable multi-user principal store while
// preserving auth.json as the authoritative credential for the bootstrap owner.
func WithPrincipalDirectory(dir PrincipalDirectory) ManagerOption {
	return func(manager *Manager) error {
		manager.directory = dir
		return nil
	}
}

// SetPrincipalDirectory attaches or replaces the durable multi-user principal
// directory after Manager construction.
func (manager *Manager) SetPrincipalDirectory(dir PrincipalDirectory) {
	if manager == nil {
		return
	}
	manager.mu.Lock()
	manager.directory = dir
	manager.mu.Unlock()
}

type Session struct {
	CSRF          string
	Subject       string
	AccountID     string
	PrincipalID   string
	Username      string
	Role          string
	GrantRevision uint64
	ExpiresAt     time.Time
}

type sessionRecord struct{ Session }

type LoginResult struct {
	Token   string
	Session Session
}

func NewManager(path string, secureCookies bool, now func() time.Time, options ...ManagerOption) (*Manager, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	payload, err := io.ReadAll(io.LimitReader(file, maxAuthBytes+1))
	closeErr := file.Close()
	if err != nil {
		return nil, err
	}
	if closeErr != nil {
		return nil, closeErr
	}
	if len(payload) > maxAuthBytes {
		return nil, errors.New("administrator credential file is too large")
	}
	var stored credentialFile
	decoder := json.NewDecoder(bytes.NewReader(payload))
	if err := decoder.Decode(&stored); err != nil {
		return nil, errors.New("invalid administrator credential file")
	}
	if err := decoder.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return nil, errors.New("administrator credential file has trailing data")
	}
	username := strings.TrimSpace(stored.Username)
	if username == "" {
		username = "admin"
	}
	salt, saltErr := hex.DecodeString(stored.Salt)
	passwordHash, hashErr := hex.DecodeString(stored.PasswordHash)
	mode := strings.TrimSpace(stored.AgentTokenMode)
	if mode == "" {
		mode = AgentCredentialTransition
	}
	if stored.Version != 1 || utf8.RuneCountInString(username) > 64 || saltErr != nil || len(salt) != 16 ||
		hashErr != nil || len(passwordHash) != 32 {
		return nil, errors.New("administrator credential file is incomplete")
	}
	if mode != AgentCredentialTransition && mode != AgentCredentialScoped {
		return nil, errors.New("administrator credential file has an invalid Agent token mode")
	}
	agentTokens := make(map[string]string, len(stored.AgentTokens))
	if len(stored.AgentTokens) > maxAgentCredentials {
		return nil, errors.New("administrator credential file has too many scoped Agent tokens")
	}
	for rawAgentID, token := range stored.AgentTokens {
		agentID := strings.TrimSpace(rawAgentID)
		token = strings.TrimSpace(token)
		if agentID != rawAgentID || !validAgentID(agentID) || token != "" && (len(token) < 32 || len(token) > 512) {
			return nil, errors.New("administrator credential file has an invalid scoped Agent token")
		}
		agentTokens[agentID] = token
	}
	if now == nil {
		now = time.Now
	}
	if err := validateEnrollments(stored.AgentEnrollments); err != nil {
		return nil, err
	}
	if err := validateAgentMetadataMap(stored.AgentMetadata); err != nil {
		return nil, err
	}
	manager := &Manager{credentialPath: path, username: username, salt: salt, passwordHash: passwordHash,
		agentToken: strings.TrimSpace(stored.AgentToken), secureCookies: secureCookies,
		agentTokenMode: mode, agentTokens: agentTokens,
		agentEnrollments: cloneEnrollments(stored.AgentEnrollments),
		agentMetadata:    cloneAgentMetadata(stored.AgentMetadata),
		now:              now, sessions: make(map[[32]byte]sessionRecord),
		failures: make(map[string][]time.Time), persister: &fileCredentialPersister{path: path, uid: -1, gid: -1}}
	manager.loginInFlight = make(map[string]bool)
	manager.derivePassword = func(password, salt []byte) ([]byte, error) {
		return scrypt.Key(password, salt, 1<<15, 8, 1, 32)
	}
	for _, option := range options {
		if option == nil {
			return nil, errors.New("nil administrator authentication option")
		}
		if err := option(manager); err != nil {
			return nil, err
		}
	}
	return manager, nil
}

// ChangePassword verifies the current password, atomically replaces the
// existing Python-compatible credential file, and revokes every old session.
// The agent token and username are preserved; callers must provide a fresh
// login after a successful change.
func (manager *Manager) ChangePassword(current, next string) error {
	if !validPassword(next) {
		return ErrInvalidCredentials
	}
	manager.mu.Lock()
	defer manager.mu.Unlock()
	if !validPassword(current) || !manager.passwordMatchesLocked(current) {
		return ErrInvalidCredentials
	}
	salt := make([]byte, 16)
	if manager.pendingMutation != nil {
		if manager.pendingOperation != "password" {
			return ErrCredentialPending
		}
		salt, _ = hex.DecodeString(manager.pendingMutation.Salt)
	} else {
		if _, err := rand.Read(salt); err != nil {
			return err
		}
	}
	hash, err := scrypt.Key([]byte(next), salt, 1<<15, 8, 1, 32)
	if err != nil {
		return err
	}
	stored := manager.credentialLocked()
	stored.Salt, stored.PasswordHash = hex.EncodeToString(salt), hex.EncodeToString(hash)
	if err := manager.writeCredentialLocked(stored, "password"); err != nil {
		return err
	}
	manager.salt = salt
	manager.passwordHash = hash
	manager.passwordEpoch++
	for key, record := range manager.sessions {
		if record.PrincipalID == "" || record.PrincipalID == BootstrapOwnerPrincipalID {
			delete(manager.sessions, key)
		}
	}
	return nil
}

// ChangePasswordForSession updates ONLY the calling principal's password and
// revokes ONLY that principal's active sessions.
func (manager *Manager) ChangePasswordForSession(session Session, current, next string) error {
	if session.PrincipalID == "" || session.PrincipalID == BootstrapOwnerPrincipalID {
		return manager.ChangePassword(current, next)
	}
	if !validPassword(current) || !validPassword(next) {
		return ErrInvalidCredentials
	}
	manager.mu.Lock()
	dir := manager.directory
	manager.mu.Unlock()
	if dir == nil {
		return ErrInvalidCredentials
	}
	if err := dir.ChangeMemberPassword(session.PrincipalID, current, next); err != nil {
		return err
	}
	manager.RevokePrincipalSessions(session.PrincipalID)
	return nil
}

// RevokePrincipalSessions immediately deletes every active in-memory session
// belonging to principalID (used when disabling a principal or changing/resetting
// their password).
func (manager *Manager) RevokePrincipalSessions(principalID string) {
	principalID = strings.TrimSpace(principalID)
	if manager == nil || principalID == "" {
		return
	}
	manager.mu.Lock()
	for key, record := range manager.sessions {
		if record.PrincipalID == principalID {
			delete(manager.sessions, key)
		}
	}
	manager.mu.Unlock()
}

func validPassword(password string) bool {
	return utf8.ValidString(password) && utf8.RuneCountInString(password) > 0 && utf8.RuneCountInString(password) <= 256
}

func (manager *Manager) passwordMatchesLocked(password string) bool {
	if !validPassword(password) {
		return false
	}
	derived, err := scrypt.Key([]byte(password), manager.salt, 1<<15, 8, 1, 32)
	return err == nil && secureBytes(derived, manager.passwordHash)
}

func (manager *Manager) Username() string { return manager.username }

func (manager *Manager) SecureCookies() bool { return manager.secureCookies }

func (manager *Manager) AgentToken() string { return manager.agentToken }

type AgentCredentialStatus struct {
	Mode                  string                   `json:"mode"`
	LegacyFallbackEnabled bool                     `json:"legacy_fallback_enabled"`
	Active                []string                 `json:"active"`
	Revoked               []string                 `json:"revoked"`
	Metadata              map[string]AgentMetadata `json:"metadata,omitempty"`
}

func (manager *Manager) AgentCredentials() AgentCredentialStatus {
	manager.mu.Lock()
	defer manager.mu.Unlock()
	result := AgentCredentialStatus{Mode: manager.agentTokenMode,
		LegacyFallbackEnabled: manager.agentTokenMode == AgentCredentialTransition,
		Active:                []string{}, Revoked: []string{}}
	for agentID, token := range manager.agentTokens {
		if token == "" {
			result.Revoked = append(result.Revoked, agentID)
		} else {
			result.Active = append(result.Active, agentID)
		}
	}
	if len(manager.agentMetadata) > 0 {
		result.Metadata = cloneAgentMetadata(manager.agentMetadata)
	}
	sort.Strings(result.Active)
	sort.Strings(result.Revoked)
	return result
}

func (manager *Manager) AgentMetadataFor(agentID string) (label, region, notes string) {
	if manager == nil {
		return "", "", ""
	}
	agentID = strings.TrimSpace(agentID)
	manager.mu.Lock()
	entry := manager.agentMetadata[agentID]
	manager.mu.Unlock()
	return entry.Label, entry.Region, entry.Notes
}

func (manager *Manager) SetAgentMetadata(agentID, label, region, notes string) (AgentMetadata, error) {
	agentID = strings.TrimSpace(agentID)
	if !validAgentID(agentID) {
		return AgentMetadata{}, ErrAgentCredential
	}
	normalized, clearEntry, err := normalizeAgentMetadata(label, region, notes, manager.now().UTC())
	if err != nil {
		return AgentMetadata{}, ErrAgentCredential
	}
	manager.mu.Lock()
	defer manager.mu.Unlock()
	if !clearEntry {
		if _, exists := manager.agentMetadata[agentID]; !exists && len(manager.agentMetadata) >= maxAgentCredentials {
			return AgentMetadata{}, ErrAgentCredential
		}
	}
	op := "metadata:" + agentID
	stored := manager.credentialLocked()
	if stored.AgentMetadata == nil {
		stored.AgentMetadata = map[string]AgentMetadata{}
	}
	if clearEntry {
		delete(stored.AgentMetadata, agentID)
	} else {
		if manager.pendingMutation != nil && manager.pendingOperation == op {
			if pendingMeta, ok := manager.pendingMutation.AgentMetadata[agentID]; ok &&
				pendingMeta.Label == normalized.Label && pendingMeta.Region == normalized.Region && pendingMeta.Notes == normalized.Notes {
				normalized.UpdatedAt = pendingMeta.UpdatedAt
			}
		}
		stored.AgentMetadata[agentID] = normalized
	}
	if len(stored.AgentMetadata) == 0 {
		stored.AgentMetadata = nil
	}
	if err := manager.writeCredentialLocked(stored, op); err != nil {
		return AgentMetadata{}, err
	}
	if manager.agentMetadata == nil {
		manager.agentMetadata = map[string]AgentMetadata{}
	}
	if clearEntry {
		delete(manager.agentMetadata, agentID)
		return AgentMetadata{}, nil
	}
	manager.agentMetadata[agentID] = normalized
	return normalized, nil
}

func normalizeAgentMetadata(label, region, notes string, now time.Time) (AgentMetadata, bool, error) {
	if !utf8.ValidString(label) || !utf8.ValidString(region) || !utf8.ValidString(notes) {
		return AgentMetadata{}, false, ErrAgentCredential
	}
	for _, r := range label {
		if r < 0x20 || r == 0x7f {
			return AgentMetadata{}, false, ErrAgentCredential
		}
	}
	for _, r := range region {
		if r < 0x20 || r == 0x7f {
			return AgentMetadata{}, false, ErrAgentCredential
		}
	}
	notes = strings.ReplaceAll(notes, "\r\n", "\n")
	for _, r := range notes {
		if (r < 0x20 && r != '\n') || r == 0x7f {
			return AgentMetadata{}, false, ErrAgentCredential
		}
	}
	label = strings.TrimSpace(label)
	region = strings.TrimSpace(region)
	notes = strings.TrimSpace(notes)
	if utf8.RuneCountInString(label) > 64 || utf8.RuneCountInString(region) > 32 || utf8.RuneCountInString(notes) > 256 {
		return AgentMetadata{}, false, ErrAgentCredential
	}
	if label == "" && region == "" && notes == "" {
		return AgentMetadata{}, true, nil
	}
	return AgentMetadata{Label: label, Region: region, Notes: notes, UpdatedAt: now}, false, nil
}

func validateAgentMetadataMap(entries map[string]AgentMetadata) error {
	if len(entries) > maxAgentCredentials {
		return errors.New("administrator credential file has too many Agent metadata records")
	}
	for rawID, entry := range entries {
		if rawID != strings.TrimSpace(rawID) || !validAgentID(rawID) {
			return errors.New("administrator credential file has an invalid Agent metadata identity")
		}
		normalized, cleared, err := normalizeAgentMetadata(entry.Label, entry.Region, entry.Notes, entry.UpdatedAt)
		if err != nil || cleared || normalized.Label != entry.Label || normalized.Region != entry.Region || normalized.Notes != entry.Notes {
			return errors.New("administrator credential file has invalid Agent metadata fields")
		}
	}
	return nil
}

func cloneAgentMetadata(source map[string]AgentMetadata) map[string]AgentMetadata {
	if len(source) == 0 {
		return nil
	}
	result := make(map[string]AgentMetadata, len(source))
	for id, entry := range source {
		result[id] = entry
	}
	return result
}

func (manager *Manager) TokenForAgent(_ context.Context, agentID string) (string, error) {
	agentID = strings.TrimSpace(agentID)
	if !validAgentID(agentID) {
		return "", ErrAgentCredential
	}
	manager.mu.Lock()
	defer manager.mu.Unlock()
	_, alreadyEnrolled := manager.agentEnrollments[agentID]
	if !alreadyEnrolled && manager.pendingEnrollment != nil && manager.pendingEnrollment.AgentEnrollments[agentID].Request != "" {
		return "", ErrCredentialPending
	}
	if token, found := manager.agentTokens[agentID]; found {
		if token == "" {
			return "", ErrAgentCredential
		}
		return token, nil
	}
	if manager.agentTokenMode != AgentCredentialTransition || len(manager.agentToken) < 32 {
		return "", ErrAgentCredential
	}
	return manager.agentToken, nil
}

func (manager *Manager) IssueAgentToken(agentID string) (string, error) {
	agentID = strings.TrimSpace(agentID)
	if !validAgentID(agentID) {
		return "", ErrAgentCredential
	}
	manager.mu.Lock()
	defer manager.mu.Unlock()
	if _, exists := manager.agentTokens[agentID]; !exists && len(manager.agentTokens) >= maxAgentCredentials {
		return "", ErrAgentCredential
	}
	var token string
	if manager.pendingMutation != nil {
		if manager.pendingOperation != "issue:"+agentID {
			return "", ErrCredentialPending
		}
		token = manager.pendingMutation.AgentTokens[agentID]
	} else {
		var err error
		token, err = randomToken(32)
		if err != nil {
			return "", err
		}
	}
	stored := manager.credentialLocked()
	stored.AgentTokens[agentID] = token
	if err := manager.writeCredentialLocked(stored, "issue:"+agentID); err != nil {
		return "", err
	}
	manager.agentTokens[agentID] = token
	return token, nil
}

func (manager *Manager) RevokeAgentToken(agentID string) error {
	agentID = strings.TrimSpace(agentID)
	if !validAgentID(agentID) {
		return ErrAgentCredential
	}
	manager.mu.Lock()
	defer manager.mu.Unlock()
	stored := manager.credentialLocked()
	stored.AgentTokens[agentID] = ""
	if err := manager.writeCredentialLocked(stored, "revoke:"+agentID); err != nil {
		return err
	}
	manager.agentTokens[agentID] = ""
	return nil
}

func (manager *Manager) UnenrollAgentToken(agentID string) error {
	agentID = strings.TrimSpace(agentID)
	if !validAgentID(agentID) {
		return ErrAgentCredential
	}
	manager.mu.Lock()
	defer manager.mu.Unlock()
	if manager.agentTokenMode != AgentCredentialTransition {
		return ErrAgentCredential
	}
	if _, exists := manager.agentTokens[agentID]; !exists {
		return ErrAgentCredential
	}
	stored := manager.credentialLocked()
	delete(stored.AgentTokens, agentID)
	delete(stored.AgentMetadata, agentID)
	if len(stored.AgentMetadata) == 0 {
		stored.AgentMetadata = nil
	}
	if err := manager.writeCredentialLocked(stored, "unenroll:"+agentID); err != nil {
		return err
	}
	delete(manager.agentTokens, agentID)
	delete(manager.agentMetadata, agentID)
	return nil
}

func (manager *Manager) SetAgentCredentialMode(mode string) (bool, error) {
	mode = strings.TrimSpace(mode)
	if mode != AgentCredentialTransition && mode != AgentCredentialScoped {
		return false, ErrAgentCredential
	}
	manager.mu.Lock()
	defer manager.mu.Unlock()
	if manager.pendingEnrollment != nil || (manager.pendingMutation != nil && manager.pendingOperation != "mode:"+mode) {
		return false, ErrCredentialPending
	}
	if manager.agentTokenMode == mode {
		return false, nil
	}
	stored := manager.credentialLocked()
	stored.AgentTokenMode = mode
	if err := manager.writeCredentialLocked(stored, "mode:"+mode); err != nil {
		return false, err
	}
	manager.agentTokenMode = mode
	return true, nil
}

func (manager *Manager) credentialLocked() credentialFile {
	tokens := make(map[string]string, len(manager.agentTokens))
	for agentID, token := range manager.agentTokens {
		tokens[agentID] = token
	}
	return credentialFile{Version: 1, Username: manager.username,
		Salt: hex.EncodeToString(manager.salt), PasswordHash: hex.EncodeToString(manager.passwordHash),
		AgentToken: manager.agentToken, AgentTokenMode: manager.agentTokenMode, AgentTokens: tokens,
		AgentEnrollments: cloneEnrollments(manager.agentEnrollments),
		AgentMetadata:    cloneAgentMetadata(manager.agentMetadata)}
}

func (manager *Manager) writeCredentialLocked(stored credentialFile, operation string) error {
	if manager.pendingEnrollment != nil {
		return ErrCredentialPending
	}
	payload, err := json.Marshal(stored)
	if err != nil {
		return err
	}
	if err := validateCredentialDocument(append(payload, '\n')); err != nil {
		return err
	}
	if manager.pendingMutation != nil {
		original, _ := json.Marshal(manager.pendingMutation)
		if manager.pendingOperation != operation || !bytes.Equal(payload, original) {
			return ErrCredentialPending
		}
	}
	if err := manager.persistCredentialLocked(stored); err != nil {
		manager.pendingMutation, manager.pendingOperation = &stored, operation
		return errors.Join(ErrCredentialPending, err)
	}
	manager.pendingMutation, manager.pendingOperation = nil, ""
	return nil
}

func (manager *Manager) persistCredentialLocked(stored credentialFile) error {
	payload, err := json.Marshal(stored)
	if err != nil {
		return err
	}
	if len(payload)+1 > maxAuthBytes {
		return errors.New("administrator credential file would exceed its size limit")
	}
	return manager.persister.PersistCredential(append(payload, '\n'))
}

func validAgentID(value string) bool {
	if len(value) < 1 || len(value) > 128 {
		return false
	}
	for _, character := range value {
		if character >= 'a' && character <= 'z' || character >= 'A' && character <= 'Z' ||
			character >= '0' && character <= '9' || strings.ContainsRune("-_.:", character) {
			continue
		}
		return false
	}
	return true
}

func (manager *Manager) Login(username, password, peer string) (LoginResult, error) {
	if !validPassword(password) || !utf8.ValidString(username) || utf8.RuneCountInString(username) > 64 {
		return LoginResult{}, ErrInvalidCredentials
	}
	peer = strings.TrimSpace(peer)
	now := manager.now().UTC()
	manager.mu.Lock()
	// Reject overload before allocating or sweeping per-peer history.
	if manager.loginInFlight[peer] || len(manager.loginInFlight) >= maxLoginDerivations {
		manager.mu.Unlock()
		return LoginResult{}, &ThrottleError{RetryAfter: 1}
	}
	manager.sweepLoginFailuresLocked(now)
	retry := manager.retryAfterLocked(peer, now)
	if retry > 0 || !manager.canTrackLoginPeerLocked(peer) {
		manager.mu.Unlock()
		return LoginResult{}, &ThrottleError{RetryAfter: max(1, retry)}
	}
	manager.loginInFlight[peer] = true
	salt := append([]byte(nil), manager.salt...)
	passwordHash := append([]byte(nil), manager.passwordHash...)
	ownerUsername := manager.username
	epoch := manager.passwordEpoch
	derive := manager.derivePassword
	dir := manager.directory
	manager.mu.Unlock()

	var (
		valid     bool
		principal PrincipalContext
	)
	if secureEqual(username, ownerUsername) {
		derived, err := derive([]byte(password), salt)
		if err != nil {
			manager.mu.Lock()
			delete(manager.loginInFlight, peer)
			manager.mu.Unlock()
			return LoginResult{}, err
		}
		accountID, principalID, rev := DefaultAccountID, BootstrapOwnerPrincipalID, uint64(1)
		if dir != nil {
			if a, p, r := dir.BootstrapOwnerIdentity(); a != "" && p != "" {
				accountID, principalID, rev = a, p, r
			}
		}
		if rev == 0 {
			rev = 1
		}
		manager.mu.Lock()
		defer manager.mu.Unlock()
		delete(manager.loginInFlight, peer)
		now = manager.now().UTC()
		valid = epoch == manager.passwordEpoch && secureEqual(username, manager.username) && secureBytes(derived, passwordHash)
		principal = PrincipalContext{
			AccountID:     accountID,
			PrincipalID:   principalID,
			Username:      manager.username,
			Role:          RoleOwner,
			GrantRevision: rev,
		}
	} else {
		var authErr error
		if dir != nil {
			principal, valid, authErr = dir.AuthenticateMember(strings.TrimSpace(username), password)
		} else {
			// Run constant-work derivation even for unknown usernames when no directory is configured.
			_, authErr = derive([]byte(password), salt)
		}
		manager.mu.Lock()
		defer manager.mu.Unlock()
		delete(manager.loginInFlight, peer)
		if authErr != nil {
			return LoginResult{}, authErr
		}
		now = manager.now().UTC()
	}

	if !valid {
		manager.failures[peer] = append(manager.failures[peer], now)
		return LoginResult{}, ErrInvalidCredentials
	}
	delete(manager.failures, peer)
	manager.purgeExpiredLocked(now)
	if len(manager.sessions) >= maxSessions {
		return LoginResult{}, ErrSessionCapacity
	}
	token, err := randomToken(32)
	if err != nil {
		return LoginResult{}, err
	}
	csrf, err := randomToken(24)
	if err != nil {
		return LoginResult{}, err
	}
	subjectBytes := sha256.Sum256([]byte("mdd-admin-session\x00" + token))
	session := Session{
		CSRF:          csrf,
		Subject:       base64.RawURLEncoding.EncodeToString(subjectBytes[:]),
		AccountID:     principal.AccountID,
		PrincipalID:   principal.PrincipalID,
		Username:      principal.Username,
		Role:          principal.Role,
		GrantRevision: principal.GrantRevision,
		ExpiresAt:     now.Add(SessionTTL),
	}
	manager.sessions[tokenHash(token)] = sessionRecord{Session: session}
	return LoginResult{Token: token, Session: session}, nil
}

func (manager *Manager) Session(token string) (Session, bool) {
	if token == "" {
		return Session{}, false
	}
	now := manager.now().UTC()
	key := tokenHash(token)
	manager.mu.Lock()
	record, found := manager.sessions[key]
	dir := manager.directory
	if !found || !record.ExpiresAt.After(now) {
		delete(manager.sessions, key)
		manager.mu.Unlock()
		return Session{}, false
	}
	principalID := record.PrincipalID
	manager.mu.Unlock()

	// Refresh live principal state & grant_revision outside manager.mu.
	if dir != nil && principalID != "" {
		if principalID == BootstrapOwnerPrincipalID {
			if a, p, r := dir.BootstrapOwnerIdentity(); a != "" && p != "" {
				record.AccountID, record.PrincipalID = a, p
				if r > 0 {
					record.GrantRevision = r
				}
			}
		} else {
			live, ok, err := dir.LookupPrincipal(principalID)
			if err != nil || !ok {
				manager.mu.Lock()
				delete(manager.sessions, key)
				manager.mu.Unlock()
				return Session{}, false
			}
			record.AccountID = live.AccountID
			record.PrincipalID = live.PrincipalID
			record.Username = live.Username
			record.Role = live.Role
			record.GrantRevision = live.GrantRevision
		}
	}

	manager.mu.Lock()
	defer manager.mu.Unlock()
	current, stillFound := manager.sessions[key]
	if !stillFound || !current.ExpiresAt.After(now) {
		delete(manager.sessions, key)
		return Session{}, false
	}
	current.AccountID = record.AccountID
	current.PrincipalID = record.PrincipalID
	current.Username = record.Username
	current.Role = record.Role
	current.GrantRevision = record.GrantRevision
	current.ExpiresAt = now.Add(SessionTTL)
	manager.sessions[key] = current
	return current.Session, true
}

func (manager *Manager) Logout(token string) {
	manager.mu.Lock()
	delete(manager.sessions, tokenHash(token))
	manager.mu.Unlock()
}

// VerifyBrowserPrincipal verifies the HttpOnly browser session cookie and
// returns the full durable PrincipalContext alongside ephemeral Subject.
func (manager *Manager) VerifyBrowserPrincipal(_ context.Context, request *http.Request) (PrincipalContext, error) {
	cookie, err := request.Cookie(SessionCookie)
	if err != nil {
		return PrincipalContext{}, ErrAuthentication
	}
	session, found := manager.Session(cookie.Value)
	if !found {
		return PrincipalContext{}, ErrAuthentication
	}
	return PrincipalFromSession(session), nil
}

// VerifyBrowserSession deliberately accepts only the HttpOnly cookie. A CLI
// header cannot be reproduced by the subsequent browser WebSocket handshake.
func (manager *Manager) VerifyBrowserSession(ctx context.Context, request *http.Request) (string, error) {
	pc, err := manager.VerifyBrowserPrincipal(ctx, request)
	if err != nil {
		return "", err
	}
	return pc.Subject, nil
}

// AuthorizeBrowserMutationPrincipal validates the HttpOnly session cookie +
// CSRF header and returns the full durable PrincipalContext.
func (manager *Manager) AuthorizeBrowserMutationPrincipal(request *http.Request) (PrincipalContext, error) {
	cookie, err := request.Cookie(SessionCookie)
	if err != nil {
		return PrincipalContext{}, ErrAuthentication
	}
	session, found := manager.Session(cookie.Value)
	if !found {
		return PrincipalContext{}, ErrAuthentication
	}
	if !secureEqual(request.Header.Get("X-MDD-CSRF-Token"), session.CSRF) {
		return PrincipalContext{}, ErrCSRF
	}
	return PrincipalFromSession(session), nil
}

// AuthorizeBrowserMutation is the cookie-only counterpart of Authorize. It is
// used when an HTTP mutation creates a capability that a browser WebSocket
// must subsequently consume, because WebSocket cannot reproduce a CLI header.
func (manager *Manager) AuthorizeBrowserMutation(request *http.Request) (string, error) {
	pc, err := manager.AuthorizeBrowserMutationPrincipal(request)
	if err != nil {
		return "", err
	}
	return pc.Subject, nil
}

// Authorize supports the existing CLI/header and browser/cookie contract.
// Browser media must use VerifyBrowserSession instead.
func (manager *Manager) Authorize(request *http.Request, mutation bool) (Session, error) {
	token := TokenFromRequest(request)
	session, found := manager.Session(token)
	if !found {
		return Session{}, ErrAuthentication
	}
	if mutation && !secureEqual(request.Header.Get("X-MDD-CSRF-Token"), session.CSRF) {
		return Session{}, ErrCSRF
	}
	return session, nil
}

func (manager *Manager) Middleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(response http.ResponseWriter, request *http.Request) {
		mutation := request.Method != http.MethodGet && request.Method != http.MethodHead && request.Method != http.MethodOptions
		session, err := manager.Authorize(request, mutation)
		if err != nil {
			status, code := http.StatusUnauthorized, "authentication_required"
			if errors.Is(err, ErrCSRF) {
				status, code = http.StatusForbidden, "invalid_csrf_token"
			}
			response.Header().Set("Content-Type", "application/json")
			response.Header().Set("Cache-Control", "no-store")
			response.WriteHeader(status)
			_ = json.NewEncoder(response).Encode(map[string]string{"code": code})
			return
		}
		pc := PrincipalFromSession(session)
		next.ServeHTTP(response, request.WithContext(WithPrincipal(request.Context(), pc)))
	})
}

// OwnerMiddleware enforces authentication, CSRF on mutations, AND durable
// owner role (rejecting members with 403 {code:"owner_required", layer:"authorization"}).
func (manager *Manager) OwnerMiddleware(next http.Handler) http.Handler {
	return manager.Middleware(http.HandlerFunc(func(response http.ResponseWriter, request *http.Request) {
		pc, ok := PrincipalFromContext(request.Context())
		if !ok || !pc.IsOwner() {
			response.Header().Set("Content-Type", "application/json")
			response.Header().Set("Cache-Control", "no-store")
			response.WriteHeader(http.StatusForbidden)
			_ = json.NewEncoder(response).Encode(map[string]string{
				"code":  "owner_required",
				"layer": "authorization",
			})
			return
		}
		next.ServeHTTP(response, request)
	}))
}

func TokenFromRequest(request *http.Request) string {
	if token := strings.TrimSpace(request.Header.Get("X-MDD-Session")); token != "" {
		return token
	}
	authorization := request.Header.Get("Authorization")
	if strings.HasPrefix(authorization, "Bearer ") {
		if token := strings.TrimSpace(strings.TrimPrefix(authorization, "Bearer ")); token != "" {
			return token
		}
	}
	if cookie, err := request.Cookie(SessionCookie); err == nil {
		return cookie.Value
	}
	return ""
}

func (manager *Manager) retryAfterLocked(peer string, now time.Time) int {
	cutoff := now.Add(-15 * time.Minute)
	attempts := manager.failures[peer][:0]
	for _, attempt := range manager.failures[peer] {
		if attempt.After(cutoff) {
			attempts = append(attempts, attempt)
		}
	}
	if len(attempts) == 0 {
		delete(manager.failures, peer)
	} else {
		manager.failures[peer] = attempts
	}
	if len(attempts) < 5 {
		return 0
	}
	remaining := 60 - int(now.Sub(attempts[len(attempts)-1]).Seconds())
	if remaining < 0 {
		return 0
	}
	return remaining
}

func (manager *Manager) purgeExpiredLocked(now time.Time) {
	for key, record := range manager.sessions {
		if !record.ExpiresAt.After(now) {
			delete(manager.sessions, key)
		}
	}
}

func randomToken(bytes int) (string, error) {
	payload := make([]byte, bytes)
	if _, err := rand.Read(payload); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(payload), nil
}

func tokenHash(token string) [32]byte { return sha256.Sum256([]byte(token)) }

func secureEqual(left, right string) bool {
	return httpx.SecureEqual(left, right)
}

func secureBytes(left, right []byte) bool {
	if len(left) != len(right) {
		return false
	}
	return subtle.ConstantTimeCompare(left, right) == 1
}

func syncDirectory(path string) error {
	// Windows cannot FlushFileBuffers on a directory handle. The credential
	// file itself was flushed before rename; POSIX retains directory fsync.
	if runtime.GOOS == "windows" {
		return nil
	}
	directory, err := os.Open(path)
	if err != nil {
		return err
	}
	return errors.Join(directory.Sync(), directory.Close())
}
