// SPDX-License-Identifier: AGPL-3.0-only

package main

import (
	"bufio"
	"context"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/lovitus/mdd-sim-gateway/go-runtime/buildidentity"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/clientproxy"
	"github.com/lovitus/mdd-sim-gateway/providers/vowifi-go/mobilevowifi"
)

const (
	FrameTypeControl byte = 0x01
	FrameTypePCM     byte = 0x02

	helperProtocolVersion = 1
	maxFramePayloadBytes  = 1 << 20 // 1 MiB safety bound
	akaChallengeTimeout   = 20 * time.Second
	shutdownGraceTimeout  = 6 * time.Second
)

type ipcEnvelope struct {
	Type   string          `json:"type"`
	ID     string          `json:"id,omitempty"`
	Method string          `json:"method,omitempty"`
	Params json.RawMessage `json:"params,omitempty"`

	// Response / Event fields
	OK           bool                `json:"ok,omitempty"`
	Result       any                 `json:"result,omitempty"`
	Error        string              `json:"error,omitempty"`
	ErrorCode    string              `json:"error_code,omitempty"`
	ErrorLayer   string              `json:"error_layer,omitempty"`
	SIPCode      int                 `json:"sip_code,omitempty"`
	RetryAfterMS int64               `json:"retry_after_ms,omitempty"`
	Permanent    bool                `json:"permanent,omitempty"`
	Event        *mobilevowifi.Event `json:"event,omitempty"`
	SampleRate   int                 `json:"sample_rate,omitempty"`
	Channels     int                 `json:"channels,omitempty"`

	// SIM AKA challenge / result fields
	App     string `json:"app,omitempty"`
	RandHex string `json:"rand_hex,omitempty"`
	AutnHex string `json:"autn_hex,omitempty"`
	ResHex  string `json:"res_hex,omitempty"`
	CkHex   string `json:"ck_hex,omitempty"`
	IkHex   string `json:"ik_hex,omitempty"`
	AutsHex string `json:"auts_hex,omitempty"`
}

type registerParams struct {
	LineID            string               `json:"line_id,omitempty"`
	DeviceID          string               `json:"device_id,omitempty"`
	TraceID           string               `json:"trace_id,omitempty"`
	CardID            string               `json:"card_id,omitempty"`
	IMSI              string               `json:"imsi"`
	MCC               string               `json:"mcc,omitempty"`
	MNC               string               `json:"mnc,omitempty"`
	EFSPN             string               `json:"ef_spn,omitempty"`
	EFGID1            string               `json:"ef_gid1,omitempty"`
	EFGID2            string               `json:"ef_gid2,omitempty"`
	HPLMN             string               `json:"hplmn,omitempty"`
	ICCID             string               `json:"iccid,omitempty"`
	IMEI              string               `json:"imei"`
	SMSC              string               `json:"smsc,omitempty"`
	EPDGAddress       string               `json:"epdg_address,omitempty"`
	PCSCF             []string             `json:"pcscf,omitempty"`
	IMSAPN            string               `json:"ims_apn,omitempty"`
	IDRMode           string               `json:"idr_mode,omitempty"`
	PDNFamily         string               `json:"pdn_family,omitempty"`
	IMPI              string               `json:"impi,omitempty"`
	IMPU              string               `json:"impu,omitempty"`
	IMSDomain         string               `json:"ims_domain,omitempty"`
	AKAAppPreference  string               `json:"aka_app_preference,omitempty"`
	UserAgent         string               `json:"user_agent,omitempty"`
	AccessNetworkInfo string               `json:"access_network_info,omitempty"`
	VisitedNetworkID  string               `json:"visited_network_id,omitempty"`
	AccessType        string               `json:"access_type,omitempty"`
	UserEqualsPhone   bool                 `json:"user_equals_phone,omitempty"`
	SIPNetwork        string               `json:"sip_network,omitempty"`
	SIPServer         string               `json:"sip_server,omitempty"`
	SIPExpires        int                  `json:"sip_expires,omitempty"`
	RekeyMinutes      int                  `json:"rekey_minutes,omitempty"`
	IKERekeyMinutes   int                  `json:"ike_rekey_minutes,omitempty"`
	MTU               int                  `json:"mtu,omitempty"`
	Codec             string               `json:"codec,omitempty"`
	ProxyURL          string               `json:"proxy_url,omitempty"`
	ProxyProfile      *clientproxy.Profile `json:"proxy_profile,omitempty"`
}

