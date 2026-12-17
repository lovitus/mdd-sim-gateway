package messaging

import (
	"context"
	"errors"
	"strconv"
	"strings"

	"github.com/boa-z/vowifi-go/runtimehost/voiceclient"
)

type IMSSMSTransport struct {
	Transport            voiceclient.SIPRequestTransport
	Profile              voiceclient.IMSProfile
	Registration         voiceclient.RegistrationBinding
	Domain               string
	LocalURI             string
	ContactURI           string
	RemoteTargetURI      string
	UserAgent            string
	ContentType          string
	SMSC                 string
	UseCPIM              bool
	IMDNNotifications    []string
	DisableStatusReports bool
}

func (t IMSSMSTransport) SendSMSPart(ctx context.Context, req SMSSendRequest) (SMSSendResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if t.Transport == nil {
		return SMSSendResult{State: "failed", ErrorText: ErrSMSTransportUnavailable.Error()}, ErrSMSTransportUnavailable
	}
	remoteURI := t.remoteURI(req.Peer)
	if remoteURI == "" {
		err := errors.New("sms peer is empty")
		return SMSSendResult{State: "failed", ErrorText: err.Error()}, err
	}
	localURI, preferredIdentity := t.originatingIdentities()
	if localURI == "" {
		err := errors.New("IMS SMS local identity is empty")
		return SMSSendResult{State: "failed", ErrorText: err.Error()}, err
	}
	callID := smsCallID(req)
	cseq := req.Part.PartNo
	if cseq <= 0 {
		cseq = 1
	}
	contentType, body, err := t.messagePayload(req, byte(cseq), localURI, remoteURI, callID)
	if err != nil {
		return SMSSendResult{CallID: callID, RPMR: cseq, State: "failed", ErrorText: err.Error()}, err
	}
	cfg := voiceclient.DialogRequestConfig{
		Profile:           t.Profile,
		Registration:      t.Registration,
		LocalURI:          localURI,
		PreferredIdentity: preferredIdentity,
		ContactURI:        firstNonEmpty(t.ContactURI, t.Registration.ContactURI),
		RemoteURI:         remoteURI,
		RemoteTargetURI:   firstNonEmpty(t.RemoteTargetURI, remoteURI),
		CallID:            callID,
		LocalTag:          "sms",
		CSeq:              cseq,
		UserAgent:         firstNonEmpty(t.UserAgent, t.Profile.UserAgent, "vowifi-go"),
		AccessNetworkInfo: t.Profile.AccessNetworkInfo,
		VisitedNetworkID:  t.Profile.VisitedNetworkID,
	}
	var resp voiceclient.SIPResponse
	redirectRetries := 0
	for {
		msg, err := voiceclient.BuildMessageRequest(cfg, contentType, body)
		if err != nil {
			return SMSSendResult{State: "failed", ErrorText: err.Error()}, err
		}
		resp, err = voiceclient.RoundTripRequestWithDigestAuth(voiceclient.WithNoPostWriteFailover(ctx), t.Transport, msg)
		if err != nil {
			handling := imsMessagingResponseHandlingFor(resp)
			result := SMSSendResult{CallID: callID, RPMR: cseq, SIPCode: resp.StatusCode, RetryAfter: handling.RetryAfter}
			// B3: Preserve explicit possibly-dispatched ambiguity whenever the
			// carrier write may have occurred before a read/EOF/auth-info error.
			possiblyDispatched := voiceclient.IsSIPPossiblyDispatched(err) ||
				(resp.StatusCode >= 200 && resp.StatusCode < 300) ||
				(resp.StatusCode == 0 && !errors.Is(err, voiceclient.ErrSIPTransportUnavailable) && !voiceclient.IsSIPConfirmedNotDispatched(err))
			result.PossiblyDispatched = possiblyDispatched
			if possiblyDispatched {
				result.State = "uncertain"
			} else {
				result.State = "failed"
			}
			result.ErrorText = err.Error()
			result.RegistrationRecoveryNeeded = true
			return result, err
		}
		if redirectRetries < maxIMSMessagingRedirects {
			if retryCfg, ok := retryMessagingDialogConfigForRedirect(cfg, resp, nextMessagingCSeq(cfg.CSeq)); ok {
				cfg = retryCfg
				redirectRetries++
				continue
			}
		}
		break
	}
	handling := imsMessagingResponseHandlingFor(resp)
	result := SMSSendResult{CallID: callID, RPMR: cseq, SIPCode: handling.StatusCode, RetryAfter: handling.RetryAfter}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		result.State = "failed"
		result.ErrorText = handling.FailureText
		result.RegistrationRecoveryNeeded = handling.RegistrationRecoveryNeeded
		return result, errors.New(result.ErrorText)
	}
	result.State = "sent"
	if resp.StatusCode == 202 {
		result.State = "accepted"
	}
	return result, nil
}

