package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"

	tfe "github.com/hashicorp/go-tfe"

	"cloud-runner/internal/config"
	"cloud-runner/internal/hcptf"
	"cloud-runner/internal/index"
	"cloud-runner/internal/localrun"
	"cloud-runner/internal/runner"
	"cloud-runner/internal/testcase"
)

const usage = `cloud-runner — Run tfpolicy regression tests locally or on HCP Terraform

Usage:
  cloud-runner [flags]

Flags:
  --cloud         Run on HCP Terraform staging (default: local execution)
  --skip-tfp      Local mode only: skip tfp plan/apply (tfpolicy level only)
  --stacks        Stacks track on HCP Terraform (implies --cloud): deploy each test that has
                  expect.stacks_plan in index.yml as a speculative Stack plan and check the
                  plan-stage policy result. Nothing is applied.
  --test-dir      Path to regression-testing/tests/ directory (default: ./tests)
  --index         Path to index.yml (default: <parent of test-dir>/index.yml)
  --test-id       Run only these test case ID(s) — single or comma-separated (default: run all)
  --parallel      Local: max concurrent test cases. Cloud: max concurrent HCP runs (default: 5)
  --version       Print cloud-runner version and exit

  Cloud mode only:
  --token         TFE API token (env: TFE_TOKEN)
  --org           TFE organization name (env: TFE_ORG)
  --host          TFE host (default: app.staging.terraform.io)
  --project       TFE project name (default: regression-testing)
  --tf-version    Terraform version for workspaces (default: 1.16.0-alpha20260626); falls back to latest available alpha if not present
  --no-cleanup    Keep workspaces and policy sets after run (also prints run-id per test) (default: cleanup)
  --timeout       Per-run timeout in minutes (default: 20)
  --prep-parallel Max concurrent test lifecycles; workspace/policy-set/upload/cleanup
                  overlap with runs, only the HCP run holds a --parallel slot (default: 20)
  --purge         Destroy + delete all regtest workspaces, Stacks and policy sets then exit
  --aws-varset    Variable set holding AWS creds for runs (default: aws-creds)
  --sync-aws-creds
                  Opt-in: push AWS_ACCESS_KEY_ID / AWS_SECRET_ACCESS_KEY /
                  AWS_SESSION_TOKEN from the environment into --aws-varset.
                  Off by default: creds are normally maintained in HCP by hand.
  --vcs-repo      GitHub repo (owner/name) for VCS-backed policy sets (env: VCS_REPO)
                  default: Nagateja2402/testing-automation-tfpolicy
  --vcs-branch    Branch to ingest policies from (env: VCS_BRANCH, default: main)

  Stacks track only (--stacks):
  --stacks-project     Project the Stacks are created in (default: stacks-regtest)
  --stacks-parallel    Max concurrent Stack test lifecycles (default: 20)
  --stacks-tf-version  Terraform version of every Stack (default: 1.17.3; Stacks policies need 1.17+)

  Local mode only:
  --tfpolicy-bin  Path to tfpolicy binary (env: TFPOLICY_BIN, default: tfpolicy)
  --tfp-bin       Path to tfp binary (env: TFP_BIN, default: tfp)
  --plugin        Path to tfpolicy-plugin binary (env: TF_POLICY_PLUGIN)

Examples:
  # Local, all tests
  cloud-runner

  # Local, single test, tfpolicy only
  cloud-runner --skip-tfp --test-id getresources-vpc-has-compliant-flow-log-passes

  # Local, multiple specific tests (comma-separated)
  cloud-runner --skip-tfp --test-id enforce-error-message-blocks,filter-false-condition-skips-resource

  # HCP Terraform staging, all tests
  cloud-runner --cloud

  # HCP Terraform staging, single test
  cloud-runner --cloud --test-id getresources-vpc-has-compliant-flow-log-passes

  # Stacks track: all tests with expect.stacks_plan, or a single one
  cloud-runner --stacks
  cloud-runner --stacks --test-id basics-s3-encryption-required-blocks

  # HCP Terraform, keep workspaces and print each run-id
  cloud-runner --cloud --no-cleanup --test-id basics-s3-encryption-required-passes,basics-regex-bucket-name-blocks
`

