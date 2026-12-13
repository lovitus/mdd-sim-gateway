//go:build linux

package linuxmodem

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/agentat"
	"go.bug.st/serial"
	"golang.org/x/sys/unix"
)

type usbGeneration struct {
	PhysicalID   string
	Generation   string
	AttachmentID string
}

func resolveUSBGeneration(sysRoot string, ports []string) (usbGeneration, error) {
	sysRoot = filepath.Clean(sysRoot)
	if !filepath.IsAbs(sysRoot) || len(ports) == 0 {
		return usbGeneration{}, errors.New("invalid Linux modem sysfs discovery request")
	}
	var physical, bus, device string
	for _, name := range ports {
		name = strings.TrimSpace(name)
		if name == "" || filepath.Base(name) != name {
			return usbGeneration{}, errors.New("ModemManager returned an invalid AT port")
		}
		path, err := filepath.EvalSymlinks(filepath.Join(sysRoot, "class", "tty", name, "device"))
		if err != nil {
			return usbGeneration{}, err
		}
		current, currentBus, currentDevice, err := findUSBPhysical(sysRoot, path)
		if err != nil {
			return usbGeneration{}, err
		}
		if physical != "" && physical != current {
			return usbGeneration{}, errors.New("ModemManager grouped AT ports from different USB devices")
		}
		physical, bus, device = current, currentBus, currentDevice
	}
	if physical == "" {
		return usbGeneration{}, errors.New("Linux modem has no exact USB parent")
	}
	generation := fmt.Sprintf("%s@%s:%s", physical, bus, device)
	digest := sha256.Sum256([]byte(generation))
	return usbGeneration{
		PhysicalID: physical, Generation: generation,
		AttachmentID: "linux-usb-" + hex.EncodeToString(digest[:12]),
	}, nil
}

func findUSBPhysical(sysRoot, start string) (path, bus, device string, err error) {
	sysRoot = filepath.Clean(sysRoot)
	current := filepath.Clean(start)
	for {
		relative, relErr := filepath.Rel(sysRoot, current)
		if relErr != nil || relative == ".." || strings.HasPrefix(relative, ".."+string(filepath.Separator)) {
			return "", "", "", errors.New("Linux modem sysfs path escaped the configured root")
		}
		vendor, vendorErr := readSysfsToken(filepath.Join(current, "idVendor"), 4, 4, 16)
		product, productErr := readSysfsToken(filepath.Join(current, "idProduct"), 4, 4, 16)
		busValue, busErr := readSysfsToken(filepath.Join(current, "busnum"), 1, 3, 10)
		deviceValue, deviceErr := readSysfsToken(filepath.Join(current, "devnum"), 1, 3, 10)
		if errors.Join(vendorErr, productErr, busErr, deviceErr) == nil && vendor != "0000" && product != "0000" {
			return current, busValue, deviceValue, nil
		}
		if current == sysRoot {
			break
		}
		parent := filepath.Dir(current)
		if parent == current {
			break
		}
		current = parent
	}
	return "", "", "", errors.New("Linux modem AT port has no USB device ancestor")
}

func readSysfsToken(path string, minimum, maximum, base int) (string, error) {
	payload, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	value := strings.TrimSpace(string(payload))
	if len(value) < minimum || len(value) > maximum {
		return "", errors.New("sysfs token has invalid width")
	}
	if _, err := strconv.ParseUint(value, base, 32); err != nil {
		return "", errors.New("sysfs token is not numeric")
	}
	return strings.ToLower(value), nil
}

func linuxATCandidates(snapshot modemSnapshot, physicalID string) []agentat.Candidate {
	result := make([]agentat.Candidate, 0, len(snapshot.ATPorts))
	for _, name := range snapshot.ATPorts {
		result = append(result, agentat.Candidate{
			Name: name, Product: strings.TrimSpace(snapshot.Manufacturer + " " + snapshot.Model),
			USB: true, PhysicalID: physicalID,
		})
	}
	return result
}

func openLinuxAT(candidate agentat.Candidate) (agentat.Port, error) {
	return openLinuxATWith(candidate, func(path string, mode *serial.Mode) (serial.Port, error) {
		return serial.Open(path, mode)
	}, openNativeWWANAT)
}

