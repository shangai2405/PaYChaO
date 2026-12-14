package webhook

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/shangai2405/paychao/internal/chaos"
)

// handler simulates an application's webhook endpoint. With dedupe it stores
// processed event ids, the way a correct handler should.
type handler struct {
	mu     sync.Mutex
	dedupe bool
	seen   map[string]bool
}

func (h *handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	b, _ := io.ReadAll(r.Body)
	var ev struct{ ID string }
	_ = json.Unmarshal(b, &ev)
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.dedupe && h.seen[ev.ID] {
		w.Header().Set(EffectHeader, "skipped")
		return
	}
	h.seen[ev.ID] = true
	w.Header().Set(EffectHeader, "applied")
}

func runRelay(t *testing.T, h http.Handler, ids ...string) *Relay {
	t.Helper()
	ts := httptest.NewServer(h)
	t.Cleanup(ts.Close)
	r := New(ts.URL, chaos.WebhookRules{DuplicateProbability: 1, DuplicateCount: 1}, chaos.NewStream(1, chaos.StreamWebhooks), nil)
	rs := httptest.NewServer(r)
	t.Cleanup(rs.Close)
	for _, id := range ids {
		send(t, rs.URL, id)
	}
	r.Close()
	return r
}

func TestHandlerThatAppliesDuplicatesIsCaught(t *testing.T) {
	r := runRelay(t, &handler{seen: map[string]bool{}}, "evt_1", "evt_2")
	got := r.ProcessedTwice()
	if len(got) != 2 || got[0].EventID != "evt_1" || got[0].Applied != 2 || got[0].Type != "PAYMENT.CAPTURE.COMPLETED" {
		t.Fatalf("ProcessedTwice = %+v", got)
	}
	notes := strings.Join(Notes(r.Summaries()), "\n")
	if !strings.Contains(notes, "WEBHOOK_PROCESSED_TWICE") {
		t.Errorf("notes should point at the finding: %s", notes)
	}
}

func TestDeduplicatingHandlerIsClean(t *testing.T) {
	r := runRelay(t, &handler{dedupe: true, seen: map[string]bool{}}, "evt_1", "evt_2")
	if got := r.ProcessedTwice(); len(got) != 0 {
		t.Fatalf("ProcessedTwice = %+v, want none", got)
	}
	for _, s := range r.Summaries() {
		if s.Applied != 1 || s.Skipped != 1 {
			t.Errorf("%s: applied %d skipped %d, want 1 and 1", s.EventID, s.Applied, s.Skipped)
		}
	}
	// With instrumentation the generic "confirm it happened once" note is
	// redundant. (Without a reorder window the two events are delivered
	// concurrently, so a "arrived out of order" note may or may not appear.)
	for _, n := range Notes(r.Summaries()) {
		if strings.Contains(n, "confirm the side effect") || strings.Contains(n, "WEBHOOK_PROCESSED_TWICE") {
			t.Errorf("unexpected note: %s", n)
		}
	}
}

func TestAsyncHandlerReportsThroughCallback(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {})) // acks, reports nothing
	defer ts.Close()
	r := New(ts.URL, chaos.WebhookRules{}, chaos.NewStream(1, chaos.StreamWebhooks), nil)
	rs := httptest.NewServer(r)
	defer rs.Close()
	send(t, rs.URL, "evt_9")
	for i := 0; i < 2; i++ { // a worker processed it twice
		resp, err := http.Post(rs.URL+EffectPath, "application/json", bytes.NewBufferString(`{"event_id":"evt_9","effect":"applied"}`))
		if err != nil || resp.StatusCode != http.StatusNoContent {
			t.Fatalf("callback: %v %v", resp, err)
		}
		resp.Body.Close()
	}
	r.Close()
	if !r.Instrumented() {
		t.Fatal("callback did not register")
	}
	if got := r.ProcessedTwice(); len(got) != 1 || got[0].Applied != 2 {
		t.Fatalf("ProcessedTwice = %+v", got)
	}
	resp, _ := http.Post(rs.URL+EffectPath, "application/json", bytes.NewBufferString(`{"effect":"applied"}`))
	if resp.StatusCode != http.StatusBadRequest {
		t.Errorf("missing event_id accepted: %d", resp.StatusCode)
	}
}

func TestStripeEventTypeAndSignatureForwarded(t *testing.T) {
	var sig string
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { sig = r.Header.Get("Stripe-Signature") }))
	defer ts.Close()
	r := New(ts.URL, chaos.WebhookRules{}, chaos.NewStream(1, chaos.StreamWebhooks), nil)
	rs := httptest.NewServer(r)
	defer rs.Close()
	req, _ := http.NewRequest(http.MethodPost, rs.URL, bytes.NewBufferString(`{"id":"evt_s","type":"payment_intent.succeeded"}`))
	req.Header.Set("Stripe-Signature", "t=1,v1=abc")
	resp, _ := http.DefaultClient.Do(req)
	resp.Body.Close()
	r.Close()
	if sig != "t=1,v1=abc" {
		t.Errorf("Stripe-Signature not forwarded: %q", sig)
	}
	if s := r.Summaries(); len(s) != 1 || s[0].Type != "payment_intent.succeeded" {
		t.Errorf("summaries = %+v", s)
	}
}
