// Package signaling owns Core's dedicated call-scoped /v1/signaling/ws
// endpoint, single-use 30 s signaling grants, fixed host-offerer glare
// prevention, structured bidirectional relay_only SDP/ICE sanitization, and
// independent peer_encryption_required enforcement.
package signaling

import (
	"errors"
	"net"
	"strings"

	"github.com/lovitus/mdd-sim-gateway/go-runtime/agentlink"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/telephony"
)

// SDPResult returns the sanitized SDP together with extracted ICE credentials.
type SDPResult struct {
	SDP               string
	ICEUfrag          string
	ICEPwd            string
	CandidatesKept    int
	CandidatesDropped int
}

// SanitizeSDP validates size/line bounds (<= 32 KiB, <= 256 lines), extracts
// ICE ufrag/pwd, and under relay_only applies structured bidirectional
// sanitization:
//   - Drops ALL non-relay candidates (host, srflx, prflx, .local, FQDN);
//   - Verifies remaining typ relay candidate IPs against allowedRelayIPs (when provided);
//   - Scrubs raddr/rport to RFC 8839 0.0.0.0:9 (IPv4) or :::9 (IPv6);
//   - Neutralizes o=, c= (0.0.0.0 / ::), m=audio 9, strips a=remote-candidates,
//     and ensures a=rtcp-mux.
func SanitizeSDP(rawSDP string, privacy telephony.MediaPrivacyPolicy, allowedRelayIPs map[string]struct{}) (SDPResult, error) {
	if len(rawSDP) == 0 || len(rawSDP) > agentlink.MaxMediaSignalSDPBytes {
		return SDPResult{}, errors.New("SDP empty or exceeds 32 KiB limit")
	}
	normalized := strings.ReplaceAll(rawSDP, "\r\n", "\n")
	lines := strings.Split(normalized, "\n")
	if len(lines) > agentlink.MaxMediaSignalSDPLines {
		return SDPResult{}, errors.New("SDP exceeds 256 line limit")
	}

	relayOnly := privacy == telephony.MediaPrivacyRelayOnly
	out := make([]string, 0, len(lines)+1)
	var ufrag, pwd string
	kept, dropped := 0, 0
	hasAudioMedia := false
	hasRTCPMux := false

	for _, line := range lines {
		line = strings.TrimRight(line, "\r")
		if line == "" {
			continue
		}
		if strings.HasPrefix(line, "a=ice-ufrag:") {
			ufrag = strings.TrimSpace(strings.TrimPrefix(line, "a=ice-ufrag:"))
		} else if strings.HasPrefix(line, "a=ice-pwd:") {
			pwd = strings.TrimSpace(strings.TrimPrefix(line, "a=ice-pwd:"))
		} else if line == "a=rtcp-mux" {
			hasRTCPMux = true
		}

		if strings.HasPrefix(line, "m=audio ") {
			hasAudioMedia = true
			if relayOnly {
				parts := strings.Fields(line)
				if len(parts) >= 4 {
					parts[1] = "9" // RFC 8839 neutralized media port
					line = strings.Join(parts, " ")
				}
			}
			out = append(out, line)
			continue
		}

		if relayOnly {
			if strings.HasPrefix(line, "o=") {
				parts := strings.Fields(line)
				if len(parts) >= 6 {
					parts[4] = "IP4"
					parts[5] = "0.0.0.0"
					line = strings.Join(parts, " ")
				}
				out = append(out, line)
				continue
			}
			if strings.HasPrefix(line, "c=") {
				parts := strings.Fields(line)
				if len(parts) >= 3 {
					if parts[1] == "IP6" {
						parts[2] = "::"
					} else {
						parts[1] = "IP4"
						parts[2] = "0.0.0.0"
					}
					line = strings.Join(parts, " ")
				}
				out = append(out, line)
				continue
			}
			if strings.HasPrefix(line, "a=remote-candidates:") || strings.HasPrefix(line, "a=rtcp:") {
				continue
			}
			if strings.HasPrefix(line, "a=candidate:") {
				candVal := strings.TrimPrefix(line, "a=")
				sanitized, keep, err := SanitizeCandidate(candVal, privacy, allowedRelayIPs)
				if err != nil || !keep {
					dropped++
					continue
				}
				kept++
				out = append(out, "a="+sanitized)
				continue
			}
		} else if strings.HasPrefix(line, "a=candidate:") {
			kept++
		}
		out = append(out, line)
	}

	if ufrag == "" || pwd == "" {
		return SDPResult{}, errors.New("SDP missing ice-ufrag or ice-pwd")
	}
	if relayOnly && hasAudioMedia && !hasRTCPMux {
		out = append(out, "a=rtcp-mux")
	}

	return SDPResult{
		SDP:               strings.Join(out, "\r\n") + "\r\n",
		ICEUfrag:          ufrag,
		ICEPwd:            pwd,
		CandidatesKept:    kept,
		CandidatesDropped: dropped,
	}, nil
}

