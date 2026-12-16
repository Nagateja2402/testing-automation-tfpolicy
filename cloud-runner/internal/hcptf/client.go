// Package hcptf provides a thin client over the go-tfe SDK for the
// specific operations cloud-runner needs.
package hcptf

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	tfe "github.com/hashicorp/go-tfe"

	"cloud-runner/internal/config"
)

// Client wraps the go-tfe client with helpers scoped to cloud-runner.
type Client struct {
	tfe  *tfe.Client
	http *http.Client // retrying client shared by go-tfe and raw API calls
	cfg  *config.Config
}

// New creates a configured TFE client with its own HTTP connection pool.
// Every request, through go-tfe or raw, goes through retryTransport, so
// rate limiting (429) and transient server/network errors are retried with
// backoff instead of failing the caller. Call New once per test case so test
// cases do not share connections or retry state.
func New(cfg *config.Config) (*Client, error) {
	httpClient := newRetryHTTPClient()
	tfeConfig := &tfe.Config{
		Address:           fmt.Sprintf("https://%s", cfg.Host),
		Token:             cfg.Token,
		HTTPClient:        httpClient,
		RetryServerErrors: true,
	}
	var c *tfe.Client
	var err error
	for attempt := 1; attempt <= 3; attempt++ { // NewClient makes an API call
		if c, err = tfe.NewClient(tfeConfig); err == nil {
			break
		}
		time.Sleep(time.Duration(attempt) * 2 * time.Second)
	}
	if err != nil {
		return nil, fmt.Errorf("creating TFE client: %w", err)
	}
	return &Client{tfe: c, http: httpClient, cfg: cfg}, nil
}

// LookupProjectID returns the ID of the named project inside the org.
func (c *Client) LookupProjectID(ctx context.Context) (string, error) {
	list, err := c.tfe.Projects.List(ctx, c.cfg.Org, &tfe.ProjectListOptions{
		Name: c.cfg.Project,
	})
	if err != nil {
		return "", fmt.Errorf("listing projects: %w", err)
	}
	for _, p := range list.Items {
		if p.Name == c.cfg.Project {
			return p.ID, nil
		}
	}
	return "", fmt.Errorf("project %q not found in org %q", c.cfg.Project, c.cfg.Org)
}

// ---------------------------------------------------------------------------
// Workspace
// ---------------------------------------------------------------------------

func (c *Client) CreateWorkspace(ctx context.Context, name, projectID string) (string, error) {
	tfVer := c.cfg.TFVersion
	ws, err := c.tfe.Workspaces.Create(ctx, c.cfg.Org, tfe.WorkspaceCreateOptions{
		Name:             tfe.String(name),
		ExecutionMode:    tfe.String("remote"),
		TerraformVersion: tfe.String(tfVer),
		AutoApply:        tfe.Bool(true),
		Project: &tfe.Project{
			ID: projectID,
		},
	})
	if err != nil {
		if !isTFVersionError(err) {
			return "", fmt.Errorf("creating workspace %s: %w", name, err)
		}
		alphaVer, resolveErr := c.resolveAlphaTFVersion(ctx)
		if resolveErr != nil {
			return "", fmt.Errorf("creating workspace %s: version %s unavailable and alpha lookup failed: %w", name, tfVer, resolveErr)
		}
		fmt.Printf("  [WARN] TF version %s not available, falling back to latest alpha: %s\n", tfVer, alphaVer)
		ws, err = c.tfe.Workspaces.Create(ctx, c.cfg.Org, tfe.WorkspaceCreateOptions{
			Name:             tfe.String(name),
			ExecutionMode:    tfe.String("remote"),
			TerraformVersion: tfe.String(alphaVer),
			AutoApply:        tfe.Bool(true),
			Project: &tfe.Project{
				ID: projectID,
			},
		})
		if err != nil {
			return "", fmt.Errorf("creating workspace %s: %w", name, err)
		}
	}
	return ws.ID, nil
}

func isTFVersionError(err error) bool {
	return err != nil && strings.Contains(err.Error(), "does not resolve to a version")
}

// resolveAlphaTFVersion queries the admin terraform-versions endpoint and
// returns the version string of the newest enabled alpha build available on
// the instance.  Alpha builds are identified by "alpha" in the version string.
func (c *Client) resolveAlphaTFVersion(ctx context.Context) (string, error) {
	type tfVersion struct {
		Version string `json:"version"`
		Enabled bool   `json:"enabled"`
	}
	type responseDoc struct {
		Data []struct {
			Attributes tfVersion `json:"attributes"`
		} `json:"data"`
		Links struct {
			Next interface{} `json:"next"`
		} `json:"links"`
	}

	apiBase := fmt.Sprintf("https://%s/api/v2/admin/terraform-versions", c.cfg.Host)
	var best string

	pageURL := apiBase + "?page[size]=100"
	for pageURL != "" {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, pageURL, nil)
		if err != nil {
			return "", fmt.Errorf("building admin terraform-versions request: %w", err)
		}
		req.Header.Set("Authorization", "Bearer "+c.cfg.Token)
		req.Header.Set("Content-Type", "application/vnd.api+json")

		resp, err := c.http.Do(req)
		if err != nil {
			return "", fmt.Errorf("listing terraform versions: %w", err)
		}
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()

		if resp.StatusCode != http.StatusOK {
			return "", fmt.Errorf("listing terraform versions: HTTP %d: %s", resp.StatusCode, string(body))
		}

		var doc responseDoc
		if err := json.Unmarshal(body, &doc); err != nil {
			return "", fmt.Errorf("parsing terraform versions response: %w", err)
		}

		for _, item := range doc.Data {
			v := item.Attributes
			if !v.Enabled || !strings.Contains(v.Version, "alpha") {
				continue
			}
			if best == "" || v.Version > best {
				best = v.Version
			}
		}

		pageURL = ""
		if doc.Links.Next != nil {
			if next, ok := doc.Links.Next.(string); ok && next != "" {
				pageURL = next
			}
		}
	}

	if best == "" {
		return "", fmt.Errorf("no enabled alpha Terraform version found on %s", c.cfg.Host)
	}
	return best, nil
}

// DeleteWorkspace removes the workspace by ID.
func (c *Client) DeleteWorkspace(ctx context.Context, wsID string) error {
	return c.tfe.Workspaces.DeleteByID(ctx, wsID)
}

// FindWorkspaceByName returns the ID of the first workspace matching the given
// name in the configured org. Returns ("", nil) when no match is found.
func (c *Client) FindWorkspaceByName(ctx context.Context, name string) (string, error) {
	ws, err := c.tfe.Workspaces.Read(ctx, c.cfg.Org, name)
	if err != nil {
		return "", err
	}
	return ws.ID, nil
}

