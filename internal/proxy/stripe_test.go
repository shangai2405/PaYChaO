package proxy

import (
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/shangai2405/paychao/internal/audit"
	"github.com/shangai2405/paychao/internal/chaos"
	"github.com/shangai2405/paychao/internal/mock"
)

type stripeHarness struct {
	mock    *mock.Stripe
	auditor *audit.Auditor
	proxy   *httptest.Server
}

func newStripeHarness(t *testing.T, rules ...chaos.Rule) stripeHarness {
	t.Helper()
	m := mock.NewStripe()
	up := httptest.NewServer(m)
	t.Cleanup(up.Close)
	u, _ := url.Parse(up.URL)
	cfg := chaos.Config{Provider: "stripe", Seed: 1, Rules: rules, MutatingPaths: chaos.StripeMutatingPaths}
	a := audit.New(cfg.MutatingPaths, 0).WithProvider(audit.Stripe)
	px, err := New(Options{Upstream: u, Engine: chaos.NewEngine(cfg), Auditor: a, AllowedHosts: []string{u.Host}, Provider: audit.Stripe})
	if err != nil {
		t.Fatal(err)
	}
	ps := httptest.NewServer(px)
	t.Cleanup(ps.Close)
	return stripeHarness{mock: m, auditor: a, proxy: ps}
}

