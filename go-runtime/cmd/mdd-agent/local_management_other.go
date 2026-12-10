//go:build !windows

package main

import (
	"errors"
	"io"

	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/agentcontrol"
)

const localManagementEndpointsEnabled = false

func runServiceAccess([]string, io.Writer) error {
	return errors.New("service-access is only available for Windows services")
}

func setControllerDataGuard(*agentcontrol.Controller) {}

func closeControllerDataGuard(*agentcontrol.Controller) {}