func main() {
	cfg := &config.Config{}

	fs := flag.NewFlagSet("cloud-runner", flag.ExitOnError)

	// Mode
	fs.BoolVar(&cfg.Cloud, "cloud", false, "Run on HCP Terraform staging (default: local)")
	fs.BoolVar(&cfg.Stacks, "stacks", false, "Stacks track on HCP Terraform (implies --cloud)")
	fs.StringVar(&cfg.StacksProject, "stacks-project", config.DefaultStacksProject, "Project for Stacks (--stacks)")
	fs.IntVar(&cfg.StacksParallel, "stacks-parallel", config.DefaultStacksParallel, "Max concurrent Stack test lifecycles (--stacks)")
	fs.StringVar(&cfg.StacksTFVersion, "stacks-tf-version", config.DefaultStacksTFVersion, "Terraform version of every Stack (--stacks)")
	fs.BoolVar(&cfg.SkipTFP, "skip-tfp", false, "Local mode: skip tfp plan/apply levels")

	// Common
	fs.StringVar(&cfg.TestDir, "test-dir", "tests", "Path to regression-testing/tests/ directory")
	fs.StringVar(&cfg.IndexPath, "index", "", "Path to index.yml (default: <test-dir>/index.yml)")
	fs.StringVar(&cfg.TestID, "test-id", "", "Test case ID(s) to run — single or comma-separated (default: run all)")
	fs.IntVar(&cfg.Parallel, "parallel", config.DefaultParallel, "Max concurrent test cases")

	// Cloud-only
	fs.StringVar(&cfg.Token, "token", "", "TFE API token (or TFE_TOKEN env)")
	fs.StringVar(&cfg.Org, "org", config.DefaultOrg, "TFE organization (or TFE_ORG env)")
	fs.StringVar(&cfg.Host, "host", config.DefaultHost, "TFE host")
	fs.StringVar(&cfg.Project, "project", config.DefaultProject, "TFE project name")
	fs.StringVar(&cfg.OAuthTokenID, "oauth-token-id", config.DefaultOAuthTokenID, "VCS OAuth token ID for policy sets")
	fs.StringVar(&cfg.VCSRepo, "vcs-repo", config.DefaultVCSRepo, "VCS repo (owner/name) for policy sets (env: VCS_REPO)")
	fs.StringVar(&cfg.VCSBranch, "vcs-branch", config.DefaultVCSBranch, "VCS branch to ingest policies from (env: VCS_BRANCH)")
	fs.StringVar(&cfg.TFVersion, "tf-version", config.DefaultTFVersion, "Terraform version for workspaces")
	noCleanup := fs.Bool("no-cleanup", false, "Keep workspaces/policy sets after run")
	purge := fs.Bool("purge", false, "Delete all regtest workspaces and policy sets then exit")
	showVersion := fs.Bool("version", false, "Print cloud-runner version and exit")
	fs.StringVar(&cfg.AWSVarset, "aws-varset", config.DefaultAWSVarset, "Variable set holding AWS creds")
	fs.BoolVar(&cfg.SyncAWSCreds, "sync-aws-creds", false, "Opt-in: sync AWS_* env creds into --aws-varset")
	fs.IntVar(&cfg.PrepParallel, "prep-parallel", config.DefaultPrepParallel, "Cloud: max concurrent test lifecycles")
	fs.IntVar(&cfg.RunTimeoutMins, "timeout", config.DefaultRunTimeoutMins, "Per-run timeout (minutes)")

	// Local-only
	fs.StringVar(&cfg.TFPolicyBin, "tfpolicy-bin", config.DefaultTFPolicyBin, "Path to tfpolicy binary")
	fs.StringVar(&cfg.TFPBin, "tfp-bin", config.DefaultTFPBin, "Path to tfp binary")
	fs.StringVar(&cfg.TFPolicyPlugin, "plugin", "", "Path to tfpolicy-plugin binary (env: TF_POLICY_PLUGIN)")

	fs.Usage = func() { fmt.Fprint(os.Stderr, usage) }
	if err := fs.Parse(os.Args[1:]); err != nil {
		os.Exit(1)
	}

	if *showVersion {
		fmt.Printf("cloud-runner %s\n", strings.TrimSpace(version))
		return
	}

	cfg.Cleanup = !*noCleanup
	if cfg.Stacks {
		cfg.Cloud = true
	}
	cfg.FromEnv()

	// Resolve test directory to absolute path.
	absTestDir, err := filepath.Abs(cfg.TestDir)
	if err != nil {
		fatal("resolving test-dir: %v", err)
	}
	cfg.TestDir = absTestDir

	// Resolve index path. Default is index.yml in the repo root (parent of tests/).
	if cfg.IndexPath == "" {
		cfg.IndexPath = filepath.Join(filepath.Dir(cfg.TestDir), "index.yml")
	} else {
		p, err := filepath.Abs(cfg.IndexPath)
		if err != nil {
			fatal("resolving index path: %v", err)
		}
		cfg.IndexPath = p
	}

	// --purge: only requires token + org, skip everything else.
	if *purge {
		if err := cfg.ValidateForPurge(); err != nil {
			fmt.Fprintf(os.Stderr, "Error: %v\n\n", err)
			fs.Usage()
			os.Exit(1)
		}
		ctx := context.Background()
		client, err := hcptf.New(cfg)
		if err != nil {
			fatal("creating TFE client: %v", err)
		}
		// Destroy runs need valid AWS creds; refresh them first.
		if cfg.SyncAWSCreds {
			if err := syncAWSCreds(ctx, client, cfg.AWSVarset); err != nil {
				fatal("%v", err)
			}
		}
		runPurge(ctx, client, cfg)
		return
	}

	// Validate configuration.
	if err := cfg.Validate(); err != nil {
		fmt.Fprintf(os.Stderr, "Error: %v\n\n", err)
		fs.Usage()
		os.Exit(1)
	}

	// Load and validate index.yml.
	idx, err := index.Load(cfg.IndexPath)
	if err != nil {
		fatal("loading index: %v", err)
	}
	if err := idx.Validate(cfg.TestDir); err != nil {
		fatal("%v", err)
	}

	if cfg.Stacks {
		runStacks(cfg, idx)
	} else if cfg.Cloud {
		runCloud(cfg, idx, *purge)
	} else {
		runLocal(cfg, idx)
	}
}

