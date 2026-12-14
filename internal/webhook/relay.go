// Package webhook relays PayPal webhook events to the application under test
// while duplicating, delaying and reordering them.
//
// PayPal redelivers an event whenever the endpoint answers anything but 2xx,
// up to 25 times over 3 days, so handlers must cope with the same event more
// than once and out of order. This relay makes both happen on purpose, every
// run, so handlers that assume otherwise fail in testing instead of in
// production.
//
// Point the sandbox app's webhook URL (through a tunnel) at the relay:
//
//	paychaos -webhook-listen :8081 -webhook-target http://localhost:3000/paypal/webhook
//
// The raw body bytes and every PAYPAL-* header (PAYPAL-TRANSMISSION-ID, -TIME,
// -SIG, PAYPAL-CERT-URL, PAYPAL-AUTH-ALGO) are forwarded unchanged, so a
// duplicate verifies exactly like a real redelivery, whether the handler
// verifies locally or by posting to /v1/notifications/verify-webhook-signature.
// Stripe events work the same way; their Stripe-Signature header is forwarded.
//
// # Handler auditing
//
// On its own the relay can only say "this event was delivered twice and
// acknowledged twice; check your database". A handler can tell it what it
// actually did, in either of two ways:
//
//   - answer the delivery with the response header Paychaos-Effect: applied
//     (the side effect ran) or Paychaos-Effect: skipped (recognised as a
//     duplicate and ignored); or, for handlers that work asynchronously,
//   - POST {"event_id": "...", "effect": "applied"} to /__paychaos/effect on
//     the relay's address once the side effect has run.
//
// An event whose side effect was applied more than once becomes a HIGH
// finding, WEBHOOK_PROCESSED_TWICE, in the run's report.
package webhook

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/shangai2405/paychao/internal/chaos"
)

// Random is the subset of chaos.Engine the relay needs.
type Random interface {
	Intn(n int) int
	Float64() float64
}

// Delivery is one attempt to deliver an event to the target.
type Delivery struct {
	EventID   string    `json:"event_id"`
	Type      string    `json:"type"`
	Copy      int       `json:"copy"` // 0 = original, 1.. = injected duplicate
	Received  int       `json:"received_order"`
	Delivered int       `json:"delivered_order"`
	Status    int       `json:"status"`
	Error     string    `json:"error,omitempty"`
	At        time.Time `json:"at"`
	// Effect is what the handler said it did with this delivery, from its
	// Paychaos-Effect response header: "applied", "skipped" or "".
	Effect string `json:"effect,omitempty"`
}

// EffectHeader is the response header a handler sets to report what it did.
const EffectHeader = "Paychaos-Effect"

// EffectPath is where an asynchronous handler reports a side effect.
const EffectPath = "/__paychaos/effect"

// EventSummary aggregates deliveries per event.
type EventSummary struct {
	EventID    string `json:"event_id"`
	Type       string `json:"type"`
	Deliveries int    `json:"deliveries"`
	Accepted   int    `json:"accepted_2xx"`
	Reordered  bool   `json:"reordered"`
	// Applied and Skipped count what the handler reported doing (see
	// "Handler auditing"); both are 0 when it reports nothing.
	Applied int `json:"applied,omitempty"`
	Skipped int `json:"skipped,omitempty"`
}

type pending struct {
	header   http.Header
	body     []byte
	id, typ  string
	received int
}

// Relay is an http.Handler.
type Relay struct {
	target string
	rules  chaos.WebhookRules
	rng    Random
	client *http.Client
	log    *slog.Logger

	mu         sync.Mutex
	received   int
	delivered  int
	buffer     []pending
	deliveries []Delivery
	onDelivery func(Delivery)
	// effects counts side effects reported for each event id, from response
	// headers and from EffectPath callbacks.
	effects  map[string]*effectCount
	wg       sync.WaitGroup
	stop     chan struct{}
	stopOnce sync.Once
}

// New starts a relay. Call Close to flush buffered events.
func New(target string, rules chaos.WebhookRules, rng Random, log *slog.Logger) *Relay {
	if log == nil {
		log = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	r := &Relay{
		target: target, rules: rules, rng: rng, log: log,
		client:  &http.Client{Timeout: 30 * time.Second},
		stop:    make(chan struct{}),
		effects: map[string]*effectCount{},
	}
	if rules.ReorderWindowMS > 0 {
		r.wg.Add(1)
		go r.flushLoop(time.Duration(rules.ReorderWindowMS) * time.Millisecond)
	}
	return r
}

// ServeHTTP accepts an event, acknowledges it immediately (as a well-behaved
// endpoint should) and schedules chaotic delivery to the target.
func (r *Relay) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	if req.URL.Path == EffectPath {
		r.serveEffect(w, req)
		return
	}
	if req.Method != http.MethodPost {
		http.Error(w, "POST only", http.StatusMethodNotAllowed)
		return
	}
	body, err := io.ReadAll(io.LimitReader(req.Body, 1<<20))
	if err != nil {
		http.Error(w, "bad body", http.StatusBadRequest)
		return
	}
	var ev struct {
		ID         string `json:"id"`
		Type       string `json:"event_type"` // PayPal
		StripeType string `json:"type"`       // Stripe
	}
	_ = json.Unmarshal(body, &ev)
	if ev.ID == "" {
		ev.ID = "(unparsed)"
	}
	if ev.Type == "" {
		ev.Type = ev.StripeType
	}

	r.mu.Lock()
	r.received++
	p := pending{header: req.Header.Clone(), body: body, id: ev.ID, typ: ev.Type, received: r.received}
	if r.rules.ReorderWindowMS > 0 {
		r.buffer = append(r.buffer, p)
		r.mu.Unlock()
	} else {
		r.mu.Unlock()
		r.wg.Add(1)
		go func() { defer r.wg.Done(); r.deliverWithDuplicates(p) }()
	}
	w.WriteHeader(http.StatusOK)
}

