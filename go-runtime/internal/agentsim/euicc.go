package agentsim

import (
	"context"
	"crypto/tls"
	"encoding/asn1"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/damonto/euicc-go/apdu"
	"github.com/damonto/euicc-go/bertlv"
	"github.com/damonto/euicc-go/http/rootci"
	"github.com/damonto/euicc-go/lpa"
	sgp22 "github.com/damonto/euicc-go/v2"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/agentlink"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/netguard"
	xproxy "golang.org/x/net/proxy"
)

var euiccInitialize = []byte{0x80, 0xAA, 0x00, 0x00, 0x0A, 0xA9, 0x08, 0x81, 0x00, 0x82, 0x01, 0x01, 0x83, 0x01, 0x07}

var errEUICCApplicationNotFound = errors.New("eUICC application not found")

const defaultSMDSAddress = "lpa.ds.gsma.com"

var (
	estkProductAID = mustDecodeAID("A06573746B6D65FFFFFFFFFFFF6D6774")
	estkSE0AID     = mustDecodeAID("A06573746B6D65FFFF4953442D522030")
	estkSE1AID     = mustDecodeAID("A06573746B6D65FFFF4953442D522031")
)

type secureElement struct {
	id    string
	label string
	aid   []byte
	fact  *agentlink.EUICCFact
}

func mustDecodeAID(value string) []byte {
	decoded, err := hex.DecodeString(value)
	if err != nil {
		panic(err)
	}
	return decoded
}

// inspectSecureElements follows OpenEUICC's bounded vendor rule: only a card
// exposing the eSTK product application is probed for the two documented
// vendor ISD-R AIDs. Other cards retain the standard single-AID path.
func inspectSecureElements(ctx context.Context, card Card) ([]secureElement, error) {
	if channelGuardFromContext(ctx) == nil {
		ctx = withChannelCloseFail(ctx, nil)
	}
	estk, err := supportsAID(ctx, card, estkProductAID)
	if err != nil {
		return nil, err
	}
	if !estk {
		fact, err := inspectEUICCDetails(ctx, card, nil, true)
		if fact == nil && errors.Is(err, errEUICCApplicationNotFound) {
			return []secureElement{}, nil
		}
		if fact == nil {
			return nil, err
		}
		return []secureElement{{fact: fact}}, err
	}
	candidates := []secureElement{
		{id: "se0", label: "SE1", aid: estkSE0AID},
		{id: "se1", label: "SE2", aid: estkSE1AID},
	}
	result := make([]secureElement, 0, len(candidates))
	var failures []error
	seen := make(map[string]struct{}, len(candidates))
	for _, candidate := range candidates {
		if isChannelPoisoned(ctx) {
			failures = append(failures, errEUICCChannelPoisoned)
			break
		}
		supported, err := supportsAID(ctx, card, candidate.aid)
		if err != nil {
			failures = append(failures, err)
			if errors.Is(err, errEUICCChannelPoisoned) || isChannelPoisoned(ctx) {
				break
			}
			continue
		}
		if !supported {
			continue
		}
		fact, err := inspectEUICCDetails(ctx, card, candidate.aid, true)
		if errors.Is(err, errEUICCChannelPoisoned) || isChannelPoisoned(ctx) {
			failures = append(failures, err)
			break
		}
		if fact == nil {
			failures = append(failures, err)
			continue
		}
		if _, duplicate := seen[fact.EID]; duplicate {
			return nil, errors.New("eSTK secure elements returned duplicate EIDs")
		}
		seen[fact.EID] = struct{}{}
		candidate.aid = append([]byte(nil), candidate.aid...)
		candidate.fact = fact
		result = append(result, candidate)
		if err != nil {
			failures = append(failures, err)
		}
	}
	if len(result) == 0 {
		if len(failures) == 0 {
			return nil, errors.New("eSTK exposes no readable secure elements")
		}
		return nil, errors.Join(failures...)
	}
	return result, errors.Join(failures...)
}

func supportsAID(ctx context.Context, card Card, aid []byte) (bool, error) {
	channel := newEUICCCardChannel(ctx, card, nil)
	logical, err := channel.OpenLogicalChannel(aid)
	if err != nil {
		if errors.Is(err, errEUICCApplicationNotFound) {
			return false, nil
		}
		return false, err
	}
	if err := channel.CloseLogicalChannel(logical); err != nil {
		return false, err
	}
	return true, nil
}

