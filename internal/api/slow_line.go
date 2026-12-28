package api

import (
	"context"
	"io"
	"net"
	"net/http"
	"sync"
	"time"
)

// The server's read and write limits (ReadTimeout and WriteTimeout in
// cmd/server) count from the start of a request. At 400 kbps nothing over
// about 750 KB arrives in time, so on a slow line a book did not take long, it
// failed. slowLines lets signed-in learners finish such a transfer on the few
// routes that carry a book or word list. There the limits count from the last
// slowLinePiece that got through, and slowLineMost ends the request in any
// case. A line that stands still or drips is therefore cut as soon as before.
//
// Everyone else and every other route keeps the server's limits. So does a
// request that finds no place free: it is never refused, it only has to be as
// fast as before.
type slowLines struct {
	mu   sync.Mutex
	held map[int64]int // requests with a place, per account
	all  int
	most time.Duration
}

const (
	// slowLinePiece is how much must arrive within the read limit, and be
	// taken within the write limit: 64 KB in 15 s and in 30 s today.
	slowLinePiece = 64 << 10
	// slowLineMost is long enough for the largest upload (16 MiB) at 400 kbps.
	slowLineMost = 6 * time.Minute
	// A learner sends one book at a time, perhaps from two or three tabs.
	slowLinesPerAccount = 3
	// slowLinesInAll bounds what many accounts together can hold open, each
	// with a book in memory.
	slowLinesInAll = 16
)

func newSlowLines() *slowLines {
	return &slowLines{held: map[int64]int{}, most: slowLineMost}
}

type slowLineConnKey struct{}

// SlowLineConnContext makes the server's plain TCP connection available to
// the handler. Only an admitted bulk transfer changes its send queue.
func SlowLineConnContext(ctx context.Context, conn net.Conn) context.Context {
	if tcp, ok := conn.(*net.TCPConn); ok {
		return context.WithValue(ctx, slowLineConnKey{}, tcp)
	}
	return ctx
}

// allow must be called before the body is read. The handler uses the returned
// writer from then on and calls done when it returns.
func (s *slowLines) allow(w http.ResponseWriter, r *http.Request, auth *AuthContext) (_ http.ResponseWriter, done func()) {
	server, _ := r.Context().Value(http.ServerContextKey).(*http.Server)
	if auth == nil || server == nil || server.ReadTimeout <= 0 || server.WriteTimeout <= 0 || !s.take(auth.UserID) {
		return w, func() {}
	}
	end := time.Now().Add(s.most)
	restore := limitSlowLineQueue(r.Context())
	control := http.NewResponseController(w)
	r.Body = &slowLineBody{ReadCloser: r.Body, more: func() {
		_ = control.SetReadDeadline(earlier(time.Now().Add(server.ReadTimeout), end))
	}}
	return &slowLineWriter{ResponseWriter: w, more: func() {
			_ = control.SetWriteDeadline(earlier(time.Now().Add(server.WriteTimeout), end))
		}}, func() {
			restore()
			s.giveBack(auth.UserID)
		}
}

func (s *slowLines) take(userID int64) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.all >= slowLinesInAll || s.held[userID] >= slowLinesPerAccount {
		return false
	}
	s.all++
	s.held[userID]++
	return true
}

func (s *slowLines) giveBack(userID int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.all--
	if s.held[userID]--; s.held[userID] == 0 {
		delete(s.held, userID)
	}
}

func earlier(a, b time.Time) time.Time {
	if a.Before(b) {
		return a
	}
	return b
}

// slowLineBody puts the read limit off each time another piece has arrived.
type slowLineBody struct {
	io.ReadCloser
	more func()
	got  int
}

func (b *slowLineBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	b.got += n
	// Not after the end of the body: from there on net/http watches the
	// connection for the client leaving, and a read limit that runs out would
	// look like that and cancel the request.
	if err == nil && b.got >= slowLinePiece {
		b.got %= slowLinePiece
		b.more()
	}
	return n, err
}

// slowLineWriter gives each piece of the answer the whole write limit.
type slowLineWriter struct {
	http.ResponseWriter
	more func()
	used int
}

func (w *slowLineWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func (w *slowLineWriter) Write(b []byte) (int, error) {
	sent := 0
	for sent < len(b) {
		if w.used == 0 {
			w.more()
		}
		piece := b[sent:min(len(b), sent+slowLinePiece-w.used)]
		n, err := w.ResponseWriter.Write(piece)
		w.used = (w.used + n) % slowLinePiece
		sent += n
		if err != nil {
			return sent, err
		}
		if n != len(piece) {
			return sent, io.ErrShortWrite
		}
	}
	return sent, nil
}
