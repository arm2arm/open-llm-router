package portal

import (
	"bufio"
	"context"
	"crypto/tls"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/arm2arm/open-llm-router/internal/activity"
)

// The production access logger also wraps the transport. Exercise controller
// traversal without giving the wrapper any deadline methods of its own.
type wrappedLiveWriter struct{ http.ResponseWriter }

func (w wrappedLiveWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func TestLiveStreamCleanup(t *testing.T) {
	for _, h2 := range []bool{false, true} {
		for _, mode := range []string{"stall", "disconnect", "shutdown"} {
			proto := "HTTP1"
			if h2 {
				proto = "HTTP2"
			}
			t.Run(proto+"/"+mode, func(t *testing.T) {
				done := make(chan struct{})
				broker := activity.New(done, nil, nil)
				h := &Handler{Activity: broker}
				finished := make(chan struct{})
				srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					defer close(finished)
					sub, _ := broker.Subscribe("test")
					h.streamEvents(wrappedLiveWriter{w}, r, sub, 350*time.Millisecond)
				}))
				// Keep loopback TCP autotuning from absorbing the entire
				// HTTP/1.1 fixture before the write deadline can fire.
				if mode == "stall" && !h2 {
					srv.Config.ConnState = func(conn net.Conn, state http.ConnState) {
						if state == http.StateNew {
							tcp := conn.(*tls.Conn).NetConn().(*net.TCPConn)
							if err := tcp.SetWriteBuffer(16 << 10); err != nil {
								t.Error(err)
							}
						}
					}
				}
				srv.EnableHTTP2 = h2
				srv.StartTLS()
				defer srv.Close()
				if mode == "stall" && !h2 {
					tr := srv.Client().Transport.(*http.Transport)
					dial := tr.DialContext
					tr.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
						conn, err := dial(ctx, network, addr)
						if err != nil {
							return nil, err
						}
						if err := conn.(*net.TCPConn).SetReadBuffer(16 << 10); err != nil {
							conn.Close()
							return nil, err
						}
						return conn, nil
					}
				}
				response, err := srv.Client().Get(srv.URL)
				if err != nil {
					t.Fatal(err)
				}
				defer response.Body.Close()
				if (response.ProtoMajor == 2) != h2 {
					t.Fatal(response.Proto)
				}
				reader := bufio.NewReader(response.Body)
				if line, err := reader.ReadString('\n'); err != nil || !strings.HasPrefix(line, "retry:") {
					t.Fatal(line, err)
				}
				deadline := time.After(4 * time.Second)
				switch mode {
				case "stall":
					// Stop reading. Fill the transport window with synthetic metadata.
					padding := strings.Repeat("x", 1<<20)
					count := 1
					if h2 {
						// The HTTP/2 transport keeps reading up to its flow-control window.
						count = 24
					}
					for range count {
						broker.Publish("test", activity.Event{Model: padding})
					}
					// Do not help the server by closing the client until the slot
					// has been released. A TLS close alert may still be pending.
					for broker.Watching("test") {
						select {
						case <-deadline:
							t.Fatal("stalled receiver retained its subscription")
						case <-time.After(10 * time.Millisecond):
						}
					}
					response.Body.Close()
				case "disconnect":
					response.Body.Close()
				case "shutdown":
					close(done)
				}
				select {
				case <-finished:
				case <-deadline:
					t.Fatal("stream cleanup exceeded bound")
				}
				if broker.Watching("test") {
					t.Fatal("subscription leaked")
				}
				if mode == "shutdown" {
					data, err := io.ReadAll(reader)
					if err != nil || !strings.Contains(string(data), "shutdown") {
						t.Fatal("missing terminal event", err)
					}
					ctx, cancel := context.WithTimeout(t.Context(), time.Second)
					defer cancel()
					if err := srv.Config.Shutdown(ctx); err != nil {
						t.Fatal(err)
					}
				}
			})
		}
	}
}