// inspectEUICC performs only read-only ES10 operations on the Card already
// owned by this attachment session. A partial EID remains useful when profile
// enumeration fails, while ProfilesAvailable prevents treating that failure
// as an empty eUICC.
func inspectEUICC(ctx context.Context, card Card) (fact *agentlink.EUICCFact, err error) {
	return inspectEUICCDetails(ctx, card, nil, true)
}

func inspectEUICCWithAID(ctx context.Context, card Card, aid []byte) (fact *agentlink.EUICCFact, err error) {
	// Operation admission needs current identity/profiles, not extra metadata
	// reads that could consume its timeout or delay the user's operation.
	return inspectEUICCDetails(ctx, card, aid, false)
}

func inspectEUICCDetails(ctx context.Context, card Card, aid []byte, includeInfo bool) (fact *agentlink.EUICCFact, err error) {
	defer func() {
		if recovered := recover(); recovered != nil {
			err = fmt.Errorf("eUICC library panic: %v", recovered)
		}
	}()
	channel := newEUICCCardChannel(ctx, card, nil)
	client, err := lpa.New(&lpa.Options{
		Channel: channel,
		AID:     append([]byte(nil), aid...),
		Logger:  slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	if err != nil {
		return nil, err
	}
	defer func() { err = errors.Join(err, client.Close()) }()
	eidBytes, err := client.EID()
	if err != nil {
		return nil, err
	}
	eid := hex.EncodeToString(eidBytes)
	if len(eid) != 32 || !numeric(eid) {
		return nil, errors.New("eUICC returned an invalid EID")
	}
	fact = &agentlink.EUICCFact{EID: eid, InventoryRefresh: true, Profiles: []agentlink.EUICCProfileFact{}}
	profiles, err := client.ListProfile(nil, nil)
	if err != nil {
		return fact, err
	}
	for _, profile := range profiles {
		if profile == nil {
			return fact, errors.New("eUICC returned an empty profile record")
		}
		iccid := profile.ICCID.String()
		if iccid == "" || !numeric(iccid) {
			return fact, errors.New("eUICC returned an invalid profile ICCID")
		}
		state := agentlink.EUICCProfileState(profile.ProfileState.String())
		if state != agentlink.EUICCProfileEnabled && state != agentlink.EUICCProfileDisabled {
			return fact, errors.New("eUICC returned an invalid profile state")
		}
		if !validProfileText(profile.ProfileNickname) || !validProfileText(profile.ServiceProviderName) ||
			!validProfileText(profile.ProfileName) {
			return fact, errors.New("eUICC returned invalid profile display metadata")
		}
		fact.Profiles = append(fact.Profiles, agentlink.EUICCProfileFact{
			ICCID: iccid, State: state, Nickname: profile.ProfileNickname,
			ServiceProviderName: profile.ServiceProviderName, ProfileName: profile.ProfileName,
		})
	}
	sort.Slice(fact.Profiles, func(left, right int) bool { return fact.Profiles[left].ICCID < fact.Profiles[right].ICCID })
	for index := 1; index < len(fact.Profiles); index++ {
		if fact.Profiles[index-1].ICCID == fact.Profiles[index].ICCID {
			return fact, errors.New("eUICC returned duplicate profile ICCIDs")
		}
	}
	fact.ProfilesAvailable = true
	fact.ProfileManagement = true
	fact.ProfileDeletion = true
	fact.SoftDelete = true
	fact.ProfileDownload = true
	fact.ProfileDiscovery = true
	fact.NotificationInventory = true
	fact.NotificationDelivery = true
	fact.NotificationRemoval = true
	if includeInfo {
		fact.Info = inspectEUICCInfo(ctx, client)
	}
	return fact, nil
}

func inspectEUICCInfo(ctx context.Context, client *lpa.Client) *agentlink.EUICCInfoFact {
	info := &agentlink.EUICCInfoFact{}
	if ctx.Err() != nil {
		return info
	}
	if addresses, err := client.EUICCConfiguredAddresses(); err == nil && addresses != nil && validProfileText(addresses.DefaultSMDPAddress) {
		info.AddressesAvailable = true
		info.DefaultSMDPAddress = addresses.DefaultSMDPAddress
	}
	if ctx.Err() != nil {
		return info
	}
	if raw, err := client.EUICCInfo2(); err == nil {
		info.FreeNVMBytes, info.MemoryAvailable = euiccFreeNVM(raw)
	}
	return info
}

// SGP.22 EUICCInfo2 [4] contains the ETSI extended-resource TLVs.
// lpac euicc/es10c_ex.c maps its inner 0x82 to freeNonVolatileMemory.
// Reuse the standard ASN.1 decoder for lengths; never interpret absence as 0.
func euiccFreeNVM(info *bertlv.TLV) (uint64, bool) {
	if info == nil {
		return 0, false
	}
	resource := info.First(bertlv.Tag{0x84})
	if resource == nil {
		return 0, false
	}
	data := resource.Value
	var value uint64
	found := false
	for len(data) > 0 {
		var raw asn1.RawValue
		rest, err := asn1.Unmarshal(data, &raw)
		if err != nil {
			return 0, false
		}
		data = rest
		if raw.Class != asn1.ClassContextSpecific || raw.Tag != 2 {
			continue
		}
		if found || raw.IsCompound || len(raw.Bytes) == 0 || len(raw.Bytes) > 8 {
			return 0, false
		}
		for _, octet := range raw.Bytes {
			value = value<<8 | uint64(octet)
		}
		if value > (1<<53)-1 {
			return 0, false
		}
		found = true
	}
	return value, found
}

type listAllNotificationsRequest struct{}

func (*listAllNotificationsRequest) CardResponse() *sgp22.ListNotificationResponse {
	return new(sgp22.ListNotificationResponse)
}

func (*listAllNotificationsRequest) MarshalBERTLV() (*bertlv.TLV, error) {
	// SGP.22 defines an omitted profileManagementOperation search criterion as
	// "all notifications". euicc-go's public helper adds a four-event filter,
	// which would hide newer notification event types.
	return bertlv.NewChildren(bertlv.ContextSpecific.Constructed(40)), nil
}

func listEUICCNotifications(ctx context.Context, card Card, aid []byte) (result []agentlink.EUICCNotificationEntry, err error) {
	defer func() {
		if recovered := recover(); recovered != nil {
			err = fmt.Errorf("eUICC library panic: %v", recovered)
		}
	}()
	client, err := lpa.New(&lpa.Options{
		Channel: newEUICCCardChannel(ctx, card, nil),
		AID:     append([]byte(nil), aid...), Timeout: 55 * time.Second,
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	if err != nil {
		return nil, err
	}
	defer func() { err = errors.Join(err, client.Close()) }()
	response, err := sgp22.InvokeAPDU(client.APDU, &listAllNotificationsRequest{})
	if err != nil {
		return nil, err
	}
	if len(response.NotificationList) > 128 {
		return nil, errors.New("eUICC returned too many notifications")
	}
	result = make([]agentlink.EUICCNotificationEntry, 0, len(response.NotificationList))
	for _, notification := range response.NotificationList {
		if notification == nil || notification.ProfileManagementOperation == 255 {
			return nil, errors.New("eUICC returned an invalid notification")
		}
		entry := agentlink.EUICCNotificationEntry{
			SequenceNumber: int64(notification.SequenceNumber),
			Event:          notificationEventName(notification.ProfileManagementOperation),
			ICCID:          notification.ICCID.String(), Address: strings.TrimSpace(notification.Address),
		}
		if entry.Validate() != nil {
			return nil, errors.New("eUICC returned invalid notification metadata")
		}
		result = append(result, entry)
	}
	return result, nil
}

func notificationEventName(event sgp22.NotificationEvent) string {
	switch event {
	case 0:
		return "install"
	case 1, 4:
		return "enable"
	case 2, 5:
		return "disable"
	case 3, 6:
		return "delete"
	case 7:
		return "rpm"
	default:
		return fmt.Sprintf("event-%d", event)
	}
}

func discoverEUICCProfiles(ctx context.Context, card Card, request agentlink.EUICCDiscoveryRequest,
	aid []byte, httpClient *http.Client) (effective string, result []agentlink.EUICCDiscoveryEntry, err error) {
	defer func() {
		if recovered := recover(); recovered != nil {
			err = fmt.Errorf("eUICC library panic: %v", recovered)
		}
	}()
	effective, address, err := normalizeSMDSAddress(request.SMDS)
	if err != nil {
		return "", nil, err
	}
	client, err := lpa.New(&lpa.Options{
		Channel: newEUICCCardChannel(ctx, card, nil),
		AID:     append([]byte(nil), aid...), Timeout: 55 * time.Second,
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	if err != nil {
		return "", nil, err
	}
	defer func() { err = errors.Join(err, client.Close()) }()
	if httpClient != nil {
		client.HTTP.Client = httpClient
	}
	entries, err := discoverWithClient(client, address, request.IMEI)
	if err != nil {
		return "", nil, err
	}
	if len(entries) > 64 {
		return "", nil, errors.New("SM-DS returned too many discovery entries")
	}
	result = make([]agentlink.EUICCDiscoveryEntry, 0, len(entries))
	for _, entry := range entries {
		if entry == nil {
			return "", nil, errors.New("SM-DS returned an empty discovery entry")
		}
		item := agentlink.EUICCDiscoveryEntry{EventID: entry.EventID, RSPServerAddress: entry.Address}
		probe := agentlink.EUICCDiscoveryResponse{
			OperationID: request.OperationID, SessionGeneration: request.SessionGeneration,
			EID: request.EID, SMDS: effective, Entries: []agentlink.EUICCDiscoveryEntry{item},
		}
		if probe.ValidateFor(request) != nil {
			return "", nil, errors.New("SM-DS returned an invalid discovery entry")
		}
		result = append(result, item)
	}
	return effective, result, nil
}

type discoveryAuthenticateServerRequest struct {
	TransactionID []byte
	Signed1       *bertlv.TLV
	Signature1    *bertlv.TLV
	UsedIssuer    *bertlv.TLV
	Certificate   *bertlv.TLV
	IMEI          sgp22.IMEI
}

func (request *discoveryAuthenticateServerRequest) CardResponse() *sgp22.ES9AuthenticateClientRequest {
	return &sgp22.ES9AuthenticateClientRequest{TransactionID: request.TransactionID}
}

func (request *discoveryAuthenticateServerRequest) MarshalBERTLV() (*bertlv.TLV, error) {
	tac := []byte{0x35, 0x29, 0x06, 0x11}
	if len(request.IMEI) != 0 {
		if len(request.IMEI) < 4 {
			return nil, errors.New("invalid encoded IMEI")
		}
		tac = request.IMEI[:4]
	}
	deviceChildren := []*bertlv.TLV{
		bertlv.NewValue(bertlv.ContextSpecific.Primitive(0), tac),
		bertlv.NewChildren(bertlv.ContextSpecific.Constructed(1)),
	}
	if len(request.IMEI) != 0 {
		deviceChildren = append(deviceChildren,
			bertlv.NewValue(bertlv.ContextSpecific.Primitive(2), request.IMEI))
	}
	return bertlv.NewChildren(
		bertlv.ContextSpecific.Constructed(56), request.Signed1, request.Signature1,
		request.UsedIssuer, request.Certificate,
		bertlv.NewChildren(bertlv.ContextSpecific.Constructed(0),
			bertlv.NewChildren(bertlv.ContextSpecific.Constructed(1), deviceChildren...)),
	), nil
}

func discoverWithClient(client *lpa.Client, address *url.URL, imei string) ([]*sgp22.EventEntry, error) {
	response, err := client.InitiateAuthentication(address)
	if err != nil {
		return nil, err
	}
	encodedIMEI, err := sgp22.NewIMEI(imei)
	if err != nil {
		return nil, err
	}
	cardResponse, err := sgp22.InvokeAPDU(client.APDU, &discoveryAuthenticateServerRequest{
		TransactionID: response.TransactionID, Signed1: response.Signed1, Signature1: response.Signature1,
		UsedIssuer: response.UsedIssuer, Certificate: response.Certificate, IMEI: encodedIMEI,
	})
	if err != nil {
		return nil, err
	}
	remote, err := sgp22.InvokeHTTP(client.HTTP, address, &sgp22.ES11AuthenticateClientRequest{
		ES9AuthenticateClientRequest: cardResponse,
	})
	if err != nil {
		return nil, err
	}
	return remote.EventEntries, nil
}

func normalizeSMDSAddress(value string) (string, *url.URL, error) {
	value = strings.TrimSpace(value)
	if value == "" {
		value = defaultSMDSAddress
	}
	raw := value
	if !strings.Contains(raw, "://") {
		raw = "https://" + raw
	}
	address, err := url.Parse(raw)
	if err != nil || address.Scheme != "https" || address.Hostname() == "" || address.User != nil ||
		address.RawQuery != "" || address.Fragment != "" || address.Opaque != "" ||
		address.Path != "" && address.Path != "/" {
		return "", nil, errors.New("invalid SM-DS address")
	}
	address.Path = ""
	return address.Host, address, nil
}

func downloadEUICCProfile(ctx context.Context, card Card, request agentlink.EUICCDownloadRequest,
	aid []byte, onProgress func(agentlink.EUICCDownloadStage), onMetadata func(*agentlink.EUICCDownloadMetadata)) (err error) {
	defer func() {
		if recovered := recover(); recovered != nil {
			err = fmt.Errorf("eUICC library panic: %v", recovered)
		}
	}()
	var activation lpa.ActivationCode
	if err := activation.UnmarshalText([]byte(request.ActivationCode)); err != nil {
		return errors.New("invalid activation code")
	}
	if activation.SMDP == nil || activation.SMDP.Scheme != "https" || activation.SMDP.Hostname() == "" ||
		activation.SMDP.User != nil || activation.SMDP.RawQuery != "" || activation.SMDP.Fragment != "" ||
		activation.SMDP.Path != "" && activation.SMDP.Path != "/" {
		return errors.New("invalid SM-DP+ address")
	}
	activation.IMEI = request.IMEI
	activation.ConfirmationCode = request.ConfirmationCode
	return downloadEUICCProfileWithOptions(ctx, card, request, aid, nil, nil, onProgress, onMetadata)
}

// ProxySOCKS5 configures an ephemeral authenticated loopback SOCKS5 bridge
// owned by the caller for a single ES10 network operation. Direct fallback is
// strictly forbidden when ProxySOCKS5 is provided.
type ProxySOCKS5 struct {
	Address  string
	Username string
	Password string
}

// buildEUICCHTTPClient constructs an isolated HTTPS client preserving the GSMA
// Root CI trust store, public-URL/public-IP verification, and redirect refusal
// across both direct and SOCKS5-proxied paths.
func buildEUICCHTTPClient(timeout time.Duration, proxyCfg *ProxySOCKS5, customDial func(context.Context, string, string) (net.Conn, error)) (*http.Client, error) {
	if timeout <= 0 {
		timeout = 60 * time.Second
	}
	var dialFn func(context.Context, string, string) (net.Conn, error)
	switch {
	case customDial != nil:
		dialFn = customDial
	case proxyCfg != nil:
		addr := strings.TrimSpace(proxyCfg.Address)
		host, port, err := net.SplitHostPort(addr)
		if err != nil || port == "" {
			return nil, errors.New("eUICC proxy address must be loopback host:port")
		}
		ip := net.ParseIP(strings.Trim(host, "[]"))
		if ip == nil || !ip.IsLoopback() {
			return nil, errors.New("eUICC proxy address must be literal loopback")
		}
		var auth *xproxy.Auth
		if proxyCfg.Username != "" || proxyCfg.Password != "" {
			auth = &xproxy.Auth{User: proxyCfg.Username, Password: proxyCfg.Password}
		}
		socksDialer, err := xproxy.SOCKS5("tcp", addr, auth, &net.Dialer{Timeout: timeout, KeepAlive: 15 * time.Second})
		if err != nil {
			return nil, fmt.Errorf("initialize eUICC SOCKS5 proxy dialer: %w", err)
		}
		dialFn = func(ctx context.Context, network, targetAddr string) (net.Conn, error) {
			targetHost, targetPort, splitErr := net.SplitHostPort(targetAddr)
			if splitErr != nil || targetHost == "" || targetPort == "" {
				return nil, errors.New("invalid eUICC destination address")
			}
			// Verify destination is publicly routable before dialing via SOCKS5.
			if _, urlErr := netguard.ValidatePublicURL("https://" + net.JoinHostPort(targetHost, targetPort)); urlErr != nil {
				return nil, urlErr
			}
			ips, resolveErr := net.DefaultResolver.LookupIPAddr(ctx, targetHost)
			if resolveErr != nil || len(ips) == 0 {
				return nil, fmt.Errorf("resolve public eUICC destination %q: %w", targetHost, resolveErr)
			}
			var pinned string
			for _, candidate := range ips {
				if !netguard.IsPublicIP(candidate.IP) {
					return nil, errors.New("eUICC destination resolved to a non-public IP")
				}
				if pinned == "" {
					pinned = candidate.IP.String()
				}
			}
			if pinned == "" {
				return nil, errors.New("eUICC destination has no public IP")
			}
			pinnedAddr := net.JoinHostPort(pinned, targetPort)
			if cd, ok := socksDialer.(xproxy.ContextDialer); ok {
				return cd.DialContext(ctx, network, pinnedAddr)
			}
			type dialResult struct {
				conn net.Conn
				err  error
			}
			ch := make(chan dialResult, 1)
			go func() {
				conn, err := socksDialer.Dial(network, pinnedAddr)
				ch <- dialResult{conn: conn, err: err}
			}()
			select {
			case <-ctx.Done():
				go func() {
					if res := <-ch; res.conn != nil {
						_ = res.conn.Close()
					}
				}()
				return nil, ctx.Err()
			case res := <-ch:
				return res.conn, res.err
			}
		}
	default:
		dialFn = netguard.PublicDialer(timeout, nil)
	}
	transport := &http.Transport{
		Proxy:                 nil,
		DialContext:           dialFn,
		ForceAttemptHTTP2:     false,
		MaxIdleConns:          4,
		IdleConnTimeout:       30 * time.Second,
		TLSHandshakeTimeout:   15 * time.Second,
		ExpectContinueTimeout: 1 * time.Second,
		TLSClientConfig: &tls.Config{
			RootCAs:    rootci.TrustedRootCAs(),
			MinVersion: tls.VersionTLS12,
		},
	}
	return &http.Client{
		Timeout:   timeout,
		Transport: transport,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}, nil
}

func downloadEUICCProfileWithOptions(ctx context.Context, card Card, request agentlink.EUICCDownloadRequest, aid []byte,
	proxyCfg *ProxySOCKS5, onChannelCloseFail func(),
	onProgress func(agentlink.EUICCDownloadStage), onMetadata func(*agentlink.EUICCDownloadMetadata)) (err error) {
	defer func() {
		if recovered := recover(); recovered != nil {
			err = fmt.Errorf("eUICC library panic: %v", recovered)
		}
	}()
	var activation lpa.ActivationCode
	if err := activation.UnmarshalText([]byte(request.ActivationCode)); err != nil {
		return errors.New("invalid activation code")
	}
	if activation.SMDP == nil || activation.SMDP.Scheme != "https" || activation.SMDP.Hostname() == "" ||
		activation.SMDP.User != nil || activation.SMDP.RawQuery != "" || activation.SMDP.Fragment != "" ||
		activation.SMDP.Path != "" && activation.SMDP.Path != "/" {
		return errors.New("invalid SM-DP+ address")
	}
	if _, err := netguard.ValidatePublicURL(activation.SMDP.String()); err != nil {
		return errors.New("invalid SM-DP+ address")
	}
	activation.IMEI = request.IMEI
	activation.ConfirmationCode = request.ConfirmationCode
	httpClient, err := buildEUICCHTTPClient(90*time.Second, proxyCfg, nil)
	if err != nil {
		return err
	}
	ch := newEUICCCardChannel(ctx, &shortTransactionCard{inner: card}, onChannelCloseFail)
	client, err := lpa.New(&lpa.Options{
		Channel: ch,
		AID:     append([]byte(nil), aid...),
		Logger:  slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	if err != nil {
		return err
	}
	client.HTTP.Client = httpClient
	defer func() { err = errors.Join(err, client.Close()) }()
	_, err = client.DownloadProfile(ctx, &activation, &lpa.DownloadOptions{
		OnProgress: func(stage lpa.DownloadStage) {
			if onProgress == nil {
				return
			}
			switch stage {
			case lpa.DownloadStageAuthenticateClient:
				onProgress(agentlink.EUICCDownloadStageAuthenticateClient)
			case lpa.DownloadStageAuthenticateServer:
				onProgress(agentlink.EUICCDownloadStageAuthenticateServer)
			case lpa.DownloadStageInstall:
				onProgress(agentlink.EUICCDownloadStageInstall)
			}
		},
		OnConfirm: func(metadata *sgp22.ProfileInfo) bool {
			if metadata != nil && onMetadata != nil {
				onMetadata(&agentlink.EUICCDownloadMetadata{
					ICCID: metadata.ICCID.String(), ServiceProviderName: metadata.ServiceProviderName,
					ProfileName: metadata.ProfileName,
				})
			}
			return true
		},
		OnEnterConfirmationCode: func() string { return request.ConfirmationCode },
	})
	return err
}

func mutateEUICCProfile(ctx context.Context, card Card, aid []byte, iccid string,
	action agentlink.EUICCProfileAction, nickname string) (err error) {
	defer func() {
		if recovered := recover(); recovered != nil {
			err = fmt.Errorf("eUICC library panic: %v", recovered)
		}
	}()
	identifier, err := sgp22.NewICCID(iccid)
	if err != nil {
		return err
	}
	client, err := lpa.New(&lpa.Options{
		Channel: newEUICCCardChannel(ctx, card, nil),
		AID:     append([]byte(nil), aid...),
		Logger:  slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, client.Close()) }()
	switch action {
	case agentlink.EUICCProfileEnable:
		return client.EnableProfile(identifier, false)
	case agentlink.EUICCProfileDisable:
		return client.DisableProfile(identifier, false)
	case agentlink.EUICCProfileDelete:
		return client.DeleteProfile(identifier)
	case agentlink.EUICCProfileNickname:
		return client.SetNickname(identifier, nickname)
	default:
		return errors.New("unsupported eUICC profile action")
	}
}

func validProfileText(value string) bool { return len(value) <= 256 && utf8.ValidString(value) }

func classifyEUICCProfileError(err error) *agentlink.RemoteError {
	if errors.Is(err, sgp22.ErrCatBusy) {
		return &agentlink.RemoteError{Kind: "not_ready", Code: "euicc_cat_busy", Retryable: true}
	}
	if errors.Is(err, sgp22.ErrICCIDNotFound) {
		return &agentlink.RemoteError{Kind: "conflict", Code: "euicc_profile_not_found"}
	}
	switch strings.TrimSpace(err.Error()) {
	case "iccid or aid not found":
		return &agentlink.RemoteError{Kind: "rejected", Code: "euicc_profile_not_found"}
	case "profile not in disabled state", "profile not in enabled state":
		return &agentlink.RemoteError{Kind: "conflict", Code: "euicc_profile_state_changed"}
	case "disallowed by policy":
		return &agentlink.RemoteError{Kind: "rejected", Code: "euicc_profile_policy_rejected"}
	case "wrong profile re-enabling":
		return &agentlink.RemoteError{Kind: "rejected", Code: "euicc_profile_reenable_rejected"}
	default:
		return nil
	}
}

func uncertainProfileCode(err error) string {
	var status *apdu.StatusError
	if errors.As(err, &status) {
		return fmt.Sprintf("euicc_profile_apdu_%04x", status.Status)
	}
	if errors.Is(err, sgp22.ErrUndefined) {
		return "euicc_profile_card_undefined_error"
	}
	return "euicc_profile_outcome_unconfirmed"
}

func numeric(value string) bool {
	for _, character := range value {
		if character < '0' || character > '9' {
			return false
		}
	}
	return value != ""
}

// shortTransactionCard wraps an exclusively owned session Card so each APDU
// burst acquires and immediately releases its WinSCard transaction, preventing
// Windows' 5-second idle SCardBeginTransaction card reset during SM-DP+ HTTPS
// round trips while session.operation.Lock() retains exclusive logical ownership.
type shortTransactionCard struct {
	inner Card
}

func (c *shortTransactionCard) BeginTransaction() error { return nil }
func (c *shortTransactionCard) EndTransaction() error   { return nil }
func (c *shortTransactionCard) Close() error            { return c.inner.Close() }
func (c *shortTransactionCard) Transmit(command []byte) ([]byte, error) {
	if err := c.inner.BeginTransaction(); err != nil {
		return nil, err
	}
	resp, txErr := c.inner.Transmit(command)
	endErr := c.inner.EndTransaction()
	if txErr != nil {
		return nil, txErr
	}
	if endErr != nil {
		return nil, endErr
	}
	return resp, nil
}

var errEUICCChannelPoisoned = errors.New("eUICC logical channel state poisoned")

type euiccChannelGuard struct {
	poisoned atomic.Bool
	once     sync.Once
	onFail   func()
}

func (g *euiccChannelGuard) trigger() {
	if g == nil {
		return
	}
	g.poisoned.Store(true)
	if g.onFail != nil {
		g.once.Do(g.onFail)
	}
}

type channelCloseFailKey struct{}

func withChannelCloseFail(ctx context.Context, fn func()) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	outer := channelGuardFromContext(ctx)
	guard := &euiccChannelGuard{
		onFail: func() {
			if fn != nil {
				fn()
			}
			if outer != nil {
				outer.trigger()
			}
		},
	}
	return context.WithValue(ctx, channelCloseFailKey{}, guard)
}

func channelGuardFromContext(ctx context.Context) *euiccChannelGuard {
	if ctx == nil {
		return nil
	}
	guard, _ := ctx.Value(channelCloseFailKey{}).(*euiccChannelGuard)
	return guard
}

func isChannelPoisoned(ctx context.Context) bool {
	if g := channelGuardFromContext(ctx); g != nil {
		return g.poisoned.Load()
	}
	return false
}

func newEUICCCardChannel(ctx context.Context, card Card, onChannelCloseFail func()) *euiccCardChannel {
	guard := channelGuardFromContext(ctx)
	if guard == nil {
		guard = &euiccChannelGuard{onFail: onChannelCloseFail}
	} else if onChannelCloseFail != nil {
		prev := guard
		guard = &euiccChannelGuard{
			onFail: func() {
				onChannelCloseFail()
				prev.trigger()
			},
		}
	}
	return &euiccCardChannel{
		ctx:   ctx,
		card:  card,
		guard: guard,
	}
}

// euiccCardChannel adapts the current session's Card to euicc-go without
// opening a second PC/SC connection or taking ownership of the physical card.
type euiccCardChannel struct {
	ctx     context.Context
	card    Card
	channel byte
	guard   *euiccChannelGuard
}

func (channel *euiccCardChannel) isPoisoned() bool {
	return channel.guard != nil && channel.guard.poisoned.Load()
}

func (channel *euiccCardChannel) triggerChannelCloseFail() {
	if channel.guard != nil {
		channel.guard.trigger()
	}
}

func (channel *euiccCardChannel) Connect() error {
	response, err := channel.Transmit(euiccInitialize)
	if err != nil {
		return err
	}
	if !statusOKOrMore(response) {
		if statusWord(response, 0x6A, 0x82) {
			return errEUICCApplicationNotFound
		}
		return fmt.Errorf("initialize eUICC: %X", response)
	}
	return nil
}

func (channel *euiccCardChannel) Disconnect() error { return nil }

func (channel *euiccCardChannel) OpenLogicalChannel(aid []byte) (byte, error) {
	response, err := channel.Transmit([]byte{0x00, 0x70, 0x00, 0x00, 0x01})
	if err != nil {
		return 0, err
	}
	if len(response) < 3 || !statusOK(response) || response[0] == 0 || response[0] > 19 {
		return 0, fmt.Errorf("open eUICC logical channel: %X", response)
	}
	logical := response[0]
	channel.channel = logical
	cla := logical
	if logical >= 4 {
		cla = 0x40 | logical - 4
	}
	command := append([]byte{cla, 0xA4, 0x04, 0x00, byte(len(aid))}, aid...)
	selected, err := channel.Transmit(command)
	if err != nil {
		if channel.ctx.Err() != nil {
			if closeErr := channel.closeLogicalChannel(logical); closeErr != nil {
				channel.triggerChannelCloseFail()
				channel.channel = 0
				return 0, errors.Join(errEUICCChannelPoisoned, err, closeErr)
			}
		} else {
			// Native SELECT transport failure after MANAGE CHANNEL OPEN:
			// skip redundant synchronous CLOSE APDU and synchronously invalidate + unpower.
			channel.triggerChannelCloseFail()
			channel.channel = 0
			return 0, errors.Join(errEUICCChannelPoisoned, err)
		}
		channel.channel = 0
		return 0, err
	}
	if !statusOKOrMore(selected) {
		if closeErr := channel.closeLogicalChannel(logical); closeErr != nil {
			channel.triggerChannelCloseFail()
			channel.channel = 0
			return 0, errors.Join(errEUICCChannelPoisoned, closeErr)
		}
		channel.channel = 0
		if statusWord(selected, 0x6A, 0x82) {
			return 0, errEUICCApplicationNotFound
		}
		return 0, fmt.Errorf("select eUICC application: %X", selected)
	}
	return logical, nil
}

func (channel *euiccCardChannel) Transmit(command []byte) ([]byte, error) {
	if channel.isPoisoned() {
		return nil, errEUICCChannelPoisoned
	}
	if err := channel.ctx.Err(); err != nil {
		return nil, err
	}
	return channel.card.Transmit(append([]byte(nil), command...))
}

func (channel *euiccCardChannel) CloseLogicalChannel(logical byte) error {
	if logical == 0 || logical != channel.channel {
		return errors.New("invalid eUICC logical channel")
	}
	err := channel.closeLogicalChannel(logical)
	if err == nil {
		channel.channel = 0
	} else {
		channel.triggerChannelCloseFail()
		return errors.Join(errEUICCChannelPoisoned, err)
	}
	return err
}

func (channel *euiccCardChannel) closeLogicalChannel(logical byte) error {
	// Run MANAGE CHANNEL (CLOSE) directly against card.Transmit without
	// failing on an already-canceled request ctx so cancellations release the
	// card's logical channel table cleanly; if close itself fails, trigger
	// synchronous session invalidation + unpower via onChannelCloseFail.
	response, err := channel.card.Transmit([]byte{0x00, 0x70, 0x80, logical, 0x00})
	if err != nil {
		return err
	}
	if !statusOK(response) {
		return fmt.Errorf("close eUICC logical channel: %X", response)
	}
	return nil
}

func statusOK(response []byte) bool {
	return len(response) >= 2 && response[len(response)-2] == 0x90 && response[len(response)-1] == 0x00
}

func statusWord(response []byte, sw1, sw2 byte) bool {
	return len(response) >= 2 && response[len(response)-2] == sw1 && response[len(response)-1] == sw2
}

func statusOKOrMore(response []byte) bool {
	return statusOK(response) || len(response) >= 2 && response[len(response)-2] == 0x61
}
