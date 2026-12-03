package runner

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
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
