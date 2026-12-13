//go:build linux

package linuxmodem

import (
	"bytes"
	"errors"
	"testing"
	"time"

	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/agentat"
	"go.bug.st/serial"
	"golang.org/x/sys/unix"
)

func TestOpenLinuxATFallsBackOnlyForNonTermiosWWANDevices(t *testing.T) {
	wwanCandidate := agentat.Candidate{Name: "wwan0at0", USB: true}
	usbCandidate := agentat.Candidate{Name: "ttyUSB2", USB: true}

	wwanOpened := false
	fakeWWAN := &fakeSerialPort{}
	port, err := openLinuxATWith(
		wwanCandidate,
		func(string, *serial.Mode) (serial.Port, error) {
			return nil, unix.ENOTTY
		},
		func(path string) (agentat.Port, error) {
			wwanOpened = true
			if path != "/dev/wwan0at0" {
				t.Fatalf("unexpected WWAN device path %q", path)
			}
			return fakeWWAN, nil
		},
	)
	if err != nil || !wwanOpened || port != fakeWWAN {
		t.Fatalf("expected /dev/wwan0at0 ENOTTY fallback to succeed, got port=%v opened=%v err=%v", port, wwanOpened, err)
	}

	// Permission error must NOT trigger WWAN fallback even on wwan0at0.
	wwanOpened = false
	port, err = openLinuxATWith(
		wwanCandidate,
		func(string, *serial.Mode) (serial.Port, error) {
			return nil, errors.New("permission denied")
		},
		func(string) (agentat.Port, error) {
			wwanOpened = true
			return fakeWWAN, nil
		},
	)
	if err == nil || wwanOpened {
		t.Fatalf("did not expect permission error to trigger WWAN fallback, opened=%v err=%v", wwanOpened, err)
	}

	// Standard USB TTY must NEVER bypass strict serial.Open even if ENOTTY occurs.
	usbFallbackCalled := false
	_, err = openLinuxATWith(
		usbCandidate,
		func(string, *serial.Mode) (serial.Port, error) {
			return nil, unix.ENOTTY
		},
		func(string) (agentat.Port, error) {
			usbFallbackCalled = true
			return fakeWWAN, nil
		},
	)
	if err == nil || usbFallbackCalled {
		t.Fatalf("standard USB TTY ttyUSB2 must not fall back to raw WWAN open: err=%v fallback=%v", err, usbFallbackCalled)
	}
}

func TestNativeWWANATTransportReadWriteTimeoutResetDrainClose(t *testing.T) {
	fds, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_STREAM, 0)
	if err != nil {
		t.Fatal(err)
	}
	peerFD := fds[1]
	defer unix.Close(peerFD)

	transport, err := newNativeWWANATTransport(fds[0])
	if err != nil {
		_ = unix.Close(fds[0])
		t.Fatal(err)
	}
	defer transport.Close()

	if err := transport.SetReadTimeout(40 * time.Millisecond); err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 64)
	n, err := transport.Read(buf)
	if err != nil || n != 0 {
		t.Fatalf("expected (0, nil) on read timeout, got (%d, %v)", n, err)
	}

	if _, err := transport.Write([]byte("AT\r")); err != nil {
		t.Fatalf("Write failed: %v", err)
	}
	peerBuf := make([]byte, 16)
	pn, err := unix.Read(peerFD, peerBuf)
	if err != nil || string(peerBuf[:pn]) != "AT\r" {
		t.Fatalf("peer read=%q err=%v", string(peerBuf[:pn]), err)
	}

	if _, err := unix.Write(peerFD, []byte("STALE\r\n")); err != nil {
		t.Fatal(err)
	}
	if err := transport.ResetInputBuffer(); err != nil {
		t.Fatalf("ResetInputBuffer failed: %v", err)
	}
	if _, err := unix.Write(peerFD, []byte("OK\r\n")); err != nil {
		t.Fatal(err)
	}
	n, err = transport.Read(buf)
	if err != nil || !bytes.Equal(buf[:n], []byte("OK\r\n")) {
		t.Fatalf("Read after reset=%q err=%v", string(buf[:n]), err)
	}
	if err := transport.Drain(); err != nil {
		t.Fatalf("Drain on non-TTY socketpair should ignore ENOTTY/EINVAL, got %v", err)
	}
	if err := transport.Close(); err != nil {
		t.Fatalf("Close failed: %v", err)
	}
}
