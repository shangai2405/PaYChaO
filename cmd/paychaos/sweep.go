package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	"github.com/shangai2405/paychao/internal/audit"
	"github.com/shangai2405/paychao/internal/report"
)

// A single run samples one fault sequence. Whether a lost response lands on a
// refund or on a create-order call depends on the seed, so a bug can be real
// and still be missed by the seed CI happens to use. `paychaos sweep` runs the
// same workload under many seeds and separates findings every seed hits from
// findings only some seeds hit; the second kind is what one run would miss.

// SweepResult is the machine-readable result of a sweep.
type SweepResult struct {
	Seeds   []uint64      `json:"seeds"`
	Runs    []SweepRun    `json:"runs"`
	Buckets []SweepBucket `json:"buckets"`
}

// SweepRun summarises one seed's run.
type SweepRun struct {
	Seed   uint64 `json:"seed"`
	High   int    `json:"high"`
	Medium int    `json:"medium"`
	Low    int    `json:"low"`
	Report string `json:"report"`
	Log    string `json:"log"`
}

// SweepBucket is one kind of finding (code + operation) across all seeds.
type SweepBucket struct {
	Code     string         `json:"code"`
	Severity audit.Severity `json:"severity"`
	Target   string         `json:"target"` // operation, or path when the request is not a known operation
	Seeds    []uint64       `json:"seeds"`  // seeds whose run had at least one such finding
	Count    int            `json:"count"`  // findings across all runs
	// Consistent is true when every seed hit it.
	Consistent bool `json:"consistent"`
}

// sweepFlags are the flags sweep consumes; everything else is passed to each run.
var sweepFlags = map[string]bool{"seeds": true, "sweep-dir": true, "sweep-report": true, "fail-on": true}

func runSweep(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	own, pass, err := splitSweepArgs(args)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	fs := flag.NewFlagSet("sweep", flag.ContinueOnError)
	fs.SetOutput(stderr)
	seedSpec := fs.String("seeds", "1-10", "seeds to run: a range (1-20), a list (3,7,42) or both (1-5,42)")
	dir := fs.String("sweep-dir", "paychaos-sweep", "directory for each seed's JSON report and log")
	out := fs.String("sweep-report", "paychaos-sweep.json", "where to write the combined sweep result")
	failOn := fs.String("fail-on", "high", "exit 2 when: high (any HIGH finding in any seed), seed-dependent (any finding only some seeds hit), or none")
	fs.Usage = func() {
		fmt.Fprintln(stderr, "usage: paychaos sweep [-seeds 1-10] [-sweep-dir DIR] [-sweep-report FILE] [-fail-on high|seed-dependent|none] [run flags] -- CMD [ARGS]")
		fs.PrintDefaults()
	}
	if err := fs.Parse(own); err != nil {
		return 1
	}
	seeds, err := parseSeeds(*seedSpec)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	switch *failOn {
	case "high", "seed-dependent", "none":
	default:
		fmt.Fprintf(stderr, "-fail-on must be high, seed-dependent or none, not %q\n", *failOn)
		return 1
	}
	if !hasCommand(pass) {
		fmt.Fprintln(stderr, "sweep needs a workload to repeat: paychaos sweep [flags] -- CMD [ARGS]")
		return 1
	}
	if err := os.MkdirAll(*dir, 0o755); err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}

	res := SweepResult{Seeds: seeds}
	reports := make([]report.Report, 0, len(seeds))
	fmt.Fprintf(stdout, "paychaos sweep: %d seeds, logs and reports in %s/\n", len(seeds), *dir)
	for _, seed := range seeds {
		if ctx.Err() != nil {
			fmt.Fprintln(stderr, "sweep interrupted")
			return 1
		}
		repPath := filepath.Join(*dir, fmt.Sprintf("seed-%d.json", seed))
		logPath := filepath.Join(*dir, fmt.Sprintf("seed-%d.log", seed))
		logf, err := os.Create(logPath)
		if err != nil {
			fmt.Fprintln(stderr, err)
			return 1
		}
		runArgs := append([]string{"-seed", strconv.FormatUint(seed, 10), "-report", repPath, "-fail-on", "none"}, pass...)
		code := run(ctx, runArgs, logf, logf)
		_ = logf.Close()
		if code != 0 {
			fmt.Fprintf(stderr, "seed %d: paychaos failed (exit %d); see %s\n", seed, code, logPath)
			return 1
		}
		rep, err := report.Load(repPath)
		if err != nil {
			fmt.Fprintf(stderr, "seed %d: %v\n", seed, err)
			return 1
		}
		reports = append(reports, rep)
		r := SweepRun{Seed: seed, Report: repPath, Log: logPath}
		for _, f := range rep.Findings {
			switch f.Severity {
			case audit.High:
				r.High++
			case audit.Medium:
				r.Medium++
			case audit.Low:
				r.Low++
			}
		}
		res.Runs = append(res.Runs, r)
		fmt.Fprintf(stdout, "  seed %-6d %d high, %d medium, %d low\n", seed, r.High, r.Medium, r.Low)
	}
	res.Buckets = BucketSweep(seeds, reports)
	writeSweepText(stdout, res)

	if b, err := json.MarshalIndent(res, "", "  "); err == nil {
		if err := os.WriteFile(*out, b, 0o644); err != nil {
			fmt.Fprintln(stderr, err)
		} else {
			fmt.Fprintf(stdout, "\nSweep report: %s\n", *out)
		}
	}
	switch *failOn {
	case "high":
		for _, b := range res.Buckets {
			if b.Severity == audit.High {
				return 2
			}
		}
	case "seed-dependent":
		for _, b := range res.Buckets {
			if !b.Consistent {
				return 2
			}
		}
	}
	return 0
}