// stripePost sends a form POST like the Stripe client libraries do.
func stripePost(base, path, key, idemKey string, form url.Values) (int, string, error) {
	req, _ := http.NewRequest(http.MethodPost, base+path, strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Authorization", "Bearer "+key)
	if idemKey != "" {
		req.Header.Set("Idempotency-Key", idemKey)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return 0, "", err
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b), nil
}

var dropFirstPayment = chaos.Rule{Name: "drop", Match: chaos.Match{Method: "POST", PathPrefix: "/v1/payment_intents"},
	Fault: chaos.FaultDropAfterCommit, Probability: 1, MaxHits: 1}

func payment() url.Values {
	return url.Values{"amount": {"2000"}, "currency": {"usd"}, "confirm": {"true"}}
}

func TestStripeRetryWithoutKeyChargesTwice(t *testing.T) {
	h := newStripeHarness(t, dropFirstPayment)
	if _, _, err := stripePost(h.proxy.URL, "/v1/payment_intents", "sk_test_abc", "", payment()); err == nil {
		t.Fatal("expected the first attempt's connection to be reset")
	}
	st, _, err := stripePost(h.proxy.URL, "/v1/payment_intents", "sk_test_abc", "", payment())
	if err != nil || st != 200 {
		t.Fatalf("retry: %d %v", st, err)
	}
	if got := h.mock.Created("payment_intent"); got != 2 {
		t.Fatalf("mock created %d payment intents, want 2 (the duplicate charge)", got)
	}
	var high *audit.Finding
	for _, f := range h.auditor.Findings() {
		if f.Code == audit.CodeUnsafeRetry {
			f := f
			high = &f
		}
	}
	if high == nil {
		t.Fatalf("no %s finding: %+v", audit.CodeUnsafeRetry, h.auditor.Findings())
	}
	if high.Operation != "create_payment_intent" || high.Currency != "USD" || high.AmountMinor != 2000 {
		t.Errorf("finding = %+v, want create_payment_intent with 20.00 USD at risk", *high)
	}
	if !strings.Contains(high.Message, "Idempotency-Key") || !strings.Contains(high.Message, "duplicate charge") {
		t.Errorf("message should speak Stripe: %s", high.Message)
	}
}

func TestStripeRetryWithSameKeyIsSafe(t *testing.T) {
	h := newStripeHarness(t, dropFirstPayment)
	_, _, _ = stripePost(h.proxy.URL, "/v1/payment_intents", "sk_test_abc", "order-1001", payment())
	st, body, err := stripePost(h.proxy.URL, "/v1/payment_intents", "sk_test_abc", "order-1001", payment())
	if err != nil || st != 200 {
		t.Fatalf("retry: %d %v %s", st, err, body)
	}
	if got := h.mock.Created("payment_intent"); got != 1 {
		t.Fatalf("mock created %d payment intents, want 1", got)
	}
	for _, f := range h.auditor.Findings() {
		if f.Severity == audit.High {
			t.Errorf("unexpected HIGH finding: %+v", f)
		}
	}
}

func TestStripeMissingKeyAndReusedKeyFindings(t *testing.T) {
	h := newStripeHarness(t)
	_, _, _ = stripePost(h.proxy.URL, "/v1/payment_intents", "sk_test_abc", "", payment())
	_, _, _ = stripePost(h.proxy.URL, "/v1/payment_intents", "sk_test_abc", "k1", payment())
	other := payment()
	other.Set("amount", "999")
	st, body, _ := stripePost(h.proxy.URL, "/v1/payment_intents", "sk_test_abc", "k1", other)
	if st != 400 || !strings.Contains(body, "idempotency_error") {
		t.Fatalf("mock should reject a reused key with new params: %d %s", st, body)
	}
	codes := map[string]string{}
	for _, f := range h.auditor.Findings() {
		codes[f.Code] = f.Message
	}
	if m := codes[audit.CodeMissingRequestID]; !strings.Contains(m, "Idempotency-Key") || !strings.Contains(m, "Stripe") {
		t.Errorf("MISSING_REQUEST_ID message = %q", m)
	}
	if m := codes[audit.CodeRequestIDReusedNewBody]; !strings.Contains(m, "idempotency_error") {
		t.Errorf("REQUEST_ID_REUSED_WITH_DIFFERENT_BODY message = %q", m)
	}
}

func TestStripeLiveKeyIsNeverForwarded(t *testing.T) {
	h := newStripeHarness(t)
	for _, key := range []string{"sk_live_abc", "rk_live_abc", "pk_test_abc"} {
		st, body, err := stripePost(h.proxy.URL, "/v1/payment_intents", key, "", payment())
		if err != nil || st != http.StatusForbidden || !strings.Contains(body, "paychaos_live_key_refused") {
			t.Errorf("%s: got %d %s %v, want 403 refusal", key, st, body, err)
		}
	}
	if got := h.mock.Created("payment_intent"); got != 0 {
		t.Fatalf("a non-test key reached the upstream (%d intents created)", got)
	}
}

func TestStripeInjectedErrorsUseStripeShape(t *testing.T) {
	h := newStripeHarness(t, chaos.Rule{Name: "429", Fault: chaos.FaultRateLimit, Probability: 1})
	st, body, _ := stripePost(h.proxy.URL, "/v1/payment_intents", "sk_test_abc", "k", payment())
	if st != 429 || !strings.Contains(body, `"error"`) || !strings.Contains(body, `"rate_limit"`) {
		t.Fatalf("got %d %s, want a Stripe-shaped 429", st, body)
	}
}

func TestStripeHostAllowlist(t *testing.T) {
	cfg := chaos.Config{Provider: "stripe"}
	mk := func(raw string) error {
		u, _ := url.Parse(raw)
		_, err := New(Options{Upstream: u, Engine: chaos.NewEngine(cfg), Auditor: audit.New(nil, 0), Provider: audit.Stripe})
		return err
	}
	if err := mk("https://api.stripe.com"); err != nil {
		t.Errorf("api.stripe.com refused: %v", err)
	}
	if err := mk("http://api.stripe.com"); err == nil {
		t.Error("plain http accepted")
	}
	if err := mk("https://api-m.sandbox.paypal.com"); err == nil {
		t.Error("a PayPal host accepted for the Stripe provider")
	}
}

// A keyless retry of a capture whose response was lost gets Stripe's
// payment_intent_unexpected_state; a client that never re-reads the intent
// has a captured payment it believes failed.
func TestStripeAlreadyCapturedNotReconciled(t *testing.T) {
	h := newStripeHarness(t, chaos.Rule{Name: "drop-capture", Match: chaos.Match{Method: "POST", PathPrefix: "/v1/payment_intents/"},
		Fault: chaos.FaultDropAfterCommit, Probability: 1, MaxHits: 1})
	_, body, _ := stripePost(h.proxy.URL, "/v1/payment_intents", "sk_test_abc", "",
		url.Values{"amount": {"700"}, "currency": {"gbp"}, "confirm": {"true"}, "capture_method": {"manual"}})
	id := body[strings.Index(body, `"id":"`)+6:]
	id = id[:strings.Index(id, `"`)]
	_, _, _ = stripePost(h.proxy.URL, "/v1/payment_intents/"+id+"/capture", "sk_test_abc", "", url.Values{})
	st, _, _ := stripePost(h.proxy.URL, "/v1/payment_intents/"+id+"/capture", "sk_test_abc", "", url.Values{})
	if st != 400 {
		t.Fatalf("retry status %d, want 400", st)
	}
	var found bool
	for _, f := range h.auditor.Findings() {
		if f.Code == audit.CodeAlreadyCaptured && strings.Contains(f.Message, "payment_intent_unexpected_state") && strings.Contains(f.Message, "GET /v1/payment_intents/"+id) {
			found = true
		}
	}
	if !found {
		t.Fatalf("no %s finding: %+v", audit.CodeAlreadyCaptured, h.auditor.Findings())
	}
}

func TestStripeErrorWithoutCodeKeepsMessage(t *testing.T) {
	got := stripeErrorCode([]byte(`{"error":{"type":"invalid_request_error","message":"Missing required param: amount."}}`))
	if got != "invalid_request_error: Missing required param: amount." {
		t.Errorf("got %q", got)
	}
	if stripeErrorCode([]byte(`{"error":{"code":"charge_already_refunded","message":"x"}}`)) != "charge_already_refunded" {
		t.Error("code should win when present")
	}
}