type dialParams struct {
	CallID string `json:"call_id,omitempty"`
	Callee string `json:"callee"`
}

type callIDParams struct {
	CallID string `json:"call_id,omitempty"`
}

type dtmfParams struct {
	CallID     string `json:"call_id,omitempty"`
	Signal     string `json:"signal"`
	DurationMS int    `json:"duration_ms,omitempty"`
}

type sendSMSParams struct {
	MessageID string `json:"message_id,omitempty"`
	Recipient string `json:"recipient"`
	Body      string `json:"body"`
}

type helloResult struct {
	ProtocolVersion int      `json:"protocol_version"`
	BuildVersion    string   `json:"build_version"`
	SupportedCodecs []string `json:"supported_codecs"`
}

type statusResult struct {
	Status          mobilevowifi.Status `json:"status"`
	SupportedCodecs []string            `json:"supported_codecs"`
}

type carrierCompatResult struct {
	ProfileName       string `json:"profile_name,omitempty"`
	Score             int    `json:"score,omitempty"`
	EPDGFQDN          string `json:"epdg_fqdn,omitempty"`
	IMSAPN            string `json:"ims_apn,omitempty"`
	AccessNetworkInfo string `json:"access_network_info,omitempty"`
	AccessType        string `json:"access_type,omitempty"`
	PDNFamily         string `json:"pdn_family,omitempty"`
	SIPNetwork        string `json:"sip_network,omitempty"`
	Codec             string `json:"codec,omitempty"`
	UserAgent         string `json:"user_agent,omitempty"`
	VisitedNetworkID  string `json:"visited_network_id,omitempty"`
	UserEqualsPhone   bool   `json:"user_equals_phone"`
}

type akaResponse struct {
	res mobilevowifi.AKAResult
	err error
}

type vowifiClient interface {
	Register(context.Context) error
	Unregister(context.Context) error
	Status() mobilevowifi.Status
	DialWithOutcome(context.Context, string, string) (mobilevowifi.DialResult, error)
	AnswerWithOutcome(context.Context, string) (mobilevowifi.AnswerOutcome, error)
	Answer(context.Context, string) error
	Reject(string) error
	Hangup(context.Context, string) error
	ClearUncertainCall(string) bool
	SendDTMF(context.Context, string, string, int) error
	SendSMSWithResult(context.Context, string, string, string) (mobilevowifi.SMSSendOutcome, error)
	PushUplinkPCM(int, []byte) error
	CarryRetryStateFrom(*mobilevowifi.Client)
}

type helperServer struct {
	in  *bufio.Reader
	out io.Writer

	newClient func(mobilevowifi.Config) (vowifiClient, error)

	rootCtx    context.Context
	rootCancel context.CancelFunc

	ctrlCh       chan []byte
	downlinkCh   chan []byte
	uplinkCh     chan []byte
	writerDone   chan struct{}
	uplinkDone   chan struct{}
	writerClosed atomic.Bool

	clientMu     sync.Mutex
	client       vowifiClient
	prevConcrete *mobilevowifi.Client
	uplinkRate   atomic.Int32

	akaSeq     atomic.Uint64
	akaMu      sync.Mutex
	akaPending map[string]chan akaResponse

	rpcWG        sync.WaitGroup
	shutdownOnce sync.Once
}

func newHelperServer(in io.Reader, out io.Writer, factory func(mobilevowifi.Config) (vowifiClient, error)) *helperServer {
	if factory == nil {
		factory = func(cfg mobilevowifi.Config) (vowifiClient, error) {
			return mobilevowifi.NewClient(cfg)
		}
	}
	rootCtx, rootCancel := context.WithCancel(context.Background())
	s := &helperServer{
		in:         bufio.NewReaderSize(in, 64*1024),
		out:        out,
		newClient:  factory,
		rootCtx:    rootCtx,
		rootCancel: rootCancel,
		ctrlCh:     make(chan []byte, 256),
		downlinkCh: make(chan []byte, 8),
		uplinkCh:   make(chan []byte, 16),
		writerDone: make(chan struct{}),
		uplinkDone: make(chan struct{}),
		akaPending: make(map[string]chan akaResponse),
	}
	s.uplinkRate.Store(mobilevowifi.DefaultSampleRate)
	return s
}