// BucketSweep groups every run's findings by code and operation and records
// which seeds hit each group. reports[i] is the run for seeds[i].
func BucketSweep(seeds []uint64, reports []report.Report) []SweepBucket {
	type key struct{ code, target string }
	by := map[key]*SweepBucket{}
	for i, rep := range reports {
		seen := map[key]bool{}
		for _, f := range rep.Findings {
			k := key{f.Code, sweepTarget(f)}
			b := by[k]
			if b == nil {
				b = &SweepBucket{Code: f.Code, Severity: f.Severity, Target: k.target}
				by[k] = b
			}
			b.Count++
			if !seen[k] {
				seen[k] = true
				b.Seeds = append(b.Seeds, seeds[i])
			}
		}
	}
	out := make([]SweepBucket, 0, len(by))
	for _, b := range by {
		b.Consistent = len(b.Seeds) == len(seeds)
		out = append(out, *b)
	}
	rank := map[audit.Severity]int{audit.High: 0, audit.Medium: 1, audit.Low: 2}
	sort.Slice(out, func(i, j int) bool {
		if rank[out[i].Severity] != rank[out[j].Severity] {
			return rank[out[i].Severity] < rank[out[j].Severity]
		}
		if out[i].Consistent != out[j].Consistent {
			return !out[i].Consistent // seed-dependent first: those are the surprises
		}
		if out[i].Code != out[j].Code {
			return out[i].Code < out[j].Code
		}
		return out[i].Target < out[j].Target
	})
	return out
}

// sweepTarget names what a finding is about without per-run ids.
func sweepTarget(f audit.Finding) string {
	if f.Operation != "" {
		return f.Operation
	}
	return f.Path
}

func writeSweepText(w io.Writer, res SweepResult) {
	fmt.Fprintf(w, "\nAcross %d seeds\n%s\n", len(res.Seeds), strings.Repeat("=", 40))
	if len(res.Buckets) == 0 {
		fmt.Fprintln(w, "No findings under any seed.")
		return
	}
	var dep, cons []SweepBucket
	for _, b := range res.Buckets {
		if b.Consistent {
			cons = append(cons, b)
		} else {
			dep = append(dep, b)
		}
	}
	if len(dep) > 0 {
		fmt.Fprintln(w, "Seed-dependent (a single run could miss these):")
		for _, b := range dep {
			fmt.Fprintf(w, "  [%s] %s on %s: %d of %d seeds (%s); replay with -seed %d\n",
				b.Severity, b.Code, b.Target, len(b.Seeds), len(res.Seeds), seedList(b.Seeds), b.Seeds[0])
		}
	}
	if len(cons) > 0 {
		fmt.Fprintln(w, "Every seed:")
		for _, b := range cons {
			fmt.Fprintf(w, "  [%s] %s on %s (%d findings)\n", b.Severity, b.Code, b.Target, b.Count)
		}
	}
}

func seedList(s []uint64) string {
	parts := make([]string, 0, len(s))
	for i, v := range s {
		if i == 8 {
			parts = append(parts, "...")
			break
		}
		parts = append(parts, strconv.FormatUint(v, 10))
	}
	return "seeds " + strings.Join(parts, ", ")
}

// parseSeeds reads "1-5,9,42" into [1 2 3 4 5 9 42], de-duplicated, in order.
func parseSeeds(spec string) ([]uint64, error) {
	var out []uint64
	seen := map[uint64]bool{}
	add := func(v uint64) {
		if !seen[v] {
			seen[v] = true
			out = append(out, v)
		}
	}
	for _, part := range strings.Split(spec, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		lo, hi, isRange := strings.Cut(part, "-")
		a, err := strconv.ParseUint(strings.TrimSpace(lo), 10, 64)
		if err != nil {
			return nil, fmt.Errorf("-seeds: %q is not a seed or range", part)
		}
		if !isRange {
			add(a)
			continue
		}
		b, err := strconv.ParseUint(strings.TrimSpace(hi), 10, 64)
		if err != nil || b < a {
			return nil, fmt.Errorf("-seeds: %q is not a valid range", part)
		}
		if b-a >= 1000 {
			return nil, errors.New("-seeds: at most 1000 seeds per sweep")
		}
		for v := a; v <= b; v++ {
			add(v)
		}
	}
	if len(out) == 0 {
		return nil, errors.New("-seeds: no seeds given")
	}
	if len(out) > 1000 {
		return nil, errors.New("-seeds: at most 1000 seeds per sweep")
	}
	return out, nil
}

// splitSweepArgs separates sweep's own flags from the run flags and command.
// Only flags before the first "--" are considered; run flags that sweep sets
// itself (-seed, -report, -fail-on-high) are rejected to avoid confusion.
func splitSweepArgs(args []string) (own, pass []string, err error) {
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" {
			pass = append(pass, args[i:]...)
			return own, pass, nil
		}
		name := strings.TrimLeft(a, "-")
		name, _, hasValue := strings.Cut(name, "=")
		if strings.HasPrefix(a, "-") && sweepFlags[name] {
			own = append(own, a)
			if !hasValue && i+1 < len(args) {
				own = append(own, args[i+1])
				i++
			}
			continue
		}
		if strings.HasPrefix(a, "-") && (name == "seed" || name == "report" || name == "fail-on-high") {
			return nil, nil, fmt.Errorf("sweep sets -%s itself for each run; use -seeds and -sweep-dir instead", name)
		}
		pass = append(pass, a)
	}
	return own, pass, nil
}

func hasCommand(pass []string) bool {
	for i, a := range pass {
		if a == "--" {
			return i+1 < len(pass)
		}
	}
	return false
}
