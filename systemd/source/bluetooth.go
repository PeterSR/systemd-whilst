package source

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"golang.org/x/sys/unix"
)

// Bluetooth tells whether a Bluetooth device is in range: it answers a
// connection to its SDP channel (L2CAP PSM 1). That needs no pairing and no
// privileges, and a phone with Bluetooth on accepts it even when it is not
// discoverable. The link the kernel brings up for it drops again a few
// seconds after the socket closes.
type Bluetooth struct {
	Address string        // like "5C:17:CF:62:3A:4D"
	Timeout time.Duration // for the whole read, over several tries
}

// parseBDAddr parses a Bluetooth address in the usual display order.
func parseBDAddr(s string) ([6]uint8, error) {
	var a [6]uint8
	parts := strings.Split(s, ":")
	if len(parts) != 6 {
		return a, fmt.Errorf("%q is not a Bluetooth address like 5C:17:CF:62:3A:4D", s)
	}
	for i, p := range parts {
		b, err := strconv.ParseUint(p, 16, 8)
		if err != nil || len(p) != 2 {
			return a, fmt.Errorf("%q is not a Bluetooth address like 5C:17:CF:62:3A:4D", s)
		}
		a[i] = uint8(b)
	}
	return a, nil
}

type bluetooth struct {
	cfg Bluetooth
}

func (b *bluetooth) describe() string {
	return fmt.Sprintf("bluetooth: %s in range", b.cfg.Address)
}

func (b *bluetooth) watch(context.Context, func(any), func()) error { return nil }

func (b *bluetooth) read(ctx context.Context) (any, error) {
	addr, err := parseBDAddr(b.cfg.Address)
	if err != nil {
		return nil, err
	}
	// One page of a phone with its screen off misses now and then (the
	// kernel gives up after about 5s), so try again while time is left. A
	// try that fails fast (adapter off, no route) is not retried.
	deadline := time.Now().Add(b.cfg.Timeout)
	for {
		start := time.Now()
		left := time.Until(deadline)
		ok, err := probeL2CAP(ctx, addr, left)
		if ok || err != nil || time.Since(start) < time.Second || time.Until(deadline) < time.Second {
			return ok, err
		}
	}
}

// probeL2CAP connects to PSM 1 on addr and reports whether the device
// answered. Errors are only for a machine that cannot try at all (no
// Bluetooth support in the kernel); a device that is off, away or slow is
// simply false.
func probeL2CAP(ctx context.Context, addr [6]uint8, timeout time.Duration) (bool, error) {
	fd, err := unix.Socket(unix.AF_BLUETOOTH, unix.SOCK_SEQPACKET|unix.SOCK_NONBLOCK|unix.SOCK_CLOEXEC, unix.BTPROTO_L2CAP)
	if err != nil {
		return false, fmt.Errorf("open Bluetooth socket: %w", err)
	}
	defer unix.Close(fd)
	err = unix.Connect(fd, &unix.SockaddrL2{PSM: 1, Addr: addr})
	if err == nil {
		return true, nil
	}
	if !errors.Is(err, unix.EINPROGRESS) {
		return answered(err), nil
	}
	deadline := time.Now().Add(timeout)
	for {
		if ctx.Err() != nil {
			return false, ctx.Err()
		}
		left := time.Until(deadline)
		if left <= 0 {
			return false, nil
		}
		// Wake at least every 250ms to notice cancellation.
		wait := min(left, 250*time.Millisecond)
		fds := []unix.PollFd{{Fd: int32(fd), Events: unix.POLLOUT}}
		n, err := unix.Poll(fds, int(wait.Milliseconds())+1)
		if err != nil && !errors.Is(err, unix.EINTR) {
			return false, fmt.Errorf("wait for Bluetooth connect: %w", err)
		}
		if n > 0 {
			serr, err := unix.GetsockoptInt(fd, unix.SOL_SOCKET, unix.SO_ERROR)
			if err != nil {
				return false, fmt.Errorf("read Bluetooth connect result: %w", err)
			}
			if serr == 0 {
				return true, nil
			}
			return answered(unix.Errno(serr)), nil
		}
	}
}

// answered tells whether a failed connect still heard from the device: a
// refusal comes from the device itself.
func answered(err error) bool {
	return errors.Is(err, unix.ECONNREFUSED)
}
