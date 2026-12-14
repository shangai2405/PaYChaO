package audit

import "testing"

func TestStripeOperation(t *testing.T) {
	cases := map[string]string{
		"POST /v1/payment_intents":              "create_payment_intent",
		"POST /v1/payment_intents/pi_1/confirm": "confirm_payment_intent",
		"POST /v1/payment_intents/pi_1/capture": "capture_payment_intent",
		"POST /v1/refunds":                      "create_refund",
		"POST /v1/payouts":                      "create_payout",
		"POST /v1/charges/ch_1/capture":         "capture_charge",
		"GET /v1/payment_intents/pi_1":          "",
		"POST /v1/customers":                    "",
		"POST /v2/checkout/orders":              "",
		"POST /v1/payment_intents/pi_1/cancel":  "",
	}
	for in, want := range cases {
		var m, p string
		for i := range in {
			if in[i] == ' ' {
				m, p = in[:i], in[i+1:]
				break
			}
		}
		if got := StripeOperation(m, p); got != want {
			t.Errorf("%s: got %q, want %q", in, got, want)
		}
	}
}

func TestProviderByName(t *testing.T) {
	for _, n := range []string{"", "paypal", "PayPal"} {
		if p, ok := ProviderByName(n); !ok || p.Name != "paypal" {
			t.Errorf("%q -> %v %v", n, p.Name, ok)
		}
	}
	if p, ok := ProviderByName("stripe"); !ok || p.Header != "Idempotency-Key" || p.MaxKeyLen != 255 {
		t.Errorf("stripe -> %+v", p)
	}
	if _, ok := ProviderByName("adyen"); ok {
		t.Error("unknown provider accepted")
	}
}

func TestStripeKeyLengthLimit(t *testing.T) {
	a := New([]string{"/v1/refunds"}, 0).WithProvider(Stripe)
	long := make([]byte, 256)
	for i := range long {
		long[i] = 'k'
	}
	a.BeginRequest("acct", "POST", "/v1/refunds", "application/x-www-form-urlencoded", string(long), []byte("payment_intent=pi_1"))
	a.BeginRequest("acct", "POST", "/v1/refunds", "application/x-www-form-urlencoded", string(long[:255]), []byte("payment_intent=pi_2"))
	n := 0
	for _, f := range a.Findings() {
		if f.Code == CodeRequestIDTooLong {
			n++
		}
	}
	if n != 1 {
		t.Fatalf("got %d REQUEST_ID_TOO_LONG findings, want 1 (only the 256-character key)", n)
	}
}

func TestStripeResourcePath(t *testing.T) {
	if got := Stripe.ResourcePath("/v1/payment_intents/pi_1/capture"); got != "/v1/payment_intents/pi_1" {
		t.Errorf("got %q", got)
	}
	if got := Stripe.ResourcePath("/v1/refunds"); got != "" {
		t.Errorf("refund has no parent resource, got %q", got)
	}
	a := New(nil, 0).WithProvider(Stripe)
	if a.Provider().Name != "stripe" {
		t.Error("WithProvider not applied")
	}
	for op, want := range map[string]string{"create_refund": "refund", "capture_payment_intent": "capture", "create_payment_intent": "charge", "create_transfer": "transfer"} {
		if got := duplicateWhat(op); got != want {
			t.Errorf("duplicateWhat(%s) = %s, want %s", op, got, want)
		}
	}
}
