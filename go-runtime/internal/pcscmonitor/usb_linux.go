//go:build linux

package pcscmonitor

func defaultProbeReaderUSB(pcsc pcscContext, readerName string) readerUSBMeta {
	attrs := queryDirectPCSCAttrs(pcsc, readerName)
	return lookupLinuxSysfsUSB("/sys", attrs)
}
