package linuxmodem

import "github.com/lovitus/mdd-sim-gateway/go-runtime/internal/atparse"

var (
	parseIMSI         = atparse.ParseIMSI
	parseMSISDNs      = atparse.ParseMSISDNs
	parseRegistration = atparse.ParseRegistration
	parseOperator     = atparse.ParseOperator
	parseSignal       = atparse.ParseSignal
	parseRadio        = atparse.ParseRadio
	parseSMSC         = atparse.ParseSMSC
	bounded           = atparse.Bounded
)
