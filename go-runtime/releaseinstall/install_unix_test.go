//go:build !windows

package releaseinstall

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"syscall"
	"testing"

	"github.com/lovitus/mdd-sim-gateway/go-runtime/releasebundle"
)

type fakeReloader struct {
	calls    int
	failures int
}

func (reloader *fakeReloader) DaemonReload() error {
	reloader.calls++
	if reloader.failures > 0 {
		reloader.failures--
		return os.ErrInvalid
	}
	return nil
}

func TestActivateLockedInstallsUpgradesAndRollsBackWithoutStartingServices(t *testing.T) {
	layout, identity := testLayout(t)
	firstSource, first := testBundle(t, filepath.Join(t.TempDir(), "first"), "release-001", "a")
	secondSource, second := testBundle(t, filepath.Join(t.TempDir(), "second"), "release-002", "b")
	if err := prepareLayout(layout, identity); err != nil {
		t.Fatal(err)
	}
	reloader := &fakeReloader{}
	for _, item := range []struct {
		source   string
		manifest releasebundle.Manifest
	}{
		{firstSource, first}, {secondSource, second}, {firstSource, first},
	} {
		receipt, err := activateLocked(context.Background(), item.source, item.manifest, layout, identity, reloader)
		if err != nil || receipt.State != StateApplied {
			t.Fatalf("receipt=%+v err=%v", receipt, err)
		}
		want := filepath.Join(layout.ReleasesDirectory, item.manifest.ReleaseID)
		if got, err := currentTarget(layout.CurrentLink); err != nil || got != want {
			t.Fatalf("current=%q want=%q err=%v", got, want, err)
		}
	}
	if reloader.calls != 3 {
		t.Fatalf("daemon reload calls=%d", reloader.calls)
	}
	for link, target := range map[string]string{
		filepath.Join(layout.LibexecDirectory, "mdd-core"):                filepath.Join(layout.CurrentLink, "mdd-core"),
		filepath.Join(layout.LibexecDirectory, "mdd-agent"):               filepath.Join(layout.CurrentLink, "mdd-agent"),
		filepath.Join(layout.LibexecDirectory, "mdd-call-audio-helper"):   filepath.Join(layout.CurrentLink, "mdd-call-audio-helper"),
		filepath.Join(layout.LibexecDirectory, "mdd-updater"):             filepath.Join(layout.CurrentLink, "mdd-updater"),
		filepath.Join(layout.LibexecDirectory, "xray"):                    filepath.Join(layout.CurrentLink, "xray"),
		filepath.Join(layout.UnitDirectory, "mdd-core.service"):           filepath.Join(layout.CurrentLink, "mdd-core.service"),
		filepath.Join(layout.UnitDirectory, "mdd-agent.service"):          filepath.Join(layout.CurrentLink, "mdd-agent.service"),
		filepath.Join(layout.UnitDirectory, "mdd-cellular-guard.service"): filepath.Join(layout.CurrentLink, "mdd-cellular-guard.service"),
		filepath.Join(layout.UnitDirectory, "mdd-updater.service"):        filepath.Join(layout.CurrentLink, "mdd-updater.service"),
		filepath.Join(layout.UnitDirectory, "mdd-updater.path"):           filepath.Join(layout.CurrentLink, "mdd-updater.path"),
		filepath.Join(layout.LibexecDirectory, "mdd-vowifi"):              filepath.Join(layout.CurrentLink, "mdd-vowifi"),
		filepath.Join(layout.UnitDirectory, "mdd-vowifi@.service"):        filepath.Join(layout.CurrentLink, "mdd-vowifi@.service"),
		filepath.Join(layout.UnitDirectory, "mdd-provider-apply.service"): filepath.Join(layout.CurrentLink, "mdd-provider-apply.service"),
		filepath.Join(layout.UnitDirectory, "mdd-egress.service"):         filepath.Join(layout.CurrentLink, "mdd-egress.service"),
	} {
		if got, err := os.Readlink(link); err != nil || got != target {
			t.Fatalf("link=%s target=%q err=%v", link, got, err)
		}
	}
}

