package official

import (
	"testing"
)

// The versions the reference tool published for a live dev namespace (insurance-safepoint-dev, app core 0.2.0-rc.28).
func TestCatalogVersionMatchesTheReferenceTool(t *testing.T) {
	var wfm Catalog
	label := `{"version":1,"roles":["viewer","operator","admin"],"role_permissions":{"admin":["workflow_manager.read","workflow_manager.operate","workflow_manager.cancel"],"operator":["workflow_manager.read","workflow_manager.operate"],"viewer":["workflow_manager.read"]},"pages":[{"path":"/","title":"Workflows","permission":"workflow_manager.read"},{"path":"/api/workflows","title":"Start a workflow","permission":"workflow_manager.operate"},{"path":"/api/workflow/signal","title":"Signal a workflow","permission":"workflow_manager.operate"},{"path":"/api/workflow/cancel","title":"Cancel a workflow","permission":"workflow_manager.cancel"}],"teams":[{"name":"viewers","roles":["viewer"]},{"name":"operators","roles":["operator"]},{"name":"administrators","roles":["admin"]}]}`
	wfm, err := ParseCatalog(label)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		name  string
		roles []string
		perms map[string][]string
		pages []iamPage
		want  string
	}{
		{"mycel_iam/kpi", []string{"member", "admin"}, nil, nil, "rcc7bfda33a24"},
		{"clc", []string{"viewer", "operator", "admin"}, nil, nil, "r493a9e6dee9c"},
		{"workflow_manager", wfm.Roles, wfm.RolePermissions, wfm.Pages, "r629713cfeb90"},
	} {
		if got := CatalogVersion(c.roles, c.perms, c.pages); got != c.want {
			t.Errorf("%s: version %s, want %s", c.name, got, c.want)
		}
	}
	// a business catalog keeps its roles in declared order and leaves its permissions out (live: billing, product)
	billing := iamCatalog{Roles: []string{"access", "admin", "workflow-worker", "workspace-renewal-client", "quote-payment-client"},
		RolePermissions: map[string][]string{"access": {"x"}}}
	if got := catalogVersion("billing", billing); got != "r3dfc74231a83" {
		t.Errorf("billing: %s", got)
	}
	// the built-in default for the workflow manager (no image label) gives the same version
	if got := catalogVersion("workflow_manager", catalogFor("workflow_manager")); got != "r629713cfeb90" {
		t.Errorf("catalogFor(workflow_manager): %s", got)
	}
}

// A business catalog that declares pages (app core 0.2.0-rc.31 images) is versioned like a platform catalog: roles,
// role permissions and pages. One without pages (older images) keeps the roles-only version.
func TestBusinessCatalogWithPagesUsesTheFullVersion(t *testing.T) {
	c := iamCatalog{Roles: []string{"shop-reader", "shop-clerk"}, RolePermissions: map[string][]string{"shop-reader": {"shop.order.read"}},
		Pages: []iamPage{{Path: "/api/orders", Title: "Orders", Permission: "shop.order.read", Methods: []string{"GET"}}}}
	if got, want := catalogVersion("shop", c), CatalogVersion(c.Roles, c.RolePermissions, c.Pages); got != want {
		t.Errorf("with pages: %s, want %s", got, want)
	}
	c.Pages = nil
	if got, want := catalogVersion("shop", c), businessCatalogVersion(c); got != want {
		t.Errorf("without pages: %s, want %s", got, want)
	}
}
