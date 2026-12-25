package pcscmonitor

import (
	"encoding/binary"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"github.com/ebfe/scard"
)

type readerUSBMeta struct {
	PortPath      string
	VendorProduct string
	Serial        string
}

type directPCSCAttrs struct {
	HasChannelID bool
	ChannelID    uint32
	HasUnit      bool
	DeviceUnit   uint32
	IFDSerial    string
}

type directPCSCConnector interface {
	Connect(reader string, mode scard.ShareMode, proto scard.Protocol) (*scard.Card, error)
}

// queryDirectPCSCAttrs reads IFD/reader metadata using SCARD_SHARE_DIRECT so it
// never powers, resets, or contends with an active SIM/eUICC card session.
func queryDirectPCSCAttrs(pcsc pcscContext, readerName string) directPCSCAttrs {
	connector, ok := pcsc.(directPCSCConnector)
	if !ok || connector == nil || strings.TrimSpace(readerName) == "" {
		return directPCSCAttrs{}
	}
	card, err := connector.Connect(readerName, scard.ShareDirect, scard.ProtocolUndefined)
	if err != nil || card == nil {
		return directPCSCAttrs{}
	}
	defer func() { _ = card.Disconnect(scard.LeaveCard) }()

	var attrs directPCSCAttrs
	if raw, err := card.GetAttrib(scard.AttrChannelId); err == nil && len(raw) >= 4 {
		attrs.HasChannelID = true
		attrs.ChannelID = binary.LittleEndian.Uint32(raw[:4])
	}
	if raw, err := card.GetAttrib(scard.AttrDeviceUnit); err == nil && len(raw) >= 4 {
		attrs.HasUnit = true
		attrs.DeviceUnit = binary.LittleEndian.Uint32(raw[:4])
	}
	if raw, err := card.GetAttrib(scard.AttrVendorIfdSerialNo); err == nil && len(raw) > 0 {
		attrs.IFDSerial = sanitizeUSBText(string(raw), 128)
	}
	return attrs
}

// decodePCSCUSBChannel parses the PC/SC-Lite USB SCARD_ATTR_CHANNEL_ID format:
// 0x0020BBBB where high byte is USB bus and low byte is USB device address.
func decodePCSCUSBChannel(channelID uint32) (bus, devnum int, ok bool) {
	if (channelID >> 16) != 0x0020 {
		return 0, 0, false
	}
	bus = int((channelID >> 8) & 0xff)
	devnum = int(channelID & 0xff)
	if bus == 0 || devnum == 0 {
		return 0, 0, false
	}
	return bus, devnum, true
}

