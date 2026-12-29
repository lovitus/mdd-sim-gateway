//go:build windows

package main

import (
	"context"
	"errors"
	"fmt"
	"net"
	"strings"
	"time"

	winio "github.com/Microsoft/go-winio"
	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/svc"
)

const hostedPCMNamedPipePrefix = `\\.\pipe\MDD.Agent.Media.`

// hostedPCMNamedPipeName constructs a safe per-call Windows Named Pipe path
// strictly isolated from the 4-slot management HTTP pipe.
func hostedPCMNamedPipeName(sessionToken string) (string, error) {
	clean := strings.TrimSpace(sessionToken)
	if len(clean) < 8 || len(clean) > 96 {
		return "", errors.New("invalid hosted PCM pipe identifier")
	}
	for _, r := range clean {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_' {
			continue
		}
		return "", errors.New("invalid hosted PCM pipe identifier character")
	}
	return hostedPCMNamedPipePrefix + clean, nil
}

// listenHostedPCMNamedPipe creates a single-use per-call Windows binary PCM
// named pipe locked via SDDL to LocalSystem, Administrators, and (when
// delegated) the exact authorized ordinary-user operator SID. It NEVER grants
// FILE_APPEND_DATA / FILE_CREATE_PIPE_INSTANCE.
func listenHostedPCMNamedPipe(pipeName, callerSID string) (net.Listener, error) {
	if !strings.HasPrefix(pipeName, hostedPCMNamedPipePrefix) {
		return nil, errors.New("refusing non-hosted PCM pipe path")
	}
	sddl := "D:P(A;;GA;;;SY)(A;;GA;;;BA)"
	if cleanSID := strings.TrimSpace(callerSID); cleanSID != "" {
		sid, err := windows.StringToSid(cleanSID)
		if err != nil {
			return nil, fmt.Errorf("invalid hosted PCM pipe caller SID: %w", err)
		}
		if !trustedManagementSID(sid) {
			sddl = fmt.Sprintf("D:P(A;;GA;;;SY)(A;;GA;;;BA)(A;;0x%x;;;%s)", managementPipeAccess, sid.String())
		}
	}
	return winio.ListenPipe(pipeName, &winio.PipeConfig{
		SecurityDescriptor: sddl,
		InputBufferSize:    16384,
		OutputBufferSize:   16384,
	})
}

func defaultHostedPCMPipeListen(pipeName, callerSID string) (net.Listener, error) {
	return listenHostedPCMNamedPipe(pipeName, callerSID)
}

func defaultHostedPCMPipeDial(ctx context.Context, pipeName string) (net.Conn, error) {
	inst, err := installedManagementService()
	if err != nil {
		return nil, err
	}
	return dialHostedPCMNamedPipe(ctx, pipeName, inst)
}

// dialHostedPCMNamedPipe connects the interactive MDD Agent.exe process to a
// per-call Session-0 binary PCM named pipe and verifies the server PID and
// signed service executable image identity before returning the connection.
func dialHostedPCMNamedPipe(ctx context.Context, pipeName string, expected managementInstallation) (net.Conn, error) {
	if !strings.HasPrefix(pipeName, hostedPCMNamedPipePrefix) {
		return nil, errors.New("refusing non-hosted PCM pipe path")
	}
	conn, err := winio.DialPipeAccess(ctx, pipeName, managementPipeAccess)
	if err != nil {
		return nil, err
	}
	ok := false
	defer func() {
		if !ok {
			_ = conn.Close()
		}
	}()
	fd, valid := conn.(interface{ Fd() uintptr })
	if !valid {
		return nil, errors.New("hosted PCM pipe handle unavailable")
	}
	var pid uint32
	if err := windows.GetNamedPipeServerProcessId(windows.Handle(fd.Fd()), &pid); err != nil {
		return nil, err
	}
	current, err := installedManagementService()
	if err != nil || current.state != svc.Running || current.pid == 0 || pid != current.pid ||
		!sameWindowsPath(expected.image, current.image) || !sameWindowsPath(expected.path, current.path) {
		return nil, errors.New("hosted PCM pipe server does not match running MDDAgent service")
	}
	process, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION|windows.SYNCHRONIZE, false, pid)
	if err != nil {
		return nil, err
	}
	defer func() {
		if !ok {
			_ = windows.CloseHandle(process)
		}
	}()
	buf := make([]uint16, 32768)
	n := uint32(len(buf))
	if err := windows.QueryFullProcessImageName(process, 0, &buf[0], &n); err != nil {
		return nil, err
	}
	if !sameWindowsPath(windows.UTF16ToString(buf[:n]), current.image) {
		return nil, errors.New("hosted PCM pipe service image mismatch")
	}
	if err := managementPathProtected(current.image, false); err != nil {
		return nil, err
	}
	var recheck uint32
	if err := windows.GetNamedPipeServerProcessId(windows.Handle(fd.Fd()), &recheck); err != nil || recheck != pid {
		return nil, errors.New("hosted PCM pipe server changed while connecting")
	}
	if result, waitErr := windows.WaitForSingleObject(process, 0); waitErr != nil || result != uint32(windows.WAIT_TIMEOUT) {
		return nil, errors.New("hosted PCM pipe service exited")
	}
	_ = conn.SetDeadline(time.Time{})
	ok = true
	return &verifiedManagementConn{Conn: conn, process: process}, nil
}
