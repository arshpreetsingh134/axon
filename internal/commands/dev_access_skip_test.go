package commands

import (
	"testing"

	"axon/internal/iamadmin"
)

// A skipped role is left out of a dev login's roles (so a direct grant of it is ended), whatever its case; the others stay.
func TestSkipRolesLeavesARoleOut(t *testing.T) {
	roles := []iamadmin.SiteRole{{Code: "migration-operator"}, {Code: "migration-auditor"}, {Code: "migration-approver"}}
	got := withoutRoles(roles, []string{" Migration-Auditor "})
	if len(got) != 2 || got[0].Code != "migration-operator" || got[1].Code != "migration-approver" {
		t.Fatalf("%+v", got)
	}
	if len(withoutRoles(roles, nil)) != 3 {
		t.Fatal("no skip list keeps every role")
	}
	want, _ := devRolePlan(withoutRoles(roles, []string{"migration-auditor"}), map[string]bool{}, map[string]bool{"migration-auditor": true}, nil, 20)
	for _, r := range want {
		if r == "migration-auditor" {
			t.Fatalf("a skipped role held directly is not kept: %v", want)
		}
	}
}
