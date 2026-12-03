package hcptf

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	tfe "github.com/hashicorp/go-tfe"
)

// ErrAWSCredentials marks a destroy that failed because the AWS credentials in
// the variable set are expired or invalid. Retrying cannot succeed until the
// credentials are refreshed.
var ErrAWSCredentials = errors.New("AWS credentials in the variable set are expired or invalid")

// DestroyAttempts is how many destroy runs teardown tries before giving up and
// keeping the workspace (and its state) so nothing is orphaned in AWS.
const DestroyAttempts = 3

// teardownAPI is the subset of Client that TeardownWorkspace needs; kept small
// so the teardown decision logic is unit-testable with a fake.
type teardownAPI interface {
	CancelActiveRuns(ctx context.Context, wsID string) error
	ManagedResourceCount(ctx context.Context, wsID string) (int, error)
	TriggerDestroyRun(ctx context.Context, wsID string) error
	SafeDeleteWorkspace(ctx context.Context, wsID string) error
}

// RunGate wraps a function that occupies an HCP run slot. Pass DirectGate when
// no concurrency cap applies.
type RunGate func(fn func() error) error

// DirectGate runs fn without any slot accounting.
func DirectGate(fn func() error) error { return fn() }

// TeardownWorkspace removes every AWS resource the workspace manages and then
// deletes the workspace. The workspace is deleted ONLY when its state is
// verifiably empty: if resources remain after DestroyAttempts, it is kept so
// its state can still be destroyed later (cloud-runner --purge). Deleting a
// workspace with resources in state would orphan them in AWS forever.
func TeardownWorkspace(ctx context.Context, api teardownAPI, wsID string, gate RunGate) error {
	return teardownWorkspace(ctx, api, wsID, gate, 10*time.Second)
}

func teardownWorkspace(ctx context.Context, api teardownAPI, wsID string, gate RunGate, retryWait time.Duration) error {
	// A run left active (timeout, interrupt, apply awaiting confirmation) holds
	// the workspace lock and would block the destroy run indefinitely.
	if err := api.CancelActiveRuns(ctx, wsID); err != nil {
		return fmt.Errorf("cancel active runs (workspace kept): %w", err)
	}

	var lastErr error
	for attempt := 1; attempt <= DestroyAttempts; attempt++ {
		n, err := api.ManagedResourceCount(ctx, wsID)
		if err != nil {
			lastErr = fmt.Errorf("read state: %w", err)
		} else if n == 0 {
			return safeDeleteWithRetry(ctx, api, wsID, retryWait)
		} else {
			lastErr = gate(func() error { return api.TriggerDestroyRun(ctx, wsID) })
			if lastErr == nil {
				continue // re-verify state immediately; back off only on failure
			}
			if errors.Is(lastErr, ErrAWSCredentials) {
				break // retrying with the same credentials cannot help
			}
		}
		if attempt < DestroyAttempts {
			if err := sleepCtx(ctx, retryWait); err != nil {
				return fmt.Errorf("teardown interrupted (workspace kept): %w", err)
			}
		}
	}

	if lastErr == nil {
		lastErr = errors.New("destroy reported success but resources remain in state")
	}
	n, err := api.ManagedResourceCount(ctx, wsID)
	if err == nil && n == 0 {
		return safeDeleteWithRetry(ctx, api, wsID, retryWait)
	}
	if err != nil {
		return fmt.Errorf("workspace kept, state unreadable: %w (last destroy error: %w)", err, lastErr)
	}
	return fmt.Errorf("workspace kept, %d resource(s) still in state: %w", n, lastErr)
}

// safeDeleteWithRetry uses HCP's safe-delete, which refuses to delete a
// workspace still managing resources — a server-side guard on top of our own
// state check. "Still processing" is transient right after a destroy.
func safeDeleteWithRetry(ctx context.Context, api teardownAPI, wsID string, retryWait time.Duration) error {
	var err error
	for i := 0; i < 6; i++ {
		err = api.SafeDeleteWorkspace(ctx, wsID)
		if err == nil || errors.Is(err, tfe.ErrResourceNotFound) {
			return nil
		}
		if !errors.Is(err, tfe.ErrWorkspaceStillProcessing) {
			break
		}
		if e := sleepCtx(ctx, retryWait); e != nil {
			return fmt.Errorf("safe delete interrupted: %w", e)
		}
	}
	return fmt.Errorf("safe delete workspace: %w", err)
}

func sleepCtx(ctx context.Context, d time.Duration) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(d):
		return nil
	}
}

