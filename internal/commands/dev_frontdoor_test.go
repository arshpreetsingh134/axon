package commands

import (
	"encoding/json"
	"fmt"
	"testing"
)

func TestFrontDoorNeedsIngress(t *testing.T) {
	for _, tc := range []struct {
		name, owner, arg string
		want             bool
	}{
		{"laid by the bootstrap", "axon", "--providers.file.watch=true", true},
		{"already reads Ingresses", "axon", "--providers.kubernetesingress", false},
		{"already reads Ingresses, other spelling", "axon", "--providers.kubernetesIngress.namespaces=x", false},
		{"another tool's", "mycel", "--providers.file.watch=true", false},
	} {
		var d frontDoor
		doc := fmt.Sprintf(`{"metadata":{"labels":{"app.kubernetes.io/managed-by":%q}},"spec":{"template":{"spec":{"containers":[{"args":["--ping=true",%q]}]}}}}`, tc.owner, tc.arg)
		if err := json.Unmarshal([]byte(doc), &d); err != nil {
			t.Fatal(err)
		}
		if got := d.needsIngress(); got != tc.want {
			t.Errorf("%s: %v, want %v", tc.name, got, tc.want)
		}
	}
	if (&frontDoor{}).needsIngress() {
		t.Error("an unlabelled Traefik is not axon's to change")
	}
}

// Access stays read-only (but for an Ingress's status), and the class is created only when the cluster has none.
func TestFrontDoorAccess(t *testing.T) {
	kinds := func(withClass bool) map[string]int {
		n := map[string]int{}
		for _, o := range frontDoorAccess("shop-dev", "traefik", withClass) {
			n[fmt.Sprint(o["kind"])]++
			rules, _ := o["rules"].([]any)
			for _, r := range rules {
				for _, v := range r.(map[string]any)["verbs"].([]any) {
					if v != "get" && v != "list" && v != "watch" && fmt.Sprint(r.(map[string]any)["resources"]) != "[ingresses/status]" {
						t.Errorf("%s allows %v on %v", o["kind"], v, r)
					}
				}
			}
		}
		return n
	}
	if n := kinds(true); n["IngressClass"] != 1 || n["ClusterRole"] != 1 || n["Role"] != 1 || n["ServiceAccount"] != 1 {
		t.Errorf("%v", n)
	}
	if n := kinds(false); n["IngressClass"] != 0 {
		t.Errorf("an IngressClass the cluster has is not ours to apply: %v", n)
	}
}
