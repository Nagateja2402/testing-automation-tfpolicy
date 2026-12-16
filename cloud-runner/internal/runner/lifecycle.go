package runner

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"cloud-runner/internal/config"
	"cloud-runner/internal/hcptf"
	"cloud-runner/internal/index"
	"cloud-runner/internal/testcase"
)

// writeLog writes content to <resultsDir>/<testID>.<suffix>.log.
func (r *Runner) writeLog(testID, suffix, content string) {
	if content == "" || r.resultsDir == "" {
		return
	}
	path := filepath.Join(r.resultsDir, testID+"."+suffix+".log")
	_ = os.WriteFile(path, []byte(content), 0o644)
}

// Run executes the full lifecycle for a single test case and returns its result.
func (r *Runner) Run(ctx context.Context, tc testcase.TestCase) *TestResult {
	return r.forCase().run(ctx, tc)
}

func (r *Runner) run(ctx context.Context, tc testcase.TestCase) *TestResult {
	start := time.Now()
	result := &TestResult{
		TestID: tc.ID,
		Plan:   PhaseResult{Expected: tc.ExpectPlan, Got: index.ExpectNA, Match: true},
		Apply:  PhaseResult{Expected: tc.ExpectApply, Got: index.ExpectNA, Match: true},
	}

	result.PolicyTest = r.local.RunPolicyTest(ctx, tc)

	wsName := config.WorkspacePrefix + tc.ID
	psName := config.PolicySetPrefix + tc.ID

	var wsID, psID string

	var err error
	wsID, err = r.client.CreateWorkspace(ctx, wsName, r.projectID)
	if err != nil && isNameConflict(err) {
		// Leftover from an interrupted run: tear it down safely (destroying
		// whatever it still manages) before reusing the name.
		fmt.Printf("  [WARN] workspace %s already exists — tearing down and retrying\n", wsName)
		if stalePS, _ := r.client.FindPolicySetByName(ctx, psName); stalePS != "" {
			_ = r.client.DeletePolicySet(context.Background(), stalePS) // detach so it cannot block the destroy
		}
		if staleID, lookupErr := r.client.FindWorkspaceByName(ctx, wsName); lookupErr == nil && staleID != "" {
			if tdErr := r.Teardown(staleID); tdErr != nil {
				result.Leaks = append(result.Leaks, fmt.Sprintf("stale workspace %s (%s): %v", wsName, staleID, tdErr))
			}
		}
		wsID, err = r.client.CreateWorkspace(ctx, wsName, r.projectID)
	}
	if err != nil {
		result.FatalErr = fmt.Errorf("create workspace: %w", err)
		result.Duration = time.Since(start)
		return result
	}

	// Single cleanup path for EVERY exit: success, expectation mismatch, API
	// error, run timeout, Ctrl-C and panics all unwind through here.
	defer func() {
		defer func() { result.Duration = time.Since(start) }()
		if !r.cfg.Cleanup {
			// Kept for inspection, including any AWS resources; --purge removes them.
			return
		}
		result.CleanupOK = true
		// Detach the policy set first: many fixtures deny/error on delete
		// (OP-DEL/OP-ERR/OP-INF suites) and would block their own destroy run.
		if psID != "" {
			if e := r.client.DeletePolicySet(context.Background(), psID); e != nil {
				result.Leaks = append(result.Leaks, fmt.Sprintf("policy set %s (%s): %v", psName, psID, e))
				result.CleanupOK = false
			}
		}
		if e := r.Teardown(wsID); e != nil {
			result.Leaks = append(result.Leaks, fmt.Sprintf("workspace %s (%s): %v", wsName, wsID, e))
			result.CleanupOK = false
		}
	}()

	psID, err = r.client.CreatePolicySet(ctx, psName, tc.ID, wsID)
	if err != nil {
		result.FatalErr = fmt.Errorf("create policy set: %w", err)
		return result
	}

	if err := r.client.WaitPolicySetReady(ctx, psID); err != nil {
		result.FatalErr = fmt.Errorf("waiting for policy set ready: %w", err)
		return result
	}

	tarball, err := tc.ConfigTarball()
	if err != nil {
		result.FatalErr = fmt.Errorf("build config tarball: %w", err)
		return result
	}

	cvID, err := r.client.UploadConfig(ctx, wsID, tarball)
	if err != nil {
		result.FatalErr = fmt.Errorf("upload config: %w", err)
		return result
	}

	needsApply := tc.ExpectApply != index.ExpectNA
	var runResult *hcptf.RunResult
	err = r.withRunSlot(ctx, func() error {
		var runErr error
		runResult, runErr = r.client.TriggerRun(ctx, wsID, cvID, needsApply)
		return runErr
	})
	if runResult != nil {
		result.RunID = runResult.RunID
	}
	if err != nil {
		result.FatalErr = fmt.Errorf("trigger run: %w", err)
		return result
	}
	if runResult.Err != nil {
		result.Plan.Note = fmt.Sprintf("run error: %v", runResult.Err)
	}

	r.writeLog(tc.ID, "cloud_plan", runResult.PlanLog)
	r.writeLog(tc.ID, "cloud_apply", runResult.ApplyLog)
	r.writeLog(tc.ID, "cloud_policy", runResult.PolicyLog)

	if tc.ExpectPlan != index.ExpectNA {
		got := classifyPlanOutcome(runResult)
		result.Plan.Got = got
		result.Plan.Match = expectationMet(tc.ExpectPlan, got, runResult.PlanLog)
		if !result.Plan.Match {
			result.Plan.Note = truncate(runResult.PlanLog, 5)
		}
	}

	if needsApply {
		got := classifyApplyOutcome(runResult)
		result.Apply.Got = got
		result.Apply.Match = expectationMet(tc.ExpectApply, got, runResult.ApplyLog+runResult.PlanLog)
		if !result.Apply.Match {
			result.Apply.Note = truncate(runResult.ApplyLog, 5)
		}
	}

	return result
}

