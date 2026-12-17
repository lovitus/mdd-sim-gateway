//go:build !windows

package main

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/agentsim"
)

func startOwnerESIMProxyBridge(_ context.Context, rawProfile json.RawMessage) (*agentsim.ProxySOCKS5, func(), error) {
	if !hasRawProxyProfile(rawProfile) {
		return nil, nil, nil
	}
	return nil, nil, errors.New("owner eSIM proxy profile bridge is only supported on Windows")
}
