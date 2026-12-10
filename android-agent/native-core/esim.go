package main

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/damonto/euicc-go/bertlv"
	"github.com/damonto/euicc-go/http/rootci"
	"github.com/damonto/euicc-go/lpa"
	sgp22 "github.com/damonto/euicc-go/v2"
)

type EsimProfile struct {
	ICCID               string `json:"iccid"`
	State               string `json:"state"`
	Nickname            string `json:"nickname,omitempty"`
	ServiceProviderName string `json:"service_provider_name,omitempty"`
	ProfileName         string `json:"profile_name,omitempty"`
}

type EsimInventory struct {
	EID          string        `json:"eid"`
	Profiles     []EsimProfile `json:"profiles"`
	DefaultSMDP  string        `json:"default_smdp,omitempty"`
	FreeNVMBytes uint64        `json:"free_nvm_bytes,omitempty"`
}

type EsimNotification struct {
	SequenceNumber          int64  `json:"sequence_number"`
	Event                   string `json:"event"`
	ICCID                   string `json:"iccid"`
	Address                 string `json:"address"`
	PendingNotificationB64  string `json:"pending_notification_b64,omitempty"`
	PendingNotificationJSON string `json:"pending_notification_json,omitempty"`
}

type EsimDeleteResult struct {
	Ok           bool              `json:"ok"`
	DeletedICCID string            `json:"deleted_iccid"`
	Notification *EsimNotification `json:"notification,omitempty"`
}

type ReplayNotificationRequest struct {
	SequenceNumber          int64  `json:"sequence_number"`
	Event                   string `json:"event,omitempty"`
	ICCID                   string `json:"iccid,omitempty"`
	Address                 string `json:"address"`
	PendingNotificationB64  string `json:"pending_notification_b64,omitempty"`
	PendingNotificationJSON string `json:"pending_notification_json,omitempty"`
}

type ReplayNotificationResult struct {
	Ok              bool `json:"ok"`
	Acknowledged    bool `json:"acknowledged"`
	RemovedFromCard bool `json:"removed_from_card"`
}

type DownloadProfileRequest struct {
	ActivationCode   string `json:"activation_code"`
	IMEI             string `json:"imei,omitempty"`
	ConfirmationCode string `json:"confirmation_code,omitempty"`
}

type DownloadProfileResult struct {
	Ok                  bool   `json:"ok"`
	ICCID               string `json:"iccid,omitempty"`
	ServiceProviderName string `json:"service_provider_name,omitempty"`
	ProfileName         string `json:"profile_name,omitempty"`
}

func newLPAClient(transport ApduTransport, dns *DnsBridge, timeout time.Duration) (*lpa.Client, error) {
	if transport == nil {
		return nil, errors.New("APDU transport unavailable")
	}
	if timeout <= 0 {
		timeout = 60 * time.Second
	}
	client, err := lpa.New(&lpa.Options{
		Channel: &euiccCardChannel{transport: transport},
		Logger:  slog.New(slog.NewTextHandler(io.Discard, nil)),
		Timeout: timeout,
	})
	if err != nil {
		return nil, err
	}
	client.HTTP.Client = newPublicOnlyHTTPSClient(dns, timeout)
	return client, nil
}

func ListEsimProfiles(transport ApduTransport) (inv *EsimInventory, err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("eUICC library panic: %v", r)
		}
	}()
	client, err := newLPAClient(transport, nil, 30*time.Second)
	if err != nil {
		return nil, err
	}
	defer func() { err = errors.Join(err, client.Close()) }()

	eidBytes, err := client.EID()
	if err != nil {
		return nil, err
	}
	profiles, err := client.ListProfile(nil, nil)
	if err != nil {
		return nil, err
	}
	out := &EsimInventory{
		EID:      fmt.Sprintf("%x", eidBytes),
		Profiles: make([]EsimProfile, 0, len(profiles)),
	}
	for _, p := range profiles {
		if p == nil {
			continue
		}
		out.Profiles = append(out.Profiles, EsimProfile{
			ICCID:               p.ICCID.String(),
			State:               p.ProfileState.String(),
			Nickname:            p.ProfileNickname,
			ServiceProviderName: p.ServiceProviderName,
			ProfileName:         p.ProfileName,
		})
	}
	sort.Slice(out.Profiles, func(i, j int) bool { return out.Profiles[i].ICCID < out.Profiles[j].ICCID })
	if addrs, addrErr := client.EUICCConfiguredAddresses(); addrErr == nil && addrs != nil {
		out.DefaultSMDP = strings.TrimSpace(addrs.DefaultSMDPAddress)
	}
	return out, nil
}