// ---------------------------------------------------------------------------
// Client primitives
// ---------------------------------------------------------------------------

// SafeDeleteWorkspace deletes the workspace only if HCP confirms it manages no
// resources.
func (c *Client) SafeDeleteWorkspace(ctx context.Context, wsID string) error {
	return c.tfe.Workspaces.SafeDeleteByID(ctx, wsID)
}

// ManagedResourceCount downloads the workspace's current state and counts
// managed resource instances. A workspace that never produced state has 0.
// Reading the raw state avoids waiting on HCP's async resource processing.
func (c *Client) ManagedResourceCount(ctx context.Context, wsID string) (int, error) {
	sv, err := c.tfe.StateVersions.ReadCurrent(ctx, wsID)
	if errors.Is(err, tfe.ErrResourceNotFound) {
		return 0, nil
	}
	if err != nil {
		return 0, fmt.Errorf("reading current state version: %w", err)
	}
	if sv.DownloadURL == "" {
		return 0, fmt.Errorf("state version %s has no download URL", sv.ID)
	}
	raw, err := c.tfe.StateVersions.Download(ctx, sv.DownloadURL)
	if err != nil {
		return 0, fmt.Errorf("downloading state %s: %w", sv.ID, err)
	}
	return countManagedInstances(raw)
}

func countManagedInstances(raw []byte) (int, error) {
	var state struct {
		Resources []struct {
			Mode      string            `json:"mode"`
			Instances []json.RawMessage `json:"instances"`
		} `json:"resources"`
	}
	if err := json.Unmarshal(raw, &state); err != nil {
		return 0, fmt.Errorf("parsing state: %w", err)
	}
	n := 0
	for _, r := range state.Resources {
		if r.Mode == "managed" {
			n += len(r.Instances)
		}
	}
	return n, nil
}

// runIsFinal reports whether a run can no longer change state or hold the lock.
func runIsFinal(s tfe.RunStatus) bool {
	switch s {
	case tfe.RunApplied, tfe.RunPlannedAndFinished, tfe.RunErrored,
		tfe.RunCanceled, tfe.RunDiscarded, tfe.RunStatus("force_canceled"):
		return true
	}
	return false
}

// CancelActiveRuns stops every non-final run on the workspace: runs awaiting
// confirmation/override are discarded, executing ones canceled, and anything
// still alive after a grace period is force-canceled.
func (c *Client) CancelActiveRuns(ctx context.Context, wsID string) error {
	list, err := c.tfe.Runs.List(ctx, wsID, &tfe.RunListOptions{ListOptions: tfe.ListOptions{PageSize: 50}})
	if err != nil {
		return fmt.Errorf("listing runs: %w", err)
	}
	var active []string
	for _, run := range list.Items {
		if runIsFinal(run.Status) {
			continue
		}
		active = append(active, run.ID)
		// Discard works for runs parked awaiting action; cancel for executing ones.
		if err := c.tfe.Runs.Discard(ctx, run.ID, tfe.RunDiscardOptions{}); err != nil {
			_ = c.tfe.Runs.Cancel(ctx, run.ID, tfe.RunCancelOptions{})
		}
	}
	for _, id := range active {
		if _, err := c.waitForRunStatus(ctx, id, time.Now().Add(2*time.Minute), isFinalString); err == nil {
			continue
		}
		_ = c.tfe.Runs.ForceCancel(ctx, id, tfe.RunForceCancelOptions{})
		if _, err := c.waitForRunStatus(ctx, id, time.Now().Add(2*time.Minute), isFinalString); err != nil {
			return fmt.Errorf("run %s still active after force-cancel: %w", id, err)
		}
	}
	return nil
}

func isFinalString(s string) bool { return runIsFinal(tfe.RunStatus(s)) }

// classifyDestroyFailure turns a failed destroy run's logs into an error,
// flagging credential problems so callers stop retrying.
func classifyDestroyFailure(runID, status, logs string) error {
	for _, marker := range []string{"ExpiredToken", "InvalidClientTokenId", "SignatureDoesNotMatch",
		"UnrecognizedClientException", "security token included in the request is expired",
		"no valid credential sources"} {
		if strings.Contains(logs, marker) {
			return fmt.Errorf("destroy run %s %s: %w (%s)", runID, status, ErrAWSCredentials, marker)
		}
	}
	return fmt.Errorf("destroy run %s ended %s: %s", runID, status, truncateLines(logs, 5))
}

func truncateLines(s string, n int) string {
	lines := strings.Split(strings.TrimSpace(s), "\n")
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	return strings.Join(lines, " | ")
}
