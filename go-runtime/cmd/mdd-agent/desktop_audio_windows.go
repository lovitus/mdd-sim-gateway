//go:build gui && windows

package main

import (
	"errors"
	"fmt"
	"strings"
	"sync"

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
		ctx:       ctx,
		playback:  *playback,
		capture:   *capture,
		rechunker: desktopmedia.NewRechunker(),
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
	mu        sync.Mutex
	ctx       *malgo.AllocatedContext
	playback  malgo.DeviceInfo
	capture   malgo.DeviceInfo
	rechunker *desktopmedia.Rechunker
	device    *malgo.Device
	started   bool
	closed    bool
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
				d.rechunker.Push(input, onCapture)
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
