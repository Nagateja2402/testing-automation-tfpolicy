package hcptf

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	tfe "github.com/hashicorp/go-tfe"
)

// fakeTeardown simulates a workspace's state: each successful destroy empties
// it, a failing destroy leaves it untouched.
type fakeTeardown struct {
	resources   int
	cancelErr   error
	countErr    error
	destroyErrs []error // consumed in order; nil entry = destroy succeeds
	deleteErrs  []error // consumed in order
	destroys    int
	deletes     int
}

func (f *fakeTeardown) CancelActiveRuns(context.Context, string) error { return f.cancelErr }

func (f *fakeTeardown) ManagedResourceCount(context.Context, string) (int, error) {
	return f.resources, f.countErr
}

func (f *fakeTeardown) TriggerDestroyRun(context.Context, string) error {
	f.destroys++
	var err error
	if len(f.destroyErrs) > 0 {
		err, f.destroyErrs = f.destroyErrs[0], f.destroyErrs[1:]
	}
	if err == nil {
		f.resources = 0
	}
	return err
}

func (f *fakeTeardown) SafeDeleteWorkspace(context.Context, string) error {
	f.deletes++
	if len(f.deleteErrs) > 0 {
		err := f.deleteErrs[0]
		f.deleteErrs = f.deleteErrs[1:]
		return err
	}
	return nil
}

func run(f *fakeTeardown) error {
	return teardownWorkspace(context.Background(), f, "ws-1", DirectGate, 0)
}

func TestTeardownEmptyStateDeletesWithoutDestroy(t *testing.T) {
	f := &fakeTeardown{}
	if err := run(f); err != nil {
		t.Fatal(err)
	}
	if f.destroys != 0 || f.deletes != 1 {
		t.Fatalf("destroys=%d deletes=%d, want 0/1", f.destroys, f.deletes)
	}
}

func TestTeardownDestroysThenDeletes(t *testing.T) {
	f := &fakeTeardown{resources: 3}
	if err := run(f); err != nil {
		t.Fatal(err)
	}
	if f.destroys != 1 || f.deletes != 1 {
		t.Fatalf("destroys=%d deletes=%d, want 1/1", f.destroys, f.deletes)
	}
}

func TestTeardownRetriesTransientDestroyFailure(t *testing.T) {
	f := &fakeTeardown{resources: 2, destroyErrs: []error{errors.New("throttled"), nil}}
	if err := run(f); err != nil {
		t.Fatal(err)
	}
	if f.destroys != 2 || f.deletes != 1 {
		t.Fatalf("destroys=%d deletes=%d, want 2/1", f.destroys, f.deletes)
	}
}

func TestTeardownKeepsWorkspaceWhenResourcesRemain(t *testing.T) {
	boom := errors.New("bucket not empty")
	f := &fakeTeardown{resources: 1, destroyErrs: []error{boom, boom, boom}}
	err := run(f)
	if err == nil || !strings.Contains(err.Error(), "workspace kept") {
		t.Fatalf("err = %v, want workspace kept", err)
	}
	if f.deletes != 0 {
		t.Fatal("workspace with resources in state must never be deleted")
	}
	if f.destroys != DestroyAttempts {
		t.Fatalf("destroys=%d, want %d", f.destroys, DestroyAttempts)
	}
}

func TestTeardownStopsRetryingOnCredentialError(t *testing.T) {
	credErr := fmt.Errorf("destroy: %w", ErrAWSCredentials)
	f := &fakeTeardown{resources: 1, destroyErrs: []error{credErr, credErr, credErr}}
	err := run(f)
	if !errors.Is(err, ErrAWSCredentials) || f.destroys != 1 || f.deletes != 0 {
		t.Fatalf("err=%v destroys=%d deletes=%d, want cred error after 1 destroy, no delete", err, f.destroys, f.deletes)
	}
}

func TestTeardownKeepsWorkspaceWhenStateUnreadable(t *testing.T) {
	f := &fakeTeardown{resources: 1, countErr: errors.New("503")}
	if err := run(f); err == nil || f.deletes != 0 {
		t.Fatalf("err=%v deletes=%d, want error and no delete", err, f.deletes)
	}
}

func TestTeardownKeepsWorkspaceWhenCancelFails(t *testing.T) {
	f := &fakeTeardown{cancelErr: errors.New("locked")}
	if err := run(f); err == nil || f.deletes != 0 || f.destroys != 0 {
		t.Fatalf("err=%v, want error with no destroy/delete", err)
	}
}

func TestTeardownRetriesStillProcessingAndAcceptsNotFound(t *testing.T) {
	f := &fakeTeardown{deleteErrs: []error{tfe.ErrWorkspaceStillProcessing, tfe.ErrResourceNotFound}}
	if err := run(f); err != nil || f.deletes != 2 {
		t.Fatalf("err=%v deletes=%d, want nil/2", err, f.deletes)
	}
}

func TestTeardownSurfacesNotSafeToDelete(t *testing.T) {
	f := &fakeTeardown{deleteErrs: []error{tfe.ErrWorkspaceNotSafeToDelete}}
	if err := run(f); !errors.Is(err, tfe.ErrWorkspaceNotSafeToDelete) {
		t.Fatalf("err=%v, want ErrWorkspaceNotSafeToDelete", err)
	}
}

func TestCountManagedInstances(t *testing.T) {
	state := `{"resources":[
	  {"mode":"managed","instances":[{},{}]},
	  {"mode":"data","instances":[{}]},
	  {"mode":"managed","instances":[]}]}`
	n, err := countManagedInstances([]byte(state))
	if err != nil || n != 2 {
		t.Fatalf("n=%d err=%v, want 2", n, err)
	}
	if _, err := countManagedInstances([]byte("not json")); err == nil {
		t.Fatal("want parse error")
	}
}

func TestClassifyDestroyFailure(t *testing.T) {
	if err := classifyDestroyFailure("run-1", "errored", "Error: ExpiredToken: token expired"); !errors.Is(err, ErrAWSCredentials) {
		t.Fatalf("want ErrAWSCredentials, got %v", err)
	}
	if err := classifyDestroyFailure("run-1", "errored", "BucketNotEmpty"); errors.Is(err, ErrAWSCredentials) {
		t.Fatalf("non-credential failure misclassified: %v", err)
	}
}