// ── Local mode ────────────────────────────────────────────────────────────────

func runLocal(cfg *config.Config, idx *index.Index) {
	// Resolve results directory relative to the parent of tests/.
	resultsDir := filepath.Join(filepath.Dir(cfg.TestDir), "results")
	if err := os.MkdirAll(resultsDir, 0o755); err != nil {
		fatal("creating results dir: %v", err)
	}

	// Discover test cases.
	var cases []testcase.TestCase
	var err error
	if ids := cfg.TestIDs(); len(ids) > 0 {
		cases, err = testcase.DiscoverMany(cfg.TestDir, ids, idx)
		if err != nil {
			fatal("%v", err)
		}
	} else {
		cases, err = testcase.DiscoverAll(cfg.TestDir, idx)
		if err != nil {
			fatal("discovering test cases: %v", err)
		}
	}

	if len(cases) == 0 {
		fmt.Println("No test cases found.")
		os.Exit(0)
	}

	printLocalHeader(cfg, len(cases))

	r := localrun.New(cfg, resultsDir)
	results := runLocalParallel(context.Background(), r, cases, cfg.Parallel)

	// Sort by test ID for stable output.
	sort.Slice(results, func(i, j int) bool { return results[i].TestID < results[j].TestID })

	exitCode := printLocalResults(results, resultsDir)
	os.Exit(exitCode)
}

func runLocalParallel(ctx context.Context, r *localrun.Runner, cases []testcase.TestCase, maxParallel int) []*localrun.TestResult {
	sem := make(chan struct{}, maxParallel)
	var mu sync.Mutex
	var wg sync.WaitGroup
	results := make([]*localrun.TestResult, 0, len(cases))

	for _, tc := range cases {
		tc := tc
		wg.Add(1)
		sem <- struct{}{}
		go func() {
			defer wg.Done()
			defer func() { <-sem }()

			fmt.Printf("  [START] %s\n", tc.ID)
			res := r.Run(ctx, tc)
			fmt.Printf("  [DONE]  %s → %s (%.1fs)\n", tc.ID, res.Overall(), res.Duration.Seconds())

			mu.Lock()
			results = append(results, res)
			mu.Unlock()
		}()
	}
	wg.Wait()
	return results
}

func printLocalHeader(cfg *config.Config, count int) {
	fmt.Println()
	fmt.Println("══════════════════════════════════════════════════════════════════")
	fmt.Println("  cloud-runner — local mode")
	fmt.Printf("  tfpolicy   : %s\n", cfg.TFPolicyBin)
	fmt.Printf("  tfp        : %s\n", cfg.TFPBin)
	if cfg.TFPolicyPlugin != "" {
		fmt.Printf("  plugin     : %s\n", cfg.TFPolicyPlugin)
	}
	fmt.Printf("  skip-tfp   : %v\n", cfg.SkipTFP)
	fmt.Printf("  test cases : %d\n", count)
	if cfg.TestID != "" {
		fmt.Printf("  filter     : %s\n", cfg.TestID)
	}
	fmt.Println("══════════════════════════════════════════════════════════════════")
}

