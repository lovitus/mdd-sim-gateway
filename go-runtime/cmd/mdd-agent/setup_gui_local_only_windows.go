//go:build gui && windows

package main

import (
	"context"

	"fyne.io/fyne/v2"
	"fyne.io/fyne/v2/dialog"
	"fyne.io/fyne/v2/theme"
	"fyne.io/fyne/v2/widget"
)

func buildLocalOnlySetupAction(ctx context.Context, window fyne.Window, onReady func(config, string)) fyne.CanvasObject {
	if onReady == nil {
		return nil
	}
	btn := widget.NewButtonWithIcon("仅本机离线模式 (Local-Only)", theme.ComputerIcon(), func() {
		// Validate that no Windows service exists and machine-wide mutex is available
		// before entering standalone Local-Only mode.
		standalone, err := newStandaloneInProcessLocalOpsClient(ctx)
		if err != nil {
			if window != nil {
				dialog.ShowError(err, window)
			}
			return
		}
		setPendingStandaloneLocalOps(standalone)
		onReady(config{OperationTimeoutSeconds: 45}, "")
	})
	return btn
}

var pendingStandaloneLocalOps *standaloneInProcessLocalOpsClient

func setPendingStandaloneLocalOps(ops *standaloneInProcessLocalOpsClient) {
	if pendingStandaloneLocalOps != nil && pendingStandaloneLocalOps != ops {
		pendingStandaloneLocalOps.Close()
	}
	pendingStandaloneLocalOps = ops
}

func takePendingStandaloneLocalOps() *standaloneInProcessLocalOpsClient {
	ops := pendingStandaloneLocalOps
	pendingStandaloneLocalOps = nil
	return ops
}
