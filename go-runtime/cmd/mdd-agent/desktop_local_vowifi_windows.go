//go:build gui && windows

package main

import (
	"bufio"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unsafe"

	"github.com/lovitus/mdd-sim-gateway/go-runtime/agentlink"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/buildidentity"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/callsafety"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/clientcore/hosted"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/agentsim"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/callhistory"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/desktopmedia"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/providermessages"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/telephony"
	"golang.org/x/sys/windows"
)

const (
	helperFrameControl byte = 0x01
	helperFramePCM     byte = 0x02
	helperMaxFrameSize      = 1 << 20

	helperExpectedProtocolVersion = 1
	helperHandshakeTimeout        = 5 * time.Second
	helperCtrlQueueCap            = 128
	helperPCMQueueCap             = 8
	helperCtrlEnqueueTimeout      = 2 * time.Second
	helperShutdownEnqueueTimeout  = 500 * time.Millisecond

	localBackoffBase = 3 * time.Second
	localBackoffMax  = 120 * time.Second
)

var helperInstanceSeq atomic.Uint64
var localVoWiFiRuntimeSeq atomic.Uint64

type helperIPCEnvelope struct {
	Type         string             `json:"type"`
	ID           string             `json:"id,omitempty"`
	Method       string             `json:"method,omitempty"`
	Params       json.RawMessage    `json:"params,omitempty"`
	OK           bool               `json:"ok,omitempty"`
	Result       json.RawMessage    `json:"result,omitempty"`
	Error        string             `json:"error,omitempty"`
	ErrorCode    string             `json:"error_code,omitempty"`
	ErrorLayer   string             `json:"error_layer,omitempty"`
	SIPCode      int                `json:"sip_code,omitempty"`
	RetryAfterMS int64              `json:"retry_after_ms,omitempty"`
	Permanent    bool               `json:"permanent,omitempty"`
	Event        *helperVoWiFiEvent `json:"event,omitempty"`
	SampleRate   int                `json:"sample_rate,omitempty"`
	Channels     int                `json:"channels,omitempty"`
	App          string             `json:"app,omitempty"`
	RandHex      string             `json:"rand_hex,omitempty"`
	AutnHex      string             `json:"autn_hex,omitempty"`
	ResHex       string             `json:"res_hex,omitempty"`
	CkHex        string             `json:"ck_hex,omitempty"`
	IkHex        string             `json:"ik_hex,omitempty"`
	AutsHex      string             `json:"auts_hex,omitempty"`
}

type helperHelloResult struct {
	ProtocolVersion int      `json:"protocol_version"`
	BuildVersion    string   `json:"build_version"`
	SupportedCodecs []string `json:"supported_codecs"`
}

type helperVoWiFiEvent struct {
	Kind               string    `json:"kind"`
	State              string    `json:"state,omitempty"`
	Code               string    `json:"code,omitempty"`
	Detail             string    `json:"detail,omitempty"`
	CallID             string    `json:"call_id,omitempty"`
	Caller             string    `json:"caller,omitempty"`
	Callee             string    `json:"callee,omitempty"`
	MessageID          string    `json:"message_id,omitempty"`
	Sender             string    `json:"sender,omitempty"`
	Recipient          string    `json:"recipient,omitempty"`
	Body               string    `json:"body,omitempty"`
	SIPCode            int       `json:"sip_code,omitempty"`
	RPCause            int       `json:"rp_cause,omitempty"`
	RetryAfterMS       int64     `json:"retry_after_ms,omitempty"`
	Permanent          bool      `json:"permanent,omitempty"`
	TunnelReady        *bool     `json:"tunnel_ready,omitempty"`
	IMSRegistered      *bool     `json:"ims_registered,omitempty"`
	VoiceAvailable     *bool     `json:"voice_available,omitempty"`
	MessagingAvailable *bool     `json:"messaging_available,omitempty"`
	LocalIP            string    `json:"local_ip,omitempty"`
	PDNFamily          string    `json:"pdn_family,omitempty"`
	AssociatedURIs     []string  `json:"associated_uris,omitempty"`
	ObservedAt         time.Time `json:"observed_at"`
}

type helperDialResult struct {
	CallID        string `json:"call_id"`
	Outcome       string `json:"outcome"`
	SIPCode       int    `json:"sip_code,omitempty"`
	Reason        string `json:"reason,omitempty"`
	RetryAfterMS  int64  `json:"retry_after_ms,omitempty"`
	EndingUnknown bool   `json:"ending_unknown,omitempty"`
}

type helperAnswerResult struct {
	CallID        string `json:"call_id"`
	Outcome       string `json:"outcome"`
	Reason        string `json:"reason,omitempty"`
	EndingUnknown bool   `json:"ending_unknown,omitempty"`
}

type helperSMSResult struct {
	MessageID          string `json:"message_id"`
	PartsSubmitted     int    `json:"parts_submitted"`
	PartsTotal         int    `json:"parts_total"`
	State              string `json:"state"`
	DeliveryState      string `json:"delivery_state,omitempty"`
	PartialFailure     bool   `json:"partial_failure,omitempty"`
	PossiblyDispatched bool   `json:"possibly_dispatched,omitempty"`
}

// localVoWiFiSessionState represents the live state of one local-exclusive
// reader's client-local VoWiFi registration & call engine.
type localVoWiFiSessionState struct {
	RuntimeID                  uint64
	HostedRuntimeID            string
	RuntimeGeneration          uint64
	LineID                     string
	ReaderName                 string
	ICCID                      string
	IMSI                       string
	MSISDN                     string
	IMEI                       string
	ProxyLabel                 string
	SessionGeneration          string
	OwnershipGen               uint64
	State                      string // "stopped" | "starting" | "registered" | "retrying" | "permanent_failed" | "pin_required"
	Stage                      string // "idle" | "sim_check" | "epdg_connecting" | "aka_auth" | "tunnel_up" | "ims_registering" | "ready" | "backoff" | "blocked"
	ErrorLayer                 string // "sim" | "proxy" | "epdg_ike" | "eap_aka" | "ims_sip" | "call_lease" | "system"
	TunnelReady                bool
	IMSRegistered              bool
	VoiceAvailable             bool
	MessagingAvailable         bool
	StatusCapabilitiesReported bool
	TunnelIP                   string
	PDNFamily                  string
	SIPCode                    int
	Code                       string
	Detail                     string
	Attempt                    int
	NextRetryAt                time.Time
	AssociatedURIs             []string
	IncomingCall               *incomingCallItem
	ActiveCall                 *activeCallSession
	EndingUnknown              bool
	UncertainCallID            string
	PendingLeaseConfirmInstID  uint64
	PendingLeaseConfirmCallID  string
	PendingLeaseConfirmErr     string
}

func sameRuntimeInstance(a, b localVoWiFiSessionState) bool {
	if a.RuntimeID != 0 || b.RuntimeID != 0 {
		return a.RuntimeID == b.RuntimeID
	}
	return a.ReaderName == b.ReaderName &&
		strings.TrimSpace(a.ICCID) == strings.TrimSpace(b.ICCID) &&
		strings.TrimSpace(a.SessionGeneration) == strings.TrimSpace(b.SessionGeneration) &&
		a.OwnershipGen == b.OwnershipGen
}

type localCarrierHoldoff struct {
	Until     time.Time
	Permanent bool
	Code      string
	Detail    string
}

type localRestartSignal struct {
	instanceID   uint64
	retryAfterMS int64
	permanent    bool
	code         string
	detail       string
}

type helperProcess struct {
	instanceID uint64
	cmd        *exec.Cmd
	jobHandle  windows.Handle
	stdin      io.WriteCloser
	stdout     *bufio.Reader

	ctrlQueue    chan []byte
	pcmQueue     chan []byte
	writerStop   chan struct{}
	writerDone   chan struct{}
	writerClosed atomic.Bool
	shutdownOnce sync.Once
	stopOnce     sync.Once

	rpcSeq      atomic.Uint64
	pendingMu   sync.Mutex
	pendingRPC  map[string]chan helperIPCEnvelope
	shutdownAck chan helperIPCEnvelope
	eventQueue  chan helperVoWiFiEvent
	eventDone   chan struct{}
	done        chan struct{}

	onEvent       func(uint64, helperVoWiFiEvent)
	onAKA         func(uint64, helperIPCEnvelope)
	onDownlinkPCM func(uint64, []byte)
}

func validateLocalVoWiFiHelperFile(candidate string, requireProtected bool) error {
	candidate = filepath.Clean(strings.TrimSpace(candidate))
	if candidate == "" {
		return errors.New("未指定 mdd-local-vowifi-helper.exe 路径")
	}
	fi, err := os.Lstat(candidate)
	if err != nil {
		return fmt.Errorf("未找到同目录辅助程序 mdd-local-vowifi-helper.exe：%w", err)
	}
	if fi.Mode()&os.ModeSymlink != 0 {
		return errors.New("拒绝启动符号链接形式的 mdd-local-vowifi-helper.exe")
	}
	if !fi.Mode().IsRegular() || fi.Size() <= 0 {
		return errors.New("mdd-local-vowifi-helper.exe 不是有效的普通可执行文件")
	}
	if utf16Path, err := windows.UTF16PtrFromString(candidate); err == nil {
		attrs, attrErr := windows.GetFileAttributes(utf16Path)
		if attrErr != nil || attrs&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0 || attrs&windows.FILE_ATTRIBUTE_DIRECTORY != 0 {
			return errors.New("mdd-local-vowifi-helper.exe 路径被重定向或属性异常")
		}
	}
	if requireProtected {
		if err := managementPathProtected(candidate, false); err != nil {
			return fmt.Errorf("mdd-local-vowifi-helper.exe 安装路径未受 ACL 保护：%w", err)
		}
	}
	return nil
}

func resolveLocalVoWiFiHelperPath(requireProtected bool) (string, error) {
	exe, err := os.Executable()
	if err != nil {
		return "", err
	}
	candidate := filepath.Join(filepath.Dir(exe), "mdd-local-vowifi-helper.exe")
	if err := validateLocalVoWiFiHelperFile(candidate, requireProtected); err != nil {
		return "", err
	}
	return candidate, nil
}

func createKillOnCloseJob() (windows.Handle, error) {
	job, err := windows.CreateJobObject(nil, nil)
	if err != nil {
		return 0, err
	}
	var info windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION
	info.BasicLimitInformation.LimitFlags = windows.JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE
	_, err = windows.SetInformationJobObject(
		job,
		windows.JobObjectExtendedLimitInformation,
		uintptr(unsafe.Pointer(&info)),
		uint32(unsafe.Sizeof(info)),
	)
	if err != nil {
		_ = windows.CloseHandle(job)
		return 0, err
	}
	return job, nil
}

func newPipeHelperProcess(
	cmd *exec.Cmd,
	jobHandle windows.Handle,
	stdin io.WriteCloser,
	stdout io.Reader,
	onEvent func(uint64, helperVoWiFiEvent),
	onAKA func(uint64, helperIPCEnvelope),
	onDownlinkPCM func(uint64, []byte),
) *helperProcess {
	hp := &helperProcess{
		instanceID:    helperInstanceSeq.Add(1),
		cmd:           cmd,
		jobHandle:     jobHandle,
		stdin:         stdin,
		stdout:        bufio.NewReaderSize(stdout, 64*1024),
		ctrlQueue:     make(chan []byte, helperCtrlQueueCap),
		pcmQueue:      make(chan []byte, helperPCMQueueCap),
		writerStop:    make(chan struct{}),
		writerDone:    make(chan struct{}),
		pendingRPC:    make(map[string]chan helperIPCEnvelope),
		shutdownAck:   make(chan helperIPCEnvelope, 1),
		eventQueue:    make(chan helperVoWiFiEvent, helperCtrlQueueCap),
		eventDone:     make(chan struct{}),
		done:          make(chan struct{}),
		onEvent:       onEvent,
		onAKA:         onAKA,
		onDownlinkPCM: onDownlinkPCM,
	}
	go hp.runWriter()
	go hp.runEventConsumer()
	go hp.readLoop()
	return hp
}

// runEventConsumer executes helper lifecycle events strictly sequentially in
// wire order (M2) so rapid transitions such as call_ending_unknown -> call_ended
// never reorder state or lease mutations, while PCM and SIM AKA remain concurrent.
func (hp *helperProcess) runEventConsumer() {
	defer close(hp.eventDone)
	for ev := range hp.eventQueue {
		if hp.onEvent != nil {
			hp.onEvent(hp.instanceID, ev)
		}
	}
}

func writeHelperFrame(w io.Writer, frameType byte, payload []byte) error {
	if len(payload) > helperMaxFrameSize {
		return fmt.Errorf("frame payload %d exceeds limit", len(payload))
	}
	var hdr [5]byte
	binary.BigEndian.PutUint32(hdr[0:4], uint32(len(payload)))
	hdr[4] = frameType
	if _, err := w.Write(hdr[:]); err != nil {
		return err
	}
	if len(payload) > 0 {
		if _, err := w.Write(payload); err != nil {
			return err
		}
	}
	return nil
}

func (hp *helperProcess) runWriter() {
	defer close(hp.writerDone)
	defer func() {
		hp.writerClosed.Store(true)
	}()
	for {
		// Strictly prioritize control frames (RPC, SIM AKA results, shutdown)
		// ahead of uplink PCM frames so audio backpressure never stalls control.
		select {
		case <-hp.writerStop:
			return
		case ctrl := <-hp.ctrlQueue:
			if err := writeHelperFrame(hp.stdin, helperFrameControl, ctrl); err != nil {
				_ = hp.stdin.Close()
				return
			}
			continue
		default:
		}
		select {
		case <-hp.writerStop:
			return
		case ctrl := <-hp.ctrlQueue:
			if err := writeHelperFrame(hp.stdin, helperFrameControl, ctrl); err != nil {
				_ = hp.stdin.Close()
				return
			}
		case pcm := <-hp.pcmQueue:
			if err := writeHelperFrame(hp.stdin, helperFramePCM, pcm); err != nil {
				_ = hp.stdin.Close()
				return
			}
		}
	}
}

func (hp *helperProcess) handshake(ctx context.Context, expectedBuildVersion string, requireBuildVersion bool) (helperHelloResult, error) {
	hCtx, cancel := context.WithTimeout(ctx, helperHandshakeTimeout)
	defer cancel()
	resp, err := hp.callRPC(hCtx, "hello", nil)
	if err != nil {
		return helperHelloResult{}, fmt.Errorf("helper hello handshake failed: %w", err)
	}
	if !resp.OK {
		return helperHelloResult{}, fmt.Errorf("helper hello rejected: %s", firstNonEmpty(resp.Error, resp.ErrorCode, "unknown"))
	}
	var res helperHelloResult
	if err := json.Unmarshal(resp.Result, &res); err != nil {
		return helperHelloResult{}, fmt.Errorf("decode helper hello failed: %w", err)
	}
	if res.ProtocolVersion != helperExpectedProtocolVersion {
		return helperHelloResult{}, fmt.Errorf("helper protocol version %d != expected %d", res.ProtocolVersion, helperExpectedProtocolVersion)
	}
	actualVersion := strings.TrimSpace(res.BuildVersion)
	expectedVersion := strings.TrimSpace(expectedBuildVersion)
	if actualVersion == "" {
		return helperHelloResult{}, errors.New("helper hello returned empty build_version")
	}
	if requireBuildVersion && actualVersion == "unavailable" {
		return helperHelloResult{}, errors.New("helper build_version unavailable for protected service installation")
	}
	if expectedVersion != "" && expectedVersion != "unavailable" && actualVersion != expectedVersion {
		return helperHelloResult{}, fmt.Errorf("helper build_version %q does not match expected %q", actualVersion, expectedVersion)
	}
	for _, reqCodec := range []string{"AMR-WB", "AMR", "PCMU", "PCMA"} {
		if !slices.Contains(res.SupportedCodecs, reqCodec) {
			return helperHelloResult{}, fmt.Errorf("helper missing required codec %s", reqCodec)
		}
	}
	return res, nil
}

func startHelperProcess(
	ctx context.Context,
	helperPath string,
	expectedBuildVersion string,
	requireProtected bool,
	onEvent func(uint64, helperVoWiFiEvent),
	onAKA func(uint64, helperIPCEnvelope),
	onDownlinkPCM func(uint64, []byte),
) (*helperProcess, error) {
	if err := validateLocalVoWiFiHelperFile(helperPath, requireProtected); err != nil {
		return nil, err
	}

	// Kill-On-Close Job Object is mandatory; fail closed if it cannot be created.
	job, jobErr := createKillOnCloseJob()
	if jobErr != nil || job == 0 {
		return nil, fmt.Errorf("创建本机 VoWiFi Helper Kill-On-Close Job Object 失败：%w", jobErr)
	}

	cmd := exec.Command(helperPath, "-stdio-ipc")
	cmd.SysProcAttr = &windows.SysProcAttr{HideWindow: true}
	stdin, err := cmd.StdinPipe()
	if err != nil {
		_ = windows.CloseHandle(job)
		return nil, err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		_ = stdin.Close()
		_ = windows.CloseHandle(job)
		return nil, err
	}
	cmd.Stderr = io.Discard

	if err := cmd.Start(); err != nil {
		_ = stdin.Close()
		_ = stdout.Close()
		_ = windows.CloseHandle(job)
		return nil, err
	}

	// Mandatory Job Object assignment: if OpenProcess or AssignProcessToJobObject
	// fails, kill the child immediately and refuse to return a usable handle.
	procHandle, openErr := windows.OpenProcess(windows.PROCESS_SET_QUOTA|windows.PROCESS_TERMINATE, false, uint32(cmd.Process.Pid))
	if openErr != nil {
		_ = cmd.Process.Kill()
		_ = stdin.Close()
		_ = stdout.Close()
		_ = windows.CloseHandle(job)
		_ = cmd.Wait()
		return nil, fmt.Errorf("无法打开 helper 进程句柄加入 Job Object：%w", openErr)
	}
	assignErr := windows.AssignProcessToJobObject(job, procHandle)
	_ = windows.CloseHandle(procHandle)
	if assignErr != nil {
		_ = cmd.Process.Kill()
		_ = stdin.Close()
		_ = stdout.Close()
		_ = windows.CloseHandle(job)
		_ = cmd.Wait()
		return nil, fmt.Errorf("无法将 helper 进程绑定到 Kill-On-Close Job Object：%w", assignErr)
	}

	hp := newPipeHelperProcess(cmd, job, stdin, stdout, onEvent, onAKA, onDownlinkPCM)
	if _, err := hp.handshake(ctx, expectedBuildVersion, requireProtected); err != nil {
		hp.GracefulShutdown()
		return nil, err
	}
	return hp, nil
}

func (hp *helperProcess) sendControlTimeout(ctx context.Context, env helperIPCEnvelope, timeout time.Duration) error {
	if hp == nil || hp.writerClosed.Load() {
		return errors.New("helper ipc writer closed")
	}
	raw, err := json.Marshal(env)
	if err != nil {
		return err
	}
	if len(raw) > helperMaxFrameSize {
		return fmt.Errorf("control frame %d exceeds limit", len(raw))
	}
	if timeout <= 0 {
		timeout = helperCtrlEnqueueTimeout
	}
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	var ctxDone <-chan struct{}
	if ctx != nil {
		ctxDone = ctx.Done()
	}
	select {
	case hp.ctrlQueue <- raw:
		return nil
	case <-hp.writerStop:
		return errors.New("helper ipc writer stopped")
	case <-hp.done:
		return errors.New("mdd-local-vowifi-helper exited")
	case <-ctxDone:
		return ctx.Err()
	case <-timer.C:
		return errors.New("helper control queue saturated")
	}
}

func (hp *helperProcess) sendControl(env helperIPCEnvelope) error {
	return hp.sendControlTimeout(context.Background(), env, helperCtrlEnqueueTimeout)
}

func (hp *helperProcess) sendPCM(pcm []byte) error {
	if hp == nil || len(pcm) == 0 || hp.writerClosed.Load() {
		return nil
	}
	if len(pcm) > helperMaxFrameSize {
		return fmt.Errorf("pcm frame %d exceeds limit", len(pcm))
	}
	frame := append([]byte(nil), pcm...)
	select {
	case hp.pcmQueue <- frame:
		return nil
	default:
		// Drop oldest uplink PCM frame so audio backpressure never stalls capture or control.
		select {
		case <-hp.pcmQueue:
		default:
		}
		select {
		case hp.pcmQueue <- frame:
		default:
		}
		return nil
	}
}

func (hp *helperProcess) trySendControlRaw(raw []byte) (bool, error) {
	if hp == nil || hp.writerClosed.Load() {
		return false, errors.New("helper ipc writer closed")
	}
	select {
	case <-hp.writerStop:
		return false, errors.New("helper ipc writer stopped")
	case <-hp.done:
		return false, errors.New("mdd-local-vowifi-helper exited")
	default:
	}
	select {
	case hp.ctrlQueue <- raw:
		return true, nil
	case <-hp.writerStop:
		return false, errors.New("helper ipc writer stopped")
	case <-hp.done:
		return false, errors.New("mdd-local-vowifi-helper exited")
	default:
		return false, nil
	}
}

func (hp *helperProcess) callRPC(ctx context.Context, method string, params any) (helperIPCEnvelope, error) {
	resp, _, err := hp.callRPCWithGatedEnqueue(ctx, method, params, nil, nil)
	return resp, err
}

// callRPCWithGatedEnqueue executes tryGateAndEnqueue around a nonblocking
// hp.ctrlQueue send so callers can make final state validation and enqueue
// atomic. If the queue is momentarily full, it releases any caller gate, waits
// briefly, and re-runs tryGateAndEnqueue until enqueued, rejected, canceled,
// or timed out. enqueued reports whether the RPC frame actually entered ctrlQueue.
func (hp *helperProcess) callRPCWithGatedEnqueue(
	ctx context.Context,
	method string,
	params any,
	tryGateAndEnqueue func(tryEnqueue func() (bool, error)) (bool, error),
	onEnqueued func(),
) (helperIPCEnvelope, bool, error) {
	id := fmt.Sprintf("rpc-%d", hp.rpcSeq.Add(1))
	var rawParams json.RawMessage
	if params != nil {
		b, err := json.Marshal(params)
		if err != nil {
			return helperIPCEnvelope{}, false, err
		}
		rawParams = b
	}
	raw, err := json.Marshal(helperIPCEnvelope{Type: "rpc", ID: id, Method: method, Params: rawParams})
	if err != nil {
		return helperIPCEnvelope{}, false, err
	}
	if len(raw) > helperMaxFrameSize {
		return helperIPCEnvelope{}, false, fmt.Errorf("control frame %d exceeds limit", len(raw))
	}
	ch := make(chan helperIPCEnvelope, 1)
	hp.pendingMu.Lock()
	hp.pendingRPC[id] = ch
	hp.pendingMu.Unlock()
	defer func() {
		hp.pendingMu.Lock()
		delete(hp.pendingRPC, id)
		hp.pendingMu.Unlock()
	}()

	if tryGateAndEnqueue == nil {
		if err := hp.sendControlTimeout(ctx, helperIPCEnvelope{Type: "rpc", ID: id, Method: method, Params: rawParams}, helperCtrlEnqueueTimeout); err != nil {
			return helperIPCEnvelope{}, false, err
		}
	} else {
		timeout := helperCtrlEnqueueTimeout
		deadline := time.Now().Add(timeout)
		timer := time.NewTimer(timeout)
		defer timer.Stop()
		var ctxDone <-chan struct{}
		if ctx != nil {
			ctxDone = ctx.Done()
		}
		enqueued := false
		for !enqueued {
			if ctx != nil {
				if err := ctx.Err(); err != nil {
					return helperIPCEnvelope{}, false, err
				}
			}
			if time.Now().After(deadline) {
				return helperIPCEnvelope{}, false, errors.New("helper control queue saturated")
			}
			sent, gateErr := tryGateAndEnqueue(func() (bool, error) {
				if ctx != nil {
					if err := ctx.Err(); err != nil {
						return false, err
					}
				}
				if time.Now().After(deadline) {
					return false, errors.New("helper control queue saturated")
				}
				return hp.trySendControlRaw(raw)
			})
			if gateErr != nil {
				return helperIPCEnvelope{}, false, gateErr
			}
			if sent {
				enqueued = true
				break
			}
			retryWait := time.NewTimer(5 * time.Millisecond)
			select {
			case <-retryWait.C:
			case <-hp.writerStop:
				retryWait.Stop()
				return helperIPCEnvelope{}, false, errors.New("helper ipc writer stopped")
			case <-hp.done:
				retryWait.Stop()
				return helperIPCEnvelope{}, false, errors.New("mdd-local-vowifi-helper exited")
			case <-ctxDone:
				retryWait.Stop()
				return helperIPCEnvelope{}, false, ctx.Err()
			case <-timer.C:
				retryWait.Stop()
				return helperIPCEnvelope{}, false, errors.New("helper control queue saturated")
			}
		}
	}
	if onEnqueued != nil {
		onEnqueued()
	}
	select {
	case resp, ok := <-ch:
		if !ok {
			return helperIPCEnvelope{}, true, errors.New("mdd-local-vowifi-helper exited")
		}
		return resp, true, nil
	case <-hp.done:
		return helperIPCEnvelope{}, true, errors.New("mdd-local-vowifi-helper exited")
	case <-ctx.Done():
		return helperIPCEnvelope{}, true, ctx.Err()
	}
}

