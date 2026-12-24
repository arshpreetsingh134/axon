package commands

import (
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"axon/internal/official"
	"axon/internal/sh"
	"axon/internal/ui"
)

// The dev front door (SPEC.md Appendix C.11). The fabric the bootstrap lays runs Traefik with static file routes, since the classic
// deploy knows every route when it generates them. The official renderer publishes each app as an Ingress instead, which that Traefik
// never reads: every app answered 404. So before the apps are deployed, a Traefik axon laid also gets the Kubernetes Ingress provider
// and the read access it needs. The file routes (the identity provider, Grafana ...) stay.

// frontDoor is what ensureFrontDoor reads of the running Traefik Deployment.
type frontDoor struct {
	Metadata struct {
		Labels map[string]string `json:"labels"`
	} `json:"metadata"`
	Spec struct {
		Template struct {
			Spec struct {
				Containers []struct {
					Args []string `json:"args"`
				} `json:"containers"`
			} `json:"spec"`
		} `json:"template"`
	} `json:"spec"`
}

// needsIngress says whether the front door is one axon laid that does not read Ingresses. Any other Traefik is its owner's.
func (d *frontDoor) needsIngress() bool {
	if d.Metadata.Labels["app.kubernetes.io/managed-by"] != "axon" || len(d.Spec.Template.Spec.Containers) == 0 {
		return false
	}
	for _, a := range d.Spec.Template.Spec.Containers[0].Args {
		if strings.HasPrefix(strings.ToLower(a), "--providers.kubernetesingress") {
			return false
		}
	}
	return true
}

// ensureFrontDoor makes the front door of a dev namespace serve the Ingresses of class in ns.
func ensureFrontDoor(ctx, ns, class string, dry bool) error {
	out, err := sh.Output("kubectl", "--context", ctx, "-n", ns, "get", "deployment", "traefik", "--ignore-not-found", "-o", "json")
	if err != nil {
		if dry && strings.Contains(err.Error(), "not found") { // no namespace yet
			return nil
		}
		return fmt.Errorf("read the front door: %w", err)
	}
	if out == "" {
		return nil
	}
	var d frontDoor
	if err := json.Unmarshal([]byte(out), &d); err != nil {
		return fmt.Errorf("read the front door: %w", err)
	}
	if !d.needsIngress() {
		return nil
	}
	if dry {
		ui.Sub("would make deployment/traefik serve the Ingresses of class %s in %s", class, ns)
		return nil
	}
	ui.Step("the front door does not read Ingresses yet: giving deployment/traefik the Kubernetes Ingress provider")
	existing, err := sh.Output("kubectl", "--context", ctx, "get", "ingressclass", class, "--ignore-not-found", "-o", "name")
	if err != nil {
		return fmt.Errorf("read ingressclass %s: %w", class, err)
	}
	list, err := json.Marshal(map[string]any{"apiVersion": "v1", "kind": "List", "items": frontDoorAccess(ns, class, existing == "")})
	if err != nil {
		return err
	}
	if res, err := sh.Run(sh.Cmd{Name: "kubectl", Args: []string{"--context", ctx, "apply", "-f", "-"}, Stdin: string(list), Timeout: time.Minute}); err != nil {
		return fmt.Errorf("give the front door read access to Ingresses: %w\n%s", err, strings.TrimSpace(res.Stderr))
	}
	patch, err := json.Marshal(frontDoorPatch(ns, class))
	if err != nil {
		return err
	}
	if res, err := sh.Run(sh.Cmd{Name: "kubectl", Args: []string{"--context", ctx, "-n", ns, "patch", "deployment", "traefik", "--type=json", "-p", string(patch)},
		Timeout: time.Minute}); err != nil {
		return fmt.Errorf("patch deployment/traefik: %w\n%s", err, strings.TrimSpace(res.Stderr))
	}
	if res, err := sh.Run(sh.Cmd{Name: "kubectl", Args: []string{"--context", ctx, "-n", ns, "rollout", "status", "deployment/traefik", "--timeout", "3m"},
		Timeout: 4 * time.Minute}); err != nil {
		return fmt.Errorf("deployment/traefik did not become ready: %w\n%s", err, strings.TrimSpace(res.Stderr+res.Stdout))
	}
	return nil
}

// frontDoorPatch adds the Ingress provider, limited to one class and namespace, and the account that may read them.
func frontDoorPatch(ns, class string) []map[string]any {
	add := func(path string, v any) map[string]any { return map[string]any{"op": "add", "path": path, "value": v} }
	args := "/spec/template/spec/containers/0/args/-"
	return []map[string]any{
		add(args, "--providers.kubernetesingress"),
		add(args, "--providers.kubernetesingress.ingressclass="+class),
		add(args, "--providers.kubernetesingress.namespaces="+ns),
		add("/spec/template/spec/serviceAccountName", "traefik"),
		add("/spec/template/spec/automountServiceAccountToken", true),
	}
}

// frontDoorAccess is the ServiceAccount Traefik runs as and its read-only access: Ingresses and what they route to in its own
// namespace, plus the cluster-wide IngressClasses and nodes its provider lists. The IngressClass itself only when there is none.
func frontDoorAccess(ns, class string, withClass bool) []official.Object {
	read := []any{"get", "list", "watch"}
	rule := func(group string, verbs []any, resources ...any) map[string]any {
		return map[string]any{"apiGroups": []any{group}, "resources": resources, "verbs": verbs}
	}
	const rbac = "rbac.authorization.k8s.io"
	subjects := []any{map[string]any{"kind": "ServiceAccount", "name": "traefik", "namespace": ns}}
	inNS := map[string]any{"name": "traefik", "namespace": ns}
	wide := map[string]any{"name": "traefik-" + ns}
	objs := []official.Object{
		{"apiVersion": "v1", "kind": "ServiceAccount", "metadata": inNS},
		{"apiVersion": rbac + "/v1", "kind": "Role", "metadata": inNS, "rules": []any{
			rule("", read, "services", "endpoints", "secrets"),
			rule("discovery.k8s.io", read, "endpointslices"),
			rule("networking.k8s.io", read, "ingresses"),
			rule("networking.k8s.io", []any{"update"}, "ingresses/status")}},
		{"apiVersion": rbac + "/v1", "kind": "RoleBinding", "metadata": inNS, "subjects": subjects,
			"roleRef": map[string]any{"apiGroup": rbac, "kind": "Role", "name": "traefik"}},
		{"apiVersion": rbac + "/v1", "kind": "ClusterRole", "metadata": wide, "rules": []any{
			rule("", read, "nodes"),
			rule("networking.k8s.io", read, "ingressclasses")}},
		{"apiVersion": rbac + "/v1", "kind": "ClusterRoleBinding", "metadata": wide, "subjects": subjects,
			"roleRef": map[string]any{"apiGroup": rbac, "kind": "ClusterRole", "name": "traefik-" + ns}},
	}
	if withClass {
		objs = append(objs, official.Object{"apiVersion": "networking.k8s.io/v1", "kind": "IngressClass",
			"metadata": map[string]any{"name": class}, "spec": map[string]any{"controller": "traefik.io/ingress-controller"}})
	}
	return objs
}