func printLocalResults(results []*localrun.TestResult, resultsDir string) int {
	var passed, failed int
	var failures []string

	fmt.Println()
	fmt.Println("──────────────────────────────────────────────────────────────────")
	fmt.Printf("  %-15s  %-8s  %-8s  %-14s  %-14s\n",
		"TEST ID", "OVERALL", "L1-TEST", "L2-PLAN", "L3-APPLY")
	fmt.Printf("  %-15s  %-8s  %-8s  %-6s %-7s  %-6s %-7s\n",
		"", "", "", "EXP", "GOT", "EXP", "GOT")
	fmt.Println("──────────────────────────────────────────────────────────────────")

	for _, r := range results {
		overall := r.Overall()
		marker := "✓"
		if overall != "PASS" {
			marker = "✗"
		}

		planExp := r.Plan.Expected
		applyExp := r.Apply.Expected
		if planExp == "" {
			planExp = "N/A"
		}
		if applyExp == "" {
			applyExp = "N/A"
		}

		fmt.Printf("  %s %-13s  %-8s  %-8s  %-6s %-7s  %-6s %-7s\n",
			marker, r.TestID, overall,
			r.PolicyTest.Status,
			planExp, r.Plan.Status,
			applyExp, r.Apply.Status)

		// Print failure notes.
		for label, p := range map[string]localrun.PhaseResult{
			"L1": r.PolicyTest, "L2": r.Plan, "L3": r.Apply,
		} {
			if p.Status == "FAIL" || p.Status == "ERROR" {
				fmt.Printf("    [%s] %s\n", label, p.Note)
			}
		}

		if overall == "PASS" {
			passed++
		} else {
			failed++
			failures = append(failures, r.TestID)
		}
	}

	fmt.Println("──────────────────────────────────────────────────────────────────")
	fmt.Println()
	fmt.Println("══════════════════════════════════════════════════════════════════")
	fmt.Println("  SUMMARY")
	fmt.Printf("  Total  : %d\n", len(results))
	fmt.Printf("  Passed : %d\n", passed)
	fmt.Printf("  Failed : %d\n", failed)
	if len(failures) > 0 {
		fmt.Println()
		fmt.Println("  Failures:")
		for _, f := range failures {
			fmt.Printf("    ✗ %s\n", f)
		}
	}
	fmt.Println("══════════════════════════════════════════════════════════════════")
	fmt.Printf("\n  Logs saved to: %s/\n\n", resultsDir)

	if failed > 0 {
		return 1
	}
	return 0
}

// ── Cloud mode ────────────────────────────────────────────────────────────────

func runCloud(cfg *config.Config, idx *index.Index, _ bool) {
	// First Ctrl-C/SIGTERM: stop starting tests, let in-flight ones tear down.
	// Second: default handler, immediate exit (may leak; use --purge).
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	go func() {
		<-ctx.Done()
		stop()
		fmt.Println("\n  [INTERRUPT] no new tests will start; tearing down in-flight tests (press Ctrl-C again to force quit — may leak resources)")
	}()

	client, err := hcptf.New(cfg)
	if err != nil {
		fatal("creating TFE client: %v", err)
	}

	// Discover test cases that require a cloud run.
	var cases []testcase.TestCase
	if ids := cfg.TestIDs(); len(ids) > 0 {
		selected, err := testcase.DiscoverMany(cfg.TestDir, ids, idx)
		if err != nil {
			fatal("%v", err)
		}
		for _, tc := range selected {
			if !tc.NeedsCloudRun() {
				fmt.Printf("Skipping %s — does not require a cloud run (no main.tf or both N/A).\n", tc.ID)
				continue
			}
			cases = append(cases, tc)
		}
	} else {
		var err error
		cases, err = testcase.Discover(cfg.TestDir, idx)
		if err != nil {
			fatal("discovering test cases: %v", err)
		}
	}

	if len(cases) == 0 {
		fmt.Println("No test cases found that require cloud runs.")
		os.Exit(0)
	}

	printCloudHeader(cfg, len(cases))

	projectID, err := client.LookupProjectID(ctx)
	if err != nil {
		fatal("looking up project: %v", err)
	}
	fmt.Printf("  Project ID : %s\n", projectID)

	if cfg.SyncAWSCreds {
		if err := syncAWSCreds(ctx, client, cfg.AWSVarset); err != nil {
			fatal("%v", err)
		}
	}
	fmt.Println()

	// Results directory for L1 (tfpolicy) logs — same layout as local mode.
	resultsDir := filepath.Join(filepath.Dir(cfg.TestDir), "results")
	if err := os.MkdirAll(resultsDir, 0o755); err != nil {
		fatal("creating results dir: %v", err)
	}

	durationsPath := filepath.Join(resultsDir, durationsFile)
	prev := loadDurations(durationsPath)
	orderLongestFirst(cases, prev)

	r := runner.New(client, cfg, projectID, resultsDir)
	results := runCloudParallel(ctx, r.Run, cases, max(cfg.PrepParallel, cfg.Parallel), !cfg.Cleanup)
	saveDurations(durationsPath, prev, results)

	// Safety net: anything named after this suite's tests that still exists
	// (crashed goroutine, failed cleanup) gets one more teardown attempt.
	var leaks []string
	if cfg.Cleanup {
		leaks = sweepLeftovers(client, cases)
	}

	sort.Slice(results, func(i, j int) bool { return results[i].TestID < results[j].TestID })

	printCloudResults(results, cfg.Host, cfg.Org)
	exitCode := printCloudSummary(results, len(cases), leaks, cfg.Cleanup)
	os.Exit(exitCode)
}