func (hp *helperProcess) readLoop() {
	defer func() {
		close(hp.eventQueue)
		<-hp.eventDone
		hp.pendingMu.Lock()
		for id, ch := range hp.pendingRPC {
			delete(hp.pendingRPC, id)
			close(ch)
		}
		hp.pendingMu.Unlock()
		close(hp.done)
	}()
	for {
		var hdr [5]byte
		if _, err := io.ReadFull(hp.stdout, hdr[:]); err != nil {
			return
		}
		length := binary.BigEndian.Uint32(hdr[0:4])
		if length > helperMaxFrameSize {
			return
		}
		var payload []byte
		if length > 0 {
			payload = make([]byte, length)
			if _, err := io.ReadFull(hp.stdout, payload); err != nil {
				return
			}
		}
		if hdr[4] == helperFramePCM {
			if hp.onDownlinkPCM != nil {
				hp.onDownlinkPCM(hp.instanceID, payload)
			}
			continue
		}
		if hdr[4] != helperFrameControl {
			continue
		}
		var env helperIPCEnvelope
		if err := json.Unmarshal(payload, &env); err != nil {
			continue
		}
		switch env.Type {
		case "rpc_result":
			hp.pendingMu.Lock()
			ch, ok := hp.pendingRPC[env.ID]
			delete(hp.pendingRPC, env.ID)
			hp.pendingMu.Unlock()
			if ok {
				ch <- env
			}
		case "shutdown_ack":
			select {
			case hp.shutdownAck <- env:
			default:
			}
		case "sim_aka_challenge":
			if hp.onAKA != nil {
				go hp.onAKA(hp.instanceID, env)
			}
		case "event":
			if env.Event != nil && hp.onEvent != nil {
				hp.eventQueue <- *env.Event
			}
		}
	}
}

// GracefulShutdown is once-only and cancellation-safe: it attempts a bounded
// non-blocking shutdown enqueue, waits up to 6s for shutdown_ack, stops the
// writer and closes stdin to unblock any stalled pipe write, then closes the
// Windows Kill-On-Close Job Object to guarantee zero orphan processes.
func (hp *helperProcess) GracefulShutdown() {
	if hp == nil {
		return
	}
	hp.shutdownOnce.Do(func() {
		sent := hp.sendControlTimeout(context.Background(), helperIPCEnvelope{
			Type:   "rpc",
			ID:     "shutdown",
			Method: "shutdown",
		}, helperShutdownEnqueueTimeout) == nil
		if sent {
			select {
			case <-hp.shutdownAck:
			case <-hp.done:
			case <-time.After(6 * time.Second):
			}
		}
		hp.stopOnce.Do(func() {
			hp.writerClosed.Store(true)
			close(hp.writerStop)
		})
		if hp.stdin != nil {
			_ = hp.stdin.Close()
		}
		select {
		case <-hp.done:
		case <-time.After(2 * time.Second):
		}
		if hp.jobHandle != 0 {
			_ = windows.CloseHandle(hp.jobHandle)
			hp.jobHandle = 0
		}
		select {
		case <-hp.writerDone:
		case <-time.After(2 * time.Second):
		}
		if hp.cmd != nil && hp.cmd.Process != nil {
			_ = hp.cmd.Process.Kill()
			_ = hp.cmd.Wait()
		}
	})
}

// parse3GPPUSIMAKAResponse parses 3GPP TS 31.102 AUTHENTICATE response body:
// 0xDB | L_res | RES | L_ck | CK | L_ik | IK  (success)
// 0xDC | L_auts | AUTS                        (sync failure)
func parse3GPPUSIMAKAResponse(body []byte) (res, ck, ik, auts []byte, err error) {
	if len(body) < 2 {
		return nil, nil, nil, nil, errors.New("AKA response too short")
	}
	switch body[0] {
	case 0xDB:
		pos := 1
		readField := func() ([]byte, error) {
			if pos >= len(body) {
				return nil, errors.New("truncated AKA TLV")
			}
			n := int(body[pos])
			pos++
			if pos+n > len(body) {
				return nil, errors.New("truncated AKA value")
			}
			out := append([]byte(nil), body[pos:pos+n]...)
			pos += n
			return out, nil
		}
		if res, err = readField(); err != nil {
			return
		}
		if ck, err = readField(); err != nil {
			return
		}
		if ik, err = readField(); err != nil {
			return
		}
		return res, ck, ik, nil, nil
	case 0xDC:
		n := int(body[1])
		if 2+n > len(body) {
			return nil, nil, nil, nil, errors.New("truncated AUTS response")
		}
		return nil, nil, nil, append([]byte(nil), body[2:2+n]...), nil
	default:
		return nil, nil, nil, nil, fmt.Errorf("unexpected AKA tag 0x%02x", body[0])
	}
}

var (
	errLocalSMSDuplicateUncertain = errors.New("上一条内容相同的本机短信状态未知（可能已扣费），请确认后再重发")
	errLocalSMSDuplicateCompose   = errors.New("该草稿短信已提交，已阻止重复发送")
	errLocalCallBlocksLifecycle   = errors.New("当前存在进行中或未确认挂断的本机通话，已拒绝停止或重建 VoWiFi 引擎")
)

// localVoWiFiHost decouples localVoWiFiManager from the Fyne UI workspace so
// both the WebView2 resident desktop core and the legacy Fyne fallback share one
// authoritative local VoWiFi engine.
type localVoWiFiHost interface {
	getLocalOps() localOpsPipeClient
	baseCtx() context.Context
	scheduleRender()
	setCallStatus(string)
	getProxyPoolStore() *dpapiProxyPoolStore
	getVoWiFiOverridesStore() *dpapiVoWiFiOverridesStore
	getLocalJournalsStore() *dpapiLocalJournalsStore
	getAttentionStore() *dpapiAttentionStore
	dispatchLocalFaultAlert(readerName, code, detail string)
	dispatchDesktopNotification(ev desktopNotifyEvent)
	getComms() *desktopCommsEngine
	onLocalIncomingCall(inc incomingCallItem)
}

type localVoWiFiLiveReaderVerifier interface {
	verifyLiveLocalReaderForRuntime(ctx context.Context, readerName, expectedICCID, expectedSessGen string, expectedOwnGen uint64) error
	withPublishedReaderGate(readerName, expectedICCID, expectedSessGen string, expectedOwnGen uint64, fn func() (bool, error)) (bool, error)
}

type localVoWiFiLeaseClearHook interface {
	onLocalCallLeaseCleared(readerName string)
}

type localVoWiFiInboundOutboxHost interface {
	getHostedInboundOutbox() *hostedInboundOutboxStore
}

type localVoWiFiHostedChangeHook interface {
	onLocalHostedStateChanged()
}

func (m *localVoWiFiManager) notifyHostedStateChanged() {
	if m == nil || m.ws == nil {
		return
	}
	if hook, ok := m.ws.(localVoWiFiHostedChangeHook); ok {
		hook.onLocalHostedStateChanged()
	}
}

// localVoWiFiManager supervises client-local standalone VoWiFi sessions for
// readers switched into local exclusive mode.
type localVoWiFiManager struct {
	ws localVoWiFiHost

	mu                       sync.Mutex
	sessions                 map[string]*localVoWiFiRuntime // keyed by readerName
	readerOps                map[string]*sync.Mutex         // per-reader Start/Stop/Pause serialization (H4)
	holdoffs                 map[string]localCarrierHoldoff // keyed by stable ICCID (M1)
	voiceCtrl                *hostedVoiceController
	closed                   bool
	testAfterSMSJournalWrite func(readerName, opID string)
	testBeforeSMSTryEnqueue  func(readerName string)
	testOnSMSQueueFull       func(readerName string)
}

func (m *localVoWiFiManager) SetHostedVoiceController(vc *hostedVoiceController) {
	if m == nil {
		return
	}
	m.mu.Lock()
	m.voiceCtrl = vc
	m.mu.Unlock()
}

func (m *localVoWiFiManager) hostedVoiceCtrl() *hostedVoiceController {
	if m == nil {
		return nil
	}
	m.mu.Lock()
	vc := m.voiceCtrl
	m.mu.Unlock()
	return vc
}

type localVoWiFiRuntime struct {
	readerName         string
	lineID             string
	expectedCardID     string
	expectedSessionGen string
	ctx                context.Context
	cancel             context.CancelFunc
	done               chan struct{}
	restartCh          chan localRestartSignal
	retryNowCh         chan struct{}

	lifecycleMu            sync.Mutex
	smsMu                  sync.Mutex
	mu                     sync.Mutex
	helper                 *helperProcess
	helperInstance         uint64
	inFlightCallAdmissions int
	inFlightCallIDs        map[string]bool
	inFlightSMSAdmissions  int
	teardownReservations   int
	terminatedCalls        map[string]uint64 // callID -> helperInstanceID (H2/M2)
	terminatedOrder        []string
	state                  localVoWiFiSessionState
	callAudioMode          hostedCallAudioMode
	audioDev               desktopmedia.AudioDevice
	hostedAudio            *headlessAudioPump
	audioCallEpoch         atomic.Uint64
	playoutRing            *desktopmedia.RingBuffer
	rechunker              *desktopmedia.Rechunker
	audioMuted             atomic.Bool
	txFrames               atomic.Uint64
	rxFrames               atomic.Uint64
}

func (rt *localVoWiFiRuntime) detachCallAudioLocked() (desktopmedia.AudioDevice, *headlessAudioPump) {
	dev := rt.audioDev
	rt.audioDev = nil
	hosted := rt.hostedAudio
	rt.hostedAudio = nil
	rt.callAudioMode = ""
	rt.audioCallEpoch.Add(1)
	return dev, hosted
}

func closeDetachedCallAudio(dev desktopmedia.AudioDevice, hosted *headlessAudioPump) {
	if hosted != nil {
		_ = hosted.Close()
	}
	if dev != nil {
		_ = dev.Close()
	}
}

func (rt *localVoWiFiRuntime) markCallTerminatedLocked(instID uint64, callID string) {
	callID = strings.TrimSpace(callID)
	if callID == "" {
		return
	}
	if rt.terminatedCalls == nil {
		rt.terminatedCalls = make(map[string]uint64)
	}
	if _, existed := rt.terminatedCalls[callID]; !existed {
		rt.terminatedOrder = append(rt.terminatedOrder, callID)
		if len(rt.terminatedOrder) > 64 {
			evict := rt.terminatedOrder[0]
			rt.terminatedOrder = rt.terminatedOrder[1:]
			delete(rt.terminatedCalls, evict)
		}
	}
	rt.terminatedCalls[callID] = instID
}

func (rt *localVoWiFiRuntime) isCallTerminatedLocked(instID uint64, callID string) bool {
	callID = strings.TrimSpace(callID)
	if callID == "" || rt.terminatedCalls == nil {
		return false
	}
	termInst, ok := rt.terminatedCalls[callID]
	return ok && termInst == instID
}

func newLocalVoWiFiManager(ws localVoWiFiHost) *localVoWiFiManager {
	return &localVoWiFiManager{
		ws:        ws,
		sessions:  make(map[string]*localVoWiFiRuntime),
		readerOps: make(map[string]*sync.Mutex),
		holdoffs:  make(map[string]localCarrierHoldoff),
	}
}

func (m *localVoWiFiManager) readerOpMu(readerName string) *sync.Mutex {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.readerOps == nil {
		m.readerOps = make(map[string]*sync.Mutex)
	}
	opMu, ok := m.readerOps[readerName]
	if !ok {
		opMu = &sync.Mutex{}
		m.readerOps[readerName] = opMu
	}
	return opMu
}

// localCarrierHoldoffKey keys carrier Retry-After / permanent holdoffs by
// stable ICCID so removing and reinserting the same SIM cannot reset a carrier
// backoff window (M1).
func localCarrierHoldoffKey(iccid, sessionGen string) string {
	if trimmed := strings.TrimSpace(iccid); trimmed != "" {
		return "iccid:" + trimmed
	}
	return "gen:" + strings.TrimSpace(sessionGen)
}

func (m *localVoWiFiManager) getHoldoff(iccid, sessionGen string) (localCarrierHoldoff, bool) {
	if m == nil || (strings.TrimSpace(iccid) == "" && strings.TrimSpace(sessionGen) == "") {
		return localCarrierHoldoff{}, false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	h, ok := m.holdoffs[localCarrierHoldoffKey(iccid, sessionGen)]
	return h, ok
}

// ActiveCarrierHoldoff reports whether a permanent rejection or unexpired
// carrier Retry-After deadline is currently active for (iccid, sessionGen).
func (m *localVoWiFiManager) ActiveCarrierHoldoff(iccid, sessionGen string) (localCarrierHoldoff, bool) {
	h, ok := m.getHoldoff(iccid, sessionGen)
	if !ok {
		return localCarrierHoldoff{}, false
	}
	if h.Permanent || time.Until(h.Until) > 0 {
		return h, true
	}
	return localCarrierHoldoff{}, false
}

func (m *localVoWiFiManager) recordHoldoff(iccid, sessionGen string, retryAfterMS int64, permanent bool, code, detail string) {
	if m == nil || (strings.TrimSpace(iccid) == "" && strings.TrimSpace(sessionGen) == "") {
		return
	}
	if !permanent && retryAfterMS <= 0 {
		return
	}
	key := localCarrierHoldoffKey(iccid, sessionGen)
	m.mu.Lock()
	defer m.mu.Unlock()
	prev := m.holdoffs[key]
	if permanent {
		prev.Permanent = true
		prev.Code = firstNonEmpty(code, prev.Code, "permanent_rejection")
		prev.Detail = firstNonEmpty(detail, prev.Detail)
	}
	if retryAfterMS > 0 {
		until := time.Now().Add(time.Duration(retryAfterMS) * time.Millisecond)
		if until.After(prev.Until) {
			prev.Until = until
		}
		if prev.Code == "" {
			prev.Code = code
		}
		if prev.Detail == "" {
			prev.Detail = detail
		}
	}
	m.holdoffs[key] = prev
}

func localVoWiFiLineID(readerName string) string {
	return "local:" + strings.TrimSpace(readerName)
}

func isLocalVoWiFiLineID(lineID string) bool {
	return strings.HasPrefix(strings.TrimSpace(lineID), "local:")
}

func (m *localVoWiFiManager) hasProtectedCall(ctx context.Context, readerName string, rt *localVoWiFiRuntime) (bool, string) {
	if rt != nil {
		rt.mu.Lock()
		inMemBusy := rt.inFlightCallAdmissions > 0 || rt.state.ActiveCall != nil || rt.state.EndingUnknown || rt.state.UncertainCallID != "" || rt.state.PendingLeaseConfirmCallID != ""
		rt.mu.Unlock()
		if inMemBusy {
			return true, "当前存在进行中、正在建立或未确认挂断的本机通话"
		}
	}
	if m == nil || m.ws == nil {
		return false, ""
	}
	ops := m.ws.getLocalOps()
	if ops == nil {
		return false, ""
	}
	checkCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	lease, exists, err := ops.UpdateCallLease(checkCtx, localCallLeaseRequest{
		Action:     "get",
		ReaderName: readerName,
	})
	if err != nil {
		return true, fmt.Sprintf("无法核对本机通话租约状态（已 fail-closed 保护）：%v", err)
	}
	if exists && (lease.State == "active" || lease.State == "uncertain") {
		return true, fmt.Sprintf("读卡器存在状态为 %s 的通话租约（%s），请先挂断或核销通话锁", lease.State, lease.OperationID)
	}
	return false, ""
}

// reserveHelperTeardown atomically fences new Dial/Answer admissions on rt
// BEFORE checking the durable service call lease so helper teardown/reconnect
// can never race paid call admission (H4). Caller must hold readerOpMu(name)
// or run exclusively on the supervisor teardown path.
func (m *localVoWiFiManager) reserveHelperTeardown(ctx context.Context, readerName string, rt *localVoWiFiRuntime) (func(), error) {
	if rt != nil {
		rt.mu.Lock()
		if rt.inFlightCallAdmissions > 0 || rt.state.ActiveCall != nil || rt.state.EndingUnknown || rt.state.UncertainCallID != "" || rt.state.PendingLeaseConfirmCallID != "" {
			rt.mu.Unlock()
			return nil, fmt.Errorf("%w：当前存在进行中、正在建立或未确认挂断的本机通话", errLocalCallBlocksLifecycle)
		}
		if rt.inFlightSMSAdmissions > 0 {
			rt.mu.Unlock()
			return nil, fmt.Errorf("%w：当前正在向本机 VoWiFi 辅助进程提交短信，请稍后重试", errLocalCallBlocksLifecycle)
		}
		rt.teardownReservations++
		rt.mu.Unlock()
	}
	var releaseOnce sync.Once
	release := func() {
		releaseOnce.Do(func() {
			if rt != nil {
				rt.mu.Lock()
				if rt.teardownReservations > 0 {
					rt.teardownReservations--
				}
				rt.mu.Unlock()
			}
		})
	}
	if busy, reason := m.hasProtectedCall(ctx, readerName, rt); busy {
		release()
		return nil, fmt.Errorf("%w：%s", errLocalCallBlocksLifecycle, reason)
	}
	return release, nil
}

// confirmCallLeaseEnded acknowledges terminal call termination with the service
// and ONLY clears local uncertain/pending-confirm state once the service returns
// success; transient pipe/store failures retain visible retryable state bound to
// the exact (helperInstance, callID) with recorded terminal evidence (H2/M2).
func (m *localVoWiFiManager) confirmCallLeaseEnded(ctx context.Context, rt *localVoWiFiRuntime, instID uint64, callID string) error {
	callID = strings.TrimSpace(callID)
	if rt == nil || callID == "" {
		return nil
	}
	ops := m.ws.getLocalOps()
	if ops == nil {
		err := errors.New("本机管理通道不可用，通话结束确认待重试")
		rt.mu.Lock()
		rt.state.EndingUnknown = true
		if rt.state.UncertainCallID == "" || rt.state.UncertainCallID == callID {
			rt.state.UncertainCallID = callID
		}
		if rt.state.PendingLeaseConfirmCallID == "" || rt.state.PendingLeaseConfirmCallID == callID {
			rt.state.PendingLeaseConfirmInstID = instID
			rt.state.PendingLeaseConfirmCallID = callID
			rt.state.PendingLeaseConfirmErr = err.Error()
		}
		rt.mu.Unlock()
		m.ws.scheduleRender()
		return err
	}
	relCtx, relCancel := context.WithTimeout(ctx, 5*time.Second)
	_, _, relErr := ops.UpdateCallLease(relCtx, localCallLeaseRequest{
		Action:      "confirm_ended",
		ReaderName:  rt.readerName,
		OperationID: callID,
	})
	relCancel()
	rt.mu.Lock()
	if relErr != nil {
		rt.state.EndingUnknown = true
		if rt.state.UncertainCallID == "" || rt.state.UncertainCallID == callID {
			rt.state.UncertainCallID = callID
		}
		if rt.state.PendingLeaseConfirmCallID == "" || rt.state.PendingLeaseConfirmCallID == callID {
			rt.state.PendingLeaseConfirmInstID = instID
			rt.state.PendingLeaseConfirmCallID = callID
			rt.state.PendingLeaseConfirmErr = relErr.Error()
		}
		rt.mu.Unlock()
		m.ws.scheduleRender()
		return relErr
	}
	if (instID == 0 || rt.helperInstance == instID) && (rt.state.UncertainCallID == "" || rt.state.UncertainCallID == callID) {
		rt.state.EndingUnknown = false
		rt.state.UncertainCallID = ""
	}
	if rt.state.PendingLeaseConfirmCallID == "" ||
		(rt.state.PendingLeaseConfirmCallID == callID && (instID == 0 || rt.state.PendingLeaseConfirmInstID == instID)) {
		rt.state.PendingLeaseConfirmInstID = 0
		rt.state.PendingLeaseConfirmCallID = ""
		rt.state.PendingLeaseConfirmErr = ""
	}
	rt.mu.Unlock()
	m.ws.scheduleRender()
	m.notifyCallLeaseCleared(rt.readerName)
	return nil
}

func (m *localVoWiFiManager) notifyCallLeaseCleared(readerName string) {
	if m == nil || m.ws == nil {
		return
	}
	if hook, ok := m.ws.(localVoWiFiLeaseClearHook); ok {
		hook.onLocalCallLeaseCleared(readerName)
	}
}

// RetryConfirmCallLease retries a failed terminal confirm_ended call lease
// acknowledgement strictly bound to (expectedInstID, expectedCallID) with
// recorded terminal evidence — NEVER falling back to UncertainCallID (H2/M2).
func (m *localVoWiFiManager) RetryConfirmCallLease(ctx context.Context, readerName string, expectedInstID uint64, expectedCallID string) error {
	if m == nil {
		return nil
	}
	expectedCallID = strings.TrimSpace(expectedCallID)
	if expectedInstID == 0 || expectedCallID == "" {
		return errors.New("缺少通话实例或通话标识，拒绝核销通话锁")
	}
	m.mu.Lock()
	rt := m.sessions[strings.TrimSpace(readerName)]
	m.mu.Unlock()
	if rt == nil {
		return errors.New("未找到本机 VoWiFi 实例")
	}
	rt.mu.Lock()
	matches := rt.state.PendingLeaseConfirmInstID == expectedInstID &&
		rt.state.PendingLeaseConfirmCallID == expectedCallID &&
		rt.isCallTerminatedLocked(expectedInstID, expectedCallID)
	rt.mu.Unlock()
	if !matches {
		return errors.New("该通话锁核销请求已过期或缺乏终止证据，已拒绝清理当前通话锁")
	}
	return m.confirmCallLeaseEnded(ctx, rt, expectedInstID, expectedCallID)
}

func (m *localVoWiFiManager) StartReader(reader localReaderStatus) {
	if err := m.StartReaderChecked(reader); err != nil && m != nil && m.ws != nil {
		m.ws.setCallStatus(err.Error())
	}
}

func (m *localVoWiFiManager) StartReaderChecked(reader localReaderStatus) error {
	if m == nil || strings.TrimSpace(reader.ReaderName) == "" {
		return errors.New("未指定有效的本机读卡器")
	}
	name := strings.TrimSpace(reader.ReaderName)
	opMu := m.readerOpMu(name)
	opMu.Lock()
	defer opMu.Unlock()
	return m.startReaderLocked(reader, strings.TrimSpace(reader.CardID))
}

// startReaderLocked starts or restarts the local VoWiFi runtime for reader.
// Caller MUST hold m.readerOpMu(strings.TrimSpace(reader.ReaderName)).
func (m *localVoWiFiManager) startReaderLocked(reader localReaderStatus, expectedCardID string) error {
	if m == nil || strings.TrimSpace(reader.ReaderName) == "" {
		return errors.New("未指定有效的本机读卡器")
	}
	name := strings.TrimSpace(reader.ReaderName)
	expectedCardID = strings.TrimSpace(expectedCardID)

	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return errors.New("本机 VoWiFi 管理器已关闭")
	}
	prev := m.sessions[name]
	m.mu.Unlock()

	releaseTeardown, err := m.reserveHelperTeardown(context.Background(), name, prev)
	if err != nil {
		return err
	}
	if prev != nil {
		if prev.cancel != nil {
			prev.cancel()
		}
		if prev.done != nil {
			<-prev.done
		}
	}
	releaseTeardown()

	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return errors.New("本机 VoWiFi 管理器已关闭")
	}
	// Revalidate after waiting in case another caller closed or replaced state.
	if existing := m.sessions[name]; existing != nil && existing != prev {
		m.mu.Unlock()
		return errors.New("读卡器 VoWiFi 实例已被其他操作更新")
	}
	ctx, cancel := context.WithCancel(m.ws.baseCtx())
	hostedRuntimeID, runtimeGen := nextHostedRuntimeIdentity()
	rt := &localVoWiFiRuntime{
		readerName:         name,
		lineID:             localVoWiFiLineID(name),
		expectedCardID:     expectedCardID,
		expectedSessionGen: strings.TrimSpace(reader.SessionGeneration),
		ctx:                ctx,
		cancel:             cancel,
		done:               make(chan struct{}),
		restartCh:          make(chan localRestartSignal, 1),
		retryNowCh:         make(chan struct{}, 1),
		state: localVoWiFiSessionState{
			RuntimeID:         localVoWiFiRuntimeSeq.Add(1),
			HostedRuntimeID:   hostedRuntimeID,
			RuntimeGeneration: runtimeGen,
			LineID:            localVoWiFiLineID(name),
			ReaderName:        name,
			ICCID:             firstNonEmpty(expectedCardID, reader.CardID),
			SessionGeneration: reader.SessionGeneration,
			OwnershipGen:      reader.OwnershipGeneration,
			State:             "starting",
			Stage:             "sim_check",
			Code:              "initializing",
		},
	}
	m.sessions[name] = rt
	m.mu.Unlock()

	go m.superviseReader(rt)
	m.ws.scheduleRender()
	return nil
}

