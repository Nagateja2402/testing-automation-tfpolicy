package runner

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"cloud-runner/internal/config"
	"cloud-runner/internal/hcptf"
	"cloud-runner/internal/index"
	"cloud-runner/internal/localrun"
	"cloud-runner/internal/testcase"
)

type recordingCloudClient struct {
	mu        sync.Mutex
	calls     []string
	resources int // managed resources in state; set by apply, cleared by destroy

	runErr     error
	destroyErr error
}

func (c *recordingCloudClient) record(call string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.calls = append(c.calls, call)
}

func (c *recordingCloudClient) CancelActiveRuns(_ context.Context, _ string) error {
	c.record("cancel-active-runs")
	return nil
}

func (c *recordingCloudClient) ManagedResourceCount(_ context.Context, _ string) (int, error) {
	c.record("count-resources")
	return c.resources, nil
}

func (c *recordingCloudClient) SafeDeleteWorkspace(_ context.Context, _ string) error {
	c.record("delete-workspace")
	return nil
}

func (c *recordingCloudClient) FindPolicySetByName(_ context.Context, _ string) (string, error) {
	return "", nil
}

func (c *recordingCloudClient) CreateWorkspace(_ context.Context, _, _ string) (string, error) {
	c.record("create-workspace")
	return "ws-1", nil
}

func (c *recordingCloudClient) FindWorkspaceByName(_ context.Context, _ string) (string, error) {
	c.record("find-workspace")
	return "", nil
}

func (c *recordingCloudClient) TriggerDestroyRun(_ context.Context, _ string) error {
	c.record("trigger-destroy-run")
	if c.destroyErr != nil {
		return c.destroyErr
	}
	c.resources = 0
	return nil
}

func (c *recordingCloudClient) CreatePolicySet(_ context.Context, _, _, _ string) (string, error) {
	c.record("create-policy-set")
	return "ps-1", nil
}

func (c *recordingCloudClient) WaitPolicySetReady(_ context.Context, _ string) error {
	c.record("wait-policy-set-ready")
	return nil
}

func (c *recordingCloudClient) UploadConfig(_ context.Context, _ string, _ []byte) (string, error) {
	c.record("upload-config")
	return "cv-1", nil
}

func (c *recordingCloudClient) TriggerRun(_ context.Context, _, _ string, _ bool) (*hcptf.RunResult, error) {
	c.record("trigger-run")
	if c.runErr != nil {
		return nil, c.runErr
	}
	c.resources = 1
	return &hcptf.RunResult{
		RunID:       "run-1",
		PlanStatus:  "applied",
		FinalStatus: "applied",
		PlanLog:     `{"@message":"Plan: 1 to add","changes":{"add":1,"change":0,"import":0,"remove":0,"operation":"plan"}}`,
		ApplyLog:    "Apply complete",
		PolicyLog:   "── Plan stage (passed): passed=1 advisory_failed=0 mandatory_failed=0 errored=0 unknown=0\n── Apply stage (passed): passed=1 advisory_failed=0 mandatory_failed=0 errored=0 unknown=0\n",
	}, nil
}

func (c *recordingCloudClient) DeletePolicySet(_ context.Context, _ string) error {
	c.record("delete-policy-set")
	return nil
}

func newTestRunner(client *recordingCloudClient, cleanup bool) *Runner {
	cfg := &config.Config{Cleanup: cleanup, Parallel: 1, TFPolicyBin: "tfpolicy"}
	r := newRunner(client, cfg, "project-1", "")
	r.local = &localrun.Runner{}
	return r
}