func lookupLinuxSysfsUSB(sysRoot string, attrs directPCSCAttrs) readerUSBMeta {
	meta := readerUSBMeta{Serial: attrs.IFDSerial}
	if sysRoot == "" {
		return meta
	}
	usbRoot := filepath.Join(filepath.Clean(sysRoot), "bus", "usb", "devices")
	entries, err := os.ReadDir(usbRoot)
	if err != nil {
		return meta
	}

	readTrim := func(dir, name string) string {
		raw, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			return ""
		}
		return strings.TrimSpace(string(raw))
	}

	readDeviceMeta := func(devName string) readerUSBMeta {
		dir := filepath.Join(usbRoot, devName)
		vid := strings.ToLower(readTrim(dir, "idVendor"))
		pid := strings.ToLower(readTrim(dir, "idProduct"))
		vp := ""
		if len(vid) == 4 && len(pid) == 4 {
			vp = vid + ":" + pid
		}
		serial := sanitizeUSBText(readTrim(dir, "serial"), 128)
		if serial == "" {
			serial = attrs.IFDSerial
		}
		return readerUSBMeta{
			PortPath:      sanitizeUSBText("usb:"+devName, 128),
			VendorProduct: sanitizeUSBText(vp, 32),
			Serial:        serial,
		}
	}

	if attrs.HasChannelID {
		if bus, devnum, ok := decodePCSCUSBChannel(attrs.ChannelID); ok {
			for _, entry := range entries {
				name := entry.Name()
				if strings.Contains(name, ":") {
					continue
				}
				dir := filepath.Join(usbRoot, name)
				b, err1 := strconv.Atoi(readTrim(dir, "busnum"))
				d, err2 := strconv.Atoi(readTrim(dir, "devnum"))
				if err1 == nil && err2 == nil && b == bus && d == devnum {
					return readDeviceMeta(name)
				}
			}
			meta.PortPath = fmt.Sprintf("usb:%d-%d", bus, devnum)
			return meta
		}
	}

	// Single-CCID fallback when AttrChannelId is unavailable: only bind if exactly
	// one physical USB device exposes a CCID interface (class 0x0b).
	ccidParents := make(map[string]struct{})
	for _, entry := range entries {
		name := entry.Name()
		if !strings.Contains(name, ":") {
			continue
		}
		if strings.EqualFold(readTrim(filepath.Join(usbRoot, name), "bInterfaceClass"), "0b") {
			parent := strings.SplitN(name, ":", 2)[0]
			if parent != "" {
				ccidParents[parent] = struct{}{}
			}
		}
	}
	if len(ccidParents) == 1 {
		for parent := range ccidParents {
			return readDeviceMeta(parent)
		}
	}
	return meta
}

var (
	winVIDPIDRe     = regexp.MustCompile(`(?i)VID_([0-9a-f]{4})&PID_([0-9a-f]{4})`)
	winUSBRootRe    = regexp.MustCompile(`(?i)USBROOT\((\d+)\)`)
	winUSBPortRe    = regexp.MustCompile(`(?i)USB\((\d+)\)`)
	winLocInfoRe    = regexp.MustCompile(`(?i)Port_#(\d+)\.Hub_#(\d+)`)
	winReaderUnitRe = regexp.MustCompile(`\s+(\d+)$`)
)

