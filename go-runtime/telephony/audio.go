package telephony

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"sync"
)

const (
	// EncodingPCMS16LE is signed 16-bit little-endian linear PCM.
	EncodingPCMS16LE = "pcm_s16le"

	// SampleRate8kHz is MDD's standard narrowband PCM sample rate.
	SampleRate8kHz = 8000
	// SampleRate16kHz is wideband / PhoneLink PCM sample rate.
	SampleRate16kHz = 16000

	// MonoChannels is the sole supported channel count for voice PCM seams.
	MonoChannels = 1

	// StandardFrameDurationMS is the fixed 20 ms ptime frame size.
	StandardFrameDurationMS = 20

	// BytesPerSampleS16LE is 2 bytes per mono S16LE sample.
	BytesPerSampleS16LE = 2

	// FrameSamples8kHz is 160 samples (20 ms @ 8 kHz).
	FrameSamples8kHz = 160
	// FrameBytes8kHz is 320 bytes (20 ms @ 8 kHz mono S16LE).
	FrameBytes8kHz = FrameSamples8kHz * BytesPerSampleS16LE

	// FrameSamples16kHz is 320 samples (20 ms @ 16 kHz).
	FrameSamples16kHz = 320
	// FrameBytes16kHz is 640 bytes (20 ms @ 16 kHz mono S16LE).
	FrameBytes16kHz = FrameSamples16kHz * BytesPerSampleS16LE
)

var (
	// ErrInvalidAudioFormat indicates an unsupported PCM audio format.
	ErrInvalidAudioFormat = errors.New("invalid telephony audio format")
	// ErrInvalidPCMFrame indicates a PCM payload whose length does not match
	// sample alignment or frame requirements.
	ErrInvalidPCMFrame = errors.New("invalid pcm frame length")
)

// AudioFormat explicitly describes the PCM wire contract across carrier,
// desktop, Android, WebRTC, and PhoneLink audio seams so 8 kHz (320 B) and
// 16 kHz (640 B) frames are never silently reinterpreted.
type AudioFormat struct {
	SampleRateHz    int    `json:"sample_rate_hz"`
	Channels        int    `json:"channels"`
	Encoding        string `json:"encoding"`
	FrameDurationMS int    `json:"frame_duration_ms"`
}

// PCM8kMono20ms returns MDD's canonical 8 kHz mono S16LE 20 ms AudioFormat (320 bytes).
func PCM8kMono20ms() AudioFormat {
	return AudioFormat{
		SampleRateHz:    SampleRate8kHz,
		Channels:        MonoChannels,
		Encoding:        EncodingPCMS16LE,
		FrameDurationMS: StandardFrameDurationMS,
	}
}

// PCM16kMono20ms returns MDD's canonical 16 kHz mono S16LE 20 ms AudioFormat (640 bytes).
func PCM16kMono20ms() AudioFormat {
	return AudioFormat{
		SampleRateHz:    SampleRate16kHz,
		Channels:        MonoChannels,
		Encoding:        EncodingPCMS16LE,
		FrameDurationMS: StandardFrameDurationMS,
	}
}

// Validate checks that AudioFormat matches one of the supported MDD PCM profiles
// (8000 Hz or 16000 Hz, 1 channel, "pcm_s16le", 20 ms frames).
func (f AudioFormat) Validate() error {
	if f.SampleRateHz != SampleRate8kHz && f.SampleRateHz != SampleRate16kHz {
		return fmt.Errorf("%w: unsupported sample_rate_hz %d", ErrInvalidAudioFormat, f.SampleRateHz)
	}
	if f.Channels != MonoChannels {
		return fmt.Errorf("%w: unsupported channels %d", ErrInvalidAudioFormat, f.Channels)
	}
	if f.Encoding != EncodingPCMS16LE {
		return fmt.Errorf("%w: unsupported encoding %q", ErrInvalidAudioFormat, f.Encoding)
	}
	if f.FrameDurationMS != StandardFrameDurationMS {
		return fmt.Errorf("%w: unsupported frame_duration_ms %d", ErrInvalidAudioFormat, f.FrameDurationMS)
	}
	return nil
}

// FrameSamples returns the number of mono samples per frame (160 @ 8 kHz,
// 320 @ 16 kHz), or 0 if the format is invalid.
func (f AudioFormat) FrameSamples() int {
	if err := f.Validate(); err != nil {
		return 0
	}
	return (f.SampleRateHz * f.FrameDurationMS) / 1000
}

// FrameBytes returns the exact byte length of one PCM frame (320 @ 8 kHz,
// 640 @ 16 kHz), or 0 if the format is invalid.
func (f AudioFormat) FrameBytes() int {
	return f.FrameSamples() * f.Channels * BytesPerSampleS16LE
}

// AudioEndpoint decouples carrier call legs from client audio transports
// (local WASAPI/Android audio, Core WSS PCM relay, or WebRTC P2P/TURN).
type AudioEndpoint interface {
	Format() AudioFormat
	ReadUplinkFrame(ctx context.Context) ([]byte, error)
	WriteDownlinkFrame(pcm []byte) error
	Close() error
}

