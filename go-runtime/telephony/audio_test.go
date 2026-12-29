package telephony

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"math"
	"sync"
	"testing"
)

func TestAudioFormatValidationAndFrameBytes(t *testing.T) {
	f8 := PCM8kMono20ms()
	if err := f8.Validate(); err != nil {
		t.Fatalf("PCM8kMono20ms.Validate() = %v", err)
	}
	if f8.FrameSamples() != 160 || f8.FrameBytes() != 320 {
		t.Fatalf("8kHz format samples=%d bytes=%d, want 160/320", f8.FrameSamples(), f8.FrameBytes())
	}

	f16 := PCM16kMono20ms()
	if err := f16.Validate(); err != nil {
		t.Fatalf("PCM16kMono20ms.Validate() = %v", err)
	}
	if f16.FrameSamples() != 320 || f16.FrameBytes() != 640 {
		t.Fatalf("16kHz format samples=%d bytes=%d, want 320/640", f16.FrameSamples(), f16.FrameBytes())
	}

	invalid := []AudioFormat{
		{SampleRateHz: 48000, Channels: 1, Encoding: EncodingPCMS16LE, FrameDurationMS: 20},
		{SampleRateHz: 8000, Channels: 2, Encoding: EncodingPCMS16LE, FrameDurationMS: 20},
		{SampleRateHz: 8000, Channels: 1, Encoding: "pcm_f32le", FrameDurationMS: 20},
		{SampleRateHz: 16000, Channels: 1, Encoding: EncodingPCMS16LE, FrameDurationMS: 10},
		{},
	}
	for i, fmtCfg := range invalid {
		if err := fmtCfg.Validate(); !errors.Is(err, ErrInvalidAudioFormat) {
			t.Fatalf("case %d: Validate(%+v) = %v, want ErrInvalidAudioFormat", i, fmtCfg, err)
		}
		if fmtCfg.FrameBytes() != 0 {
			t.Fatalf("case %d: invalid format FrameBytes() = %d, want 0", i, fmtCfg.FrameBytes())
		}
	}
}

type stubAudioEndpoint struct {
	format   AudioFormat
	uplink   []byte
	downlink []byte
	closed   bool
}

func (s *stubAudioEndpoint) Format() AudioFormat { return s.format }
func (s *stubAudioEndpoint) ReadUplinkFrame(ctx context.Context) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	cp := make([]byte, len(s.uplink))
	copy(cp, s.uplink)
	return cp, nil
}
func (s *stubAudioEndpoint) WriteDownlinkFrame(pcm []byte) error {
	s.downlink = append(s.downlink[:0], pcm...)
	return nil
}
func (s *stubAudioEndpoint) Close() error {
	s.closed = true
	return nil
}

func TestAudioEndpointContract(t *testing.T) {
	var ep AudioEndpoint = &stubAudioEndpoint{
		format: PCM8kMono20ms(),
		uplink: make([]byte, FrameBytes8kHz),
	}
	if ep.Format() != PCM8kMono20ms() {
		t.Fatalf("Format() = %+v", ep.Format())
	}
	frame, err := ep.ReadUplinkFrame(context.Background())
	if err != nil || len(frame) != FrameBytes8kHz {
		t.Fatalf("ReadUplinkFrame() = (%d bytes, %v)", len(frame), err)
	}
	if err := ep.WriteDownlinkFrame(frame); err != nil {
		t.Fatalf("WriteDownlinkFrame() = %v", err)
	}
	if err := ep.Close(); err != nil {
		t.Fatalf("Close() = %v", err)
	}
}

func generateSinePCM(sampleRate int, freqHz float64, amp float64, numSamples int) []byte {
	buf := make([]byte, numSamples*2)
	for i := 0; i < numSamples; i++ {
		v := amp * math.Sin(2.0*math.Pi*freqHz*float64(i)/float64(sampleRate))
		binary.LittleEndian.PutUint16(buf[i*2:i*2+2], uint16(clampS16(v)))
	}
	return buf
}

func decodePCM(pcm []byte) []float64 {
	n := len(pcm) / 2
	out := make([]float64, n)
	for i := 0; i < n; i++ {
		out[i] = float64(int16(binary.LittleEndian.Uint16(pcm[i*2 : i*2+2])))
	}
	return out
}