func (m *localVoWiFiManager) StopReader(readerName string) {
	if err := m.StopReaderChecked(readerName); err != nil && m != nil && m.ws != nil {
		m.ws.setCallStatus(err.Error())
	}
}

func (m *localVoWiFiManager) StopReaderChecked(readerName string) error {
	if m == nil {
		return nil
	}
	name := strings.TrimSpace(readerName)
	if name == "" {
		return nil
	}
	opMu := m.readerOpMu(name)
	opMu.Lock()
	defer opMu.Unlock()
	return m.stopReaderLocked(name)
}

// stopReaderLocked stops the local VoWiFi runtime for name.
// Caller MUST hold m.readerOpMu(name).
func (m *localVoWiFiManager) stopReaderLocked(name string) error {
	if m == nil || name == "" {
		return nil
	}
	m.mu.Lock()
	rt, ok := m.sessions[name]
	m.mu.Unlock()
	if !ok || rt == nil {
		return nil
	}
	releaseTeardown, err := m.reserveHelperTeardown(context.Background(), name, rt)
	if err != nil {
		return err
	}
	m.mu.Lock()
	if m.sessions[name] == rt {
		delete(m.sessions, name)
	}
	m.mu.Unlock()
	if rt.cancel != nil {
		rt.cancel()
		if rt.done != nil {
			<-rt.done
		}
	}
	releaseTeardown()
	m.ws.scheduleRender()
	m.notifyHostedStateChanged()
	return nil
}

// SessionStateForReader returns a point-in-time copy of readerName's runtime state.
func (m *localVoWiFiManager) SessionStateForReader(readerName string) (localVoWiFiSessionState, bool) {
	if m == nil {
		return localVoWiFiSessionState{}, false
	}
	m.mu.Lock()
	rt := m.sessions[strings.TrimSpace(readerName)]
	m.mu.Unlock()
	if rt == nil {
		return localVoWiFiSessionState{}, false
	}
	rt.mu.Lock()
	cp := rt.state
	rt.mu.Unlock()
	return cp, true
}

// PauseReaderForMaintenance cleanly stops an active local VoWiFi runtime on
// readerName before an eSIM card mutation (refusing if a paid call or uncertain
// lease exists) and returns its last reader identity so the caller can resume
// VoWiFi after the card reconnects (B5, H4).
func (m *localVoWiFiManager) PauseReaderForMaintenance(readerName string) (bool, localReaderStatus, error) {
	if m == nil || strings.TrimSpace(readerName) == "" {
		return false, localReaderStatus{}, nil
	}
	name := strings.TrimSpace(readerName)
	opMu := m.readerOpMu(name)
	opMu.Lock()
	defer opMu.Unlock()

	m.mu.Lock()
	rt := m.sessions[name]
	m.mu.Unlock()
	releaseTeardown, err := m.reserveHelperTeardown(context.Background(), name, rt)
	if err != nil {
		return false, localReaderStatus{}, err
	}
	defer releaseTeardown()
	if rt == nil {
		return false, localReaderStatus{}, nil
	}
	rt.mu.Lock()
	prevState := rt.state
	rt.mu.Unlock()
	if prevState.State == "stopped" {
		return false, localReaderStatus{}, nil
	}
	m.mu.Lock()
	if m.sessions[name] == rt {
		delete(m.sessions, name)
	}
	m.mu.Unlock()
	if rt.cancel != nil {
		rt.cancel()
		if rt.done != nil {
			<-rt.done
		}
	}
	m.ws.scheduleRender()
	return true, localReaderStatus{
		ReaderName:          name,
		CardPresent:         true,
		CardID:              prevState.ICCID,
		SessionGeneration:   prevState.SessionGeneration,
		OwnershipGeneration: prevState.OwnershipGen,
		SharingMode:         readerModeLocal,
	}, nil
}

func (m *localVoWiFiManager) Close() {
	if m == nil {
		return
	}
	m.mu.Lock()
	m.closed = true
	all := make([]*localVoWiFiRuntime, 0, len(m.sessions))
	for k, rt := range m.sessions {
		all = append(all, rt)
		delete(m.sessions, k)
	}
	m.mu.Unlock()
	for _, rt := range all {
		if rt != nil && rt.cancel != nil {
			rt.cancel()
		}
	}
	for _, rt := range all {
		if rt != nil && rt.cancel != nil && rt.done != nil {
			<-rt.done
		}
	}
}

func (m *localVoWiFiManager) SnapshotStates() []localVoWiFiSessionState {
	if m == nil {
		return nil
	}
	m.mu.Lock()
	rts := make([]*localVoWiFiRuntime, 0, len(m.sessions))
	for _, rt := range m.sessions {
		rts = append(rts, rt)
	}
	m.mu.Unlock()
	out := make([]localVoWiFiSessionState, 0, len(rts))
	for _, rt := range rts {
		rt.mu.Lock()
		cp := rt.state
		if cp.ActiveCall != nil {
			ac := *cp.ActiveCall
			ac.Muted = rt.audioMuted.Load()
			ac.MediaStats.CaptureCallbacks = rt.txFrames.Load()
			ac.MediaStats.PlayedFrames = rt.rxFrames.Load()
			cp.ActiveCall = &ac
		}
		if cp.IncomingCall != nil {
			ic := *cp.IncomingCall
			cp.IncomingCall = &ic
		}
		rt.mu.Unlock()
		out = append(out, cp)
	}
	return out
}

func (m *localVoWiFiManager) HasActiveOrUncertainCall(readerName string) bool {
	if m == nil {
		return false
	}
	m.mu.Lock()
	rt := m.sessions[strings.TrimSpace(readerName)]
	m.mu.Unlock()
	if rt == nil {
		return false
	}
	rt.mu.Lock()
	defer rt.mu.Unlock()
	return rt.state.ActiveCall != nil || rt.state.EndingUnknown || rt.state.UncertainCallID != ""
}

// RetryNow immediately wakes an in-progress backoff sleep for readerName without
// bypassing permanent carrier rejections or uncertain call lease guards.
func (m *localVoWiFiManager) RetryNow(readerName string) bool {
	if m == nil {
		return false
	}
	name := strings.TrimSpace(readerName)
	m.mu.Lock()
	rt := m.sessions[name]
	m.mu.Unlock()
	if rt == nil {
		return false
	}
	rt.mu.Lock()
	state := rt.state.State
	code := rt.state.Code
	iccid := rt.state.ICCID
	sessGen := rt.state.SessionGeneration
	rt.mu.Unlock()
	// Only wake retryNowCh when superviseReader is actually sleeping in backoff.
	// Returning false for "registered"/"starting" allows ReconnectLocalVoWiFi to
	// cleanly restart the helper so updated proxy/IMEI/carrier overrides take effect.
	if state != "retrying" || code == "call_lease_uncertain" {
		return false
	}
	// Clear any non-permanent Retry-After holdoff on explicit user RetryNow.
	m.mu.Lock()
	key := localCarrierHoldoffKey(iccid, sessGen)
	if h, ok := m.holdoffs[key]; ok && !h.Permanent {
		delete(m.holdoffs, key)
	}
	m.mu.Unlock()
	if rt.retryNowCh != nil {
		select {
		case rt.retryNowCh <- struct{}{}:
			return true
		default:
			return true
		}
	}
	return false
}

// WakeLocalBackoffPreservingHoldoff wakes a local backoff sleep after a config
// change WITHOUT deleting or bypassing any active carrier Retry-After deadline,
// permanent carrier rejection, or call_lease_uncertain guard.
func (m *localVoWiFiManager) WakeLocalBackoffPreservingHoldoff(readerName string) (woken bool, holdoffUntil time.Time, blockedReason string) {
	if m == nil {
		return false, time.Time{}, ""
	}
	name := strings.TrimSpace(readerName)
	m.mu.Lock()
	rt := m.sessions[name]
	m.mu.Unlock()
	if rt == nil {
		return false, time.Time{}, ""
	}
	rt.mu.Lock()
	state := rt.state.State
	code := rt.state.Code
	iccid := rt.state.ICCID
	sessGen := rt.state.SessionGeneration
	rt.mu.Unlock()
	if state != "retrying" {
		return false, time.Time{}, ""
	}
	if code == "call_lease_uncertain" {
		return false, time.Time{}, "配置已保存；存在未核销的通话锁，已保持停机保护"
	}
	if h, active := m.ActiveCarrierHoldoff(iccid, sessGen); active {
		if h.Permanent {
			return false, time.Time{}, "配置已保存；该卡处于运营商永久拒绝保护状态"
		}
		remSec := int((time.Until(h.Until) + time.Second - 1) / time.Second)
		if remSec < 1 {
			remSec = 1
		}
		return false, h.Until, fmt.Sprintf("配置已保存；当前遵循运营商 Retry-After 退避窗口，将在 %ds 后自动按新配置重试", remSec)
	}
	if rt.retryNowCh != nil {
		select {
		case rt.retryNowCh <- struct{}{}:
			return true, time.Time{}, ""
		default:
			return true, time.Time{}, ""
		}
	}
	return false, time.Time{}, ""
}

// ReconcileActiveCall queries the live helper process status RPC for lineID to
// verify whether an active, ending, or uncertain local VoWiFi call is still
// running. It decodes flat mobilevowifi.Status, propagates decode errors, and
// refuses clearing any call lease while active/ending/uncertain.
func (m *localVoWiFiManager) ReconcileActiveCall(ctx context.Context, lineID string) (string, error) {
	if m == nil {
		return "", errors.New("本机 VoWiFi 管理器不可用")
	}
	rt := m.runtimeByLineID(strings.TrimSpace(lineID))
	if rt == nil {
		return "", errors.New("未找到对应的本机 VoWiFi 运行实例")
	}
	rt.mu.Lock()
	hp := rt.helper
	rt.mu.Unlock()
	if hp == nil {
		return "本机 VoWiFi 辅助进程未运行", nil
	}
	resp, err := hp.callRPC(ctx, "status", nil)
	if err != nil {
		return "", err
	}
	if !resp.OK {
		return "", errors.New(firstNonEmpty(resp.Error, resp.ErrorCode, "status_failed"))
	}
	env, err := decodeHelperStatusResult(resp.Result)
	if err != nil {
		return "", fmt.Errorf("解析本机 VoWiFi 状态失败（已保留通话锁）：%w", err)
	}
	recon, err := evaluateHelperCallReconciliation(*env.Status)
	if err != nil {
		return "", fmt.Errorf("核对本机 VoWiFi 通话状态失败（已保留通话锁）：%w", err)
	}
	rt.mu.Lock()
	rt.state.TunnelReady = env.Status.TunnelReady
	rt.state.IMSRegistered = env.Status.IMSRegistered
	rt.state.VoiceAvailable = env.Status.VoiceAvailable
	rt.state.MessagingAvailable = env.Status.MessagingAvailable
	rt.state.StatusCapabilitiesReported = true
	if recon.EndingUnknown || recon.UncertainCallID != "" {
		rt.state.EndingUnknown = true
		if recon.UncertainCallID != "" {
			rt.state.UncertainCallID = recon.UncertainCallID
		}
	}
	pendingConfirm := rt.state.PendingLeaseConfirmCallID != "" || rt.inFlightCallAdmissions > 0
	rt.mu.Unlock()
	m.ws.scheduleRender()
	if !recon.CanClearLease {
		return recon.Summary, nil
	}
	if pendingConfirm {
		return recon.Summary + "（存在待确认通话锁或建立中呼叫，请先完成核销）", nil
	}
	m.notifyCallLeaseCleared(rt.readerName)
	return recon.Summary, nil
}

// ResolveCarrierCompatViaHelper spawns a short-lived helper process to run the
// resolve_carrier_compat RPC against the authoritative mobilevowifi compat DB.
func (m *localVoWiFiManager) ResolveCarrierCompatViaHelper(ctx context.Context, simID agentsim.LocalSIMIdentity) (helperCarrierCompatResult, error) {
	if m == nil || m.ws == nil {
		return helperCarrierCompatResult{}, errors.New("local VoWiFi manager unavailable")
	}
	ops := m.ws.getLocalOps()
	_, requireProtected := ops.(*windowsLocalOpsPipeClient)
	helperPath, err := resolveLocalVoWiFiHelperPath(requireProtected)
	if err != nil {
		return helperCarrierCompatResult{}, err
	}
	expectedBuild := buildidentity.Read().DisplayVersion()
	if requireProtected && (expectedBuild == "" || expectedBuild == "unavailable") {
		if st, stErr := ops.LocalStatus(ctx); stErr == nil && strings.TrimSpace(st.BuildVersion) != "" && st.BuildVersion != "unavailable" {
			expectedBuild = strings.TrimSpace(st.BuildVersion)
		}
	}
	hp, err := startHelperProcess(ctx, helperPath, expectedBuild, requireProtected, nil, nil, nil)
	if err != nil {
		return helperCarrierCompatResult{}, err
	}
	defer hp.GracefulShutdown()
	req := map[string]any{
		"card_id": simID.ICCID,
		"iccid":   simID.ICCID,
		"imsi":    simID.IMSI,
		"mcc":     simID.MCC,
		"mnc":     simID.MNC,
		"hplmn":   strings.TrimSpace(simID.MCC) + strings.TrimSpace(simID.MNC),
		"ef_spn":  simID.SPN,
		"ef_gid1": simID.GID1,
		"ef_gid2": simID.GID2,
	}
	resp, err := hp.callRPC(ctx, "resolve_carrier_compat", req)
	if err != nil {
		return helperCarrierCompatResult{}, err
	}
	if !resp.OK {
		return helperCarrierCompatResult{}, errors.New(firstNonEmpty(resp.Error, resp.ErrorCode, "resolve_carrier_compat_failed"))
	}
	var out helperCarrierCompatResult
	if err := json.Unmarshal(resp.Result, &out); err != nil {
		return helperCarrierCompatResult{}, err
	}
	return out, nil
}

func (m *localVoWiFiManager) runtimeByLineID(lineID string) *localVoWiFiRuntime {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, rt := range m.sessions {
		if rt.lineID == lineID {
			return rt
		}
	}
	return nil
}

// runtimeByCanonicalICCID resolves a live local VoWiFi runtime strictly by
// canonical decimal SIM ICCID (never by transient local:<readerName>), failing
// closed if the ICCID is invalid or matched by more than one local runtime.
func (m *localVoWiFiManager) runtimeByCanonicalICCID(rawICCID string) (*localVoWiFiRuntime, error) {
	if m == nil {
		return nil, errors.New("local VoWiFi manager unavailable")
	}
	iccid, err := canonicalHostedICCID(rawICCID)
	if err != nil {
		return nil, err
	}
	m.mu.Lock()
	rts := make([]*localVoWiFiRuntime, 0, len(m.sessions))
	for _, rt := range m.sessions {
		rts = append(rts, rt)
	}
	m.mu.Unlock()
	var matched *localVoWiFiRuntime
	for _, rt := range rts {
		if rt == nil {
			continue
		}
		rt.mu.Lock()
		rtICCID := strings.TrimSpace(rt.state.ICCID)
		rt.mu.Unlock()
		if rtICCID == iccid {
			if matched != nil {
				return nil, fmt.Errorf("%w: multiple local runtimes match iccid %s", errHostedSMSConflict, iccid)
			}
			matched = rt
		}
	}
	if matched == nil {
		return nil, errHostedSMSHostOffline
	}
	return matched, nil
}

func jitteredBackoff(attempt int) time.Duration {
	delay := localBackoffBase
	for i := 0; i < attempt && delay < localBackoffMax; i++ {
		delay *= 2
	}
	if delay > localBackoffMax {
		delay = localBackoffMax
	}
	// +/- 20% crypto-random jitter.
	span := int64(delay / 5)
	if span > 0 {
		if n, err := rand.Int(rand.Reader, big.NewInt(span*2+1)); err == nil {
			delay = delay - time.Duration(span) + time.Duration(n.Int64())
		}
	}
	return delay
}

func classifyLocalVoWiFiFailure(errLayer, code, detail string, sipCode int) string {
	lowLayer := strings.ToLower(strings.TrimSpace(errLayer))
	switch lowLayer {
	case "sim", "proxy", "epdg_ike", "eap_aka", "ims_sip", "call_lease", "system":
		return lowLayer
	case "ike", "ipsec", "epdg", "tunnel":
		return "epdg_ike"
	case "aka", "eap":
		return "eap_aka"
	case "sip", "ims":
		return "ims_sip"
	}
	comb := strings.ToLower(strings.TrimSpace(code + " " + detail))
	switch {
	case strings.Contains(comb, "call_lease"):
		return "call_lease"
	case strings.Contains(comb, "pin") || strings.Contains(comb, "sim_identity") || strings.Contains(comb, "no_card") || strings.Contains(comb, "scard"):
		return "sim"
	case strings.Contains(comb, "proxy") || strings.Contains(comb, "socks") || strings.Contains(comb, "sing-box") || strings.Contains(comb, "singbox") || strings.Contains(comb, "outbound"):
		return "proxy"
	case strings.Contains(comb, "aka") || strings.Contains(comb, "eap") || strings.Contains(comb, "auth_reject") || strings.Contains(comb, "authentication_rejected"):
		return "eap_aka"
	case sipCode >= 400 || strings.Contains(comb, "sip") || strings.Contains(comb, "ims"):
		return "ims_sip"
	case strings.Contains(comb, "epdg") || strings.Contains(comb, "ike") || strings.Contains(comb, "ipsec") || strings.Contains(comb, "udp") || strings.Contains(comb, "dpd") || strings.Contains(comb, "dns"):
		return "epdg_ike"
	default:
		return "system"
	}
}

func (rt *localVoWiFiRuntime) shutdownCurrentHelper(finalStop bool) {
	rt.lifecycleMu.Lock()
	defer rt.lifecycleMu.Unlock()

	rt.mu.Lock()
	hp := rt.helper
	audio, hosted := rt.detachCallAudioLocked()
	rt.mu.Unlock()

	closeDetachedCallAudio(audio, hosted)
	if hp != nil {
		hp.GracefulShutdown()
	}

	rt.mu.Lock()
	if rt.helper == hp {
		rt.helper = nil
		rt.helperInstance = 0
	}
	if finalStop && rt.state.State != "permanent_failed" && rt.state.State != "pin_required" {
		rt.state.State = "stopped"
		rt.state.Stage = "idle"
		rt.state.Code = "stopped"
	}
	rt.state.TunnelReady = false
	rt.state.IMSRegistered = false
	rt.state.VoiceAvailable = false
	rt.state.MessagingAvailable = false
	rt.mu.Unlock()
}

