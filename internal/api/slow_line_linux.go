package api

import (
	"context"
	"net"

	"golang.org/x/sys/unix"
)

// Linux may buffer megabytes, then wait for a large fraction to drain
// before waking Write. That wait alone can exceed the deadline even while
// the peer reads steadily. Limit unsent data for this response without
// disabling TCP send-buffer autotuning on a reused connection.
func limitSlowLineQueue(ctx context.Context) func() {
	conn, _ := ctx.Value(slowLineConnKey{}).(*net.TCPConn)
	if conn == nil {
		return func() {}
	}
	raw, err := conn.SyscallConn()
	if err != nil {
		return func() {}
	}
	restore := func() {}
	_ = raw.Control(func(fd uintptr) {
		old, err := unix.GetsockoptInt(int(fd), unix.IPPROTO_TCP, unix.TCP_NOTSENT_LOWAT)
		if err != nil || unix.SetsockoptInt(int(fd), unix.IPPROTO_TCP, unix.TCP_NOTSENT_LOWAT, slowLinePiece/4) != nil {
			return // unsupported socket: keep all deadlines
		}
		restore = func() {
			_ = raw.Control(func(fd uintptr) {
				_ = unix.SetsockoptInt(int(fd), unix.IPPROTO_TCP, unix.TCP_NOTSENT_LOWAT, old)
			})
		}
	})
	return restore
}