// Polyphase FIR design parameters for bidirectional 16 kHz <-> 8 kHz resampling:
//   - Even-length symmetric Type-II linear-phase FIR (N = 64 taps, L = 32 taps
//     per polyphase branch) so even and odd phase sums are equal by symmetry
//     (zero DC ripple during 1:2 interpolation).
//   - Cutoff frequency fc = 3500 Hz at fs = 16000 Hz (Nyquist of 8 kHz = 4000 Hz).
//   - Kaiser window beta = 6.0 (~63 dB stopband attenuation, <0.01 dB passband
//     ripple across the 300-3000 Hz voiceband).
//   - Total round-trip group delay: exactly 62 samples @ 16 kHz (31 samples @ 8 kHz).
const (
	resamplerTotalTaps      = 64
	resamplerPhaseTaps      = resamplerTotalTaps / 2
	resamplerCutoffHz       = 3500.0
	resamplerHighRateHz     = 16000.0
	resamplerKaiserBeta     = 6.0
	resamplerDownInputAlign = 4 // 2 S16LE samples @ 16 kHz -> 1 sample @ 8 kHz
	resamplerUpInputAlign   = 2 // 1 S16LE sample @ 8 kHz -> 2 samples @ 16 kHz
)

var (
	// decimPhaseEven holds h[2j] and decimPhaseOdd holds h[2j+1] for 16k -> 8k.
	decimPhaseEven [resamplerPhaseTaps]float64
	decimPhaseOdd  [resamplerPhaseTaps]float64

	// interpPhase0 holds 2*h[2j] and interpPhase1 holds 2*h[2j+1] for 8k -> 16k.
	interpPhase0 [resamplerPhaseTaps]float64
	interpPhase1 [resamplerPhaseTaps]float64
)

func init() {
	var coeffs [resamplerTotalTaps]float64
	fcNorm := resamplerCutoffHz / resamplerHighRateHz
	center := float64(resamplerTotalTaps-1) / 2.0
	denomI0 := besselI0(resamplerKaiserBeta)

	var sum float64
	for n := 0; n < resamplerTotalTaps; n++ {
		x := float64(n) - center
		var sinc float64
		if x == 0 {
			sinc = 2.0 * fcNorm
		} else {
			sinc = math.Sin(2.0*math.Pi*fcNorm*x) / (math.Pi * x)
		}
		normPos := (2.0*float64(n))/float64(resamplerTotalTaps-1) - 1.0
		arg := 1.0 - normPos*normPos
		if arg < 0 {
			arg = 0
		}
		window := besselI0(resamplerKaiserBeta*math.Sqrt(arg)) / denomI0
		coeffs[n] = sinc * window
		sum += coeffs[n]
	}

	// Normalize to exact unity DC gain. Because coeffs is symmetric with even
	// length, the even-tap sum and odd-tap sum are each exactly 0.5.
	for n := 0; n < resamplerTotalTaps; n++ {
		coeffs[n] /= sum
	}
	for j := 0; j < resamplerPhaseTaps; j++ {
		decimPhaseEven[j] = coeffs[2*j]
		decimPhaseOdd[j] = coeffs[2*j+1]
		interpPhase0[j] = 2.0 * coeffs[2*j]
		interpPhase1[j] = 2.0 * coeffs[2*j+1]
	}
}

// besselI0 computes the modified Bessel function of the first kind I_0(x).
func besselI0(x float64) float64 {
	halfX := x / 2.0
	sum := 1.0
	term := 1.0
	for k := 1; k <= 32; k++ {
		ratio := halfX / float64(k)
		term *= ratio * ratio
		sum += term
		if term <= 1e-16*sum {
			break
		}
	}
	return sum
}

// Resampler16k8k is a stateful, anti-aliased, bidirectional 16 kHz <-> 8 kHz
// mono S16LE polyphase FIR converter. Downsample and upsample maintain
// independent filter history buffers so full-duplex audio streams preserve
// continuity across 20 ms frame boundaries without boundary clicks or
// discontinuities.
type Resampler16k8k struct {
	downMu       sync.Mutex
	downEvenHist [resamplerPhaseTaps]float64
	downOddHist  [resamplerPhaseTaps]float64
	downPos      int

	upMu   sync.Mutex
	upHist [resamplerPhaseTaps]float64
	upPos  int
}

// NewResampler16k8k creates a zero-initialized bidirectional 16 kHz <-> 8 kHz
// polyphase FIR resampler.
func NewResampler16k8k() *Resampler16k8k {
	return &Resampler16k8k{}
}

// Reset clears both decimation and interpolation filter histories so the
// resampler can be reused cleanly for a new media session.
func (r *Resampler16k8k) Reset() {
	r.downMu.Lock()
	clear(r.downEvenHist[:])
	clear(r.downOddHist[:])
	r.downPos = 0
	r.downMu.Unlock()

	r.upMu.Lock()
	clear(r.upHist[:])
	r.upPos = 0
	r.upMu.Unlock()
}