// ---------------------------------------------------------------------------
// Policy Set (VCS-backed)
// ---------------------------------------------------------------------------

// CreatePolicySet creates a VCS-backed tfpolicy policy set scoped to a single
// workspace. Each test case has its policy files under tests/<testID>/ inside
// the repo, matching the layout of this repository (testing-automation-tfpolicy).
//
// The go-tfe SDK does not support the tfpolicy kind or evaluation-stages, so
// this method uses raw JSON:API HTTP calls throughout.
//
// Note: the staging API returns HTTP 500 from TfPolicySetArchiveCreator even
// when the policy set is successfully created. We recover by searching for the
// set by name after a 5xx.
func (c *Client) CreatePolicySet(ctx context.Context, name, testID, wsID string) (string, error) {
	return c.createPolicySet(ctx, name, testID, "workspaces", wsID, []string{"at_plan", "at_apply"}, false)
}

// CreateStackPolicySet is CreatePolicySet for the Stacks track: the same
// VCS-backed policy set (policies from tests/<testID>/ of the VCS repo), attached
// to a Stack. Stacks evaluate policies at plan only.
func (c *Client) CreateStackPolicySet(ctx context.Context, name, testID, stackID string) (string, error) {
	return c.createPolicySet(ctx, name, testID, "stacks", stackID, []string{"at_plan"}, false)
}

// createPolicySet creates the VCS-backed policy set attached to one workspace
// or Stack (scope is the relationship name: "workspaces" or "stacks").
func (c *Client) createPolicySet(ctx context.Context, name, testID, scope, scopeID string, stages []string, retried bool) (string, error) {
	payload := map[string]interface{}{
		"data": map[string]interface{}{
			"type": "policy-sets",
			"attributes": map[string]interface{}{
				"name":   name,
				"kind":   "tfpolicy",
				"global": false,
				"vcs-repo": map[string]interface{}{
					"identifier":     c.cfg.VCSRepo,
					"branch":         c.cfg.VCSBranch,
					"oauth-token-id": c.cfg.OAuthTokenID,
				},
				// Policy files live under tests/<testID>/ in this repo.
				"policies-path":       "tests/" + testID,
				"evaluation-stages":   stages,
				"policy-tool-version": "latest",
			},
			"relationships": map[string]interface{}{
				scope: map[string]interface{}{
					"data": []map[string]string{
						{"type": scope, "id": scopeID},
					},
				},
			},
		},
	}

	body, err := json.Marshal(payload)
	if err != nil {
		return "", fmt.Errorf("marshaling policy set request: %w", err)
	}

	apiURL := fmt.Sprintf("https://%s/api/v2/organizations/%s/policy-sets", c.cfg.Host, c.cfg.Org)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, apiURL, bytes.NewReader(body))
	if err != nil {
		return "", fmt.Errorf("building policy set request: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+c.cfg.Token)
	req.Header.Set("Content-Type", "application/vnd.api+json")

	resp, err := c.http.Do(req)
	if err != nil {
		return "", fmt.Errorf("creating policy set %s: %w", name, err)
	}
	defer resp.Body.Close()
	respBody, _ := io.ReadAll(resp.Body)

	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		var result struct {
			Data struct {
				ID string `json:"id"`
			} `json:"data"`
		}
		if err := json.Unmarshal(respBody, &result); err != nil {
			return "", fmt.Errorf("parsing policy set response: %w", err)
		}
		return result.Data.ID, nil
	}

	if resp.StatusCode >= 500 {
		// Staging crashes in TfPolicySetArchiveCreator even when the set IS
		// created. Recover by looking it up by name.
		psID, err := c.findPolicySetByName(ctx, name)
		if err != nil || psID == "" {
			return "", fmt.Errorf("creating policy set %s: HTTP %d: %s", name, resp.StatusCode, string(respBody))
		}
		fmt.Printf("  [WARN] policy set HTTP %d but found as %s — continuing\n", resp.StatusCode, psID)
		return psID, nil
	}

	// A leftover policy set from a prior interrupted run collides by name (422).
	if resp.StatusCode == http.StatusUnprocessableEntity && isNameConflictMsg(string(respBody)) && !retried {
		if staleID, lookupErr := c.findPolicySetByName(ctx, name); lookupErr == nil && staleID != "" {
			fmt.Printf("  [WARN] policy set %s already exists — deleting and retrying\n", name)
			_ = c.DeletePolicySet(ctx, staleID)
			return c.createPolicySet(ctx, name, testID, scope, scopeID, stages, true)
		}
	}

	return "", fmt.Errorf("creating policy set %s: HTTP %d: %s", name, resp.StatusCode, string(respBody))
}

// FindPolicySetByName returns the ID of the named policy set, or "" if absent.
func (c *Client) FindPolicySetByName(ctx context.Context, name string) (string, error) {
	return c.findPolicySetByName(ctx, name)
}

