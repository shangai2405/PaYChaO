package proxy

import (
	"encoding/json"
	"net/http"
	"strings"
)

// stripeKeyAllowed reports whether a Stripe request may be forwarded. Stripe
// authenticates with the secret key as a bearer token or as the Basic-auth
// user name. Test mode and live mode share api.stripe.com, so the key prefix
// is the only thing that keeps live money out: anything that is not a test
// key is refused. A request with no key is allowed; Stripe answers it 401.
func stripeKeyAllowed(r *http.Request) bool {
	key := ""
	if auth := r.Header.Get("Authorization"); strings.HasPrefix(auth, "Bearer ") {
		key = strings.TrimSpace(strings.TrimPrefix(auth, "Bearer "))
	} else if u, _, ok := r.BasicAuth(); ok {
		key = u
	}
	if key == "" {
		return true
	}
	return strings.HasPrefix(key, "sk_test_") || strings.HasPrefix(key, "rk_test_")
}

// stripeCreatedID returns the id of the object a Stripe response describes.
// Stripe returns the created or updated object itself, so its id is top-level
// (pi_..., re_..., po_..., ch_...).
func stripeCreatedID(body []byte) string {
	var obj struct {
		ID string `json:"id"`
	}
	if json.Unmarshal(body, &obj) != nil {
		return ""
	}
	return obj.ID
}

// stripeErrorCode returns error.code from a Stripe error body, or "".
func stripeErrorCode(body []byte) string {
	var e struct {
		Error struct {
			Code    string `json:"code"`
			Type    string `json:"type"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if json.Unmarshal(body, &e) != nil {
		return ""
	}
	if e.Error.Code != "" {
		return e.Error.Code
	}
	// Many Stripe validation errors carry no code, only a type and a message.
	// Keep both so the report says why the request was refused.
	if e.Error.Type == "" && e.Error.Message == "" {
		return ""
	}
	msg := e.Error.Message
	if len(msg) > 200 {
		msg = msg[:200] + "..."
	}
	return strings.TrimSpace(e.Error.Type + ": " + msg)
}

// stripeError writes an error in Stripe's shape:
// {"error": {"type": "...", "code": "...", "message": "..."}}.
func stripeError(w http.ResponseWriter, status int, name, msg string) {
	typ := "invalid_request_error"
	if status >= 500 {
		typ = "api_error"
	}
	code := strings.ToLower(name)
	switch name {
	case "RATE_LIMIT_REACHED":
		code = "rate_limit"
	case "INTERNAL_SERVER_ERROR", "BAD_GATEWAY", "GATEWAY_TIMEOUT":
		code = ""
	}
	e := map[string]string{"type": typ, "message": msg}
	if code != "" {
		e["code"] = code
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Request-Id", "req_paychaos_"+debugID())
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{"error": e})
}
