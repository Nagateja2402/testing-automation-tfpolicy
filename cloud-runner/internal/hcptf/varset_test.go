package hcptf

import (
	"reflect"
	"testing"

	tfe "github.com/hashicorp/go-tfe"
)

func TestPlanVarsetSync(t *testing.T) {
	existing := []*tfe.VariableSetVariable{
		{ID: "var-ak", Key: "AWS_ACCESS_KEY_ID", Category: tfe.CategoryEnv},
		{ID: "var-tok", Key: "AWS_SESSION_TOKEN", Category: tfe.CategoryEnv},
		{ID: "var-tf", Key: "AWS_SECRET_ACCESS_KEY", Category: tfe.CategoryTerraform}, // not env: ignored
		{ID: "var-other", Key: "UNRELATED", Category: tfe.CategoryEnv},                // unmanaged: untouched
	}
	desired := map[string]string{"AWS_ACCESS_KEY_ID": "AK", "AWS_SECRET_ACCESS_KEY": "SK"}

	got := planVarsetSync(existing, AWSCredentialKeys, desired)
	want := []varsetOp{
		{Kind: "update", Key: "AWS_ACCESS_KEY_ID", VarID: "var-ak", Value: "AK"},
		{Kind: "create", Key: "AWS_SECRET_ACCESS_KEY", Value: "SK"},
		{Kind: "delete", Key: "AWS_SESSION_TOKEN", VarID: "var-tok"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("ops mismatch\n got: %+v\nwant: %+v", got, want)
	}
}
