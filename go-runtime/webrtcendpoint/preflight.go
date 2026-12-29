package webrtcendpoint

import (
	"crypto/sha256"
	"encoding/binary"
	"math"
)

// PreflightEvidence captures M55 challenge-bound RTP audio verification proof.
// ICE "connected" alone is NEVER sufficient for preflight readiness.
type PreflightEvidence struct {
	Challenge             string `json:"challenge"`
	UplinkRTPFrames       uint64 `json:"uplink_rtp_frames"`
	DownlinkRTPFrames     uint64 `json:"downlink_rtp_frames"`
	ChallengeMatchedCount uint64 `json:"challenge_matched_count"`
	SelectedLocalType     string `json:"selected_local_type,omitempty"`
	SelectedRemoteType    string `json:"selected_remote_type,omitempty"`
	Ready                 bool   `json:"ready"`
}

// challengeFrequencyHz maps an opaque challenge string deterministically to an
// in-band G.711 tone frequency between 600 Hz and 2200 Hz (at 50 Hz steps so
// 20 ms 160-sample windows contain an exact integer number of cycles for crisp
// Goertzel detection even after G.711 µ-law/A-law companding).
func challengeFrequencyHz(challenge string) float64 {
	sum := sha256.Sum256([]byte("mdd-m55-preflight-v1:" + challenge))
	bucket := int(binary.BigEndian.Uint16(sum[:2]) % 32) // 0..31
	return 600.0 + float64(bucket)*50.0
}

// SynthesizeChallengeFrame generates one 320-byte 8 kHz mono S16LE 20 ms PCM
// frame containing the challenge-bound acoustic tone for M55 RTP preflight.
func SynthesizeChallengeFrame(challenge string, frameSeq uint32) []byte {
	freq := challengeFrequencyHz(challenge)
	buf := make([]byte, PCM8kFrameBytes)
	baseSample := uint64(frameSeq) * 160
	const amplitude = 12000.0
	for i := 0; i < 160; i++ {
		t := float64(baseSample+uint64(i)) / 8000.0
		sample := int16(amplitude * math.Sin(2*math.Pi*freq*t))
		binary.LittleEndian.PutUint16(buf[i*2:], uint16(sample))
	}
	return buf
}

// VerifyChallengeFrame checks whether a received 320-byte 8 kHz S16LE PCM frame
// carries non-silent acoustic energy concentrated at the challenge's exact
// frequency (via Goertzel DFT energy ratio), rejecting silence, random noise,
// and tones from a mismatched challenge.
func VerifyChallengeFrame(challenge string, pcm320 []byte) bool {
	if challenge == "" || len(pcm320) != PCM8kFrameBytes {
		return false
	}
	freq := challengeFrequencyHz(challenge)
	const n = 160
	const sampleRate = 8000.0

	var totalEnergy float64
	k := freq * float64(n) / sampleRate
	omega := 2.0 * math.Pi * k / float64(n)
	coeff := 2.0 * math.Cos(omega)

	var sPrev, sPrev2 float64
	for i := 0; i < n; i++ {
		x := float64(int16(binary.LittleEndian.Uint16(pcm320[i*2:]))) / 32768.0
		totalEnergy += x * x
		s := x + coeff*sPrev - sPrev2
		sPrev2 = sPrev
		sPrev = s
	}
	if totalEnergy < 0.5 { // rejects digital silence & tiny quantization noise
		return false
	}
	// Normalized single-bin power vs total frame energy (Parseval's theorem:
	// two symmetric bins +/-k carry N*E/2 each, so targetPower/(N/2) ~ totalEnergy).
	targetPower := (sPrev2*sPrev2 + sPrev*sPrev - coeff*sPrev*sPrev2) / (float64(n) / 2.0)
	return targetPower/totalEnergy >= 0.65
}