func SetEsimProfileState(transport ApduTransport, iccid string, enabled bool) (err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("eUICC library panic: %v", r)
		}
	}()
	id, err := sgp22.NewICCID(strings.TrimSpace(iccid))
	if err != nil {
		return err
	}
	client, err := newLPAClient(transport, nil, 30*time.Second)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, client.Close()) }()
	if enabled {
		return client.EnableProfile(id, false)
	}
	return client.DisableProfile(id, false)
}

func DeleteEsimProfile(transport ApduTransport, iccid string) (res *EsimDeleteResult, err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("eUICC library panic: %v", r)
		}
	}()
	iccid = strings.TrimSpace(iccid)
	id, err := sgp22.NewICCID(iccid)
	if err != nil {
		return nil, err
	}
	client, err := newLPAClient(transport, nil, 30*time.Second)
	if err != nil {
		return nil, err
	}
	defer func() { err = errors.Join(err, client.Close()) }()

	existing, err := client.ListProfile(id, nil)
	if err != nil {
		return nil, err
	}
	if len(existing) == 0 {
		return nil, fmt.Errorf("profile %s not found", iccid)
	}
	if existing[0].ProfileState == sgp22.ProfileEnabled {
		return nil, errors.New("profile must be disabled before physical deletion")
	}

	beforeSeq := make(map[int64]bool)
	if beforeList, listErr := listAllNotificationsWithClient(client); listErr == nil {
		for _, item := range beforeList {
			beforeSeq[int64(item.SequenceNumber)] = true
		}
	}

	if err := client.DeleteProfile(id); err != nil {
		return nil, err
	}

	out := &EsimDeleteResult{Ok: true, DeletedICCID: iccid}
	if pending, retErr := client.RetrieveNotificationList(sgp22.NotificationEventDelete); retErr == nil {
		var chosen *sgp22.PendingNotification
		for _, cand := range pending {
			if cand == nil || cand.Notification == nil || cand.Notification.ICCID.String() != iccid {
				continue
			}
			seq := int64(cand.Notification.SequenceNumber)
			if !beforeSeq[seq] || chosen == nil || seq > int64(chosen.Notification.SequenceNumber) {
				chosen = cand
			}
		}
		if chosen != nil {
			notif := toEsimNotification(chosen.Notification, chosen.PendingNotification)
			out.Notification = &notif
		}
	}
	return out, nil
}

type listAllNotificationsReq struct{}

func (*listAllNotificationsReq) CardResponse() *sgp22.ListNotificationResponse {
	return new(sgp22.ListNotificationResponse)
}

func (*listAllNotificationsReq) MarshalBERTLV() (*bertlv.TLV, error) {
	return bertlv.NewChildren(bertlv.ContextSpecific.Constructed(40)), nil
}

func listAllNotificationsWithClient(client *lpa.Client) ([]*sgp22.NotificationMetadata, error) {
	resp, err := sgp22.InvokeAPDU(client.APDU, &listAllNotificationsReq{})
	if err != nil {
		return nil, err
	}
	return resp.NotificationList, nil
}

