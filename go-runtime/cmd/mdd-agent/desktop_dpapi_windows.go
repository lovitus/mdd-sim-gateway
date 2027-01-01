//go:build gui && windows

package main

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"unsafe"

	"golang.org/x/sys/windows"
)

var (
	errDPAPISessionRevoked   = errors.New("DPAPI session revoked pending file cleanup")
	errDPAPIUnrevokedResidue = errors.New("DPAPI session file could not be deleted or marked revoked")
)

// --- User-SID DPAPI session persistence (never HKLM, agent.json, or agent_token) ---

type dpapiSessionRecord struct {
	Version          int               `json:"version,omitempty"`
	BaseURL          string            `json:"base_url"`
	TLSMode          string            `json:"tls_mode,omitempty"`
	TLSPin           string            `json:"tls_pin,omitempty"`
	TrustedPins      map[string]string `json:"trusted_pins,omitempty"`
	Username         string            `json:"username"`
	AccountID        string            `json:"account_id,omitempty"`
	PrincipalID      string            `json:"principal_id,omitempty"`
	Role             string            `json:"role,omitempty"`
	GrantRevision    uint64            `json:"grant_revision,omitempty"`
	SessionToken     string            `json:"session_token"`
	CSRFToken        string            `json:"csrf_token"`
	Remember         bool              `json:"remember,omitempty"`
	OperatorOverride bool              `json:"operator_override,omitempty"`
	StreamPaused     bool              `json:"stream_paused,omitempty"`
}

// dpapiTrustRecord stores user-approved Core endpoint defaults and TOFU TLS
// certificate pins separately from short-lived session cookies so signing out
// or 4401 expiry always removes desktop-session.dpapi completely.
type dpapiTrustRecord struct {
	Version          int               `json:"version,omitempty"`
	BaseURL          string            `json:"base_url,omitempty"`
	TLSMode          string            `json:"tls_mode,omitempty"`
	TLSPin           string            `json:"tls_pin,omitempty"`
	Username         string            `json:"username,omitempty"`
	OperatorOverride bool              `json:"operator_override,omitempty"`
	TrustedPins      map[string]string `json:"trusted_pins,omitempty"`
}

type dpapiSessionStore struct {
	path      string
	protect   func([]byte) ([]byte, error)
	unprotect func([]byte) ([]byte, error)
	remove    func(string) error
	writeFile func(string, []byte, os.FileMode) error
	statFile  func(string) (os.FileInfo, error)
}

func (s *dpapiSessionStore) statPath(p string) (os.FileInfo, error) {
	if s != nil && s.statFile != nil {
		return s.statFile(p)
	}
	return os.Stat(p)
}

func (s *dpapiSessionStore) removeFile(p string) error {
	if s != nil && s.remove != nil {
		return s.remove(p)
	}
	return os.Remove(p)
}

func (s *dpapiSessionStore) writeRawFile(p string, data []byte, perm os.FileMode) error {
	if s != nil && s.writeFile != nil {
		return s.writeFile(p, data, perm)
	}
	return os.WriteFile(p, data, perm)
}

func (s *dpapiSessionStore) revokedPath() string {
	if s == nil || s.path == "" {
		return ""
	}
	return s.path + ".revoked"
}

func (s *dpapiSessionStore) trustRevokedPath() string {
	p := s.trustPath()
	if p == "" {
		return ""
	}
	return p + ".revoked"
}

func defaultDPAPISessionStore() *dpapiSessionStore {
	baseDir, err := os.UserConfigDir()
	if err != nil || strings.TrimSpace(baseDir) == "" {
		return nil
	}
	return &dpapiSessionStore{
		path:      filepath.Join(baseDir, "MDD", "desktop-session.dpapi"),
		protect:   protectUserDPAPI,
		unprotect: unprotectUserDPAPI,
	}
}

