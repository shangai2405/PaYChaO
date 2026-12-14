package audit

import (
	"strings"

	"github.com/shangai2405/paychao/internal/money"
)

// Provider holds everything the auditor needs to know about one payment API's
// idempotency model. The fault model and the retry rules are the same for
// every provider; what differs is the header, the operations, the errors that
// mean "already done", and how money is written in requests and responses.
type Provider struct {
	// Name is the scenario value: "paypal" or "stripe".
	Name string
	// Label is how messages refer to the provider ("PayPal").
	Label string
	// Header is the idempotency header the provider reads on POST.
	Header string
	// MaxKeyLen is the provider's documented limit on that header's length.
	MaxKeyLen int
	// Operation names the money-moving operation a request performs, or "".
	Operation func(method, path string) string
	// AlreadyDone holds error codes that mean the operation was already
	// performed, so the provider refused a duplicate.
	AlreadyDone map[string]bool
	// ResourcePath returns the GET path that reads the resource an
	// already-done error refers to, or "".
	ResourcePath func(path string) string
	// AmountFromRequest and AmountFromResponse read the money a request
	// asks to move and the money a response says was moved.
	AmountFromRequest  func(operation string, body []byte) (money.Amount, bool)
	AmountFromResponse func(operation string, body []byte) (money.Amount, bool)
	// ReusedKeyEffect completes "<Header> reused with a different body. ..."
	ReusedKeyEffect string
	// TokenAdvice is how a client gets a fresh credential after a 401, or ""
	// when the provider uses static API keys.
	TokenAdvice string
}

// PayPal is the PayPal REST API model (the default).
var PayPal = Provider{
	Name:      "paypal",
	Label:     "PayPal",
	Header:    RequestIDHeader,
	MaxKeyLen: MaxRequestIDLen,
	Operation: Operation,
	AlreadyDone: map[string]bool{
		"ORDER_ALREADY_CAPTURED":         true,
		"ORDER_ALREADY_AUTHORIZED":       true,
		"AUTHORIZATION_ALREADY_CAPTURED": true,
	},
	ResourcePath:       resourcePath,
	AmountFromRequest:  money.FromRequest,
	AmountFromResponse: money.FromResponse,
	ReusedKeyEffect:    "PayPal answers a repeated id with the latest state of the first request's resource, so this request's own changes are silently ignored. Use one id per logical operation",
	TokenAdvice:        "Fetch a new token from /v1/oauth2/token on a 401 before retrying",
}

// Stripe is the Stripe API v1 model. Stripe reads Idempotency-Key on every
// POST, keys are up to 255 characters, and reusing a key with different
// parameters is rejected with an idempotency_error. Test mode and live mode
// share api.stripe.com and differ only by key prefix, so the proxy refuses
// any key that is not a test key (see the proxy package).
var Stripe = Provider{
	Name:      "stripe",
	Label:     "Stripe",
	Header:    "Idempotency-Key",
	MaxKeyLen: 255,
	Operation: StripeOperation,
	AlreadyDone: map[string]bool{
		"charge_already_refunded":         true,
		"charge_already_captured":         true,
		"payment_intent_unexpected_state": true,
	},
	ResourcePath:       stripeResourcePath,
	AmountFromRequest:  money.FromStripeRequest,
	AmountFromResponse: money.FromStripeResponse,
	ReusedKeyEffect:    "Stripe rejects a reused key with different parameters (400 idempotency_error), so this request was never performed. Use one key per logical operation",
}

// ProviderByName returns the provider for a scenario's "provider" value; ""
// means PayPal.
func ProviderByName(name string) (Provider, bool) {
	switch strings.ToLower(name) {
	case "", "paypal":
		return PayPal, true
	case "stripe":
		return Stripe, true
	}
	return Provider{}, false
}

// StripeOperation names the Stripe operation a request performs, or "" when
// the path is not one of the audited endpoints. Ids are ignored, as in
// Operation.
func StripeOperation(method, path string) string {
	if method != "POST" {
		return ""
	}
	p := strings.Split(strings.Trim(path, "/"), "/")
	if len(p) < 2 || p[0] != "v1" {
		return ""
	}
	switch {
	case len(p) == 2 && p[1] == "payment_intents":
		return "create_payment_intent"
	case len(p) == 4 && p[1] == "payment_intents" && p[3] == "confirm":
		return "confirm_payment_intent"
	case len(p) == 4 && p[1] == "payment_intents" && p[3] == "capture":
		return "capture_payment_intent"
	case len(p) == 2 && p[1] == "charges":
		return "create_charge"
	case len(p) == 4 && p[1] == "charges" && p[3] == "capture":
		return "capture_charge"
	case len(p) == 2 && p[1] == "refunds":
		return "create_refund"
	case len(p) == 2 && p[1] == "payouts":
		return "create_payout"
	case len(p) == 2 && p[1] == "transfers":
		return "create_transfer"
	}
	return ""
}

// stripeResourcePath: /v1/payment_intents/{id}/capture -> /v1/payment_intents/{id}.
func stripeResourcePath(path string) string {
	p := strings.Split(strings.Trim(path, "/"), "/")
	if len(p) == 4 {
		return "/" + strings.Join(p[:3], "/")
	}
	return ""
}