func computeSNRDB(ref, actual []float64) float64 {
	var sigPower, errPower float64
	for i := range ref {
		sigPower += ref[i] * ref[i]
		diff := actual[i] - ref[i]
		errPower += diff * diff
	}
	if errPower == 0 {
		return 120.0
	}
	return 10.0 * math.Log10(sigPower/errPower)
}

func TestResampler16k8kSineRoundTripSNR(t *testing.T) {
	freqs := []float64{400, 1000, 2500}
	const frames = 25 // 500 ms

	for _, freq := range freqs {
		t.Run("16k_to_8k_to_16k", func(t *testing.T) {
			r := NewResampler16k8k()
			in16 := generateSinePCM(SampleRate16kHz, freq, 20000, frames*FrameSamples16kHz)

			var roundTrip []byte
			for f := 0; f < frames; f++ {
				chunk16 := in16[f*FrameBytes16kHz : (f+1)*FrameBytes16kHz]
				down8, err := r.ConvertFrame(PCM16kMono20ms(), PCM8kMono20ms(), chunk16)
				if err != nil {
					t.Fatalf("frame %d 16k->8k failed: %v", f, err)
				}
				if len(down8) != FrameBytes8kHz {
					t.Fatalf("frame %d 8k len = %d, want %d", f, len(down8), FrameBytes8kHz)
				}
				up16, err := r.ConvertFrame(PCM8kMono20ms(), PCM16kMono20ms(), down8)
				if err != nil {
					t.Fatalf("frame %d 8k->16k failed: %v", f, err)
				}
				if len(up16) != FrameBytes16kHz {
					t.Fatalf("frame %d 16k len = %d, want %d", f, len(up16), FrameBytes16kHz)
				}
				roundTrip = append(roundTrip, up16...)
			}

			orig := decodePCM(in16)
			got := decodePCM(roundTrip)
			// Analytical round-trip group delay of symmetric 64-tap 2:1 + 1:2 FIR is 62 samples @ 16 kHz.
			const delay16k = 62
			const settle = 256
			snr := computeSNRDB(orig[settle:len(orig)-delay16k], got[settle+delay16k:])
			if snr < 55.0 {
				t.Fatalf("freq=%.0f Hz 16k->8k->16k SNR = %.2f dB, want >= 55 dB", freq, snr)
			}
		})

		t.Run("8k_to_16k_to_8k", func(t *testing.T) {
			r := NewResampler16k8k()
			in8 := generateSinePCM(SampleRate8kHz, freq, 20000, frames*FrameSamples8kHz)

			var roundTrip []byte
			for f := 0; f < frames; f++ {
				chunk8 := in8[f*FrameBytes8kHz : (f+1)*FrameBytes8kHz]
				up16, err := r.Upsample8kTo16k(chunk8)
				if err != nil {
					t.Fatalf("frame %d 8k->16k failed: %v", f, err)
				}
				down8, err := r.Downsample16kTo8k(up16)
				if err != nil {
					t.Fatalf("frame %d 16k->8k failed: %v", f, err)
				}
				roundTrip = append(roundTrip, down8...)
			}

			orig := decodePCM(in8)
			got := decodePCM(roundTrip)
			// Analytical round-trip group delay is 31 samples @ 8 kHz.
			const delay8k = 31
			const settle = 128
			snr := computeSNRDB(orig[settle:len(orig)-delay8k], got[settle+delay8k:])
			if snr < 55.0 {
				t.Fatalf("freq=%.0f Hz 8k->16k->8k SNR = %.2f dB, want >= 55 dB", freq, snr)
			}
		})
	}
}

