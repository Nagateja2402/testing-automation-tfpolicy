// Package testcase discovers regression test case directories and builds
// TestCase values from the tests/index.yml index (via the index package).
package testcase

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"github.com/hashicorp/hcl/v2"
	"github.com/hashicorp/hcl/v2/hclsyntax"
	"github.com/hashicorp/hcl/v2/hclwrite"

	"cloud-runner/internal/index"
)

// TestCase represents a single regression test case, combining on-disk
// information with expected outcomes from index.yml.
type TestCase struct {
	// ID is the directory name, e.g. "GR-DEP-001".
	ID string

	// Dir is the absolute path to the test case directory.
	Dir string

	// HasMainTF is true when main.tf exists (cloud run / tfp levels required).
	HasMainTF bool

	// PolicyFiles lists the absolute paths to *.policy.hcl files.
	PolicyFiles []string

	// ExpectPolicyTest is the expected outcome for tfpcli test / validate.
	ExpectPolicyTest string

	// ExpectPlan is the expected outcome for tfp plan.
	ExpectPlan string

	// ExpectApply is the expected outcome for tfp apply.
	ExpectApply string

	// ExpectStacksPlan is the expected plan-stage policy result when main.tf
	// is deployed as a Stack ("" or N/A = not part of the Stacks track).
	ExpectStacksPlan string
}

// NeedsStacksRun returns true when the test takes part in the Stacks track.
func (tc *TestCase) NeedsStacksRun() bool {
	return tc.HasMainTF && tc.ExpectStacksPlan != "" && tc.ExpectStacksPlan != index.ExpectNA
}

// DiscoverStacks loads all test cases from index.yml that take part in the
// Stacks track.
func DiscoverStacks(testsDir string, idx *index.Index) ([]TestCase, error) {
	var cases []TestCase
	for _, entry := range idx.TestCases {
		tc, err := fromIndex(testsDir, entry)
		if err != nil {
			return nil, fmt.Errorf("loading test case %s: %w", entry.ID, err)
		}
		if tc.NeedsStacksRun() {
			cases = append(cases, *tc)
		}
	}
	return cases, nil
}

// NeedsCloudRun returns true when plan or apply is not N/A and main.tf exists.
func (tc *TestCase) NeedsCloudRun() bool {
	return tc.HasMainTF &&
		(tc.ExpectPlan != index.ExpectNA || tc.ExpectApply != index.ExpectNA)
}

// Discover loads all test cases from index.yml that need a cloud run (have
// main.tf and at least one non-N/A plan/apply expectation).
func Discover(testsDir string, idx *index.Index) ([]TestCase, error) {
	var cases []TestCase
	for _, entry := range idx.TestCases {
		tc, err := fromIndex(testsDir, entry)
		if err != nil {
			return nil, fmt.Errorf("loading test case %s: %w", entry.ID, err)
		}
		if tc.NeedsCloudRun() {
			cases = append(cases, *tc)
		}
	}
	return cases, nil
}

// DiscoverAll loads all test cases from index.yml regardless of cloud run
// eligibility. Used by local mode which runs all three levels.
func DiscoverAll(testsDir string, idx *index.Index) ([]TestCase, error) {
	var cases []TestCase
	for _, entry := range idx.TestCases {
		tc, err := fromIndex(testsDir, entry)
		if err != nil {
			return nil, fmt.Errorf("loading test case %s: %w", entry.ID, err)
		}
		cases = append(cases, *tc)
	}
	return cases, nil
}

// DiscoverOne returns the single test case with the given ID from the index.
func DiscoverOne(testsDir string, id string, idx *index.Index) (*TestCase, error) {
	entry, err := idx.ByID(id)
	if err != nil {
		return nil, err
	}
	return fromIndex(testsDir, *entry)
}

// DiscoverMany returns the test cases for the given IDs, in the order supplied.
// It fails if any ID is not found in the index.
func DiscoverMany(testsDir string, ids []string, idx *index.Index) ([]TestCase, error) {
	var cases []TestCase
	for _, id := range ids {
		tc, err := DiscoverOne(testsDir, id, idx)
		if err != nil {
			return nil, err
		}
		cases = append(cases, *tc)
	}
	return cases, nil
}