func (m *localVoWiFiManager) superviseReader(rt *localVoWiFiRuntime) {
	defer close(rt.done)
	defer rt.shutdownCurrentHelper(true)

	ops := m.ws.getLocalOps()
	_, requireProtected := ops.(*windowsLocalOpsPipeClient)

	helperPath, err := resolveLocalVoWiFiHelperPath(requireProtected)
	if err != nil {
		rt.mu.Lock()
		rt.state.State = "permanent_failed"
		rt.state.Code = "helper_missing"
		rt.state.Detail = err.Error()
		rt.mu.Unlock()
		m.ws.scheduleRender()
		return
	}

	attempt := 0
	for {
		if rt.ctx.Err() != nil {
			return
		}
		ops = m.ws.getLocalOps()
		if ops == nil {
			return
		}
		_, requireProtected = ops.(*windowsLocalOpsPipeClient)

		rt.mu.Lock()
		ownGen := rt.state.OwnershipGen
		rt.state.State = "starting"
		rt.state.Stage = "sim_check"
		rt.state.ErrorLayer = ""
		rt.state.Code = "reading_sim"
		rt.state.Detail = "正在校验本机 SIM 身份与 PIN 状态…"
		rt.mu.Unlock()
		m.ws.scheduleRender()

		// 1. Read SIM identity from service-owned agentsim.Manager (tuple-bound to OwnershipGen).
		idCtx, idCancel := context.WithTimeout(rt.ctx, 20*time.Second)
		simID, idErr := ops.ReadSIMIdentity(idCtx, localSIMIdentityRequest{
			ReaderName:          rt.readerName,
			OwnershipGeneration: ownGen,
		})
		expectedBuild := buildidentity.Read().DisplayVersion()
		if requireProtected && (expectedBuild == "" || expectedBuild == "unavailable") {
			if st, stErr := ops.LocalStatus(idCtx); stErr == nil && strings.TrimSpace(st.BuildVersion) != "" && st.BuildVersion != "unavailable" {
				expectedBuild = strings.TrimSpace(st.BuildVersion)
			}
		}
		idCancel()
		if idErr != nil {
			code := "sim_identity_failed"
			var apiErr *coreAPIError
			if errors.As(idErr, &apiErr) && apiErr.Code != "" {
				code = apiErr.Code
			}
			rt.mu.Lock()
			if code == "sim_pin_required" || simID.PINRequired {
				rt.state.State = "pin_required"
				rt.state.Stage = "blocked"
				rt.state.ErrorLayer = "sim"
				rt.state.Code = "sim_pin_required"
				rt.state.Detail = "SIM 卡需要 PIN 解锁后才能本机注册 VoWiFi"
				rt.mu.Unlock()
				m.ws.scheduleRender()
				return
			}
			rt.state.State = "retrying"
			rt.state.Stage = "backoff"
			rt.state.ErrorLayer = classifyLocalVoWiFiFailure("", code, idErr.Error(), 0)
			rt.state.Code = code
			rt.state.Detail = idErr.Error()
			delay := jitteredBackoff(attempt)
			attempt++
			rt.state.Attempt = attempt
			rt.state.NextRetryAt = time.Now().Add(delay)
			rt.mu.Unlock()
			m.ws.scheduleRender()
			select {
			case <-rt.ctx.Done():
				return
			case <-rt.retryNowCh:
				continue
			case <-time.After(delay):
				continue
			}
		}
		if simID.PINRequired {
			rt.mu.Lock()
			rt.state.ICCID = simID.ICCID
			rt.state.SessionGeneration = simID.SessionGeneration
			rt.state.State = "pin_required"
			rt.state.Stage = "blocked"
			rt.state.ErrorLayer = "sim"
			rt.state.Code = "sim_pin_required"
			rt.state.Detail = "SIM 卡需要 PIN 解锁后才能本机注册 VoWiFi"
			rt.mu.Unlock()
			m.ws.scheduleRender()
			return
		}
		if (rt.expectedCardID != "" && strings.TrimSpace(simID.ICCID) != "" && strings.TrimSpace(simID.ICCID) != rt.expectedCardID) ||
			(rt.expectedSessionGen != "" && strings.TrimSpace(simID.SessionGeneration) != "" && strings.TrimSpace(simID.SessionGeneration) != rt.expectedSessionGen) {
			rt.mu.Lock()
			rt.state.ICCID = simID.ICCID
			rt.state.SessionGeneration = simID.SessionGeneration
			rt.state.State = "stopped"
			rt.state.Stage = "idle"
			rt.state.ErrorLayer = "sim"
			rt.state.Code = "card_changed"
			rt.state.Detail = "读卡器内 SIM 卡或会话代次已变更，已中止旧卡 VoWiFi 启动请求"
			rt.mu.Unlock()
			m.ws.scheduleRender()
			return
		}

		// Honor preserved carrier holdoffs (permanent halt or Retry-After deadline)
		// across reader/runtime restarts for the same (ICCID, SessionGeneration).
		if holdoff, ok := m.getHoldoff(simID.ICCID, simID.SessionGeneration); ok {
			if holdoff.Permanent {
				rt.mu.Lock()
				rt.state.ICCID = simID.ICCID
				rt.state.IMSI = simID.IMSI
				rt.state.SessionGeneration = simID.SessionGeneration
				rt.state.State = "permanent_failed"
				rt.state.Stage = "blocked"
				rt.state.Code = firstNonEmpty(holdoff.Code, "permanent_rejection")
				rt.state.Detail = firstNonEmpty(holdoff.Detail, "运营商已永久拒绝该卡注册，已保持停机保护")
				rt.state.ErrorLayer = classifyLocalVoWiFiFailure("", rt.state.Code, rt.state.Detail, 0)
				rt.mu.Unlock()
				m.ws.scheduleRender()
				return
			}
			if waitDur := time.Until(holdoff.Until); waitDur > 0 {
				rt.mu.Lock()
				rt.state.ICCID = simID.ICCID
				rt.state.IMSI = simID.IMSI
				rt.state.SessionGeneration = simID.SessionGeneration
				rt.state.State = "retrying"
				rt.state.Stage = "backoff"
				rt.state.Code = firstNonEmpty(holdoff.Code, "carrier_retry_after")
				rt.state.Detail = firstNonEmpty(holdoff.Detail, "遵循运营商 Retry-After 退避窗口等待重连")
				rt.state.ErrorLayer = classifyLocalVoWiFiFailure("", rt.state.Code, rt.state.Detail, 0)
				rt.state.NextRetryAt = holdoff.Until
				rt.mu.Unlock()
				m.ws.scheduleRender()
				select {
				case <-rt.ctx.Done():
					return
				case <-rt.retryNowCh:
				case <-time.After(waitDur):
				}
				continue
			}
		}

		// 2. Resolve mandatory 15-digit IMEI & per-ICCID proxy profile from DPAPI store.
		cardKey := firstNonEmpty(simID.ICCID, rt.readerName)
		imei, proxyID, proxyProfile, resolveErr := m.ws.getProxyPoolStore().ResolveForCard(cardKey, "")
		if resolveErr != nil {
			rt.mu.Lock()
			rt.state.State = "permanent_failed"
			rt.state.Stage = "blocked"
			rt.state.ErrorLayer = "proxy"
			rt.state.Code = "proxy_pool_unreadable"
			rt.state.Detail = resolveErr.Error()
			rt.mu.Unlock()
			m.ws.scheduleRender()
			return
		}
		proxyLabel := "直连"
		if proxyProfile != nil {
			proxyLabel = firstNonEmpty(proxyProfile.Name, proxyID, proxyProfile.Type)
		}

		sessGen := simID.SessionGeneration
		cardICCID := simID.ICCID
		rt.mu.Lock()
		rt.state.ICCID = cardICCID
		rt.state.IMSI = simID.IMSI
		rt.state.MSISDN = simID.MSISDN
		rt.state.IMEI = imei
		rt.state.ProxyLabel = proxyLabel
		rt.state.SessionGeneration = sessGen
		rt.state.State = "starting"
		rt.state.Stage = "epdg_connecting"
		rt.state.ErrorLayer = ""
		rt.state.TunnelIP = ""
		rt.state.PDNFamily = ""
		rt.state.SIPCode = 0
		rt.state.Code = "connecting_epdg"
		rt.state.Detail = fmt.Sprintf("正在通过 [%s] 建立 SWu (ePDG) 隧道与 IMS 注册…", proxyLabel)
		rt.mu.Unlock()
		m.ws.scheduleRender()

		// Drain any stale restart signal before launching a fresh helper instance.
		select {
		case <-rt.restartCh:
		default:
		}

		// 3. Start helper process under mandatory Kill-On-Close Job Object & "hello" handshake.
		rt.lifecycleMu.Lock()
		hp, startErr := startHelperProcess(
			rt.ctx,
			helperPath,
			expectedBuild,
			requireProtected,
			func(instID uint64, ev helperVoWiFiEvent) { m.handleHelperEvent(rt, instID, sessGen, ev) },
			func(instID uint64, env helperIPCEnvelope) {
				m.handleHelperAKA(rt, instID, sessGen, ownGen, cardICCID, env)
			},
			func(instID uint64, pcm []byte) { m.handleHelperDownlinkPCM(rt, instID, pcm) },
		)
		if startErr == nil {
			rt.mu.Lock()
			rt.helper = hp
			rt.helperInstance = hp.instanceID
			rt.mu.Unlock()
		}
		rt.lifecycleMu.Unlock()

		if startErr != nil {
			delay := jitteredBackoff(attempt)
			attempt++
			rt.mu.Lock()
			rt.state.State = "retrying"
			rt.state.Code = "helper_start_failed"
			rt.state.Detail = startErr.Error()
			rt.state.Attempt = attempt
			rt.state.NextRetryAt = time.Now().Add(delay)
			rt.mu.Unlock()
			m.ws.scheduleRender()
			select {
			case <-rt.ctx.Done():
				return
			case <-rt.retryNowCh:
				continue
			case <-time.After(delay):
				continue
			}
		}

		// 4. Issue register RPC to helper with carrier presets/overrides (leaving
		// Codec unset when Auto so mobilevowifi.ApplyCarrierCompat applies!).
		impu := ""
		if len(simID.IMPU) > 0 {
			impu = strings.TrimSpace(simID.IMPU[0])
		}
		hplmn := strings.TrimSpace(simID.MCC) + strings.TrimSpace(simID.MNC)
		regReq := map[string]any{
			"line_id":       rt.lineID,
			"device_id":     "windows-local-" + rt.readerName,
			"card_id":       cardICCID,
			"iccid":         cardICCID,
			"imsi":          simID.IMSI,
			"mcc":           simID.MCC,
			"mnc":           simID.MNC,
			"hplmn":         hplmn,
			"ef_spn":        simID.SPN,
			"ef_gid1":       simID.GID1,
			"ef_gid2":       simID.GID2,
			"imei":          imei,
			"smsc":          simID.SMSC,
			"impi":          simID.IMPI,
			"impu":          impu,
			"ims_domain":    simID.IMSDomain,
			"proxy_profile": proxyProfile,
		}
		if m.ws != nil {
			ovStore := m.ws.getVoWiFiOverridesStore()
			if ovErr := ovStore.HealthError(); ovErr != nil {
				rt.shutdownCurrentHelper(false)
				rt.mu.Lock()
				rt.state.State = "permanent_failed"
				rt.state.Code = "vowifi_overrides_unreadable"
				rt.state.Detail = "本机 VoWiFi 运营商参数文件损坏不可读（已 fail-closed 停止自动注册）：" + ovErr.Error()
				rt.mu.Unlock()
				m.ws.scheduleRender()
				return
			}
			overrides := ovStore.EffectiveForCard(cardICCID)
			applyOverridesToRegisterRequest(regReq, overrides)
		}
		regCtx, regCancel := context.WithTimeout(rt.ctx, 60*time.Second)
		regResp, rpcErr := hp.callRPC(regCtx, "register", regReq)
		regCancel()

		if rpcErr == nil && regResp.OK {
			attempt = 0
			statusEnv, statusErr := decodeHelperStatusResult(regResp.Result)
			rt.mu.Lock()
			if rt.helperInstance == hp.instanceID && rt.state.SessionGeneration == sessGen {
				rt.state.State = "registered"
				rt.state.Stage = "ready"
				rt.state.ErrorLayer = ""
				if rt.state.SIPCode == 0 {
					rt.state.SIPCode = 200
				}
				rt.state.Code = "ready"
				rt.state.StatusCapabilitiesReported = true
				if statusErr == nil && statusEnv.Status != nil {
					rt.state.TunnelReady = statusEnv.Status.TunnelReady
					rt.state.IMSRegistered = statusEnv.Status.IMSRegistered
					rt.state.VoiceAvailable = statusEnv.Status.VoiceAvailable
					rt.state.MessagingAvailable = statusEnv.Status.MessagingAvailable
					if strings.TrimSpace(statusEnv.Status.LocalIP) != "" {
						rt.state.TunnelIP = strings.TrimSpace(statusEnv.Status.LocalIP)
					}
					if strings.TrimSpace(statusEnv.Status.PDNFamily) != "" {
						rt.state.PDNFamily = strings.TrimSpace(statusEnv.Status.PDNFamily)
					}
					if len(statusEnv.Status.AssociatedURIs) > 0 {
						rt.state.AssociatedURIs = append([]string(nil), statusEnv.Status.AssociatedURIs...)
						for _, u := range statusEnv.Status.AssociatedURIs {
							if strings.HasPrefix(strings.ToLower(u), "tel:") {
								rt.state.MSISDN = strings.TrimPrefix(strings.TrimPrefix(u, "tel:"), "TEL:")
								break
							}
						}
					}
				} else {
					// Fail closed when helper status capability flags are absent.
					rt.state.TunnelReady = false
					rt.state.IMSRegistered = false
					rt.state.VoiceAvailable = false
					rt.state.MessagingAvailable = false
				}
				rt.state.Detail = fmt.Sprintf("本机 VoWiFi 已注册 (%s · IMEI %s)", proxyLabel, imei)
			}
			rt.mu.Unlock()
			m.ws.scheduleRender()
			m.notifyHostedStateChanged()

			// Wait until supervisor stops, a serialized restart signal arrives, or helper exits.
			var restartSig *localRestartSignal
			var releaseAutoTeardown func()
			for {
				select {
				case <-rt.ctx.Done():
					return
				case sig := <-rt.restartCh:
					if sig.instanceID != hp.instanceID {
						continue
					}
					// H4: Atomically reserve helper teardown against Dial/Answer admission
					// before shutting down a live helper on automatic recovery.
					relFn, resErr := m.reserveHelperTeardown(rt.ctx, rt.readerName, rt)
					if resErr != nil {
						continue
					}
					releaseAutoTeardown = relFn
					sigCopy := sig
					restartSig = &sigCopy
				case <-hp.done:
				}
				break
			}

			rt.shutdownCurrentHelper(false)
			m.notifyHostedStateChanged()
			if releaseAutoTeardown != nil {
				releaseAutoTeardown()
			}
			if rt.ctx.Err() != nil {
				return
			}
			// H4: Check durable service call lease before automatically starting a
			// fresh registration after helper crash/exit so an uncertain call cannot
			// be silently bypassed by automatic registration recovery.
			for {
				busy, reason := m.hasProtectedCall(rt.ctx, rt.readerName, rt)
				if !busy {
					break
				}
				rt.mu.Lock()
				rt.state.State = "retrying"
				rt.state.Code = "call_lease_uncertain"
				rt.state.Detail = reason
				rt.state.NextRetryAt = time.Now().Add(5 * time.Second)
				rt.mu.Unlock()
				m.ws.scheduleRender()
				select {
				case <-rt.ctx.Done():
					return
				case <-time.After(5 * time.Second):
				}
			}
			if restartSig != nil && restartSig.permanent {
				m.recordHoldoff(cardICCID, sessGen, restartSig.retryAfterMS, true, restartSig.code, restartSig.detail)
				rt.mu.Lock()
				rt.state.State = "permanent_failed"
				rt.state.Code = firstNonEmpty(restartSig.code, "permanent_rejection")
				rt.state.Detail = fmt.Sprintf("运营商永久拒绝或认证失败（已停止自动重试）：%s", firstNonEmpty(restartSig.detail, restartSig.code))
				rt.mu.Unlock()
				m.ws.scheduleRender()
				return
			}
			delay := jitteredBackoff(attempt)
			if restartSig != nil && restartSig.retryAfterMS > 0 {
				m.recordHoldoff(cardICCID, sessGen, restartSig.retryAfterMS, false, restartSig.code, restartSig.detail)
				carrierDelay := time.Duration(restartSig.retryAfterMS) * time.Millisecond
				if carrierDelay > delay {
					delay = carrierDelay
				}
			}
			attempt++
			rt.mu.Lock()
			rt.state.State = "retrying"
			rt.state.Attempt = attempt
			if restartSig != nil {
				rt.state.Code = firstNonEmpty(restartSig.code, "session_dropped")
				rt.state.Detail = firstNonEmpty(restartSig.detail, "本机 VoWiFi 会话断开，正在指数退避重连")
			} else {
				rt.state.Code = "helper_exited"
				rt.state.Detail = "本机 VoWiFi 辅助进程已退出，正在指数退避重连"
			}
			rt.state.NextRetryAt = time.Now().Add(delay)
			rt.mu.Unlock()
			m.ws.scheduleRender()
			select {
			case <-rt.ctx.Done():
				return
			case <-rt.retryNowCh:
			case <-time.After(delay):
			}
			continue
		}

		rt.shutdownCurrentHelper(false)
		errMsg := ""
		if rpcErr != nil {
			errMsg = rpcErr.Error()
		} else {
			errMsg = firstNonEmpty(regResp.Error, regResp.ErrorCode, "registration_failed")
		}
		if regResp.Permanent {
			m.recordHoldoff(cardICCID, sessGen, regResp.RetryAfterMS, true, regResp.ErrorCode, errMsg)
			rt.mu.Lock()
			rt.state.State = "permanent_failed"
			rt.state.Stage = "blocked"
			rt.state.SIPCode = regResp.SIPCode
			rt.state.Code = firstNonEmpty(regResp.ErrorCode, "permanent_rejection")
			rt.state.Detail = fmt.Sprintf("运营商永久拒绝或认证失败（已停止自动重试）：%s", errMsg)
			rt.state.ErrorLayer = classifyLocalVoWiFiFailure(regResp.ErrorLayer, rt.state.Code, errMsg, regResp.SIPCode)
			rt.mu.Unlock()
			m.ws.dispatchLocalFaultAlert(rt.readerName, rt.state.Code, rt.state.Detail)
			m.ws.scheduleRender()
			return
		}
		delay := jitteredBackoff(attempt)
		if regResp.RetryAfterMS > 0 {
			m.recordHoldoff(cardICCID, sessGen, regResp.RetryAfterMS, false, regResp.ErrorCode, errMsg)
			carrierDelay := time.Duration(regResp.RetryAfterMS) * time.Millisecond
			if carrierDelay > delay {
				delay = carrierDelay
			}
		}
		attempt++
		rt.mu.Lock()
		rt.state.State = "retrying"
		rt.state.Stage = "backoff"
		rt.state.Attempt = attempt
		rt.state.SIPCode = regResp.SIPCode
		rt.state.Code = firstNonEmpty(regResp.ErrorCode, "register_failed")
		rt.state.Detail = errMsg
		rt.state.ErrorLayer = classifyLocalVoWiFiFailure(regResp.ErrorLayer, rt.state.Code, errMsg, regResp.SIPCode)
		rt.state.NextRetryAt = time.Now().Add(delay)
		rt.mu.Unlock()
		m.ws.scheduleRender()
		select {
		case <-rt.ctx.Done():
			return
		case <-rt.retryNowCh:
		case <-time.After(delay):
		}
	}
}

func (m *localVoWiFiManager) handleHelperAKA(rt *localVoWiFiRuntime, instID uint64, expectedSessGen string, expectedOwnGen uint64, expectedCardID string, env helperIPCEnvelope) {
	rt.mu.Lock()
	hp := rt.helper
	valid := hp != nil && rt.helperInstance == instID && rt.state.SessionGeneration == expectedSessGen && rt.state.OwnershipGen == expectedOwnGen
	if valid && rt.state.State == "starting" {
		if rt.state.Stage == "tunnel_up" || rt.state.Stage == "ims_registering" {
			rt.state.Stage = "ims_registering"
			rt.state.Code = "ims_aka_auth"
			rt.state.Detail = "正在执行 IMS SIP AKA 双向鉴权…"
		} else if rt.state.Stage != "ready" {
			rt.state.Stage = "aka_auth"
			rt.state.Code = "eap_aka_auth"
			rt.state.Detail = "正在执行 SIM 卡内 EAP-AKA 双向鉴权…"
		}
	}
	rt.mu.Unlock()
	if !valid {
		return
	}
	m.ws.scheduleRender()
	reply := helperIPCEnvelope{Type: "sim_aka_result", ID: env.ID}
	randBytes, err1 := hex.DecodeString(strings.TrimSpace(env.RandHex))
	autnBytes, err2 := hex.DecodeString(strings.TrimSpace(env.AutnHex))
	if err1 != nil || err2 != nil || len(randBytes) != 16 || len(autnBytes) != 16 {
		reply.Error = "invalid aka challenge hex"
		_ = hp.sendControl(reply)
		return
	}
	ops := m.ws.getLocalOps()
	if ops == nil {
		reply.Error = "local ops unavailable"
		_ = hp.sendControl(reply)
		return
	}
	ctx, cancel := context.WithTimeout(rt.ctx, 18*time.Second)
	akaResp, err := ops.RunSIMAKA(ctx, localSIMAKARequest{
		OperationID:         env.ID,
		ReaderName:          rt.readerName,
		SessionGeneration:   expectedSessGen,
		OwnershipGeneration: expectedOwnGen,
		CardID:              expectedCardID,
		Application:         env.App,
		RANDB64:             base64.StdEncoding.EncodeToString(randBytes),
		AUTNB64:             base64.StdEncoding.EncodeToString(autnBytes),
	})
	cancel()
	if err != nil || !akaResp.OK {
		if err != nil {
			reply.Error = err.Error()
		} else {
			reply.Error = firstNonEmpty(akaResp.Code, "aka_failed")
		}
		_ = hp.sendControl(reply)
		return
	}
	body, decErr := base64.StdEncoding.DecodeString(akaResp.BodyB64)
	if decErr != nil {
		reply.Error = "invalid aka body"
		_ = hp.sendControl(reply)
		return
	}
	res, ck, ik, auts, parseErr := parse3GPPUSIMAKAResponse(body)
	if parseErr != nil {
		reply.Error = parseErr.Error()
		_ = hp.sendControl(reply)
		return
	}
	if len(auts) > 0 {
		reply.AutsHex = hex.EncodeToString(auts)
		reply.Error = "sync_failure"
		_ = hp.sendControl(reply)
		return
	}
	reply.OK = true
	reply.ResHex = hex.EncodeToString(res)
	reply.CkHex = hex.EncodeToString(ck)
	reply.IkHex = hex.EncodeToString(ik)
	_ = hp.sendControl(reply)
}

func (m *localVoWiFiManager) handleHelperDownlinkPCM(rt *localVoWiFiRuntime, instID uint64, pcm []byte) {
	if len(pcm) == 0 {
		return
	}
	rt.mu.Lock()
	if rt.helperInstance != instID {
		rt.mu.Unlock()
		return
	}
	hosted := rt.hostedAudio
	dev := rt.audioDev
	ring := rt.playoutRing
	rt.mu.Unlock()

	// Hosted remote_core calls deliver 320B 8 kHz frames non-blockingly into
	// the headlessAudioPump even when WASAPI audioDev and playoutRing are nil.
	if hosted != nil {
		epoch := rt.audioCallEpoch.Load()
		if hosted.DeliverDownlink(epoch, pcm) {
			rt.rxFrames.Add(1)
		}
		return
	}
	if dev == nil || ring == nil {
		return
	}
	rt.rxFrames.Add(1)
	ring.Write(pcm)
}