func protectUserDPAPI(plain []byte) ([]byte, error) {
	if len(plain) == 0 {
		return nil, errors.New("empty DPAPI payload")
	}
	inBlob := windows.DataBlob{
		Size: uint32(len(plain)),
		Data: &plain[0],
	}
	var outBlob windows.DataBlob
	// User-SID scope only (no CRYPTPROTECT_LOCAL_MACHINE), UI forbidden.
	if err := windows.CryptProtectData(&inBlob, nil, nil, 0, nil, windows.CRYPTPROTECT_UI_FORBIDDEN, &outBlob); err != nil {
		return nil, err
	}
	defer windows.LocalFree(windows.Handle(unsafe.Pointer(outBlob.Data)))
	return append([]byte(nil), unsafe.Slice(outBlob.Data, outBlob.Size)...), nil
}

func unprotectUserDPAPI(cipher []byte) ([]byte, error) {
	if len(cipher) == 0 {
		return nil, errors.New("empty DPAPI ciphertext")
	}
	inBlob := windows.DataBlob{
		Size: uint32(len(cipher)),
		Data: &cipher[0],
	}
	var outBlob windows.DataBlob
	if err := windows.CryptUnprotectData(&inBlob, nil, nil, 0, nil, windows.CRYPTPROTECT_UI_FORBIDDEN, &outBlob); err != nil {
		return nil, err
	}
	defer windows.LocalFree(windows.Handle(unsafe.Pointer(outBlob.Data)))
	return append([]byte(nil), unsafe.Slice(outBlob.Data, outBlob.Size)...), nil
}

func (s *dpapiSessionStore) Save(rec dpapiSessionRecord) error {
	if s == nil || s.path == "" {
		return nil
	}
	if rec.Version == 0 {
		rec.Version = 2
	}
	raw, err := json.Marshal(rec)
	if err != nil {
		return err
	}
	cipher, err := s.protect(raw)
	clear(raw)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(s.path), 0o700); err != nil {
		return err
	}
	encoded := base64.StdEncoding.EncodeToString(cipher)
	if err := s.writeRawFile(s.path, []byte(encoded), 0o600); err != nil {
		return err
	}
	if revErr := s.removeFile(s.revokedPath()); revErr != nil && !os.IsNotExist(revErr) {
		return fmt.Errorf("clear DPAPI revocation marker: %w", revErr)
	}
	return nil
}

func (s *dpapiSessionStore) trustPath() string {
	if s == nil || s.path == "" {
		return ""
	}
	return s.path + ".trust"
}

func (s *dpapiSessionStore) SaveTrust(rec dpapiTrustRecord) error {
	p := s.trustPath()
	if p == "" || s.protect == nil {
		return nil
	}
	if rec.Version == 0 {
		rec.Version = 2
	}
	raw, err := json.Marshal(rec)
	if err != nil {
		return err
	}
	cipher, err := s.protect(raw)
	clear(raw)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		return err
	}
	encoded := base64.StdEncoding.EncodeToString(cipher)
	if err := s.writeRawFile(p, []byte(encoded), 0o600); err != nil {
		return err
	}
	if revErr := s.removeFile(s.trustRevokedPath()); revErr != nil && !os.IsNotExist(revErr) {
		return fmt.Errorf("clear DPAPI trust revocation marker: %w", revErr)
	}
	return nil
}

func (s *dpapiSessionStore) LoadTrust() (dpapiTrustRecord, error) {
	p := s.trustPath()
	if p == "" || s.unprotect == nil {
		return dpapiTrustRecord{}, os.ErrNotExist
	}
	if revPath := s.trustRevokedPath(); revPath != "" {
		_, statErr := s.statPath(revPath)
		if statErr == nil {
			if rmErr := s.removeFile(p); rmErr == nil || os.IsNotExist(rmErr) {
				_ = s.removeFile(revPath)
			}
			return dpapiTrustRecord{}, errDPAPISessionRevoked
		}
		if !os.IsNotExist(statErr) {
			return dpapiTrustRecord{}, fmt.Errorf("%w: stat trust revocation marker: %v", errDPAPISessionRevoked, statErr)
		}
	}
	raw, err := os.ReadFile(p)
	if err != nil {
		return dpapiTrustRecord{}, err
	}
	cipher, err := base64.StdEncoding.DecodeString(strings.TrimSpace(string(raw)))
	if err != nil {
		return dpapiTrustRecord{}, err
	}
	plain, err := s.unprotect(cipher)
	if err != nil {
		return dpapiTrustRecord{}, err
	}
	defer clear(plain)
	var rec dpapiTrustRecord
	if err := json.Unmarshal(plain, &rec); err != nil {
		return dpapiTrustRecord{}, err
	}
	return rec, nil
}