// Policy set must be detached BEFORE the destroy run (fixtures that deny
// deletes would otherwise block their own destroy), and the workspace deleted
// only after the destroy emptied its state.
func TestRunCleanupDetachesPolicyThenDestroysThenDeletes(t *testing.T) {
	client := &recordingCloudClient{}
	result := newTestRunner(client, true).Run(context.Background(), testCaseForCleanupTest(t))
	if result.FatalErr != nil {
		t.Fatalf("Run() FatalErr = %v", result.FatalErr)
	}
	deletePolicyAt := callIndex(client.calls, "delete-policy-set")
	destroyAt := callIndex(client.calls, "trigger-destroy-run")
	deleteWorkspaceAt := callIndex(client.calls, "delete-workspace")
	if deletePolicyAt == -1 || destroyAt == -1 || deleteWorkspaceAt == -1 {
		t.Fatalf("calls = %v; want delete policy set, destroy, delete workspace", client.calls)
	}
	if !(deletePolicyAt < destroyAt && destroyAt < deleteWorkspaceAt) {
		t.Fatalf("wrong order: %v", client.calls)
	}
	if len(result.Leaks) != 0 || !result.CleanupOK {
		t.Fatalf("leaks = %v, CleanupOK = %v", result.Leaks, result.CleanupOK)
	}
}

func TestRunNoCleanupKeepsEverything(t *testing.T) {
	client := &recordingCloudClient{}
	result := newTestRunner(client, false).Run(context.Background(), testCaseForCleanupTest(t))
	if result.FatalErr != nil {
		t.Fatalf("Run() FatalErr = %v", result.FatalErr)
	}
	for _, call := range []string{"delete-policy-set", "trigger-destroy-run", "delete-workspace"} {
		if callIndex(client.calls, call) != -1 {
			t.Fatalf("%s called with Cleanup=false: %v", call, client.calls)
		}
	}
}

// A failing run (timeout, API error, Ctrl-C) must still tear everything down.
func TestRunErrorStillTearsDown(t *testing.T) {
	client := &recordingCloudClient{runErr: errors.New("timeout waiting for run")}
	client.resources = 2 // partial apply left resources behind
	result := newTestRunner(client, true).Run(context.Background(), testCaseForCleanupTest(t))
	if result.FatalErr == nil {
		t.Fatal("want FatalErr")
	}
	if callIndex(client.calls, "trigger-destroy-run") == -1 || callIndex(client.calls, "delete-workspace") == -1 {
		t.Fatalf("calls = %v; want destroy + delete after run error", client.calls)
	}
}

// Canceled context (Ctrl-C) before the run: no run starts, cleanup still runs.
func TestRunCanceledContextStillCleansUp(t *testing.T) {
	client := &recordingCloudClient{}
	ctx, cancel := context.WithCancel(context.Background())
	r := newTestRunner(client, true)
	r.runSlots <- struct{}{} // all slots busy, so the run waits and sees ctx cancel
	cancel()
	go func() { time.Sleep(50 * time.Millisecond); <-r.runSlots }() // free slot for teardown
	result := r.Run(ctx, testCaseForCleanupTest(t))
	if !errors.Is(result.FatalErr, context.Canceled) {
		t.Fatalf("FatalErr = %v, want context.Canceled", result.FatalErr)
	}
	if callIndex(client.calls, "trigger-run") != -1 {
		t.Fatalf("run started after cancel: %v", client.calls)
	}
	if callIndex(client.calls, "delete-workspace") == -1 {
		t.Fatalf("workspace not cleaned up after cancel: %v", client.calls)
	}
}

func testCaseForCleanupTest(t *testing.T) testcase.TestCase {
	t.Helper()
	dir := t.TempDir()
	mainTF := `terraform { required_providers { aws = { source = "hashicorp/aws" } } }
provider "aws" { region = "us-east-1" }
resource "aws_s3_bucket" "main" { bucket = "example-cleanup-test" }
`
	if err := os.WriteFile(filepath.Join(dir, "main.tf"), []byte(mainTF), 0o644); err != nil {
		t.Fatalf("WriteFile(main.tf): %v", err)
	}
	return testcase.TestCase{
		ID:               "cleanup-order",
		Dir:              dir,
		HasMainTF:        true,
		ExpectPolicyTest: index.ExpectNA,
		ExpectPlan:       index.ExpectPass,
		ExpectApply:      index.ExpectPass,
	}
}

func callIndex(calls []string, target string) int {
	for i, call := range calls {
		if call == target {
			return i
		}
	}
	return -1
}