// parseWindowsUSBInstanceID extracts vendor:product and hardware serial (if any)
// from a Windows PnP Device Instance ID such as:
//   - USB\VID_2CE3&PID_9563\5&1A2B3C4D&0&3   -> vp="2ce3:9563", serial="" (synthetic)
//   - USB\VID_072F&PID_90CC\AC12345678       -> vp="072f:90cc", serial="AC12345678"
func parseWindowsUSBInstanceID(instanceID string) (vendorProduct, serial string) {
	if m := winVIDPIDRe.FindStringSubmatch(instanceID); len(m) == 3 {
		vendorProduct = strings.ToLower(m[1] + ":" + m[2])
	}
	parts := strings.Split(strings.TrimSpace(instanceID), `\`)
	if len(parts) >= 3 {
		leaf := strings.TrimSpace(parts[len(parts)-1])
		// Windows inserts '&' into synthetic instance IDs when the USB descriptor
		// lacks a hardware iSerialNumber (or for composite MI_xx child interfaces).
		if leaf != "" && !strings.ContainsRune(leaf, '&') {
			serial = sanitizeUSBText(leaf, 128)
		}
	}
	return vendorProduct, serial
}

// parseWindowsLocationPaths turns SPDRP_LOCATION_PATHS entries like
// "PCIROOT(0)#PCI(1400)#USBROOT(0)#USB(3)#USB(2)#USBMI(0)" into "usb:0-3.2".
func parseWindowsLocationPaths(paths []string) string {
	for _, raw := range paths {
		rootMatch := winUSBRootRe.FindStringSubmatch(raw)
		portMatches := winUSBPortRe.FindAllStringSubmatch(raw, -1)
		if len(rootMatch) == 2 && len(portMatches) > 0 {
			ports := make([]string, 0, len(portMatches))
			for _, pm := range portMatches {
				if len(pm) == 2 {
					ports = append(ports, pm[1])
				}
			}
			return sanitizeUSBText("usb:"+rootMatch[1]+"-"+strings.Join(ports, "."), 128)
		}
	}
	return ""
}

// parseWindowsLocationInfo parses SPDRP_LOCATION_INFORMATION such as
// "Port_#0003.Hub_#0001" into "usb:hub1-port3".
func parseWindowsLocationInfo(locInfo string) string {
	m := winLocInfoRe.FindStringSubmatch(locInfo)
	if len(m) != 3 {
		return ""
	}
	port, err1 := strconv.Atoi(m[1])
	hub, err2 := strconv.Atoi(m[2])
	if err1 != nil || err2 != nil {
		return ""
	}
	return fmt.Sprintf("usb:hub%d-port%d", hub, port)
}

type windowsPnPReaderCandidate struct {
	InstanceID    string
	FriendlyName  string
	Description   string
	LocationPaths []string
	LocationInfo  string
}

// matchWindowsPnPReader deterministically resolves a Windows PC/SC reader name
// against currently present SmartCardReader PnP devices using name matching
// plus optional AttrDeviceUnit / trailing ordinal disambiguation.
func matchWindowsPnPReader(readerName string, attrs directPCSCAttrs, candidates []windowsPnPReaderCandidate) readerUSBMeta {
	meta := readerUSBMeta{Serial: attrs.IFDSerial}
	if len(candidates) == 0 {
		return meta
	}
	sorted := append([]windowsPnPReaderCandidate(nil), candidates...)
	sort.Slice(sorted, func(i, j int) bool {
		return strings.ToLower(sorted[i].InstanceID) < strings.ToLower(sorted[j].InstanceID)
	})

	baseName := strings.TrimSpace(readerName)
	unitIndex := -1
	if attrs.HasUnit {
		unitIndex = int(attrs.DeviceUnit)
	}
	if m := winReaderUnitRe.FindStringSubmatch(baseName); len(m) == 2 {
		if parsed, err := strconv.Atoi(m[1]); err == nil && unitIndex < 0 {
			unitIndex = parsed
		}
		baseName = strings.TrimSpace(baseName[:len(baseName)-len(m[0])])
	}
	baseLower := strings.ToLower(baseName)

	matches := make([]windowsPnPReaderCandidate, 0, len(sorted))
	for _, cand := range sorted {
		fn := strings.ToLower(strings.TrimSpace(cand.FriendlyName))
		desc := strings.ToLower(strings.TrimSpace(cand.Description))
		if baseLower != "" && ((fn != "" && (strings.Contains(baseLower, fn) || strings.Contains(fn, baseLower))) ||
			(desc != "" && (strings.Contains(baseLower, desc) || strings.Contains(desc, baseLower)))) {
			matches = append(matches, cand)
		}
	}
	if len(matches) == 0 {
		matches = sorted
	}

	var chosen *windowsPnPReaderCandidate
	if len(matches) == 1 {
		chosen = &matches[0]
	} else if unitIndex >= 0 && unitIndex < len(matches) {
		chosen = &matches[unitIndex]
	}
	if chosen == nil {
		return meta
	}
	vp, serial := parseWindowsUSBInstanceID(chosen.InstanceID)
	portPath := parseWindowsLocationPaths(chosen.LocationPaths)
	if portPath == "" {
		portPath = parseWindowsLocationInfo(chosen.LocationInfo)
	}
	if serial == "" {
		serial = attrs.IFDSerial
	}
	return readerUSBMeta{
		PortPath:      portPath,
		VendorProduct: vp,
		Serial:        serial,
	}
}

func sanitizeUSBText(raw string, maxLen int) string {
	trimmed := strings.TrimRight(strings.TrimSpace(raw), "\x00")
	if trimmed == "" {
		return ""
	}
	var b strings.Builder
	for _, r := range trimmed {
		if r < 0x20 || r == 0x7f {
			continue
		}
		b.WriteRune(r)
		if b.Len() >= maxLen {
			break
		}
	}
	return strings.TrimSpace(b.String())
}