func (s *dpapiSessionStore) ClearTrust() {
	_ = s.ClearTrustWithError()
}

func (s *dpapiSessionStore) ClearTrustWithError() error {
	p := s.trustPath()
	if p == "" {
		return nil
	}
	return s.clearFileWithRevocation(p, s.trustRevokedPath())
}

func (s *dpapiSessionStore) Load() (dpapiSessionRecord, error) {
	if s == nil || s.path == "" {
		return dpapiSessionRecord{}, os.ErrNotExist
	}
	if revPath := s.revokedPath(); revPath != "" {
		_, statErr := s.statPath(revPath)
		if statErr == nil {
			if rmErr := s.removeFile(s.path); rmErr == nil || os.IsNotExist(rmErr) {
				_ = s.removeFile(revPath)
			}
			return dpapiSessionRecord{}, errDPAPISessionRevoked
		}
		if !os.IsNotExist(statErr) {
			return dpapiSessionRecord{}, fmt.Errorf("%w: stat revocation marker: %v", errDPAPISessionRevoked, statErr)
		}
	}
	raw, err := os.ReadFile(s.path)
	if err != nil {
		return dpapiSessionRecord{}, err
	}
	cipher, err := base64.StdEncoding.DecodeString(strings.TrimSpace(string(raw)))
	if err != nil {
		return dpapiSessionRecord{}, err
	}
	plain, err := s.unprotect(cipher)
	if err != nil {
		return dpapiSessionRecord{}, err
	}
	defer clear(plain)
	var rec dpapiSessionRecord
	if err := json.Unmarshal(plain, &rec); err != nil {
		return dpapiSessionRecord{}, err
	}
	return rec, nil
}

func (s *dpapiSessionStore) Clear() {
	_ = s.ClearWithError()
}

func (s *dpapiSessionStore) ClearWithError() error {
	if s == nil || s.path == "" {
		return nil
	}
	return s.clearFileWithRevocation(s.path, s.revokedPath())
}

func (s *dpapiSessionStore) clearFileWithRevocation(targetPath, revokedPath string) error {
	rmErr := s.removeFile(targetPath)
	if rmErr == nil || os.IsNotExist(rmErr) {
		if revokedPath != "" {
			if revErr := s.removeFile(revokedPath); revErr != nil && !os.IsNotExist(revErr) {
				return fmt.Errorf("remove DPAPI revocation marker: %w", revErr)
			}
		}
		return nil
	}
	// Deletion failed (e.g. Windows file lock or ACL). Write a durable revocation
	// marker so restarts refuse to restore the leftover ciphertext, and if the
	// marker cannot be written either, attempt in-place zeroing before flagging
	// unrevoked residue.
	var revWriteErr error
	if revokedPath != "" {
		revWriteErr = s.writeRawFile(revokedPath, []byte("revoked\n"), 0o600)
	} else {
		revWriteErr = errors.New("missing revocation path")
	}
	if revWriteErr != nil {
		zeroErr := s.writeRawFile(targetPath, []byte{}, 0o600)
		if zeroErr != nil {
			if _, statErr := s.statPath(targetPath); statErr == nil || !os.IsNotExist(statErr) {
				return fmt.Errorf("%w: remove=%v, revoke=%v, truncate=%v", errDPAPIUnrevokedResidue, rmErr, revWriteErr, zeroErr)
			}
			return nil
		}
	}
	return fmt.Errorf("remove DPAPI file (revocation recorded): %w", rmErr)
}
