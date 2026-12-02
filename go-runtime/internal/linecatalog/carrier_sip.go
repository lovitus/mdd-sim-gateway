package linecatalog

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strings"
)

// CarrierSIPProfile holds automatic SIP presentation defaults for carriers
// whose IMS core requires explicit access-network presentation when the user
// leaves the corresponding line.IMS fields blank.
type CarrierSIPProfile struct {
	AccessNetworkInfo string
	AccessType        string
	UserEqualsPhone   bool
}

// CarrierSIPDefaults ports the retired control/app/config.py carrier_sip_defaults
// logic to Go, extended to all UK PLMNs (MCC 234/235) alongside Free France
// (208-15). Uncharacterised carriers return a zero value.
func CarrierSIPDefaults(mcc, mnc, imsi, cardID string) CarrierSIPProfile {
	effMCC, shortMNC := resolveCarrierPLMN(mcc, mnc, imsi)
	var paniCountry, accessType string
	var userEqualsPhone bool
	switch {
	case effMCC == "234" || effMCC == "235":
		paniCountry = "GB"
		accessType = "wlan1"
		userEqualsPhone = effMCC == "234" && shortMNC == "10"
	case effMCC == "208" && shortMNC == "15":
		paniCountry = "FR"
		accessType = "wlan1"
	default:
		return CarrierSIPProfile{}
	}

	plmnSeed := effMCC
	if shortMNC != "" {
		plmnSeed = effMCC + "-" + shortMNC
	}
	seed := firstCarrierSeed(cardID, imsi, plmnSeed)
	sum := sha256.Sum256([]byte("mdd-pani:" + seed))
	var node [6]byte
	copy(node[:], sum[:6])
	node[0] = (node[0] | 0x02) & 0xfe // locally administered unicast BSSID
	return CarrierSIPProfile{
		AccessNetworkInfo: fmt.Sprintf("IEEE-802.11; i-wlan-node-id=%q;country=%s", hex.EncodeToString(node[:]), paniCountry),
		AccessType:        accessType,
		UserEqualsPhone:   userEqualsPhone,
	}
}

func DefaultUserEqualsPhone(mcc, mnc, imsi string) bool {
	return CarrierSIPDefaults(mcc, mnc, imsi, "").UserEqualsPhone
}

func resolveCarrierPLMN(mcc, mnc, imsi string) (string, string) {
	mcc = strings.TrimSpace(mcc)
	mnc = strings.TrimSpace(mnc)
	imsi = strings.TrimSpace(imsi)
	if mcc == "" && digitsBetween(imsi, 5, 18) {
		mcc = imsi[:3]
	}
	if digitsBetween(mcc, 1, 3) && len(mcc) < 3 {
		mcc = strings.Repeat("0", 3-len(mcc)) + mcc
	}
	if mnc == "" && digitsBetween(imsi, 5, 18) {
		switch {
		case mcc == "234" && strings.HasPrefix(imsi, "23410"):
			mnc = "10"
		case mcc == "208" && strings.HasPrefix(imsi, "20815"):
			mnc = "15"
		}
	}
	shortMNC := ""
	if digitsBetween(mnc, 1, 3) {
		shortMNC = strings.TrimLeft(mnc, "0")
		if shortMNC == "" {
			shortMNC = "0"
		}
	}
	return mcc, shortMNC
}

func firstCarrierSeed(values ...string) string {
	for _, value := range values {
		if value = strings.TrimSpace(value); value != "" {
			return value
		}
	}
	return ""
}