func openLinuxATWith(
	candidate agentat.Candidate,
	openSerial func(string, *serial.Mode) (serial.Port, error),
	openWWAN func(string) (agentat.Port, error),
) (agentat.Port, error) {
	if candidate.Name == "" || filepath.Base(candidate.Name) != candidate.Name {
		return nil, errors.New("invalid Linux AT port name")
	}
	devPath := filepath.Join("/dev", candidate.Name)
	port, err := openSerial(devPath, &serial.Mode{
		BaudRate: 115200, DataBits: 8, Parity: serial.NoParity, StopBits: serial.OneStopBit,
		InitialStatusBits: &serial.ModemOutputBits{DTR: false, RTS: false},
	})
	if err != nil {
		// /dev/wwan*at* character devices (iosm, mhi_wwan_ctrl, wwan subsystem) are not
		// TTYs and return ENOTTY/EINVAL from termios ioctls inside serial.Open. Fall back
		// strictly for wwan*at* names while preserving strict TTY checks for USB serial ports.
		if isWWANATDeviceName(candidate.Name) && isNonTermiosSerialError(err) && openWWAN != nil {
			wwanPort, wwanErr := openWWAN(devPath)
			if wwanErr != nil {
				return nil, linuxSerialOpenError{err: wwanErr, busy: linuxPortBusy(wwanErr) || errors.Is(wwanErr, unix.EBUSY)}
			}
			if tp, ok := wwanPort.(interface{ SetReadTimeout(time.Duration) error }); ok {
				if err := tp.SetReadTimeout(100 * time.Millisecond); err != nil {
					_ = wwanPort.Close()
					return nil, err
				}
			}
			return wwanPort, nil
		}
		return nil, linuxSerialOpenError{err: err, busy: linuxPortBusy(err)}
	}
	if err := port.SetReadTimeout(100 * time.Millisecond); err != nil {
		_ = port.Close()
		return nil, err
	}
	return wrapLinuxSerialPort(port), nil
}

func isWWANATDeviceName(name string) bool {
	base := filepath.Base(strings.TrimSpace(name))
	return strings.HasPrefix(base, "wwan") && strings.Contains(base, "at")
}

func isNonTermiosSerialError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, unix.ENOTTY) || errors.Is(err, unix.EINVAL) ||
		errors.Is(err, syscall.ENOTTY) || errors.Is(err, syscall.EINVAL) {
		return true
	}
	var portErr *serial.PortError
	if errors.As(err, &portErr) && portErr.Code() == serial.InvalidSerialPort {
		return true
	}
	var portErrVal serial.PortError
	if errors.As(err, &portErrVal) && portErrVal.Code() == serial.InvalidSerialPort {
		return true
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "inappropriate ioctl for device") ||
		strings.Contains(msg, "not a typewriter") ||
		strings.Contains(msg, "invalid argument")
}

func openNativeWWANAT(path string) (agentat.Port, error) {
	fd, err := unix.Open(path, unix.O_RDWR|unix.O_NOCTTY|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, err
	}
	transport, err := newNativeWWANATTransport(fd)
	if err != nil {
		_ = unix.Close(fd)
		return nil, err
	}
	return transport, nil
}

type nativeWWANATTransport struct {
	fd          int
	wakeR       int
	wakeW       int
	readTimeout atomic.Int64
	closed      atomic.Bool
	closeOnce   sync.Once
	ioMu        sync.Mutex
}

func newNativeWWANATTransport(fd int) (*nativeWWANATTransport, error) {
	var wake [2]int
	if err := unix.Pipe2(wake[:], unix.O_NONBLOCK|unix.O_CLOEXEC); err != nil {
		return nil, err
	}
	if err := unix.SetNonblock(fd, true); err != nil {
		_ = unix.Close(wake[0])
		_ = unix.Close(wake[1])
		return nil, err
	}
	t := &nativeWWANATTransport{
		fd:    fd,
		wakeR: wake[0],
		wakeW: wake[1],
	}
	t.readTimeout.Store(int64(100 * time.Millisecond))
	return t, nil
}

func (t *nativeWWANATTransport) SetReadTimeout(timeout time.Duration) error {
	if t.closed.Load() {
		return os.ErrClosed
	}
	t.readTimeout.Store(int64(timeout))
	return nil
}

func (t *nativeWWANATTransport) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	if t.closed.Load() {
		return 0, os.ErrClosed
	}
	timeout := time.Duration(t.readTimeout.Load())
	var deadline time.Time
	hasDeadline := timeout > 0
	if hasDeadline {
		deadline = time.Now().Add(timeout)
	}
	for {
		if t.closed.Load() {
			return 0, os.ErrClosed
		}
		n, err := unix.Read(t.fd, p)
		if n > 0 {
			return n, nil
		}
		if err == nil {
			return 0, io.EOF
		}
		if err != unix.EAGAIN && err != unix.EWOULDBLOCK && err != unix.EINTR {
			return 0, err
		}
		if err == unix.EINTR {
			continue
		}
		pollMS := -1
		if hasDeadline {
			remaining := time.Until(deadline)
			if remaining <= 0 {
				return 0, nil
			}
			pollMS = int(remaining.Milliseconds())
			if pollMS < 1 {
				pollMS = 1
			}
		}
		fds := []unix.PollFd{
			{Fd: int32(t.fd), Events: unix.POLLIN},
			{Fd: int32(t.wakeR), Events: unix.POLLIN},
		}
		ready, pollErr := unix.Poll(fds, pollMS)
		if pollErr == unix.EINTR {
			continue
		}
		if pollErr != nil {
			return 0, pollErr
		}
		if fds[1].Revents != 0 || t.closed.Load() {
			return 0, os.ErrClosed
		}
		if ready == 0 && hasDeadline {
			return 0, nil
		}
		if fds[0].Revents&(unix.POLLERR|unix.POLLNVAL) != 0 && fds[0].Revents&unix.POLLIN == 0 {
			return 0, io.EOF
		}
	}
}