func (r *Relay) flushLoop(window time.Duration) {
	defer r.wg.Done()
	t := time.NewTicker(window)
	defer t.Stop()
	for {
		select {
		case <-t.C:
			r.flush()
		case <-r.stop:
			r.flush()
			return
		}
	}
}

// flush delivers the buffered batch in a shuffled order (Fisher-Yates using the
// run's seeded PRNG, so the order is reproducible).
func (r *Relay) flush() {
	r.mu.Lock()
	batch := r.buffer
	r.buffer = nil
	r.mu.Unlock()
	for i := len(batch) - 1; i > 0; i-- {
		j := r.rng.Intn(i + 1)
		batch[i], batch[j] = batch[j], batch[i]
	}
	for _, p := range batch {
		r.deliverWithDuplicates(p)
	}
}

func (r *Relay) deliverWithDuplicates(p pending) {
	copies := 0
	if r.rules.DuplicateCount > 0 && r.rng.Float64() < r.rules.DuplicateProbability {
		copies = r.rules.DuplicateCount
	}
	for c := 0; c <= copies; c++ {
		if r.rules.MaxDelayMS > 0 {
			time.Sleep(time.Duration(r.rng.Intn(r.rules.MaxDelayMS+1)) * time.Millisecond)
		}
		r.deliver(p, c)
	}
}

func (r *Relay) deliver(p pending, copyN int) {
	d := Delivery{EventID: p.id, Type: p.typ, Copy: copyN, Received: p.received, At: time.Now()}
	req, err := http.NewRequest(http.MethodPost, r.target, bytes.NewReader(p.body))
	if err == nil {
		for k, vs := range p.header {
			if forwarded(k) {
				req.Header[k] = append([]string(nil), vs...)
			}
		}
		var resp *http.Response
		resp, err = r.client.Do(req)
		if err == nil {
			d.Status = resp.StatusCode
			d.Effect = normaliseEffect(resp.Header.Get(EffectHeader))
			_, _ = io.Copy(io.Discard, resp.Body)
			resp.Body.Close()
		}
	}
	if err != nil {
		d.Error = err.Error()
	}
	r.mu.Lock()
	r.delivered++
	d.Delivered = r.delivered
	r.deliveries = append(r.deliveries, d)
	if d.Effect != "" {
		r.countEffect(p.id, d.Effect)
	}
	hook := r.onDelivery
	r.mu.Unlock()
	if hook != nil {
		hook(d)
	}
	r.log.Info("webhook delivered", "event", p.id, "type", p.typ, "copy", copyN, "status", d.Status, "err", d.Error)
}

// forwarded reports whether an incoming webhook header is passed on: the
// content type, user agent, every PAYPAL-* header PayPal signs with, and
// Stripe's Stripe-Signature.
func forwarded(canonicalKey string) bool {
	k := strings.ToLower(canonicalKey)
	return k == "content-type" || k == "user-agent" || strings.HasPrefix(k, "paypal-") || k == "stripe-signature"
}

type effectCount struct{ applied, skipped int }

func normaliseEffect(v string) string {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "applied":
		return "applied"
	case "skipped":
		return "skipped"
	}
	return ""
}

// countEffect is called with the lock held.
func (r *Relay) countEffect(eventID, effect string) {
	c := r.effects[eventID]
	if c == nil {
		c = &effectCount{}
		r.effects[eventID] = c
	}
	if effect == "applied" {
		c.applied++
	} else {
		c.skipped++
	}
}

