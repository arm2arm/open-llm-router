package portal

import (
	"context"
	"encoding/json"
	"net/http"
	"time"

	"github.com/arm2arm/open-llm-router/internal/activity"
)

// LiveHeartbeat keeps proxies from closing an idle stream and bounds how long a
// signed-out or expired session can keep receiving events.
var LiveHeartbeat = 15 * time.Second

const liveWriteTimeout = 5 * time.Second

// requestEvents streams metadata-only events for the session user's requests
// as server-sent events. It never sends content: a trace is fetched as usual.
func (h *Handler) requestEvents(w http.ResponseWriter, r *http.Request, u user) {
	if h.Activity == nil {
		unavailable(w)
		return
	}
	sub, ok := h.Activity.Subscribe(u.ID)
	if !ok {
		fail(w, 429, "rate_limit_error", "too many live connections; close another My requests tab")
		return
	}
	h.streamEvents(w, r, sub, liveWriteTimeout)
}

func (h *Handler) streamEvents(w http.ResponseWriter, r *http.Request, sub *activity.Subscription, timeout time.Duration) {
	// net/http cancels the request on write failure, but a TLS close
	// notification can still block Write. Free the slot during that wait.
	// Unsubscribe is idempotent and safe to call concurrently.
	stop := context.AfterFunc(r.Context(), func() { h.Activity.Unsubscribe(sub) })
	defer stop()
	defer h.Activity.Unsubscribe(sub)
	rc := http.NewResponseController(w)
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Accel-Buffering", "no")
	send := func(text string) bool {
		// Arm the deadline before the first implicit header write. Never
		// clear a failed write's deadline and retry on a stalled transport.
		if r.Context().Err() != nil || rc.SetWriteDeadline(time.Now().Add(timeout)) != nil {
			return false
		}
		if _, err := w.Write([]byte(text)); err != nil {
			return false
		}
		return rc.Flush() == nil && rc.SetWriteDeadline(time.Time{}) == nil
	}
	end := func(reason string) {
		// Terminal delivery is best effort. Release the slot before flushing.
		h.Activity.Unsubscribe(sub)
		send("event: end\ndata: {\"reason\":\"" + reason + "\"}\n\n")
	}
	if !send("retry: 3000\nevent: ready\ndata: {}\n\n") {
		return
	}
	heartbeat := LiveHeartbeat
	nextCheck := time.Now().Add(heartbeat)
	ticker := time.NewTicker(heartbeat)
	defer ticker.Stop()
	for {
		select {
		case <-r.Context().Done():
			return
		case <-h.Activity.Done():
			end("shutdown")
			return
		default:
		}
		if !time.Now().Before(nextCheck) {
			if _, err := h.session(r); err != nil {
				end("session")
				return
			}
			if !send(": ping\n\n") {
				return
			}
			nextCheck = nextCheck.Add(heartbeat)
			continue
		}
		select {
		case <-r.Context().Done():
			return
		case <-h.Activity.Done():
			end("shutdown")
			return
		case <-ticker.C:
		case e := <-sub.C:
			data, _ := json.Marshal(e)
			if !send("data: " + string(data) + "\n\n") {
				return
			}
		}
	}
}