func IMSRegistrationRecoveryNeededStatus(code int) bool {
	switch code {
	case 408, 430, 480, 481, 500, 502, 503, 504, 580:
		return true
	default:
		return code >= 500 && code < 600
	}
}

func (t IMSSMSTransport) messagePayload(req SMSSendRequest, rpMR byte, localURI, remoteURI, messageID string) (string, []byte, error) {
	contentType := firstNonEmpty(t.ContentType, IMS3GPPSMSContentType)
	if strings.HasPrefix(strings.ToLower(contentType), "text/plain") {
		return contentType, []byte(req.Part.Text), nil
	}
	part := req.Part
	if !t.DisableStatusReports {
		part.RequestStatusReport = true
	}
	tpdu, err := BuildSMSSubmitTPDU(req.Peer, part, rpMR)
	if err != nil {
		return "", nil, err
	}
	rpData, err := BuildSMSRPData(rpMR, t.SMSC, tpdu)
	if err != nil {
		return "", nil, err
	}
	if t.UseCPIM {
		messageHeaders := BuildIMSCPIMIMDNMessageHeaders(localURI, remoteURI, messageID, t.imdnNotifications())
		cpim, err := BuildIMSCPIMMessageWithHeaders(messageHeaders, map[string][]string{"Content-Type": {contentType}}, rpData)
		if err != nil {
			return "", nil, err
		}
		return IMSCPIMContentType, cpim, nil
	}
	return contentType, rpData, nil
}

func (t IMSSMSTransport) imdnNotifications() []string {
	if len(t.IMDNNotifications) > 0 {
		return NormalizeIMSIMDNDispositionNotifications(t.IMDNNotifications...)
	}
	if t.DisableStatusReports {
		return nil
	}
	return []string{IMSIMDNDispositionPositiveDelivery, IMSIMDNDispositionNegativeDelivery}
}

func (t IMSSMSTransport) originatingIdentities() (local, preferred string) {
	if explicit := strings.TrimSpace(t.LocalURI); explicit != "" {
		if t.Profile.UserEqualsPhone {
			explicit = addSMSUserPhoneParameter(explicit)
		}
		return explicit, explicit
	}
	fallback := firstNonEmpty(t.Registration.PublicIdentity, t.Profile.IMPU)
	var associatedTel string
	for _, identity := range t.Registration.AssociatedURIs {
		identity = strings.TrimSpace(identity)
		if scheme, _, ok := smsPhoneIdentityParts(identity); ok && scheme == "tel" {
			associatedTel = identity
			break
		}
	}
	var associatedSIP string
	for _, identity := range t.Registration.AssociatedURIs {
		identity = strings.TrimSpace(identity)
		scheme, user, ok := smsPhoneIdentityParts(identity)
		if !ok || (scheme != "sip" && scheme != "sips") {
			continue
		}
		if strings.Contains(strings.ToLower(identity), ";user=phone") ||
			(associatedTel != "" && smsSamePhoneUser(user, associatedTel)) ||
			strings.HasPrefix(user, "+") {
			associatedSIP = identity
			break
		}
	}
	if associatedTel != "" {
		_, telUser, _ := smsPhoneIdentityParts(associatedTel)
		domain := firstNonEmpty(t.Domain, t.Profile.Domain, smsDomainFromURI(t.Registration.PublicIdentity), smsDomainFromURI(t.Profile.IMPU))
		if domain != "" {
			associatedSIP = "sip:" + telUser + "@" + domain
		}
		local = firstNonEmpty(associatedSIP, fallback)
		if t.Profile.UserEqualsPhone {
			local = addSMSUserPhoneParameter(local)
		}
		return local, associatedTel
	}
	if associatedSIP != "" {
		if t.Profile.UserEqualsPhone {
			associatedSIP = addSMSUserPhoneParameter(associatedSIP)
		}
		return associatedSIP, associatedSIP
	}
	if t.Profile.UserEqualsPhone {
		fallback = addSMSUserPhoneParameter(fallback)
	}
	return fallback, fallback
}