// serveEffect accepts {"event_id": "...", "effect": "applied"|"skipped"}
// from a handler that does its work after acknowledging the delivery.
func (r *Relay) serveEffect(w http.ResponseWriter, req *http.Request) {
	if req.Method != http.MethodPost {
		http.Error(w, "POST only", http.StatusMethodNotAllowed)
		return
	}
	var in struct {
		EventID string `json:"event_id"`
		Effect  string `json:"effect"`
	}
	if err := json.NewDecoder(io.LimitReader(req.Body, 1<<16)).Decode(&in); err != nil || in.EventID == "" {
		http.Error(w, `want {"event_id": "...", "effect": "applied" or "skipped"}`, http.StatusBadRequest)
		return
	}
	eff := normaliseEffect(nonEmpty(in.Effect, "applied"))
	if eff == "" {
		http.Error(w, `effect must be "applied" or "skipped"`, http.StatusBadRequest)
		return
	}
	r.mu.Lock()
	r.countEffect(in.EventID, eff)
	r.mu.Unlock()
	w.WriteHeader(http.StatusNoContent)
}

func nonEmpty(s, def string) string {
	if s == "" {
		return def
	}
	return s
}

// Instrumented reports whether the handler reported any effect this run, i.e.
// whether handler auditing is active.
func (r *Relay) Instrumented() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.effects) > 0
}

// ProcessedTwice is an event whose side effect the handler applied more than
// once.
type ProcessedTwice struct {
	EventID    string
	Type       string
	Applied    int
	Deliveries int
}

// ProcessedTwice lists events the handler reported applying more than once,
// in the order the relay received them.
func (r *Relay) ProcessedTwice() []ProcessedTwice {
	var out []ProcessedTwice
	for _, s := range r.Summaries() {
		if s.Applied > 1 {
			out = append(out, ProcessedTwice{EventID: s.EventID, Type: s.Type, Applied: s.Applied, Deliveries: s.Deliveries})
		}
	}
	return out
}

// OnDelivery installs a callback run after every delivery attempt, used to
// stream deliveries to the API. It must not block.
func (r *Relay) OnDelivery(f func(Delivery)) {
	r.mu.Lock()
	r.onDelivery = f
	r.mu.Unlock()
}

// Close flushes buffered events and waits for in-flight deliveries.
func (r *Relay) Close() {
	r.stopOnce.Do(func() { close(r.stop) })
	r.wg.Wait()
}

// Deliveries returns every delivery attempt.
func (r *Relay) Deliveries() []Delivery {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]Delivery(nil), r.deliveries...)
}

// Summaries groups deliveries by event. An event is "reordered" when its first
// delivery happened after the first delivery of an event received later.
func (r *Relay) Summaries() []EventSummary {
	ds := r.Deliveries()
	byID := map[string]*EventSummary{}
	firstDelivered := map[string]int{}
	receivedOrder := map[string]int{}
	var order []string
	for _, d := range ds {
		s, ok := byID[d.EventID]
		if !ok {
			s = &EventSummary{EventID: d.EventID, Type: d.Type}
			byID[d.EventID] = s
			order = append(order, d.EventID)
			firstDelivered[d.EventID] = d.Delivered
			receivedOrder[d.EventID] = d.Received
		}
		s.Deliveries++
		if d.Status >= 200 && d.Status < 300 {
			s.Accepted++
		}
	}
	for _, a := range order {
		for _, b := range order {
			if receivedOrder[b] > receivedOrder[a] && firstDelivered[b] < firstDelivered[a] {
				byID[a].Reordered = true
			}
		}
	}
	sort.Slice(order, func(i, j int) bool { return receivedOrder[order[i]] < receivedOrder[order[j]] })
	r.mu.Lock()
	for id, c := range r.effects {
		if s, ok := byID[id]; ok {
			s.Applied, s.Skipped = c.applied, c.skipped
		}
	}
	r.mu.Unlock()
	out := make([]EventSummary, 0, len(order))
	for _, id := range order {
		out = append(out, *byID[id])
	}
	return out
}

// Notes turns the summaries into human-readable observations. The relay cannot
// see the application's database, so it reports what it did and what to check
// rather than claiming a handler is broken.
func Notes(sums []EventSummary) []string {
	var notes []string
	for _, s := range sums {
		if s.Applied > 1 {
			notes = append(notes, fmt.Sprintf("%s (%s): the handler reported applying its side effect %d times (see WEBHOOK_PROCESSED_TWICE)",
				s.EventID, s.Type, s.Applied))
		}
		if s.Deliveries > 1 && s.Accepted == s.Deliveries && s.Applied+s.Skipped == 0 {
			notes = append(notes, fmt.Sprintf("%s (%s) was delivered %d times and acknowledged every time; confirm the side effect (fulfilment, email, credit) happened once, e.g. by storing processed event IDs",
				s.EventID, s.Type, s.Deliveries))
		}
		if s.Reordered {
			notes = append(notes, fmt.Sprintf("%s (%s) arrived out of order; confirm the handler re-fetches current object state instead of trusting event order",
				s.EventID, s.Type))
		}
		if s.Accepted < s.Deliveries && s.Accepted > 0 {
			notes = append(notes, fmt.Sprintf("%s (%s): %d of %d deliveries were rejected; the provider would keep redelivering rejected events (PayPal: up to 25 times over 3 days)",
				s.EventID, s.Type, s.Deliveries-s.Accepted, s.Deliveries))
		}
	}
	return notes
}
