package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/shangai2405/paychaos/internal/chaos"
	"github.com/shangai2405/paychaos/internal/ingest"
)

func env(m map[string]string) func(string) string { return func(k string) string { return m[k] } }

func TestDetectCI(t *testing.T) {
	if detectCI(env(nil)) != nil {
		t.Fatal("outside CI should be nil")
	}

	ev := filepath.Join(t.TempDir(), "event.json")
	_ = os.WriteFile(ev, []byte(`{"pull_request":{"number":42,"head":{"ref":"fix-retry","sha":"headsha"},"base":{"ref":"main"}},
		"repository":{"default_branch":"main"}}`), 0o600)
	c := detectCI(env(map[string]string{
		"GITHUB_ACTIONS": "true", "GITHUB_REPOSITORY": "acme/shop", "GITHUB_SHA": "mergesha", "GITHUB_REF_NAME": "42/merge",
		"GITHUB_SERVER_URL": "https://github.com", "GITHUB_RUN_ID": "7", "GITHUB_EVENT_PATH": ev, "GITHUB_HEAD_REF": "fix-retry",
	}))
	want := ingest.CI{Provider: "github", Repo: "acme/shop", Commit: "headsha", Branch: "fix-retry", PRNumber: 42,
		BaseBranch: "main", DefaultBranch: "main", URL: "https://github.com/acme/shop/actions/runs/7"}
	if c == nil || *c != want {
		t.Fatalf("github PR:\n got %+v\nwant %+v", c, want)
	}

	// A push to main: no pull request, the branch is the ref name.
	push := filepath.Join(t.TempDir(), "push.json")
	_ = os.WriteFile(push, []byte(`{"repository":{"default_branch":"main"}}`), 0o600)
	c = detectCI(env(map[string]string{"GITHUB_ACTIONS": "true", "GITHUB_REPOSITORY": "acme/shop", "GITHUB_SHA": "s1",
		"GITHUB_REF_NAME": "main", "GITHUB_EVENT_PATH": push}))
	if c.PRNumber != 0 || c.Branch != "main" || c.Commit != "s1" || c.DefaultBranch != "main" || c.URL != "" {
		t.Fatalf("github push: %+v", c)
	}

	c = detectCI(env(map[string]string{"GITLAB_CI": "true", "CI_PROJECT_PATH": "acme/shop", "CI_COMMIT_SHA": "g1",
		"CI_COMMIT_REF_NAME": "feature", "CI_DEFAULT_BRANCH": "main", "CI_PIPELINE_URL": "https://gitlab.example/p/1",
		"CI_MERGE_REQUEST_IID": "9", "CI_MERGE_REQUEST_TARGET_BRANCH_NAME": "release", "CI_MERGE_REQUEST_SOURCE_BRANCH_NAME": "feature"}))
	want = ingest.CI{Provider: "gitlab", Repo: "acme/shop", Commit: "g1", Branch: "feature", PRNumber: 9, BaseBranch: "release",
		DefaultBranch: "main", URL: "https://gitlab.example/p/1"}
	if c == nil || *c != want {
		t.Fatalf("gitlab MR:\n got %+v\nwant %+v", c, want)
	}
}

func TestFailPolicy(t *testing.T) {
	if _, err := parseFailPolicy("sometimes"); err == nil {
		t.Fatal("bad policy accepted")
	}
	if p, err := parseFailPolicy("NEW-HIGH"); err != nil || p != failNewHigh {
		t.Fatalf("%v %v", p, err)
	}
	newHigh := &ingest.Verdict{New: []ingest.VerdictItem{{Severity: "HIGH"}}, WorstNew: "HIGH"}
	newLow := &ingest.Verdict{New: []ingest.VerdictItem{{Severity: "LOW"}}, WorstNew: "LOW"}
	clean := &ingest.Verdict{}
	for _, c := range []struct {
		p       failPolicy
		hasHigh bool
		v       *ingest.Verdict
		want    bool
	}{
		{failNone, true, newHigh, false},
		{failHigh, true, clean, true},
		{failHigh, false, nil, false},
		{failNewHigh, true, clean, false}, // HIGH, but the base branch had it too
		{failNewHigh, true, newHigh, true},
		{failNewHigh, false, newLow, false},
		{failNewAny, false, newLow, true},
		{failNewAny, true, clean, false},
		{failNewHigh, true, nil, true}, // no verdict: fall back to any HIGH
		{failNewAny, false, nil, false},
	} {
		if got := c.p.fails(c.hasHigh, c.v); got != c.want {
			t.Errorf("%s hasHigh=%v verdict=%+v: got %v", c.p, c.hasHigh, c.v, got)
		}
	}
}