func runCloudParallel(ctx context.Context, run func(context.Context, testcase.TestCase) *runner.TestResult, cases []testcase.TestCase, maxParallel int, showRunID bool) []*runner.TestResult {
	sem := make(chan struct{}, maxParallel)
	var mu sync.Mutex
	var wg sync.WaitGroup
	results := make([]*runner.TestResult, 0, len(cases))

launch:
	for _, tc := range cases {
		tc := tc
		select {
		case sem <- struct{}{}:
		case <-ctx.Done():
			break launch // interrupted: do not start remaining tests
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer func() { <-sem }()

			var res *runner.TestResult
			func() {
				// Run's own deferred teardown executes during the panic unwind,
				// before this recover; the panic is reported as a test error.
				defer func() {
					if p := recover(); p != nil {
						res = &runner.TestResult{TestID: tc.ID, FatalErr: fmt.Errorf("panic: %v", p)}
					}
				}()
				fmt.Printf("  [START] %s\n", tc.ID)
				res = run(ctx, tc)
			}()
			if showRunID && res.RunID != "" {
				fmt.Printf("  [DONE]  %s → %s (%.1fs) [run-id: %s]\n",
					tc.ID, res.Overall(), res.Duration.Seconds(), res.RunID)
			} else {
				fmt.Printf("  [DONE]  %s → %s (%.1fs)\n",
					tc.ID, res.Overall(), res.Duration.Seconds())
			}
			for _, l := range res.Leaks {
				fmt.Printf("  [LEAK]  %s: %s\n", tc.ID, l)
			}

			mu.Lock()
			results = append(results, res)
			mu.Unlock()
		}()
	}
	wg.Wait()
	return results
}

// sweepLeftovers tears down any workspace/policy set still named after one of
// this suite's tests and returns what could not be removed. Uses a fresh
// context so it also runs after an interrupt.
func sweepLeftovers(client *hcptf.Client, cases []testcase.TestCase) []string {
	ctx := context.Background()
	var leaks []string
	for _, tc := range cases {
		psName := config.PolicySetPrefix + tc.ID
		wsName := config.WorkspacePrefix + tc.ID
		if psID, err := client.FindPolicySetByName(ctx, psName); err != nil {
			leaks = append(leaks, fmt.Sprintf("policy set %s: lookup failed: %v", psName, err))
		} else if psID != "" {
			fmt.Printf("  [SWEEP] policy set %s\n", psName)
			if err := client.DeletePolicySet(ctx, psID); err != nil {
				leaks = append(leaks, fmt.Sprintf("policy set %s (%s): %v", psName, psID, err))
			}
		}
		wsID, err := client.FindWorkspaceByName(ctx, wsName)
		if errors.Is(err, tfe.ErrResourceNotFound) {
			continue
		}
		if err != nil {
			leaks = append(leaks, fmt.Sprintf("workspace %s: lookup failed: %v", wsName, err))
			continue
		}
		fmt.Printf("  [SWEEP] workspace %s\n", wsName)
		if err := hcptf.TeardownWorkspace(ctx, client, wsID, hcptf.DirectGate); err != nil {
			leaks = append(leaks, fmt.Sprintf("workspace %s (%s): %v", wsName, wsID, err))
		}
	}
	return leaks
}