func (m *localVoWiFiManager) handleHelperEvent(rt *localVoWiFiRuntime, instID uint64, expectedSessGen string, ev helperVoWiFiEvent) {
	// Validate helper instance and session generation before applying any state
	// so late events from a previous helper can never overwrite a restarted session.
	rt.mu.Lock()
	if rt.helperInstance != instID || (expectedSessGen != "" && rt.state.SessionGeneration != expectedSessGen) {
		rt.mu.Unlock()
		return
	}
	cardICCID := rt.state.ICCID
	rt.mu.Unlock()

	switch ev.Kind {
	case "registration_state":
		rt.mu.Lock()
		if rt.helperInstance != instID || (expectedSessGen != "" && rt.state.SessionGeneration != expectedSessGen) {
			rt.mu.Unlock()
			return
		}
		if len(ev.AssociatedURIs) > 0 {
			rt.state.AssociatedURIs = append([]string(nil), ev.AssociatedURIs...)
			for _, u := range ev.AssociatedURIs {
				if strings.HasPrefix(strings.ToLower(u), "tel:") {
					rt.state.MSISDN = strings.TrimPrefix(strings.TrimPrefix(u, "tel:"), "TEL:")
					break
				}
			}
		}
		if strings.TrimSpace(ev.LocalIP) != "" {
			rt.state.TunnelIP = strings.TrimSpace(ev.LocalIP)
		}
		if strings.TrimSpace(ev.PDNFamily) != "" {
			rt.state.PDNFamily = strings.TrimSpace(ev.PDNFamily)
		}
		if ev.SIPCode > 0 {
			rt.state.SIPCode = ev.SIPCode
		}
		if ev.TunnelReady != nil {
			rt.state.TunnelReady = *ev.TunnelReady
			rt.state.StatusCapabilitiesReported = true
		}
		if ev.IMSRegistered != nil {
			rt.state.IMSRegistered = *ev.IMSRegistered
			rt.state.StatusCapabilitiesReported = true
		}
		if ev.VoiceAvailable != nil {
			rt.state.VoiceAvailable = *ev.VoiceAvailable
			rt.state.StatusCapabilitiesReported = true
		}
		if ev.MessagingAvailable != nil {
			rt.state.MessagingAvailable = *ev.MessagingAvailable
			rt.state.StatusCapabilitiesReported = true
		}
		if strings.EqualFold(strings.TrimSpace(ev.Code), "inbound_messaging_failed") {
			rt.state.MessagingAvailable = false
			rt.state.StatusCapabilitiesReported = true
		}
		if strings.EqualFold(strings.TrimSpace(ev.Code), "peer_pcscf_changed") || strings.EqualFold(strings.TrimSpace(ev.Code), "dpd_dead") {
			rt.state.IMSRegistered = false
			rt.state.VoiceAvailable = false
			rt.state.MessagingAvailable = false
			rt.state.StatusCapabilitiesReported = true
		}
		if ev.State == "failed" {
			rt.state.State = "retrying"
			rt.state.Stage = "backoff"
			rt.state.TunnelReady = false
			rt.state.IMSRegistered = false
			rt.state.VoiceAvailable = false
			rt.state.MessagingAvailable = false
			rt.state.StatusCapabilitiesReported = true
			rt.state.Code = ev.Code
			rt.state.Detail = ev.Detail
			if ev.Permanent {
				rt.state.State = "permanent_failed"
				rt.state.Stage = "blocked"
			}
			rt.state.ErrorLayer = classifyLocalVoWiFiFailure("", ev.Code, ev.Detail, ev.SIPCode)
			rt.mu.Unlock()
			m.recordHoldoff(cardICCID, expectedSessGen, ev.RetryAfterMS, ev.Permanent, ev.Code, ev.Detail)
			// Signal serialized teardown + holdoff inside superviseReader rather than
			// spawning an uncoordinated GracefulShutdown goroutine.
			select {
			case rt.restartCh <- localRestartSignal{
				instanceID:   instID,
				retryAfterMS: ev.RetryAfterMS,
				permanent:    ev.Permanent,
				code:         ev.Code,
				detail:       ev.Detail,
			}:
			default:
			}
			m.ws.dispatchLocalFaultAlert(rt.readerName, ev.Code, ev.Detail)
			m.ws.scheduleRender()
			return
		}
		if rt.state.State == "starting" {
			lowState := strings.ToLower(strings.TrimSpace(ev.State))
			lowCode := strings.ToLower(strings.TrimSpace(ev.Code))
			if lowState == "registered" || lowCode == "ready" {
				rt.state.Stage = "ready"
			} else if lowCode == "ims_registering" || strings.Contains(lowState, "ims") || strings.Contains(lowCode, "ims") || strings.Contains(lowCode, "sip") {
				rt.state.Stage = "ims_registering"
			} else if lowCode == "tunnel_up" || rt.state.TunnelIP != "" || strings.Contains(lowCode, "tunnel") || strings.Contains(lowState, "tunnel") {
				rt.state.Stage = "tunnel_up"
			}
			if strings.TrimSpace(ev.Code) != "" {
				rt.state.Code = strings.TrimSpace(ev.Code)
			}
			if strings.TrimSpace(ev.Detail) != "" {
				rt.state.Detail = strings.TrimSpace(ev.Detail)
			}
		}
		rt.mu.Unlock()
		m.ws.scheduleRender()

	case "incoming_call":
		rt.mu.Lock()
		if rt.helperInstance != instID || (expectedSessGen != "" && rt.state.SessionGeneration != expectedSessGen) {
			rt.mu.Unlock()
			return
		}
		inc := incomingCallItem{
			Source:         "local",
			EventKey:       "local:" + rt.readerName + ":" + ev.CallID,
			Mode:           "vowifi",
			LineID:         rt.lineID,
			LineName:       "[本机 VoWiFi] " + rt.readerName,
			ExpectedCardID: rt.state.ICCID,
			CallID:         ev.CallID,
			Caller:         firstNonEmpty(ev.Caller, "未知号码"),
			Actionable:     true,
		}
		rt.state.IncomingCall = &inc
		stSnap := rt.state
		rt.mu.Unlock()
		if vc := m.hostedVoiceCtrl(); vc != nil {
			if hostedLineID, iccid, fence, ok := hostedVoiceFenceForState(stSnap); ok {
				vc.ObserveIncomingRinging(hostedLineID, iccid, fence, ev.CallID, ev.CallID, inc.Caller)
			}
		}
		m.ws.onLocalIncomingCall(inc)

	case "call_ending_unknown":
		// Unconfirmed termination: NEVER treat as confirmed ended, NEVER clear
		// active call or release service call lease; retain cleanup handle & mark uncertain.
		// H2/M2: Terminal call_ended is final for (instID, ev.CallID) — ignore late uncertainty.
		rt.mu.Lock()
		if rt.helperInstance != instID || (expectedSessGen != "" && rt.state.SessionGeneration != expectedSessGen) {
			rt.mu.Unlock()
			return
		}
		if ev.CallID != "" && rt.isCallTerminatedLocked(instID, ev.CallID) {
			rt.mu.Unlock()
			return
		}
		rt.state.EndingUnknown = true
		rt.state.UncertainCallID = ev.CallID
		if rt.state.ActiveCall != nil && (ev.CallID == "" || rt.state.ActiveCall.CallID == ev.CallID) {
			rt.state.ActiveCall.Phase = "ending"
			rt.state.ActiveCall.Message = "挂断未确认 — 请重试挂断或核对通话状态"
		} else if rt.state.ActiveCall == nil && ev.CallID != "" {
			rt.state.ActiveCall = &activeCallSession{
				Source:         "local",
				Mode:           "vowifi",
				LineID:         rt.lineID,
				ExpectedCardID: rt.state.ICCID,
				CallID:         ev.CallID,
				Phase:          "ending",
				Message:        "挂断未确认 — 请重试挂断或核对通话状态",
			}
		}
		stSnap := rt.state
		rt.mu.Unlock()
		if vc := m.hostedVoiceCtrl(); vc != nil {
			if hostedLineID, _, _, ok := hostedVoiceFenceForState(stSnap); ok {
				vc.enterQuarantineIfEndingUnknown(hostedLineID, ev.CallID, true, time.Now().UTC())
			}
		}
		if ops := m.ws.getLocalOps(); ops != nil {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			_, _, _ = ops.UpdateCallLease(ctx, localCallLeaseRequest{
				Action:      "mark_uncertain",
				ReaderName:  rt.readerName,
				OperationID: ev.CallID,
			})
			cancel()
		}

	case "call_ended":
		// Defensive check: if an older/unexpected payload still labels ending_unknown,
		// route it as uncertain rather than confirmed ended.
		if ev.Code == "ending_unknown" || ev.State == "ending_unknown" {
			ev.Kind = "call_ending_unknown"
			m.handleHelperEvent(rt, instID, expectedSessGen, ev)
			return
		}
		rt.mu.Lock()
		if rt.helperInstance != instID || (expectedSessGen != "" && rt.state.SessionGeneration != expectedSessGen) {
			rt.mu.Unlock()
			return
		}
		wasIncoming := rt.state.IncomingCall != nil && rt.state.IncomingCall.CallID == ev.CallID
		var missedCaller string
		if wasIncoming {
			missedCaller = rt.state.IncomingCall.Caller
			rt.state.IncomingCall = nil
		}
		var devToClose desktopmedia.AudioDevice
		var hostedToClose *headlessAudioPump
		var callRec *callhistory.Record
		callCardID := strings.TrimSpace(rt.state.ICCID)
		clearedCallID := strings.TrimSpace(ev.CallID)
		hadLeaseScope := false
		if rt.state.ActiveCall != nil && (ev.CallID == "" || rt.state.ActiveCall.CallID == ev.CallID) {
			if clearedCallID == "" {
				clearedCallID = rt.state.ActiveCall.CallID
			}
			callCardID = firstNonEmpty(rt.state.ActiveCall.ExpectedCardID, callCardID)
			hadLeaseScope = true
			now := time.Now().UTC()
			var ansCopy *time.Time
			if rt.state.ActiveCall.AnsweredAt != nil {
				t := *rt.state.ActiveCall.AnsweredAt
				ansCopy = &t
			}
			rec := callhistory.Record{
				ID:         clearedCallID,
				CallID:     clearedCallID,
				LineID:     rt.lineID,
				Direction:  rt.state.ActiveCall.Direction,
				Peer:       rt.state.ActiveCall.Peer,
				Transport:  "vowifi",
				Status:     firstNonEmpty(ev.Code, "ended"),
				StartedAt:  rt.state.ActiveCall.StartedAt,
				AnsweredAt: ansCopy,
				EndedAt:    &now,
			}
			callRec = &rec
			rt.state.ActiveCall = nil
			devToClose, hostedToClose = rt.detachCallAudioLocked()
		} else if rt.state.UncertainCallID != "" && (ev.CallID == "" || rt.state.UncertainCallID == ev.CallID) {
			if clearedCallID == "" {
				clearedCallID = rt.state.UncertainCallID
			}
			hadLeaseScope = true
			devToClose, hostedToClose = rt.detachCallAudioLocked()
		} else if clearedCallID != "" && rt.inFlightCallIDs != nil && rt.inFlightCallIDs[clearedCallID] {
			hadLeaseScope = true
			devToClose, hostedToClose = rt.detachCallAudioLocked()
		}
		if clearedCallID != "" {
			// H2/M2: Mark (instID, clearedCallID) permanently terminal so a racing
			// returning Dial/Answer RPC can never reinstall this call, and keep
			// PendingLeaseConfirmCallID visible until confirm_ended succeeds!
			rt.markCallTerminatedLocked(instID, clearedCallID)
			if hadLeaseScope {
				rt.state.PendingLeaseConfirmInstID = instID
				rt.state.PendingLeaseConfirmCallID = clearedCallID
			}
		}
		rt.mu.Unlock()

		if callRec != nil {
			_ = m.ws.getLocalJournalsStore().UpsertCallWithCard(*callRec, callCardID)
		}
		closeDetachedCallAudio(devToClose, hostedToClose)
		if vc := m.hostedVoiceCtrl(); vc != nil {
			rt.mu.Lock()
			stSnap := rt.state
			rt.mu.Unlock()
			if hostedLineID, _, _, ok := hostedVoiceFenceForState(stSnap); ok {
				termState := "ended"
				if wasIncoming {
					termState = "missed"
				}
				vc.ObserveCarrierTerminated(hostedLineID, clearedCallID, clearedCallID, termState, ev.Code)
			}
		}
		// H2 + M2: Synchronously confirm terminal call termination in wire order;
		// retain visible retryable state if the service confirmation fails!
		if hadLeaseScope && clearedCallID != "" {
			_ = m.confirmCallLeaseEnded(context.Background(), rt, instID, clearedCallID)
		}

		if wasIncoming && ev.Code != "rejected" {
			now := time.Now().UTC()
			_ = m.ws.getLocalJournalsStore().UpsertCallWithCard(callhistory.Record{
				ID:        ev.CallID,
				CallID:    ev.CallID,
				LineID:    rt.lineID,
				Direction: "in",
				Peer:      missedCaller,
				Transport: "vowifi",
				Status:    "missed",
				StartedAt: now,
				EndedAt:   &now,
			}, callCardID)
			added, attErr := m.ws.getAttentionStore().RecordMissedCall("local", ev.CallID)
			if attErr != nil {
				m.ws.scheduleRender()
			} else if added {
				m.ws.dispatchDesktopNotification(desktopNotifyEvent{
					DedupKey: "local:missed:" + ev.CallID,
					Source:   "local",
					Kind:     "missed_call",
					Title:    "[本机 VoWiFi] 未接来电",
					Body:     fmt.Sprintf("读卡器：%s\n来电号码：%s", rt.readerName, missedCaller),
				})
			}
		}

	case "sms_received":
		obs := ev.ObservedAt
		if obs.IsZero() {
			obs = time.Now().UTC()
		}
		rt.mu.Lock()
		smsICCID := rt.state.ICCID
		smsSessGen := rt.state.SessionGeneration
		smsOwnGen := rt.state.OwnershipGen
		smsRuntimeID := rt.state.HostedRuntimeID
		smsRuntimeGen := rt.state.RuntimeGeneration
		rt.mu.Unlock()
		canonicalICCID, iccidErr := canonicalHostedICCID(smsICCID)
		hostedLineID := ""
		if iccidErr == nil {
			smsICCID = canonicalICCID
			hostedLineID = hostedLineIDPrefix + canonicalICCID
		}
		producerID := firstNonEmpty(smsRuntimeID, "win-local-vowifi")
		if !telephony.IsValidIdentifier(producerID) {
			producerID = "win-local-vowifi"
		}
		evID := hosted.DeriveOriginEventID(producerID, smsICCID, ev.MessageID, ev.Sender, obs, ev.Body)
		outboxDuplicate := false
		if outboxHost, ok := m.ws.(localVoWiFiInboundOutboxHost); ok {
			if outbox := outboxHost.getHostedInboundOutbox(); outbox != nil {
				added, outboxErr := outbox.Enqueue(hostedInboundSMSOutboxEntry{
					OriginEventID:       evID,
					OriginProducerID:    producerID,
					CardID:              smsICCID,
					HostedLineID:        hostedLineID,
					LocalLineID:         rt.lineID,
					ReaderName:          rt.readerName,
					OwnershipGeneration: smsOwnGen,
					SessionGeneration:   smsSessGen,
					RuntimeID:           smsRuntimeID,
					RuntimeGeneration:   smsRuntimeGen,
					MessageID:           ev.MessageID,
					Sender:              ev.Sender,
					Recipient:           ev.Recipient,
					Body:                ev.Body,
					Transport:           "vowifi",
					ObservedAt:          obs,
				})
				if outboxErr != nil {
					m.ws.dispatchLocalFaultAlert(rt.readerName, "inbound_outbox_persist_failed", "本地托管短信待同步队列持久化失败："+outboxErr.Error())
				} else if !added {
					outboxDuplicate = true
				} else {
					m.notifyHostedStateChanged()
				}
			}
		}
		rec := providermessages.Record{
			Event: providermessages.Event{
				SchemaVersion: 1,
				EventID:       evID,
				LineID:        rt.lineID,
				Kind:          providermessages.KindReceived,
				ObservedAt:    obs,
				MessageID:     ev.MessageID,
				Sender:        ev.Sender,
				Recipient:     ev.Recipient,
				Body:          ev.Body,
				State:         "received",
			},
			Transport:         "vowifi",
			ReceivedAt:        obs,
			Source:            "local",
			CardID:            smsICCID,
			SessionGeneration: smsSessGen,
		}
		_ = m.ws.getLocalJournalsStore().UpsertMessage(rec)
		if !outboxDuplicate {
			threadKey := conversationThreadKey("local", rt.lineID, smsICCID, "vowifi", firstNonEmpty(ev.Sender, "unknown"))
			added, attErr := m.ws.getAttentionStore().RecordIncomingSMS("local", rec.EventID, threadKey)
			if attErr == nil && added {
				if comms := m.ws.getComms(); comms != nil {
					comms.notifyIncomingSMS(rec)
				}
				m.ws.dispatchDesktopNotification(desktopNotifyEvent{
					DedupKey: "local:sms:" + rec.EventID,
					Source:   "local",
					Kind:     "incoming_sms",
					Title:    "[本机 VoWiFi] 新短信 · " + firstNonEmpty(ev.Sender, rt.readerName),
					Body:     ev.Body,
				})
			}
		}

	case "sms_delivery":
		_ = m.ws.getLocalJournalsStore().UpdateMessageDelivery(ev.MessageID, ev.State, ev.Detail)
	}
	m.ws.scheduleRender()
}

// openCallAudio binds the appropriate audio path for a local VoWiFi call:
//   - callAudioModeRemoteCore binds a headless telephony.AudioEndpoint (ZERO
//     WASAPI open, NEVER falls back to WASAPI, non-blocking 100ms drop-oldest
//     downlink queue, call-epoch fenced).
//   - callAudioModeLocalUser opens local WASAPI duplex audio and keeps muted
//     zero-filled 320B PCM frames flowing continuously as valid liveness.
func (m *localVoWiFiManager) openCallAudio(rt *localVoWiFiRuntime, mode hostedCallAudioMode, headlessEndpoint telephony.AudioEndpoint) (desktopmedia.AudioDevice, *headlessAudioPump, error) {
	if mode == callAudioModeRemoteCore {
		if headlessEndpoint == nil {
			return nil, nil, errHostedAudioEndpointRequired
		}
		epoch := rt.audioCallEpoch.Add(1)
		rt.txFrames.Store(0)
		rt.rxFrames.Store(0)
		pump, err := newHeadlessAudioPump(rt.ctx, headlessEndpoint, epoch, func(frame []byte) error {
			rt.mu.Lock()
			hp := rt.helper
			rt.mu.Unlock()
			if hp == nil {
				return errors.New("helper unavailable")
			}
			return hp.sendPCM(frame)
		}, func() {
			rt.txFrames.Add(1)
		}, nil)
		if err != nil {
			return nil, nil, err
		}
		rt.mu.Lock()
		rt.callAudioMode = callAudioModeRemoteCore
		rt.audioDev = nil
		rt.playoutRing = nil
		rt.rechunker = nil
		rt.hostedAudio = pump
		rt.mu.Unlock()
		return nil, pump, nil
	}

	comms := m.ws.getComms()
	if comms == nil {
		return nil, nil, errors.New("本机音频设备不可用")
	}
	factory := comms.getAudioFactory()
	if factory == nil {
		return nil, nil, errors.New("本机音频设备不可用")
	}
	comms.mu.Lock()
	playID := comms.selectedPlayback
	capID := comms.selectedCapture
	comms.mu.Unlock()
	dev, err := factory.OpenDuplex(playID, capID)
	if err != nil {
		return nil, nil, err
	}
	rt.audioCallEpoch.Add(1)
	rt.txFrames.Store(0)
	rt.rxFrames.Store(0)
	playout := desktopmedia.NewRingBuffer(0)
	rechunk := desktopmedia.NewRechunker()
	rt.mu.Lock()
	rt.callAudioMode = callAudioModeLocalUser
	rt.hostedAudio = nil
	rt.playoutRing = playout
	rt.rechunker = rechunk
	rt.mu.Unlock()
	zeroFrame := make([]byte, telephony.FrameBytes8kHz)
	if err := dev.Start(func(pcm []byte) {
		rechunk.Push(pcm, func(frame []byte) {
			rt.mu.Lock()
			hp := rt.helper
			rt.mu.Unlock()
			if hp == nil {
				return
			}
			rt.txFrames.Add(1)
			if rt.audioMuted.Load() {
				_ = hp.sendPCM(zeroFrame)
				return
			}
			_ = hp.sendPCM(frame)
		})
	}, func(out []byte) int {
		return playout.Read(out)
	}); err != nil {
		_ = dev.Close()
		return nil, nil, err
	}
	return dev, nil, nil
}

func (m *localVoWiFiManager) openLocalAudio(rt *localVoWiFiRuntime) (desktopmedia.AudioDevice, error) {
	dev, _, err := m.openCallAudio(rt, callAudioModeLocalUser, nil)
	return dev, err
}

func (m *localVoWiFiManager) Dial(ctx context.Context, lineID, rawCallee string) error {
	return m.DialWithExpected(ctx, lineID, "", "", rawCallee)
}

