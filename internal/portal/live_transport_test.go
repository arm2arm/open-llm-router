package portal

import (
	"bufio"
	"context"
	"io"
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
				srv.EnableHTTP2 = h2
				srv.StartTLS()
				defer srv.Close()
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
				switch mode {
				case "stall":
					// Stop reading. Fill the transport window with synthetic metadata.
					padding := strings.Repeat("x", 1<<20)
					for range 24 {
						broker.Publish("test", activity.Event{Model: padding})
					}
				case "disconnect":
					response.Body.Close()
				case "shutdown":
					close(done)
				}
				select {
				case <-finished:
				case <-time.After(4 * time.Second):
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