func writeFrame(w io.Writer, frameType byte, payload []byte) error {
	if len(payload) > maxFramePayloadBytes {
		return fmt.Errorf("frame payload %d exceeds limit %d", len(payload), maxFramePayloadBytes)
	}
	var hdr [5]byte
	binary.BigEndian.PutUint32(hdr[0:4], uint32(len(payload)))
	hdr[4] = frameType
	if _, err := w.Write(hdr[:]); err != nil {
		return err
	}
	if len(payload) > 0 {
		if _, err := w.Write(payload); err != nil {
			return err
		}
	}
	return nil
}

func readFrame(r io.Reader) (byte, []byte, error) {
	var hdr [5]byte
	if _, err := io.ReadFull(r, hdr[:]); err != nil {
		return 0, nil, err
	}
	length := binary.BigEndian.Uint32(hdr[0:4])
	if length > maxFramePayloadBytes {
		return 0, nil, fmt.Errorf("incoming frame length %d exceeds limit %d", length, maxFramePayloadBytes)
	}
	frameType := hdr[4]
	if frameType != FrameTypeControl && frameType != FrameTypePCM {
		return 0, nil, fmt.Errorf("unknown frame type 0x%02x", frameType)
	}
	var payload []byte
	if length > 0 {
		payload = make([]byte, length)
		if _, err := io.ReadFull(r, payload); err != nil {
			return 0, nil, err
		}
	}
	return frameType, payload, nil
}

func (s *helperServer) runWriter() {
	defer close(s.writerDone)
	for {
		// Strictly prioritize control frames (RPC responses, SIM AKA challenges,
		// events) over downlink audio frames so backpressure never blocks control.
		select {
		case ctrl, ok := <-s.ctrlCh:
			if !ok {
				return
			}
			if err := writeFrame(s.out, FrameTypeControl, ctrl); err != nil {
				s.rootCancel()
				return
			}
			continue
		default:
		}
		select {
		case ctrl, ok := <-s.ctrlCh:
			if !ok {
				return
			}
			if err := writeFrame(s.out, FrameTypeControl, ctrl); err != nil {
				s.rootCancel()
				return
			}
		case pcm, ok := <-s.downlinkCh:
			if !ok {
				continue
			}
			if err := writeFrame(s.out, FrameTypePCM, pcm); err != nil {
				s.rootCancel()
				return
			}
		}
	}
}

func (s *helperServer) runUplink() {
	defer close(s.uplinkDone)
	for pcm := range s.uplinkCh {
		s.clientMu.Lock()
		c := s.client
		s.clientMu.Unlock()
		if c == nil {
			continue
		}
		_ = c.PushUplinkPCM(int(s.uplinkRate.Load()), pcm)
	}
}

func (s *helperServer) sendControl(env ipcEnvelope) error {
	if s.writerClosed.Load() {
		return errors.New("ipc writer closed")
	}
	raw, err := json.Marshal(env)
	if err != nil {
		return err
	}
	select {
	case s.ctrlCh <- raw:
		return nil
	case <-s.rootCtx.Done():
		return s.rootCtx.Err()
	}
}

func (s *helperServer) enqueueDownlinkPCM(pcm []byte) {
	if len(pcm) == 0 || s.writerClosed.Load() {
		return
	}
	frame := append([]byte(nil), pcm...)
	select {
	case s.downlinkCh <- frame:
	default:
		// Drop oldest downlink audio frame when output pipe is saturated.
		select {
		case <-s.downlinkCh:
		default:
		}
		select {
		case s.downlinkCh <- frame:
		default:
		}
	}
}

func (s *helperServer) enqueueUplinkPCM(pcm []byte) {
	if len(pcm) == 0 {
		return
	}
	select {
	case s.uplinkCh <- pcm:
	default:
		// Drop oldest uplink audio frame so stdin reader never stalls control/AKA.
		select {
		case <-s.uplinkCh:
		default:
		}
		select {
		case s.uplinkCh <- pcm:
		default:
		}
	}
}

