//go:build transferprobe

package api

import (
	"compress/gzip"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"math/rand"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"finnestdb/internal/parsecore"
	"finnestdb/internal/store"
)

// Pace the bytes on the wire, including when Caddy compresses the response.
// A clock based on total bytes avoids accumulating scheduler delays per read.
type probeLine struct {
	io.Reader
	start time.Time
	total int64
}

func (l *probeLine) Read(p []byte) (int, error) {
	n, err := l.Reader.Read(p[:min(len(p), 5000)])
	l.total += int64(n)
	time.Sleep(time.Until(l.start.Add(time.Duration(l.total) * time.Second / 50_000)))
	return n, err
}

// Only the parser is synthetic. Use the actual signed-in parse route so the
// test fails if the handler stops applying the limits or holds a parser slot.
// The caddy case needs the loopback proxy from the transfer probe CI step.
func TestProductionBookTransfers(t *testing.T) {
	text := strings.Repeat("kissa ", 765_000/6)
	body := `{"lang":"FI","text":"` + text + `"}`
	data := make([]byte, 6<<20)
	_, _ = rand.New(rand.NewSource(330)).Read(data)
	answer := base64.StdEncoding.EncodeToString(data) // 8 MiB, still large after gzip

	for _, mode := range []string{"direct", "caddy", "stallUpload", "stallDownload", "dripDownload"} {
		mode := mode
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			api := newTestAPI(t)
			t.Cleanup(func() { api.store.Close() })
			mux := newTestMux(t, api)
			cookies := loginAndReturnCookies(t, mux, "book-probe@example.test")
			api.analyze = func(db *store.DB, lang, got, parser string) (*parsecore.ParseResult, error) {
				if got == "hei" {
					return analyzeNothing(db, lang, got, parser)
				}
				if got != text {
					t.Errorf("unexpected upload (%d bytes)", len(got))
				}
				return &parsecore.ParseResult{Lang: lang, Parser: "basic",
					Chapters: []parsecore.ChapterResult{{Title: answer}}}, nil
			}
			ended := make(chan time.Duration, 2)
			srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				start := time.Now()
				mux.ServeHTTP(w, r)
				ended <- time.Since(start)
			}))
			srv.Config.ConnContext = SlowLineConnContext
			srv.Config.ReadHeaderTimeout = 5 * time.Second
			srv.Config.ReadTimeout = 15 * time.Second
			srv.Config.WriteTimeout = 30 * time.Second
			srv.Config.IdleTimeout = time.Minute
			if mode == "caddy" {
				srv.Listener.Close()
				ln, err := net.Listen("tcp4", "127.0.0.1:19881")
				if err != nil {
					t.Fatal(err)
				}
				srv.Listener = ln
			}
			srv.Start()
			t.Cleanup(srv.Close)
			addr := srv.Listener.Addr().String()
			if mode == "caddy" {
				addr = "127.0.0.1:19882"
			}
			c := newSlowClient(t, addr, cookies)
			if err := c.Conn.(*net.TCPConn).SetReadBuffer(64 << 10); err != nil {
				t.Fatal(err)
			}
			start := time.Now()
			if err := c.SetDeadline(start.Add(6 * time.Minute)); err != nil {
				t.Fatal(err)
			}
			req, err := http.NewRequest(http.MethodPost, "http://"+addr+"/api/parse", strings.NewReader(body))
			if err != nil {
				t.Fatal(err)
			}
			for _, cookie := range cookies {
				req.AddCookie(cookie)
			}
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Accept-Encoding", "gzip")

			if mode == "direct" || mode == "caddy" {
				req.Body = io.NopCloser(&probeLine{Reader: req.Body, start: start})
				if err := req.Write(c); err != nil {
					t.Fatal(err)
				}
				upload := time.Since(start)
				resp, err := http.ReadResponse(c.in, req)
				if err != nil {
					t.Fatal(err)
				}
				defer resp.Body.Close()
				encoding := resp.Header.Get("Content-Encoding")
				if resp.StatusCode != http.StatusOK || (mode == "caddy") != (encoding == "gzip") {
					t.Fatalf("status %d, encoding %q", resp.StatusCode, encoding)
				}
				if len(api.parserLimiter.total) != 0 {
					t.Error("download still occupies a parser slot")
				}
				wire := &probeLine{Reader: resp.Body, start: time.Now()}
				var reader io.Reader = wire
				if encoding == "gzip" {
					z, err := gzip.NewReader(wire)
					if err != nil {
						t.Fatal(err)
					}
					defer z.Close()
					reader = z
				}
				raw, err := io.ReadAll(reader)
				if err != nil {
					t.Fatalf("download cut at %d wire bytes: %v", wire.total, err)
				}
				var got ParseResponse
				if err := json.Unmarshal(raw, &got); err != nil || len(got.Chapters) != 1 || got.Chapters[0].Title != answer {
					t.Fatalf("incomplete or altered parse answer (%d bytes, %v)", len(raw), err)
				}
				send := time.Since(wire.start)
				t.Logf("%d bytes up in %v, %d wire bytes down in %v (%d decoded, encoding %q), handler %v", len(body), upload, wire.total, send, len(raw), encoding, <-ended)
				if upload <= srv.Config.ReadTimeout || send <= srv.Config.WriteTimeout || time.Since(start) > 6*time.Minute {
					t.Fatal("transfer did not cross both normal deadlines within the six-minute cap")
				}
				return
			}

			// A stalled upload leaves a declared body unfinished. A stalled
			// download never consumes the reply, or takes just a byte per second.
			limit := srv.Config.WriteTimeout
			if mode == "stallUpload" {
				limit = srv.Config.ReadTimeout
				if _, err := fmt.Fprintf(c, "POST /api/parse HTTP/1.1\r\nHost: %s\r\nCookie: %s\r\nContent-Length: %d\r\n\r\n%s", addr, req.Header.Get("Cookie"), len(body), body[:2*slowLinePiece]); err != nil {
					t.Fatal(err)
				}
			} else if err := req.Write(c); err != nil {
				t.Fatal(err)
			}
			tick := time.NewTicker(time.Second)
			defer tick.Stop()
			deadline := start.Add(limit + 5*time.Second)
			if err := c.SetReadDeadline(deadline); err != nil {
				t.Fatal(err)
			}
			for {
				select {
				case took := <-ended:
					t.Logf("handler released after %v", took)
					if took < limit-100*time.Millisecond || took > limit+5*time.Second {
						t.Fatalf("expected cutoff at %v plus bounded drain time", limit)
					}
					if api.slowLines.all != 0 || len(api.slowLines.held) != 0 {
						t.Fatal("stalled request retained a transfer slot")
					}
					c.Close()
					next := newSlowClient(t, addr, cookies)
					_ = next.SetDeadline(time.Now().Add(5 * time.Second))
					next.send("/api/parse", `{"lang":"FI","text":"hei"}`, 100, 0)
					if status := next.status(); status != http.StatusOK {
						t.Fatalf("next parse after cutoff returned %d", status)
					}
					return
				case <-tick.C:
					if time.Now().After(deadline) {
						t.Fatal("stalled handler never released")
					}
					if mode == "dripDownload" {
						if _, err := c.in.ReadByte(); err != nil {
							t.Fatal(err)
						}
					}
				}
			}
		})
	}
}
