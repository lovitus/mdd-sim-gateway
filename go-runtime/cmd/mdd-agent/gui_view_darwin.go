//go:build gui && darwin

package main

import (
	"fyne.io/fyne/v2/container"
	"fyne.io/fyne/v2/theme"
)

func buildPlatformTabs(ctrl *guiController) ([]*container.TabItem, desktopViewHooks) {
	return []*container.TabItem{
		container.NewTabItemWithIcon("概览", theme.ComputerIcon(), ctrl.buildOverviewPanel()),
		container.NewTabItemWithIcon("配置", theme.SettingsIcon(), ctrl.buildSettingsPanel()),
		container.NewTabItemWithIcon("诊断", theme.InfoIcon(), ctrl.buildDiagnosticsPanel()),
	}, nil
}