func (s *helperServer) OnAudioFormat(sampleRate int, channels int) {
	if sampleRate > 0 {
		s.uplinkRate.Store(int32(sampleRate))
	}
	_ = s.sendControl(ipcEnvelope{
		Type:       "audio_format",
		SampleRate: sampleRate,
		Channels:   channels,
	})
}

func (s *helperServer) OnDownlinkPCM(pcm []byte) {
	s.enqueueDownlinkPCM(pcm)
}

func (s *helperServer) AuthenticateAKA(app string, rand16, autn16 []byte) (mobilevowifi.AKAResult, error) {
	akaID := fmt.Sprintf("aka-%d", s.akaSeq.Add(1))
	respCh := make(chan akaResponse, 1)
	s.akaMu.Lock()
	s.akaPending[akaID] = respCh
	s.akaMu.Unlock()
	defer func() {
		s.akaMu.Lock()
		delete(s.akaPending, akaID)
		s.akaMu.Unlock()
	}()

	if err := s.sendControl(ipcEnvelope{
		Type:    "sim_aka_challenge",
		ID:      akaID,
		App:     app,
		RandHex: hex.EncodeToString(rand16),
		AutnHex: hex.EncodeToString(autn16),
	}); err != nil {
		return mobilevowifi.AKAResult{}, fmt.Errorf("send sim_aka_challenge: %w", err)
	}

	timer := time.NewTimer(akaChallengeTimeout)
	defer timer.Stop()
	select {
	case res := <-respCh:
		return res.res, res.err
	case <-s.rootCtx.Done():
		return mobilevowifi.AKAResult{}, s.rootCtx.Err()
	case <-timer.C:
		return mobilevowifi.AKAResult{}, fmt.Errorf("sim_aka_challenge %s timed out", akaID)
	}
}

func (s *helperServer) resolveAKAResult(env ipcEnvelope) {
	s.akaMu.Lock()
	ch, ok := s.akaPending[env.ID]
	delete(s.akaPending, env.ID)
	s.akaMu.Unlock()
	if !ok {
		return
	}
	var out akaResponse
	if env.AutsHex != "" {
		auts, err := hex.DecodeString(strings.TrimSpace(env.AutsHex))
		if err != nil {
			out.err = fmt.Errorf("invalid auts_hex: %w", err)
		} else {
			out.res.AUTS = auts
			if env.Error != "" {
				out.err = errors.New(env.Error)
			} else {
				out.err = errors.New("sim aka sync failure")
			}
		}
		ch <- out
		return
	}
	if !env.OK || strings.TrimSpace(env.Error) != "" {
		msg := strings.TrimSpace(env.Error)
		if msg == "" {
			msg = "sim aka authentication failed"
		}
		out.err = errors.New(msg)
		ch <- out
		return
	}
	var err error
	if out.res.RES, err = hex.DecodeString(strings.TrimSpace(env.ResHex)); err != nil {
		out.err = fmt.Errorf("invalid res_hex: %w", err)
	} else if out.res.CK, err = hex.DecodeString(strings.TrimSpace(env.CkHex)); err != nil {
		out.err = fmt.Errorf("invalid ck_hex: %w", err)
	} else if out.res.IK, err = hex.DecodeString(strings.TrimSpace(env.IkHex)); err != nil {
		out.err = fmt.Errorf("invalid ik_hex: %w", err)
	}
	ch <- out
}

func (s *helperServer) failAllPendingAKA(err error) {
	s.akaMu.Lock()
	pending := s.akaPending
	s.akaPending = make(map[string]chan akaResponse)
	s.akaMu.Unlock()
	for _, ch := range pending {
		select {
		case ch <- akaResponse{err: err}:
		default:
		}
	}
}

func (s *helperServer) teardownClient(ctx context.Context) error {
	s.clientMu.Lock()
	c := s.client
	s.clientMu.Unlock()
	if c == nil {
		return nil
	}
	return c.Unregister(ctx)
}