func TestResampler16k8kAliasRejectionAndAntiImaging(t *testing.T) {
	// Above 8 kHz Nyquist (4 kHz), out-of-band tones must be strongly attenuated
	// before decimation so they do not alias into the voiceband.
	stopbandFreqs := []float64{4500, 5500, 6500, 7200}
	const amp = 20000.0
	const frames = 20

	for _, freq := range stopbandFreqs {
		r := NewResampler16k8k()
		in16 := generateSinePCM(SampleRate16kHz, freq, amp, frames*FrameSamples16kHz)
		out8, err := r.Downsample16kTo8k(in16)
		if err != nil {
			t.Fatalf("Downsample16kTo8k(%.0f Hz) = %v", freq, err)
		}
		samples := decodePCM(out8)
		steady := samples[128:]
		var sumSq float64
		for _, s := range steady {
			sumSq += s * s
		}
		outRMS := math.Sqrt(sumSq / float64(len(steady)))
		inRMS := amp / math.Sqrt2
		attenuationDB := 20.0 * math.Log10(inRMS/math.Max(outRMS, 1e-9))
		if attenuationDB < 55.0 {
			t.Fatalf("stopband tone %.0f Hz alias attenuation = %.2f dB (outRMS=%.2f), want >= 55 dB", freq, attenuationDB, outRMS)
		}
	}

	// Verify 8k->16k interpolation suppresses the 7000 Hz spectral image of a 1000 Hz tone.
	r := NewResampler16k8k()
	in8 := generateSinePCM(SampleRate8kHz, 1000, amp, frames*FrameSamples8kHz)
	out16, err := r.Upsample8kTo16k(in8)
	if err != nil {
		t.Fatalf("Upsample8kTo16k failed: %v", err)
	}
	steady16 := decodePCM(out16)[256:]
	dftMag := func(sig []float64, freqHz float64) float64 {
		var re, im float64
		for i, s := range sig {
			angle := 2.0 * math.Pi * freqHz * float64(i) / SampleRate16kHz
			re += s * math.Cos(angle)
			im -= s * math.Sin(angle)
		}
		return math.Hypot(re, im)
	}
	fundamental := dftMag(steady16, 1000.0)
	image := dftMag(steady16, 7000.0)
	imageSuppressionDB := 20.0 * math.Log10(fundamental/math.Max(image, 1e-9))
	if imageSuppressionDB < 55.0 {
		t.Fatalf("8k->16k image suppression at 7 kHz = %.2f dB, want >= 55 dB", imageSuppressionDB)
	}
}

func TestResampler16k8kFrameBoundaryContinuityAndDCBalance(t *testing.T) {
	// Multi-tone signal across 30 consecutive 20 ms frames must produce the
	// exact same bytes as contiguous single-buffer processing (zero boundary discontinuities).
	const frames = 30
	n16 := frames * FrameSamples16kHz
	sig16 := make([]byte, n16*2)
	for i := 0; i < n16; i++ {
		v := 9000.0*math.Sin(2.0*math.Pi*637.0*float64(i)/SampleRate16kHz) +
			7000.0*math.Sin(2.0*math.Pi*1913.0*float64(i)/SampleRate16kHz) +
			4000.0*math.Sin(2.0*math.Pi*5800.0*float64(i)/SampleRate16kHz)
		binary.LittleEndian.PutUint16(sig16[i*2:i*2+2], uint16(clampS16(v)))
	}

	wholeResampler := NewResampler16k8k()
	wholeDown, err := wholeResampler.Downsample16kTo8k(sig16)
	if err != nil {
		t.Fatalf("whole Downsample16kTo8k: %v", err)
	}
	wholeUp, err := wholeResampler.Upsample8kTo16k(wholeDown)
	if err != nil {
		t.Fatalf("whole Upsample8kTo16k: %v", err)
	}

	framedResampler := NewResampler16k8k()
	var framedDown, framedUp []byte
	for f := 0; f < frames; f++ {
		d, err := framedResampler.Downsample16kTo8k(sig16[f*FrameBytes16kHz : (f+1)*FrameBytes16kHz])
		if err != nil {
			t.Fatalf("frame %d down: %v", f, err)
		}
		u, err := framedResampler.Upsample8kTo16k(d)
		if err != nil {
			t.Fatalf("frame %d up: %v", f, err)
		}
		framedDown = append(framedDown, d...)
		framedUp = append(framedUp, u...)
	}

	if !bytes.Equal(wholeDown, framedDown) {
		t.Fatal("20ms framed 16k->8k output diverged from contiguous stream (boundary discontinuity)")
	}
	if !bytes.Equal(wholeUp, framedUp) {
		t.Fatal("20ms framed 8k->16k output diverged from contiguous stream (boundary discontinuity)")
	}

	// Verify exact DC gain and zero even/odd polyphase ripple in steady state.
	dc8 := make([]byte, 4*FrameBytes8kHz)
	for i := 0; i < len(dc8)/2; i++ {
		binary.LittleEndian.PutUint16(dc8[i*2:i*2+2], uint16(int16(12345)))
	}
	rDC := NewResampler16k8k()
	upDC, err := rDC.Upsample8kTo16k(dc8)
	if err != nil {
		t.Fatalf("DC Upsample8kTo16k: %v", err)
	}
	for i := 200; i < len(upDC)/2; i++ {
		got := int16(binary.LittleEndian.Uint16(upDC[i*2 : i*2+2]))
		if got != 12345 {
			t.Fatalf("DC sample %d = %d, want 12345 (even/odd polyphase imbalance)", i, got)
		}
	}

	// Verify Reset restores bit-exact initial state.
	framedResampler.Reset()
	resetDown, err := framedResampler.Downsample16kTo8k(sig16[:FrameBytes16kHz])
	if err != nil {
		t.Fatalf("post-Reset Downsample16kTo8k: %v", err)
	}
	if !bytes.Equal(resetDown, wholeDown[:FrameBytes8kHz]) {
		t.Fatal("Reset did not restore clean initial resampler state")
	}
}

