//go:build !windows

package main

import (
	"errors"
	"net"
)

func defaultHostedPCMPipeListen(_ string, _ string) (net.Listener, error) {
	return nil, errors.New("windows named pipes are unavailable on this platform")
}
