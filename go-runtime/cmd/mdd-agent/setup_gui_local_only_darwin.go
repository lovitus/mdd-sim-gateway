//go:build gui && darwin

package main

import (
	"context"

	"fyne.io/fyne/v2"
)

func buildLocalOnlySetupAction(context.Context, fyne.Window, func(config, string)) fyne.CanvasObject {
	return nil
}
