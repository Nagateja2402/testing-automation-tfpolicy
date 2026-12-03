package runner

import (
	"context"

	"cloud-runner/internal/hcptf"
)

type cloudClient interface {
	CreateWorkspace(ctx context.Context, name, projectID string) (string, error)
	FindWorkspaceByName(ctx context.Context, name string) (string, error)
	CreatePolicySet(ctx context.Context, name, testID, wsID string) (string, error)
	WaitPolicySetReady(ctx context.Context, psID string) error
	UploadConfig(ctx context.Context, wsID string, tarball []byte) (string, error)
	TriggerRun(ctx context.Context, wsID, cvID string, applyIfAllowed bool) (*hcptf.RunResult, error)
	DeletePolicySet(ctx context.Context, psID string) error
	FindPolicySetByName(ctx context.Context, name string) (string, error)

	// Teardown primitives (see hcptf.TeardownWorkspace).
	CancelActiveRuns(ctx context.Context, wsID string) error
	ManagedResourceCount(ctx context.Context, wsID string) (int, error)
	TriggerDestroyRun(ctx context.Context, wsID string) error
	SafeDeleteWorkspace(ctx context.Context, wsID string) error
}
