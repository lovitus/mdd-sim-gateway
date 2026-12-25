//go:build !linux && !windows && !darwin

package pcscmonitor

func defaultProbeReaderUSB(pcsc pcscContext, readerName string) readerUSBMeta {
	attrs := queryDirectPCSCAttrs(pcsc, readerName)
	return readerUSBMeta{Serial: attrs.IFDSerial}
}