func (m *localVoWiFiManager) DialWithExpected(ctx context.Context, lineID, expectedICCID, expectedSessionGen, rawCallee string) error {
	callee, err := normalizeDialTarget(rawCallee)
	if err != nil {
		return err
	}
	rt := m.runtimeByLineID(lineID)
	if rt == nil {
		return errors.New("未找到所选本机 VoWiFi 线路")
	}
	ops := m.ws.getLocalOps()
	if ops == nil {
		return errors.New("本机管理通道不可用，拒绝无租约拨号")
	}

	rt.mu.Lock()
	if rt.teardownReservations > 0 {
		rt.mu.Unlock()
		return errors.New("本机 VoWiFi 正在停止或重置，已拒绝发起呼叫")
	}
	hp := rt.helper
	instID := rt.helperInstance
	if hp == nil || instID == 0 || hp.instanceID != instID || rt.state.State != "registered" {
		rt.mu.Unlock()
		return errors.New("本机 VoWiFi 尚未注册就绪")
	}
	if strings.TrimSpace(expectedICCID) != "" && rt.state.ICCID != strings.TrimSpace(expectedICCID) {
		rt.mu.Unlock()
		return errors.New("所选本机 SIM 卡身份已变更，请重新选择线路后再拨号")
	}
	if strings.TrimSpace(expectedSessionGen) != "" && rt.state.SessionGeneration != strings.TrimSpace(expectedSessionGen) {
		rt.mu.Unlock()
		return errors.New("所选本机 SIM 会话代次已变更，请重新选择线路后再拨号")
	}
	if rt.inFlightCallAdmissions > 0 || rt.state.ActiveCall != nil || rt.state.EndingUnknown || rt.state.UncertainCallID != "" || rt.state.PendingLeaseConfirmCallID != "" {
		rt.mu.Unlock()
		return errors.New("当前已有本机通话或上一通挂断尚未确认")
	}
	callID := newDesktopOpID("local-call")
	iccid := rt.state.ICCID
	sessGen := rt.state.SessionGeneration
	ownGen := fmt.Sprintf("%d", rt.state.OwnershipGen)
	rt.inFlightCallAdmissions++
	if rt.inFlightCallIDs == nil {
		rt.inFlightCallIDs = make(map[string]bool)
	}
	rt.inFlightCallIDs[callID] = true
	rt.mu.Unlock()
	defer func() {
		rt.mu.Lock()
		if rt.inFlightCallAdmissions > 0 {
			rt.inFlightCallAdmissions--
		}
		delete(rt.inFlightCallIDs, callID)
		nowIdle := rt.inFlightCallAdmissions == 0 && rt.inFlightSMSAdmissions == 0
		rt.mu.Unlock()
		if nowIdle {
			m.notifyCallLeaseCleared(rt.readerName)
		}
	}()

	// 1. Mandatory service-side call lease reservation BEFORE any paid INVITE (B5).
	if _, ok, leaseErr := ops.UpdateCallLease(ctx, localCallLeaseRequest{
		Action:              "acquire",
		ReaderName:          rt.readerName,
		ICCID:               iccid,
		SessionGeneration:   sessGen,
		OwnershipGeneration: ownGen,
		OperationID:         callID,
	}); leaseErr != nil || !ok {
		return fmt.Errorf("无法获取本机通话租约：%v", leaseErr)
	}

	// 2. Persist paid-dial intent in DPAPI journal BEFORE helper dispatch so a
	// crash or lost stdio response never erases the call record.
	now := time.Now().UTC()
	if journalErr := m.ws.getLocalJournalsStore().UpsertCallWithCard(callhistory.Record{
		ID:        callID,
		CallID:    callID,
		LineID:    rt.lineID,
		Direction: "out",
		Peer:      callee,
		Transport: "vowifi",
		Status:    "dialing_intent",
		StartedAt: now,
	}, iccid); journalErr != nil {
		_, _, _ = ops.UpdateCallLease(context.Background(), localCallLeaseRequest{Action: "release", ReaderName: rt.readerName, OperationID: callID})
		return fmt.Errorf("持久化本机拨号意图失败（已拒绝发起呼叫）：%w", journalErr)
	}

	dev, audioErr := m.openLocalAudio(rt)
	if audioErr != nil {
		relCtx, relCancel := context.WithTimeout(context.Background(), 5*time.Second)
		_, _, relErr := ops.UpdateCallLease(relCtx, localCallLeaseRequest{Action: "release", ReaderName: rt.readerName, OperationID: callID})
		relCancel()
		endTime := time.Now().UTC()
		_ = m.ws.getLocalJournalsStore().UpsertCallWithCard(callhistory.Record{
			ID:        callID,
			CallID:    callID,
			LineID:    rt.lineID,
			Direction: "out",
			Peer:      callee,
			Transport: "vowifi",
			Status:    "failed",
			StartedAt: now,
			EndedAt:   &endTime,
		}, iccid)
		if relErr != nil {
			return fmt.Errorf("打开本机音频失败（%w）且释放租约失败：%v", audioErr, relErr)
		}
		return fmt.Errorf("打开本机音频失败：%w", audioErr)
	}

	rt.mu.Lock()
	if rt.isCallTerminatedLocked(instID, callID) {
		rt.mu.Unlock()
		_ = dev.Close()
		_ = m.confirmCallLeaseEnded(context.Background(), rt, instID, callID)
		return errors.New("呼叫尚未发出前已被终止")
	}
	rt.audioDev = dev
	rt.state.ActiveCall = &activeCallSession{
		Source:         "local",
		Mode:           "vowifi",
		LineID:         rt.lineID,
		ExpectedCardID: iccid,
		CallID:         callID,
		Direction:      "out",
		Peer:           callee,
		Phase:          "signalling",
		StartedAt:      now,
		Message:        "正在通过本机 VoWiFi 发起呼叫…",
	}
	rt.mu.Unlock()
	m.ws.scheduleRender()

	resp, rpcErr := hp.callRPC(ctx, "dial", map[string]any{"call_id": callID, "callee": callee})
	var dRes helperDialResult
	if len(resp.Result) > 0 {
		_ = json.Unmarshal(resp.Result, &dRes)
	}
	// H2/M2: If a terminal call_ended event already ran for (instID, callID)
	// while the dial RPC was returning, terminal state is final — never
	// reinstall ActiveCall or EndingUnknown over it.
	rt.mu.Lock()
	alreadyTerminated := rt.isCallTerminatedLocked(instID, callID)
	if alreadyTerminated {
		if rt.audioDev == dev {
			rt.audioDev = nil
		}
		if rt.state.ActiveCall != nil && rt.state.ActiveCall.CallID == callID {
			rt.state.ActiveCall = nil
		}
	}
	rt.mu.Unlock()
	if alreadyTerminated {
		_ = dev.Close()
		m.ws.scheduleRender()
		if rpcErr != nil {
			return rpcErr
		}
		if !resp.OK {
			return errors.New(firstNonEmpty(resp.Error, dRes.Reason, "本机呼叫已被对端终止"))
		}
		return nil
	}

	if rpcErr != nil || !resp.OK {
		_ = dev.Close()
		// Only release the paid call lease on an explicit, non-uncertain helper
		// precheck failure or confirmed SIP rejection. Any lost RPC response,
		// empty outcome, or dispatched_uncertain MUST retain the lease!
		confirmedNotEstablished := rpcErr == nil && !dRes.EndingUnknown &&
			(dRes.Outcome == "local_precheck_failed" || dRes.Outcome == "rejected")

		rt.mu.Lock()
		if rt.isCallTerminatedLocked(instID, callID) {
			if rt.audioDev == dev {
				rt.audioDev = nil
			}
			if rt.state.ActiveCall != nil && rt.state.ActiveCall.CallID == callID {
				rt.state.ActiveCall = nil
			}
			rt.mu.Unlock()
			m.ws.scheduleRender()
			return errors.New(firstNonEmpty(resp.Error, dRes.Reason, "本机呼叫已被对端终止"))
		}
		rt.audioDev = nil
		if confirmedNotEstablished {
			rt.state.ActiveCall = nil
			rt.mu.Unlock()
			endTime := time.Now().UTC()
			_ = m.ws.getLocalJournalsStore().UpsertCallWithCard(callhistory.Record{
				ID:        callID,
				CallID:    callID,
				LineID:    rt.lineID,
				Direction: "out",
				Peer:      callee,
				Transport: "vowifi",
				Status:    "failed",
				StartedAt: now,
				EndedAt:   &endTime,
			}, iccid)
			relCtx, relCancel := context.WithTimeout(context.Background(), 5*time.Second)
			_, _, _ = ops.UpdateCallLease(relCtx, localCallLeaseRequest{Action: "release", ReaderName: rt.readerName, OperationID: callID})
			relCancel()
		} else {
			rt.state.EndingUnknown = true
			rt.state.UncertainCallID = callID
			if rt.state.ActiveCall != nil && rt.state.ActiveCall.CallID == callID {
				rt.state.ActiveCall.Phase = "start_unknown"
				rt.state.ActiveCall.Message = "呼出状态不确定（已保留租约防止重复扣费）— 请核对或挂断"
			}
			rt.mu.Unlock()
			_ = m.ws.getLocalJournalsStore().UpsertCallWithCard(callhistory.Record{
				ID:        callID,
				CallID:    callID,
				LineID:    rt.lineID,
				Direction: "out",
				Peer:      callee,
				Transport: "vowifi",
				Status:    "start_unknown",
				StartedAt: now,
			}, iccid)
			uncCtx, uncCancel := context.WithTimeout(context.Background(), 5*time.Second)
			_, _, _ = ops.UpdateCallLease(uncCtx, localCallLeaseRequest{Action: "mark_uncertain", ReaderName: rt.readerName, OperationID: callID})
			uncCancel()
		}
		m.ws.scheduleRender()
		if rpcErr != nil {
			return fmt.Errorf("本机呼出 RPC 响应丢失或中断（已标记不确定并保留租约）：%w", rpcErr)
		}
		return errors.New(firstNonEmpty(resp.Error, dRes.Reason, "本机呼出失败"))
	}

	rt.mu.Lock()
	var dialAnsweredAt *time.Time
	if !rt.isCallTerminatedLocked(instID, callID) && rt.state.ActiveCall != nil && rt.state.ActiveCall.CallID == callID {
		ansAt := time.Now().UTC()
		dialAnsweredAt = &ansAt
		rt.state.ActiveCall.Phase = "active"
		rt.state.ActiveCall.AdmissionOK = true
		rt.state.ActiveCall.StartedAt = ansAt
		rt.state.ActiveCall.AnsweredAt = &ansAt
		rt.state.ActiveCall.Message = "本机 VoWiFi 通话中"
	} else if rt.isCallTerminatedLocked(instID, callID) {
		if rt.audioDev == dev {
			rt.audioDev = nil
		}
		if rt.state.ActiveCall != nil && rt.state.ActiveCall.CallID == callID {
			rt.state.ActiveCall = nil
		}
		rt.mu.Unlock()
		_ = dev.Close()
		m.ws.scheduleRender()
		return nil
	}
	rt.mu.Unlock()
	if dialAnsweredAt != nil {
		_ = m.ws.getLocalJournalsStore().UpsertCallWithCard(callhistory.Record{
			ID:         callID,
			CallID:     callID,
			LineID:     rt.lineID,
			Direction:  "out",
			Peer:       callee,
			Transport:  "vowifi",
			Status:     "answered",
			StartedAt:  now,
			AnsweredAt: dialAnsweredAt,
		}, iccid)
	}
	m.ws.scheduleRender()
	return nil
}

func (m *localVoWiFiManager) Answer(ctx context.Context, incoming incomingCallItem) error {
	rt := m.runtimeByLineID(incoming.LineID)
	if rt == nil {
		return errors.New("未找到本机 VoWiFi 线路")
	}
	ops := m.ws.getLocalOps()
	if ops == nil {
		return errors.New("本机管理通道不可用，拒绝无租约接听")
	}
	callID := strings.TrimSpace(incoming.CallID)
	rt.mu.Lock()
	if rt.teardownReservations > 0 {
		rt.mu.Unlock()
		return errors.New("本机 VoWiFi 正在停止或重置，已拒绝接听")
	}
	hp := rt.helper
	instID := rt.helperInstance
	if hp == nil || instID == 0 || hp.instanceID != instID {
		rt.mu.Unlock()
		return errors.New("本机 VoWiFi 引擎未运行")
	}
	if rt.isCallTerminatedLocked(instID, callID) {
		rt.mu.Unlock()
		return errors.New("该来电已被对端挂断，无法接听")
	}
	if rt.inFlightCallAdmissions > 0 || rt.state.ActiveCall != nil || rt.state.EndingUnknown || rt.state.UncertainCallID != "" || rt.state.PendingLeaseConfirmCallID != "" {
		rt.mu.Unlock()
		return errors.New("当前已有本机通话或上一通挂断尚未确认")
	}
	iccid := rt.state.ICCID
	sessGen := rt.state.SessionGeneration
	ownGen := fmt.Sprintf("%d", rt.state.OwnershipGen)
	stSnap := rt.state
	rt.inFlightCallAdmissions++
	if rt.inFlightCallIDs == nil {
		rt.inFlightCallIDs = make(map[string]bool)
	}
	if callID != "" {
		rt.inFlightCallIDs[callID] = true
	}
	rt.mu.Unlock()
	if vc := m.hostedVoiceCtrl(); vc != nil && callID != "" {
		if hostedLineID, canonICCID, fence, ok := hostedVoiceFenceForState(stSnap); ok {
			if won, code := vc.TryClaimLocalIncoming(hostedLineID, canonICCID, fence, callID, callID); !won {
				rt.mu.Lock()
				if rt.inFlightCallAdmissions > 0 {
					rt.inFlightCallAdmissions--
				}
				delete(rt.inFlightCallIDs, callID)
				rt.mu.Unlock()
				if code == telephony.AnswerOutcomeAnsweredElsewhere {
					return errors.New("该来电已在远程设备接听 (answered_elsewhere)")
				}
				return errors.New("该来电当前不可接听")
			}
		}
	}
	defer func() {
		rt.mu.Lock()
		if rt.inFlightCallAdmissions > 0 {
			rt.inFlightCallAdmissions--
		}
		if callID != "" {
			delete(rt.inFlightCallIDs, callID)
		}
		nowIdle := rt.inFlightCallAdmissions == 0 && rt.inFlightSMSAdmissions == 0
		rt.mu.Unlock()
		if nowIdle {
			m.notifyCallLeaseCleared(rt.readerName)
		}
	}()

	// Mandatory lease acquisition before answering (B5).
	if _, ok, leaseErr := ops.UpdateCallLease(ctx, localCallLeaseRequest{
		Action:              "acquire",
		ReaderName:          rt.readerName,
		ICCID:               iccid,
		SessionGeneration:   sessGen,
		OwnershipGeneration: ownGen,
		OperationID:         callID,
	}); leaseErr != nil || !ok {
		return fmt.Errorf("无法获取本机接听租约：%v", leaseErr)
	}

	// If remote BYE terminated this call while acquiring the lease, confirm
	// lease termination immediately and abort before audio/RPC (H2/M2).
	rt.mu.Lock()
	terminatedBeforeRPC := rt.isCallTerminatedLocked(instID, callID)
	rt.mu.Unlock()
	if terminatedBeforeRPC {
		_ = m.confirmCallLeaseEnded(context.Background(), rt, instID, callID)
		return errors.New("该来电在接听前已被对端挂断")
	}

	now := time.Now().UTC()
	if journalErr := m.ws.getLocalJournalsStore().UpsertCallWithCard(callhistory.Record{
		ID:        callID,
		CallID:    callID,
		LineID:    rt.lineID,
		Direction: "in",
		Peer:      incoming.Caller,
		Transport: "vowifi",
		Status:    "answering_intent",
		StartedAt: now,
	}, iccid); journalErr != nil {
		_, _, _ = ops.UpdateCallLease(context.Background(), localCallLeaseRequest{Action: "release", ReaderName: rt.readerName, OperationID: callID})
		return fmt.Errorf("持久化本机接听意图失败：%w", journalErr)
	}

	dev, err := m.openLocalAudio(rt)
	if err != nil {
		relCtx, relCancel := context.WithTimeout(context.Background(), 5*time.Second)
		_, _, relErr := ops.UpdateCallLease(relCtx, localCallLeaseRequest{Action: "release", ReaderName: rt.readerName, OperationID: callID})
		relCancel()
		if relErr != nil {
			rt.mu.Lock()
			rt.markCallTerminatedLocked(instID, callID)
			rt.state.EndingUnknown = true
			rt.state.UncertainCallID = callID
			rt.state.PendingLeaseConfirmInstID = instID
			rt.state.PendingLeaseConfirmCallID = callID
			rt.state.PendingLeaseConfirmErr = relErr.Error()
			rt.mu.Unlock()
			m.ws.scheduleRender()
			return fmt.Errorf("打开本机音频失败（%w）且释放租约失败：%v", err, relErr)
		}
		return fmt.Errorf("打开本机音频失败：%w", err)
	}

	rt.mu.Lock()
	if rt.isCallTerminatedLocked(instID, callID) {
		rt.mu.Unlock()
		_ = dev.Close()
		_ = m.confirmCallLeaseEnded(context.Background(), rt, instID, callID)
		return errors.New("该来电在打开音频时已被对端挂断")
	}
	rt.audioDev = dev
	rt.mu.Unlock()

	resp, rpcErr := hp.callRPC(ctx, "answer", map[string]any{"call_id": callID})
	var aRes helperAnswerResult
	if len(resp.Result) > 0 {
		_ = json.Unmarshal(resp.Result, &aRes)
	}

	// H2/M2: Terminal call_ended is final for (instID, callID). If remote BYE
	// already ran while answer RPC was returning, do NOT reinstall ActiveCall
	// or EndingUnknown over the terminal transition!
	rt.mu.Lock()
	alreadyTerminated := rt.isCallTerminatedLocked(instID, callID)
	if alreadyTerminated {
		if rt.audioDev == dev {
			rt.audioDev = nil
		}
		if rt.state.IncomingCall != nil && rt.state.IncomingCall.CallID == callID {
			rt.state.IncomingCall = nil
		}
		if rt.state.ActiveCall != nil && rt.state.ActiveCall.CallID == callID {
			rt.state.ActiveCall = nil
		}
	}
	rt.mu.Unlock()
	if alreadyTerminated {
		_ = dev.Close()
		m.ws.scheduleRender()
		if rpcErr != nil {
			return rpcErr
		}
		if !resp.OK {
			return errors.New(firstNonEmpty(resp.Error, aRes.Reason, "来电已在接听返回前结束"))
		}
		return nil
	}

	if rpcErr != nil || !resp.OK {
		_ = dev.Close()
		// B6: Release the paid-call lease ONLY on an explicit, typed confirmed
		// pre-answer failure or confirmed post-attach termination. Any
		// ending_unknown, unknown outcome, or lost RPC MUST retain the lease!
		confirmedNotEstablished := rpcErr == nil && !aRes.EndingUnknown &&
			(aRes.Outcome == "pre_answer_failed" || aRes.Outcome == "ended_after_attach_failure")

		if !confirmedNotEstablished {
			rt.mu.Lock()
			if rt.isCallTerminatedLocked(instID, callID) {
				if rt.audioDev == dev {
					rt.audioDev = nil
				}
				rt.mu.Unlock()
				m.ws.scheduleRender()
				return errors.New(firstNonEmpty(resp.Error, aRes.Reason, "来电已被对端终止"))
			}
			if rt.audioDev == dev {
				rt.audioDev = nil
			}
			rt.state.IncomingCall = nil
			rt.state.EndingUnknown = true
			rt.state.UncertainCallID = callID
			phase := "start_unknown"
			msg := "接听状态不确定（已保留租约）— 请核对或挂断"
			if aRes.Outcome == "ending_unknown" || aRes.EndingUnknown {
				phase = "ending"
				msg = "接听后清理未确认（已保留租约）— 请重试挂断或核对通话状态"
			}
			rt.state.ActiveCall = &activeCallSession{
				Source:         "local",
				Mode:           "vowifi",
				LineID:         rt.lineID,
				ExpectedCardID: iccid,
				CallID:         callID,
				Direction:      "in",
				Peer:           incoming.Caller,
				Phase:          phase,
				StartedAt:      now,
				Message:        msg,
			}
			rt.mu.Unlock()
			_ = m.ws.getLocalJournalsStore().UpsertCallWithCard(callhistory.Record{
				ID:        callID,
				CallID:    callID,
				LineID:    rt.lineID,
				Direction: "in",
				Peer:      incoming.Caller,
				Transport: "vowifi",
				Status:    phase,
				StartedAt: now,
			}, iccid)
			uncCtx, uncCancel := context.WithTimeout(context.Background(), 5*time.Second)
			_, _, _ = ops.UpdateCallLease(uncCtx, localCallLeaseRequest{Action: "mark_uncertain", ReaderName: rt.readerName, OperationID: callID})
			uncCancel()
			m.ws.scheduleRender()
			if rpcErr != nil {
				return fmt.Errorf("本机接听 RPC 响应丢失或中断（已保留租约）：%w", rpcErr)
			}
			return fmt.Errorf("本机接听结果未确认（已保留租约）：%s", firstNonEmpty(resp.Error, aRes.Reason, aRes.Outcome, "ending_unknown"))
		}
		// Explicit confirmed pre-answer failure or confirmed cleanup termination: release lease.
		rt.mu.Lock()
		if rt.audioDev == dev {
			rt.audioDev = nil
		}
		rt.mu.Unlock()
		endTime := time.Now().UTC()
		_ = m.ws.getLocalJournalsStore().UpsertCallWithCard(callhistory.Record{
			ID:        callID,
			CallID:    callID,
			LineID:    rt.lineID,
			Direction: "in",
			Peer:      incoming.Caller,
			Transport: "vowifi",
			Status:    "failed",
			StartedAt: now,
			EndedAt:   &endTime,
		}, iccid)
		relCtx, relCancel := context.WithTimeout(context.Background(), 5*time.Second)
		_, _, relErr := ops.UpdateCallLease(relCtx, localCallLeaseRequest{Action: "release", ReaderName: rt.readerName, OperationID: callID})
		relCancel()
		if relErr != nil {
			return fmt.Errorf("接听失败（%s）且释放租约失败：%v", firstNonEmpty(resp.Error, aRes.Reason, "answer_rejected"), relErr)
		}
		return errors.New(firstNonEmpty(resp.Error, aRes.Reason, "接听失败"))
	}

	rt.mu.Lock()
	if rt.isCallTerminatedLocked(instID, callID) {
		if rt.audioDev == dev {
			rt.audioDev = nil
		}
		if rt.state.IncomingCall != nil && rt.state.IncomingCall.CallID == callID {
			rt.state.IncomingCall = nil
		}
		if rt.state.ActiveCall != nil && rt.state.ActiveCall.CallID == callID {
			rt.state.ActiveCall = nil
		}
		rt.mu.Unlock()
		_ = dev.Close()
		m.ws.scheduleRender()
		return nil
	}
	rt.audioDev = dev
	rt.state.IncomingCall = nil
	ansAt := time.Now().UTC()
	rt.state.ActiveCall = &activeCallSession{
		Source:         "local",
		Mode:           "vowifi",
		LineID:         rt.lineID,
		ExpectedCardID: iccid,
		CallID:         callID,
		Direction:      "in",
		Peer:           incoming.Caller,
		Phase:          "active",
		AdmissionOK:    true,
		StartedAt:      ansAt,
		AnsweredAt:     &ansAt,
		Message:        "本机 VoWiFi 通话中",
	}
	rt.mu.Unlock()
	_ = m.ws.getLocalJournalsStore().UpsertCallWithCard(callhistory.Record{
		ID:         callID,
		CallID:     callID,
		LineID:     rt.lineID,
		Direction:  "in",
		Peer:       incoming.Caller,
		Transport:  "vowifi",
		Status:     "answered",
		StartedAt:  now,
		AnsweredAt: &ansAt,
	}, iccid)
	m.ws.scheduleRender()
	return nil
}

func (m *localVoWiFiManager) Reject(ctx context.Context, incoming incomingCallItem) error {
	rt := m.runtimeByLineID(incoming.LineID)
	if rt == nil {
		return errors.New("未找到本机 VoWiFi 线路")
	}
	rt.mu.Lock()
	hp := rt.helper
	if rt.state.IncomingCall != nil && incoming.CallID != "" && rt.state.IncomingCall.CallID != incoming.CallID {
		rt.mu.Unlock()
		return errors.New("来电标识已变更，拒绝误操作")
	}
	rt.state.IncomingCall = nil
	rt.mu.Unlock()
	m.ws.scheduleRender()
	if hp == nil {
		return nil
	}
	resp, err := hp.callRPC(ctx, "reject", map[string]any{"call_id": incoming.CallID})
	if err != nil {
		return err
	}
	if !resp.OK {
		return errors.New(firstNonEmpty(resp.Error, "拒接失败"))
	}
	return nil
}

func (m *localVoWiFiManager) Hangup(ctx context.Context, lineID, expectedCallID string) error {
	rt := m.runtimeByLineID(lineID)
	if rt == nil {
		return errors.New("未找到本机通话")
	}
	expectedCallID = strings.TrimSpace(expectedCallID)
	rt.mu.Lock()
	hp := rt.helper
	callID := ""
	if rt.state.ActiveCall != nil {
		callID = rt.state.ActiveCall.CallID
	} else if rt.state.UncertainCallID != "" {
		callID = rt.state.UncertainCallID
	}
	if expectedCallID != "" && callID != "" && expectedCallID != callID {
		rt.mu.Unlock()
		return errors.New("本机通话标识与当前活动通话不一致")
	}
	if callID == "" {
		callID = expectedCallID
	}
	rt.mu.Unlock()
	if hp == nil {
		return errors.New("本机 VoWiFi 引擎未运行")
	}
	resp, err := hp.callRPC(ctx, "hangup", map[string]any{"call_id": callID})
	if err != nil || !resp.OK {
		rt.mu.Lock()
		// H2/M2: If terminal call_ended already ran for (hp.instanceID, callID)
		// while hangup RPC was in flight, do NOT mark uncertain over terminal state!
		if callID != "" && rt.isCallTerminatedLocked(hp.instanceID, callID) {
			rt.mu.Unlock()
			m.ws.scheduleRender()
			return nil
		}
		rt.state.EndingUnknown = true
		if callID != "" {
			rt.state.UncertainCallID = callID
		}
		if rt.state.ActiveCall != nil && (callID == "" || rt.state.ActiveCall.CallID == callID) {
			rt.state.ActiveCall.Phase = "ending"
			rt.state.ActiveCall.Message = "挂断未确认 — 请重试挂断或核对通话状态"
		}
		rt.mu.Unlock()
		if ops := m.ws.getLocalOps(); ops != nil {
			uncCtx, uncCancel := context.WithTimeout(context.Background(), 5*time.Second)
			_, _, _ = ops.UpdateCallLease(uncCtx, localCallLeaseRequest{Action: "mark_uncertain", ReaderName: rt.readerName, OperationID: callID})
			uncCancel()
		}
		m.ws.scheduleRender()
		if err != nil {
			return err
		}
		return errors.New(firstNonEmpty(resp.Error, "挂断未确认"))
	}
	rt.mu.Lock()
	// H2/M2: If a late successful hangup RPC completes for an already-terminal
	// call (or superseded helper instance / different active call B), leave
	// current call state, audio device, journal, and lease completely untouched!
	if rt.helperInstance != hp.instanceID ||
		(callID != "" && rt.isCallTerminatedLocked(hp.instanceID, callID)) ||
		(callID != "" && rt.state.ActiveCall != nil && rt.state.ActiveCall.CallID != callID) {
		rt.mu.Unlock()
		m.ws.scheduleRender()
		return nil
	}
	dev, hosted := rt.detachCallAudioLocked()
	if rt.state.ActiveCall != nil {
		now := time.Now().UTC()
		var ansCopy *time.Time
		if rt.state.ActiveCall.AnsweredAt != nil {
			t := *rt.state.ActiveCall.AnsweredAt
			ansCopy = &t
		}
		cardID := firstNonEmpty(rt.state.ActiveCall.ExpectedCardID, rt.state.ICCID)
		_ = m.ws.getLocalJournalsStore().UpsertCallWithCard(callhistory.Record{
			ID:         rt.state.ActiveCall.CallID,
			CallID:     rt.state.ActiveCall.CallID,
			LineID:     rt.lineID,
			Direction:  rt.state.ActiveCall.Direction,
			Peer:       rt.state.ActiveCall.Peer,
			Transport:  "vowifi",
			Status:     "ended",
			StartedAt:  rt.state.ActiveCall.StartedAt,
			AnsweredAt: ansCopy,
			EndedAt:    &now,
		}, cardID)
	}
	rt.state.ActiveCall = nil
	if callID != "" {
		rt.markCallTerminatedLocked(hp.instanceID, callID)
		rt.state.PendingLeaseConfirmInstID = hp.instanceID
		rt.state.PendingLeaseConfirmCallID = callID
	}
	rt.mu.Unlock()
	closeDetachedCallAudio(dev, hosted)
	if relErr := m.confirmCallLeaseEnded(context.Background(), rt, hp.instanceID, callID); relErr != nil {
		return fmt.Errorf("通话已挂断但核销本机租约失败（可点击重试确认）：%w", relErr)
	}
	m.ws.scheduleRender()
	return nil
}

