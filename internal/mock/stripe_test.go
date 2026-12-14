package mock

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

func stripeDo(t *testing.T, base, method, path, key string, form url.Values) (int, map[string]any, http.Header) {
	t.Helper()
	var body io.Reader
	if form != nil {
		body = strings.NewReader(form.Encode())
	}
	req, _ := http.NewRequest(method, base+path, body)
	req.Header.Set("Authorization", "Bearer sk_test_x")
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	if key != "" {
		req.Header.Set("Idempotency-Key", key)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var out map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&out)
	return resp.StatusCode, out, resp.Header
}

func errCode(m map[string]any) string {
	e, _ := m["error"].(map[string]any)
	c, _ := e["code"].(string)
	if c == "" {
		c, _ = e["type"].(string)
	}
	return c
}

func TestStripeMockIdempotency(t *testing.T) {
	m := NewStripe()
	s := httptest.NewServer(m)
	defer s.Close()
	pay := url.Values{"amount": {"1000"}, "currency": {"usd"}, "confirm": {"true"}}

	st, first, _ := stripeDo(t, s.URL, "POST", "/v1/payment_intents", "k1", pay)
	if st != 200 || first["status"] != "succeeded" {
		t.Fatalf("create: %d %v", st, first)
	}
	st, again, h := stripeDo(t, s.URL, "POST", "/v1/payment_intents", "k1", pay)
	if st != 200 || again["id"] != first["id"] || h.Get("Idempotent-Replayed") != "true" {
		t.Fatalf("same key should replay: %d %v", st, again)
	}
	other := url.Values{"amount": {"2000"}, "currency": {"usd"}, "confirm": {"true"}}
	if st, out, _ := stripeDo(t, s.URL, "POST", "/v1/payment_intents", "k1", other); st != 400 || errCode(out) != "idempotency_error" {
		t.Fatalf("reused key with new params: %d %v", st, out)
	}
	stripeDo(t, s.URL, "POST", "/v1/payment_intents", "", pay) // no key: a second charge
	if m.Created("payment_intent") != 2 {
		t.Fatalf("created %d, want 2", m.Created("payment_intent"))
	}
	id := first["id"].(string)
	if st, out, _ := stripeDo(t, s.URL, "GET", "/v1/payment_intents/"+id, "", nil); st != 200 || out["id"] != id {
		t.Fatalf("GET: %d %v", st, out)
	}
}

func TestStripeMockCaptureAndRefund(t *testing.T) {
	m := NewStripe()
	s := httptest.NewServer(m)
	defer s.Close()
	_, pi, _ := stripeDo(t, s.URL, "POST", "/v1/payment_intents", "", url.Values{"amount": {"5000"}, "currency": {"eur"}, "confirm": {"true"}, "capture_method": {"manual"}})
	id := pi["id"].(string)
	if pi["status"] != "requires_capture" {
		t.Fatalf("manual capture intent: %v", pi)
	}
	if st, out, _ := stripeDo(t, s.URL, "POST", "/v1/payment_intents/"+id+"/capture", "", url.Values{"amount_to_capture": {"4000"}}); st != 200 || out["amount_received"].(float64) != 4000 {
		t.Fatalf("capture: %d %v", st, out)
	}
	if st, out, _ := stripeDo(t, s.URL, "POST", "/v1/payment_intents/"+id+"/capture", "", nil); st != 400 || errCode(out) != "payment_intent_unexpected_state" {
		t.Fatalf("second capture: %d %v", st, out)
	}
	st, re, _ := stripeDo(t, s.URL, "POST", "/v1/refunds", "", url.Values{"payment_intent": {id}, "amount": {"3000"}})
	if st != 200 || re["amount"].(float64) != 3000 || re["currency"] != "eur" {
		t.Fatalf("refund: %d %v", st, re)
	}
	if st, out, _ := stripeDo(t, s.URL, "POST", "/v1/refunds", "", url.Values{"payment_intent": {id}, "amount": {"2000"}}); st != 400 || errCode(out) != "charge_already_refunded" {
		t.Fatalf("over-refund: %d %v", st, out)
	}
	if st, _, _ := stripeDo(t, s.URL, "GET", "/v1/refunds/"+re["id"].(string), "", nil); st != 200 {
		t.Fatalf("GET refund: %d", st)
	}
	for _, c := range []struct{ method, path string }{{"GET", "/v1/refunds/re_nope"}, {"POST", "/v1/customers"}, {"POST", "/v1/payment_intents/pi_nope/capture"}, {"DELETE", "/v1/refunds"}} {
		if st, _, _ := stripeDo(t, s.URL, c.method, c.path, "", url.Values{}); st < 400 {
			t.Errorf("%s %s: %d, want an error", c.method, c.path, st)
		}
	}
	if st, _, _ := stripeDo(t, s.URL, "POST", "/v1/payment_intents", "", url.Values{"currency": {"usd"}}); st != 400 {
		t.Errorf("missing amount accepted")
	}
	resp, _ := http.Get(s.URL + "/__mock/stats")
	b, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if !strings.Contains(string(b), `"refund":1`) || !strings.Contains(string(b), `"capture":1`) {
		t.Errorf("stats = %s", b)
	}
	resp, _ = http.Post(s.URL+"/v1/payment_intents", "application/x-www-form-urlencoded", strings.NewReader("amount=1&currency=usd"))
	resp.Body.Close()
	if resp.StatusCode != 401 {
		t.Errorf("no API key: %d, want 401", resp.StatusCode)
	}
}