func (s *helperServer) handleRPC(env ipcEnvelope) {
	defer s.rpcWG.Done()

	reply := ipcEnvelope{
		Type: "rpc_result",
		ID:   env.ID,
	}
	setError := func(err error) {
		reply.OK = false
		reply.Error = err.Error()
		var regErr *mobilevowifi.RegistrationError
		if errors.As(err, &regErr) {
			reply.ErrorCode = regErr.Code
			reply.ErrorLayer = regErr.Layer
			reply.SIPCode = regErr.StatusCode
			reply.RetryAfterMS = regErr.RetryAfterMS
			reply.Permanent = regErr.Permanent
		}
	}

	switch env.Method {
	case "hello":
		reply.OK = true
		reply.Result = helloResult{
			ProtocolVersion: helperProtocolVersion,
			BuildVersion:    buildidentity.Read().DisplayVersion(),
			SupportedCodecs: mobilevowifi.SupportedCodecs(),
		}
		_ = s.sendControl(reply)

	case "status":
		s.clientMu.Lock()
		c := s.client
		s.clientMu.Unlock()
		st := mobilevowifi.Status{State: "stopped", Code: "stopped"}
		if c != nil {
			st = c.Status()
		}
		reply.OK = true
		reply.Result = statusResult{Status: st, SupportedCodecs: mobilevowifi.SupportedCodecs()}
		_ = s.sendControl(reply)

	case "resolve_carrier_compat":
		var params registerParams
		if len(env.Params) > 0 {
			if err := json.Unmarshal(env.Params, &params); err != nil {
				setError(fmt.Errorf("decode resolve_carrier_compat params: %w", err))
				_ = s.sendControl(reply)
				return
			}
		}
		mcc := strings.TrimSpace(params.MCC)
		mnc := strings.TrimSpace(params.MNC)
		hplmn := strings.TrimSpace(params.HPLMN)
		if mcc != "" && !isExactASCIIDigits(mcc, 3, 3) {
			setError(fmt.Errorf("invalid MCC %q: must be 3 ASCII digits", mcc))
			_ = s.sendControl(reply)
			return
		}
		if mnc != "" && !isExactASCIIDigits(mnc, 2, 3) {
			setError(fmt.Errorf("invalid MNC %q: must be 2 or 3 ASCII digits", mnc))
			_ = s.sendControl(reply)
			return
		}
		if hplmn != "" {
			clean := strings.ReplaceAll(strings.ReplaceAll(hplmn, "-", ""), "/", "")
			if !isExactASCIIDigits(clean, 5, 6) {
				setError(fmt.Errorf("invalid HPLMN %q: must be 5 or 6 ASCII digits", hplmn))
				_ = s.sendControl(reply)
				return
			}
			if mcc == "" {
				mcc = clean[:3]
			}
			if mnc == "" {
				mnc = clean[3:]
			}
			if mcc+mnc != clean {
				setError(fmt.Errorf("HPLMN %q does not match MCC %q + MNC %q", hplmn, mcc, mnc))
				_ = s.sendControl(reply)
				return
			}
		}
		if mcc == "" || mnc == "" {
			setError(errors.New("valid MCC and MNC (or 5-6 digit HPLMN) are required to resolve carrier compatibility"))
			_ = s.sendControl(reply)
			return
		}
		epdgFQDN, fqdnErr := mobilevowifi.DeriveEPDGFQDN(mcc, mnc)
		if fqdnErr != nil {
			setError(fmt.Errorf("derive epdg fqdn: %w", fqdnErr))
			_ = s.sendControl(reply)
			return
		}
		cfg := mobilevowifi.Config{
			CardID: strings.TrimSpace(params.CardID),
			IMSI:   strings.TrimSpace(params.IMSI),
			MCC:    mcc,
			MNC:    mnc,
			HPLMN:  mcc + mnc,
			ICCID:  strings.TrimSpace(params.ICCID),
			EFSPN:  strings.TrimSpace(params.EFSPN),
			EFGID1: strings.TrimSpace(params.EFGID1),
			EFGID2: strings.TrimSpace(params.EFGID2),
		}
		compat := mobilevowifi.ResolveCarrierCompat(cfg)
		reply.OK = true
		reply.Result = carrierCompatResult{
			ProfileName:       compat.ProfileName,
			Score:             compat.Score,
			EPDGFQDN:          epdgFQDN,
			IMSAPN:            compat.IMSAPN,
			AccessNetworkInfo: compat.AccessNetworkInfo,
			AccessType:        compat.AccessType,
			PDNFamily:         compat.PDNFamily,
			SIPNetwork:        compat.SIPNetwork,
			Codec:             compat.Codec,
			UserAgent:         compat.UserAgent,
			VisitedNetworkID:  compat.VisitedNetworkID,
			UserEqualsPhone:   compat.UserEqualsPhone,
		}
		_ = s.sendControl(reply)

	case "register":
		var params registerParams
		if err := json.Unmarshal(env.Params, &params); err != nil {
			setError(fmt.Errorf("decode register params: %w", err))
			_ = s.sendControl(reply)
			return
		}
		cfg := mobilevowifi.Config{
			LineID:            params.LineID,
			DeviceID:          params.DeviceID,
			TraceID:           params.TraceID,
			CardID:            params.CardID,
			IMSI:              params.IMSI,
			MCC:               params.MCC,
			MNC:               params.MNC,
			EFSPN:             params.EFSPN,
			EFGID1:            params.EFGID1,
			EFGID2:            params.EFGID2,
			HPLMN:             params.HPLMN,
			ICCID:             params.ICCID,
			IMEI:              params.IMEI,
			SMSC:              params.SMSC,
			EPDGAddress:       params.EPDGAddress,
			PCSCF:             params.PCSCF,
			IMSAPN:            params.IMSAPN,
			IDRMode:           params.IDRMode,
			PDNFamily:         params.PDNFamily,
			IMPI:              params.IMPI,
			IMPU:              params.IMPU,
			IMSDomain:         params.IMSDomain,
			AKAAppPreference:  params.AKAAppPreference,
			UserAgent:         params.UserAgent,
			AccessNetworkInfo: params.AccessNetworkInfo,
			VisitedNetworkID:  params.VisitedNetworkID,
			AccessType:        params.AccessType,
			UserEqualsPhone:   params.UserEqualsPhone,
			SIPNetwork:        params.SIPNetwork,
			SIPServer:         params.SIPServer,
			SIPExpires:        params.SIPExpires,
			RekeyMinutes:      params.RekeyMinutes,
			IKERekeyMinutes:   params.IKERekeyMinutes,
			MTU:               params.MTU,
			Codec:             params.Codec,
			ProxyURL:          params.ProxyURL,
			ProxyProfile:      params.ProxyProfile,
			SIMAuth:           s,
			Audio:             s,
			OnEvent: func(ev mobilevowifi.Event) {
				evCopy := ev
				_ = s.sendControl(ipcEnvelope{Type: "event", Event: &evCopy})
			},
		}
		client, err := s.newClient(cfg)
		if err != nil {
			setError(err)
			_ = s.sendControl(reply)
			return
		}
		s.clientMu.Lock()
		prev := s.client
		prevConcrete := s.prevConcrete
		if prevConcrete != nil {
			client.CarryRetryStateFrom(prevConcrete)
		}
		s.client = client
		if concrete, ok := client.(*mobilevowifi.Client); ok {
			s.prevConcrete = concrete
		}
		s.clientMu.Unlock()

		if prev != nil {
			unregCtx, cancel := context.WithTimeout(s.rootCtx, shutdownGraceTimeout)
			_ = prev.Unregister(unregCtx)
			cancel()
		}
		if err := client.Register(s.rootCtx); err != nil {
			setError(err)
			reply.Result = statusResult{Status: client.Status(), SupportedCodecs: mobilevowifi.SupportedCodecs()}
			_ = s.sendControl(reply)
			return
		}
		reply.OK = true
		reply.Result = statusResult{Status: client.Status(), SupportedCodecs: mobilevowifi.SupportedCodecs()}
		_ = s.sendControl(reply)

	case "unregister":
		unregCtx, cancel := context.WithTimeout(s.rootCtx, shutdownGraceTimeout)
		err := s.teardownClient(unregCtx)
		cancel()
		s.clientMu.Lock()
		c := s.client
		s.clientMu.Unlock()
		st := mobilevowifi.Status{State: "stopped", Code: "stopped"}
		if c != nil {
			st = c.Status()
		}
		if err != nil {
			setError(err)
			reply.Result = statusResult{Status: st, SupportedCodecs: mobilevowifi.SupportedCodecs()}
		} else {
			reply.OK = true
			reply.Result = statusResult{Status: st, SupportedCodecs: mobilevowifi.SupportedCodecs()}
		}
		_ = s.sendControl(reply)

	case "dial":
		var params dialParams
		if err := json.Unmarshal(env.Params, &params); err != nil {
			setError(fmt.Errorf("decode dial params: %w", err))
			_ = s.sendControl(reply)
			return
		}
		s.clientMu.Lock()
		c := s.client
		s.clientMu.Unlock()
		if c == nil {
			setError(mobilevowifi.ErrNotRegistered)
			_ = s.sendControl(reply)
			return
		}
		res, err := c.DialWithOutcome(s.rootCtx, params.CallID, params.Callee)
		reply.Result = res
		if err != nil {
			setError(err)
			reply.SIPCode = res.SIPCode
			reply.RetryAfterMS = res.RetryAfterMS
		} else {
			reply.OK = true
		}
		_ = s.sendControl(reply)

	case "answer":
		var params callIDParams
		_ = json.Unmarshal(env.Params, &params)
		s.clientMu.Lock()
		c := s.client
		s.clientMu.Unlock()
		if c == nil {
			setError(mobilevowifi.ErrNotRegistered)
			_ = s.sendControl(reply)
			return
		}
		res, err := c.AnswerWithOutcome(s.rootCtx, params.CallID)
		reply.Result = res
		if err != nil {
			setError(err)
		} else {
			reply.OK = true
		}
		_ = s.sendControl(reply)

	case "reject":
		var params callIDParams
		_ = json.Unmarshal(env.Params, &params)
		s.clientMu.Lock()
		c := s.client
		s.clientMu.Unlock()
		if c == nil {
			setError(mobilevowifi.ErrNotRegistered)
			_ = s.sendControl(reply)
			return
		}
		if err := c.Reject(params.CallID); err != nil {
			setError(err)
		} else {
			reply.OK = true
		}
		_ = s.sendControl(reply)

	case "hangup":
		var params callIDParams
		_ = json.Unmarshal(env.Params, &params)
		s.clientMu.Lock()
		c := s.client
		s.clientMu.Unlock()
		if c == nil {
			setError(mobilevowifi.ErrCallNotFound)
			_ = s.sendControl(reply)
			return
		}
		hangupCtx, cancel := context.WithTimeout(s.rootCtx, shutdownGraceTimeout)
		err := c.Hangup(hangupCtx, params.CallID)
		cancel()
		reply.Result = statusResult{Status: c.Status(), SupportedCodecs: mobilevowifi.SupportedCodecs()}
		if err != nil {
			setError(err)
		} else {
			reply.OK = true
		}
		_ = s.sendControl(reply)

	case "clear_uncertain_call":
		var params callIDParams
		_ = json.Unmarshal(env.Params, &params)
		s.clientMu.Lock()
		c := s.client
		s.clientMu.Unlock()
		cleared := false
		if c != nil {
			cleared = c.ClearUncertainCall(params.CallID)
		}
		reply.OK = true
		reply.Result = map[string]any{"cleared": cleared}
		_ = s.sendControl(reply)

	case "dtmf":
		var params dtmfParams
		if err := json.Unmarshal(env.Params, &params); err != nil {
			setError(fmt.Errorf("decode dtmf params: %w", err))
			_ = s.sendControl(reply)
			return
		}
		s.clientMu.Lock()
		c := s.client
		s.clientMu.Unlock()
		if c == nil {
			setError(mobilevowifi.ErrCallNotFound)
			_ = s.sendControl(reply)
			return
		}
		if err := c.SendDTMF(s.rootCtx, params.CallID, params.Signal, params.DurationMS); err != nil {
			setError(err)
		} else {
			reply.OK = true
		}
		_ = s.sendControl(reply)

	case "send_sms":
		var params sendSMSParams
		if err := json.Unmarshal(env.Params, &params); err != nil {
			setError(fmt.Errorf("decode send_sms params: %w", err))
			_ = s.sendControl(reply)
			return
		}
		s.clientMu.Lock()
		c := s.client
		s.clientMu.Unlock()
		if c == nil {
			setError(mobilevowifi.ErrNotRegistered)
			_ = s.sendControl(reply)
			return
		}
		out, err := c.SendSMSWithResult(s.rootCtx, params.MessageID, params.Recipient, params.Body)
		reply.Result = out
		if err != nil {
			setError(err)
		} else {
			reply.OK = true
		}
		_ = s.sendControl(reply)

	case "shutdown":
		s.shutdownOnce.Do(func() {
			unregCtx, cancel := context.WithTimeout(context.Background(), shutdownGraceTimeout)
			err := s.teardownClient(unregCtx)
			cancel()
			ack := ipcEnvelope{Type: "shutdown_ack", ID: env.ID, OK: err == nil}
			if err != nil {
				ack.Error = err.Error()
			}
			_ = s.sendControl(ack)
			s.rootCancel()
		})

	default:
		setError(fmt.Errorf("unknown ipc method %q", env.Method))
		_ = s.sendControl(reply)
	}
}