// fromIndex builds a TestCase from an index entry by inspecting the on-disk
// test case directory.
func fromIndex(testsDir string, entry index.TestCase) (*TestCase, error) {
	dir := filepath.Join(testsDir, entry.ID)

	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, fmt.Errorf("reading dir %s: %w", dir, err)
	}

	tc := &TestCase{
		ID:               entry.ID,
		Dir:              dir,
		ExpectPolicyTest: entry.Expect.TFPolicyTest,
		ExpectPlan:       entry.Expect.TFPPlan,
		ExpectApply:      entry.Expect.TFPApply,
		ExpectStacksPlan: entry.Expect.StacksPlan,
	}

	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		name := e.Name()
		switch {
		case name == "main.tf":
			tc.HasMainTF = true
		case strings.HasSuffix(name, ".policy.hcl"):
			tc.PolicyFiles = append(tc.PolicyFiles, filepath.Join(dir, name))
		}
	}

	return tc, nil
}

// ConfigTarball builds an in-memory .tar.gz of the Terraform configuration
// files from the test case directory. It includes main.tf and any supporting
// directories (e.g. modules/) needed for the plan, but excludes policy files
// (*.policy.hcl, *.policytest.hcl) which are managed via the VCS policy set.
func (tc *TestCase) ConfigTarball() ([]byte, error) {
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)

	if err := addDirToTar(tw, tc.Dir, ""); err != nil {
		return nil, fmt.Errorf("building config tarball for %s: %w", tc.ID, err)
	}

	if err := tw.Close(); err != nil {
		return nil, err
	}
	if err := gz.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// addDirToTar recursively adds files from srcDir into the tar archive.
// Policy files (*.policy.hcl, *.policytest.hcl) are excluded since they are
// delivered to HCP Terraform via the VCS-backed policy set, not the config.
func addDirToTar(tw *tar.Writer, srcDir, archivePath string) error {
	entries, err := os.ReadDir(srcDir)
	if err != nil {
		return err
	}
	for _, e := range entries {
		name := e.Name()
		if strings.HasSuffix(name, ".policy.hcl") || strings.HasSuffix(name, ".policytest.hcl") {
			continue
		}
		if strings.HasPrefix(name, ".") {
			continue
		}
		srcPath := filepath.Join(srcDir, name)
		var tarName string
		if archivePath == "" {
			tarName = name
		} else {
			tarName = archivePath + "/" + name
		}
		if e.IsDir() {
			if err := addDirToTar(tw, srcPath, tarName); err != nil {
				return err
			}
			continue
		}
		content, err := os.ReadFile(srcPath)
		if err != nil {
			return err
		}
		hdr := &tar.Header{
			Name: tarName,
			Mode: 0o644,
			Size: int64(len(content)),
		}
		if err := tw.WriteHeader(hdr); err != nil {
			return err
		}
		if _, err := io.Copy(tw, bytes.NewReader(content)); err != nil {
			return err
		}
	}
	return nil
}

// PolicyContent returns the raw bytes of the first policy file.
// For simplicity, each test case has exactly one .policy.hcl.
func (tc *TestCase) PolicyContent() (string, []byte, error) {
	if len(tc.PolicyFiles) == 0 {
		return "", nil, fmt.Errorf("no policy files in test case %s", tc.ID)
	}
	path := tc.PolicyFiles[0]
	content, err := os.ReadFile(path)
	if err != nil {
		return "", nil, fmt.Errorf("reading policy file %s: %w", path, err)
	}
	return filepath.Base(path), content, nil
}

// ---------------------------------------------------------------------------
// Stacks track: the Stack is synthesised from main.tf at run time and never
// stored in the repository:
//
//	providers.tfcomponent.hcl   required_providers + provider "aws" "this" (region of main.tf)
//	components.tfcomponent.hcl  component "main" { source = "./module" }
//	deployments.tfdeploy.hcl    deployment "default"
//	.terraform-version          Stack Terraform version
//	.terraform.lock.hcl         provider lock (terraform stacks providers-lock)
//	module/                     the test directory without policy files; main.tf without the provider block
//
// A Stack module cannot declare providers, so the provider block moves to the
// component configuration and the version pin moves next to it.
// ---------------------------------------------------------------------------

