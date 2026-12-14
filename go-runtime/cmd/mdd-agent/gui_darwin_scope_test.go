//go:build gui && darwin

package main

import (
	"go/build"
	"slices"
	"strings"
	"testing"

	"fyne.io/fyne/v2/container"
	"fyne.io/fyne/v2/test"
	"fyne.io/fyne/v2/widget"
)

func TestGUIDarwinScopePreservedAgentAccessOnly(t *testing.T) {
	application := test.NewApp()
	defer application.Quit()
	window := application.NewWindow("MDD Agent")
	defer window.Close()

	settings, err := newEditableConfig()
	if err != nil {
		t.Fatal(err)
	}
	ctrl := &guiController{
		app:      application,
		ctx:      t.Context(),
		window:   window,
		settings: settings,
		refresh:  make(chan struct{}, 1),
	}
	window.SetContent(ctrl.content())

	var tabs *container.AppTabs
	for _, obj := range test.LaidOutObjects(window.Content()) {
		if found, ok := obj.(*container.AppTabs); ok {
			tabs = found
			break
		}
	}
	if tabs == nil {
		t.Fatal("expected AppTabs on macOS")
	}
	if len(tabs.Items) != 3 {
		t.Fatalf("macOS tab count = %d, want 3", len(tabs.Items))
	}
	gotTitles := []string{tabs.Items[0].Text, tabs.Items[1].Text, tabs.Items[2].Text}
	wantTitles := []string{"概览", "配置", "诊断"}
	if !slices.Equal(gotTitles, wantTitles) {
		t.Fatalf("macOS tabs = %v, want %v", gotTitles, wantTitles)
	}

	var texts []string
	for _, tab := range tabs.Items {
		tabs.Select(tab)
		for _, obj := range test.LaidOutObjects(window.Content()) {
			switch v := obj.(type) {
			case *widget.Label:
				texts = append(texts, v.Text)
			case *widget.Button:
				texts = append(texts, v.Text)
			}
		}
	}
	joined := strings.Join(texts, "\n")
	forbidden := []string{
		"通信",
		"设备与4G",
		"连接与服务",
		"拨号",
		"挂断",
		"发送短信",
		"Verify 4G Quarantine",
		"验证 4G 隔离",
		"Release USB/IP",
		"释放 USB/IP",
		"登录 Core",
		"WASAPI",
		"本地代理池",
	}
	for _, token := range forbidden {
		if strings.Contains(joined, token) {
			t.Fatalf("macOS UI unexpectedly exposed Windows-only control/panel %q", token)
		}
	}
}

func TestGUIDarwinBuildExcludesWindowsCommsAndMalgo(t *testing.T) {
	ctx := build.Default
	ctx.GOOS = "darwin"
	ctx.BuildTags = []string{"gui"}
	pkg, err := ctx.ImportDir(".", 0)
	if err != nil {
		t.Fatalf("ImportDir: %v", err)
	}
	for _, file := range pkg.GoFiles {
		if strings.Contains(file, "desktop_comms") ||
			strings.Contains(file, "desktop_audio") ||
			strings.Contains(file, "desktop_devices") ||
			strings.Contains(file, "desktop_proxypool") ||
			strings.Contains(file, "gui_proxypool") ||
			strings.Contains(file, "gui_view_windows") {
			t.Fatalf("darwin gui build unexpectedly includes %s", file)
		}
	}
	for _, imp := range pkg.Imports {
		if strings.Contains(imp, "malgo") ||
			strings.Contains(imp, "desktopmedia") ||
			strings.Contains(imp, "clientproxy") ||
			strings.Contains(imp, "sing-box") {
			t.Fatalf("darwin gui build unexpectedly imports %s", imp)
		}
	}
}
