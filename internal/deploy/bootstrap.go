package deploy

import (
	"fmt"
	"strings"

	"axon/internal/sh"
	"axon/internal/ui"
)

// FabricMissing says whether a Kubernetes environment has no fabric yet: its namespace, or the front door Service in it, does not exist
// (a first deploy, or one after `axon down` / a deleted namespace). Any other error reading it is returned.
func FabricMissing(ctx, ns string) (bool, error) {
	args := append(contextArgs(ctx), "-n", ns, "get", "service", "traefik", "-o", "name")
	_, err := sh.Run(sh.Cmd{Name: "kubectl", Args: args})
	if err == nil {
		return false, nil
	}
	if strings.Contains(err.Error(), "NotFound") || strings.Contains(err.Error(), "not found") {
		return true, nil
	}
	return false, fmt.Errorf("read the front door Service of %s: %w", ns, err)
}

// Bootstrap lays the fabric of a Kubernetes environment that has none: the namespace, the app env and Postgres credential Secrets,
// Postgres (the machine-local container for postgres = "docker") and the cluster's databases, the fabric's Services and workloads
// (Traefik, Keycloak, Temporal, tracing ...), Keycloak's provisioning and the post_fabric hooks. It deploys no app and seeds no IAM:
// it is what a pipeline-released dev namespace needs under the apps the official renderer deploys (SPEC.md Appendix C.11).
func (s *Session) Bootstrap() error {
	if s.Target != "k8s" {
		return fmt.Errorf("bootstrap: only a Kubernetes environment has a fabric to lay (target %s)", s.Target)
	}
	ui.Step("bootstrap %s/%s: no fabric in namespace %s yet", s.M.C.Name, s.Env.Name, s.Namespace)
	if err := s.reload(); err != nil {
		return err
	}
	if err := s.k8sPreflight(); err != nil {
		return err
	}
	if err := s.resolveSecrets(s.readClusterSecret); err != nil {
		return err
	}
	if err := s.preparePostgres(); err != nil {
		return err
	}
	if err := s.upK8sPhases(true); err != nil {
		return err
	}
	if !s.DryRun {
		ui.OK("fabric of %s/%s is up", s.M.C.Name, s.Env.Name)
	}
	return nil
}