func TestActivateLockedRestoresPreviousReleaseWhenReloadFails(t *testing.T) {
	layout, identity := testLayout(t)
	firstSource, first := testBundle(t, filepath.Join(t.TempDir(), "first"), "release-001", "a")
	secondSource, second := testBundle(t, filepath.Join(t.TempDir(), "second"), "release-002", "b")
	if err := prepareLayout(layout, identity); err != nil {
		t.Fatal(err)
	}
	if _, err := activateLocked(context.Background(), firstSource, first, layout, identity, &fakeReloader{}); err != nil {
		t.Fatal(err)
	}
	reloader := &fakeReloader{failures: 1}
	receipt, err := activateLocked(context.Background(), secondSource, second, layout, identity, reloader)
	if err == nil || receipt.State != StateRolledBack {
		t.Fatalf("receipt=%+v err=%v", receipt, err)
	}
	want := filepath.Join(layout.ReleasesDirectory, first.ReleaseID)
	if got, targetErr := currentTarget(layout.CurrentLink); targetErr != nil || got != want {
		t.Fatalf("current=%q want=%q err=%v", got, want, targetErr)
	}
}

func TestActivateLockedRemovesNewStableLinksWhenInitialReloadFails(t *testing.T) {
	layout, identity := testLayout(t)
	source, manifest := testBundle(t, filepath.Join(t.TempDir(), "first"), "release-links", "c")
	if err := prepareLayout(layout, identity); err != nil {
		t.Fatal(err)
	}
	receipt, err := activateLocked(context.Background(), source, manifest, layout, identity, &fakeReloader{failures: 1})
	if err == nil || receipt.State != StateRolledBack {
		t.Fatalf("receipt=%+v err=%v", receipt, err)
	}
	if current, currentErr := currentTarget(layout.CurrentLink); currentErr != nil || current != "" {
		t.Fatalf("current=%q err=%v", current, currentErr)
	}
	for _, path := range []string{
		filepath.Join(layout.LibexecDirectory, "mdd-core"),
		filepath.Join(layout.LibexecDirectory, "mdd-agent"),
		filepath.Join(layout.LibexecDirectory, "mdd-call-audio-helper"),
		filepath.Join(layout.LibexecDirectory, "mdd-vowifi"),
		filepath.Join(layout.UnitDirectory, "mdd-core.service"),
		filepath.Join(layout.UnitDirectory, "mdd-agent.service"),
		filepath.Join(layout.UnitDirectory, "mdd-cellular-guard.service"),
		filepath.Join(layout.UnitDirectory, "mdd-vowifi@.service"),
		filepath.Join(layout.UnitDirectory, "mdd-provider-apply.service"),
		filepath.Join(layout.UnitDirectory, "mdd-egress.service"),
	} {
		if _, statErr := os.Lstat(path); !os.IsNotExist(statErr) {
			t.Fatalf("new stable link remains after rollback: %s err=%v", path, statErr)
		}
	}
}

func TestRecoverLockedCompletesManualRollback(t *testing.T) {
	layout, identity := testLayout(t)
	firstSource, first := testBundle(t, filepath.Join(t.TempDir(), "first"), "release-001", "a")
	secondSource, second := testBundle(t, filepath.Join(t.TempDir(), "second"), "release-002", "b")
	if err := prepareLayout(layout, identity); err != nil {
		t.Fatal(err)
	}
	if _, err := activateLocked(context.Background(), firstSource, first, layout, identity, &fakeReloader{}); err != nil {
		t.Fatal(err)
	}
	receipt, err := activateLocked(context.Background(), secondSource, second, layout, identity, &fakeReloader{failures: 2})
	if err == nil || receipt.State != StateManualRecovery {
		t.Fatalf("receipt=%+v err=%v", receipt, err)
	}
	recovered, err := recoverLocked(context.Background(), layout, &fakeReloader{})
	if err != nil || recovered.State != StateRolledBack {
		t.Fatalf("recovered=%+v err=%v", recovered, err)
	}
}

