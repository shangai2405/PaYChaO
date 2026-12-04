package main

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestHelperProcess is the "command after --" in the tests below: it sends
// two creates (the first loses its response) through PAYCHAOS_PROXY_URL.
func TestHelperProcess(t *testing.T) {
	if os.Getenv("PAYCHAOS_HELPER") != "1" {
		t.Skip("helper for the command-after-dashes tests")
	}
	addr := strings.TrimPrefix(os.Getenv("PAYCHAOS_PROXY_URL"), "http://")
	_ = createOrder(t, addr)
	if err := createOrder(t, addr); err != nil {
		os.Exit(3)
	}
	os.Exit(0)
}

func helperCommand() []string { return []string{"--", os.Args[0], "-test.run=^TestHelperProcess$"} }

// The command after -- runs against the proxy and HIGH findings
// still fail the job, whatever the command's own exit status.
func TestCommandAfterDashes(t *testing.T) {
	t.Setenv("PAYCHAOS_HELPER", "1")
	dir := t.TempDir()
	var out, errOut bytes.Buffer
	args := append([]string{"-listen", "127.0.0.1:0", "-upstream", "mock", "-config", writeScenario(t, dir), "-report", filepath.Join(dir, "r.json")},
		helperCommand()...)
	if code := cli(context.Background(), args, &out, &errOut); code != 2 || !strings.Contains(out.String(), "UNSAFE_RETRY") {
		t.Fatalf("exit %d\n%s\n%s", code, out.String(), errOut.String())
	}
	out.Reset()
	errOut.Reset()
	args = append([]string{"-listen", "127.0.0.1:0", "-upstream", "mock", "-config", writeScenario(t, dir), "-report", filepath.Join(dir, "r.json"), "-fail-on", "none"},
		helperCommand()...)
	if code := cli(context.Background(), args, &out, &errOut); code != 0 {
		t.Fatalf("-fail-on none: exit %d", code)
	}
	if code := cli(context.Background(), []string{"-listen", "127.0.0.1:0", "-upstream", "mock", "-report", filepath.Join(dir, "r.json"), "--", filepath.Join(dir, "no-such-command")}, &out, &errOut); code != 1 {
		t.Fatalf("missing command: exit %d", code)
	}
}

// verify-sandbox against the built-in mock: every measured check matches
// the mock's own assumptions, and the profile it writes loads.
func TestVerifySandboxSelfTest(t *testing.T) {
	out := filepath.Join(t.TempDir(), "p.json")
	var stdout, stderr bytes.Buffer
	if code := cli(context.Background(), []string{"verify-sandbox", "-upstream", "mock", "-out", out}, &stdout, &stderr); code != 0 {
		t.Fatalf("exit %d\n%s\n%s", code, stdout.String(), stderr.String())
	}
	if strings.Contains(stdout.String(), "DIFFERS") || strings.Contains(stdout.String(), "FAILED") {
		t.Fatalf("mock disagrees with itself:\n%s", stdout.String())
	}
	_, stop := startRun(t, "-upstream", "mock", "-mock-profile", out, "-report", filepath.Join(t.TempDir(), "r.json"))
	if code, _ := stop(); code != 0 {
		t.Fatalf("run with profile: exit %d", code)
	}
}

func TestVerifySandboxRefusesLiveHost(t *testing.T) {
	var stdout, stderr bytes.Buffer
	for _, up := range []string{"https://api-m.paypal.com", "http://api-m.sandbox.paypal.com"} {
		if code := cli(context.Background(), []string{"verify-sandbox", "-upstream", up}, &stdout, &stderr); code != 1 {
			t.Fatalf("%s: exit %d", up, code)
		}
	}
	if strings.Count(stderr.String(), "only talks to the PayPal sandbox") != 2 {
		t.Fatalf("stderr: %s", stderr.String())
	}
}

func TestFailOnRejectsUnknownValue(t *testing.T) {
	var out, errOut bytes.Buffer
	if code := cli(context.Background(), []string{"-upstream", "mock", "-fail-on", "new-high"}, &out, &errOut); code != 1 {
		t.Fatalf("exit %d", code)
	}
	if !strings.Contains(errOut.String(), "-fail-on must be high or none") {
		t.Fatalf("stderr: %s", errOut.String())
	}
}
