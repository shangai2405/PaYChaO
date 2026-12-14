package mock

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
)

// Stripe is a small Stripe-shaped API (v1) for demos and tests. It implements
//
//	POST /v1/payment_intents                 create (confirm=true captures at once)
//	GET  /v1/payment_intents/{id}
//	POST /v1/payment_intents/{id}/capture    capture a requires_capture intent
//	POST /v1/refunds                         refund part or all of an intent
//	GET  /v1/refunds/{id}
//
// with the idempotency rules Stripe documents for API v1:
//
//   - a retry with the same Idempotency-Key and the same parameters returns the
//     saved status code and body of the first request (a replay, unlike
//     PayPal, which returns the resource's latest state);
//   - the same key with different parameters is 400 idempotency_error;
//   - a request without a key is processed again;
//   - capturing an intent that is not requires_capture is 400
//     payment_intent_unexpected_state, and refunding more than is left is 400
//     charge_already_refunded.
//
// Requests are not authenticated beyond requiring some key. It is NOT a Stripe
// emulator: amounts, statuses and error codes follow Stripe's documentation,
// and everything else is simplified.
type Stripe struct {
	mu       sync.Mutex
	intents  map[string]*stripeIntent
	refunds  map[string]*stripeRefund
	saved    map[string]savedResponse // key -> first response
	seq      int
	executed map[string]int // object kind -> how many were created
}

type stripeIntent struct {
	ID             string `json:"id"`
	Object         string `json:"object"`
	Amount         int64  `json:"amount"`
	AmountReceived int64  `json:"amount_received"`
	AmountRefunded int64  `json:"-"`
	Currency       string `json:"currency"`
	Status         string `json:"status"`
	CaptureMethod  string `json:"capture_method"`
	Metadata       any    `json:"metadata"`
}

type stripeRefund struct {
	ID            string `json:"id"`
	Object        string `json:"object"`
	Amount        int64  `json:"amount"`
	Currency      string `json:"currency"`
	PaymentIntent string `json:"payment_intent"`
	Status        string `json:"status"`
}

type savedResponse struct {
	params string // canonical form of the first request's parameters
	path   string
	status int
	body   []byte
}

// NewStripe returns an empty Stripe-shaped mock.
func NewStripe() *Stripe {
	return &Stripe{intents: map[string]*stripeIntent{}, refunds: map[string]*stripeRefund{},
		saved: map[string]savedResponse{}, executed: map[string]int{}}
}

// Created reports how many objects of a kind ("payment_intent", "refund")
// were really created, i.e. how many times money moved.
func (s *Stripe) Created(kind string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.executed[kind]
}

func (s *Stripe) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == "/__mock/stats" {
		s.mu.Lock()
		b, _ := json.Marshal(s.executed)
		s.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(b)
		return
	}
	if r.Header.Get("Authorization") == "" {
		stripeErr(w, http.StatusUnauthorized, "invalid_request_error", "", "You did not provide an API key.")
		return
	}
	p := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
	if len(p) < 2 || p[0] != "v1" {
		stripeErr(w, http.StatusNotFound, "invalid_request_error", "resource_missing", "Unrecognized request URL.")
		return
	}
	if r.Method == http.MethodGet {
		s.get(w, p)
		return
	}
	if r.Method != http.MethodPost {
		stripeErr(w, http.StatusMethodNotAllowed, "invalid_request_error", "", "Method not allowed.")
		return
	}
	body, _ := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	form, err := url.ParseQuery(string(body))
	if err != nil {
		stripeErr(w, http.StatusBadRequest, "invalid_request_error", "parameter_invalid", "Could not parse the request body.")
		return
	}
	key := r.Header.Get("Idempotency-Key")
	params := canonicalForm(form)

	s.mu.Lock()
	defer s.mu.Unlock()
	if key != "" {
		if prev, ok := s.saved[key]; ok {
			if prev.params != params || prev.path != r.URL.Path {
				stripeErr(w, http.StatusBadRequest, "idempotency_error", "",
					"Keys for idempotent requests can only be used with the same parameters they were first used with.")
				return
			}
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Idempotent-Replayed", "true")
			w.WriteHeader(prev.status)
			_, _ = w.Write(prev.body)
			return
		}
	}
	status, out := s.post(p, form)
	b, _ := json.Marshal(out)
	if key != "" {
		s.saved[key] = savedResponse{params: params, path: r.URL.Path, status: status, body: b}
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write(b)
}