func printCloudHeader(cfg *config.Config, count int) {
	fmt.Println()
	fmt.Println("══════════════════════════════════════════════════════════════════")
	fmt.Println("  cloud-runner — HCP Terraform mode")
	fmt.Printf("  Host       : %s\n", cfg.Host)
	fmt.Printf("  Org        : %s\n", cfg.Org)
	fmt.Printf("  Project    : %s\n", cfg.Project)
	fmt.Printf("  TF version : %s\n", cfg.TFVersion)
	fmt.Printf("  tfpolicy   : %s  (L1 runs locally)\n", cfg.TFPolicyBin)
	fmt.Printf("  Cleanup    : %v\n", cfg.Cleanup)
	fmt.Printf("  Run slots  : %d\n", cfg.Parallel)
	fmt.Printf("  Prep pool  : %d\n", max(cfg.PrepParallel, cfg.Parallel))
	fmt.Printf("  Timeout    : %dm\n", cfg.RunTimeoutMins)
	fmt.Printf("  Test cases : %d\n", count)
	fmt.Println("══════════════════════════════════════════════════════════════════")
}

func printCloudResults(results []*runner.TestResult, host, org string) {
	fmt.Println()
	fmt.Println("──────────────────────────────────────────────────────────────────")
	fmt.Printf("  %-15s  %-8s  %-8s  %-8s  %-8s  %-8s  %s\n",
		"TEST ID", "OVERALL", "L1-TEST", "PLAN_EXP", "PLAN_GOT", "APPL_EXP", "APPL_GOT")
	fmt.Println("──────────────────────────────────────────────────────────────────")

	for _, r := range results {
		overall := r.Overall()
		marker := "✓"
		if overall != runner.StatusPass {
			marker = "✗"
		}
		fmt.Printf("  %s %-13s  %-8s  %-8s  %-8s  %-8s  %-8s  %-8s\n",
			marker, r.TestID, overall,
			r.PolicyTest.Status,
			r.Plan.Expected, r.Plan.Got,
			r.Apply.Expected, r.Apply.Got,
		)
		if r.FatalErr != nil {
			fmt.Printf("    ERROR: %v\n", r.FatalErr)
		}
		if r.PolicyTest.Status == "FAIL" || r.PolicyTest.Status == "ERROR" {
			fmt.Printf("    [L1] %s\n", r.PolicyTest.Note)
		}
		if r.Plan.Note != "" && !r.Plan.Match {
			fmt.Printf("    [PLAN] %s\n", r.Plan.Note)
		}
		if r.Apply.Note != "" && !r.Apply.Match {
			fmt.Printf("    [APPLY] %s\n", r.Apply.Note)
		}
		if r.RunID != "" {
			fmt.Printf("    Run: https://%s/app/%s/runs/%s\n", host, org, r.RunID)
		}
	}
	fmt.Println("──────────────────────────────────────────────────────────────────")
}

func printCloudSummary(results []*runner.TestResult, planned int, sweepLeaks []string, cleanup bool) int {
	var passed, failed, errored int
	var totalDuration time.Duration
	var failures []string

	for _, r := range results {
		totalDuration += r.Duration
		switch r.Overall() {
		case runner.StatusPass:
			passed++
		case runner.StatusError:
			errored++
			failures = append(failures, r.TestID+" (error)")
		default:
			failed++
			failures = append(failures, r.TestID)
		}
	}

	fmt.Println()
	fmt.Println("══════════════════════════════════════════════════════════════════")
	fmt.Println("  SUMMARY")
	fmt.Printf("  Total    : %d\n", len(results))
	fmt.Printf("  Passed   : %d\n", passed)
	fmt.Printf("  Failed   : %d\n", failed)
	fmt.Printf("  Errors   : %d\n", errored)
	notRun := planned - len(results)
	if notRun > 0 {
		fmt.Printf("  Not run  : %d (interrupted)\n", notRun)
	}
	fmt.Printf("  Duration : %.1fs (sum of per-test durations)\n", totalDuration.Seconds())

	if len(failures) > 0 {
		fmt.Println()
		fmt.Println("  Failures:")
		for _, f := range failures {
			fmt.Printf("    ✗ %s\n", f)
		}
	}

	// Per-test leaks already got a second chance in the sweep; only what the
	// sweep could not remove is still leaked.
	if len(sweepLeaks) > 0 {
		fmt.Println()
		fmt.Println("  LEAKED RESOURCES (could not be destroyed/deleted):")
		for _, l := range sweepLeaks {
			fmt.Printf("    ! %s\n", l)
		}
		fmt.Println("  Workspaces with resources were KEPT so their state can still be destroyed.")
		fmt.Println("  Fix the cause (e.g. refresh AWS creds) and run: cloud-runner --purge")
	} else if !cleanup {
		fmt.Println()
		fmt.Println("  --no-cleanup: workspaces, policy sets and AWS resources were kept.")
		fmt.Println("  Remove them with: cloud-runner --purge")
	}
	fmt.Println("══════════════════════════════════════════════════════════════════")
	fmt.Println()

	if failed > 0 || errored > 0 || notRun > 0 || len(sweepLeaks) > 0 {
		return 1
	}
	return 0
}

