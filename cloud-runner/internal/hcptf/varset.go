package hcptf

import (
	"context"
	"fmt"
	"sort"

	tfe "github.com/hashicorp/go-tfe"
)

// AWSCredentialKeys are the env vars synced into the AWS variable set. A
// missing AWS_SESSION_TOKEN means long-lived keys: any stale token in the
// varset is deleted, otherwise AWS would reject the new key pair.
var AWSCredentialKeys = []string{"AWS_ACCESS_KEY_ID", "AWS_SECRET_ACCESS_KEY", "AWS_SESSION_TOKEN"}

// varsetOp is one write against a variable set.
type varsetOp struct {
	Kind  string // "create" | "update" | "delete"
	Key   string
	VarID string // update/delete only
	Value string // create/update only
}

// planVarsetSync computes the writes that make the env-category variables in
// managedKeys match desired. Keys in managedKeys absent from desired are
// deleted. Sensitive values cannot be read back, so present keys are always
// rewritten rather than compared.
func planVarsetSync(existing []*tfe.VariableSetVariable, managedKeys []string, desired map[string]string) []varsetOp {
	byKey := map[string]*tfe.VariableSetVariable{}
	for _, v := range existing {
		if v.Category == tfe.CategoryEnv {
			byKey[v.Key] = v
		}
	}
	var ops []varsetOp
	for _, k := range managedKeys {
		val, want := desired[k]
		cur, have := byKey[k]
		switch {
		case want && have:
			ops = append(ops, varsetOp{Kind: "update", Key: k, VarID: cur.ID, Value: val})
		case want:
			ops = append(ops, varsetOp{Kind: "create", Key: k, Value: val})
		case have:
			ops = append(ops, varsetOp{Kind: "delete", Key: k, VarID: cur.ID})
		}
	}
	return ops
}

// SyncVarsetEnv writes desired into the named variable set as sensitive env
// variables and removes managed keys that are not in desired. Returns a
// human-readable summary of the writes (no values).
func (c *Client) SyncVarsetEnv(ctx context.Context, varsetName string, managedKeys []string, desired map[string]string) ([]string, error) {
	vsID, err := c.findVarsetID(ctx, varsetName)
	if err != nil {
		return nil, err
	}

	var existing []*tfe.VariableSetVariable
	opts := &tfe.VariableSetVariableListOptions{ListOptions: tfe.ListOptions{PageSize: 100}}
	for {
		page, err := c.tfe.VariableSetVariables.List(ctx, vsID, opts)
		if err != nil {
			return nil, fmt.Errorf("listing variables in varset %q: %w", varsetName, err)
		}
		existing = append(existing, page.Items...)
		if page.Pagination == nil || page.NextPage == 0 {
			break
		}
		opts.PageNumber = page.NextPage
	}

	var summary []string
	for _, op := range planVarsetSync(existing, managedKeys, desired) {
		switch op.Kind {
		case "create":
			_, err = c.tfe.VariableSetVariables.Create(ctx, vsID, &tfe.VariableSetVariableCreateOptions{
				Key:       tfe.String(op.Key),
				Value:     tfe.String(op.Value),
				Category:  tfe.Category(tfe.CategoryEnv),
				Sensitive: tfe.Bool(true),
			})
		case "update":
			_, err = c.tfe.VariableSetVariables.Update(ctx, vsID, op.VarID, &tfe.VariableSetVariableUpdateOptions{
				Value:     tfe.String(op.Value),
				Sensitive: tfe.Bool(true),
			})
		case "delete":
			err = c.tfe.VariableSetVariables.Delete(ctx, vsID, op.VarID)
		}
		if err != nil {
			return summary, fmt.Errorf("%s %s in varset %q: %w", op.Kind, op.Key, varsetName, err)
		}
		summary = append(summary, op.Kind+" "+op.Key)
	}
	sort.Strings(summary)
	return summary, nil
}

func (c *Client) findVarsetID(ctx context.Context, name string) (string, error) {
	list, err := c.tfe.VariableSets.List(ctx, c.cfg.Org, &tfe.VariableSetListOptions{
		Query:       name,
		ListOptions: tfe.ListOptions{PageSize: 100},
	})
	if err != nil {
		return "", fmt.Errorf("listing variable sets: %w", err)
	}
	for _, vs := range list.Items {
		if vs.Name == name { // Query is a partial match; require exact.
			return vs.ID, nil
		}
	}
	return "", fmt.Errorf("variable set %q not found in org %q", name, c.cfg.Org)
}