const stackLockFile = `# This file is maintained automatically by "terraform stacks providers-lock".
# Manual edits may be lost in future updates.

provider "registry.terraform.io/hashicorp/aws" {
  version = "6.75.0"
  hashes = [
    "h1:/FPftqWq3R9DtdAAJ4i5E9xT6H8i1VIrvueU4alm0EY=",
    "h1:WhybARXKav+PiyfmKF54s3ezJ/7t7hIn1OQ8Rqr6pDI=",
    "h1:cj5G/PGQjnkpb1Zxywr/MAJ3GJlePUX/p+mPnvfwhko=",
    "zh:116da9e475b3ea531f3bece1554acd8cd0ef3818df67101306be80873d835d7e",
    "zh:1225d42b18586a681f8d87f0c2e5ec20c3af2c2baf6be0460ad8a01dab333563",
    "zh:197b01e9da2f81f324edbd646af4dbeae870979922c5c17cd3fc97df49874992",
    "zh:23fccde16dbcb673c73e71cae690772e81b7a34ec89a2e427366538ec6393ccf",
    "zh:293b633822e6340a9b2678d9961f403cd3600351632c9fe6f39d19bc81fc38a2",
    "zh:2f54b992518910b8962500bcd4196b6a9f256783d91d195502ce70b9ae6ced0f",
    "zh:482a3f31e881b31b4190b767a21b06e8293c8fe2708b282fff85cf2f33e14d50",
    "zh:6b59582cebdf72fbd59bb5d857c2e6c9e1621d3e6aac0ebd74ec86616de80c6a",
    "zh:7100089740b0a539a15965ebc8d842015f8b0f6de07ed189c4ca3b072e2704c7",
    "zh:750df1446e107e98e55800122664e3a717f6201acd37412dc1277d5740c14e3b",
    "zh:7d7ba6023139038127d26b8d3b89073875680574f27c1d7fac8420d2fc852838",
    "zh:8e221634ea257cef779d7d940f53dc1b28f48f1c9acda50e3e239221be4c723c",
    "zh:928abd221fddebbe04b4a0f7ac65649b67cd56c4a4a49f941aa79103612f53a1",
    "zh:9b12af85486a96aedd8d7984b0ff811a4b42e3d88dad1a3fb4c0b580d04fa425",
    "zh:cadfef0807b9c6aa9705ce3c1a6a9bd1e65ec914b6fca0caab2e9d938ce85378",
    "zh:fc6a2e8046c8a9abdd215f34be3cb6269d9d6d0996d9783fd6b9ac185303a96b",
  ]
}
`

// stackProviderConstraint is the aws provider constraint of every Stack; it equals
// the constraint of the policies (policy { required_providers { aws ... } }).
const stackProviderConstraint = ">= 6.65.0, < 7.0.0"

var (
	regionRe       = regexp.MustCompile(`region\s*=\s*"([^"]+)"`)
	providerVerRe  = regexp.MustCompile(`(?m)^[ \t]*version\s*=\s*"[^"]*"[ \t]*,?[ \t]*\n|version\s*=\s*"[^"]*"\s*,?\s*`)
	blankRunRe     = regexp.MustCompile(`\n{3,}`)
	defaultAliasID = "this"
)

// stackProvider is one provider "aws" block of the workspace main.tf, moved
// into the Stack configuration.
type stackProvider struct {
	Alias string // "" for the default provider
	Body  string // provider body without alias, e.g. region and default_tags
}

// name is the Stack provider name: provider "aws" "<name>".
func (p stackProvider) name() string {
	if p.Alias == "" {
		return defaultAliasID
	}
	return p.Alias
}

