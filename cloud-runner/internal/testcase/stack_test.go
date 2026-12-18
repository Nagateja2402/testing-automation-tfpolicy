package testcase

import (
	"regexp"
	"strings"
	"testing"
)

// has reports whether s contains want, ignoring runs of spaces (hclwrite
// aligns "=" signs).
func has(s, want string) bool {
	norm := regexp.MustCompile(`[ \t]+`)
	return strings.Contains(norm.ReplaceAllString(s, " "), norm.ReplaceAllString(want, " "))
}

func TestTransformForStackAliasedProviders(t *testing.T) {
	src := `terraform {
  required_providers {
    aws = { source = "hashicorp/aws" }
  }
}

provider "aws" { region = "us-east-1" }
provider "aws" {
  alias  = "west"
  region = "us-west-2"
}
resource "aws_s3_bucket" "w" {
  provider = aws.west
  bucket   = "w"
}
`
	module, providers, err := transformForStack(src)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(module, `provider "aws"`) {
		t.Errorf("module still has a provider block:\n%s", module)
	}
	if !strings.Contains(module, "configuration_aliases = [aws.west]") {
		t.Errorf("module does not declare configuration_aliases:\n%s", module)
	}
	if len(providers) != 2 || providers[1].Alias != "west" {
		t.Fatalf("providers = %+v, want default + west", providers)
	}

	pf := stackProvidersFile(providers)
	for _, want := range []string{`provider "aws" "this"`, `provider "aws" "west"`, `region = "us-west-2"`} {
		if !has(pf, want) {
			t.Errorf("providers file missing %q:\n%s", want, pf)
		}
	}
	if strings.Contains(pf, "alias") {
		t.Errorf("providers file must not carry alias:\n%s", pf)
	}

	cf := stackComponentsFile(providers)
	for _, want := range []string{"aws = provider.aws.this", "aws.west = provider.aws.west"} {
		if !has(cf, want) {
			t.Errorf("components file missing %q:\n%s", want, cf)
		}
	}
}

func TestTransformForStackKeepsDefaultTags(t *testing.T) {
	src := `provider "aws" {
  region = "us-east-1"
  default_tags {
    tags = { Env = "prod" }
  }
}
resource "aws_s3_bucket" "q" { bucket = "q" }
`
	_, providers, err := transformForStack(src)
	if err != nil {
		t.Fatal(err)
	}
	pf := stackProvidersFile(providers)
	for _, want := range []string{"default_tags {", `tags = { Env = "prod" }`, `access_key = "placeholder"`} {
		if !has(pf, want) {
			t.Errorf("providers file missing %q:\n%s", want, pf)
		}
	}
}

func TestTransformForStackKeepsModuleVersion(t *testing.T) {
	src := `terraform {
  required_providers {
    aws = {
      source  = "hashicorp/aws"
      version = "~> 5.0"
    }
  }
}

provider "aws" {
  region = "us-east-1"
}

module "vpc" {
  source  = "terraform-aws-modules/vpc/aws"
  version = "~> 1.0"
}
`
	module, _, err := transformForStack(src)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(module, `"~> 5.0"`) {
		t.Errorf("provider version pin not removed:\n%s", module)
	}
	if !strings.Contains(module, `version = "~> 1.0"`) {
		t.Errorf("module version pin was removed:\n%s", module)
	}
}

func TestTransformForStackRequiresDefaultRegion(t *testing.T) {
	if _, _, err := transformForStack(`provider "aws" {}`); err == nil {
		t.Fatal("want error for provider without region")
	}
	if _, _, err := transformForStack(`resource "x" "y" {}`); err == nil {
		t.Fatal("want error for missing provider")
	}
}
