//go:build gui && darwin

package main

func notifyExistingGUIInstance(_ guiLaunchOptions) bool {
	return false
}

func runPlatformGUI(settings config, configPath string, _ guiLaunchOptions) error {
	return runFyneGUI(settings, configPath)
}