// transformForStack converts a workspace main.tf into a Stack module.
//   - Every provider "aws" block (default and aliased) is removed and
//     returned, so the Stack configures them and passes them to the module.
//   - In terraform.required_providers, version pins are dropped (the Stack
//     pins the provider) and configuration_aliases is declared for aliases.
//     Module version pins are left untouched.
//
// The default provider must set a literal region.
func transformForStack(mainTF string) (module string, providers []stackProvider, err error) {
	f, diags := hclwrite.ParseConfig([]byte(mainTF), "main.tf", hcl.InitialPos)
	if diags.HasErrors() {
		return "", nil, fmt.Errorf("parsing main.tf: %s", diags.Error())
	}
	body := f.Body()

	var hasDefault bool
	for _, blk := range body.Blocks() {
		if blk.Type() != "provider" || len(blk.Labels()) != 1 || blk.Labels()[0] != "aws" {
			continue
		}
		alias := ""
		if a := blk.Body().GetAttribute("alias"); a != nil {
			alias = strings.Trim(strings.TrimSpace(string(a.Expr().BuildTokens(nil).Bytes())), `"`)
			blk.Body().RemoveAttribute("alias")
		} else {
			attr := blk.Body().GetAttribute("region")
			if attr == nil || regionRe.FindStringSubmatch(string(attr.BuildTokens(nil).Bytes())) == nil {
				return "", nil, fmt.Errorf(`provider "aws" block has no literal region`)
			}
			hasDefault = true
		}
		providers = append(providers, stackProvider{
			Alias: alias,
			Body:  strings.TrimSpace(string(blk.Body().BuildTokens(nil).Bytes())),
		})
		body.RemoveBlock(blk)
	}
	if !hasDefault {
		return "", nil, fmt.Errorf(`main.tf has no provider "aws" block`)
	}

	var aliases []string
	for _, p := range providers {
		if p.Alias != "" {
			aliases = append(aliases, "aws."+p.Alias)
		}
	}
	rewriteRequiredProviders(body, aliases)

	out := blankRunRe.ReplaceAllString(string(f.Bytes()), "\n\n")
	return out, providers, nil
}

// rewriteRequiredProviders drops version pins inside
// terraform { required_providers { ... } } and sets aws's
// configuration_aliases when the module uses aliased aws providers.
func rewriteRequiredProviders(body *hclwrite.Body, aliases []string) {
	awsSet := false
	for _, tf := range body.Blocks() {
		if tf.Type() != "terraform" {
			continue
		}
		for _, rp := range tf.Body().Blocks() {
			if rp.Type() != "required_providers" {
				continue
			}
			for name, attr := range rp.Body().Attributes() {
				if name == "aws" && len(aliases) > 0 {
					rp.Body().SetAttributeRaw(name, awsRequirementTokens(aliases))
					awsSet = true
					continue
				}
				src := string(attr.Expr().BuildTokens(nil).Bytes())
				stripped := providerVerRe.ReplaceAllString(src, "")
				if stripped != src {
					rp.Body().SetAttributeRaw(name, hclwrite.Tokens{{Type: hclsyntax.TokenIdent, Bytes: []byte(strings.TrimSpace(stripped))}})
				}
				if name == "aws" {
					awsSet = true
				}
			}
		}
	}
	if !awsSet && len(aliases) > 0 {
		tf := body.AppendNewBlock("terraform", nil)
		rp := tf.Body().AppendNewBlock("required_providers", nil)
		rp.Body().SetAttributeRaw("aws", awsRequirementTokens(aliases))
	}
}

func awsRequirementTokens(aliases []string) hclwrite.Tokens {
	expr := fmt.Sprintf("{\n      source                = \"hashicorp/aws\"\n      configuration_aliases = [%s]\n    }", strings.Join(aliases, ", "))
	return hclwrite.Tokens{{Type: hclsyntax.TokenIdent, Bytes: []byte(expr)}}
}

// placeholderAttrs are added to every Stack provider config unless the test
// sets them itself: policies are evaluated on the plan, nothing is created.
var placeholderAttrs = []struct{ name, value string }{
	{"access_key", `"placeholder"`},
	{"secret_key", `"placeholder"`},
	{"skip_credentials_validation", "true"},
	{"skip_requesting_account_id", "true"},
	{"skip_metadata_api_check", "true"},
}

var attrNameRe = regexp.MustCompile(`(?m)^\s*([a-z_]+)\s*=`)

