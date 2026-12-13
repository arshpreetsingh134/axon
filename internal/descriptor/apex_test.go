package descriptor

import "testing"

// An app at the apex ("@") is served at the bare domain; its name as a route is "apex"; and "localhost" is never a front-door name a pod maps.
func TestTheApexHost(t *testing.T) {
	for _, c := range []struct{ host, domain, want string }{
		{"@", "localhost", "localhost"}, {"@", "safepoint.example", "safepoint.example"}, {"iam", "localhost", "iam.localhost"},
	} {
		if got := FQDN(c.host, c.domain); got != c.want {
			t.Errorf("FQDN(%q, %q) = %q, want %q", c.host, c.domain, got, c.want)
		}
	}
	if HostLabel("@") != "apex" || HostLabel("iam") != "iam" {
		t.Error("an apex host is named apex")
	}
	if !LoopbackName("localhost") || LoopbackName("iam.localhost") || LoopbackName("safepoint.example") {
		t.Error("only localhost is the loopback")
	}
}