func (t IMSSMSTransport) remoteURI(peer string) string {
	peer = strings.TrimSpace(peer)
	if peer == "" {
		return ""
	}
	lower := strings.ToLower(peer)
	if strings.HasPrefix(lower, "sip:") || strings.HasPrefix(lower, "sips:") || strings.HasPrefix(lower, "tel:") {
		if t.Profile.UserEqualsPhone && !strings.HasPrefix(lower, "tel:") {
			return addSMSUserPhoneParameter(peer)
		}
		return peer
	}
	if strings.Contains(peer, "@") {
		uri := "sip:" + peer
		if t.Profile.UserEqualsPhone {
			uri = addSMSUserPhoneParameter(uri)
		}
		return uri
	}
	domain := firstNonEmpty(t.Domain, t.Profile.Domain, smsDomainFromURI(t.Registration.PublicIdentity), smsDomainFromURI(t.Profile.IMPU))
	if domain == "" {
		return "tel:" + peer
	}
	uri := "sip:" + peer + "@" + domain
	if t.Profile.UserEqualsPhone {
		uri = addSMSUserPhoneParameter(uri)
	}
	return uri
}

func smsPhoneIdentityParts(identity string) (scheme, user string, ok bool) {
	identity = strings.TrimSpace(identity)
	schemeEnd := strings.IndexByte(identity, ':')
	if schemeEnd <= 0 {
		return "", "", false
	}
	scheme = strings.ToLower(identity[:schemeEnd])
	if scheme != "sip" && scheme != "sips" && scheme != "tel" {
		return "", "", false
	}
	user = identity[schemeEnd+1:]
	if scheme == "sip" || scheme == "sips" {
		if at := strings.IndexByte(user, '@'); at >= 0 {
			user = user[:at]
		}
	} else if end := strings.IndexAny(user, ";?"); end >= 0 {
		user = user[:end]
	}
	user = strings.TrimSpace(user)
	digits := strings.TrimPrefix(user, "+")
	if digits == "" || strings.IndexFunc(digits, func(r rune) bool {
		return !strings.ContainsRune("0123456789#*ABCD", r)
	}) >= 0 {
		return "", "", false
	}
	return scheme, user, true
}

func smsSamePhoneUser(user, identity string) bool {
	_, other, ok := smsPhoneIdentityParts(identity)
	return ok && strings.EqualFold(strings.TrimPrefix(user, "+"), strings.TrimPrefix(other, "+"))
}

func addSMSUserPhoneParameter(uri string) string {
	uri = strings.TrimSpace(uri)
	lower := strings.ToLower(uri)
	schemeEnd := strings.IndexByte(uri, ':')
	if schemeEnd < 0 || (lower[:schemeEnd] != "sip" && lower[:schemeEnd] != "sips") {
		return uri
	}
	if strings.Contains(lower[schemeEnd+1:], ";user=phone") {
		return uri
	}
	userEnd := strings.IndexByte(uri[schemeEnd+1:], '@')
	if userEnd < 0 {
		userEnd = len(uri) - schemeEnd - 1
	}
	user := strings.TrimPrefix(uri[schemeEnd+1:schemeEnd+1+userEnd], "+")
	if user == "" || strings.IndexFunc(user, func(r rune) bool {
		return !strings.ContainsRune("0123456789#*ABCD", r)
	}) >= 0 {
		return uri
	}
	if query := strings.IndexByte(uri, '?'); query >= 0 {
		return uri[:query] + ";user=phone" + uri[query:]
	}
	return uri + ";user=phone"
}

func smsCallID(req SMSSendRequest) string {
	id := smsToken(firstNonEmpty(req.MessageID, "sms"))
	partNo := req.Part.PartNo
	if partNo <= 0 {
		partNo = 1
	}
	return id + "-" + strconv.Itoa(partNo) + "@vowifi-go"
}

func smsToken(value string) string {
	value = strings.TrimSpace(value)
	if value == "" {
		return "sms"
	}
	var b strings.Builder
	lastDash := false
	for _, r := range value {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '.', r == '_', r == '-':
			b.WriteRune(r)
			lastDash = false
		default:
			if !lastDash {
				b.WriteByte('-')
				lastDash = true
			}
		}
	}
	out := strings.Trim(b.String(), "-")
	if out == "" {
		return "sms"
	}
	return out
}

func smsDomainFromURI(uri string) string {
	uri = strings.TrimSpace(uri)
	if strings.HasPrefix(strings.ToLower(uri), "sip:") {
		uri = uri[4:]
	}
	if _, host, ok := strings.Cut(uri, "@"); ok {
		if semi := strings.IndexByte(host, ';'); semi >= 0 {
			host = host[:semi]
		}
		return strings.Trim(strings.TrimSpace(host), "<>")
	}
	return ""
}