func stackProvidersFile(providers []stackProvider) string {
	var sb strings.Builder
	fmt.Fprintf(&sb, `required_providers {
  aws = {
    source  = "hashicorp/aws"
    version = %q
  }
}
`, stackProviderConstraint)
	for _, p := range providers {
		set := map[string]bool{}
		for _, m := range attrNameRe.FindAllStringSubmatch(p.Body, -1) {
			set[m[1]] = true
		}
		fmt.Fprintf(&sb, "\n# Placeholder credentials: policies are evaluated on the plan, nothing is created.\n")
		fmt.Fprintf(&sb, "provider \"aws\" %q {\n  config {\n", p.name())
		for _, line := range strings.Split(p.Body, "\n") {
			fmt.Fprintf(&sb, "    %s\n", strings.TrimSpace(line))
		}
		for _, a := range placeholderAttrs {
			if !set[a.name] {
				fmt.Fprintf(&sb, "    %s = %s\n", a.name, a.value)
			}
		}
		sb.WriteString("  }\n}\n")
	}
	return string(hclwrite.Format([]byte(sb.String())))
}

func stackComponentsFile(providers []stackProvider) string {
	var sb strings.Builder
	sb.WriteString("component \"main\" {\n  source = \"./module\"\n\n  providers = {\n")
	for _, p := range providers {
		key := "aws"
		if p.Alias != "" {
			key = "aws." + p.Alias
		}
		fmt.Fprintf(&sb, "    %s = provider.aws.%s\n", key, p.name())
	}
	sb.WriteString("  }\n}\n")
	return string(hclwrite.Format([]byte(sb.String())))
}

const stackDeploymentsFile = `deployment "default" {
  inputs = {}
}
`

// stackFiles returns the Stack configuration (path -> content) for the test
// directory dir.
func stackFiles(dir, tfVersion string) (map[string][]byte, error) {
	src, err := os.ReadFile(filepath.Join(dir, "main.tf"))
	if err != nil {
		return nil, err
	}
	module, providers, err := transformForStack(string(src))
	if err != nil {
		return nil, fmt.Errorf("%s: %w", dir, err)
	}
	files := map[string][]byte{
		"providers.tfcomponent.hcl":  []byte(stackProvidersFile(providers)),
		"components.tfcomponent.hcl": []byte(stackComponentsFile(providers)),
		"deployments.tfdeploy.hcl":   []byte(stackDeploymentsFile),
		".terraform-version":         []byte(tfVersion + "\n"),
		".terraform.lock.hcl":        []byte(stackLockFile),
		"module/main.tf":             []byte(module),
	}
	if err := addStackSupportFiles(files, dir, dir, "module"); err != nil {
		return nil, err
	}
	return files, nil
}

// addStackSupportFiles copies everything except main.tf, policy files and dotfiles
// (e.g. modules/) into the Stack module.
func addStackSupportFiles(files map[string][]byte, root, dir, prefix string) error {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	for _, e := range entries {
		name := e.Name()
		path := filepath.Join(dir, name)
		rel, _ := filepath.Rel(root, path)
		dest := prefix + "/" + filepath.ToSlash(rel)
		switch {
		case strings.HasPrefix(name, "."),
			strings.HasSuffix(name, ".policy.hcl"), strings.HasSuffix(name, ".policytest.hcl"),
			dir == root && name == "main.tf":
			continue
		case e.IsDir():
			if err := addStackSupportFiles(files, root, path, prefix); err != nil {
				return err
			}
		default:
			b, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			files[dest] = b
		}
	}
	return nil
}

// StackTarball builds the .tar.gz of the Stack configuration for the test
// directory dir (files in a stable order).
func (tc *TestCase) StackTarball(tfVersion string) ([]byte, error) {
	dir := tc.Dir
	files, err := stackFiles(dir, tfVersion)
	if err != nil {
		return nil, err
	}
	names := make([]string, 0, len(files))
	for n := range files {
		names = append(names, n)
	}
	sort.Strings(names)

	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for _, n := range names {
		if err := tw.WriteHeader(&tar.Header{Name: n, Mode: 0o644, Size: int64(len(files[n]))}); err != nil {
			return nil, err
		}
		if _, err := io.Copy(tw, bytes.NewReader(files[n])); err != nil {
			return nil, err
		}
	}
	if err := tw.Close(); err != nil {
		return nil, err
	}
	if err := gz.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}