func ListEsimNotifications(transport ApduTransport) (items []EsimNotification, err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("eUICC library panic: %v", r)
		}
	}()
	client, err := newLPAClient(transport, nil, 30*time.Second)
	if err != nil {
		return nil, err
	}
	defer func() { err = errors.Join(err, client.Close()) }()

	list, err := listAllNotificationsWithClient(client)
	if err != nil {
		return nil, err
	}
	out := make([]EsimNotification, 0, len(list))
	for _, n := range list {
		if n == nil {
			continue
		}
		out = append(out, toEsimNotification(n, nil))
	}
	return out, nil
}

func ReplayEsimNotification(ctx context.Context, transport ApduTransport, dns *DnsBridge, req ReplayNotificationRequest) (res *ReplayNotificationResult, err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("eUICC library panic: %v", r)
		}
	}()
	if ctx == nil {
		ctx = context.Background()
	}
	var payload []byte
	var address string
	var onCard bool
	var client *lpa.Client

	if transport != nil {
		client, err = newLPAClient(transport, dns, 60*time.Second)
		if err == nil {
			defer func() { err = errors.Join(err, client.Close()) }()
			if pending, retErr := client.RetrieveNotificationList(sgp22.SequenceNumber(req.SequenceNumber)); retErr == nil {
				for _, cand := range pending {
					if cand != nil && cand.Notification != nil && int64(cand.Notification.SequenceNumber) == req.SequenceNumber {
						if req.ICCID != "" && cand.Notification.ICCID.String() != req.ICCID {
							return nil, errors.New("eUICC notification ICCID mismatch")
						}
						address = strings.TrimSpace(cand.Notification.Address)
						payload, err = json.Marshal(&sgp22.ES9HandleNotificationRequest{PendingNotification: cand.PendingNotification})
						if err != nil {
							return nil, err
						}
						onCard = true
						break
					}
				}
			}
		}
	}

	if len(payload) == 0 {
		address = strings.TrimSpace(req.Address)
		if req.PendingNotificationJSON != "" {
			payload = []byte(req.PendingNotificationJSON)
		} else if req.PendingNotificationB64 != "" {
			raw, decErr := base64.StdEncoding.DecodeString(req.PendingNotificationB64)
			if decErr != nil {
				return nil, fmt.Errorf("decode retained notification payload: %w", decErr)
			}
			var tlv bertlv.TLV
			if uErr := tlv.UnmarshalBinary(raw); uErr != nil {
				return nil, fmt.Errorf("unmarshal retained notification TLV: %w", uErr)
			}
			payload, err = json.Marshal(&sgp22.ES9HandleNotificationRequest{PendingNotification: &tlv})
			if err != nil {
				return nil, err
			}
		} else {
			return nil, errors.New("notification not found on eUICC and no retained payload provided")
		}
	}

	receiver, err := normalizeNotificationReceiverURL(address)
	if err != nil {
		return nil, err
	}

	httpClient := newPublicOnlyHTTPSClient(dns, 60*time.Second)
	httpClient.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }

	endpoint := receiver.JoinPath("/gsma/rsp2/es9plus/handleNotification")
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint.String(), bytes.NewReader(payload))
	if err != nil {
		return nil, err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("User-Agent", "gsma-rsp-lpad")
	httpReq.Header.Set("X-Admin-Protocol", "gsma/rsp/v2.5.0")

	resp, err := httpClient.Do(httpReq)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode != http.StatusNoContent {
		return nil, fmt.Errorf("SM-DP+ rejected notification with HTTP %d", resp.StatusCode)
	}

	result := &ReplayNotificationResult{Ok: true, Acknowledged: true}
	if onCard && client != nil {
		if rmErr := client.RemoveNotificationFromList(sgp22.SequenceNumber(req.SequenceNumber)); rmErr == nil || errors.Is(rmErr, sgp22.ErrNothingToDelete) {
			result.RemovedFromCard = true
		} else {
			return result, rmErr
		}
	}
	return result, nil
}

func RemoveEsimNotification(transport ApduTransport, sequenceNumber int64) (err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("eUICC library panic: %v", r)
		}
	}()
	client, err := newLPAClient(transport, nil, 30*time.Second)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, client.Close()) }()
	err = client.RemoveNotificationFromList(sgp22.SequenceNumber(sequenceNumber))
	if errors.Is(err, sgp22.ErrNothingToDelete) {
		return nil
	}
	return err
}

