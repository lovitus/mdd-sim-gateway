//go:build gui

package main

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"strings"
)

var errGUIAlreadyRunning = errors.New("MDD Agent GUI 已在运行中")

func guiInstanceScopeHash(scopeKey string) string {
	clean := strings.TrimSpace(scopeKey)
	if clean == "" {
		clean = "default"
	}
	sum := sha256.Sum256([]byte(clean))
	return hex.EncodeToString(sum[:])[:16]
}
