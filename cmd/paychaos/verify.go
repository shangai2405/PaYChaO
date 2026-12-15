package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/shangai2405/paychao/internal/mock"
	"github.com/shangai2405/paychao/internal/proxy"
)

// sandboxClient talks to the PayPal sandbox (or the mock) directly, without
// faults: verify-sandbox measures the real API, not paychaos.
type sandboxClient struct {
	base  string
	token string
	http  *http.Client
}

type answer struct {
	status int
	body   map[string]any
	raw    []byte
}

func (a answer) issue() string {
	if d, ok := a.body["details"].([]any); ok && len(d) > 0 {
		if m, ok := d[0].(map[string]any); ok {
			s, _ := m["issue"].(string)
			return s
		}
	}
	if s, ok := a.body["error"].(string); ok {
		return s
	}
	s, _ := a.body["name"].(string)
	return s
}

func (a answer) String() string {
	if is := a.issue(); is != "" {
		return fmt.Sprintf("%d %s", a.status, is)
	}
	return fmt.Sprintf("%d", a.status)
}

func (c *sandboxClient) do(ctx context.Context, method, path, token, reqID string, body any) (answer, error) {
	var rd io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.base+path, rd)
	if err != nil {
		return answer{}, err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Prefer", "return=representation")
	if reqID != "" {
		req.Header.Set("PayPal-Request-Id", reqID)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return answer{}, err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	a := answer{status: resp.StatusCode, raw: raw}
	_ = json.Unmarshal(raw, &a.body)
	return a, nil
}

func (c *sandboxClient) login(ctx context.Context, id, secret string) error {
	req, _ := http.NewRequestWithContext(ctx, http.MethodPost, c.base+proxy.TokenPath, strings.NewReader("grant_type=client_credentials"))
	req.SetBasicAuth(id, secret)
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := c.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	var t struct {
		AccessToken string `json:"access_token"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&t); err != nil || resp.StatusCode != http.StatusOK || t.AccessToken == "" {
		return fmt.Errorf("could not get an access token (status %d): check the client id and secret of a sandbox app", resp.StatusCode)
	}
	c.token = t.AccessToken
	return nil
}

func newRequestID() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b) // 32 characters, inside PayPal's 38 limit
}

func intp(i int) *int    { return &i }
func boolp(b bool) *bool { return &b }

// runVerifySandbox measures the PayPal behaviours the mock assumes and
// writes them to a provider profile. It moves only sandbox money. It needs
// one buyer approval in a browser, because a PayPal order cannot be
// captured until a (sandbox) buyer approves it.
func runVerifySandbox(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("verify-sandbox", flag.ContinueOnError)
	fs.SetOutput(stderr)
	upstream := fs.String("upstream", "https://api-m.sandbox.paypal.com", `PayPal sandbox base URL, or "mock" to self-test against the built-in mock`)
	out := fs.String("out", "paypal.profile.json", "where to write the provider profile")
	currency := fs.String("currency", "USD", "currency of the test order")
	approveWait := fs.Duration("approve-timeout", 10*time.Minute, "how long to wait for the sandbox buyer to approve the test order")
	if err := fs.Parse(args); err != nil {
		return 1
	}
	id, secret := os.Getenv("PAYPAL_CLIENT_ID"), os.Getenv("PAYPAL_CLIENT_SECRET")

	c := &sandboxClient{http: &http.Client{Timeout: 60 * time.Second}}
	if *upstream == "mock" {
		m := httptest.NewServer(mock.NewWithOptions(mock.Options{StrictTokens: true}))
		defer m.Close()
		c.base = m.URL
		if id == "" {
			id, secret = "mock-client", "mock-secret"
		}
	} else {
		u, err := url.Parse(*upstream)
		if err != nil || !proxy.HostAllowed(u, nil) {
			fmt.Fprintf(stderr, "verify-sandbox only talks to the PayPal sandbox (%s over https)\n", strings.Join(proxy.SandboxHosts, ", "))
			return 1
		}
		c.base = strings.TrimSuffix(u.String(), "/")
	}
	if id == "" || secret == "" {
		fmt.Fprintln(stderr, "set PAYPAL_CLIENT_ID and PAYPAL_CLIENT_SECRET to a sandbox app's credentials (they are used locally and never stored)")
		return 1
	}
	if err := c.login(ctx, id, secret); err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}

	prof := mock.Profile{Schema: mock.ProfileSchema, Provider: "paypal", Host: c.base, MeasuredAt: time.Now().UTC(), Engine: version}
	if *upstream == "mock" {
		prof.Host = "mock"
	}
	add := func(ch mock.Check) {
		prof.Checks = append(prof.Checks, ch)
		fmt.Fprintf(stdout, "%-8s %s\n         assumed: %s\n         observed: %s\n", strings.ToUpper(ch.Status), ch.Title, ch.Assumed, ch.Observed)
	}
	verdict := func(match bool) string {
		if match {
			return "matches"
		}
		return "differs"
	}
	fail := func(idv, title, assumed string, err error) {
		add(mock.Check{ID: idv, Title: title, Status: "failed", Assumed: assumed, Observed: err.Error()})
	}

	amount := map[string]any{"currency_code": *currency, "value": "10.00"}
	returnCtx := map[string]any{"paypal": map[string]any{"experience_context": map[string]any{
		"return_url": "https://example.com/paychaos/approved", "cancel_url": "https://example.com/paychaos/cancelled"}}}

	// 1. Create order with a payment source and no request id.
	{
		const title = "Create order with a payment source and no PayPal-Request-Id"
		a, err := c.do(ctx, http.MethodPost, "/v2/checkout/orders", c.token, "", map[string]any{
			"intent": "CAPTURE", "purchase_units": []any{map[string]any{"amount": amount}}, "payment_source": returnCtx})
		if err != nil {
			fail("create_order_with_source_without_id", title, "accepted (201)", err)
		} else {
			ok := a.status >= 200 && a.status < 300
			add(mock.Check{ID: "create_order_with_source_without_id", Title: title, Status: verdict(ok), Assumed: "accepted (201)", Observed: a.String()})
			prof.Behaviour.CreateOrderWithSourceWithoutID = &mock.Answer{Status: a.status, Issue: a.issue()}
		}
	}

	// 2. An order a buyer approves, to capture and refund.
	orderBody := map[string]any{"intent": "CAPTURE", "purchase_units": []any{map[string]any{"amount": amount}}}
	if *upstream == "mock" {
		orderBody["payment_source"] = map[string]any{"paypal": map[string]any{}} // the mock approves these at once
	}
	created, err := c.do(ctx, http.MethodPost, "/v2/checkout/orders", c.token, newRequestID(), orderBody)
	if err != nil || created.status/100 != 2 {
		fmt.Fprintf(stderr, "could not create the test order: %v %s\n", err, created.raw)
		return 1
	}
	orderID, _ := created.body["id"].(string)
	if st, _ := created.body["status"].(string); st != "APPROVED" {
		approve := ""
		if links, ok := created.body["links"].([]any); ok {
			for _, l := range links {
				if m, ok := l.(map[string]any); ok && (m["rel"] == "approve" || m["rel"] == "payer-action") {
					approve, _ = m["href"].(string)
				}
			}
		}
		fmt.Fprintf(stdout, "\nOpen this link, log in with a SANDBOX buyer account and approve the payment:\n  %s\nWaiting up to %s...\n\n", approve, *approveWait)
		deadline := time.Now().Add(*approveWait)
		for {
			g, err := c.do(ctx, http.MethodGet, "/v2/checkout/orders/"+orderID, c.token, "", nil)
			if err == nil && g.body["status"] == "APPROVED" {
				break
			}
			if time.Now().After(deadline) || ctx.Err() != nil {
				fmt.Fprintln(stderr, "the order was not approved in time; nothing else was measured")
				return 1
			}
			select {
			case <-ctx.Done():
			case <-time.After(3 * time.Second):
			}
		}
	}

	// 3. Capture, and where the capture id sits.
	capID := newRequestID()
	first, err := c.do(ctx, http.MethodPost, "/v2/checkout/orders/"+orderID+"/capture", c.token, capID, nil)
	if err != nil || first.status/100 != 2 {
		fmt.Fprintf(stderr, "could not capture the test order: %v %s\n", err, first.raw)
		return 1
	}
	captureID := ""
	inUnits := false
	if pus, ok := first.body["purchase_units"].([]any); ok {
		for _, pu := range pus {
			pm, _ := pu.(map[string]any)
			pay, _ := pm["payments"].(map[string]any)
			if caps, ok := pay["captures"].([]any); ok && len(caps) > 0 {
				if cm, ok := caps[len(caps)-1].(map[string]any); ok {
					captureID, _ = cm["id"].(string)
					inUnits = captureID != ""
				}
			}
		}
	}
	add(mock.Check{ID: "capture_id_in_purchase_units", Title: "Capture id in the capture-order response", Status: verdict(inUnits),
		Assumed: "purchase_units[].payments.captures[].id", Observed: map[bool]string{true: "purchase_units[].payments.captures[].id", false: "not found there"}[inUnits]})
	prof.Behaviour.CaptureIDInPurchaseUnits = boolp(inUnits)

	// 4. Same request id again.
	{
		const title = "Repeat the capture with the same PayPal-Request-Id"
		// Measured on the real sandbox (15 December 2026): a replayed capture
		// answers 200, not the 201 of the first capture.
		const assumedStatus = http.StatusOK
		assumed := fmt.Sprintf("%d, the same capture", assumedStatus)
		a, err := c.do(ctx, http.MethodPost, "/v2/checkout/orders/"+orderID+"/capture", c.token, capID, nil)
		if err != nil {
			fail("replay_status", title, assumed, err)
		} else {
			same := strings.Contains(string(a.raw), captureID) && captureID != ""
			obs := fmt.Sprintf("%d, %s", a.status, map[bool]string{true: "the same capture", false: "a different or no capture"}[same])
			add(mock.Check{ID: "replay_status", Title: title, Status: verdict(a.status == assumedStatus && same), Assumed: assumed, Observed: obs})
			prof.Behaviour.ReplayStatus = intp(a.status)
		}
	}

	// 5. New request id: already captured.
	{
		const title = "Capture the captured order with a new PayPal-Request-Id"
		a, err := c.do(ctx, http.MethodPost, "/v2/checkout/orders/"+orderID+"/capture", c.token, newRequestID(), nil)
		if err != nil {
			fail("already_captured", title, "422 ORDER_ALREADY_CAPTURED", err)
		} else {
			add(mock.Check{ID: "already_captured", Title: title, Status: verdict(a.status == 422 && a.issue() == "ORDER_ALREADY_CAPTURED"),
				Assumed: "422 ORDER_ALREADY_CAPTURED", Observed: a.String()})
			prof.Behaviour.AlreadyCaptured = &mock.Answer{Status: a.status, Issue: a.issue()}
		}
	}

	// 6. Two partial refunds without a request id.
	if captureID != "" {
		const title = "Two partial refunds of one capture without PayPal-Request-Id"
		refund := map[string]any{"amount": map[string]any{"currency_code": *currency, "value": "1.00"}}
		path := "/v2/payments/captures/" + captureID + "/refund"
		r1, err1 := c.do(ctx, http.MethodPost, path, c.token, "", refund)
		r2, err2 := c.do(ctx, http.MethodPost, path, c.token, "", refund)
		switch {
		case err1 != nil || err2 != nil:
			fail("repeat_refund_without_id", title, "both succeed (201, 201)", fmt.Errorf("%v %v", err1, err2))
		case r1.status/100 != 2:
			add(mock.Check{ID: "repeat_refund_without_id", Title: title, Status: "failed", Assumed: "both succeed (201, 201)",
				Observed: "the first refund failed: " + r1.String(), Detail: "partial refunds may not be enabled for this sandbox account"})
		default:
			add(mock.Check{ID: "repeat_refund_without_id", Title: title, Status: verdict(r2.status/100 == 2),
				Assumed: "both succeed (201, 201)", Observed: fmt.Sprintf("%d, %s", r1.status, r2.String())})
			prof.Behaviour.RepeatRefundWithoutID = &mock.Answer{Status: r2.status, Issue: r2.issue()}
		}
	} else {
		add(mock.Check{ID: "repeat_refund_without_id", Title: "Two partial refunds of one capture without PayPal-Request-Id",
			Status: "skipped", Assumed: "both succeed (201, 201)", Observed: "no capture id to refund"})
	}

	// 7. Expired or invalid token.
	{
		const title = "Request with an expired or invalid access token"
		a, err := c.do(ctx, http.MethodGet, "/v2/checkout/orders/"+orderID, "A21AA"+strings.Repeat("x", 40), "", nil)
		if err != nil {
			fail("expired_token", title, "401 invalid_token", err)
		} else {
			add(mock.Check{ID: "expired_token", Title: title, Status: verdict(a.status == 401 && a.issue() == "invalid_token"),
				Assumed: "401 invalid_token", Observed: a.String()})
			prof.Behaviour.ExpiredToken = &mock.Answer{Status: a.status, Issue: a.issue()}
		}
	}
	add(mock.Check{ID: "rate_limit", Title: "Rate-limit answer", Status: "skipped", Assumed: "429 RATE_LIMIT_REACHED",
		Observed: "not measured", Detail: "triggering a real rate limit would mean flooding the sandbox"})

	b, _ := json.MarshalIndent(prof, "", "  ")
	if err := os.WriteFile(*out, append(b, '\n'), 0o644); err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	differs := 0
	for _, ch := range prof.Checks {
		if ch.Status == "differs" {
			differs++
		}
	}
	fmt.Fprintf(stdout, "\nProfile written to %s (%d checks, %d differ from the mock's assumptions).\n", *out, len(prof.Checks), differs)
	fmt.Fprintf(stdout, "Use it with: paychaos -upstream mock -mock-profile %s\n", *out)
	return 0
}
