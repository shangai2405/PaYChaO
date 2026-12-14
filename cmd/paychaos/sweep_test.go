package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/shangai2405/paychao/internal/audit"
	"github.com/shangai2405/paychao/internal/report"
)

func TestParseSeeds(t *testing.T) {
	got, err := parseSeeds("1-3, 7,2,10-11")
	if err != nil {
		t.Fatal(err)
	}
	if want := []uint64{1, 2, 3, 7, 10, 11}; !reflect.DeepEqual(got, want) {
		t.Errorf("got %v, want %v", got, want)
	}
	for _, bad := range []string{"", "x", "5-2", "1-5000"} {
		if _, err := parseSeeds(bad); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
}

func TestSplitSweepArgs(t *testing.T) {
	own, pass, err := splitSweepArgs([]string{"-seeds", "1-5", "-upstream", "mock", "-fail-on=none", "--", "./client", "-seeds", "x"})
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"-seeds", "1-5", "-fail-on=none"}; !reflect.DeepEqual(own, want) {
		t.Errorf("own = %v", own)
	}
	// flags after "--" belong to the command, even if they look like sweep's
	if want := []string{"-upstream", "mock", "--", "./client", "-seeds", "x"}; !reflect.DeepEqual(pass, want) {
		t.Errorf("pass = %v", pass)
	}
	if _, _, err := splitSweepArgs([]string{"-seed", "4", "--", "x"}); err == nil {
		t.Error("-seed should be rejected: sweep sets it per run")
	}
	if !hasCommand(pass) || hasCommand([]string{"-upstream", "mock", "--"}) {
		t.Error("hasCommand wrong")
	}
}

func TestBucketSweepSeparatesSeedDependentFindings(t *testing.T) {
	refund := audit.Finding{Code: audit.CodeUnsafeRetry, Severity: audit.High, Operation: "refund_capture", Path: "/v2/payments/captures/A/refund"}
	refundOtherID := refund
	refundOtherID.Path = "/v2/payments/captures/B/refund" // same operation, different id: same bucket
	missing := audit.Finding{Code: audit.CodeMissingRequestID, Severity: audit.Medium, Operation: "create_order"}
	reps := []report.Report{
		{Findings: []audit.Finding{missing, refund, refundOtherID}},
		{Findings: []audit.Finding{missing}},
		{Findings: []audit.Finding{missing}},
	}
	got := BucketSweep([]uint64{1, 2, 3}, reps)
	if len(got) != 2 {
		t.Fatalf("got %d buckets: %+v", len(got), got)
	}
	if got[0].Code != audit.CodeUnsafeRetry || got[0].Consistent || !reflect.DeepEqual(got[0].Seeds, []uint64{1}) || got[0].Count != 2 {
		t.Errorf("refund bucket = %+v, want seed-dependent, seed 1 only, 2 findings", got[0])
	}
	if !got[1].Consistent || len(got[1].Seeds) != 3 {
		t.Errorf("missing-id bucket = %+v, want every seed", got[1])
	}
}

// A sweep repeats the helper workload under each seed. The scenario drops the
// first create with probability 1, so every seed hits the duplicate.
func TestSweepCommand(t *testing.T) {
	t.Setenv("PAYCHAOS_HELPER", "1")
	dir := t.TempDir()
	var out, errOut bytes.Buffer
	args := append([]string{"-seeds", "1-3", "-sweep-dir", filepath.Join(dir, "runs"), "-sweep-report", filepath.Join(dir, "sweep.json"),
		"-listen", "127.0.0.1:0", "-upstream", "mock", "-config", writeScenario(t, dir)}, helperCommand()...)
	if code := cli(context.Background(), append([]string{"sweep"}, args...), &out, &errOut); code != 2 {
		t.Fatalf("exit %d, want 2 (HIGH in every seed)\n%s\n%s", code, out.String(), errOut.String())
	}
	if !strings.Contains(out.String(), "Every seed:") || !strings.Contains(out.String(), "UNSAFE_RETRY_AFTER_LOST_RESPONSE on create_order") {
		t.Errorf("summary:\n%s", out.String())
	}
	b, err := os.ReadFile(filepath.Join(dir, "sweep.json"))
	if err != nil {
		t.Fatal(err)
	}
	var res SweepResult
	if err := json.Unmarshal(b, &res); err != nil || len(res.Runs) != 3 || len(res.Buckets) == 0 || !res.Buckets[0].Consistent {
		t.Fatalf("sweep.json = %s (%v)", b, err)
	}
	for _, r := range res.Runs {
		if _, err := os.Stat(r.Report); err != nil {
			t.Errorf("seed %d report missing: %v", r.Seed, err)
		}
	}
	out.Reset()
	if code := cli(context.Background(), append([]string{"sweep", "-fail-on", "seed-dependent"}, args...), &out, &errOut); code != 0 {
		t.Errorf("-fail-on seed-dependent with only consistent findings: exit %d", code)
	}
	for _, bad := range [][]string{
		{"sweep", "-seeds", "1-2", "-upstream", "mock"},  // no command
		{"sweep", "-seeds", "x", "--", "true"},           // bad seeds
		{"sweep", "-fail-on", "sometimes", "--", "true"}, // bad -fail-on
		{"sweep", "-seed", "3", "--", "true"},            // per-run flag sweep owns
	} {
		if code := cli(context.Background(), bad, &out, &errOut); code != 1 {
			t.Errorf("%v: exit %d, want 1", bad, code)
		}
	}
}