func DownloadEsimProfile(ctx context.Context, transport ApduTransport, dns *DnsBridge, req DownloadProfileRequest, onProgress func(string)) (res *DownloadProfileResult, err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("eUICC library panic: %v", r)
		}
	}()
	if ctx == nil {
		ctx = context.Background()
	}
	rawAC := strings.TrimSpace(req.ActivationCode)
	if err := validateActivationCodeSMDP(rawAC); err != nil {
		return nil, err
	}
	var ac lpa.ActivationCode
	if err := ac.UnmarshalText([]byte(rawAC)); err != nil {
		return nil, errors.New("invalid activation code")
	}
	if ac.SMDP == nil || ac.SMDP.Scheme != "https" || ac.SMDP.Hostname() == "" || ac.SMDP.User != nil {
		return nil, errors.New("invalid SM-DP+ address")
	}
	if err := validatePublicHost(ac.SMDP.Hostname()); err != nil {
		return nil, err
	}
	// Preserve MDD-PATCH.md optional IMEI behavior (empty omits IMEI TLV, non-empty requires 15 digits).
	ac.IMEI = strings.TrimSpace(req.IMEI)
	ac.ConfirmationCode = req.ConfirmationCode

	client, err := newLPAClient(transport, dns, 90*time.Second)
	if err != nil {
		return nil, err
	}
	defer func() { err = errors.Join(err, client.Close()) }()

	out := &DownloadProfileResult{Ok: true}
	_, err = client.DownloadProfile(ctx, &ac, &lpa.DownloadOptions{
		OnProgress: func(stage lpa.DownloadStage) {
			if onProgress == nil {
				return
			}
			switch stage {
			case lpa.DownloadStageAuthenticateClient:
				onProgress("authenticate_client")
			case lpa.DownloadStageAuthenticateServer:
				onProgress("authenticate_server")
			case lpa.DownloadStageInstall:
				onProgress("install")
			}
		},
		OnConfirm: func(metadata *sgp22.ProfileInfo) bool {
			if metadata != nil {
				out.ICCID = metadata.ICCID.String()
				out.ServiceProviderName = metadata.ServiceProviderName
				out.ProfileName = metadata.ProfileName
			}
			return true
		},
		OnEnterConfirmationCode: func() string { return req.ConfirmationCode },
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

func toEsimNotification(meta *sgp22.NotificationMetadata, pending *bertlv.TLV) EsimNotification {
	item := EsimNotification{
		SequenceNumber: int64(meta.SequenceNumber),
		Event:          notificationEventLabel(meta.ProfileManagementOperation),
		ICCID:          meta.ICCID.String(),
		Address:        strings.TrimSpace(meta.Address),
	}
	if pending != nil {
		if raw, err := pending.MarshalBinary(); err == nil {
			item.PendingNotificationB64 = base64.StdEncoding.EncodeToString(raw)
		}
		if payload, err := json.Marshal(&sgp22.ES9HandleNotificationRequest{PendingNotification: pending}); err == nil {
			item.PendingNotificationJSON = string(payload)
		}
	}
	return item
}

func notificationEventLabel(event sgp22.NotificationEvent) string {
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

var cgnatPrefix = netip.MustParsePrefix("100.64.0.0/10")

func validatePublicIP(addr netip.Addr) error {
	addr = addr.Unmap()
	if !addr.IsValid() || addr.IsUnspecified() || addr.IsLoopback() || addr.IsPrivate() ||
		addr.IsLinkLocalUnicast() || addr.IsLinkLocalMulticast() || addr.IsMulticast() ||
		cgnatPrefix.Contains(addr) {
		return fmt.Errorf("refusing non-public IP address %s", addr)
	}
	return nil
}

func validatePublicHost(host string) error {
	host = strings.TrimSuffix(strings.ToLower(strings.TrimSpace(host)), ".")
	if host == "" || host == "localhost" || strings.HasSuffix(host, ".localhost") {
		return errors.New("refusing localhost receiver or SM-DP+ host")
	}
	if addr, err := netip.ParseAddr(strings.Trim(host, "[]")); err == nil {
		return validatePublicIP(addr)
	}
	return nil
}

func validateActivationCodeSMDP(raw string) error {
	if !strings.HasPrefix(raw, "LPA:1$") {
		return errors.New("invalid activation code format")
	}
	parts := strings.Split(raw, "$")
	if len(parts) < 2 {
		return errors.New("invalid activation code format")
	}
	smdp := parts[1]
	if smdp == "" || strings.Contains(smdp, "://") || strings.ContainsAny(smdp, "/?#@ \t\r\n") {
		return errors.New("invalid SM-DP+ host in activation code")
	}
	u, err := url.Parse("https://" + smdp)
	if err != nil || u.Hostname() == "" || u.User != nil || u.Path != "" || u.RawQuery != "" || u.Fragment != "" {
		return errors.New("invalid SM-DP+ host in activation code")
	}
	if port := u.Port(); port != "" {
		v, pErr := strconv.Atoi(port)
		if pErr != nil || v < 1 || v > 65535 {
			return errors.New("invalid SM-DP+ port in activation code")
		}
	}
	return validatePublicHost(u.Hostname())
}

func newPublicOnlyHTTPSClient(dns *DnsBridge, timeout time.Duration) *http.Client {
	if timeout <= 0 {
		timeout = 60 * time.Second
	}
	dialer := &net.Dialer{Timeout: 15 * time.Second}
	transport := &http.Transport{
		TLSClientConfig: &tls.Config{
			RootCAs:    rootci.TrustedRootCAs(),
			MinVersion: tls.VersionTLS12,
		},
		TLSHandshakeTimeout:   15 * time.Second,
		ResponseHeaderTimeout: timeout,
		DialContext: func(ctx context.Context, network, address string) (net.Conn, error) {
			host, port, err := net.SplitHostPort(address)
			if err != nil {
				return nil, err
			}
			if err := validatePublicHost(host); err != nil {
				return nil, err
			}
			var addrs []netip.Addr
			if dns != nil {
				addrs, err = dns.ResolveContext(ctx, network, host)
			} else {
				addrs, err = net.DefaultResolver.LookupNetIP(ctx, ipNetwork(network), host)
			}
			if err != nil {
				return nil, err
			}
			if len(addrs) == 0 {
				return nil, fmt.Errorf("no addresses resolved for %s", host)
			}
			for _, addr := range addrs {
				if err := validatePublicIP(addr); err != nil {
					return nil, err
				}
			}
			var lastErr error
			for _, addr := range addrs {
				conn, dialErr := dialer.DialContext(ctx, network, net.JoinHostPort(addr.String(), port))
				if dialErr == nil {
					return conn, nil
				}
				lastErr = dialErr
			}
			return nil, lastErr
		},
	}
	return &http.Client{Timeout: timeout, Transport: transport}
}

func normalizeNotificationReceiverURL(address string) (*url.URL, error) {
	address = strings.TrimSpace(address)
	if address == "" || strings.Contains(address, "://") || strings.ContainsAny(address, "/?#@") {
		return nil, errors.New("invalid eUICC notification receiver address")
	}
	u, err := url.Parse("https://" + address)
	if err != nil || u.Hostname() == "" || u.User != nil || u.Path != "" || u.RawQuery != "" || u.Fragment != "" {
		return nil, errors.New("invalid eUICC notification receiver URL")
	}
	if port := u.Port(); port != "" {
		v, err := strconv.Atoi(port)
		if err != nil || v < 1 || v > 65535 {
			return nil, errors.New("invalid eUICC notification receiver port")
		}
	}
	if err := validatePublicHost(u.Hostname()); err != nil {
		return nil, err
	}
	u.Path = ""
	return u, nil
}
