//go:build windows

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/url"
	"strings"
	"time"

	"github.com/lovitus/mdd-sim-gateway/go-runtime/clientproxy"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/agentsim"
)

func marshalESIMProxyProfile(profile *clientproxy.Profile) (json.RawMessage, error) {
	if profile == nil {
		return nil, nil
	}
	raw, err := json.Marshal(profile)
	if err != nil {
		return nil, fmt.Errorf("marshal SM-DP+ proxy profile: %w", err)
	}
	return json.RawMessage(raw), nil
}

// startOwnerESIMProxyBridge launches a loopback SOCKS5 bridge owned by the
// Windows hardware owner (service or standalone runtime) so quitting the
// desktop GUI never severs the proxy path under an accepted SM-DP+ download (H7).
func startOwnerESIMProxyBridge(ctx context.Context, rawProfile json.RawMessage) (*agentsim.ProxySOCKS5, func(), error) {
	if !hasRawProxyProfile(rawProfile) {
		return nil, nil, nil
	}
	var profile clientproxy.Profile
	dec := json.NewDecoder(bytes.NewReader(rawProfile))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&profile); err != nil {
		return nil, nil, fmt.Errorf("decode owner SM-DP+ proxy profile: %w", err)
	}
	if err := dec.Decode(&struct{}{}); err != io.EOF {
		return nil, nil, fmt.Errorf("decode owner SM-DP+ proxy profile: trailing data")
	}
	bridge, err := clientproxy.StartBridge(ctx, profile, clientproxy.BridgeOptions{
		ConnectTimeout: 12 * time.Second,
	})
	if err != nil {
		return nil, nil, fmt.Errorf("start owner SM-DP+ proxy bridge: %w", err)
	}
	parsed, err := url.Parse(bridge.ProxyURL())
	if err != nil || strings.TrimSpace(parsed.Host) == "" {
		_ = bridge.Close()
		return nil, nil, fmt.Errorf("parse owner SM-DP+ proxy bridge URL: %v", err)
	}
	spec := &agentsim.ProxySOCKS5{Address: parsed.Host}
	if parsed.User != nil {
		spec.Username = parsed.User.Username()
		spec.Password, _ = parsed.User.Password()
	}
	return spec, func() { _ = bridge.Close() }, nil
}
