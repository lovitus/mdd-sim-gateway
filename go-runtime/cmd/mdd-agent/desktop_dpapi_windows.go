//go:build gui && windows

package main

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"unsafe"

	"golang.org/x/sys/windows"
)

// --- User-SID DPAPI session persistence (never HKLM, agent.json, or agent_token) ---

type dpapiSessionRecord struct {
	BaseURL      string `json:"base_url"`
	Username     string `json:"username"`
	SessionToken string `json:"session_token"`
	CSRFToken    string `json:"csrf_token"`
}

type dpapiSessionStore struct {
	path      string
	protect   func([]byte) ([]byte, error)
	unprotect func([]byte) ([]byte, error)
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
	return os.WriteFile(s.path, []byte(encoded), 0o600)
}

func (s *dpapiSessionStore) Load() (dpapiSessionRecord, error) {
	if s == nil || s.path == "" {
		return dpapiSessionRecord{}, os.ErrNotExist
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
	if s == nil || s.path == "" {
		return
	}
	_ = os.Remove(s.path)
}