func fatal(format string, args ...any) {
	fmt.Fprintf(os.Stderr, "FATAL: "+format+"\n", args...)
	os.Exit(1)
}

// runPurge destroys then deletes all regtest workspaces and policy sets.
func runPurge(ctx context.Context, client *hcptf.Client, cfg *config.Config) {
	fmt.Println()
	fmt.Println("══════════════════════════════════════════════════════════════════")
	fmt.Println("  cloud-runner — Purge regtest workspaces, Stacks and policy sets")
	fmt.Printf("  Host : %s\n", cfg.Host)
	fmt.Printf("  Org  : %s\n", cfg.Org)
	fmt.Println("  Note : each workspace will have a destroy run queued before")
	fmt.Println("         deletion — this may take several minutes.")
	fmt.Println("══════════════════════════════════════════════════════════════════")
	fmt.Println()

	fmt.Println("  Discovering regtest resources...")
	result, err := client.PurgeAll(ctx)
	if err != nil {
		fatal("purge failed: %v", err)
	}

	fmt.Printf("  Policy sets deleted : %d\n", result.PolicySetsDeleted)
	for _, e := range result.PolicySetErrors {
		fmt.Printf("    [ERROR] %s\n", e)
	}
	fmt.Printf("  Workspaces deleted  : %d\n", result.WorkspacesDeleted)
	for _, e := range result.WorkspaceErrors {
		fmt.Printf("    [ERROR] %s\n", e)
	}
	fmt.Printf("  Stacks deleted      : %d\n", result.StacksDeleted)
	for _, e := range result.StackErrors {
		fmt.Printf("    [ERROR] %s\n", e)
	}

	fmt.Println()
	if len(result.PolicySetErrors)+len(result.WorkspaceErrors)+len(result.StackErrors) > 0 {
		fmt.Println("  Purge completed with errors.")
		os.Exit(1)
	}
	fmt.Println("  Purge completed successfully.")
	fmt.Println("══════════════════════════════════════════════════════════════════")
	fmt.Println()
}

// ── Stacks track ──────────────────────────────────────────────────────────────

func runStacks(cfg *config.Config, idx *index.Index) {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	go func() {
		<-ctx.Done()
		stop()
		fmt.Println("\n  [INTERRUPT] no new tests will start; tearing down in-flight tests (press Ctrl-C again to force quit — may leak resources)")
	}()

	client, err := hcptf.New(cfg)
	if err != nil {
		fatal("creating TFE client: %v", err)
	}

	var cases []testcase.TestCase
	if ids := cfg.TestIDs(); len(ids) > 0 {
		selected, err := testcase.DiscoverMany(cfg.TestDir, ids, idx)
		if err != nil {
			fatal("%v", err)
		}
		for _, tc := range selected {
			if !tc.NeedsStacksRun() {
				fmt.Printf("Skipping %s — no expect.stacks_plan in index.yml (or no main.tf).\n", tc.ID)
				continue
			}
			cases = append(cases, tc)
		}
	} else {
		cases, err = testcase.DiscoverStacks(cfg.TestDir, idx)
		if err != nil {
			fatal("discovering test cases: %v", err)
		}
	}
	if len(cases) == 0 {
		fmt.Println("No test cases found for the Stacks track.")
		os.Exit(0)
	}

	printStacksHeader(cfg, len(cases))

	projectID, err := client.LookupStacksProjectID(ctx)
	if err != nil {
		fatal("looking up Stacks project: %v", err)
	}
	fmt.Printf("  Project ID : %s\n\n", projectID)

	resultsDir := filepath.Join(filepath.Dir(cfg.TestDir), "results")
	if err := os.MkdirAll(resultsDir, 0o755); err != nil {
		fatal("creating results dir: %v", err)
	}

	r := runner.New(client, cfg, projectID, resultsDir)
	if !r.WithStacks(projectID) {
		fatal("HCP client does not support Stacks")
	}
	results := runCloudParallel(ctx, r.RunStacks, cases, cfg.StacksParallel, !cfg.Cleanup)

	var leaks []string
	if cfg.Cleanup {
		leaks = sweepStackLeftovers(client, cases)
	}

	sort.Slice(results, func(i, j int) bool { return results[i].TestID < results[j].TestID })
	printStacksResults(results)
	os.Exit(printCloudSummary(results, len(cases), leaks, cfg.Cleanup))
}