// SanitizeCandidate validates one ICE candidate line (<= 1 KiB, no CRLF).
// Under relay_only:
//   - Drops any candidate that is not "typ relay" (host, srflx, prflx);
//   - Drops any .local / non-literal FQDN connection address;
//   - If allowedRelayIPs is non-empty, requires the candidate IP to match an
//     active verified TURN relay IP;
//   - Scrubs raddr/rport to RFC 8839 "raddr 0.0.0.0 rport 9" (IPv4) or
//     "raddr :: rport 9" (IPv6), zeroing any leaked residential IP/port.
func SanitizeCandidate(raw string, privacy telephony.MediaPrivacyPolicy, allowedRelayIPs map[string]struct{}) (string, bool, error) {
	if len(raw) == 0 || len(raw) > agentlink.MaxMediaSignalCandidateBytes || strings.ContainsAny(raw, "\r\n") {
		return "", false, errors.New("invalid ICE candidate length or newline")
	}
	trimmed := strings.TrimSpace(raw)
	if strings.HasPrefix(trimmed, "a=") {
		trimmed = strings.TrimPrefix(trimmed, "a=")
	}
	if !strings.HasPrefix(trimmed, "candidate:") {
		return "", false, errors.New("ICE candidate must start with candidate:")
	}

	fields := strings.Fields(trimmed)
	// RFC 8839 minimum: candidate:<foundation> <component> <transport> <priority> <connection-address> <port> typ <type>
	if len(fields) < 8 || fields[6] != "typ" {
		return "", false, errors.New("malformed ICE candidate syntax")
	}

	if privacy != telephony.MediaPrivacyRelayOnly {
		return trimmed, true, nil
	}

	connAddr := fields[4]
	candType := strings.ToLower(fields[7])
	if candType != "relay" {
		return "", false, nil
	}
	// Reject mDNS (.local) or FQDN connection addresses.
	ip := net.ParseIP(connAddr)
	if ip == nil {
		return "", false, nil
	}
	if len(allowedRelayIPs) > 0 {
		if _, ok := allowedRelayIPs[ip.String()]; !ok {
			return "", false, nil
		}
	}

	// Reconstruct base 8 fields + scrubbed raddr/rport + safe extension attributes.
	rebuilt := make([]string, 0, len(fields)+4)
	rebuilt = append(rebuilt, fields[:8]...)
	maskedRaddr := "0.0.0.0"
	if ip.To4() == nil {
		maskedRaddr = "::"
	}
	rebuilt = append(rebuilt, "raddr", maskedRaddr, "rport", "9")

	for i := 8; i+1 < len(fields); i += 2 {
		key := strings.ToLower(fields[i])
		val := fields[i+1]
		switch key {
		case "raddr", "rport":
			// Always replaced with RFC 8839 neutral values above.
			continue
		case "generation", "ufrag", "network-id", "network-cost", "tcptype":
			rebuilt = append(rebuilt, key, val)
		default:
			// Drop unknown extension attributes under relay_only to prevent leaks.
			continue
		}
	}

	return strings.Join(rebuilt, " "), true, nil
}