func TestResampler16k8kValidationClampingAndConcurrentFullDuplex(t *testing.T) {
	r := NewResampler16k8k()

	if _, err := r.Downsample16kTo8k([]byte{1, 2, 3}); !errors.Is(err, ErrInvalidPCMFrame) {
		t.Fatalf("misaligned 16k->8k err = %v, want ErrInvalidPCMFrame", err)
	}
	if _, err := r.Upsample8kTo16k([]byte{1}); !errors.Is(err, ErrInvalidPCMFrame) {
		t.Fatalf("misaligned 8k->16k err = %v, want ErrInvalidPCMFrame", err)
	}
	if _, err := r.ConvertFrame(PCM8kMono20ms(), PCM16kMono20ms(), make([]byte, 100)); !errors.Is(err, ErrInvalidPCMFrame) {
		t.Fatalf("wrong frame len err = %v, want ErrInvalidPCMFrame", err)
	}

	// Passthrough returns a defensive copy without aliasing input memory.
	src := generateSinePCM(SampleRate8kHz, 1000, 10000, FrameSamples8kHz)
	passthrough, err := r.ConvertFrame(PCM8kMono20ms(), PCM8kMono20ms(), src)
	if err != nil || !bytes.Equal(passthrough, src) {
		t.Fatalf("passthrough ConvertFrame failed: err=%v", err)
	}
	src[0] ^= 0xff
	if passthrough[0] == src[0] {
		t.Fatal("passthrough ConvertFrame aliased caller buffer")
	}

	// Verify clampS16 prevents int16 overflow wraparound.
	if clampS16(40000.6) != math.MaxInt16 || clampS16(-40000.6) != math.MinInt16 {
		t.Fatalf("clampS16 failed to saturate extremes")
	}

	// Concurrent full-duplex operation on one Resampler16k8k must be race-free.
	rDuplex := NewResampler16k8k()
	frame16 := generateSinePCM(SampleRate16kHz, 1000, 16000, FrameSamples16kHz)
	frame8 := generateSinePCM(SampleRate8kHz, 800, 16000, FrameSamples8kHz)

	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		for i := 0; i < 20; i++ {
			out, err := rDuplex.Downsample16kTo8k(frame16)
			if err != nil || len(out) != FrameBytes8kHz {
				t.Errorf("concurrent downsample failed: len=%d err=%v", len(out), err)
				return
			}
		}
	}()
	go func() {
		defer wg.Done()
		for i := 0; i < 20; i++ {
			out, err := rDuplex.Upsample8kTo16k(frame8)
			if err != nil || len(out) != FrameBytes16kHz {
				t.Errorf("concurrent upsample failed: len=%d err=%v", len(out), err)
				return
			}
		}
	}()
	wg.Wait()
}