func (s *helperServer) Run() error {
	go s.runWriter()
	go s.runUplink()

	var readErr error
	for {
		frameType, payload, err := readFrame(s.in)
		if err != nil {
			if !errors.Is(err, io.EOF) {
				readErr = err
			}
			break
		}
		if frameType == FrameTypePCM {
			s.enqueueUplinkPCM(payload)
			continue
		}
		var env ipcEnvelope
		if err := json.Unmarshal(payload, &env); err != nil {
			_ = s.sendControl(ipcEnvelope{Type: "error", Error: fmt.Sprintf("invalid control json: %v", err)})
			continue
		}
		switch env.Type {
		case "sim_aka_result":
			// Resolve synchronously in reader loop so in-flight register/dial RPCs
			// awaiting sim_aka_challenge are never head-of-line blocked.
			s.resolveAKAResult(env)
		case "rpc":
			if env.Method == "shutdown" {
				s.rpcWG.Add(1)
				go s.handleRPC(env)
				// Wait briefly for shutdown_ack to enqueue before exiting reader.
				<-s.rootCtx.Done()
				goto done
			}
			s.rpcWG.Add(1)
			go s.handleRPC(env)
		}
	}

done:
	s.shutdownOnce.Do(func() {
		s.rootCancel()
		s.failAllPendingAKA(errors.New("helper stdin closed"))
		unregCtx, cancel := context.WithTimeout(context.Background(), shutdownGraceTimeout)
		_ = s.teardownClient(unregCtx)
		cancel()
	})
	s.failAllPendingAKA(errors.New("helper shutting down"))
	s.rpcWG.Wait()
	close(s.uplinkCh)
	<-s.uplinkDone
	s.writerClosed.Store(true)
	close(s.ctrlCh)
	<-s.writerDone
	return readErr
}

