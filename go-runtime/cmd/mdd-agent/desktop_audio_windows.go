//go:build gui && windows

package main

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gen2brain/malgo"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/desktopmedia"
)

// AudioEndpoint describes a selectable Windows WASAPI playback or capture device.
type AudioEndpoint struct {
	Kind      string `json:"kind"` // "playback" or "capture"
	ID        string `json:"id"`
	Name      string `json:"name"`
	IsDefault bool   `json:"is_default"`
}

// AudioDeviceFactory abstracts local WASAPI enumeration and duplex stream opening
// so headless Windows GUI tests can inject fake 8 kHz PCM devices.
type AudioDeviceFactory interface {
	ListEndpoints() (playback []AudioEndpoint, capture []AudioEndpoint, err error)
	OpenDuplex(playbackID, captureID string) (desktopmedia.AudioDevice, error)
}

type wasapiAudioFactory struct{}

func defaultAudioDeviceFactory() AudioDeviceFactory {
	return wasapiAudioFactory{}
}

func (wasapiAudioFactory) ListEndpoints() ([]AudioEndpoint, []AudioEndpoint, error) {
	ctx, err := malgo.InitContext([]malgo.Backend{malgo.BackendWasapi}, malgo.ContextConfig{}, nil)
	if err != nil {
		return nil, nil, fmt.Errorf("init WASAPI context: %w", err)
	}
	defer ctx.Free()
	defer ctx.Uninit()

	playbacks, err := ctx.Devices(malgo.Playback)
	if err != nil {
		return nil, nil, fmt.Errorf("enumerate WASAPI playback devices: %w", err)
	}
	captures, err := ctx.Devices(malgo.Capture)
	if err != nil {
		return nil, nil, fmt.Errorf("enumerate WASAPI capture devices: %w", err)
	}

	outPlay := make([]AudioEndpoint, 0, len(playbacks))
	for _, info := range playbacks {
		outPlay = append(outPlay, AudioEndpoint{
			Kind:      "playback",
			ID:        info.ID.String(),
			Name:      strings.TrimSpace(info.Name()),
			IsDefault: info.IsDefault != 0,
		})
	}
	outCap := make([]AudioEndpoint, 0, len(captures))
	for _, info := range captures {
		outCap = append(outCap, AudioEndpoint{
			Kind:      "capture",
			ID:        info.ID.String(),
			Name:      strings.TrimSpace(info.Name()),
			IsDefault: info.IsDefault != 0,
		})
	}
	return outPlay, outCap, nil
}

func (wasapiAudioFactory) OpenDuplex(playbackID, captureID string) (desktopmedia.AudioDevice, error) {
	ctx, err := malgo.InitContext([]malgo.Backend{malgo.BackendWasapi}, malgo.ContextConfig{}, nil)
	if err != nil {
		return nil, fmt.Errorf("init WASAPI context: %w", err)
	}
	cleanupCtx := true
	defer func() {
		if cleanupCtx {
			_ = ctx.Uninit()
			ctx.Free()
		}
	}()

	playbacks, err := ctx.Devices(malgo.Playback)
	if err != nil {
		return nil, fmt.Errorf("list WASAPI playback devices: %w", err)
	}
	captures, err := ctx.Devices(malgo.Capture)
	if err != nil {
		return nil, fmt.Errorf("list WASAPI capture devices: %w", err)
	}

	playback, err := selectWASAPIDevice(playbacks, playbackID)
	if err != nil {
		return nil, fmt.Errorf("playback endpoint: %w", err)
	}
	capture, err := selectWASAPIDevice(captures, captureID)
	if err != nil {
		return nil, fmt.Errorf("capture endpoint: %w", err)
	}

	cleanupCtx = false
	return &wasapiDuplexDevice{
		ctx:      ctx,
		playback: *playback,
		capture:  *capture,
	}, nil
}

