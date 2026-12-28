package api

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

func init() {
	// Linux loopback can negotiate a receive window larger than the test
	// buffer. Shrinking it after connect can stall a reader in zero-window
	// probes even when it drains every byte. Advertise the same 16 KiB
	// buffer from the handshake so only the test's pauses slow the reader.
	slowClientDialer.Control = func(_, _ string, raw syscall.RawConn) error {
		var sockErr error
		if err := raw.Control(func(fd uintptr) {
			sockErr = unix.SetsockoptInt(int(fd), unix.SOL_SOCKET, unix.SO_RCVBUF, slowClientReadBuffer)
		}); err != nil {
			return err
		}
		return sockErr
	}
}

// A later request on the same connection may be a visitor or a non-book
// route. Neither should inherit the book transfer's queue setting.
func TestSlowLineRestoresTCPQueue(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	conn, err := net.Dial("tcp", listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	raw, err := conn.(*net.TCPConn).SyscallConn()
	if err != nil {
		t.Fatal(err)
	}
	const previous = 128 << 10
	if err := raw.Control(func(fd uintptr) {
		if err := unix.SetsockoptInt(int(fd), unix.IPPROTO_TCP, unix.TCP_NOTSENT_LOWAT, previous); err != nil {
			t.Error(err)
		}
	}); err != nil {
		t.Fatal(err)
	}
	check := func(want int) {
		t.Helper()
		if err := raw.Control(func(fd uintptr) {
			got, err := unix.GetsockoptInt(int(fd), unix.IPPROTO_TCP, unix.TCP_NOTSENT_LOWAT)
			if err != nil || got != want {
				t.Errorf("TCP_NOTSENT_LOWAT=%d, err=%v, want %d", got, err, want)
			}
		}); err != nil {
			t.Fatal(err)
		}
	}
	server := &http.Server{ReadTimeout: time.Second, WriteTimeout: time.Second}
	ctx := context.WithValue(context.Background(), http.ServerContextKey, server)
	req := httptest.NewRequest(http.MethodGet, "/api/decks/1", nil).WithContext(SlowLineConnContext(ctx, conn))
	check(previous)
	_, done := newSlowLines().allow(httptest.NewRecorder(), req, &AuthContext{UserID: 1})
	check(slowLinePiece / 4)
	done()
	check(previous)
}
