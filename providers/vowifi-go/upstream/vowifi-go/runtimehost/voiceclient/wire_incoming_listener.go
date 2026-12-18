package voiceclient

import (
	"bufio"
	"context"
	"errors"
	"net"
	"strings"
	"time"
)

// The peer may open its own TCP flow or UDP datagrams to the protected Contact
// server port-us (TS 33.203 section 7.1). Dialing the registrar does not create
// those listening sockets.
func (f *WireSIPFlow) listenIncomingLocked() error {
	if f.IncomingHandler == nil || !strings.HasPrefix(f.network, "tcp") {
		return nil
	}
	if f.ListenContext == nil && f.ListenPacketContext == nil {
		return nil
	}
	address := f.incomingAddress
	if address == "" {
		address = f.conn.LocalAddr().String()
	}
	peerHost, _, err := net.SplitHostPort(f.conn.RemoteAddr().String())
	if err != nil {
		return err
	}
	ctx := f.connContext
	if f.ListenContext != nil {
		listener, err := f.ListenContext(ctx, f.network, address)
		if err != nil {
			return err
		}
		f.incomingListener = listener
		if f.incomingConns == nil {
			f.incomingConns = make(map[net.Conn]struct{})
		}
		go f.acceptIncoming(ctx, listener, peerHost)
	}
	if f.ListenPacketContext != nil && f.incomingAddress != "" {
		udpNet := "udp"
		switch f.network {
		case "tcp4":
			udpNet = "udp4"
		case "tcp6":
			udpNet = "udp6"
		}
		pc, err := f.ListenPacketContext(ctx, udpNet, f.incomingAddress)
		if err != nil {
			return err
		}
		f.incomingUDP = pc
		go f.serveIncomingUDP(ctx, pc, peerHost)
	}
	return nil
}

func (f *WireSIPFlow) acceptIncoming(ctx context.Context, listener net.Listener, peerHost string) {
	for {
		conn, err := listener.Accept()
		if err != nil {
			return
		}
		host, _, err := net.SplitHostPort(conn.RemoteAddr().String())
		// Validate matching P-CSCF IP while allowing ephemeral source ports (port-c).
		if err != nil || !net.ParseIP(host).Equal(net.ParseIP(peerHost)) {
			_ = conn.Close()
			continue
		}
		f.mu.Lock()
		if f.incomingListener != listener || ctx.Err() != nil || len(f.incomingConns) >= 2 {
			f.mu.Unlock()
			_ = conn.Close()
			continue
		}
		f.incomingConns[conn] = struct{}{}
		f.mu.Unlock()
		go f.servePeerConnection(ctx, listener, conn)
	}
}

func (f *WireSIPFlow) servePeerConnection(parent context.Context, listener net.Listener, conn net.Conn) {
	ctx, cancel := context.WithCancel(parent)
	defer func() {
		cancel()
		_ = conn.Close()
		f.mu.Lock()
		delete(f.incomingConns, conn)
		f.mu.Unlock()
	}()
	reader := bufio.NewReader(conn)
	for ctx.Err() == nil {
		raw, err := readSIPStreamMessage(reader)
		if err != nil {
			return
		}
		f.mu.Lock()
		if f.incomingListener != listener || ctx.Err() != nil {
			err = errors.New("incoming SIP flow replaced")
		} else {
			_, err = f.handleIncomingWireLocked(ctx, conn, raw)
		}
		f.mu.Unlock()
		if err != nil {
			return
		}
	}
}

func (f *WireSIPFlow) serveIncomingUDP(ctx context.Context, pc net.PacketConn, peerHost string) {
	buf := make([]byte, 65535)
	for ctx.Err() == nil {
		n, raddr, err := pc.ReadFrom(buf)
		if err != nil {
			return
		}
		host, _, err := net.SplitHostPort(raddr.String())
		// Validate matching P-CSCF IP while allowing ephemeral source ports.
		if err != nil || !net.ParseIP(host).Equal(net.ParseIP(peerHost)) {
			continue
		}
		datagram := append([]byte(nil), buf[:n]...)
		reply := udpReplyConn{pc: pc, local: pc.LocalAddr(), raddr: raddr}
		f.mu.Lock()
		active := f.incomingUDP == pc && ctx.Err() == nil
		if active {
			_, err = f.handleIncomingWireLocked(ctx, reply, datagram)
		}
		f.mu.Unlock()
		if !active || err != nil {
			return
		}
	}
}

type udpReplyConn struct {
	pc    net.PacketConn
	local net.Addr
	raddr net.Addr
}

func (c udpReplyConn) Read([]byte) (int, error)        { return 0, errors.New("udpReplyConn is write-only") }
func (c udpReplyConn) Write(p []byte) (int, error)     { return c.pc.WriteTo(p, c.raddr) }
func (c udpReplyConn) Close() error                    { return nil }
func (c udpReplyConn) LocalAddr() net.Addr             { return c.local }
func (c udpReplyConn) RemoteAddr() net.Addr            { return c.raddr }
func (c udpReplyConn) SetDeadline(t time.Time) error   { return c.pc.SetWriteDeadline(t) }
func (c udpReplyConn) SetReadDeadline(time.Time) error { return nil }
func (c udpReplyConn) SetWriteDeadline(t time.Time) error {
	return c.pc.SetWriteDeadline(t)
}