// findPolicySetByName searches the org for a policy set with the given name.
func (c *Client) findPolicySetByName(ctx context.Context, name string) (string, error) {
	apiURL := fmt.Sprintf("https://%s/api/v2/organizations/%s/policy-sets?page%%5Bsize%%5D=100", c.cfg.Host, c.cfg.Org)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, apiURL, nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("Authorization", "Bearer "+c.cfg.Token)
	resp, err := c.http.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	var result struct {
		Data []struct {
			ID         string `json:"id"`
			Attributes struct {
				Name string `json:"name"`
			} `json:"attributes"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &result); err != nil {
		return "", err
	}
	for _, ps := range result.Data {
		if ps.Attributes.Name == name {
			return ps.ID, nil
		}
	}
	return "", nil
}

// WaitPolicySetReady polls the policy set's current version until it reaches
// status "ready" (VCS ingestion complete) or errors.
func (c *Client) WaitPolicySetReady(ctx context.Context, psID string) error {
	deadline := time.Now().Add(3 * time.Minute)
	for {
		if time.Now().After(deadline) {
			return fmt.Errorf("timed out waiting for policy set %s to be ready", psID)
		}

		apiURL := fmt.Sprintf("https://%s/api/v2/policy-sets/%s?include=current_version", c.cfg.Host, psID)
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, apiURL, nil)
		if err != nil {
			return err
		}
		req.Header.Set("Authorization", "Bearer "+c.cfg.Token)

		resp, err := c.http.Do(req)
		if err != nil {
			return err
		}
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()

		var result struct {
			Included []struct {
				Type       string `json:"type"`
				Attributes struct {
					Status string `json:"status"`
					Error  string `json:"error"`
				} `json:"attributes"`
			} `json:"included"`
		}
		if err := json.Unmarshal(body, &result); err != nil {
			return fmt.Errorf("parsing policy set status: %w", err)
		}

		for _, inc := range result.Included {
			if inc.Type == "policy-set-versions" {
				switch inc.Attributes.Status {
				case "ready":
					return nil
				case "errored":
					return fmt.Errorf("policy set %s ingestion errored: %s", psID, inc.Attributes.Error)
				}
			}
		}

		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(5 * time.Second):
		}
	}
}

// DeletePolicySet removes a policy set by ID.
func (c *Client) DeletePolicySet(ctx context.Context, psID string) error {
	return c.tfe.PolicySets.Delete(ctx, psID)
}

// ---------------------------------------------------------------------------
// Purge — bulk delete all regtest workspaces and policy sets
// ---------------------------------------------------------------------------

// RegtestResource is a workspace or policy set created by cloud-runner.
type RegtestResource struct {
	ID   string
	Name string
}

// ListRegtestWorkspaces returns all workspaces in the org whose name starts
// with config.WorkspacePrefix ("regtest-").
func (c *Client) ListRegtestWorkspaces(ctx context.Context) ([]RegtestResource, error) {
	var found []RegtestResource
	opts := &tfe.WorkspaceListOptions{
		ListOptions: tfe.ListOptions{PageSize: 100},
	}
	for {
		page, err := c.tfe.Workspaces.List(ctx, c.cfg.Org, opts)
		if err != nil {
			return nil, fmt.Errorf("listing workspaces: %w", err)
		}
		for _, ws := range page.Items {
			if strings.HasPrefix(ws.Name, config.WorkspacePrefix) {
				found = append(found, RegtestResource{ID: ws.ID, Name: ws.Name})
			}
		}
		if page.NextPage == 0 {
			break
		}
		opts.PageNumber = page.NextPage
	}
	return found, nil
}

// ListRegtestPolicySets returns all policy sets in the org whose name starts
// with config.PolicySetPrefix ("regtest-polset-").
func (c *Client) ListRegtestPolicySets(ctx context.Context) ([]RegtestResource, error) {
	var found []RegtestResource
	opts := &tfe.PolicySetListOptions{
		ListOptions: tfe.ListOptions{PageSize: 100},
	}
	for {
		page, err := c.tfe.PolicySets.List(ctx, c.cfg.Org, opts)
		if err != nil {
			return nil, fmt.Errorf("listing policy sets: %w", err)
		}
		for _, ps := range page.Items {
			if strings.HasPrefix(ps.Name, config.PolicySetPrefix) {
				found = append(found, RegtestResource{ID: ps.ID, Name: ps.Name})
			}
		}
		if page.NextPage == 0 {
			break
		}
		opts.PageNumber = page.NextPage
	}
	return found, nil
}

// PurgeResult summarises the outcome of a purge operation.
type PurgeResult struct {
	PolicySetsDeleted int
	WorkspacesDeleted int
	PolicySetErrors   []string
	WorkspaceErrors   []string
	StacksDeleted     int
	StackErrors       []string
}

// PurgeAll deletes every regtest workspace and policy set found in the org.
// Policy sets are deleted first so that workspaces are no longer associated
// with them before workspace deletion is attempted.
func (c *Client) PurgeAll(ctx context.Context) (*PurgeResult, error) {
	result := &PurgeResult{}

	policySets, err := c.ListRegtestPolicySets(ctx)
	if err != nil {
		return result, err
	}
	workspaces, err := c.ListRegtestWorkspaces(ctx)
	if err != nil {
		return result, err
	}

	// Delete policy sets first.
	for _, ps := range policySets {
		if err := c.DeletePolicySet(ctx, ps.ID); err != nil {
			result.PolicySetErrors = append(result.PolicySetErrors,
				fmt.Sprintf("%s (%s): %v", ps.Name, ps.ID, err))
		} else {
			result.PolicySetsDeleted++
		}
	}

	// Destroy, verify the state is empty, then safe-delete each workspace.
	// Workspaces that still manage resources are kept and reported.
	for _, ws := range workspaces {
		fmt.Printf("  [TEARDOWN] %s\n", ws.Name)
		if err := TeardownWorkspace(ctx, c, ws.ID, DirectGate); err != nil {
			result.WorkspaceErrors = append(result.WorkspaceErrors,
				fmt.Sprintf("%s (%s): %v", ws.Name, ws.ID, err))
		} else {
			result.WorkspacesDeleted++
		}
	}

	// Stacks (speculative plans only, so nothing is deployed).
	stacks, err := c.ListRegtestStacks(ctx)
	if err != nil {
		return result, err
	}
	for _, s := range stacks {
		if err := c.DeleteStack(ctx, s.ID); err != nil {
			result.StackErrors = append(result.StackErrors, fmt.Sprintf("%s (%s): %v", s.Name, s.ID, err))
		} else {
			result.StacksDeleted++
		}
	}

	return result, nil
}

// ---------------------------------------------------------------------------
// Configuration Version
// ---------------------------------------------------------------------------

// UploadConfig creates a configuration version, uploads the tarball, and
// returns the CV ID. It waits until the CV status becomes "uploaded".
func (c *Client) UploadConfig(ctx context.Context, wsID string, tarball []byte) (string, error) {
	cv, err := c.tfe.ConfigurationVersions.Create(ctx, wsID, tfe.ConfigurationVersionCreateOptions{
		AutoQueueRuns: tfe.Bool(false),
	})
	if err != nil {
		return "", fmt.Errorf("creating configuration version: %w", err)
	}

	if cv.UploadURL == "" {
		return "", fmt.Errorf("configuration version %s has no upload URL", cv.ID)
	}

	// PUT tarball to the archivist upload URL.
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, cv.UploadURL,
		bytes.NewReader(tarball))
	if err != nil {
		return cv.ID, err
	}
	req.Header.Set("Content-Type", "application/octet-stream")
	resp, err := c.http.Do(req)
	if err != nil {
		return cv.ID, fmt.Errorf("uploading config tarball: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		body, _ := io.ReadAll(resp.Body)
		return cv.ID, fmt.Errorf("upload returned HTTP %d: %s", resp.StatusCode, string(body))
	}

	// Poll until uploaded.
	deadline := time.Now().Add(2 * time.Minute)
	for time.Now().Before(deadline) {
		read, err := c.tfe.ConfigurationVersions.Read(ctx, cv.ID)
		if err != nil {
			// Fallback: a failed status read (rate limit outliving the
			// transport retries, blip) is retried until the deadline.
			if ctx.Err() != nil {
				return cv.ID, ctx.Err()
			}
			fmt.Printf("  [RETRY] reading configuration version %s: %v\n", cv.ID, err)
			time.Sleep(3 * time.Second)
			continue
		}
		cv = read
		if cv.Status == tfe.ConfigurationUploaded {
			return cv.ID, nil
		}
		if cv.Status == tfe.ConfigurationErrored {
			return cv.ID, fmt.Errorf("configuration version %s errored: %s", cv.ID, cv.ErrorMessage)
		}
		select {
		case <-ctx.Done():
			return cv.ID, ctx.Err()
		case <-time.After(3 * time.Second):
		}
	}
	return cv.ID, fmt.Errorf("timed out waiting for configuration version %s to upload", cv.ID)
}

// ---------------------------------------------------------------------------
// Run lifecycle
// ---------------------------------------------------------------------------

// RunResult holds the outcome of a plan or apply phase.
type RunResult struct {
	// RunID is the TFE run ID.
	RunID string

	// FinalStatus is the terminal run status after apply (e.g. "applied", "errored").
	// When apply was not attempted, this equals PlanStatus.
	FinalStatus string

	// PlanStatus is the plan-terminal status captured before apply confirmation.
	// Use this to evaluate the plan phase; FinalStatus may be overwritten by apply.
	PlanStatus string

	// PolicyPassed is true when no hard-mandatory policy blocked the phase.
	PolicyPassed bool

	// PolicyHasUnknowns is true when the plan log contains unknown-condition warnings.
	PolicyHasUnknowns bool

	// PlanLog is the raw plan log text (truncated to 500 lines).
	PlanLog string

	// ApplyLog is the raw apply log text (truncated to 500 lines).
	ApplyLog string

	// PolicyLog is the concatenated output from all policy checks for the run.
	PolicyLog string

	// Err is set when an unexpected error occurred (not a policy denial).
	Err error
}

// TriggerRun creates a new run for the given workspace + config version,
// waits for it to reach a terminal plan state, then conditionally confirms apply.
// applyIfAllowed controls whether apply is confirmed after plan passes.
func (c *Client) TriggerRun(ctx context.Context, wsID, cvID string, applyIfAllowed bool) (*RunResult, error) {
	run, err := c.tfe.Runs.Create(ctx, tfe.RunCreateOptions{
		Message:              tfe.String("cloud-runner regression test"),
		Workspace:            &tfe.Workspace{ID: wsID},
		ConfigurationVersion: &tfe.ConfigurationVersion{ID: cvID},
		AutoApply:            tfe.Bool(true),
	})
	if err != nil {
		return nil, fmt.Errorf("creating run: %w", err)
	}

	result := &RunResult{RunID: run.ID}
	timeout := time.Duration(c.cfg.RunTimeoutMins) * time.Minute
	deadline := time.Now().Add(timeout)

	// Wait for plan-terminal state.
	planStatus, err := c.waitForRunStatus(ctx, run.ID, deadline, isPlanTerminal)
	if err != nil {
		result.Err = err
		result.FinalStatus = planStatus
		result.PlanStatus = planStatus
		return result, nil
	}
	result.FinalStatus = planStatus
	result.PlanStatus = planStatus

	// Fetch plan log regardless of status.
	if planID, err := c.planIDForRun(ctx, run.ID); err == nil {
		planLog, _ := c.fetchPlanLog(ctx, planID)
		result.PlanLog = planLog
		result.PolicyPassed, result.PolicyHasUnknowns = analyzeLog(planLog)
	}

	// Fetch policy check logs (one per policy set attached to the run).
	result.PolicyLog = c.fetchPolicyCheckLogs(ctx, run.ID)

	// If plan ended with a hard policy failure (errored with DenyResult), stop here.
	if planStatus == string(tfe.RunErrored) && !result.PolicyPassed {
		return result, nil
	}

	// A mandatory_overridable denial parks the run at policy_override awaiting a
	// manual override that never comes here. Confirming apply on it would hang
	// until the run timeout, so treat a blocked plan as terminal and stop.
	if planPolicyBlocked(result.PolicyLog) {
		return result, nil
	}

	// If plan passed and caller wants apply, wait for apply to complete.
	// With AutoApply: true, the run automatically proceeds to apply after plan
	// succeeds, so we skip manual confirmation and go straight to waiting.
	if applyIfAllowed && (isPlanPassedStatus(planStatus) || isApplyInProgress(planStatus)) {
		// Only manually confirm if the run is still waiting for confirmation.
		// When AutoApply is enabled, the run auto-transitions to apply states,
		// so we skip the manual Apply call.
		if isPlanPassedStatus(planStatus) && !isApplyInProgress(planStatus) {
			fmt.Printf("  [INFO] Run %s at status %s - manually confirming apply\n", run.ID, planStatus)
			if err := c.tfe.Runs.Apply(ctx, run.ID, tfe.RunApplyOptions{
				Comment: tfe.String("cloud-runner auto-apply"),
			}); err != nil {
				fmt.Printf("  [ERROR] Failed to confirm apply for run %s: %v\n", run.ID, err)
				result.Err = fmt.Errorf("confirming apply: %w", err)
				return result, nil
			}
			fmt.Printf("  [INFO] Apply confirmed successfully for run %s\n", run.ID)
		} else if isApplyInProgress(planStatus) {
			fmt.Printf("  [INFO] Run %s already in apply state (%s) - skipping manual confirmation\n", run.ID, planStatus)
		}

		// Wait for apply-terminal state.
		applyStatus, err := c.waitForRunStatus(ctx, run.ID, deadline, isApplyTerminal)
		result.FinalStatus = applyStatus
		if err != nil {
			result.Err = err
			return result, nil
		}

		// Re-fetch policy outcomes now that apply is terminal: the at_apply
		// evaluation only reaches a verdict after apply runs, so the copy taken
		// right after plan still shows the Apply stage as pending/all-zero.
		result.PolicyLog = c.fetchPolicyCheckLogs(ctx, run.ID)

		// Fetch apply log.
		if applyID, err := c.applyIDForRun(ctx, run.ID); err == nil {
			applyLog, _ := c.fetchApplyLog(ctx, applyID)
			result.ApplyLog = applyLog
			// Re-assess policy from apply log.
			applyPassed, applyUnknowns := analyzeLog(applyLog)
			result.PolicyPassed = applyPassed
			result.PolicyHasUnknowns = applyUnknowns
		}
	}

	return result, nil
}

// TriggerDestroyRun queues a destroy run, waits for it to finish, and returns
// an error unless it actually completed. A destroy that times out is canceled
// so it does not keep holding the workspace lock.
func (c *Client) TriggerDestroyRun(ctx context.Context, wsID string) error {
	run, err := c.tfe.Runs.Create(ctx, tfe.RunCreateOptions{
		Message:   tfe.String("cloud-runner cleanup destroy"),
		Workspace: &tfe.Workspace{ID: wsID},
		IsDestroy: tfe.Bool(true),
		AutoApply: tfe.Bool(true),
	})
	if err != nil {
		return fmt.Errorf("creating destroy run: %w", err)
	}

	deadline := time.Now().Add(15 * time.Minute)
	status, err := c.waitForRunStatus(ctx, run.ID, deadline, isApplyTerminal)
	if err != nil {
		_ = c.tfe.Runs.Cancel(context.Background(), run.ID, tfe.RunCancelOptions{})
		return fmt.Errorf("destroy run %s: %w", run.ID, err)
	}
	switch tfe.RunStatus(status) {
	case tfe.RunApplied, tfe.RunPlannedAndFinished:
		return nil
	}

	var logs string
	if planID, e := c.planIDForRun(ctx, run.ID); e == nil {
		l, _ := c.fetchPlanLog(ctx, planID)
		logs += l
	}
	if applyID, e := c.applyIDForRun(ctx, run.ID); e == nil {
		l, _ := c.fetchApplyLog(ctx, applyID)
		logs += l
	}
	return classifyDestroyFailure(run.ID, status, logs)
}

// ---------------------------------------------------------------------------
// Internal helpers
// ---------------------------------------------------------------------------

func (c *Client) waitForRunStatus(
	ctx context.Context,
	runID string,
	deadline time.Time,
	isTerminal func(string) bool,
) (string, error) {
	for {
		if time.Now().After(deadline) {
			return "", fmt.Errorf("timeout waiting for run %s", runID)
		}
		run, err := c.tfe.Runs.Read(ctx, runID)
		if err != nil {
			// Fallback: keep polling on read errors until the deadline.
			if ctx.Err() != nil {
				return "", ctx.Err()
			}
			fmt.Printf("  [RETRY] reading run %s: %v\n", runID, err)
			select {
			case <-ctx.Done():
				return "", ctx.Err()
			case <-time.After(5 * time.Second):
			}
			continue
		}
		status := string(run.Status)
		if isTerminal(status) {
			return status, nil
		}
		select {
		case <-ctx.Done():
			return status, ctx.Err()
		case <-time.After(3 * time.Second):
		}
	}
}

// isPlanTerminal returns true when we've reached a status after planning.
func isPlanTerminal(status string) bool {
	switch tfe.RunStatus(status) {
	case tfe.RunPlanned,
		tfe.RunPlannedAndFinished,
		tfe.RunErrored,
		tfe.RunCanceled,
		tfe.RunDiscarded,
		tfe.RunPolicySoftFailed,
		tfe.RunPolicyChecked,
		tfe.RunPolicyOverride,
		tfe.RunApplyQueued,
		tfe.RunApplying,
		tfe.RunApplied:
		return true
	}
	return false
}

// isPlanPassedStatus returns true when the plan outcome allows confirm-apply.
func isPlanPassedStatus(status string) bool {
	switch tfe.RunStatus(status) {
	case tfe.RunPlanned,
		tfe.RunPolicySoftFailed,
		tfe.RunPolicyChecked,
		tfe.RunPolicyOverride,
		tfe.RunPlannedAndFinished:
		return true
	}
	return false
}

func isApplyInProgress(status string) bool {
	switch tfe.RunStatus(status) {
	case tfe.RunApplyQueued,
		tfe.RunApplying,
		tfe.RunApplied:
		return true
	}
	return false
}

// isApplyTerminal returns true once apply has reached a stable state.
// RunPlannedAndFinished is included because a destroy run with 0 resources
// never transitions to applied — it ends at planned_and_finished.
func isApplyTerminal(status string) bool {
	switch tfe.RunStatus(status) {
	case tfe.RunApplied,
		tfe.RunErrored,
		tfe.RunCanceled,
		tfe.RunDiscarded,
		tfe.RunPlannedAndFinished:
		return true
	}
	return false
}

func (c *Client) planIDForRun(ctx context.Context, runID string) (string, error) {
	run, err := c.tfe.Runs.ReadWithOptions(ctx, runID, &tfe.RunReadOptions{
		Include: []tfe.RunIncludeOpt{tfe.RunPlan},
	})
	if err != nil {
		return "", err
	}
	if run.Plan == nil {
		return "", fmt.Errorf("run %s has no plan", runID)
	}
	return run.Plan.ID, nil
}

func (c *Client) applyIDForRun(ctx context.Context, runID string) (string, error) {
	run, err := c.tfe.Runs.ReadWithOptions(ctx, runID, &tfe.RunReadOptions{
		Include: []tfe.RunIncludeOpt{tfe.RunApply},
	})
	if err != nil {
		return "", err
	}
	if run.Apply == nil {
		return "", fmt.Errorf("run %s has no apply", runID)
	}
	return run.Apply.ID, nil
}

func (c *Client) fetchPlanLog(ctx context.Context, planID string) (string, error) {
	plan, err := c.tfe.Plans.Read(ctx, planID)
	if err != nil {
		return "", err
	}
	if plan.LogReadURL == "" {
		return "", nil
	}
	return c.fetchLogURL(ctx, plan.LogReadURL)
}

func (c *Client) fetchApplyLog(ctx context.Context, applyID string) (string, error) {
	apply, err := c.tfe.Applies.Read(ctx, applyID)
	if err != nil {
		return "", err
	}
	if apply.LogReadURL == "" {
		return "", nil
	}
	return c.fetchLogURL(ctx, apply.LogReadURL)
}

func (c *Client) fetchPolicyCheckLogs(ctx context.Context, runID string) string {
	type tfPolicyEval struct {
		ID         string `json:"id"`
		Attributes struct {
			Status      string `json:"status"`
			StageType   string `json:"stage-type"`
			ResultCount struct {
				Passed          int `json:"passed"`
				AdvisoryFailed  int `json:"advisory-failed"`
				MandatoryFailed int `json:"mandatory-failed"`
				Errored         int `json:"errored"`
				Unknown         int `json:"unknown"`
			} `json:"result-count"`
		} `json:"attributes"`
	}
	type tfPolicyEvalList struct {
		Data []tfPolicyEval `json:"data"`
	}

	doGetRaw := func(url string) ([]byte, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
		if err != nil {
			return nil, err
		}
		req.Header.Set("Authorization", "Bearer "+c.cfg.Token)
		resp, err := c.http.Do(req)
		if err != nil {
			return nil, err
		}
		defer resp.Body.Close()
		body, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
		if err != nil {
			return nil, err
		}
		if resp.StatusCode >= 300 {
			return nil, fmt.Errorf("HTTP %d: %s", resp.StatusCode, string(body))
		}
		return body, nil
	}

	evalsRaw, err := doGetRaw(fmt.Sprintf("https://%s/api/v2/runs/%s/tf-policy-evaluations", c.cfg.Host, runID))
	if err != nil {
		return ""
	}
	var evalList tfPolicyEvalList
	if err := json.Unmarshal(evalsRaw, &evalList); err != nil || len(evalList.Data) == 0 {
		return ""
	}

	var sb strings.Builder
	for _, eval := range evalList.Data {
		if sb.Len() > 0 {
			sb.WriteString("\n")
		}
		rc := eval.Attributes.ResultCount
		fmt.Fprintf(&sb, "── %s stage (%s): passed=%d advisory_failed=%d mandatory_failed=%d errored=%d unknown=%d\n",
			eval.Attributes.StageType, eval.Attributes.Status,
			rc.Passed, rc.AdvisoryFailed, rc.MandatoryFailed, rc.Errored, rc.Unknown)

		outcomesRaw, err := doGetRaw(fmt.Sprintf("https://%s/api/v2/tf-policy-evaluations/%s/tf-policy-set-outcomes", c.cfg.Host, eval.ID))
		if err != nil {
			continue
		}
		var prettyBuf bytes.Buffer
		if err := json.Indent(&prettyBuf, outcomesRaw, "  ", "  "); err == nil {
			sb.WriteString("  ")
			sb.Write(prettyBuf.Bytes())
			sb.WriteByte('\n')
		}
	}
	return sb.String()
}

func (c *Client) fetchLogURL(ctx context.Context, url string) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return "", err
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20)) // 1 MiB cap
	return string(body), err
}

// analyzeLog inspects a plan or apply log for policy results.
// It returns:
//   - passed: true if no hard-mandatory DenyResult was observed
//   - hasUnknowns: true if the log mentions unknown policy conditions
func analyzeLog(log string) (passed, hasUnknowns bool) {
	if log == "" {
		return true, false
	}

	hasDeny := false
	scanner := bufio.NewScanner(strings.NewReader(log))
	for scanner.Scan() {
		line := scanner.Text()
		// Hard policy denial produces an error-level JSON log line.
		if strings.Contains(line, `"result":"DenyResult"`) &&
			strings.Contains(line, `"enforcement_level":"mandatory"`) {
			hasDeny = true
		}
		// Unknown conditions produce a warning in the log.
		if strings.Contains(line, "policy with unknowns") ||
			strings.Contains(line, "unknown condition") ||
			strings.Contains(line, "Unknown condition") {
			hasUnknowns = true
		}
	}
	return !hasDeny, hasUnknowns
}

// planPolicyBlocked reports whether the Plan-stage policy summary in the policy
// log shows a mandatory failure. A mandatory_overridable denial produces this
// and parks the run at policy_override, which must not be driven to apply.
func planPolicyBlocked(policyLog string) bool {
	if policyLog == "" {
		return false
	}
	for _, line := range strings.Split(policyLog, "\n") {
		if !strings.Contains(line, "Plan stage") {
			continue
		}
		if idx := strings.Index(line, "mandatory_failed="); idx >= 0 {
			rest := line[idx+len("mandatory_failed="):]
			return len(rest) > 0 && rest[0] != '0'
		}
	}
	return false
}

func isNameConflictMsg(body string) bool {
	return strings.Contains(strings.ToLower(body), "has already been taken")
}

// ---------------------------------------------------------------------------
// Stacks
// ---------------------------------------------------------------------------

// This file covers HCP Terraform Stacks. go-tfe has no coverage of the Stack
// policy evaluation endpoints, so the calls are raw JSON:API (like the
// policy-set creation in client.go).

// StackEvaluation is the aggregate of the Terraform policy evaluation of a
// Stack plan (GET /stack-policy-evaluations/:id).
type StackEvaluation struct {
	ID                         string
	Status                     string
	Passed                     int
	AdvisoryFailed             int
	MandatoryFailed            int
	MandatoryOverridableFailed int
	Errored                    int
	Unknown                    int
	Error                      string // evaluation-level error (type: summary), if any
}

// StackResult is the outcome of one speculative Stack plan.
type StackResult struct {
	StackID      string
	ConfigID     string
	ConfigStatus string // completed | failed | errored | canceled
	// ConfigDiagnostics is set when the configuration did not prepare.
	ConfigDiagnostics string
	RunStatus         string
	Evaluation        *StackEvaluation
	// PolicyJSON is the raw per-policy result JSON of every policy set outcome.
	PolicyJSON string
	// Messages are the error messages and summaries found in PolicyJSON.
	Messages []string
}

// apiJSON performs a JSON:API call relative to /api/v2 (or an absolute URL)
// and decodes the response into out (may be nil).
func (c *Client) apiJSON(ctx context.Context, method, path string, body, out any) error {
	target := path
	if !strings.HasPrefix(path, "http") {
		target = fmt.Sprintf("https://%s/api/v2%s", c.cfg.Host, path)
	}
	var rdr io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return err
		}
		rdr = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, target, rdr)
	if err != nil {
		return err
	}
	if strings.Contains(target, c.cfg.Host+"/api/") {
		req.Header.Set("Authorization", "Bearer "+c.cfg.Token) // archivist URLs carry their own auth
	}
	req.Header.Set("Content-Type", "application/vnd.api+json")
	resp, err := c.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(resp.Body)
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return &apiError{Method: method, Path: path, Status: resp.StatusCode, Body: string(data)}
	}
	if out != nil && len(bytes.TrimSpace(data)) > 0 {
		return json.Unmarshal(data, out)
	}
	return nil
}

type apiError struct {
	Method, Path string
	Status       int
	Body         string
}

func (e *apiError) Error() string {
	b := e.Body
	if len(b) > 400 {
		b = b[:400]
	}
	return fmt.Sprintf("%s %s: HTTP %d: %s", e.Method, e.Path, e.Status, b)
}

func isStatus(err error, status int) bool {
	e, ok := err.(*apiError)
	return ok && e.Status == status
}

// putBytes uploads raw bytes to an upload URL (archivist), without the API token.
func (c *Client) putBytes(ctx context.Context, target string, data []byte) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, target, bytes.NewReader(data))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/octet-stream")
	resp, err := c.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		b, _ := io.ReadAll(resp.Body)
		return fmt.Errorf("PUT upload: HTTP %d: %s", resp.StatusCode, string(b))
	}
	return nil
}

func poll(ctx context.Context, interval, timeout time.Duration, what string, fn func() (bool, error)) error {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	var lastErr error
	for {
		done, err := fn()
		switch {
		case err != nil && !isTransient(err):
			return err
		case err != nil:
			// Rate limited / transient even after transport retries: keep
			// polling until the timeout instead of failing the test.
			lastErr = err
		case done:
			return nil
		}
		select {
		case <-ctx.Done():
			if lastErr != nil {
				return fmt.Errorf("waiting for %s: %w (last error: %v)", what, ctx.Err(), lastErr)
			}
			return fmt.Errorf("waiting for %s: %w", what, ctx.Err())
		case <-time.After(interval):
		}
	}
}

// LookupStacksProjectID returns the ID of the project Stacks are created in.
func (c *Client) LookupStacksProjectID(ctx context.Context) (string, error) {
	var out struct {
		Data []struct {
			ID         string `json:"id"`
			Attributes struct {
				Name string `json:"name"`
			} `json:"attributes"`
		} `json:"data"`
	}
	q := url.Values{"q": {c.cfg.StacksProject}, "page[size]": {"100"}}
	if err := c.apiJSON(ctx, http.MethodGet, fmt.Sprintf("/organizations/%s/projects?%s", c.cfg.Org, q.Encode()), nil, &out); err != nil {
		return "", fmt.Errorf("listing projects: %w", err)
	}
	for _, p := range out.Data {
		if p.Attributes.Name == c.cfg.StacksProject {
			return p.ID, nil
		}
	}
	return "", fmt.Errorf("project %q not found in org %q", c.cfg.StacksProject, c.cfg.Org)
}

// CreateStack creates a Stack without a VCS connection.
func (c *Client) CreateStack(ctx context.Context, name, projectID string) (string, error) {
	var out struct {
		Data struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	body := map[string]any{"data": map[string]any{
		"type":       "stacks",
		"attributes": map[string]any{"name": name},
		"relationships": map[string]any{
			"project": map[string]any{"data": map[string]string{"type": "projects", "id": projectID}},
		},
	}}
	if err := c.apiJSON(ctx, http.MethodPost, "/stacks", body, &out); err != nil {
		return "", fmt.Errorf("creating stack %s: %w", name, err)
	}
	return out.Data.ID, nil
}

type stackRef struct {
	ID   string
	Name string
}

func (c *Client) listStacks(ctx context.Context, prefix string) ([]stackRef, error) {
	var found []stackRef
	for page := 1; ; page++ {
		var out struct {
			Data []struct {
				ID         string `json:"id"`
				Attributes struct {
					Name string `json:"name"`
				} `json:"attributes"`
			} `json:"data"`
			Meta struct {
				Pagination struct {
					NextPage *int `json:"next-page"`
				} `json:"pagination"`
			} `json:"meta"`
		}
		path := fmt.Sprintf("/organizations/%s/stacks?page[size]=100&page[number]=%d", c.cfg.Org, page)
		if err := c.apiJSON(ctx, http.MethodGet, path, nil, &out); err != nil {
			return nil, fmt.Errorf("listing stacks: %w", err)
		}
		for _, s := range out.Data {
			if strings.HasPrefix(s.Attributes.Name, prefix) {
				found = append(found, stackRef{ID: s.ID, Name: s.Attributes.Name})
			}
		}
		if out.Meta.Pagination.NextPage == nil {
			return found, nil
		}
	}
}

// FindStackByName returns the ID of the named Stack, or "" if absent.
func (c *Client) FindStackByName(ctx context.Context, name string) (string, error) {
	stacks, err := c.listStacks(ctx, name)
	if err != nil {
		return "", err
	}
	for _, s := range stacks {
		if s.Name == name {
			return s.ID, nil
		}
	}
	return "", nil
}

// DeleteStack deletes a Stack; a Stack that is already gone is not an error.
func (c *Client) DeleteStack(ctx context.Context, stackID string) error {
	err := c.apiJSON(ctx, http.MethodDelete, "/stacks/"+stackID, nil, nil)
	if isStatus(err, http.StatusNotFound) {
		return nil
	}
	return err
}

// ListRegtestStacks returns all Stacks named with config.StackPrefix.
func (c *Client) ListRegtestStacks(ctx context.Context) ([]RegtestResource, error) {
	stacks, err := c.listStacks(ctx, config.StackPrefix)
	if err != nil {
		return nil, err
	}
	out := make([]RegtestResource, 0, len(stacks))
	for _, s := range stacks {
		out = append(out, RegtestResource{ID: s.ID, Name: s.Name})
	}
	return out, nil
}

// UploadStackConfig creates a speculative (plan-only, auto-approved) Stack
// configuration and uploads the archive. Returns the configuration ID.
func (c *Client) UploadStackConfig(ctx context.Context, stackID string, tarball []byte) (string, error) {
	var cfg struct {
		Data struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	body := map[string]any{"data": map[string]any{
		"type":       "stack-configurations",
		"attributes": map[string]any{"speculative": true},
	}}
	if err := c.apiJSON(ctx, http.MethodPost, "/stacks/"+stackID+"/stack-configurations", body, &cfg); err != nil {
		return "", fmt.Errorf("creating stack configuration: %w", err)
	}
	var up struct {
		Data struct {
			SourceUploadURL string `json:"source-upload-url"`
			Attributes      struct {
				SourceUploadURL string `json:"source-upload-url"`
			} `json:"attributes"`
		} `json:"data"`
	}
	if err := c.apiJSON(ctx, http.MethodGet, "/stack-configurations/"+cfg.Data.ID+"/upload-url", nil, &up); err != nil {
		return cfg.Data.ID, fmt.Errorf("fetching upload url: %w", err)
	}
	target := up.Data.SourceUploadURL
	if target == "" {
		target = up.Data.Attributes.SourceUploadURL
	}
	if target == "" {
		return cfg.Data.ID, fmt.Errorf("upload url missing in response")
	}
	return cfg.Data.ID, c.putBytes(ctx, target, tarball)
}

func (c *Client) stackConfigDiagnostics(ctx context.Context, configID string) string {
	var out struct {
		Data []struct {
			Attributes struct {
				Summary string          `json:"summary"`
				Detail  string          `json:"detail"`
				Diags   json.RawMessage `json:"diags"`
			} `json:"attributes"`
		} `json:"data"`
	}
	if err := c.apiJSON(ctx, http.MethodGet, "/stack-configurations/"+configID+"/stack-diagnostics", nil, &out); err != nil {
		return "diagnostics unavailable: " + err.Error()
	}
	var parts []string
	for _, d := range out.Data {
		s := d.Attributes.Summary + ": " + d.Attributes.Detail
		if len(d.Attributes.Diags) > 0 && string(d.Attributes.Diags) != "null" {
			s += " " + string(d.Attributes.Diags)
		}
		parts = append(parts, s)
	}
	return truncateRunes(strings.Join(parts, " | "), 700)
}

func truncateRunes(s string, n int) string {
	r := []rune(s)
	if len(r) > n {
		return string(r[:n]) + "..."
	}
	return s
}

var runTerminal = map[string]bool{"succeeded": true, "failed": true, "abandoned": true, "canceled": true}

// WaitStackPlan waits for the configuration to prepare, the deployment run of
// the speculative configuration to finish and the policy evaluation of its
// plan step, and returns the result. Policy failures end the run `failed`;
// the evaluation, not the run status, is the verdict.
func (c *Client) WaitStackPlan(ctx context.Context, stackID, configID string, timeout time.Duration) (*StackResult, error) {
	res := &StackResult{StackID: stackID, ConfigID: configID}

	err := poll(ctx, 4*time.Second, timeout, "stack configuration", func() (bool, error) {
		var out struct {
			Data struct {
				Attributes struct {
					Status string `json:"status"`
				} `json:"attributes"`
			} `json:"data"`
		}
		if err := c.apiJSON(ctx, http.MethodGet, "/stack-configurations/"+configID, nil, &out); err != nil {
			return false, err
		}
		res.ConfigStatus = out.Data.Attributes.Status
		switch res.ConfigStatus {
		case "completed", "failed", "errored", "canceled":
			return true, nil
		}
		return false, nil
	})
	if err != nil {
		return res, err
	}
	if res.ConfigStatus != "completed" {
		res.ConfigDiagnostics = c.stackConfigDiagnostics(ctx, configID)
		return res, nil
	}

	var groupID string
	err = poll(ctx, 3*time.Second, timeout, "deployment group", func() (bool, error) {
		var out struct {
			Data []struct {
				ID string `json:"id"`
			} `json:"data"`
		}
		if err := c.apiJSON(ctx, http.MethodGet, "/stack-configurations/"+configID+"/stack-deployment-groups", nil, &out); err != nil {
			return false, err
		}
		if len(out.Data) == 0 {
			return false, nil
		}
		groupID = out.Data[0].ID
		return true, nil
	})
	if err != nil {
		return res, err
	}

	var runID string
	err = poll(ctx, 4*time.Second, timeout, "deployment run", func() (bool, error) {
		var out struct {
			Data []struct {
				ID         string `json:"id"`
				Attributes struct {
					Status string `json:"status"`
				} `json:"attributes"`
			} `json:"data"`
		}
		if err := c.apiJSON(ctx, http.MethodGet, "/stack-deployment-groups/"+groupID+"/stack-deployment-runs", nil, &out); err != nil {
			return false, err
		}
		if len(out.Data) == 0 || !runTerminal[out.Data[0].Attributes.Status] {
			return false, nil
		}
		runID, res.RunStatus = out.Data[0].ID, out.Data[0].Attributes.Status
		return true, nil
	})
	if err != nil {
		return res, err
	}

	var steps struct {
		Data []struct {
			ID         string `json:"id"`
			Attributes struct {
				OperationType string `json:"operation-type"`
			} `json:"attributes"`
		} `json:"data"`
	}
	if err := c.apiJSON(ctx, http.MethodGet, "/stack-deployment-runs/"+runID+"/stack-deployment-steps", nil, &steps); err != nil {
		return res, err
	}
	stepID := ""
	for _, s := range steps.Data {
		if s.Attributes.OperationType == "plan" {
			stepID = s.ID
			break
		}
	}
	if stepID == "" {
		return res, fmt.Errorf("no plan step in deployment run %s (status %s)", runID, res.RunStatus)
	}

	err = poll(ctx, 3*time.Second, 3*time.Minute, "stack policy evaluation", func() (bool, error) {
		var out struct {
			Included []struct {
				ID         string `json:"id"`
				Type       string `json:"type"`
				Attributes struct {
					Status      string         `json:"status"`
					ResultCount map[string]int `json:"result-count"`
					Error       *struct {
						Type    string `json:"type"`
						Summary string `json:"summary"`
						Detail  string `json:"detail"`
					} `json:"error"`
				} `json:"attributes"`
			} `json:"included"`
		}
		if err := c.apiJSON(ctx, http.MethodGet, "/stack-deployment-steps/"+stepID+"?include=stack-operation.policy-evaluation", nil, &out); err != nil {
			return false, err
		}
		for _, inc := range out.Included {
			if inc.Type != "stack-policy-evaluations" {
				continue
			}
			switch inc.Attributes.Status {
			case "pending", "queued", "running":
				return false, nil
			}
			rc := inc.Attributes.ResultCount
			ev := &StackEvaluation{
				ID: inc.ID, Status: inc.Attributes.Status,
				Passed: rc["passed"], AdvisoryFailed: rc["advisory-failed"], MandatoryFailed: rc["mandatory-failed"],
				MandatoryOverridableFailed: rc["mandatory-overridable-failed"], Errored: rc["errored"], Unknown: rc["unknown"],
			}
			if e := inc.Attributes.Error; e != nil {
				ev.Error = fmt.Sprintf("%s: %s %s", e.Type, e.Summary, e.Detail)
			}
			res.Evaluation = ev
			return true, nil
		}
		return false, nil
	})
	if err != nil {
		return res, fmt.Errorf("no policy evaluation for plan step %s (run %s): %w", stepID, res.RunStatus, err)
	}

	c.collectStackPolicyResults(ctx, res)
	return res, nil
}

// collectStackPolicyResults fetches the per-policy results of the evaluation
// (best effort: the aggregate already decides the verdict).
func (c *Client) collectStackPolicyResults(ctx context.Context, res *StackResult) {
	var outcomes struct {
		Data []struct {
			Attributes struct {
				PolicySetResultURL string `json:"policy-set-result-url"`
			} `json:"attributes"`
		} `json:"data"`
	}
	if err := c.apiJSON(ctx, http.MethodGet, "/stack-policy-evaluations/"+res.Evaluation.ID+"/stack-policy-set-outcomes", nil, &outcomes); err != nil {
		return
	}
	var all []json.RawMessage
	for _, o := range outcomes.Data {
		if o.Attributes.PolicySetResultURL == "" {
			continue
		}
		var results []struct {
			Diagnostics []struct {
				Summary   string `json:"summary"`
				Resources []struct {
					ErrorMessage string `json:"error_message"`
				} `json:"resources"`
			} `json:"diagnostics"`
		}
		var raw json.RawMessage
		if err := c.apiJSON(ctx, http.MethodGet, o.Attributes.PolicySetResultURL, nil, &raw); err != nil {
			continue
		}
		all = append(all, raw)
		if json.Unmarshal(raw, &results) == nil {
			for _, r := range results {
				for _, d := range r.Diagnostics {
					if len(d.Resources) == 0 && d.Summary != "" {
						res.Messages = append(res.Messages, d.Summary)
					}
					for _, rr := range d.Resources {
						if rr.ErrorMessage != "" {
							res.Messages = append(res.Messages, rr.ErrorMessage)
						}
					}
				}
			}
		}
	}
	if b, err := json.MarshalIndent(all, "", " "); err == nil {
		res.PolicyJSON = string(b)
	}
}
