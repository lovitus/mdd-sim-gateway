package darwinmodem

import (
	"regexp"
	"strings"

	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/agentmodem"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/atparse"
)

var (
	numericIdentity = regexp.MustCompile(`(?:^|[^0-9])([0-9]{14,17})(?:[^0-9]|$)`)
	qccid           = regexp.MustCompile(`(?mi)^\s*\+QCCID:\s*([0-9]{18,22})\s*$`)
	cpinLine        = regexp.MustCompile(`(?mi)^\s*\+CPIN:\s*([^\r\n]+)\s*$`)

	parseIMSI         = atparse.ParseIMSI
	parseMSISDNs      = atparse.ParseMSISDNs
	parseRegistration = atparse.ParseRegistration
	parseOperator     = atparse.ParseOperator
	parseSignal       = atparse.ParseSignal
	parseRadio        = atparse.ParseRadio
	parseSMSC         = atparse.ParseSMSC
	bounded           = atparse.Bounded
)

func parseEquipmentID(value []byte) string {
	match := numericIdentity.FindSubmatch(value)
	if len(match) == 2 {
		return string(match[1])
	}
	return ""
}

func parseICCID(value []byte) string {
	match := qccid.FindSubmatch(value)
	if len(match) == 2 {
		return string(match[1])
	}
	return ""
}

func parsePINState(value []byte) string {
	match := cpinLine.FindSubmatch(value)
	if len(match) != 2 {
		return "unknown"
	}
	switch strings.ToUpper(strings.TrimSpace(string(match[1]))) {
	case "READY":
		return "not_required"
	case "SIM PIN":
		return "pin_required"
	case "SIM PUK":
		return "puk_required"
	default:
		return "other_lock"
	}
}

func simState(pin string) agentmodem.SIMState {
	switch pin {
	case "not_required":
		return agentmodem.SIMReady
	case "pin_required", "puk_required", "other_lock":
		return agentmodem.SIMLocked
	default:
		return agentmodem.SIMUnknown
	}
}

func firstInformationLine(value []byte, command string) string {
	for _, line := range strings.FieldsFunc(string(value), func(character rune) bool { return character == '\r' || character == '\n' }) {
		line = strings.TrimSpace(line)
		if line == "" || strings.EqualFold(line, command) || strings.EqualFold(line, "OK") {
			continue
		}
		return bounded(line, 256)
	}
	return ""
}