// post executes a write. Called with the lock held.
func (s *Stripe) post(p []string, f url.Values) (int, any) {
	switch {
	case len(p) == 2 && p[1] == "payment_intents":
		amount, err := strconv.ParseInt(f.Get("amount"), 10, 64)
		cur := strings.ToLower(f.Get("currency"))
		if err != nil || amount <= 0 || len(cur) != 3 {
			return stripeErrBody(http.StatusBadRequest, "invalid_request_error", "parameter_missing", "amount and currency are required.")
		}
		pi := &stripeIntent{ID: s.newID("pi"), Object: "payment_intent", Amount: amount, Currency: cur,
			Status: "requires_payment_method", CaptureMethod: nonEmptyStr(f.Get("capture_method"), "automatic"), Metadata: map[string]string{}}
		if f.Get("confirm") == "true" {
			if pi.CaptureMethod == "manual" {
				pi.Status = "requires_capture"
			} else {
				pi.Status, pi.AmountReceived = "succeeded", amount
			}
		}
		s.intents[pi.ID] = pi
		s.executed["payment_intent"]++
		return http.StatusOK, pi
	case len(p) == 4 && p[1] == "payment_intents" && p[3] == "capture":
		pi, ok := s.intents[p[2]]
		if !ok {
			return stripeErrBody(http.StatusNotFound, "invalid_request_error", "resource_missing", "No such payment_intent: '"+p[2]+"'")
		}
		if pi.Status != "requires_capture" {
			return stripeErrBody(http.StatusBadRequest, "invalid_request_error", "payment_intent_unexpected_state",
				fmt.Sprintf("This PaymentIntent could not be captured because it has a status of %s. Only a PaymentIntent with one of the following statuses may be captured: requires_capture.", pi.Status))
		}
		amt := pi.Amount
		if v := f.Get("amount_to_capture"); v != "" {
			if n, err := strconv.ParseInt(v, 10, 64); err == nil && n > 0 && n <= pi.Amount {
				amt = n
			}
		}
		pi.Status, pi.AmountReceived = "succeeded", amt
		s.executed["capture"]++
		return http.StatusOK, pi
	case len(p) == 2 && p[1] == "refunds":
		pi, ok := s.intents[f.Get("payment_intent")]
		if !ok {
			return stripeErrBody(http.StatusBadRequest, "invalid_request_error", "resource_missing", "No such payment_intent: '"+f.Get("payment_intent")+"'")
		}
		left := pi.AmountReceived - pi.AmountRefunded
		amt := left
		if v := f.Get("amount"); v != "" {
			n, err := strconv.ParseInt(v, 10, 64)
			if err != nil || n <= 0 {
				return stripeErrBody(http.StatusBadRequest, "invalid_request_error", "parameter_invalid_integer", "Invalid amount.")
			}
			amt = n
		}
		if left <= 0 || amt > left {
			return stripeErrBody(http.StatusBadRequest, "invalid_request_error", "charge_already_refunded",
				"Charge for this PaymentIntent has already been refunded (or the amount is more than what is left).")
		}
		pi.AmountRefunded += amt
		re := &stripeRefund{ID: s.newID("re"), Object: "refund", Amount: amt, Currency: pi.Currency, PaymentIntent: pi.ID, Status: "succeeded"}
		s.refunds[re.ID] = re
		s.executed["refund"]++
		return http.StatusOK, re
	}
	return stripeErrBody(http.StatusNotFound, "invalid_request_error", "resource_missing", "Unrecognized request URL.")
}

func (s *Stripe) get(w http.ResponseWriter, p []string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(p) == 3 && p[1] == "payment_intents" {
		if pi, ok := s.intents[p[2]]; ok {
			writeJSON(w, http.StatusOK, pi)
			return
		}
	}
	if len(p) == 3 && p[1] == "refunds" {
		if re, ok := s.refunds[p[2]]; ok {
			writeJSON(w, http.StatusOK, re)
			return
		}
	}
	stripeErr(w, http.StatusNotFound, "invalid_request_error", "resource_missing", "No such object.")
}

func (s *Stripe) newID(prefix string) string {
	s.seq++
	return fmt.Sprintf("%s_mock%06d%s", prefix, s.seq, strings.ToLower(randAlnum(6)))
}

func canonicalForm(f url.Values) string {
	keys := make([]string, 0, len(f))
	for k := range f {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var b strings.Builder
	for _, k := range keys {
		vs := append([]string(nil), f[k]...)
		sort.Strings(vs)
		b.WriteString(k + "=" + strings.Join(vs, ",") + "&")
	}
	return b.String()
}

func nonEmptyStr(s, def string) string {
	if s == "" {
		return def
	}
	return s
}

func stripeErrBody(status int, typ, code, msg string) (int, any) {
	e := map[string]string{"type": typ, "message": msg}
	if code != "" {
		e["code"] = code
	}
	return status, map[string]any{"error": e}
}

func stripeErr(w http.ResponseWriter, status int, typ, code, msg string) {
	st, body := stripeErrBody(status, typ, code, msg)
	writeJSON(w, st, body)
}