func (t *nativeWWANATTransport) Write(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	if t.closed.Load() {
		return 0, os.ErrClosed
	}
	t.ioMu.Lock()
	defer t.ioMu.Unlock()
	written := 0
	deadline := time.Now().Add(5 * time.Second)
	for written < len(p) {
		if t.closed.Load() {
			return written, os.ErrClosed
		}
		n, err := unix.Write(t.fd, p[written:])
		if n > 0 {
			written += n
		}
		if err == nil {
			continue
		}
		if err == unix.EINTR {
			continue
		}
		if err != unix.EAGAIN && err != unix.EWOULDBLOCK {
			return written, err
		}
		remaining := time.Until(deadline)
		if remaining <= 0 {
			return written, errors.New("wwan AT write timed out")
		}
		pollMS := int(remaining.Milliseconds())
		if pollMS < 1 {
			pollMS = 1
		}
		fds := []unix.PollFd{
			{Fd: int32(t.fd), Events: unix.POLLOUT},
			{Fd: int32(t.wakeR), Events: unix.POLLIN},
		}
		_, pollErr := unix.Poll(fds, pollMS)
		if pollErr == unix.EINTR {
			continue
		}
		if pollErr != nil {
			return written, pollErr
		}
		if fds[1].Revents != 0 || t.closed.Load() {
			return written, os.ErrClosed
		}
	}
	return written, nil
}

func (t *nativeWWANATTransport) ResetInputBuffer() error {
	if t.closed.Load() {
		return os.ErrClosed
	}
	var scratch [512]byte
	for i := 0; i < 64; i++ {
		n, err := unix.Read(t.fd, scratch[:])
		if n > 0 {
			continue
		}
		if err == unix.EINTR {
			continue
		}
		if err == nil || err == unix.EAGAIN || err == unix.EWOULDBLOCK {
			return nil
		}
		return err
	}
	return nil
}

func (t *nativeWWANATTransport) Drain() error {
	if t.closed.Load() {
		return os.ErrClosed
	}
	err := unix.IoctlSetInt(t.fd, unix.TCSBRK, 1)
	if err == nil || errors.Is(err, unix.ENOTTY) || errors.Is(err, unix.EINVAL) {
		return nil
	}
	return err
}

func (t *nativeWWANATTransport) Close() error {
	var closeErr error
	t.closeOnce.Do(func() {
		t.closed.Store(true)
		_, _ = unix.Write(t.wakeW, []byte{1})
		closeErr = errors.Join(
			unix.Close(t.fd),
			unix.Close(t.wakeR),
			unix.Close(t.wakeW),
		)
	})
	return closeErr
}

const defaultLinuxDrainTimeout = 2 * time.Second

type linuxSerialPort struct {
	serial.Port
	drainDeadline time.Duration
	now           func() time.Time
}

func wrapLinuxSerialPort(port serial.Port) agentat.Port {
	return &linuxSerialPort{
		Port:          port,
		drainDeadline: defaultLinuxDrainTimeout,
		now:           time.Now,
	}
}

func (port *linuxSerialPort) Drain() error {
	timeout := port.drainDeadline
	if timeout <= 0 {
		timeout = defaultLinuxDrainTimeout
	}
	nowFn := port.now
	if nowFn == nil {
		nowFn = time.Now
	}
	deadline := nowFn().Add(timeout)
	done := make(chan error, 1)
	go func() {
		for {
			err := port.Port.Drain()
			if err == nil {
				done <- nil
				return
			}
			if !errors.Is(err, unix.EINTR) && !errors.Is(err, syscall.EINTR) {
				done <- err
				return
			}
			if !nowFn().Before(deadline) {
				done <- fmt.Errorf("serial drain timed out after EINTR: %w", err)
				return
			}
		}
	}()
	remaining := deadline.Sub(nowFn())
	if remaining <= 0 {
		remaining = time.Nanosecond
	}
	timer := time.NewTimer(remaining)
	defer timer.Stop()
	select {
	case err := <-done:
		return err
	case <-timer.C:
		return errors.New("serial drain timed out")
	}
}

type linuxSerialOpenError struct {
	err  error
	busy bool
}

func (err linuxSerialOpenError) Error() string { return err.err.Error() }
func (err linuxSerialOpenError) Unwrap() error { return err.err }
func (err linuxSerialOpenError) Busy() bool    { return err.busy }

func linuxPortBusy(err error) bool {
	var value *serial.PortError
	return errors.As(err, &value) && value.Code() == serial.PortBusy
}