// Downsample16kTo8k converts mono S16LE PCM from 16 kHz to 8 kHz using a
// stateful 64-tap (~3.5 kHz cutoff) anti-aliasing polyphase FIR decimator.
// Input length must be a multiple of 4 bytes (e.g., 640 bytes -> 320 bytes).
func (r *Resampler16k8k) Downsample16kTo8k(pcm16k []byte) ([]byte, error) {
	if len(pcm16k)%resamplerDownInputAlign != 0 {
		return nil, fmt.Errorf("%w: 16k->8k input length %d must be a multiple of %d bytes", ErrInvalidPCMFrame, len(pcm16k), resamplerDownInputAlign)
	}
	if len(pcm16k) == 0 {
		return nil, nil
	}

	outSamples := len(pcm16k) / resamplerDownInputAlign
	out := make([]byte, outSamples*BytesPerSampleS16LE)

	r.downMu.Lock()
	defer r.downMu.Unlock()

	for m := 0; m < outSamples; m++ {
		off := m * resamplerDownInputAlign
		xEven := float64(int16(binary.LittleEndian.Uint16(pcm16k[off : off+2])))
		xOdd := float64(int16(binary.LittleEndian.Uint16(pcm16k[off+2 : off+4])))

		r.downEvenHist[r.downPos] = xEven
		r.downOddHist[r.downPos] = xOdd

		var acc float64
		idx := r.downPos
		for j := 0; j < resamplerPhaseTaps; j++ {
			acc += decimPhaseEven[j]*r.downOddHist[idx] + decimPhaseOdd[j]*r.downEvenHist[idx]
			idx--
			if idx < 0 {
				idx = resamplerPhaseTaps - 1
			}
		}

		r.downPos++
		if r.downPos == resamplerPhaseTaps {
			r.downPos = 0
		}

		binary.LittleEndian.PutUint16(out[m*2:m*2+2], uint16(clampS16(acc)))
	}

	return out, nil
}

// Upsample8kTo16k converts mono S16LE PCM from 8 kHz to 16 kHz using a
// stateful 64-tap (~3.5 kHz cutoff) anti-imaging polyphase FIR interpolator.
// Input length must be a multiple of 2 bytes (e.g., 320 bytes -> 640 bytes).
func (r *Resampler16k8k) Upsample8kTo16k(pcm8k []byte) ([]byte, error) {
	if len(pcm8k)%resamplerUpInputAlign != 0 {
		return nil, fmt.Errorf("%w: 8k->16k input length %d must be a multiple of %d bytes", ErrInvalidPCMFrame, len(pcm8k), resamplerUpInputAlign)
	}
	if len(pcm8k) == 0 {
		return nil, nil
	}

	inSamples := len(pcm8k) / resamplerUpInputAlign
	out := make([]byte, inSamples*2*BytesPerSampleS16LE)

	r.upMu.Lock()
	defer r.upMu.Unlock()

	for m := 0; m < inSamples; m++ {
		x := float64(int16(binary.LittleEndian.Uint16(pcm8k[m*2 : m*2+2])))
		r.upHist[r.upPos] = x

		var acc0, acc1 float64
		idx := r.upPos
		for j := 0; j < resamplerPhaseTaps; j++ {
			s := r.upHist[idx]
			acc0 += interpPhase0[j] * s
			acc1 += interpPhase1[j] * s
			idx--
			if idx < 0 {
				idx = resamplerPhaseTaps - 1
			}
		}

		r.upPos++
		if r.upPos == resamplerPhaseTaps {
			r.upPos = 0
		}

		outOff := m * 4
		binary.LittleEndian.PutUint16(out[outOff:outOff+2], uint16(clampS16(acc0)))
		binary.LittleEndian.PutUint16(out[outOff+2:outOff+4], uint16(clampS16(acc1)))
	}

	return out, nil
}

// ConvertFrame validates one exact 20 ms frame in format `from` and converts
// it into format `to`. Identical valid formats return a defensive copy.
func (r *Resampler16k8k) ConvertFrame(from, to AudioFormat, pcm []byte) ([]byte, error) {
	if err := from.Validate(); err != nil {
		return nil, err
	}
	if err := to.Validate(); err != nil {
		return nil, err
	}
	if len(pcm) != from.FrameBytes() {
		return nil, fmt.Errorf("%w: got %d bytes, want %d bytes for %d Hz", ErrInvalidPCMFrame, len(pcm), from.FrameBytes(), from.SampleRateHz)
	}
	if from == to {
		cp := make([]byte, len(pcm))
		copy(cp, pcm)
		return cp, nil
	}
	if from.SampleRateHz == SampleRate16kHz && to.SampleRateHz == SampleRate8kHz {
		return r.Downsample16kTo8k(pcm)
	}
	return r.Upsample8kTo16k(pcm)
}

func clampS16(v float64) int16 {
	rounded := math.Round(v)
	if rounded > math.MaxInt16 {
		return math.MaxInt16
	}
	if rounded < math.MinInt16 {
		return math.MinInt16
	}
	return int16(rounded)
}