// fakeGitHub is the part of the GitHub issues-comments API paychaos uses.
type fakeGitHub struct {
	mu       sync.Mutex
	comments []map[string]any
	auth     []string
	nextID   int64
}

func (g *fakeGitHub) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.auth = append(g.auth, r.Header.Get("Authorization"))
	switch {
	case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/issues/42/comments"):
		_ = json.NewEncoder(w).Encode(g.comments)
	case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/issues/42/comments"):
		var in map[string]any
		_ = json.NewDecoder(r.Body).Decode(&in)
		g.nextID++
		c := map[string]any{"id": g.nextID, "body": in["body"], "html_url": fmt.Sprintf("https://github.example/c/%d", g.nextID)}
		g.comments = append(g.comments, c)
		w.WriteHeader(201)
		_ = json.NewEncoder(w).Encode(c)
	case r.Method == http.MethodPatch && strings.Contains(r.URL.Path, "/issues/comments/"):
		var in map[string]any
		_ = json.NewDecoder(r.Body).Decode(&in)
		for _, c := range g.comments {
			if fmt.Sprint(c["id"]) == r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:] {
				c["body"] = in["body"]
				_ = json.NewEncoder(w).Encode(c)
				return
			}
		}
		w.WriteHeader(404)
	default:
		w.WriteHeader(404)
	}
}

// One comment per pull request: the second run edits it instead of adding one.
func TestGitHubCommentCreatesThenUpdates(t *testing.T) {
	g := &fakeGitHub{comments: []map[string]any{{"id": int64(500), "body": "someone else's comment"}}, nextID: 900}
	srv := httptest.NewServer(g)
	defer srv.Close()
	ctx := context.Background()
	u, err := githubComment(ctx, srv.Client(), srv.URL+"/", "acme/shop", 42, "ghs_x", commentMarker+"\nfirst")
	if err != nil || u != "https://github.example/c/901" {
		t.Fatalf("create: %q %v", u, err)
	}
	if _, err := githubComment(ctx, srv.Client(), srv.URL, "acme/shop", 42, "ghs_x", commentMarker+"\nsecond"); err != nil {
		t.Fatal(err)
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if len(g.comments) != 2 || g.comments[1]["body"] != commentMarker+"\nsecond" || g.comments[0]["body"] != "someone else's comment" {
		t.Fatalf("comments: %+v", g.comments)
	}
	for _, a := range g.auth {
		if a != "Bearer ghs_x" {
			t.Fatalf("auth header %q", a)
		}
	}
}

func TestCommentBody(t *testing.T) {
	b := commentBody(ingest.Verdict{Markdown: "### paychaos verdict\n\nok\n"}, "https://dash/runs/r1", &ingest.CI{URL: "https://ci/1"})
	if !strings.HasPrefix(b, commentMarker+"\n### paychaos verdict") ||
		!strings.Contains(b, "[Open this run in paychaos](https://dash/runs/r1) · [CI job](https://ci/1)") {
		t.Fatalf("%s", b)
	}
}

// fakeAPI is the paychaos ingest API, enough for a CI run: it stores the
// run, serves one saved scenario and returns a canned verdict.
type fakeAPI struct {
	mu      sync.Mutex
	runBody map[string]any
	puts    []string
	verdict ingest.Verdict
	scen    []byte
}

func (a *fakeAPI) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if r.Header.Get("Authorization") != "Bearer pct_x" {
		w.WriteHeader(401)
		return
	}
	switch {
	case r.Method == http.MethodGet && r.URL.Path == "/api/ingest/scenarios/nightly":
		_ = json.NewEncoder(w).Encode(map[string]any{"name": "nightly", "version": 3, "config": json.RawMessage(a.scen)})
	case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/api/ingest/scenarios/"):
		w.WriteHeader(404)
		_, _ = w.Write([]byte(`{"error":"scenario not found"}`))
	case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/verdict"):
		_ = json.NewEncoder(w).Encode(a.verdict)
	case r.Method == http.MethodPut:
		a.puts = append(a.puts, r.URL.Path)
		_ = json.NewDecoder(r.Body).Decode(&a.runBody)
	}
}