// ---------------------------------------------------------------------------
// Stacks track
// ---------------------------------------------------------------------------

// stacksClient is the part of the HCP client the Stacks track needs. It is
// separate from cloudClient so the workspace track and its fakes are untouched.
type stacksClient interface {
	CreateStack(ctx context.Context, name, projectID string) (string, error)
	FindStackByName(ctx context.Context, name string) (string, error)
	DeleteStack(ctx context.Context, stackID string) error
	CreateStackPolicySet(ctx context.Context, name, testID, stackID string) (string, error)
	WaitPolicySetReady(ctx context.Context, psID string) error
	UploadStackConfig(ctx context.Context, stackID string, tarball []byte) (string, error)
	WaitStackPlan(ctx context.Context, stackID, configID string, timeout time.Duration) (*hcptf.StackResult, error)
	FindPolicySetByName(ctx context.Context, name string) (string, error)
	DeletePolicySet(ctx context.Context, psID string) error
}

// WithStacks enables the Stacks track: projectID is the project Stacks are
// created in. It reports false when the client does not support Stacks.
func (r *Runner) WithStacks(projectID string) bool {
	sc, ok := r.client.(stacksClient)
	if !ok {
		return false
	}
	r.stacks, r.stacksProjectID = sc, projectID
	return true
}

// classifyStackEvaluation maps a Stack policy evaluation to PASS/FAIL/UNKNOWN
// like classifyPolicyStage does for workspaces: a mandatory failure (Stacks
// cannot override, so overridable counts too) or an errored policy or
// evaluation is FAIL; advisory failures do not block.
func classifyStackEvaluation(ev *hcptf.StackEvaluation) string {
	if ev == nil {
		return StatusError
	}
	if ev.MandatoryFailed > 0 || ev.MandatoryOverridableFailed > 0 || ev.Errored > 0 || ev.Error != "" || ev.Status == "errored" {
		return index.ExpectFail
	}
	if ev.Unknown > 0 || ev.Status == "unknown" {
		return index.ExpectUnknown
	}
	return index.ExpectPass
}

// RunStacks deploys the test's main.tf as a speculative Stack plan with the
// test's policies attached to the Stack and compares the plan-stage policy
// verdict with the stacks_plan expectation. Nothing is applied.
func (r *Runner) RunStacks(ctx context.Context, tc testcase.TestCase) *TestResult {
	return r.forCase().runStacks(ctx, tc)
}

