package commands

import (
	"fmt"
	"strings"
	"testing"

	"axon/internal/descriptor"
	"axon/internal/iamadmin"
)

// IAM 0.2.0-rc.31 and later make their configured first administrator at boot; older ones need the reference tool.
func TestIAMBootsFirstAdmin(t *testing.T) {
	for img, want := range map[string]bool{
		"ghcr.io/mycelpf/mycel_app_iam:0.2.0-rc.28@sha256:bd22": false,
		"ghcr.io/mycelpf/mycel_app_iam:0.2.0-rc.31@sha256:411f": true,
		"ghcr.io/mycelpf/mycel_app_iam:0.2.0-rc.40":             true,
		"ghcr.io/mycelpf/mycel_app_iam:0.2.0":                   true,
		"ghcr.io/mycelpf/mycel_app_iam:0.2.1":                   true,
		"ghcr.io/mycelpf/mycel_app_iam:0.1.9":                   false,
		"ghcr.io/mycelpf/mycel_iam:v0.1.2":                      false,
		"":                                                      false,
	} {
		if got := iamBootsFirstAdmin(img); got != want {
			t.Errorf("%q: %v, want %v", img, got, want)
		}
	}
}

// [dev_access] reset_iam_on_orphans defaults to true; false turns it off.
func TestDevAccessResetDefault(t *testing.T) {
	if !(descriptor.DevAccessConfig{}).ResetsIAMOnOrphans() {
		t.Error("the default must reset")
	}
	off := false
	if (descriptor.DevAccessConfig{ResetIAMOnOrphans: &off}).ResetsIAMOnOrphans() {
		t.Error("false must not reset")
	}
}

func TestRefusalReason(t *testing.T) {
	err := fmt.Errorf("grant: refused (403): Site x · mycel Site x IAM refused: an IAM administrator cannot also hold an approval role (separation of duties).")
	if got := refusalReason(err); got != "an IAM administrator cannot also hold an approval role" {
		t.Errorf("%q", got)
	}
}

func TestDevRolePlan(t *testing.T) {
	roles := []iamadmin.SiteRole{
		{Code: "reader", Permissions: []string{"a.read"}},
		{Code: "clerk", Permissions: []string{"a.read", "a.write", "a.submit"}},
		{Code: "approver", Permissions: []string{"a.read", "a.approve"}},
		{Code: "admin", Permissions: []string{"a.admin", "a.config"}},
	}
	// no budget pressure: every role not held through a team
	want, left := devRolePlan(roles, map[string]bool{"reader": true}, nil, nil, 20)
	if strings.Join(want, ",") != "clerk,approver,admin" || len(left) != 0 {
		t.Fatalf("want %v left %v", want, left)
	}
	// budget 4: the approval role goes first, then the catalog order while it fits
	want, left = devRolePlan(roles, nil, nil, []string{"approver"}, 4)
	if strings.Join(want, ",") != "approver,reader,clerk" || strings.Join(left, ",") != "admin" {
		t.Fatalf("want %v left %v", want, left)
	}
	// the direct roles held come before the rest of the catalog
	want, _ = devRolePlan(roles, nil, map[string]bool{"admin": true}, nil, 4)
	if strings.Join(want, ",") != "admin,reader,approver" {
		t.Fatalf("want %v", want)
	}
}

// [forms_policy] people: a person's principal is their email; "type:action" covers every resource of the type.
func TestWantedFormsGrantsPeople(t *testing.T) {
	cfg := &descriptor.FormsPolicyGrants{Tenant: "t1", Grants: map[string][]string{"svc": {"release:*:read"}},
		People: map[string][]string{"Dev@Example.com": {"release:read", "clause:c1:write"}}}
	got, err := wantedFormsGrants(cfg)
	if err != nil {
		t.Fatal(err)
	}
	var keys []string
	for _, g := range got {
		keys = append(keys, g.key())
	}
	want := "dev@example.com clause:c1:write,dev@example.com release:*:read,service:svc release:*:read"
	if strings.Join(keys, ",") != want {
		t.Fatalf("%v", keys)
	}
	cfg.Grants = map[string][]string{"svc": {"release:read"}} // services keep the three-part form
	if _, err := wantedFormsGrants(cfg); err == nil {
		t.Fatal("a two-part service grant must be refused")
	}
}