func TestScenarioAndMockForStripe(t *testing.T) {
	var out, errOut bytes.Buffer
	if cli(context.Background(), []string{"scenario", "-provider", "stripe"}, &out, &errOut) != 0 || !strings.Contains(out.String(), `"provider": "stripe"`) {
		t.Fatalf("scenario -provider stripe:\n%s%s", out.String(), errOut.String())
	}
	if cli(context.Background(), []string{"scenario", "-provider", "adyen"}, &out, &errOut) != 1 {
		t.Error("unknown provider accepted")
	}
	if cli(context.Background(), []string{"mock", "-provider", "adyen"}, &out, &errOut) != 1 {
		t.Error("mock accepted an unknown provider")
	}
	dir := t.TempDir()
	if code := cli(context.Background(), []string{"-provider", "paypal", "-config", writeStripeScenario(t, dir), "-upstream", "mock"}, &out, &errOut); code != 1 {
		t.Errorf("-provider disagreeing with the scenario: exit %d, want 1", code)
	}
}

func writeStripeScenario(t *testing.T, dir string) string {
	t.Helper()
	p := filepath.Join(dir, "stripe.json")
	b := `{"provider":"stripe","seed":3,"rules":[{"name":"drop","match":{"method":"POST","path_prefix":"/v1/payment_intents"},"fault":"drop_after_commit","probability":1,"max_hits":1}]}`
	if err := os.WriteFile(p, []byte(b), 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

// TestStripeHelperProcess sends two keyless PaymentIntent creates through
// PAYCHAOS_PROXY_URL; the first loses its response.
func TestStripeHelperProcess(t *testing.T) {
	if os.Getenv("PAYCHAOS_STRIPE_HELPER") != "1" {
		t.Skip("helper for TestStripeEndToEnd")
	}
	base := os.Getenv("PAYCHAOS_PROXY_URL")
	c := &http.Client{Timeout: 5 * time.Second, Transport: &http.Transport{DisableKeepAlives: true}}
	for i := 0; i < 2; i++ {
		req, _ := http.NewRequest(http.MethodPost, base+"/v1/payment_intents", strings.NewReader("amount=1500&currency=eur&confirm=true"))
		req.Header.Set("Authorization", "Bearer sk_test_helper")
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		if resp, err := c.Do(req); err == nil {
			_, _ = io.Copy(io.Discard, resp.Body)
			resp.Body.Close()
		}
	}
	os.Exit(0)
}

func TestStripeEndToEnd(t *testing.T) {
	t.Setenv("PAYCHAOS_STRIPE_HELPER", "1")
	dir := t.TempDir()
	var out, errOut bytes.Buffer
	args := []string{"-listen", "127.0.0.1:0", "-upstream", "mock", "-config", writeStripeScenario(t, dir), "-report", filepath.Join(dir, "r.json"),
		"--", os.Args[0], "-test.run=^TestStripeHelperProcess$"}
	if code := cli(context.Background(), args, &out, &errOut); code != 2 {
		t.Fatalf("exit %d\n%s\n%s", code, out.String(), errOut.String())
	}
	for _, want := range []string{"UNSAFE_RETRY_AFTER_LOST_RESPONSE", "15.00 EUR", "Idempotency-Key", "duplicate charge"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("report lacks %q:\n%s", want, out.String())
		}
	}
}