// sweepStackLeftovers removes any Stack or policy set still named after one of
// the tests and returns what could not be removed.
func sweepStackLeftovers(client *hcptf.Client, cases []testcase.TestCase) []string {
	ctx := context.Background()
	var leaks []string
	for _, tc := range cases {
		psName := config.StackPolicySetPrefix + tc.ID
		stackName := config.StackPrefix + tc.ID
		if psID, err := client.FindPolicySetByName(ctx, psName); err != nil {
			leaks = append(leaks, fmt.Sprintf("policy set %s: lookup failed: %v", psName, err))
		} else if psID != "" {
			fmt.Printf("  [SWEEP] policy set %s\n", psName)
			if err := client.DeletePolicySet(ctx, psID); err != nil {
				leaks = append(leaks, fmt.Sprintf("policy set %s (%s): %v", psName, psID, err))
			}
		}
		if id, err := client.FindStackByName(ctx, stackName); err != nil {
			leaks = append(leaks, fmt.Sprintf("stack %s: lookup failed: %v", stackName, err))
		} else if id != "" {
			fmt.Printf("  [SWEEP] stack %s\n", stackName)
			if err := client.DeleteStack(ctx, id); err != nil {
				leaks = append(leaks, fmt.Sprintf("stack %s (%s): %v", stackName, id, err))
			}
		}
	}
	return leaks
}

func printStacksHeader(cfg *config.Config, count int) {
	fmt.Println()
	fmt.Println("══════════════════════════════════════════════════════════════════")
	fmt.Println("  cloud-runner — HCP Terraform Stacks track (plan-only)")
	fmt.Printf("  Host       : %s\n", cfg.Host)
	fmt.Printf("  Org        : %s\n", cfg.Org)
	fmt.Printf("  Project    : %s\n", cfg.StacksProject)
	fmt.Printf("  TF version : %s\n", cfg.StacksTFVersion)
	fmt.Printf("  Cleanup    : %v\n", cfg.Cleanup)
	fmt.Printf("  Run slots  : %d\n", cfg.Parallel)
	fmt.Printf("  Concurrency: %d\n", cfg.StacksParallel)
	fmt.Printf("  Timeout    : %dm\n", cfg.RunTimeoutMins)
	fmt.Printf("  Test cases : %d\n", count)
	fmt.Println("══════════════════════════════════════════════════════════════════")
}

func printStacksResults(results []*runner.TestResult) {
	fmt.Println()
	fmt.Println("──────────────────────────────────────────────────────────────────")
	fmt.Printf("  %-15s  %-8s  %-8s  %-8s\n", "TEST ID", "OVERALL", "EXP", "GOT")
	fmt.Println("──────────────────────────────────────────────────────────────────")
	for _, r := range results {
		overall := r.Overall()
		marker := "✓"
		if overall != runner.StatusPass {
			marker = "✗"
		}
		fmt.Printf("  %s %-13s  %-8s  %-8s  %-8s\n", marker, r.TestID, overall, r.Plan.Expected, r.Plan.Got)
		if r.FatalErr != nil {
			fmt.Printf("    ERROR: %v\n", r.FatalErr)
		}
		if r.Plan.Note != "" && !r.Plan.Match {
			fmt.Printf("    [STACK PLAN] %s\n", r.Plan.Note)
		}
		if r.StackID != "" && overall != runner.StatusPass {
			fmt.Printf("    Stack: %s\n", r.StackID)
		}
	}
	fmt.Println("──────────────────────────────────────────────────────────────────")
}