func isExactASCIIDigits(value string, minLen, maxLen int) bool {
	if len(value) < minLen || len(value) > maxLen {
		return false
	}
	for i := 0; i < len(value); i++ {
		if value[i] < '0' || value[i] > '9' {
			return false
		}
	}
	return true
}

func runSelfTestCodecs(w io.Writer) int {
	err := mobilevowifi.SelfTestCodecs()
	out := map[string]any{
		"ok":     err == nil,
		"codecs": mobilevowifi.SupportedCodecs(),
	}
	if err != nil {
		out["error"] = err.Error()
	}
	_ = json.NewEncoder(w).Encode(out)
	if err != nil {
		return 1
	}
	return 0
}

func main() {
	log.SetOutput(os.Stderr)
	selfTest := flag.Bool("selftest-codecs", false, "verify native AMR-WB, AMR-NB, PCMA, and PCMU codec round-trips")
	stdioIPC := flag.Bool("stdio-ipc", false, "run framed binary+JSON VoWiFi IPC over stdin/stdout")
	flag.Parse()

	if *selfTest {
		os.Exit(runSelfTestCodecs(os.Stdout))
	}
	if !*stdioIPC {
		fmt.Fprintln(os.Stderr, "mdd-local-vowifi-helper: specify -selftest-codecs or -stdio-ipc")
		os.Exit(2)
	}

	srv := newHelperServer(os.Stdin, os.Stdout, nil)
	if err := srv.Run(); err != nil {
		fmt.Fprintf(os.Stderr, "mdd-local-vowifi-helper: %v\n", err)
		os.Exit(1)
	}
}