func TestRecoverLockedReconcilesLegacyStableLinksAfterCrash(t *testing.T) {
	layout, identity := testLayout(t)
	legacySource, legacy := testLegacyBundle(t, filepath.Join(t.TempDir(), "legacy"), "release-legacy", "d")
	candidateSource, candidate := testBundle(t, filepath.Join(t.TempDir(), "candidate"), "release-v2", "e")
	if err := prepareLayout(layout, identity); err != nil {
		t.Fatal(err)
	}
	if _, err := activateLocked(context.Background(), legacySource, legacy, layout, identity, &fakeReloader{}); err != nil {
		t.Fatal(err)
	}
	previous := filepath.Join(layout.ReleasesDirectory, legacy.ReleaseID)
	target := filepath.Join(layout.ReleasesDirectory, candidate.ReleaseID)
	if err := stageRelease(candidateSource, target, candidate, identity.RootUID, identity.RootGID); err != nil {
		t.Fatal(err)
	}
	if _, err := openJournal(layout.ReceiptDirectory, candidate.ReleaseID, previous, target); err != nil {
		t.Fatal(err)
	}
	if err := reconcileStableLinks(layout, &candidate); err != nil {
		t.Fatal(err)
	}
	if err := switchLink(layout.CurrentLink, target); err != nil {
		t.Fatal(err)
	}
	audioLink := filepath.Join(layout.LibexecDirectory, "mdd-call-audio-helper")
	if _, err := os.Lstat(audioLink); err != nil {
		t.Fatalf("candidate audio link was not created: %v", err)
	}
	receipt, err := recoverLocked(context.Background(), layout, &fakeReloader{})
	if err != nil || receipt.State != StateRolledBack {
		t.Fatalf("receipt=%+v err=%v", receipt, err)
	}
	if current, err := currentTarget(layout.CurrentLink); err != nil || current != previous {
		t.Fatalf("current=%q want=%q err=%v", current, previous, err)
	}
	for _, removed := range []string{
		audioLink,
		filepath.Join(layout.UnitDirectory, "mdd-cellular-guard.service"),
		filepath.Join(layout.UnitDirectory, "mdd-provider-apply.service"),
		filepath.Join(layout.UnitDirectory, "mdd-egress.service"),
	} {
		if _, err := os.Lstat(removed); !os.IsNotExist(err) {
			t.Fatalf("candidate-only stable link remains after recovery: %s err=%v", removed, err)
		}
	}
}