func dropScenarioJSON(t *testing.T) []byte {
	cfg := chaos.Config{Seed: 3, Rules: []chaos.Rule{{Name: "drop-create", Match: chaos.Match{Method: "POST", PathPrefix: "/v2/checkout/orders"},
		Fault: chaos.FaultDropAfterCommit, Probability: 1, MaxHits: 1}}}
	b, err := json.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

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

// The full CI path: scenario by name, the command after --, the verdict
// deciding the exit status, the step summary and the pull-request comment.
func TestCIRunUsesVerdictAndComments(t *testing.T) {
	api := &fakeAPI{scen: dropScenarioJSON(t)}
	apiSrv := httptest.NewServer(api)
	defer apiSrv.Close()
	gh := &fakeGitHub{}
	ghSrv := httptest.NewServer(gh)
	defer ghSrv.Close()

	dir := t.TempDir()
	ev := filepath.Join(dir, "event.json")
	_ = os.WriteFile(ev, []byte(`{"pull_request":{"number":42,"head":{"ref":"fix","sha":"abc1234"},"base":{"ref":"main"}},"repository":{"default_branch":"main"}}`), 0o600)
	summary := filepath.Join(dir, "summary.md")
	for k, v := range map[string]string{
		"PAYCHAOS_HELPER": "1", "GITHUB_ACTIONS": "true", "GITHUB_REPOSITORY": "acme/shop", "GITHUB_EVENT_PATH": ev,
		"GITHUB_SHA": "merge", "GITHUB_REF_NAME": "42/merge", "GITHUB_API_URL": ghSrv.URL, "GITHUB_TOKEN": "ghs_job",
		"GITHUB_STEP_SUMMARY": summary, "GITLAB_CI": "", "PAYCHAOS_TOKEN": "",
	} {
		t.Setenv(k, v)
	}

	run := func(v ingest.Verdict) (int, string) {
		api.mu.Lock()
		api.verdict = v
		api.mu.Unlock()
		var out, errOut bytes.Buffer
		args := append([]string{"ci", "-listen", "127.0.0.1:0", "-upstream", "mock", "-scenario", "nightly",
			"-report-to", apiSrv.URL, "-token", "pct_x", "-report", filepath.Join(dir, "r.json"), "-dashboard-url", "https://dash.example"},
			helperCommand()...)
		code := cli(context.Background(), args, &out, &errOut)
		return code, out.String() + errOut.String()
	}

	// The run has a HIGH finding, but the base branch had it too: passes.
	code, out := run(ingest.Verdict{WorstNew: "", Markdown: "### paychaos verdict\n\n✅ **No new payment-safety problems.**"})
	if code != 0 {
		t.Fatalf("known problem only: exit %d\n%s", code, out)
	}
	if !strings.Contains(out, "UNSAFE_RETRY") || !strings.Contains(out, "No new payment-safety problems") {
		t.Fatalf("output:\n%s", out)
	}
	api.mu.Lock()
	meta := api.runBody
	api.mu.Unlock()
	b, _ := json.Marshal(meta)
	for _, want := range []string{`"scenario_name":"nightly"`, `"scenario_version":3`, `"pr_number":42`, `"commit":"abc1234"`, `"base_branch":"main"`} {
		if !bytes.Contains(b, []byte(want)) {
			t.Fatalf("run meta lacks %s: %s", want, b)
		}
	}

	// A new HIGH problem fails the job and updates the same comment.
	code, out = run(ingest.Verdict{New: []ingest.VerdictItem{{Code: "UNSAFE_RETRY_AFTER_LOST_RESPONSE", Severity: "HIGH"}}, WorstNew: "HIGH",
		Markdown: "### paychaos verdict\n\n❌ **1 new problem** (1 high)."})
	if code != 2 {
		t.Fatalf("new HIGH: exit %d\n%s", code, out)
	}
	gh.mu.Lock()
	defer gh.mu.Unlock()
	if len(gh.comments) != 1 {
		t.Fatalf("want one comment, got %d", len(gh.comments))
	}
	body := gh.comments[0]["body"].(string)
	if !strings.HasPrefix(body, commentMarker) || !strings.Contains(body, "1 new problem") || !strings.Contains(body, "https://dash.example/runs/") {
		t.Fatalf("comment: %s", body)
	}
	if s, _ := os.ReadFile(summary); !bytes.Contains(s, []byte("1 new problem")) || bytes.Contains(s, []byte(commentMarker)) {
		t.Fatalf("step summary: %s", s)
	}
}

func TestScenarioByNameErrors(t *testing.T) {
	api := &fakeAPI{scen: dropScenarioJSON(t)}
	srv := httptest.NewServer(api)
	defer srv.Close()
	t.Setenv("PAYCHAOS_TOKEN", "")
	for _, c := range []struct {
		args []string
		want string
	}{
		{[]string{"-scenario", "nightly"}, "needs -report-to"},
		{[]string{"-scenario", "missing", "-report-to", srv.URL, "-token", "pct_x"}, "scenario not found"},
		{[]string{"-scenario", "nightly", "-config", "x.json"}, "not both"},
		{[]string{"-fail-on", "often"}, "-fail-on must be"},
	} {
		var out, errOut bytes.Buffer
		if code := cli(context.Background(), append([]string{"-listen", "127.0.0.1:0", "-upstream", "mock"}, c.args...), &out, &errOut); code != 1 || !strings.Contains(errOut.String(), c.want) {
			t.Errorf("%v: exit %d, stderr %s", c.args, code, errOut.String())
		}
	}
}

// Without the dashboard, the command after -- still runs and HIGH findings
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

// Results a run could not deliver are saved and uploaded by the next run.
func TestSpilledRunUploadsOnNextRun(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	t.Setenv("PAYCHAOS_HELPER", "1")
	args := func(reportTo string) []string {
		return append([]string{"-listen", "127.0.0.1:0", "-upstream", "mock", "-config", writeScenario(t, dir), "-report", "r.json",
			"-report-to", reportTo, "-token", "pct_x", "-fail-on", "none"}, helperCommand()...)
	}
	var out, errOut bytes.Buffer
	if code := cli(context.Background(), args("http://127.0.0.1:1"), &out, &errOut); code != 0 {
		t.Fatalf("offline run: exit %d\n%s", code, errOut.String())
	}
	spills, _ := filepath.Glob("paychaos-spill-*.ndjson")
	if len(spills) != 1 {
		t.Fatalf("want one spill file, got %v\n%s", spills, errOut.String())
	}
	firstRun := strings.TrimSuffix(strings.TrimPrefix(spills[0], "paychaos-spill-"), ".ndjson")

	api := &fakeAPI{}
	srv := httptest.NewServer(api)
	defer srv.Close()
	errOut.Reset()
	if code := cli(context.Background(), args(srv.URL), &out, &errOut); code != 0 {
		t.Fatalf("online run: exit %d\n%s", code, errOut.String())
	}
	if left, _ := filepath.Glob("paychaos-spill-*.ndjson"); len(left) != 0 {
		t.Fatalf("spill file not uploaded: %v\n%s", left, errOut.String())
	}
	api.mu.Lock()
	defer api.mu.Unlock()
	if len(api.puts) != 2 || !strings.HasSuffix(api.puts[0], "/runs/"+firstRun) {
		t.Fatalf("runs created: %v (first run %s)", api.puts, firstRun)
	}
	if !strings.Contains(errOut.String(), "uploaded results saved by an earlier run") {
		t.Fatalf("stderr: %s", errOut.String())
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
