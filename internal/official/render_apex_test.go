package official

import "testing"

// A home app at the apex ("@") with no module has no product for an IAM binding (the IAM refuses one without a product and a catalog
// version, holding every application back): a dev render does not register it, while a hosted app with a module still is.
func TestAModuleLessApexAppIsNotRegistered(t *testing.T) {
	in := renderFixture(t)
	in.Desc.App = append(in.Desc.App, struct {
		Name     string            `toml:"name"`
		Kind     string            `toml:"kind"`
		Host     string            `toml:"host"`
		DB       string            `toml:"db"`
		Temporal string            `toml:"temporal"`
		Port     int               `toml:"port"`
		Env      map[string]string `toml:"env"`
	}{Name: "example.home.app", Host: "@"})
	in.RegisterHostedApps = true
	for _, a := range iamApps(in) {
		if a.App == "example.home.app" {
			t.Fatalf("the module-less apex app is registered: %+v", iamApps(in))
		}
	}
	if len(iamApps(in)) == 0 {
		t.Fatal("the other apps are still registered")
	}
}
