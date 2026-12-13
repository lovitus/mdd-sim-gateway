//go:build linux

package linuxdataguard

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/jsimonetti/rtnetlink"
	"github.com/mdlayher/netlink"
	"github.com/mdlayher/netlink/nlenc"
	"github.com/mdlayher/netlink/nltest"
	"golang.org/x/sys/unix"
)

func TestGuardCommandsWorkWithoutUdevPATHWithoutChangingProcessEnvironment(t *testing.T) {
	t.Setenv("PATH", "")
	output, err := runCommand(context.Background(), nil, "sh", "-c", "printf '%s' \"$PATH\"")
	if err != nil || string(output) != "/usr/sbin:/usr/bin:/sbin:/bin" {
		t.Fatalf("output=%q err=%v", output, err)
	}
	if os.Getenv("PATH") != "" {
		t.Fatal("guard changed its process environment")
	}
	if _, err := runCommand(context.Background(), nil, "mdd-nonexistent-command-fixture"); !errors.Is(err, exec.ErrNotFound) {
		t.Fatal("missing command was not rejected", err)
	}
}

func TestGuardCommandsPreserveExplicitPATH(t *testing.T) {
	directory := t.TempDir()
	if err := os.WriteFile(filepath.Join(directory, "guard-fixture"), []byte("#!/bin/sh\nprintf 'explicit'\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", directory)
	output, err := runCommand(context.Background(), nil, "guard-fixture")
	if err != nil || string(output) != "explicit" {
		t.Fatalf("output=%q err=%v", output, err)
	}
}

func TestGuardReloadDoesNotQueueNetworkManagerOrderedAfterIt(t *testing.T) {
	for _, active := range []bool{false, true} {
		for _, failReload := range []bool{false, true} {
			var calls [][]string
			failure := errors.New("D-Bus reload failed")
			guard := newGuard("/sys", "/etc", "/var/lib/mdd-agent", func(_ context.Context, _ []byte, command string, args ...string) ([]byte, error) {
				calls = append(calls, append([]string{command}, args...))
				if command == "systemctl" {
					if !reflect.DeepEqual(args, []string{"is-active", "--quiet", "NetworkManager.service"}) {
						t.Fatal("guard queued an ordered systemd job", args)
					}
					if !active {
						return nil, errors.New("inactive")
					}
					return nil, nil
				}
				if command != "busctl" || !reflect.DeepEqual(args, []string{"--system", "call", "org.freedesktop.NetworkManager", "/org/freedesktop/NetworkManager", "org.freedesktop.NetworkManager", "Reload", "u", "1"}) {
					t.Fatal("unexpected reload request", command, args)
				}
				if failReload {
					return nil, failure
				}
				return nil, nil
			})
			err := guard.reloadNetworkManager(context.Background())
			if active && failReload {
				if !errors.Is(err, failure) {
					t.Fatal("reload failure was hidden", err)
				}
			} else if err != nil {
				t.Fatal(err)
			}
			want := 1
			if active {
				want = 2
			}
			if len(calls) != want {
				t.Fatal("unexpected reload count", calls)
			}
		}
	}
}

func TestMergedConfigRequiresExactStrictGSMDeviceSpec(t *testing.T) {
	valid := []byte("# merged\n[keyfile]\nunmanaged-devices=interface-name:wwan0;type:gsm\n")
	if !mergedConfigHasStrictGSMGuard(valid) {
		t.Fatal("exact type:gsm device spec was not found")
	}
	for name, payload := range map[string][]byte{
		"wrong section": []byte("[device]\nunmanaged-devices=type:gsm\n"),
		"substring":     []byte("[keyfile]\nunmanaged-devices=except:type:gsm\n"),
		"missing":       []byte("[keyfile]\nunmanaged-devices=interface-name:wwan0\n"),
	} {
		t.Run(name, func(t *testing.T) {
			if mergedConfigHasStrictGSMGuard(payload) {
				t.Fatal("invalid merged config was accepted")
			}
		})
	}
}

func TestNFTContractRequiresBothExactDevgroupDropHooks(t *testing.T) {
	valid := []byte(`{
  "nftables": [
    {"metainfo":{"json_schema_version":1}},
    {"table":{"family":"inet","name":"mdd_cellular_guard","handle":1}},
    {"chain":{"family":"inet","table":"mdd_cellular_guard","name":"output","handle":2,"type":"filter","hook":"output","prio":0,"policy":"accept"}},
    {"rule":{"family":"inet","table":"mdd_cellular_guard","chain":"output","handle":3,"expr":[{"match":{"op":"==","left":{"meta":{"key":"oifgroup"}},"right":5063748}},{"counter":{"packets":0,"bytes":0}},{"drop":null}]}},
    {"chain":{"family":"inet","table":"mdd_cellular_guard","name":"input","handle":4,"type":"filter","hook":"input","prio":0,"policy":"accept"}},
    {"rule":{"family":"inet","table":"mdd_cellular_guard","chain":"input","handle":5,"expr":[{"match":{"op":"==","left":{"meta":{"key":"iifgroup"}},"right":5063748}},{"match":{"op":"in","left":{"ct":{"key":"state"}},"right":{"set":["established","related"]}}},{"counter":{"packets":0,"bytes":0}},{"accept":null}]}},
    {"rule":{"family":"inet","table":"mdd_cellular_guard","chain":"input","handle":6,"expr":[{"match":{"op":"==","left":{"meta":{"key":"iifgroup"}},"right":5063748}},{"counter":{"packets":0,"bytes":0}},{"drop":null}]}},
    {"chain":{"family":"inet","table":"mdd_cellular_guard","name":"forward","handle":7,"type":"filter","hook":"forward","prio":0,"policy":"accept"}},
    {"rule":{"family":"inet","table":"mdd_cellular_guard","chain":"forward","handle":8,"expr":[{"match":{"op":"==","left":{"meta":{"key":"iifgroup"}},"right":5063748}},{"counter":{"packets":0,"bytes":0}},{"drop":null}]}},
    {"rule":{"family":"inet","table":"mdd_cellular_guard","chain":"forward","handle":9,"expr":[{"match":{"op":"==","left":{"meta":{"key":"oifgroup"}},"right":5063748}},{"counter":{"packets":0,"bytes":0}},{"drop":null}]}}
  ]
}`)
	if err := verifyNFTContract(valid, nil); err != nil {
		t.Fatalf("valid nft contract: %v", err)
	}
	numericStates := []byte(strings.Replace(string(valid),
		`{"set":["established","related"]}`, `[2,4]`, 1))
	if err := verifyNFTContract(numericStates, nil); err != nil {
		t.Fatalf("nftables 1.0.2 numeric conntrack states rejected: %v", err)
	}
	wrongNumericState := []byte(strings.Replace(string(numericStates), `[2,4]`, `[2,8]`, 1))
	if err := verifyNFTContract(wrongNumericState, nil); err == nil {
		t.Fatal("numeric conntrack states accepted an unrelated state")
	}
	for name, replace := range map[string][2]string{
		"wrong group":   {"5063748", "5063749"},
		"wrong verdict": {`{"drop":null}`, `{"accept":null}`},
		"wrong hook":    {`"hook":"forward"`, `"hook":"input"`},
	} {
		t.Run(name, func(t *testing.T) {
			corrupt := []byte(stringReplaceOnce(string(valid), replace[0], replace[1]))
			if err := verifyNFTContract(corrupt, nil); err == nil {
				t.Fatal("corrupt nft contract was accepted")
			}
		})
	}
}

func TestNFTContractAcceptsOnlyDeclaredSocketMarkPermits(t *testing.T) {
	const mark = uint32(1291911169)
	payload := []byte(`{"nftables":[
{"table":{"family":"inet","name":"mdd_cellular_guard"}},
{"chain":{"family":"inet","table":"mdd_cellular_guard","name":"output","type":"filter","hook":"output","prio":0,"policy":"accept"}},
{"chain":{"family":"inet","table":"mdd_cellular_guard","name":"input","type":"filter","hook":"input","prio":0,"policy":"accept"}},
{"chain":{"family":"inet","table":"mdd_cellular_guard","name":"forward","type":"filter","hook":"forward","prio":0,"policy":"accept"}},
{"rule":{"family":"inet","table":"mdd_cellular_guard","chain":"output","expr":[{"match":{"op":"==","left":{"meta":{"key":"oifgroup"}},"right":5063748}},{"match":{"op":"==","left":{"meta":{"key":"oifname"}},"right":"wwan0"}},{"match":{"op":"==","left":{"socket":{"key":"cgroupv2","level":2}},"right":"system.slice/mdd-agent.service"}},{"match":{"op":"==","left":{"meta":{"key":"mark"}},"right":1291911169}},{"counter":{}},{"accept":null}]}},
{"rule":{"family":"inet","table":"mdd_cellular_guard","chain":"output","expr":[{"match":{"op":"==","left":{"meta":{"key":"oifgroup"}},"right":5063748}},{"counter":{}},{"drop":null}]}},
{"rule":{"family":"inet","table":"mdd_cellular_guard","chain":"input","expr":[{"match":{"op":"==","left":{"meta":{"key":"iifgroup"}},"right":5063748}},{"match":{"op":"in","left":{"ct":{"key":"state"}},"right":{"set":["established","related"]}}},{"counter":{}},{"accept":null}]}},
{"rule":{"family":"inet","table":"mdd_cellular_guard","chain":"input","expr":[{"match":{"op":"==","left":{"meta":{"key":"iifgroup"}},"right":5063748}},{"counter":{}},{"drop":null}]}},
{"rule":{"family":"inet","table":"mdd_cellular_guard","chain":"forward","expr":[{"match":{"op":"==","left":{"meta":{"key":"iifgroup"}},"right":5063748}},{"counter":{}},{"drop":null}]}},
{"rule":{"family":"inet","table":"mdd_cellular_guard","chain":"forward","expr":[{"match":{"op":"==","left":{"meta":{"key":"oifgroup"}},"right":5063748}},{"counter":{}},{"drop":null}]}}
]}`)
	if err := verifyNFTContract(payload, map[uint32]DataPermit{mark: {Interface: "wwan0"}}); err != nil {
		t.Fatalf("exact declared socket permit rejected: %v", err)
	}
	if err := verifyNFTContract(payload, nil); err == nil {
		t.Fatal("undeclared socket permit was accepted")
	}
	legacy := strings.Replace(string(payload), `"chain":"output","expr"`, `"chain":"output","handle":4,"expr"`, 1)
	legacy = strings.Replace(legacy, `"cgroupv2","level":2`, `"cgroupv2"`, 1)
	text := `meta oifgroup 5063748 meta oifname "wwan0" socket cgroupv2 level 2 "system.slice/mdd-agent.service" meta mark 1291911169 counter packets 0 bytes 0 accept # handle 4`
	if err := verifyNFTContract(withVerifiedCGroupLevels([]byte(legacy), text), map[uint32]DataPermit{mark: {Interface: "wwan0"}}); err != nil {
		t.Fatalf("verified legacy nft output rejected: %v", err)
	}
	for _, invalid := range []string{"", strings.Replace(text, "level 2", "level 1", 1),
		strings.Replace(text, "handle 4", "handle 5", 1), strings.Replace(text, agentCGroup, "system.slice/other.service", 1), text + "\n" + text} {
		if err := verifyNFTContract(withVerifiedCGroupLevels([]byte(legacy), invalid), map[uint32]DataPermit{mark: {Interface: "wwan0"}}); err == nil {
			t.Fatal("missing or mismatched cgroup-level evidence accepted")
		}
	}
	// The same real nft JSON contract used for static permits must require
	// the extra predicate for a dynamic owner, not accept a static fallback.
	dynamic := map[uint32]DataPermit{mark: {Interface: "wwan0", requiresRouteRealm: true, routeRealm: mark}}
	if err := verifyNFTContract(payload, dynamic); err == nil {
		t.Fatal("dynamic permit accepted without route proof")
	}
	proof := `{"match":{"op":"==","left":{"rt":{"key":"classid"}},"right":"1291911169"}},`
	withRealm := []byte(strings.Replace(string(payload), `{"counter":{}},{"accept":null}`, proof+`{"counter":{}},{"accept":null}`, 1))
	if err := verifyNFTContract(withRealm, dynamic); err != nil {
		t.Fatal("exact dynamic route proof rejected", err)
	}
	if err := verifyNFTContract([]byte(strings.Replace(string(withRealm), `"right":"1291911169"`, `"right":1291911169`, 1)), dynamic); err != nil {
		t.Fatal("numeric dynamic route proof rejected", err)
	}
	for _, corruptProof := range []string{
		strings.Replace(proof, "1291911169", "1291911170", 1),
		strings.Replace(proof, `"=="`, `"!="`, 1),
		strings.Replace(proof, `"rt"`, `"meta"`, 1),
		strings.Replace(proof, `"classid"`, `"mark"`, 1),
		strings.Replace(proof, `"1291911169"`, `"01291911169"`, 1),
		strings.Replace(proof, `"1291911169"`, `"cosmos"`, 1),
		proof + proof,
	} {
		corrupt := []byte(strings.Replace(string(withRealm), proof, corruptProof, 1))
		if err := verifyNFTContract(corrupt, dynamic); err == nil {
			t.Fatal("invalid dynamic route proof accepted", corruptProof)
		}
	}
	dynamic[mark] = DataPermit{Interface: "wwan0", requiresRouteRealm: true}
	if err := verifyNFTContract(payload, dynamic); err == nil {
		t.Fatal("missing dynamic state silently selected static compatibility")
	}
}

func TestExistingVHCIParentRequiresExactDurableIdentity(t *testing.T) {
	guard := newGuard("/sys", "/etc", "/var/lib/mdd-agent", func(_ context.Context, _ []byte, _ string, _ ...string) ([]byte, error) {
		return nil, nil
	})
	physicalID := "/sys/devices/platform/vhci_hcd.0/usb1/1-1"
	parent := usbParent{physicalID: physicalID, vendorID: 0x2c7c, productID: 0x0125, serial: "serial-a"}
	marker := importMarker{SchemaVersion: 1, PhysicalID: physicalID, VendorID: parent.vendorID,
		ProductID: parent.productID, Serial: parent.serial}
	if err := guard.verifyTrackedParents(map[string]usbParent{physicalID: parent}, map[string]importMarker{physicalID: marker}); err != nil {
		t.Fatalf("exact marker rejected: %v", err)
	}
	if err := guard.verifyTrackedParents(map[string]usbParent{physicalID: parent}, nil); err == nil {
		t.Fatal("untracked existing VHCI parent was accepted")
	}
	marker.Serial = "serial-b"
	if err := guard.verifyTrackedParents(map[string]usbParent{physicalID: parent}, map[string]importMarker{physicalID: marker}); err == nil {
		t.Fatal("mismatched durable identity was accepted")
	}
}

func TestInterfacePathsFollowRealLinuxUSBParentLayout(t *testing.T) {
	root := t.TempDir()
	sysRoot := filepath.Join(root, "sys")
	physicalID := filepath.Join(sysRoot, "devices", "platform", "vhci_hcd.0", "usb1", "1-1")
	child := filepath.Join(physicalID, "1-1:1.0")
	wrongSibling := filepath.Join(filepath.Dir(physicalID), "1-1:1.9")
	for _, path := range []string{child, wrongSibling} {
		if err := os.MkdirAll(path, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	guard := newGuard(sysRoot, filepath.Join(root, "etc"), filepath.Join(root, "state"),
		func(_ context.Context, _ []byte, _ string, _ ...string) ([]byte, error) { return nil, nil })
	paths, err := guard.interfacePaths(physicalID)
	if err != nil {
		t.Fatal(err)
	}
	if len(paths) != 1 || paths[0] != child {
		t.Fatalf("interface paths=%v, want only %s", paths, child)
	}
}

func TestExactInterfaceGroupAcceptsIproute2NumericStringOnly(t *testing.T) {
	for _, payload := range [][]byte{[]byte("5063748"), []byte(`"5063748"`)} {
		if !exactInterfaceGroup(payload) {
			t.Fatalf("exact group rejected: %s", payload)
		}
	}
	for _, payload := range [][]byte{[]byte("0"), []byte(`"default"`), []byte(`"05063748"`),
		[]byte(`"5063749"`), []byte("5063748.0"), []byte("null")} {
		if exactInterfaceGroup(payload) {
			t.Fatalf("invalid group accepted: %s", payload)
		}
	}
}

func TestReauthorizeImportedInterfacesTouchesOnlyExactParentGeneration(t *testing.T) {
	root := t.TempDir()
	sysRoot := filepath.Join(root, "sys")
	physicalID := filepath.Join(sysRoot, "devices", "platform", "vhci_hcd.0", "usb1", "1-1")
	current := filepath.Join(physicalID, "1-1:1.0")
	other := filepath.Join(sysRoot, "devices", "platform", "vhci_hcd.0", "usb1", "1-2", "1-2:1.0")
	for _, path := range []string{current, other, filepath.Join(sysRoot, "bus", "usb")} {
		if err := os.MkdirAll(path, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for _, path := range []string{current, other} {
		if err := os.WriteFile(filepath.Join(path, "authorized"), []byte("0\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	driversProbe := filepath.Join(sysRoot, "bus", "usb", "drivers_probe")
	if err := os.WriteFile(driversProbe, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	guard := newGuard(sysRoot, filepath.Join(root, "etc"), filepath.Join(root, "state"),
		func(_ context.Context, _ []byte, _ string, _ ...string) ([]byte, error) { return nil, nil })
	if err := guard.reauthorizeImportedInterfaces(physicalID); err != nil {
		t.Fatal(err)
	}
	currentValue, _ := os.ReadFile(filepath.Join(current, "authorized"))
	otherValue, _ := os.ReadFile(filepath.Join(other, "authorized"))
	probeValue, _ := os.ReadFile(driversProbe)
	if string(currentValue) != "1\n" || string(otherValue) != "0\n" || string(probeValue) != "1-1:1.0\n" {
		t.Fatalf("current=%q other=%q probe=%q", currentValue, otherValue, probeValue)
	}
}

func TestLeadingUdevVersion(t *testing.T) {
	for input, expected := range map[string]uint64{"219": 219, "255.4-1ubuntu8": 255, "260-rc2": 260} {
		actual, err := leadingUint(input)
		if err != nil || actual != expected {
			t.Fatalf("leadingUint(%q)=%d, %v", input, actual, err)
		}
	}
	if _, err := leadingUint("systemd"); err == nil {
		t.Fatal("version without a leading integer was accepted")
	}
}

func TestDataRouteRevokesPermitBeforeNetworkCleanup(t *testing.T) {
	type invocation struct{ name, arguments, input string }
	var calls []invocation
	var guard *Guard
	run := func(_ context.Context, input []byte, name string, arguments ...string) ([]byte, error) {
		calls = append(calls, invocation{name: name, arguments: strings.Join(arguments, " "), input: string(input)})
		if name == "ip" && strings.Join(arguments, " ") == "-j link show dev wwan0" {
			return []byte(fmt.Sprintf(`[{"ifname":"wwan0","group":%d}]`, InterfaceGroup)), nil
		}
		if name == "nft" && len(arguments) > 0 && arguments[0] == "--numeric" {
			permit := ""
			for mark, current := range guard.permits {
				if current.Interface != "" {
					permit = fmt.Sprintf(`{"rule":{"family":"inet","table":"mdd_cellular_guard","chain":"output","expr":[{"match":{"op":"==","left":{"meta":{"key":"oifgroup"}},"right":%d}},{"match":{"op":"==","left":{"meta":{"key":"oifname"}},"right":"%s"}},{"match":{"op":"==","left":{"socket":{"key":"cgroupv2","level":2}},"right":"system.slice/mdd-agent.service"}},{"match":{"op":"==","left":{"meta":{"key":"mark"}},"right":%d}},{"counter":{}},{"accept":null}]}},`, InterfaceGroup, current.Interface, mark)
				}
			}
			return []byte(fmt.Sprintf(`{"nftables":[{"table":{"family":"inet","name":"mdd_cellular_guard"}},{"chain":{"family":"inet","table":"mdd_cellular_guard","name":"output","type":"filter","hook":"output","prio":0,"policy":"accept"}},{"chain":{"family":"inet","table":"mdd_cellular_guard","name":"input","type":"filter","hook":"input","prio":0,"policy":"accept"}},{"chain":{"family":"inet","table":"mdd_cellular_guard","name":"forward","type":"filter","hook":"forward","prio":0,"policy":"accept"}},%s{"rule":{"family":"inet","table":"mdd_cellular_guard","chain":"output","expr":[{"match":{"op":"==","left":{"meta":{"key":"oifgroup"}},"right":%d}},{"counter":{}},{"drop":null}]}},{"rule":{"family":"inet","table":"mdd_cellular_guard","chain":"input","expr":[{"match":{"op":"==","left":{"meta":{"key":"iifgroup"}},"right":%d}},{"match":{"op":"in","left":{"ct":{"key":"state"}},"right":{"set":["established","related"]}}},{"counter":{}},{"accept":null}]}},{"rule":{"family":"inet","table":"mdd_cellular_guard","chain":"input","expr":[{"match":{"op":"==","left":{"meta":{"key":"iifgroup"}},"right":%d}},{"counter":{}},{"drop":null}]}},{"rule":{"family":"inet","table":"mdd_cellular_guard","chain":"forward","expr":[{"match":{"op":"==","left":{"meta":{"key":"iifgroup"}},"right":%d}},{"counter":{}},{"drop":null}]}},{"rule":{"family":"inet","table":"mdd_cellular_guard","chain":"forward","expr":[{"match":{"op":"==","left":{"meta":{"key":"oifgroup"}},"right":%d}},{"counter":{}},{"drop":null}]}}]}`, permit, InterfaceGroup, InterfaceGroup, InterfaceGroup, InterfaceGroup, InterfaceGroup)), nil
		}
		return nil, nil
	}
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "sys", "class", "net", "wwan0"), 0o755); err != nil {
		t.Fatal(err)
	}
	guard = newGuard(filepath.Join(root, "sys"), filepath.Join(root, "etc"), filepath.Join(root, "state"), run)
	guard.netlinkDial = func(context.Context) (netlinkLinkConn, error) { return nil, unix.ENOSYS }
	permit, err := guard.OpenDataPermit(context.Background(), "equipment\x00card")
	if err != nil {
		t.Fatal(err)
	}
	route, err := guard.ConfigureDataRoute(context.Background(), permit, "wwan0",
		netip.MustParsePrefix("10.1.2.1/30"), netip.MustParseAddr("10.1.2.2"))
	if err != nil {
		t.Fatal(err)
	}
	beforeClose := len(calls)
	if err := guard.CloseDataRoute(context.Background(), &route); err != nil {
		t.Fatal(err)
	}
	permitRemoval, networkCleanup := -1, -1
	for index, call := range calls[beforeClose:] {
		if call.name == "nft" && call.arguments == "-f -" && !strings.Contains(call.input, "socket cgroupv2") {
			permitRemoval = index
		}
		if call.name == "ip" && strings.HasPrefix(call.arguments, "rule del ") {
			networkCleanup = index
			break
		}
	}
	if permitRemoval < 0 || networkCleanup < 0 || permitRemoval >= networkCleanup {
		t.Fatalf("permit removal=%d network cleanup=%d calls=%+v", permitRemoval, networkCleanup, calls[beforeClose:])
	}
	for _, call := range calls {
		if call.name == "nft" && call.arguments == "-f -" && strings.Contains(call.input, "flush table") {
			t.Fatal("nft policy update used non-replacing flush-table semantics")
		}
	}
}

func TestFailedPermitRevocationRetainsExactOwner(t *testing.T) {
	failInstall := false
	var guard *Guard
	run := func(_ context.Context, input []byte, name string, arguments ...string) ([]byte, error) {
		if name == "nft" && strings.Join(arguments, " ") == "-f -" && failInstall {
			return nil, errors.New("injected nft failure")
		}
		if name == "nft" && len(arguments) > 0 && arguments[0] == "--numeric" {
			return nftJSONForGuard(guard), nil
		}
		return nil, nil
	}
	guard = newGuard("/sys", "/etc", "/var/lib/mdd-agent", run)
	permit, err := guard.OpenDataPermit(context.Background(), "equipment\x00card")
	if err != nil {
		t.Fatal(err)
	}
	permit.Interface = "wwan0"
	guard.permits[permit.Mark] = permit
	failInstall = true
	if err := guard.CloseDataPermit(context.Background(), permit); err == nil {
		t.Fatal("injected permit revocation failure was hidden")
	}
	if current := guard.permits[permit.Mark]; current != permit {
		t.Fatalf("failed revocation lost owner: current=%+v want=%+v", current, permit)
	}
}

func TestRouteFailureKeepsIdentityForPermitRevocationRetry(t *testing.T) {
	var guard *Guard
	permitRemovalFailures := 1
	absentDeleteCalls := 0
	run := func(_ context.Context, input []byte, name string, arguments ...string) ([]byte, error) {
		joined := strings.Join(arguments, " ")
		if name == "nft" && joined == "-f -" && !strings.Contains(string(input), "socket cgroupv2") && permitRemovalFailures > 0 {
			permitRemovalFailures--
			return nil, errors.New("injected first permit removal failure")
		}
		if name == "nft" && len(arguments) > 0 && arguments[0] == "--numeric" {
			return nftJSONForGuard(guard), nil
		}
		if name == "ip" && joined == "-j link show dev wwan0" {
			return []byte(fmt.Sprintf(`[{"ifname":"wwan0","group":%d}]`, InterfaceGroup)), nil
		}
		if name == "ip" && joined == "link set dev wwan0 up" {
			return nil, errors.New("injected link-up failure")
		}
		if name == "ip" && (strings.HasPrefix(joined, "rule del ") || strings.HasPrefix(joined, "address del ") ||
			strings.HasPrefix(joined, "route flush ")) {
			absentDeleteCalls++
			return nil, errors.New("absent kernel object")
		}
		return nil, nil
	}
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "sys", "class", "net", "wwan0"), 0o755); err != nil {
		t.Fatal(err)
	}
	guard = newGuard(filepath.Join(root, "sys"), filepath.Join(root, "etc"), filepath.Join(root, "state"), run)
	guard.netlinkDial = func(context.Context) (netlinkLinkConn, error) { return nil, unix.ENOSYS }
	permit, err := guard.OpenDataPermit(context.Background(), "equipment\x00card")
	if err != nil {
		t.Fatal(err)
	}
	route, err := guard.ConfigureDataRoute(context.Background(), permit, "wwan0",
		netip.MustParsePrefix("10.1.2.1/30"), netip.MustParseAddr("10.1.2.2"))
	if err == nil {
		t.Fatal("injected route failure was hidden")
	}
	if route.Permit.Mark != permit.Mark || route.Permit.Interface != "wwan0" || guard.permits[permit.Mark] != route.Permit {
		t.Fatalf("route failure lost cleanup identity: route=%+v owner=%+v", route, guard.permits[permit.Mark])
	}
	if err := guard.CloseDataRoute(context.Background(), &route); err == nil {
		t.Fatal("injected first permit revocation failure was hidden")
	}
	if current := guard.permits[permit.Mark]; current != route.Permit {
		t.Fatalf("first failed cleanup lost exact permit: current=%+v route=%+v", current, route)
	}
	if err := guard.CloseDataRoute(context.Background(), &route); err != nil {
		t.Fatalf("second exact cleanup attempt failed: %v", err)
	}
	if _, exists := guard.permits[permit.Mark]; exists {
		t.Fatal("second cleanup retained an already-revoked permit")
	}
	if absentDeleteCalls != 0 {
		t.Fatalf("stage-aware cleanup attempted %d absent kernel deletes", absentDeleteCalls)
	}
}

func nftJSONForGuard(guard *Guard) []byte {
	permit := ""
	for mark, current := range guard.permits {
		if current.Interface != "" {
			permit = fmt.Sprintf(`{"rule":{"family":"inet","table":"mdd_cellular_guard","chain":"output","expr":[{"match":{"op":"==","left":{"meta":{"key":"oifgroup"}},"right":%d}},{"match":{"op":"==","left":{"meta":{"key":"oifname"}},"right":"%s"}},{"match":{"op":"==","left":{"socket":{"key":"cgroupv2","level":2}},"right":"%s"}},{"match":{"op":"==","left":{"meta":{"key":"mark"}},"right":%d}},{"counter":{}},{"accept":null}]}},`, InterfaceGroup, current.Interface, agentCGroup, mark)
		}
	}
	return []byte(fmt.Sprintf(`{"nftables":[{"table":{"family":"inet","name":"mdd_cellular_guard"}},{"chain":{"family":"inet","table":"mdd_cellular_guard","name":"output","type":"filter","hook":"output","prio":0,"policy":"accept"}},{"chain":{"family":"inet","table":"mdd_cellular_guard","name":"input","type":"filter","hook":"input","prio":0,"policy":"accept"}},{"chain":{"family":"inet","table":"mdd_cellular_guard","name":"forward","type":"filter","hook":"forward","prio":0,"policy":"accept"}},%s{"rule":{"family":"inet","table":"mdd_cellular_guard","chain":"output","expr":[{"match":{"op":"==","left":{"meta":{"key":"oifgroup"}},"right":%d}},{"counter":{}},{"drop":null}]}},{"rule":{"family":"inet","table":"mdd_cellular_guard","chain":"input","expr":[{"match":{"op":"==","left":{"meta":{"key":"iifgroup"}},"right":%d}},{"match":{"op":"in","left":{"ct":{"key":"state"}},"right":{"set":["established","related"]}}},{"counter":{}},{"accept":null}]}},{"rule":{"family":"inet","table":"mdd_cellular_guard","chain":"input","expr":[{"match":{"op":"==","left":{"meta":{"key":"iifgroup"}},"right":%d}},{"counter":{}},{"drop":null}]}},{"rule":{"family":"inet","table":"mdd_cellular_guard","chain":"forward","expr":[{"match":{"op":"==","left":{"meta":{"key":"iifgroup"}},"right":%d}},{"counter":{}},{"drop":null}]}},{"rule":{"family":"inet","table":"mdd_cellular_guard","chain":"forward","expr":[{"match":{"op":"==","left":{"meta":{"key":"oifgroup"}},"right":%d}},{"counter":{}},{"drop":null}]}}]}`, permit, InterfaceGroup, InterfaceGroup, InterfaceGroup, InterfaceGroup, InterfaceGroup))
}

func stringReplaceOnce(value, old, replacement string) string {
	index := strings.Index(value, old)
	if index < 0 {
		return value
	}
	return value[:index] + replacement + value[index+len(old):]
}

type nltestLinkAdapter struct {
	conn *netlink.Conn
}

func (a *nltestLinkAdapter) Execute(m rtnetlink.Message, family uint16, flags netlink.HeaderFlags) ([]rtnetlink.Message, error) {
	data, err := m.MarshalBinary()
	if err != nil {
		return nil, err
	}
	replies, err := a.conn.Execute(netlink.Message{
		Header: netlink.Header{Type: netlink.HeaderType(family), Flags: flags},
		Data:   data,
	})
	if err != nil {
		return nil, err
	}
	out := make([]rtnetlink.Message, 0, len(replies))
	for _, reply := range replies {
		if uint16(reply.Header.Type) != unix.RTM_NEWLINK && uint16(reply.Header.Type) != unix.RTM_GETLINK {
			continue
		}
		var lm rtnetlink.LinkMessage
		if err := lm.UnmarshalBinary(reply.Data); err != nil {
			return nil, err
		}
		out = append(out, &lm)
	}
	return out, nil
}

func (a *nltestLinkAdapter) Close() error { return a.conn.Close() }

func encodeKernelLinkReply(req netlink.Message, index uint32, flags uint32, name string, group uint32) netlink.Message {
	header := make([]byte, unix.SizeofIfInfomsg)
	binary.NativeEndian.PutUint32(header[4:8], index)
	binary.NativeEndian.PutUint32(header[8:12], flags)
	attrs := nltest.MustMarshalAttributes([]netlink.Attribute{
		{Type: unix.IFLA_IFNAME, Data: nlenc.Bytes(name)},
		{Type: unix.IFLA_GROUP, Data: nlenc.Uint32Bytes(group)},
	})
	return netlink.Message{
		Header: netlink.Header{
			Type:     unix.RTM_NEWLINK,
			Sequence: req.Header.Sequence,
			PID:      nltest.PID,
		},
		Data: append(header, attrs...),
	}
}

func TestProtectNetdevNetlinkDownGroupAndVerify(t *testing.T) {
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "sys", "class", "net", "wwan0"), 0o755); err != nil {
		t.Fatal(err)
	}
	var subprocessCalls int
	guard := newGuard(filepath.Join(root, "sys"), filepath.Join(root, "etc"), filepath.Join(root, "state"),
		func(_ context.Context, _ []byte, name string, args ...string) ([]byte, error) {
			subprocessCalls++
			return nil, fmt.Errorf("unexpected subprocess %s %v", name, args)
		})

	type linkState struct {
		index uint32
		flags uint32
		group uint32
		name  string
	}
	state := linkState{index: 7, flags: unix.IFF_UP | unix.IFF_BROADCAST, group: 0, name: "wwan0"}
	var ops []string
	ignoreGroupMutation := false
	keepLinkUp := false

	guard.netlinkDial = func(context.Context) (netlinkLinkConn, error) {
		conn := nltest.Dial(func(reqs []netlink.Message) ([]netlink.Message, error) {
			req := reqs[0]
			var lm rtnetlink.LinkMessage
			if err := lm.UnmarshalBinary(req.Data); err != nil {
				return nil, err
			}
			switch uint16(req.Header.Type) {
			case unix.RTM_GETLINK:
				ops = append(ops, fmt.Sprintf("GET:%d:%v", lm.Index, lm.Attributes != nil && lm.Attributes.Name == state.name))
				return []netlink.Message{encodeKernelLinkReply(req, state.index, state.flags, state.name, state.group)}, nil
			case unix.RTM_NEWLINK:
				if lm.Change&unix.IFF_UP != 0 {
					ops = append(ops, fmt.Sprintf("DOWN:%d:%d", lm.Index, lm.Flags&unix.IFF_UP))
					if !keepLinkUp && lm.Flags&unix.IFF_UP == 0 {
						state.flags &^= unix.IFF_UP
					}
				}
				if lm.Attributes != nil && lm.Attributes.NetDevGroup != nil {
					ops = append(ops, fmt.Sprintf("GROUP:%d:%d", lm.Index, *lm.Attributes.NetDevGroup))
					if !ignoreGroupMutation {
						state.group = *lm.Attributes.NetDevGroup
					}
				}
				return []netlink.Message{{
					Header: netlink.Header{Type: netlink.Error, Sequence: req.Header.Sequence, PID: nltest.PID},
					Data:   append(nlenc.Int32Bytes(0), req.Data...),
				}}, nil
			default:
				return nil, fmt.Errorf("unexpected netlink message type %d", req.Header.Type)
			}
		})
		return &nltestLinkAdapter{conn: conn}, nil
	}

	if err := guard.ProtectNetdev(context.Background(), "wwan0"); err != nil {
		t.Fatalf("ProtectNetdev failed: %v", err)
	}
	if subprocessCalls != 0 {
		t.Fatalf("ProtectNetdev spawned %d subprocesses on netlink path", subprocessCalls)
	}
	wantOps := []string{
		"GET:0:true",
		"DOWN:7:0",
		fmt.Sprintf("GROUP:7:%d", InterfaceGroup),
		"GET:7:false",
	}
	if !reflect.DeepEqual(ops, wantOps) {
		t.Fatalf("ops=%v, want %v", ops, wantOps)
	}

	// Second call when already down and in InterfaceGroup uses a single GETLINK.
	ops = nil
	if err := guard.ProtectNetdev(context.Background(), "wwan0"); err != nil {
		t.Fatalf("idempotent ProtectNetdev failed: %v", err)
	}
	if !reflect.DeepEqual(ops, []string{"GET:0:true"}) {
		t.Fatalf("already-quarantined ops=%v, want [GET:0:true]", ops)
	}

	// Readback group drift must fail closed.
	state.group = 0
	ignoreGroupMutation = true
	if err := guard.ProtectNetdev(context.Background(), "wwan0"); err == nil {
		t.Fatal("ProtectNetdev accepted unverified devgroup")
	}
	ignoreGroupMutation = false

	// Readback interface still UP must fail closed.
	state.flags |= unix.IFF_UP
	state.group = InterfaceGroup
	keepLinkUp = true
	if err := guard.ProtectNetdev(context.Background(), "wwan0"); err == nil {
		t.Fatal("ProtectNetdev accepted interface remaining UP")
	}
	keepLinkUp = false

	// Non-ENOSYS netlink error (EPERM) must fail closed without subprocess fallback.
	guard.netlinkDial = func(context.Context) (netlinkLinkConn, error) {
		conn := nltest.Dial(func(reqs []netlink.Message) ([]netlink.Message, error) {
			return nltest.Error(int(unix.EPERM), reqs)
		})
		return &nltestLinkAdapter{conn: conn}, nil
	}
	if err := guard.ProtectNetdev(context.Background(), "wwan0"); err == nil || subprocessCalls != 0 {
		t.Fatalf("EPERM did not fail closed without fallback: err=%v subprocesses=%d", err, subprocessCalls)
	}
}

func TestProtectNetdevENOSYSFallback(t *testing.T) {
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "sys", "class", "net", "wwan0"), 0o755); err != nil {
		t.Fatal(err)
	}
	var calls []string
	flagsJSON := `["BROADCAST","MULTICAST"]`
	guard := newGuard(filepath.Join(root, "sys"), filepath.Join(root, "etc"), filepath.Join(root, "state"),
		func(_ context.Context, _ []byte, name string, args ...string) ([]byte, error) {
			joined := name + " " + strings.Join(args, " ")
			calls = append(calls, joined)
			if joined == "ip -j link show dev wwan0" {
				return []byte(fmt.Sprintf(`[{"ifname":"wwan0","flags":%s,"group":%d}]`, flagsJSON, InterfaceGroup)), nil
			}
			return nil, nil
		})
	guard.netlinkDial = func(context.Context) (netlinkLinkConn, error) {
		conn := nltest.Dial(func(reqs []netlink.Message) ([]netlink.Message, error) {
			return nltest.Error(int(unix.ENOSYS), reqs)
		})
		return &nltestLinkAdapter{conn: conn}, nil
	}
	if err := guard.ProtectNetdev(context.Background(), "wwan0"); err != nil {
		t.Fatalf("ENOSYS fallback failed: %v", err)
	}
	if len(calls) != 3 {
		t.Fatalf("fallback ip calls=%v, want 3 calls", calls)
	}

	flagsJSON = `["BROADCAST","UP"]`
	if err := guard.ProtectNetdev(context.Background(), "wwan0"); err == nil {
		t.Fatal("ENOSYS fallback accepted interface with UP flag")
	}
}

func TestVerifyContractStaticCacheAndLiveChecks(t *testing.T) {
	root := t.TempDir()
	sysRoot := filepath.Join(root, "sys")
	etcRoot := filepath.Join(root, "etc")
	stateRoot := filepath.Join(root, "state")

	vhciDir := filepath.Join(sysRoot, "devices", "platform", "vhci_hcd.0", "usb1")
	busDir := filepath.Join(sysRoot, "bus", "usb", "devices")
	if err := os.MkdirAll(vhciDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(busDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(vhciDir, filepath.Join(busDir, "usb1")); err != nil {
		t.Fatal(err)
	}
	vhciAuthFile := filepath.Join(vhciDir, "interface_authorized_default")
	if err := os.WriteFile(vhciAuthFile, []byte("0\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	counts := map[string]int{}
	nmMainPID := "1234"
	nmInvocationID := "inv-1"
	nmPrintConfigErr := error(nil)
	nmPrintConfigPayload := []byte("[keyfile]\nunmanaged-devices=type:gsm\n")
	nftShouldFail := false

	var guard *Guard
	guard = newGuard(sysRoot, etcRoot, stateRoot, func(_ context.Context, _ []byte, name string, args ...string) ([]byte, error) {
		key := name
		if len(args) > 0 {
			key += " " + args[0]
		}
		counts[key]++
		switch name {
		case "udevadm":
			if len(args) > 0 && args[0] == "--version" {
				return []byte("255\n"), nil
			}
			return nil, nil
		case "systemctl":
			return []byte(fmt.Sprintf("LoadState=loaded\nMainPID=%s\nInvocationID=%s\n", nmMainPID, nmInvocationID)), nil
		case "NetworkManager":
			if nmPrintConfigErr != nil {
				return nil, nmPrintConfigErr
			}
			return nmPrintConfigPayload, nil
		case "nft":
			if nftShouldFail {
				return nil, errors.New("nft table missing")
			}
			return nftJSONForGuard(guard), nil
		default:
			return nil, fmt.Errorf("unexpected command %s %v", name, args)
		}
	})
	if err := guard.armPersistence(); err != nil {
		t.Fatal(err)
	}
	if err := guard.writePolicyFiles(); err != nil {
		t.Fatal(err)
	}

	if err := guard.VerifyContract(context.Background()); err != nil {
		t.Fatalf("first VerifyContract failed: %v", err)
	}
	if err := guard.VerifyContract(context.Background()); err != nil {
		t.Fatalf("second VerifyContract failed: %v", err)
	}
	if counts["udevadm verify"] != 1 || counts["NetworkManager --print-config"] != 1 || counts["nft --numeric"] != 2 {
		t.Fatalf("unexpected cache behavior: %+v", counts)
	}

	// Touching udev rule mtime invalidates only the udevadm cache.
	udevPath := filepath.Join(etcRoot, "udev", "rules.d", udevRulesName)
	future := time.Now().Add(5 * time.Second)
	if err := os.Chtimes(udevPath, future, future); err != nil {
		t.Fatal(err)
	}
	if err := guard.VerifyContract(context.Background()); err != nil {
		t.Fatalf("VerifyContract after udev chtimes failed: %v", err)
	}
	if counts["udevadm verify"] != 2 || counts["NetworkManager --print-config"] != 1 || counts["nft --numeric"] != 3 {
		t.Fatalf("udev mtime change did not invalidate cleanly: %+v", counts)
	}

	// Changing NetworkManager MainPID or InvocationID invalidates NM cache.
	nmMainPID = "5678"
	if err := guard.VerifyContract(context.Background()); err != nil {
		t.Fatalf("VerifyContract after MainPID change failed: %v", err)
	}
	if counts["NetworkManager --print-config"] != 2 || counts["udevadm verify"] != 2 {
		t.Fatalf("NM MainPID change did not invalidate cleanly: %+v", counts)
	}
	nmInvocationID = "inv-2"
	if err := guard.VerifyContract(context.Background()); err != nil {
		t.Fatalf("VerifyContract after InvocationID change failed: %v", err)
	}
	if counts["NetworkManager --print-config"] != 3 {
		t.Fatalf("NM InvocationID change did not invalidate cleanly: %+v", counts)
	}

	// Check failure invalidates NM cache so subsequent recovery re-runs --print-config.
	nmMainPID = "9999"
	nmPrintConfigErr = errors.New("nm failed")
	if err := guard.VerifyContract(context.Background()); err == nil {
		t.Fatal("expected VerifyContract failure when NetworkManager --print-config failed")
	}
	nmPrintConfigErr = nil
	if err := guard.VerifyContract(context.Background()); err != nil {
		t.Fatalf("VerifyContract recovery failed: %v", err)
	}
	if counts["NetworkManager --print-config"] != 5 {
		t.Fatalf("failed NM check cached stale pass: %+v", counts)
	}

	// Live checks (nft and vhci_hcd authorized=0) must remain uncached.
	nftShouldFail = true
	if err := guard.VerifyContract(context.Background()); err == nil {
		t.Fatal("live nft check was cached")
	}
	nftShouldFail = false
	if err := os.WriteFile(vhciAuthFile, []byte("1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := guard.VerifyContract(context.Background()); err == nil {
		t.Fatal("live vhci_hcd authorized=0 check was cached")
	}
}
