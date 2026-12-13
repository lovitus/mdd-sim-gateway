// SPDX-License-Identifier: AGPL-3.0-only

package outerudp

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net/netip"
	"strings"

	"golang.org/x/net/dns/dnsmessage"
)

const edns0OptionClientSubnet uint16 = 8

func alternate3GPPHostname(host string) string {
	host = strings.ToLower(strings.TrimSuffix(strings.TrimSpace(host), "."))
	const prefix = "epdg.epc.mnc"
	if !strings.HasPrefix(host, prefix) {
		return ""
	}
	rest := host[len(prefix):]
	dot := strings.Index(rest, ".")
	if dot <= 0 {
		return ""
	}
	mnc := rest[:dot]
	suffix := rest[dot:]
	if len(mnc) == 3 && strings.HasPrefix(mnc, "0") {
		return prefix + mnc[1:] + suffix
	}
	if len(mnc) == 2 {
		return prefix + "0" + mnc + suffix
	}
	return ""
}

func buildECSClientSubnetOption(subnet string) ([]byte, error) {
	prefix, err := netip.ParsePrefix(strings.TrimSpace(subnet))
	if err != nil {
		return nil, err
	}
	prefix = prefix.Masked()
	addr := prefix.Addr().Unmap()
	bits := prefix.Bits()
	var family uint16
	var rawAddr []byte
	if addr.Is4() {
		family = 1
		a4 := addr.As4()
		rawAddr = a4[:]
	} else if addr.Is6() {
		family = 2
		a16 := addr.As16()
		rawAddr = a16[:]
	} else {
		return nil, errors.New("invalid ECS subnet IP")
	}
	addrBytes := (bits + 7) / 8
	if addrBytes > len(rawAddr) {
		addrBytes = len(rawAddr)
	}
	data := make([]byte, 4+addrBytes)
	binary.BigEndian.PutUint16(data[0:2], family)
	data[2] = byte(bits)
	data[3] = 0 // SCOPE PREFIX-LENGTH = 0 in query
	copy(data[4:], rawAddr[:addrBytes])
	// Zero any trailing non-prefix bits in the last partial byte per RFC 7871.
	if rem := bits % 8; rem != 0 && addrBytes > 0 {
		data[3+addrBytes] &= 0xff << (8 - rem)
	}
	return data, nil
}

func buildECSTCPQuery(host string, qtype dnsmessage.Type, subnet string) (uint16, []byte, error) {
	fqdn := strings.TrimSuffix(strings.TrimSpace(host), ".") + "."
	name, err := dnsmessage.NewName(fqdn)
	if err != nil {
		return 0, nil, err
	}
	ecsData, err := buildECSClientSubnetOption(subnet)
	if err != nil {
		return 0, nil, err
	}
	var idBytes [2]byte
	if _, err := rand.Read(idBytes[:]); err != nil {
		return 0, nil, err
	}
	queryID := binary.BigEndian.Uint16(idBytes[:])
	builder := dnsmessage.NewBuilder(nil, dnsmessage.Header{
		ID:               queryID,
		RecursionDesired: true,
	})
	if err := builder.StartQuestions(); err != nil {
		return 0, nil, err
	}
	if err := builder.Question(dnsmessage.Question{
		Name:  name,
		Type:  qtype,
		Class: dnsmessage.ClassINET,
	}); err != nil {
		return 0, nil, err
	}
	if err := builder.StartAdditionals(); err != nil {
		return 0, nil, err
	}
	rootName, _ := dnsmessage.NewName(".")
	if err := builder.OPTResource(dnsmessage.ResourceHeader{
		Name:  rootName,
		Type:  dnsmessage.TypeOPT,
		Class: dnsmessage.Class(4096),
	}, dnsmessage.OPTResource{
		Options: []dnsmessage.Option{{
			Code: edns0OptionClientSubnet,
			Data: ecsData,
		}},
	}); err != nil {
		return 0, nil, err
	}
	wire, err := builder.Finish()
	if err != nil {
		return 0, nil, err
	}
	framed := make([]byte, 2+len(wire))
	binary.BigEndian.PutUint16(framed[:2], uint16(len(wire)))
	copy(framed[2:], wire)
	return queryID, framed, nil
}

func parseECSResponse(wire []byte, wantID uint16) ([]netip.Addr, error) {
	var parser dnsmessage.Parser
	header, err := parser.Start(wire)
	if err != nil {
		return nil, err
	}
	if !header.Response || header.ID != wantID {
		return nil, errors.New("mismatched DNS response header")
	}
	if header.RCode != dnsmessage.RCodeSuccess {
		return nil, fmt.Errorf("DNS response rcode=%s", header.RCode)
	}
	if err := parser.SkipAllQuestions(); err != nil {
		return nil, err
	}
	var out []netip.Addr
	for {
		rh, err := parser.AnswerHeader()
		if errors.Is(err, dnsmessage.ErrSectionDone) {
			break
		}
		if err != nil {
			return nil, err
		}
		switch rh.Type {
		case dnsmessage.TypeA:
			res, err := parser.AResource()
			if err != nil {
				return nil, err
			}
			out = append(out, netip.AddrFrom4(res.A))
		case dnsmessage.TypeAAAA:
			res, err := parser.AAAAResource()
			if err != nil {
				return nil, err
			}
			out = append(out, netip.AddrFrom16(res.AAAA))
		default:
			if err := parser.SkipAnswer(); err != nil {
				return nil, err
			}
		}
	}
	return usableAddresses(out), nil
}

func lookupECSOverTCP(ctx context.Context, proxyURL string, dial DialContextFunc, host, subnet string) ([]netip.Addr, error) {
	if dial == nil {
		return nil, errors.New("ECS DNS dialer is unavailable")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	var lastErr error
	for _, qtype := range []dnsmessage.Type{dnsmessage.TypeA, dnsmessage.TypeAAAA} {
		for _, server := range proxyDNSServers {
			queryID, framed, err := buildECSTCPQuery(host, qtype, subnet)
			if err != nil {
				lastErr = err
				continue
			}
			conn, err := dial(ctx, proxyURL, server, proxyDNSTimeout)
			if err != nil {
				lastErr = err
				continue
			}
			if deadline := connectionDeadline(ctx, proxyDNSTimeout); !deadline.IsZero() {
				_ = conn.SetDeadline(deadline)
			}
			if _, err := conn.Write(framed); err != nil {
				_ = conn.Close()
				lastErr = err
				continue
			}
			var lenBuf [2]byte
			if _, err := io.ReadFull(conn, lenBuf[:]); err != nil {
				_ = conn.Close()
				lastErr = err
				continue
			}
			respLen := int(binary.BigEndian.Uint16(lenBuf[:]))
			if respLen <= 0 || respLen > 65535 {
				_ = conn.Close()
				lastErr = errors.New("invalid DNS TCP response length")
				continue
			}
			respWire := make([]byte, respLen)
			_, readErr := io.ReadFull(conn, respWire)
			_ = conn.Close()
			if readErr != nil {
				lastErr = readErr
				continue
			}
			addrs, err := parseECSResponse(respWire, queryID)
			if err == nil && len(addrs) > 0 {
				return addrs, nil
			}
			if err != nil {
				lastErr = err
			}
		}
	}
	if lastErr == nil {
		lastErr = errors.New("ECS GeoDNS returned no usable addresses")
	}
	return nil, lastErr
}
