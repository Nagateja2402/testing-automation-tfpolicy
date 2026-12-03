package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"time"

	"cloud-runner/internal/hcptf"
)

// awsCreds are the AWS credentials read from the runner's environment.
type awsCreds struct {
	vals    map[string]string // only non-empty keys
	expires time.Time         // zero when unknown
}

var errNoAWSCreds = errors.New("no AWS credentials in environment")

// minCredLifetime is the minimum remaining lifetime accepted for temporary
// credentials: destroy runs at the end of the suite need them too.
const minCredLifetime = 30 * time.Minute

// readAWSCreds reads and validates AWS_* credentials from the environment.
// Returns errNoAWSCreds when none are set.
func readAWSCreds(getenv func(string) string, now time.Time) (*awsCreds, error) {
	c := &awsCreds{vals: map[string]string{}}
	for _, k := range hcptf.AWSCredentialKeys {
		if v := strings.TrimSpace(getenv(k)); v != "" {
			c.vals[k] = v
		}
	}
	_, hasKey := c.vals["AWS_ACCESS_KEY_ID"]
	_, hasSecret := c.vals["AWS_SECRET_ACCESS_KEY"]
	_, hasToken := c.vals["AWS_SESSION_TOKEN"]
	switch {
	case !hasKey && !hasSecret && !hasToken:
		return nil, errNoAWSCreds
	case !hasKey || !hasSecret:
		return nil, errors.New("AWS_ACCESS_KEY_ID and AWS_SECRET_ACCESS_KEY must both be set (AWS_SESSION_TOKEN is optional)")
	case strings.HasPrefix(c.vals["AWS_ACCESS_KEY_ID"], "ASIA") && !hasToken:
		return nil, errors.New("AWS_ACCESS_KEY_ID is a temporary (ASIA...) key but AWS_SESSION_TOKEN is not set")
	}

	if exp := strings.TrimSpace(getenv("AWS_CREDENTIAL_EXPIRATION")); exp != "" {
		t, err := time.Parse(time.RFC3339, exp)
		if err != nil {
			return nil, fmt.Errorf("AWS_CREDENTIAL_EXPIRATION %q is not RFC3339: %w", exp, err)
		}
		if !t.After(now) {
			return nil, fmt.Errorf("AWS credentials expired at %s", t.Format(time.RFC3339))
		}
		c.expires = t
		if t.Sub(now) < minCredLifetime {
			return nil, fmt.Errorf("AWS credentials expire in %s (< %s); refresh them so end-of-suite destroys do not fail",
				t.Sub(now).Round(time.Minute), minCredLifetime)
		}
	}
	return c, nil
}

// verifyAWSCreds calls STS with the creds when the aws CLI is installed. A
// missing CLI is not an error: the sync still happens, unverified.
func verifyAWSCreds(ctx context.Context, c *awsCreds) (verified bool, err error) {
	if _, err := exec.LookPath("aws"); err != nil {
		return false, nil
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "aws", "sts", "get-caller-identity", "--output", "text")
	env := []string{}
	for _, kv := range os.Environ() {
		if !strings.HasPrefix(kv, "AWS_PROFILE=") { // explicit keys must win over a profile
			env = append(env, kv)
		}
	}
	cmd.Env = env
	out, err := cmd.CombinedOutput()
	if err != nil {
		return false, fmt.Errorf("aws sts get-caller-identity failed: %v: %s", err, strings.TrimSpace(string(out)))
	}
	return true, nil
}

// syncAWSCreds validates env creds and writes them into the AWS variable set.
// No env creds → warn and keep what the varset already has.
func syncAWSCreds(ctx context.Context, client *hcptf.Client, varset string) error {
	creds, err := readAWSCreds(os.Getenv, time.Now())
	if errors.Is(err, errNoAWSCreds) {
		return fmt.Errorf("--sync-aws-creds set but no AWS_* credentials in environment")
	}
	if err != nil {
		return err
	}

	verified, err := verifyAWSCreds(ctx, creds)
	if err != nil {
		return err
	}
	if !verified {
		fmt.Println("  [WARN] aws CLI not found — AWS credentials not verified before sync")
	}

	summary, err := client.SyncVarsetEnv(ctx, varset, hcptf.AWSCredentialKeys, creds.vals)
	if err != nil {
		return fmt.Errorf("syncing AWS credentials into varset %q (varset may be partially updated; re-run to retry): %w", varset, err)
	}
	fmt.Printf("  AWS creds  : synced to varset %q (%s)", varset, strings.Join(summary, ", "))
	if !creds.expires.IsZero() {
		fmt.Printf(", expire %s", creds.expires.Local().Format("15:04 MST"))
	}
	fmt.Println()
	return nil
}