func (m *localVoWiFiManager) SetMuted(lineID, expectedCallID string, muted bool) error {
	rt := m.runtimeByLineID(lineID)
	if rt == nil {
		return errors.New("未找到本机通话")
	}
	expectedCallID = strings.TrimSpace(expectedCallID)
	rt.mu.Lock()
	if rt.state.ActiveCall == nil || (expectedCallID != "" && rt.state.ActiveCall.CallID != expectedCallID) {
		rt.mu.Unlock()
		return errors.New("本机通话标识不匹配，无法切换静音")
	}
	rt.mu.Unlock()
	rt.audioMuted.Store(muted)
	return nil
}

func (m *localVoWiFiManager) SendDTMF(ctx context.Context, lineID, expectedCallID, signal string) error {
	rt := m.runtimeByLineID(lineID)
	if rt == nil {
		return errors.New("未找到本机通话")
	}
	expectedCallID = strings.TrimSpace(expectedCallID)
	rt.mu.Lock()
	hp := rt.helper
	callID := ""
	if rt.state.ActiveCall != nil {
		callID = rt.state.ActiveCall.CallID
	}
	rt.mu.Unlock()
	if hp == nil || callID == "" {
		return errors.New("当前无进行中的本机通话")
	}
	if expectedCallID != "" && callID != expectedCallID {
		return errors.New("本机通话标识不匹配，拒绝发送 DTMF")
	}
	resp, err := hp.callRPC(ctx, "dtmf", map[string]any{"call_id": callID, "signal": signal, "duration_ms": 160})
	if err != nil {
		return err
	}
	if !resp.OK {
		return errors.New(firstNonEmpty(resp.Error, "DTMF 发送失败"))
	}
	return nil
}

func (m *localVoWiFiManager) SendSMS(ctx context.Context, lineID, rawRecipient, body string) error {
	return m.SendSMSWithConfirmedPrior(ctx, lineID, "", "", rawRecipient, body, "", "")
}

func (m *localVoWiFiManager) SendSMSWithOptions(ctx context.Context, lineID, expectedICCID, expectedSessionGen, rawRecipient, body, confirmedPriorOpID string) error {
	return m.SendSMSWithConfirmedPrior(ctx, lineID, expectedICCID, expectedSessionGen, rawRecipient, body, "", confirmedPriorOpID)
}

// HostedRuntimeInputs projects all locally active VoWiFi runtimes that have a
// canonical decimal ICCID into clientcore/hosted.LocalRuntimeInput entries.
// Local readers without a validated canonical ICCID are never published.
func (m *localVoWiFiManager) HostedRuntimeInputs(hostLabel string) []hosted.LocalRuntimeInput {
	if m == nil {
		return nil
	}
	m.mu.Lock()
	runtimes := make([]*localVoWiFiRuntime, 0, len(m.sessions))
	for _, rt := range m.sessions {
		if rt != nil {
			runtimes = append(runtimes, rt)
		}
	}
	m.mu.Unlock()

	out := make([]hosted.LocalRuntimeInput, 0, len(runtimes))
	for _, rt := range runtimes {
		rt.mu.Lock()
		st := rt.state
		rt.mu.Unlock()
		cardID, err := canonicalHostedICCID(st.ICCID)
		if err != nil {
			continue
		}
		if !telephony.IsValidIdentifier(st.HostedRuntimeID) {
			continue
		}
		rtGen := st.RuntimeGeneration
		if rtGen == 0 {
			rtGen = 1
		}
		smsReady := localVoWiFiMessagingReady(st.State, true, st.MessagingAvailable)
		voiceReady := localVoWiFiVoiceReady(st.State, true, st.VoiceAvailable, st.StatusCapabilitiesReported)
		blocking := ""
		if vc := m.hostedVoiceCtrl(); vc != nil {
			if hostedLineID, hErr := hosted.CanonicalLineID(cardID); hErr == nil && vc.IsLineQuarantined(hostedLineID) {
				voiceReady = false
				blocking = "hosted_line_quarantined"
			}
		}
		if blocking == "" && !smsReady && !voiceReady {
			blocking = firstNonEmpty(st.Code, st.State, "ims_not_registered")
		}
		displayName := firstNonEmpty(st.MSISDN, st.ReaderName, rt.readerName)
		out = append(out, hosted.LocalRuntimeInput{
			RuntimeID:                 st.HostedRuntimeID,
			RuntimeGeneration:         strconv.FormatUint(rtGen, 10),
			ReaderOwnershipGeneration: st.OwnershipGen,
			SIMSessionGeneration:      simSessionGenerationUint64(st.SessionGeneration),
			CardID:                    cardID,
			ProviderKind:              telephony.ProviderWindowsLocalVoWiFi,
			DisplayName:               displayName,
			MSISDN:                    strings.TrimSpace(st.MSISDN),
			HostLabel:                 strings.TrimSpace(hostLabel),
			SMSReady:                  smsReady,
			VoiceReady:                voiceReady,
			BlockingReason:            blocking,
		})
	}
	return out
}

// ExecuteHostedSMS runs a strictly fenced hosted-telephony-v1 send_sms request
// against the exact live local VoWiFi runtime identified by req.Fence.
func (m *localVoWiFiManager) ExecuteHostedSMS(ctx context.Context, req agentlink.TelephonyRequest) (telephony.SMSResult, error) {
	if m == nil {
		return telephony.SMSResult{OperationID: telephony.OperationID(req.OperationID)}, preDispatchRejectionError{err: errors.New("local_vowifi_unavailable")}
	}
	cardID, err := canonicalHostedICCID(req.CardID)
	if err != nil {
		return telephony.SMSResult{OperationID: telephony.OperationID(req.OperationID)}, preDispatchRejectionError{err: err}
	}

	m.mu.Lock()
	var matched *localVoWiFiRuntime
	for _, rt := range m.sessions {
		if rt == nil {
			continue
		}
		rt.mu.Lock()
		st := rt.state
		rt.mu.Unlock()
		if st.HostedRuntimeID == req.Fence.RuntimeID {
			matched = rt
			break
		}
	}
	m.mu.Unlock()
	if matched == nil {
		return telephony.SMSResult{OperationID: telephony.OperationID(req.OperationID), ErrorCode: "generation_mismatch"}, preDispatchRejectionError{err: hosted.ErrGenerationMismatch}
	}

	matched.mu.Lock()
	st := matched.state
	lineID := matched.lineID
	matched.mu.Unlock()

	liveCard, cardErr := canonicalHostedICCID(st.ICCID)
	rtGen := strconv.FormatUint(maxUint64(st.RuntimeGeneration, 1), 10)
	if cardErr != nil || liveCard != cardID ||
		rtGen != req.Fence.RuntimeGeneration ||
		st.OwnershipGen != req.Fence.ReaderOwnershipGeneration ||
		simSessionGenerationUint64(st.SessionGeneration) != req.Fence.SIMSessionGeneration {
		return telephony.SMSResult{OperationID: telephony.OperationID(req.OperationID), ErrorCode: "generation_mismatch"}, preDispatchRejectionError{err: hosted.ErrGenerationMismatch}
	}
	if !localVoWiFiMessagingReady(st.State, true, st.MessagingAvailable) {
		return telephony.SMSResult{OperationID: telephony.OperationID(req.OperationID), ErrorCode: "sms_not_ready"}, preDispatchRejectionError{err: errors.New("sms_not_ready")}
	}

	res, sendErr := m.sendSMSWithOutcome(ctx, lineID, cardID, st.SessionGeneration, req.Recipient, req.Body, req.OperationID, "", req.MessageID)
	res.OperationID = telephony.OperationID(req.OperationID)
	if res.MessageID == "" && req.MessageID != "" {
		res.MessageID = telephony.MessageID(req.MessageID)
	}
	return res, sendErr
}

// --- Hosted Voice Carrier Adapter (hostedVoiceCarrier, ZERO WASAPI on remote_core) ---

func hostedVoiceFenceForState(st localVoWiFiSessionState) (hostedLineID, cardID string, fence agentlink.TelephonyExecutionFence, ok bool) {
	cardID, err := canonicalHostedICCID(st.ICCID)
	if err != nil || !telephony.IsValidIdentifier(st.HostedRuntimeID) {
		return "", "", agentlink.TelephonyExecutionFence{}, false
	}
	hostedLineID, err = hosted.CanonicalLineID(cardID)
	if err != nil {
		return "", "", agentlink.TelephonyExecutionFence{}, false
	}
	fence = agentlink.TelephonyExecutionFence{
		RuntimeID:                 st.HostedRuntimeID,
		RuntimeGeneration:         strconv.FormatUint(maxUint64(st.RuntimeGeneration, 1), 10),
		ReaderOwnershipGeneration: st.OwnershipGen,
		SIMSessionGeneration:      simSessionGenerationUint64(st.SessionGeneration),
		CardID:                    cardID,
		PublicationRevision:       1,
	}
	return hostedLineID, cardID, fence, true
}