func (r *Runner) runStacks(ctx context.Context, tc testcase.TestCase) *TestResult {
	start := time.Now()
	result := &TestResult{
		TestID: tc.ID,
		Plan:   PhaseResult{Expected: tc.ExpectStacksPlan, Got: index.ExpectNA},
		Apply:  PhaseResult{Expected: index.ExpectNA, Got: index.ExpectNA, Match: true},
	}
	defer func() { result.Duration = time.Since(start) }()

	if r.stacks == nil {
		result.FatalErr = fmt.Errorf("stacks track not enabled for this client")
		return result
	}

	stackName := config.StackPrefix + tc.ID
	psName := config.StackPolicySetPrefix + tc.ID

	archive, err := tc.StackTarball(r.cfg.StacksTFVersion)
	if err != nil {
		result.FatalErr = fmt.Errorf("build stack configuration: %w", err)
		return result
	}

	// Leftovers of an interrupted run: policy set first, then the Stack.
	if id, _ := r.stacks.FindPolicySetByName(ctx, psName); id != "" {
		_ = r.stacks.DeletePolicySet(context.Background(), id)
	}
	if id, _ := r.stacks.FindStackByName(ctx, stackName); id != "" {
		_ = r.stacks.DeleteStack(context.Background(), id)
	}

	stackID, err := r.stacks.CreateStack(ctx, stackName, r.stacksProjectID)
	if err != nil {
		result.FatalErr = err
		return result
	}
	result.StackID = stackID

	var psID string
	// Single cleanup path for every exit (see Run).
	defer func() {
		if !r.cfg.Cleanup {
			return
		}
		result.CleanupOK = true
		bg := context.Background()
		if psID == "" {
			psID, _ = r.stacks.FindPolicySetByName(bg, psName) // created but creation call failed
		}
		if psID != "" {
			if e := r.stacks.DeletePolicySet(bg, psID); e != nil {
				result.Leaks = append(result.Leaks, fmt.Sprintf("policy set %s (%s): %v", psName, psID, e))
				result.CleanupOK = false
			}
		}
		if e := r.stacks.DeleteStack(bg, stackID); e != nil {
			result.Leaks = append(result.Leaks, fmt.Sprintf("stack %s (%s): %v", stackName, stackID, e))
			result.CleanupOK = false
		}
	}()

	psID, err = r.stacks.CreateStackPolicySet(ctx, psName, tc.ID, stackID)
	if err != nil {
		result.FatalErr = fmt.Errorf("create policy set: %w", err)
		return result
	}
	if err := r.stacks.WaitPolicySetReady(ctx, psID); err != nil {
		result.FatalErr = fmt.Errorf("waiting for policy set ready: %w", err)
		return result
	}
	configID, err := r.stacks.UploadStackConfig(ctx, stackID, archive)
	if err != nil {
		result.FatalErr = err
		return result
	}

	var res *hcptf.StackResult
	err = r.withRunSlot(ctx, func() error {
		var e error
		res, e = r.stacks.WaitStackPlan(ctx, stackID, configID, time.Duration(r.cfg.RunTimeoutMins)*time.Minute)
		return e
	})
	if err != nil {
		result.FatalErr = fmt.Errorf("stack plan: %w", err)
		return result
	}
	if res.ConfigStatus != "completed" {
		result.FatalErr = fmt.Errorf("stack configuration %s: %s", res.ConfigStatus, res.ConfigDiagnostics)
		return result
	}

	r.writeLog(tc.ID, "stack_policy", res.PolicyJSON)

	got := classifyStackEvaluation(res.Evaluation)
	result.Plan.Got = got
	result.Plan.Match = expectationMet(tc.ExpectStacksPlan, got, strings.Join(res.Messages, "\n"))
	if !result.Plan.Match {
		ev := res.Evaluation
		result.Plan.Note = fmt.Sprintf("evaluation %s: status=%s passed=%d advisory_failed=%d mandatory_failed=%d overridable_failed=%d errored=%d unknown=%d run=%s %s %s",
			ev.ID, ev.Status, ev.Passed, ev.AdvisoryFailed, ev.MandatoryFailed, ev.MandatoryOverridableFailed, ev.Errored, ev.Unknown,
			res.RunStatus, ev.Error, truncate(strings.Join(res.Messages, "; "), 3))
	}
	return result
}
