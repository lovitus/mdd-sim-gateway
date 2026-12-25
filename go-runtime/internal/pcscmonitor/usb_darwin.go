//go:build darwin

package pcscmonitor

import "fmt"

func defaultProbeReaderUSB(pcsc pcscContext, readerName string) readerUSBMeta {
	attrs := queryDirectPCSCAttrs(pcsc, readerName)
	meta := readerUSBMeta{Serial: attrs.IFDSerial}
	if attrs.HasChannelID && attrs.ChannelID != 0 {
		if bus, devnum, ok := decodePCSCUSBChannel(attrs.ChannelID); ok {
			meta.PortPath = fmt.Sprintf("usb:%d-%d", bus, devnum)
		} else {
			meta.PortPath = fmt.Sprintf("usb:0x%08x", attrs.ChannelID)
		}
	} else if attrs.HasUnit {
		meta.PortPath = fmt.Sprintf("usb:unit%d", attrs.DeviceUnit)
	}
	return meta
}