func selectWASAPIDevice(devices []malgo.DeviceInfo, requestedID string) (*malgo.DeviceInfo, error) {
	if len(devices) == 0 {
		return nil, errors.New("no WASAPI devices available")
	}
	cleanID := strings.TrimSpace(requestedID)
	if cleanID == "" {
		for idx := range devices {
			if devices[idx].IsDefault != 0 {
				chosen := devices[idx]
				return &chosen, nil
			}
		}
		chosen := devices[0]
		return &chosen, nil
	}
	for idx := range devices {
		if strings.EqualFold(devices[idx].ID.String(), cleanID) {
			chosen := devices[idx]
			return &chosen, nil
		}
	}
	return nil, errors.New("requested WASAPI endpoint is not present")
}

type wasapiDuplexDevice struct {
	mu       sync.Mutex
	ctx      *malgo.AllocatedContext
	playback malgo.DeviceInfo
	capture  malgo.DeviceInfo
	device   *malgo.Device
	started  bool
	closed   bool
}

func (d *wasapiDuplexDevice) Start(onCapture func(pcm []byte), onPlayback func(out []byte) int) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.closed {
		return errors.New("WASAPI device is closed")
	}
	if d.started {
		return errors.New("WASAPI device already started")
	}

	cfg := malgo.DefaultDeviceConfig(malgo.Duplex)
	cfg.SampleRate = desktopmedia.SampleRate
	cfg.PeriodSizeInFrames = desktopmedia.FrameSamples
	cfg.Playback.DeviceID = d.playback.ID.Pointer()
	cfg.Playback.Format = malgo.FormatS16
	cfg.Playback.Channels = desktopmedia.Channels
	cfg.Capture.DeviceID = d.capture.ID.Pointer()
	cfg.Capture.Format = malgo.FormatS16
	cfg.Capture.Channels = desktopmedia.Channels

	dev, err := malgo.InitDevice(d.ctx.Context, cfg, malgo.DeviceCallbacks{
		Data: func(output, input []byte, _ uint32) {
			if len(output) > 0 {
				if onPlayback != nil {
					_ = onPlayback(output)
				} else {
					clear(output)
				}
			}
			if len(input) > 0 && onCapture != nil {
				onCapture(input)
			}
		},
	})
	if err != nil {
		return fmt.Errorf("init WASAPI duplex device: %w", err)
	}
	if err := dev.Start(); err != nil {
		dev.Uninit()
		return fmt.Errorf("start WASAPI duplex device: %w", err)
	}
	d.device = dev
	d.started = true
	return nil
}

func (d *wasapiDuplexDevice) Stop() error {
	d.mu.Lock()
	dev := d.device
	started := d.started
	d.started = false
	d.mu.Unlock()
	if dev != nil && started {
		return dev.Stop()
	}
	return nil
}

func (d *wasapiDuplexDevice) Close() error {
	_ = d.Stop()
	d.mu.Lock()
	if d.closed {
		d.mu.Unlock()
		return nil
	}
	d.closed = true
	dev := d.device
	d.device = nil
	ctx := d.ctx
	d.ctx = nil
	d.mu.Unlock()

	if dev != nil {
		dev.Uninit()
	}
	if ctx != nil {
		_ = ctx.Uninit()
		ctx.Free()
	}
	return nil
}

// AudioProbeResult reports the outcome of a 500 ms pre-call duplex self-test.
type AudioProbeResult struct {
	CaptureFrames uint64
	CapturePeak   uint32
	Silent        bool
	Message       string
}

