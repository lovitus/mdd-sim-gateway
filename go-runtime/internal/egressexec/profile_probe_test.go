package egressexec

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"

	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/egressconfig"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/egressprobe"
)

func TestXHTTPProfileProbeOwnsBothChildrenAndCleansAfterFailure(t *testing.T) {
	for _, stage := range []string{"success", "xray-check", "xray-wait", "sing-start", "probe"} {
		t.Run(stage, func(t *testing.T) {
			root := t.TempDir()
			sing, xray := &fakeController{}, &fakeController{}
			switch stage {
			case "xray-check":
				xray.checkError = errors.New("fixture")
			case "xray-wait":
				xray.waitErrors = []error{errors.New("fixture")}
			case "sing-start":
				sing.startError = errors.New("fixture")
			}
			calls := 0
			profile := egressconfig.Profile{Name: "XHTTP", Type: "node", Value: "vless://00000000-0000-4000-8000-000000000001@192.0.2.10:443?security=reality&type=xhttp&pbk=fixture"}
			result, err := probeProfile(context.Background(), "/opt/proxy/sing-box", "/opt/other/xray", root, profile, sing, xray,
				func(_ context.Context, endpoint string) (egressprobe.Result, error) {
					calls++
					if !strings.HasPrefix(endpoint, "socks5://127.0.0.1:") || len(sing.processes) != 1 || len(xray.processes) != 1 ||
						!sing.processes[0].running || !xray.processes[0].running {
						t.Fatal("probe ran outside the live pair")
					}
					if stage == "probe" {
						return egressprobe.Result{}, errors.New("actual request failed")
					}
					return egressprobe.Result{LatencyMS: 12, Target: "fixture"}, nil
				})
			if (err == nil) != (stage == "success") {
				t.Fatalf("unexpected result: %v", err)
			}
			if stage == "success" && (result.Node != "XHTTP" || result.LatencyMS != 12) {
				t.Fatal("probe result lost")
			}
			if stage == "success" || stage == "probe" {
				if calls != 1 {
					t.Fatal("probe must run exactly once")
				}
			} else if calls != 0 {
				t.Fatal("probe ran after prerequisite failed")
			}
			for _, controller := range []*fakeController{sing, xray} {
				for _, child := range controller.processes {
					if child.running || child.stops != 1 {
						t.Fatal("test child leaked")
					}
				}
			}
			entries, readErr := os.ReadDir(root)
			if readErr != nil || len(entries) != 0 {
				t.Fatal("private test configuration retained", readErr)
			}
		})
	}
}

type recordingController struct {
	fakeController
	checkBinaries []string
	startBinaries []string
}

func (r *recordingController) Check(ctx context.Context, binary, config string) error {
	r.checkBinaries = append(r.checkBinaries, binary)
	return r.fakeController.Check(ctx, binary, config)
}

func (r *recordingController) Start(binary, config string) (managedProcess, error) {
	r.startBinaries = append(r.startBinaries, binary)
	return r.fakeController.Start(binary, config)
}

func TestProfileProbeEmptyXrayPathFallsBackToDefaultXray(t *testing.T) {
	root := t.TempDir()
	sing := &recordingController{}
	xray := &recordingController{}
	profile := egressconfig.Profile{
		Name:  "XHTTP",
		Type:  "node",
		Value: "vless://00000000-0000-4000-8000-000000000001@192.0.2.10:443?security=reality&type=xhttp&pbk=fixture",
	}
	result, err := probeProfile(context.Background(), "/opt/proxy/sing-box", "", root, profile, sing, xray,
		func(_ context.Context, _ string) (egressprobe.Result, error) {
			return egressprobe.Result{LatencyMS: 9, Target: "fixture"}, nil
		})
	if err != nil {
		t.Fatalf("empty xrayPath failed: %v", err)
	}
	if result.Node != "XHTTP" || result.LatencyMS != 9 {
		t.Fatalf("unexpected result: %+v", result)
	}
	if len(xray.checkBinaries) != 1 || xray.checkBinaries[0] != "/opt/proxy/xray" {
		t.Fatalf("xray Check binaries = %v, want [/opt/proxy/xray]", xray.checkBinaries)
	}
	if len(xray.startBinaries) != 1 || xray.startBinaries[0] != "/opt/proxy/xray" {
		t.Fatalf("xray Start binaries = %v, want [/opt/proxy/xray]", xray.startBinaries)
	}
}
