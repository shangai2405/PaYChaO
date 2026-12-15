// stripe-client is an example Stripe integration with a switch between the
// common bug and the fix. Without -safe it sends no Idempotency-Key and
// retries immediately; with -safe it creates one key per logical operation,
// reuses it on every retry and backs off. Run it through paychaos with
// -provider stripe to see the difference.
package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"
)

func main() {
	base := flag.String("base", os.Getenv("PAYCHAOS_PROXY_URL"), "API base URL (point at paychaos; default $PAYCHAOS_PROXY_URL)")
	n := flag.Int("n", 20, "number of payments to simulate")
	safe := flag.Bool("safe", false, "send an Idempotency-Key per operation, reuse it on retries, and back off")
	flag.Parse()
	if *base == "" {
		*base = "http://127.0.0.1:8080"
	}
	key := os.Getenv("STRIPE_SECRET_KEY") // a test key (sk_test_...) for real Stripe test mode
	if key == "" {
		key = "sk_test_paychaos_demo" // enough for the built-in mock
	}
	c := client{base: strings.TrimSuffix(*base, "/"), key: key, safe: *safe}

	// Keys must be unique per logical operation across runs too: Stripe keeps
	// a key for at least 24 hours and rejects it with idempotency_error if a
	// later run reuses it with different parameters.
	run := fmt.Sprintf("run%d", time.Now().UnixNano())
	paid, refunded := 0, 0
	for i := 0; i < *n; i++ {
		order := fmt.Sprintf("%s-order-%03d", run, i)
		pi, ok := c.post("/v1/payment_intents", order+"-pay",
			url.Values{"amount": {fmt.Sprint(1000 + i)}, "currency": {"usd"}, "confirm": {"true"}, "metadata[order]": {order},
				// Stripe's test card; real test mode needs a payment method to confirm with.
				// Accounts now choose payment methods in the Dashboard (payment_method_types
				// is refused), and confirming without return_url can fail when a redirect-based
				// method is enabled, so pass one; the card itself never redirects.
				"payment_method": {"pm_card_visa"}, "return_url": {"https://example.com/paychaos/return"}})
		if !ok {
			continue
		}
		paid++
		if i%3 == 0 {
			if _, ok := c.post("/v1/refunds", order+"-refund", url.Values{"payment_intent": {pi["id"].(string)}, "amount": {"300"}}); ok {
				refunded++
			}
		}
	}
	fmt.Printf("stripe-client (safe=%v): %d/%d payments reported paid, %d refunds reported\n", *safe, paid, *n, refunded)
}

var shownError bool

type client struct {
	base, key string
	safe      bool
}

// post retries up to three times on network errors, 429 and 5xx.
func (c client) post(path, opKey string, form url.Values) (map[string]any, bool) {
	for attempt := 0; attempt < 3; attempt++ {
		if c.safe && attempt > 0 {
			time.Sleep(time.Duration(100<<attempt) * time.Millisecond)
		}
		req, _ := http.NewRequest(http.MethodPost, c.base+path, strings.NewReader(form.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.Header.Set("Authorization", "Bearer "+c.key)
		if c.safe {
			req.Header.Set("Idempotency-Key", opKey) // same key on every retry of this operation
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			continue // connection reset: the request may or may not have run
		}
		b, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode == 429 || resp.StatusCode >= 500 {
			continue
		}
		var out map[string]any
		_ = json.Unmarshal(b, &out)
		if resp.StatusCode != 200 && !shownError {
			shownError = true // print the first rejection so a setup problem is obvious
			fmt.Fprintf(os.Stderr, "stripe-client: %s answered %d: %s\n", path, resp.StatusCode, strings.TrimSpace(string(b)))
		}
		return out, resp.StatusCode == 200
	}
	return nil, false
}