func (m *localVoWiFiManager) runtimeByHostedLineID(hostedLineID string) *localVoWiFiRuntime {
	if m == nil {
		return nil
	}
	clean := strings.TrimSpace(hostedLineID)
	if rt := m.runtimeByLineID(clean); rt != nil {
		return rt
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, rt := range m.sessions {
		if rt == nil {
			continue
		}
		rt.mu.Lock()
		iccid := rt.state.ICCID
		rt.mu.Unlock()
		if canon, err := hosted.CanonicalLineID(iccid); err == nil && canon == clean {
			return rt
		}
	}
	return nil
}

func (m *localVoWiFiManager) runtimeByHostedRequest(req agentlink.TelephonyRequest) (*localVoWiFiRuntime, error) {
	if m == nil {
		return nil, errors.New("local_vowifi_unavailable")
	}
	cardID, err := canonicalHostedICCID(req.CardID)
	if err != nil {
		return nil, err
	}
	m.mu.Lock()
	var matched *localVoWiFiRuntime
	for _, rt := range m.sessions {
		if rt == nil {
			continue
		}
		rt.mu.Lock()
		st := rt.state
		rt.mu.Unlock()
		if st.HostedRuntimeID == req.Fence.RuntimeID {
			matched = rt
			break
		}
	}
	m.mu.Unlock()
	if matched == nil {
		return nil, hosted.ErrGenerationMismatch
	}
	matched.mu.Lock()
	st := matched.state
	matched.mu.Unlock()
	liveCard, cardErr := canonicalHostedICCID(st.ICCID)
	rtGen := strconv.FormatUint(maxUint64(st.RuntimeGeneration, 1), 10)
	if cardErr != nil || liveCard != cardID ||
		rtGen != req.Fence.RuntimeGeneration ||
		st.OwnershipGen != req.Fence.ReaderOwnershipGeneration ||
		simSessionGenerationUint64(st.SessionGeneration) != req.Fence.SIMSessionGeneration {
		return nil, hosted.ErrGenerationMismatch
	}
	return matched, nil
}

func (m *localVoWiFiManager) DialHosted(ctx context.Context, req agentlink.TelephonyRequest, ep telephony.AudioEndpoint) (telephony.DialResult, error) {
	out := telephony.DialResult{
		OperationID:    telephony.OperationID(req.OperationID),
		CallID:         telephony.CallID(req.CallID),
		MediaSessionID: telephony.MediaSessionID(req.MediaSessionID),
		Code:           telephony.DialOutcomeRejected,
	}
	if ep == nil {
		out.Reason = "headless_audio_required"
		return out, errHostedAudioEndpointRequired
	}
	callee, err := normalizeDialTarget(req.Callee)
	if err != nil {
		out.Reason = "invalid_callee"
		return out, err
	}
	rt, err := m.runtimeByHostedRequest(req)
	if err != nil {
		out.Reason = "generation_mismatch"
		return out, err
	}
	ops := m.ws.getLocalOps()
	if ops == nil {
		out.Reason = "local_ops_unavailable"
		return out, errors.New("local management channel unavailable")
	}

	rt.mu.Lock()
	if rt.teardownReservations > 0 || rt.helper == nil || rt.state.State != "registered" {
		rt.mu.Unlock()
		out.Reason = "host_voice_offline"
		return out, errors.New("local VoWiFi runtime is not registered")
	}
	if rt.inFlightCallAdmissions > 0 || rt.state.ActiveCall != nil || rt.state.EndingUnknown || rt.state.UncertainCallID != "" {
		rt.mu.Unlock()
		out.Reason = "hosted_line_busy"
		return out, errors.New("local VoWiFi line already has an active or unconfirmed call")
	}
	hp := rt.helper
	instID := rt.helperInstance
	iccid := rt.state.ICCID
	sessGen := rt.state.SessionGeneration
	ownGen := fmt.Sprintf("%d", rt.state.OwnershipGen)
	callID := strings.TrimSpace(req.CallID)
	rt.inFlightCallAdmissions++
	if rt.inFlightCallIDs == nil {
		rt.inFlightCallIDs = make(map[string]bool)
	}
	rt.inFlightCallIDs[callID] = true
	rt.mu.Unlock()
	defer func() {
		rt.mu.Lock()
		if rt.inFlightCallAdmissions > 0 {
			rt.inFlightCallAdmissions--
		}
		delete(rt.inFlightCallIDs, callID)
		nowIdle := rt.inFlightCallAdmissions == 0 && rt.inFlightSMSAdmissions == 0
		rt.mu.Unlock()
		if nowIdle {
			m.notifyCallLeaseCleared(rt.readerName)
		}
	}()

	if _, ok, leaseErr := ops.UpdateCallLease(ctx, localCallLeaseRequest{
		Action:              "acquire",
		ReaderName:          rt.readerName,
		ICCID:               iccid,
		SessionGeneration:   sessGen,
		OwnershipGeneration: ownGen,
		OperationID:         callID,
	}); leaseErr != nil || !ok {
		out.Reason = "call_lease_rejected"
		if leaseErr != nil {
			return out, leaseErr
		}
		return out, errors.New("failed to acquire local call lease")
	}

	// Headless remote_core audio path: ZERO WASAPI opens, NEVER fall back to WASAPI.
	_, pump, audioErr := m.openCallAudio(rt, callAudioModeRemoteCore, ep)
	if audioErr != nil {
		relCtx, relCancel := context.WithTimeout(context.Background(), 5*time.Second)
		_, _, _ = ops.UpdateCallLease(relCtx, localCallLeaseRequest{Action: "release", ReaderName: rt.readerName, OperationID: callID})
		relCancel()
		out.Reason = "headless_audio_failed"
		return out, audioErr
	}

	now := time.Now().UTC()
	rt.mu.Lock()
	rt.state.ActiveCall = &activeCallSession{
		Source:         "local",
		Mode:           "vowifi",
		LineID:         rt.lineID,
		ExpectedCardID: iccid,
		CallID:         callID,
		Direction:      "out",
		Peer:           callee,
		Phase:          "signalling",
		StartedAt:      now,
		Message:        "远程托管 VoWiFi 呼出中…",
	}
	rt.mu.Unlock()
	m.ws.scheduleRender()

	resp, rpcErr := hp.callRPC(ctx, "dial", map[string]any{"call_id": callID, "callee": callee})
	var dRes helperDialResult
	if len(resp.Result) > 0 {
		_ = json.Unmarshal(resp.Result, &dRes)
	}
	if rpcErr != nil || !resp.OK {
		if dRes.Outcome != "pre_dial_failed" && dRes.Outcome != "cleaned_up" {
			rt.mu.Lock()
			rt.state.EndingUnknown = true
			rt.state.UncertainCallID = callID
			rt.mu.Unlock()
			out.Code = telephony.DialOutcomeDispatchedUncertain
			out.EndingUnknown = true
			out.Reason = "dial_uncertain"
			return out, firstNonNilErr(rpcErr, errors.New(firstNonEmpty(resp.Error, dRes.Reason, "dial_uncertain")))
		}
		rt.mu.Lock()
		dev, hosted := rt.detachCallAudioLocked()
		if rt.state.ActiveCall != nil && rt.state.ActiveCall.CallID == callID {
			rt.state.ActiveCall = nil
		}
		rt.mu.Unlock()
		closeDetachedCallAudio(dev, hosted)
		relCtx, relCancel := context.WithTimeout(context.Background(), 5*time.Second)
		_, _, _ = ops.UpdateCallLease(relCtx, localCallLeaseRequest{Action: "release", ReaderName: rt.readerName, OperationID: callID})
		relCancel()
		out.Reason = sanitizeHostedErrCode(firstNonEmpty(resp.Error, dRes.Reason), "dial_failed")
		return out, errors.New(firstNonEmpty(resp.Error, dRes.Reason, "hosted dial failed"))
	}

	rt.mu.Lock()
	if rt.isCallTerminatedLocked(instID, callID) {
		dev, hosted := rt.detachCallAudioLocked()
		rt.state.ActiveCall = nil
		rt.mu.Unlock()
		closeDetachedCallAudio(dev, hosted)
		out.Reason = "call_already_ended"
		return out, errors.New("call ended before dial returned")
	}
	rt.hostedAudio = pump
	ansAt := time.Now().UTC()
	rt.state.ActiveCall = &activeCallSession{
		Source:         "local",
		Mode:           "vowifi",
		LineID:         rt.lineID,
		ExpectedCardID: iccid,
		CallID:         callID,
		Direction:      "out",
		Peer:           callee,
		Phase:          "active",
		AdmissionOK:    true,
		StartedAt:      ansAt,
		AnsweredAt:     &ansAt,
		Message:        "远程托管 VoWiFi 通话中（无本机扬声器占用）",
	}
	rt.mu.Unlock()
	m.ws.scheduleRender()
	out.Code = telephony.DialOutcomeAdmitted
	return out, nil
}

func (m *localVoWiFiManager) AnswerHosted(ctx context.Context, req agentlink.TelephonyRequest, ep telephony.AudioEndpoint) (telephony.AnswerResult, error) {
	out := telephony.AnswerResult{
		OperationID:    telephony.OperationID(req.OperationID),
		CallID:         telephony.CallID(req.CallID),
		MediaSessionID: telephony.MediaSessionID(req.MediaSessionID),
		Code:           telephony.AnswerOutcomePreAnswerFailed,
	}
	if ep == nil {
		out.Reason = "headless_audio_required"
		return out, errHostedAudioEndpointRequired
	}
	rt, err := m.runtimeByHostedRequest(req)
	if err != nil {
		out.Reason = "generation_mismatch"
		return out, err
	}
	ops := m.ws.getLocalOps()
	if ops == nil {
		out.Reason = "local_ops_unavailable"
		return out, errors.New("local management channel unavailable")
	}
	callID := strings.TrimSpace(req.CallID)
	rt.mu.Lock()
	if rt.teardownReservations > 0 || rt.helper == nil {
		rt.mu.Unlock()
		out.Reason = "host_voice_offline"
		return out, errors.New("local VoWiFi helper not running")
	}
	if rt.state.ActiveCall != nil && rt.state.ActiveCall.CallID == callID {
		rt.mu.Unlock()
		out.Code = telephony.AnswerOutcomeAnsweredElsewhere
		out.Reason = "answered_elsewhere"
		return out, errors.New("incoming call already answered locally")
	}
	if rt.inFlightCallAdmissions > 0 || rt.state.ActiveCall != nil || rt.state.EndingUnknown || rt.state.UncertainCallID != "" {
		rt.mu.Unlock()
		out.Reason = "hosted_line_busy"
		return out, errors.New("line busy")
	}
	hp := rt.helper
	instID := rt.helperInstance
	iccid := rt.state.ICCID
	sessGen := rt.state.SessionGeneration
	ownGen := fmt.Sprintf("%d", rt.state.OwnershipGen)
	peer := ""
	if rt.state.IncomingCall != nil {
		peer = rt.state.IncomingCall.Caller
	}
	rt.inFlightCallAdmissions++
	if rt.inFlightCallIDs == nil {
		rt.inFlightCallIDs = make(map[string]bool)
	}
	rt.inFlightCallIDs[callID] = true
	rt.mu.Unlock()
	defer func() {
		rt.mu.Lock()
		if rt.inFlightCallAdmissions > 0 {
			rt.inFlightCallAdmissions--
		}
		delete(rt.inFlightCallIDs, callID)
		nowIdle := rt.inFlightCallAdmissions == 0 && rt.inFlightSMSAdmissions == 0
		rt.mu.Unlock()
		if nowIdle {
			m.notifyCallLeaseCleared(rt.readerName)
		}
	}()

	if _, ok, leaseErr := ops.UpdateCallLease(ctx, localCallLeaseRequest{
		Action:              "acquire",
		ReaderName:          rt.readerName,
		ICCID:               iccid,
		SessionGeneration:   sessGen,
		OwnershipGeneration: ownGen,
		OperationID:         callID,
	}); leaseErr != nil || !ok {
		out.Reason = "call_lease_rejected"
		return out, firstNonNilErr(leaseErr, errors.New("call lease rejected"))
	}

	_, pump, audioErr := m.openCallAudio(rt, callAudioModeRemoteCore, ep)
	if audioErr != nil {
		relCtx, relCancel := context.WithTimeout(context.Background(), 5*time.Second)
		_, _, _ = ops.UpdateCallLease(relCtx, localCallLeaseRequest{Action: "release", ReaderName: rt.readerName, OperationID: callID})
		relCancel()
		out.Reason = "headless_audio_failed"
		return out, audioErr
	}

	resp, rpcErr := hp.callRPC(ctx, "answer", map[string]any{"call_id": callID})
	var aRes helperAnswerResult
	if len(resp.Result) > 0 {
		_ = json.Unmarshal(resp.Result, &aRes)
	}
	if rpcErr != nil || !resp.OK {
		if aRes.Outcome != "pre_answer_failed" && aRes.Outcome != "cleaned_up" {
			rt.mu.Lock()
			rt.state.EndingUnknown = true
			rt.state.UncertainCallID = callID
			rt.mu.Unlock()
			out.Code = telephony.AnswerOutcomeEndingUnknown
			out.EndingUnknown = true
			out.Reason = "ending_unknown"
			return out, firstNonNilErr(rpcErr, errors.New(firstNonEmpty(resp.Error, aRes.Reason, "ending_unknown")))
		}
		rt.mu.Lock()
		dev, hosted := rt.detachCallAudioLocked()
		rt.mu.Unlock()
		closeDetachedCallAudio(dev, hosted)
		relCtx, relCancel := context.WithTimeout(context.Background(), 5*time.Second)
		_, _, _ = ops.UpdateCallLease(relCtx, localCallLeaseRequest{Action: "release", ReaderName: rt.readerName, OperationID: callID})
		relCancel()
		out.Reason = sanitizeHostedErrCode(firstNonEmpty(resp.Error, aRes.Reason), "pre_answer_failed")
		return out, errors.New(firstNonEmpty(resp.Error, aRes.Reason, "answer failed"))
	}

	rt.mu.Lock()
	if rt.isCallTerminatedLocked(instID, callID) {
		dev, hosted := rt.detachCallAudioLocked()
		rt.mu.Unlock()
		closeDetachedCallAudio(dev, hosted)
		out.Reason = "call_already_ended"
		return out, errors.New("call ended before answer returned")
	}
	rt.hostedAudio = pump
	rt.state.IncomingCall = nil
	ansAt := time.Now().UTC()
	rt.state.ActiveCall = &activeCallSession{
		Source:         "local",
		Mode:           "vowifi",
		LineID:         rt.lineID,
		ExpectedCardID: iccid,
		CallID:         callID,
		Direction:      "in",
		Peer:           peer,
		Phase:          "active",
		AdmissionOK:    true,
		StartedAt:      ansAt,
		AnsweredAt:     &ansAt,
		Message:        "远程托管 VoWiFi 通话中（无本机扬声器占用）",
	}
	rt.mu.Unlock()
	m.ws.scheduleRender()
	out.Code = telephony.AnswerOutcomeAccepted
	return out, nil
}

func (m *localVoWiFiManager) RejectHosted(ctx context.Context, req agentlink.TelephonyRequest) error {
	rt, err := m.runtimeByHostedRequest(req)
	if err != nil {
		return err
	}
	return m.Reject(ctx, incomingCallItem{
		LineID: rt.lineID,
		CallID: firstNonEmpty(req.CallID, req.IncomingEventID),
	})
}

func (m *localVoWiFiManager) HangupHosted(ctx context.Context, hostedLineID, callID, _ string) (bool, error) {
	rt := m.runtimeByHostedLineID(hostedLineID)
	if rt == nil {
		return false, nil
	}
	err := m.Hangup(ctx, rt.lineID, callID)
	rt.mu.Lock()
	endingUnknown := rt.state.EndingUnknown
	rt.mu.Unlock()
	return endingUnknown, err
}

func (m *localVoWiFiManager) DTMFHosted(ctx context.Context, hostedLineID, callID, signal string, _ int) error {
	rt := m.runtimeByHostedLineID(hostedLineID)
	if rt == nil {
		return errors.New("hosted VoWiFi runtime not found")
	}
	return m.SendDTMF(ctx, rt.lineID, callID, signal)
}

func (m *localVoWiFiManager) ProbeCarrierIdle(ctx context.Context, hostedLineID string) (callsafety.CarrierProbeStatus, error) {
	rt := m.runtimeByHostedLineID(hostedLineID)
	if rt == nil {
		return callsafety.CarrierProbeIdle, nil
	}
	rt.mu.Lock()
	hp := rt.helper
	rt.mu.Unlock()
	if hp == nil {
		return callsafety.CarrierProbeIdle, nil
	}
	resp, err := hp.callRPC(ctx, "status", map[string]any{})
	if err != nil || !resp.OK {
		return callsafety.CarrierProbeIndeterminate, firstNonNilErr(err, errors.New(firstNonEmpty(resp.Error, "status_failed")))
	}
	env, decErr := decodeHelperStatusResult(resp.Result)
	if decErr != nil {
		return callsafety.CarrierProbeIndeterminate, decErr
	}
	rec, evalErr := evaluateHelperCallReconciliation(*env.Status)
	if evalErr != nil {
		return callsafety.CarrierProbeIndeterminate, evalErr
	}
	if rec.CanClearLease {
		return callsafety.CarrierProbeIdle, nil
	}
	if rec.ActiveCallID != "" || rec.EndingCallID != "" {
		return callsafety.CarrierProbeStillActive, nil
	}
	return callsafety.CarrierProbeIndeterminate, nil
}

func (m *localVoWiFiManager) ResetScopedCallHandle(ctx context.Context, hostedLineID, callID string) (bool, error) {
	rt := m.runtimeByHostedLineID(hostedLineID)
	if rt == nil {
		return true, nil
	}
	// Reset ONLY this single line's wedged helper handle — NEVER restart other
	// lines or the process!
	rt.shutdownCurrentHelper(false)
	rt.mu.Lock()
	rt.state.EndingUnknown = false
	rt.state.UncertainCallID = ""
	rt.state.ActiveCall = nil
	rt.mu.Unlock()
	if ops := m.ws.getLocalOps(); ops != nil && callID != "" {
		relCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		_, _, _ = ops.UpdateCallLease(relCtx, localCallLeaseRequest{Action: "release", ReaderName: rt.readerName, OperationID: callID})
		cancel()
	}
	m.ws.scheduleRender()
	return true, nil
}

func firstNonNilErr(errs ...error) error {
	for _, err := range errs {
		if err != nil {
			return err
		}
	}
	return nil
}

// SendSMSWithConfirmedPrior serializes outbound local SMS under rt.smsMu and
// requires confirmedPriorOpID to match the exact current uncertain local
// operation ID (never a boolean wildcard or a Core operation ID) before
// authorizing a retry (B3).
func (m *localVoWiFiManager) SendSMSWithConfirmedPrior(ctx context.Context, lineID, expectedICCID, expectedSessionGen, rawRecipient, body, composeOpID, confirmedPriorOpID string) error {
	_, err := m.sendSMSWithOutcome(ctx, lineID, expectedICCID, expectedSessionGen, rawRecipient, body, composeOpID, confirmedPriorOpID, "")
	return err
}

func (m *localVoWiFiManager) sendSMSWithOutcome(ctx context.Context, lineID, expectedICCID, expectedSessionGen, rawRecipient, body, composeOpID, confirmedPriorOpID, explicitMsgID string) (telephony.SMSResult, error) {
	preReject := func(code string, err error) (telephony.SMSResult, error) {
		return telephony.SMSResult{ErrorCode: code, Reason: err.Error()}, preDispatchRejectionError{err: err}
	}
	recipient, err := normalizeDialTarget(rawRecipient)
	if err != nil {
		return preReject("invalid_recipient", err)
	}
	body = strings.TrimSpace(body)
	if body == "" {
		return preReject("empty_body", errors.New("短信内容不能为空"))
	}
	rt := m.runtimeByLineID(lineID)
	if rt == nil {
		return preReject("line_not_found", errors.New("未找到所选本机 VoWiFi 线路"))
	}

	// B3: Serialize matching local outbound SMS submissions per reader so rapid
	// double-clicks cannot dispatch concurrent paid submissions.
	rt.smsMu.Lock()
	defer rt.smsMu.Unlock()

	// Serialize SMS admission with reader lifecycle/cleanup (reconcile/stop/start/mode switch)
	// and verify the authoritative live reader tuple BEFORE writing any DPAPI dispatch intent
	// or dispatching a paid send_sms RPC. Hangup and call lease reconciliation do not take
	// readerOpMu or rt.smsMu, so existing calls remain controllable.
	opMu := m.readerOpMu(rt.readerName)
	opMu.Lock()
	opLocked := true
	unlockOp := func() {
		if opLocked {
			opLocked = false
			opMu.Unlock()
		}
	}
	defer unlockOp()

	m.mu.Lock()
	installed := m.sessions[rt.readerName] == rt
	m.mu.Unlock()
	if !installed {
		return preReject("generation_mismatch", errors.New("本机 VoWiFi 会话已停止或已切换，请重新选择线路后再发送短信"))
	}

	rt.mu.Lock()
	if rt.teardownReservations > 0 {
		rt.mu.Unlock()
		return preReject("host_offline", errors.New("本机 VoWiFi 正在停止或切换，已拒绝发送短信"))
	}
	hp := rt.helper
	if hp == nil || rt.state.State != "registered" {
		rt.mu.Unlock()
		return preReject("sms_not_ready", errors.New("本机 VoWiFi 尚未注册就绪"))
	}
	if rt.state.StatusCapabilitiesReported && !rt.state.MessagingAvailable {
		rt.mu.Unlock()
		return preReject("sms_not_ready", errors.New("本机 VoWiFi 短信能力未就绪（MessagingAvailable=false）"))
	}
	if strings.TrimSpace(expectedICCID) != "" && rt.state.ICCID != strings.TrimSpace(expectedICCID) {
		rt.mu.Unlock()
		return preReject("generation_mismatch", errors.New("所选本机 SIM 卡身份已变更，请重新选择线路后再发送短信"))
	}
	if strings.TrimSpace(expectedSessionGen) != "" && rt.state.SessionGeneration != strings.TrimSpace(expectedSessionGen) {
		rt.mu.Unlock()
		return preReject("generation_mismatch", errors.New("所选本机 SIM 会话代次已变更，请重新选择线路后再发送短信"))
	}
	iccid := strings.TrimSpace(rt.state.ICCID)
	sessGen := strings.TrimSpace(rt.state.SessionGeneration)
	ownGen := rt.state.OwnershipGen
	rt.mu.Unlock()

	if iccid == "" || sessGen == "" {
		return preReject("generation_mismatch", errors.New("本机 VoWiFi 线路缺少有效的 SIM 身份或会话代次，已拒绝发送短信"))
	}
	if verifier, ok := m.ws.(localVoWiFiLiveReaderVerifier); ok {
		if verifyErr := verifier.verifyLiveLocalReaderForRuntime(ctx, rt.readerName, iccid, sessGen, ownGen); verifyErr != nil {
			return preReject("generation_mismatch", verifyErr)
		}
	} else {
		ops := m.ws.getLocalOps()
		if ops == nil {
			return preReject("host_offline", errors.New("本机硬件通道不可用，拒绝发送短信"))
		}
		verifyCtx, verifyCancel := context.WithTimeout(ctx, 5*time.Second)
		liveStatus, statusErr := ops.LocalStatus(verifyCtx)
		if statusErr != nil {
			verifyCancel()
			return preReject("host_offline", fmt.Errorf("实时核验读卡器 SIM 状态失败，已拒绝发送短信：%w", statusErr))
		}
		var liveReader localReaderStatus
		foundLive := false
		for _, r := range liveStatus.Readers {
			if r.ReaderName == rt.readerName {
				liveReader = r
				foundLive = true
				break
			}
		}
		if !foundLive || strings.ToLower(strings.TrimSpace(liveReader.SharingMode)) != "local" || !liveReader.CardPresent {
			verifyCancel()
			return preReject("generation_mismatch", errors.New("本机读卡器当前未处于在位本机独占模式（旧卡会话），已拒绝发送短信"))
		}
		liveSessGen := strings.TrimSpace(liveReader.SessionGeneration)
		if liveSessGen == "" || liveSessGen != sessGen {
			verifyCancel()
			return preReject("generation_mismatch", errors.New("本机读卡器 SIM 会话代次已变更（旧卡会话），已拒绝发送短信"))
		}
		if liveReader.OwnershipGeneration != 0 && ownGen != 0 && liveReader.OwnershipGeneration != ownGen {
			verifyCancel()
			return preReject("generation_mismatch", errors.New("本机读卡器独占归属代次已变更（旧卡会话），已拒绝发送短信"))
		}
		liveCardID := strings.TrimSpace(liveReader.CardID)
		if liveCardID == "" {
			liveID, idErr := ops.ReadSIMIdentity(verifyCtx, localSIMIdentityRequest{
				ReaderName:          rt.readerName,
				OwnershipGeneration: liveReader.OwnershipGeneration,
			})
			if idErr != nil {
				verifyCancel()
				return preReject("generation_mismatch", fmt.Errorf("无法核验读卡器当前 SIM 卡 ICCID，已拒绝发送短信：%w", idErr))
			}
			if liveID.PINRequired {
				verifyCancel()
				return preReject("sim_pin_required", errors.New("本机 SIM 卡当前需要 PIN 解锁，已拒绝发送短信"))
			}
			if idSess := strings.TrimSpace(liveID.SessionGeneration); idSess != "" && idSess != liveSessGen {
				verifyCancel()
				return preReject("generation_mismatch", errors.New("本机 SIM 会话代次在实时核验期间发生变更，已拒绝发送短信"))
			}
			liveCardID = strings.TrimSpace(liveID.ICCID)
		}
		verifyCancel()
		if liveCardID == "" || liveCardID != iccid {
			return preReject("generation_mismatch", errors.New("本机读卡器当前 SIM 卡与所选 VoWiFi 线路不一致（旧卡会话），已拒绝发送短信"))
		}
	}
	if strings.TrimSpace(expectedICCID) != "" && iccid != strings.TrimSpace(expectedICCID) {
		return preReject("generation_mismatch", errors.New("所选本机 SIM 卡身份与当前在位卡不一致，已拒绝发送短信"))
	}
	if strings.TrimSpace(expectedSessionGen) != "" && sessGen != strings.TrimSpace(expectedSessionGen) {
		return preReject("generation_mismatch", errors.New("所选本机 SIM 会话代次与当前在位卡不一致，已拒绝发送短信"))
	}

	m.mu.Lock()
	stillInstalled := m.sessions[rt.readerName] == rt
	m.mu.Unlock()
	if !stillInstalled {
		return preReject("generation_mismatch", errors.New("本机 VoWiFi 会话已停止或已切换，已拒绝发送短信"))
	}
	rt.mu.Lock()
	if rt.teardownReservations > 0 || rt.helper != hp || rt.state.State != "registered" || (rt.state.StatusCapabilitiesReported && !rt.state.MessagingAvailable) {
		rt.mu.Unlock()
		return preReject("sms_not_ready", errors.New("本机 VoWiFi 会话状态已变更，已拒绝发送短信"))
	}
	// Reserve this validated runtime against teardown until the send_sms RPC frame
	// has been enqueued onto the helper control channel.
	rt.inFlightSMSAdmissions++
	rt.mu.Unlock()
	var releaseSMSOnce sync.Once
	releaseSMSAdmission := func() {
		releaseSMSOnce.Do(func() {
			rt.mu.Lock()
			if rt.inFlightSMSAdmissions > 0 {
				rt.inFlightSMSAdmissions--
			}
			nowIdle := rt.inFlightCallAdmissions == 0 && rt.inFlightSMSAdmissions == 0
			rt.mu.Unlock()
			if nowIdle {
				m.notifyCallLeaseCleared(rt.readerName)
			}
		})
	}
	defer func() {
		unlockOp()
		releaseSMSAdmission()
	}()

	bodySum := sha256.Sum256([]byte(body))
	bodyHash := hex.EncodeToString(bodySum[:])
	composeOpID = strings.TrimSpace(composeOpID)
	confirmedPriorOpID = strings.TrimSpace(confirmedPriorOpID)
	journal := m.ws.getLocalJournalsStore()
	if composeOpID != "" {
		priorCompose, findComposeErr := journal.FindSMSIntentByComposeID(composeOpID)
		if findComposeErr != nil {
			return preReject("journal_unavailable", fmt.Errorf("本地短信日志不可读，已拒绝发送以防止重复扣费：%w", findComposeErr))
		}
		if priorCompose != nil {
			if priorCompose.State == "submitted" {
				return preReject("duplicate_compose", fmt.Errorf("%w（原操作 ID: %s）", errLocalSMSDuplicateCompose, priorCompose.OperationID))
			}
			if priorCompose.State == "dispatched_uncertain" && (confirmedPriorOpID == "" || confirmedPriorOpID != priorCompose.OperationID) {
				return preReject("duplicate_uncertain", fmt.Errorf("%w（原操作 ID: %s）", errLocalSMSDuplicateUncertain, priorCompose.OperationID))
			}
		}
	}
	priorUncertain, findErr := journal.FindUncertainSMSIntent(rt.lineID, iccid, recipient, bodyHash)
	if findErr != nil {
		return preReject("journal_unavailable", fmt.Errorf("本地短信日志不可读，已拒绝发送以防止重复扣费：%w", findErr))
	}
	if priorUncertain != nil && (confirmedPriorOpID == "" || confirmedPriorOpID != priorUncertain.OperationID) {
		return preReject("duplicate_uncertain", fmt.Errorf("%w（原操作 ID: %s）", errLocalSMSDuplicateUncertain, priorUncertain.OperationID))
	}

	msgID := firstNonEmpty(strings.TrimSpace(explicitMsgID), newDesktopOpID("local-sms-out"))
	now := time.Now().UTC()

	// B3: Durably persist dispatched_uncertain intent + message atomically in DPAPI
	// BEFORE helper enqueue. Fail closed on any persistence error so no unrecorded paid SMS is ever sent.
	preIntent := localSMSIntent{
		OperationID:       msgID,
		ComposeOpID:       composeOpID,
		Source:            "local",
		ReaderName:        rt.readerName,
		LineID:            rt.lineID,
		ICCID:             iccid,
		SessionGeneration: sessGen,
		Recipient:         recipient,
		BodySHA256:        bodyHash,
		State:             "dispatched_uncertain",
		CreatedAt:         now,
		UpdatedAt:         now,
	}
	preMsg := providermessages.Record{
		Event: providermessages.Event{
			SchemaVersion: 1,
			EventID:       msgID,
			LineID:        rt.lineID,
			Kind:          providermessages.KindSubmitted,
			ObservedAt:    now,
			MessageID:     msgID,
			Recipient:     recipient,
			Body:          body,
			State:         "uncertain",
			Error:         "短信已提交待确认（dispatched_uncertain）",
		},
		Transport:         "vowifi",
		ReceivedAt:        now,
		Source:            "local",
		CardID:            iccid,
		SessionGeneration: sessGen,
	}
	if err := journal.UpsertSMSIntentAndMessage(preIntent, preMsg); err != nil {
		return preReject("journal_persist_failed", fmt.Errorf("持久化本机短信发送意图失败（已拒绝发送）：%w", err))
	}

	m.mu.Lock()
	afterJournalHook := m.testAfterSMSJournalWrite
	beforeTryEnqueueHook := m.testBeforeSMSTryEnqueue
	onQueueFullHook := m.testOnSMSQueueFull
	m.mu.Unlock()
	if afterJournalHook != nil {
		afterJournalHook(rt.readerName, msgID)
	}

	// Atomically combine final runtime & published reader-tuple validation with a
	// nonblocking enqueue onto hp.ctrlQueue. If the queue is momentarily full,
	// withPublishedReaderGate releases c.mu before the retry sleep and revalidates
	// atomically on the next attempt.
	resp, enqueued, rpcErr := hp.callRPCWithGatedEnqueue(ctx, "send_sms", map[string]any{
		"message_id": msgID,
		"recipient":  recipient,
		"body":       body,
	}, func(tryEnqueue func() (bool, error)) (bool, error) {
		m.mu.Lock()
		stillSameRT := m.sessions[rt.readerName] == rt
		m.mu.Unlock()
		if !stillSameRT {
			return false, errors.New("本机 VoWiFi 会话已停止或已切换，已拦截发送")
		}
		rt.mu.Lock()
		stillReady := rt.teardownReservations == 0 && rt.helper == hp && rt.state.State == "registered"
		rt.mu.Unlock()
		if !stillReady {
			return false, errors.New("本机 VoWiFi 会话状态已变更，已拦截发送")
		}
		if beforeTryEnqueueHook != nil {
			beforeTryEnqueueHook(rt.readerName)
		}
		var sent bool
		var gateErr error
		if verifier, ok := m.ws.(localVoWiFiLiveReaderVerifier); ok {
			sent, gateErr = verifier.withPublishedReaderGate(rt.readerName, iccid, sessGen, ownGen, tryEnqueue)
		} else {
			sent, gateErr = tryEnqueue()
		}
		if gateErr == nil && !sent && onQueueFullHook != nil {
			onQueueFullHook(rt.readerName)
		}
		return sent, gateErr
	}, func() {
		unlockOp()
		releaseSMSAdmission()
	})
	if !enqueued {
		// Known pre-dispatch rejection: zero frames entered hp.ctrlQueue.
		// Atomically transition both intent and message to "failed" and propagate any commit failure.
		rejAt := time.Now().UTC()
		preIntent.State = "failed"
		preIntent.Error = "pre_dispatch_rejected: " + rpcErr.Error()
		preIntent.UpdatedAt = rejAt
		rejMsg := providermessages.Record{
			Event: providermessages.Event{
				SchemaVersion: 1,
				EventID:       msgID,
				LineID:        rt.lineID,
				Kind:          providermessages.KindSubmitted,
				ObservedAt:    now,
				MessageID:     msgID,
				Recipient:     recipient,
				Body:          body,
				State:         "failed",
				Error:         "发送前已拦截未发出：" + rpcErr.Error(),
			},
			Transport:         "vowifi",
			ReceivedAt:        now,
			Source:            "local",
			CardID:            iccid,
			SessionGeneration: sessGen,
		}
		rejSaveErr := journal.UpsertSMSIntentAndMessage(preIntent, rejMsg)
		m.ws.scheduleRender()
		if rejSaveErr != nil {
			return preReject("pre_dispatch_rejected", errors.Join(rpcErr, fmt.Errorf("持久化本机短信发送前拦截状态失败：%w", rejSaveErr)))
		}
		return preReject("pre_dispatch_rejected", rpcErr)
	}
	unlockOp()
	releaseSMSAdmission()
	after := time.Now().UTC()
	msgState, intentState, errDetail, outcome, unmarshalErr := evaluatePostDispatchHelperSMSOutcome(
		resp.Result,
		resp.OK,
		resp.Error,
		rpcErr,
		firstNonEmpty(composeOpID, msgID),
		msgID,
	)
	preIntent.State = intentState
	preIntent.PartsSubmitted = outcome.PartsSubmitted
	preIntent.PartsTotal = outcome.PartsTotal
	preIntent.Error = errDetail
	preIntent.UpdatedAt = after
	persistErr := journal.UpsertSMSIntentAndMessage(preIntent, providermessages.Record{
		Event: providermessages.Event{
			SchemaVersion: 1,
			EventID:       msgID,
			LineID:        rt.lineID,
			Kind:          providermessages.KindSubmitted,
			ObservedAt:    after,
			MessageID:     msgID,
			Recipient:     recipient,
			Body:          body,
			State:         msgState,
			Error:         errDetail,
		},
		Transport:         "vowifi",
		ReceivedAt:        after,
		Source:            "local",
		CardID:            iccid,
		SessionGeneration: sessGen,
	})
	m.ws.scheduleRender()

	if unmarshalErr != nil {
		return outcome, errors.Join(unmarshalErr, persistErr)
	}
	if rpcErr != nil {
		return outcome, errors.Join(rpcErr, persistErr)
	}
	if !resp.OK {
		return outcome, errors.Join(errors.New(firstNonEmpty(errDetail, resp.Error, "本机短信发送失败")), persistErr)
	}
	if persistErr != nil {
		return outcome, fmt.Errorf("短信已提交但更新本地日志失败：%w", persistErr)
	}
	return outcome, nil
}