func TestActivateLockedRejectsUnmanagedStablePath(t *testing.T) {
	layout, identity := testLayout(t)
	source, manifest := testBundle(t, filepath.Join(t.TempDir(), "first"), "release-001", "a")
	if err := prepareLayout(layout, identity); err != nil {
		t.Fatal(err)
	}
	stable := filepath.Join(layout.LibexecDirectory, "mdd-core")
	if err := os.WriteFile(stable, []byte("unmanaged"), 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := activateLocked(context.Background(), source, manifest, layout, identity, &fakeReloader{}); err == nil {
		t.Fatal("unmanaged stable executable was overwritten")
	}
	payload, err := os.ReadFile(stable)
	if err != nil || string(payload) != "unmanaged" {
		t.Fatalf("stable payload=%q err=%v", payload, err)
	}
}

func TestPrepareLayoutAcceptsExistingRootOwnedConfigDirectory(t *testing.T) {
	layout, identity := testLayout(t)
	if err := os.Mkdir(layout.ConfigDirectory, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := prepareLayout(layout, identity); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(layout.ConfigDirectory)
	if err != nil {
		t.Fatal(err)
	}
	uid, gid, ok := owner(info)
	if !ok || uid != identity.RootUID || gid != identity.RootGID || info.Mode().Perm() != 0o755 {
		t.Fatalf("config directory owner=%d:%d mode=%#o", uid, gid, info.Mode().Perm())
	}
}

func TestPrepareLayoutCreatesReadOnlyEgressDesiredBoundary(t *testing.T) {
	layout, identity := testLayout(t)
	if err := prepareLayout(layout, identity); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(filepath.Dir(layout.SystemState), "mdd-egress-config")
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	uid, gid, ok := owner(info)
	if !ok || uid != identity.RootUID || gid != identity.ServiceGID || info.Mode().Perm() != 0o750 {
		t.Fatalf("egress config directory owner=%d:%d mode=%#o", uid, gid, info.Mode().Perm())
	}
}

func TestActivatePreservesModesUnderRestrictiveCallerUmask(t *testing.T) {
	layout, identity := testLayout(t)
	source, manifest := testBundle(t, filepath.Join(t.TempDir(), "umask-src"), "release-umask", "f")
	previousMask := syscall.Umask(0o077)
	defer syscall.Umask(previousMask)

	if err := prepareLayout(layout, identity); err != nil {
		t.Fatalf("first prepareLayout under 0077 umask: %v", err)
	}
	if err := prepareLayout(layout, identity); err != nil {
		t.Fatalf("second prepareLayout failed mode verification under 0077 umask: %v", err)
	}
	receipt, err := activateLocked(context.Background(), source, manifest, layout, identity, &fakeReloader{})
	if err != nil || receipt.State != StateApplied {
		t.Fatalf("activateLocked under 0077 umask: receipt=%+v err=%v", receipt, err)
	}
	installedDir := filepath.Join(layout.ReleasesDirectory, manifest.ReleaseID)
	for path, wantMode := range map[string]os.FileMode{
		layout.ReleasesDirectory:                    0o755,
		layout.LibexecDirectory:                     0o755,
		layout.ConfigDirectory:                      0o755,
		layout.StateDirectory:                       0o700,
		filepath.Join(installedDir, "mdd-core"):     0o755,
		filepath.Join(installedDir, "manifest.json"): 0o644,
	} {
		info, statErr := os.Lstat(path)
		if statErr != nil || info.Mode().Perm() != wantMode {
			t.Fatalf("path=%s mode=%#o want=%#o err=%v", path, info.Mode().Perm(), wantMode, statErr)
		}
	}
}

func TestInstallReleaseScriptSetsUmaskAndChecksSystemd240(t *testing.T) {
	scriptPath := filepath.Join("..", "release", "install-release.sh")
	raw, err := os.ReadFile(scriptPath)
	if err != nil {
		t.Fatal(err)
	}
	content := string(raw)
	if !strings.Contains(content, "umask 022") {
		t.Fatal("install-release.sh does not enforce umask 022")
	}
	if !strings.Contains(content, "require_systemd_version") {
		t.Fatal("install-release.sh does not define require_systemd_version")
	}
	extractShellFunction := func(name string) string {
		marker := "\n" + name + "() {\n"
		idx := strings.Index(content, marker)
		if idx < 0 {
			t.Fatalf("missing function %s in install-release.sh", name)
		}
		rest := content[idx+len(marker):]
		end := strings.Index(rest, "\n}\n")
		if end < 0 {
			t.Fatalf("unterminated function %s in install-release.sh", name)
		}
		return rest[:end]
	}
	for _, mustCheck := range []string{"install_release", "preflight_release", "start_services", "restart_services"} {
		if !strings.Contains(extractShellFunction(mustCheck), "require_systemd_version /bin/systemctl") {
			t.Fatalf("%s must enforce require_systemd_version /bin/systemctl", mustCheck)
		}
	}
	for _, mustSkip := range []string{"require_host", "stop_server_services", "uninstall_software", "show_status"} {
		if strings.Contains(extractShellFunction(mustSkip), "require_systemd_version") {
			t.Fatalf("%s must not invoke require_systemd_version (breaks stop/uninstall shims)", mustSkip)
		}
	}

	dir := t.TempDir()
	oldSystemctl := filepath.Join(dir, "systemctl-239")
	if err := os.WriteFile(oldSystemctl, []byte("#!/bin/sh\nprintf 'systemd 239 (239-18)\\n+PAM +AUDIT\\n'\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	newSystemctl := filepath.Join(dir, "systemctl-252")
	if err := os.WriteFile(newSystemctl, []byte("#!/bin/sh\nprintf 'systemd 252 (252.30-1~deb12u2)\\n+PAM +AUDIT\\n'\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	harness := strings.Split(content, "\ncommand=${1:-help}\n")[0]
	checkCmd := exec.Command("/bin/sh", "-c", harness+"\n[ \"$(umask)\" = 0022 ] || [ \"$(umask)\" = 022 ] || exit 9\nrequire_systemd_version \"$1\"\n", "sh", newSystemctl)
	if out, err := checkCmd.CombinedOutput(); err != nil {
		t.Fatalf("systemd 252 rejected: err=%v out=%s", err, out)
	}
	rejectCmd := exec.Command("/bin/sh", "-c", harness+"\nrequire_systemd_version \"$1\"\n", "sh", oldSystemctl)
	out, err := rejectCmd.CombinedOutput()
	if err == nil || !strings.Contains(string(out), "systemd >= 240") {
		t.Fatalf("systemd 239 was not rejected cleanly: err=%v out=%s", err, out)
	}
	// Verify behavioral entrypoints: install/preflight/start/restart reject systemd 239 before touching release/config.
	rewritten := strings.ReplaceAll(harness, "require_systemd_version /bin/systemctl", "require_systemd_version \""+oldSystemctl+"\"")
	for _, fnCall := range []string{"install_release /tmp/unused", "preflight_release /tmp/unused", "start_services", "restart_services"} {
		cmd := exec.Command("/bin/sh", "-c", rewritten+"\nrequire_host() { :; }\n"+fnCall+"\n")
		fnOut, fnErr := cmd.CombinedOutput()
		if fnErr == nil || !strings.Contains(string(fnOut), "systemd >= 240") {
			t.Fatalf("%s did not reject systemd 239: err=%v out=%s", fnCall, fnErr, fnOut)
		}
	}
	// Verify stop/uninstall never invoke require_systemd_version even if --version would exit 99.
	poisonVersion := strings.ReplaceAll(harness, "require_systemd_version /bin/systemctl", "exit 99")
	stopCheck := exec.Command("/bin/sh", "-c", poisonVersion+"\nrequire_host() { :; }\nprovider_units() { :; }\nassert_inactive() { :; }\n"+
		strings.ReplaceAll(extractShellFunction("stop_server_services"), "/bin/systemctl", "true")+"\n")
	if stopOut, stopErr := stopCheck.CombinedOutput(); stopErr != nil {
		t.Fatalf("stop_server_services unexpectedly invoked version check: err=%v out=%s", stopErr, stopOut)
	}
}

func testLayout(t *testing.T) (Layout, Identity) {
	t.Helper()
	root := t.TempDir()
	for _, path := range []string{
		filepath.Join(root, "usr", "lib"), filepath.Join(root, "usr", "libexec"),
		filepath.Join(root, "etc", "systemd", "system"), filepath.Join(root, "var", "lib"),
	} {
		if err := os.MkdirAll(path, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	uid, gid := os.Getuid(), os.Getgid()
	serviceUID, serviceGID := uid, gid
	if serviceUID == 0 {
		serviceUID, serviceGID = 1, 1
	}
	layout := Layout{
		ReleasesDirectory: filepath.Join(root, "usr", "lib", "mdd", "releases"),
		CurrentLink:       filepath.Join(root, "usr", "lib", "mdd", "current"),
		LibexecDirectory:  filepath.Join(root, "usr", "libexec", "mdd"),
		UnitDirectory:     filepath.Join(root, "etc", "systemd", "system"),
		ConfigDirectory:   filepath.Join(root, "etc", "mdd"),
		StateDirectory:    filepath.Join(root, "var", "lib", "mdd"),
		ProviderState:     filepath.Join(root, "var", "lib", "mdd", "providers"),
		SystemState:       filepath.Join(root, "var", "lib", "mdd-system"),
		ReceiptDirectory:  filepath.Join(root, "var", "lib", "mdd-system", "release-install"),
	}
	return layout, Identity{RootUID: uid, RootGID: gid, ServiceUID: serviceUID, ServiceGID: serviceGID}
}

func testBundle(t *testing.T, output, releaseID, marker string) (string, releasebundle.Manifest) {
	t.Helper()
	inputRoot := t.TempDir()
	type item struct {
		name, role string
		mode       os.FileMode
	}
	items := []item{
		{"mdd-core", releasebundle.RoleCore, 0o755}, {"mdd-agent", releasebundle.RoleAgent, 0o755},
		{"mdd-call-audio-helper", releasebundle.RoleAgentAudio, 0o755},
		{"mdd-updater", releasebundle.RoleUpdater, 0o755},
		{"xray", releasebundle.RoleXray, 0o755},
		{"xray-source.tar.gz", releasebundle.RoleXraySource, 0o644},
		{"XRAY-NOTICE.md", releasebundle.RoleXrayNotice, 0o644},
		{"mdd-vowifi", releasebundle.RoleProvider, 0o755},
		{"mdd-core.service", releasebundle.RoleCoreUnit, 0o644}, {"mdd-agent.service", releasebundle.RoleAgentUnit, 0o644},
		{"mdd-cellular-guard.service", releasebundle.RoleGuardUnit, 0o644},
		{"mdd-updater.service", releasebundle.RoleUpdaterUnit, 0o644}, {"mdd-updater.path", releasebundle.RoleUpdaterPath, 0o644},
		{"mdd-vowifi@.service", releasebundle.RoleProviderUnit, 0o644},
		{"mdd-provider-apply.service", releasebundle.RoleApplyUnit, 0o644},
		{"mdd-egress.service", releasebundle.RoleEgressUnit, 0o644},
		{"mdd-vowifi-source.tar.gz", releasebundle.RoleProviderSource, 0o644}, {"LICENSE-NOTICE.md", releasebundle.RoleProviderNotice, 0o644},
		{"LICENSE", releasebundle.RoleProjectLicense, 0o644}, {"NOTICE", releasebundle.RoleProjectNotice, 0o644},
		{"THIRD_PARTY_LICENSES.md", releasebundle.RoleThirdParty, 0o644}, {"go-dependency-licenses.tar.gz", releasebundle.RoleGoLicenses, 0o644},
	}
	inputs := make([]releasebundle.Input, 0, len(items))
	for _, item := range items {
		path := filepath.Join(inputRoot, item.name)
		if err := os.WriteFile(path, []byte(item.role+marker), item.mode); err != nil {
			t.Fatal(err)
		}
		input := releasebundle.Input{Name: item.name, Role: item.role, Mode: item.mode, SourcePath: path}
		if item.mode == 0o755 {
			input.GoVersion = runtime.Version()
		}
		inputs = append(inputs, input)
	}
	manifest, err := releasebundle.CreateDirectory(output, releasebundle.Manifest{
		ReleaseID: releaseID, SourceRevision: strings.Repeat(marker, 40), OS: "linux", Architecture: runtime.GOARCH,
	}, inputs)
	if err != nil {
		t.Fatal(err)
	}
	return output, manifest
}

func testLegacyBundle(t *testing.T, output, releaseID, marker string) (string, releasebundle.Manifest) {
	t.Helper()
	if err := os.MkdirAll(output, 0o755); err != nil {
		t.Fatal(err)
	}
	type item struct {
		name, role string
		mode       os.FileMode
	}
	items := []item{
		{"mdd-core", releasebundle.RoleCore, 0o755},
		{"mdd-agent", releasebundle.RoleAgent, 0o755},
		{"mdd-vowifi", releasebundle.RoleProvider, 0o755},
		{"mdd-core.service", releasebundle.RoleCoreUnit, 0o644},
		{"mdd-agent.service", releasebundle.RoleAgentUnit, 0o644},
		{"mdd-vowifi@.service", releasebundle.RoleProviderUnit, 0o644},
		{"mdd-vowifi-source.tar.gz", releasebundle.RoleProviderSource, 0o644},
		{"LICENSE-NOTICE.md", releasebundle.RoleProviderNotice, 0o644},
	}
	manifest := releasebundle.Manifest{
		SchemaVersion: 1, ReleaseID: releaseID, SourceRevision: strings.Repeat(marker, 40),
		OS: "linux", Architecture: runtime.GOARCH,
	}
	for _, item := range items {
		payload := []byte(item.role + marker)
		if err := os.WriteFile(filepath.Join(output, item.name), payload, item.mode); err != nil {
			t.Fatal(err)
		}
		digest := sha256.Sum256(payload)
		artifact := releasebundle.Artifact{
			Name: item.name, Role: item.role, Mode: "0644", Size: int64(len(payload)),
			SHA256: fmt.Sprintf("%x", digest[:]),
		}
		if item.mode == 0o755 {
			artifact.Mode, artifact.GoVersion = "0755", runtime.Version()
		}
		manifest.Artifacts = append(manifest.Artifacts, artifact)
	}
	sort.Slice(manifest.Artifacts, func(left, right int) bool {
		return manifest.Artifacts[left].Name < manifest.Artifacts[right].Name
	})
	payload, err := json.MarshalIndent(manifest, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(output, "manifest.json"), append(payload, '\n'), 0o644); err != nil {
		t.Fatal(err)
	}
	loaded, err := releasebundle.LoadDirectory(output)
	if err != nil {
		t.Fatal(err)
	}
	return output, loaded
}