// ProbeAudioEndpoints opens the selected audio endpoints for duration (default 500 ms),
// plays silence, and counts captured 20 ms frames and peak S16LE sample amplitude.
func ProbeAudioEndpoints(ctx context.Context, factory AudioDeviceFactory, playbackID, captureID string, duration time.Duration) (AudioProbeResult, error) {
	if factory == nil {
		return AudioProbeResult{}, errors.New("audio device factory is unavailable")
	}
	if duration <= 0 {
		duration = 500 * time.Millisecond
	}
	if ctx == nil {
		ctx = context.Background()
	}
	dev, err := factory.OpenDuplex(playbackID, captureID)
	if err != nil {
		return AudioProbeResult{}, fmt.Errorf("打开音频设备失败：%w", err)
	}
	defer dev.Close()

	var captureBytes atomic.Uint64
	var playbackCalls atomic.Uint64
	var peak atomic.Uint32

	if err := dev.Start(func(pcm []byte) {
		captureBytes.Add(uint64(len(pcm)))
		var local uint32
		for offset := 0; offset+1 < len(pcm); offset += 2 {
			sample := int32(int16(binary.LittleEndian.Uint16(pcm[offset:])))
			if sample < 0 {
				sample = -sample
			}
			if uint32(sample) > local {
				local = uint32(sample)
			}
		}
		for prev := peak.Load(); local > prev && !peak.CompareAndSwap(prev, local); prev = peak.Load() {
		}
	}, func(out []byte) int {
		playbackCalls.Add(1)
		clear(out)
		return len(out)
	}); err != nil {
		return AudioProbeResult{}, fmt.Errorf("启动音频自检失败：%w", err)
	}

	timer := time.NewTimer(duration)
	select {
	case <-ctx.Done():
		timer.Stop()
		_ = dev.Stop()
		return AudioProbeResult{}, ctx.Err()
	case <-timer.C:
	}
	if err := dev.Stop(); err != nil {
		return AudioProbeResult{}, fmt.Errorf("停止音频自检失败：%w", err)
	}

	totalBytes := captureBytes.Load()
	if totalBytes == 0 || playbackCalls.Load() == 0 {
		return AudioProbeResult{}, errors.New("未收到音频设备回调，请检查麦克风和扬声器")
	}
	frames := totalBytes / desktopmedia.FrameBytes
	if frames == 0 {
		frames = 1
	}
	p := peak.Load()
	silent := p == 0
	msg := fmt.Sprintf("音频就绪：采集帧 %d，峰值 %d", frames, p)
	if silent {
		msg = fmt.Sprintf("未检测到麦克风信号（采集帧 %d，峰值 0）", frames)
	}
	return AudioProbeResult{
		CaptureFrames: frames,
		CapturePeak:   p,
		Silent:        silent,
		Message:       msg,
	}, nil
}

const desktopPrefsVersion = 1

type desktopAudioPrefs struct {
	Version    int    `json:"version"`
	PlaybackID string `json:"playback_id,omitempty"`
	CaptureID  string `json:"capture_id,omitempty"`
}

func defaultDesktopPrefsPath() string {
	appData := strings.TrimSpace(os.Getenv("APPDATA"))
	if !filepath.IsAbs(appData) {
		dir, err := os.UserConfigDir()
		if err != nil || !filepath.IsAbs(dir) {
			return ""
		}
		appData = dir
	}
	return filepath.Join(appData, "MDD", "desktop-prefs.json")
}

func loadDesktopAudioPrefs(path string) (desktopAudioPrefs, error) {
	if strings.TrimSpace(path) == "" {
		return desktopAudioPrefs{Version: desktopPrefsVersion}, nil
	}
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return desktopAudioPrefs{Version: desktopPrefsVersion}, nil
	}
	if err != nil {
		return desktopAudioPrefs{}, err
	}
	if !info.Mode().IsRegular() || info.Size() > 8192 {
		return desktopAudioPrefs{}, errors.New("invalid desktop-prefs.json file")
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return desktopAudioPrefs{}, err
	}
	var prefs desktopAudioPrefs
	if err := json.Unmarshal(data, &prefs); err != nil {
		return desktopAudioPrefs{}, err
	}
	return prefs, nil
}

func saveDesktopAudioPrefs(path string, prefs desktopAudioPrefs) error {
	path = strings.TrimSpace(path)
	if path == "" {
		return errors.New("desktop-prefs.json path is empty")
	}
	prefs.Version = desktopPrefsVersion
	prefs.PlaybackID = strings.TrimSpace(prefs.PlaybackID)
	prefs.CaptureID = strings.TrimSpace(prefs.CaptureID)
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	payload, err := json.MarshalIndent(prefs, "", "  ")
	if err != nil {
		return err
	}
	payload = append(payload, '\n')
	tmp, err := os.CreateTemp(dir, ".desktop-prefs-*.tmp")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpName)
		}
	}()
	if _, err := tmp.Write(payload); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpName, path); err != nil {
		return err
	}
	cleanup = false
	return nil
}
