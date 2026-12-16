package official

import (
	"reflect"
	"testing"
)

// A worker-only catalog (roles, no teams) keeps none of the default teams: their roles are not the app's, and one team
// naming an undeclared role makes the IAM refuse the whole seed.
func TestDeclaredTeamsDropsDefaultTeamsTheCatalogDoesNotDeclare(t *testing.T) {
	defaults := catalogFor("quote").Teams
	got := declaredTeams(nil, defaults, []string{"quote-workflow-worker"})
	if len(got) != 0 {
		t.Fatalf("a worker-only catalog keeps no default team, got %v", got)
	}
}

// A catalog that declares its own teams uses them as they are.
func TestDeclaredTeamsUsesTheLabelsOwnTeams(t *testing.T) {
	label := []iamTeam{{"product-approver", []string{"product-approver"}}}
	got := declaredTeams(label, catalogFor("product").Teams, []string{"product-author", "product-approver"})
	if !reflect.DeepEqual(got, label) {
		t.Fatalf("the label's teams, got %v", got)
	}
}

// A catalog without teams that does declare a default team's roles keeps that team.
func TestDeclaredTeamsKeepsDefaultTeamsWhoseRolesAreDeclared(t *testing.T) {
	got := declaredTeams(nil, catalogFor("x").Teams, []string{"access"})
	want := []iamTeam{{"access", []string{"access"}}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
}
