package commands

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"axon/internal/descriptor"
	"axon/internal/official"
	"axon/internal/sh"
	"axon/internal/ui"
)

// The local Helix of a dev namespace (SPEC.md Appendix C.17). The apps call HELIX_URL=http://helix:7373 with auth "none",
// which they accept only for that in-namespace name. A dev deploy runs the storage engine [product.helix] pins in a namespace of
// its own (so its data survives a deleted app namespace), loads the bundle [product.helix] local_bundle_version names from the
// workspace's local_bundle_checkout, installs the model into an empty database, and makes the app namespace's `helix` Service
// an ExternalName to it. It never migrates or empties a database that holds data: a Helix on another model is reported.

// localHelix is where the local Helix runs.
type localHelix struct {
	Namespace, Container, Database string
	Version, Checkout, Manifest    string
	Image                          string
}

const helixBundleRoot = "/data/.helix.storage/storage_engine"

// helixPlan reads [product.helix] and the overlay's [helix]; nil when the cluster has no local storage-engine bundle.
func helixPlan(m *descriptor.Model, desc *official.Descriptor) *localHelix {
	p, ok := desc.Product["helix"]
	cfg := m.Overlay.Helix
	if !ok || cfg.Skip || p.Mode != "storage-engine" || p.LocalBundleVersion == "" || p.LocalBundleCheckout == "" || p.Image == "" {
		return nil
	}
	slug := descriptor.Slug(m.C.Name)
	h := &localHelix{Namespace: or(cfg.Namespace, slug+"-helix"), Container: or(cfg.PostgresContainer, slug+"-postgres"),
		Database: or(cfg.Database, "helix"), Version: p.LocalBundleVersion, Manifest: p.LocalBundleManifest, Image: p.Image,
		Checkout: p.LocalBundleCheckout}
	if !filepath.IsAbs(h.Checkout) {
		h.Checkout = filepath.Join(m.Root, h.Checkout)
	}
	return h
}

// hookVars are the variables the post-deploy hooks get about the local Helix.
func (h *localHelix) hookVars() map[string]string {
	if h == nil {
		return nil
	}
	return map[string]string{"AXON_HELIX_NAMESPACE": h.Namespace, "AXON_HELIX_POSTGRES": h.Container, "AXON_HELIX_DATABASE": h.Database,
		"AXON_HELIX_BUNDLE": h.Version}
}

func (h *localHelix) k(ctx string, args ...string) (string, error) {
	return sh.Output("kubectl", append([]string{"--context", ctx, "-n", h.Namespace}, args...)...)
}

// engine runs the storage engine's CLI in the running Helix pod; it returns the output and the exit code.
func (h *localHelix) engine(ctx string, args ...string) (string, int) {
	cmd := exec.Command("kubectl", append([]string{"--context", ctx, "-n", h.Namespace, "exec", "deploy/helix", "-c", "helix", "--",
		"/usr/local/bin/mycel_storage_engine"}, args...)...)
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	err := cmd.Run()
	code := 0
	if ee, ok := err.(*exec.ExitError); ok {
		code = ee.ExitCode()
	} else if err != nil {
		code = -1
	}
	return out.String(), code
}

// ensureLocalHelix makes the local Helix exist, run the pinned bundle and answer under the app namespace's `helix` name.
func ensureLocalHelix(m *descriptor.Model, desc *official.Descriptor, envName, ctx, appNS string, dry bool) (*localHelix, error) {
	h := helixPlan(m, desc)
	if h == nil {
		return nil, nil
	}
	bundle := filepath.Join(h.Checkout, ".helix.storage", "storage_engine")
	manifest := filepath.Join(bundle, "bundles", h.Version, "MANIFEST.json")
	if h.Manifest != "" {
		b, err := os.ReadFile(manifest)
		if err != nil {
			return nil, fmt.Errorf("Helix bundle %s: %w (check out %s)", h.Version, err, rel2(m.Root, h.Checkout))
		}
		sum := sha256.Sum256(b)
		if hex.EncodeToString(sum[:]) != h.Manifest {
			return nil, fmt.Errorf("Helix bundle %s in %s does not match [product.helix] local_bundle_manifest_sha256 (pull the checkout)",
				h.Version, rel2(m.Root, h.Checkout))
		}
	}

	_, err := h.k(ctx, "get", "deployment", "helix", "-o", "name")
	exists := err == nil
	if !exists {
		if dry {
			ui.Sub("would run a local Helix in namespace %s (database %s in container %s) with bundle %s", h.Namespace, h.Database, h.Container, h.Version)
			return h, nil
		}
		if err := h.create(m, desc, envName, ctx); err != nil {
			return nil, err
		}
	} else if dry {
		ui.Sub("local Helix: namespace %s", h.Namespace)
		return h, nil
	}
	if err := h.waitRunning(ctx, 5*time.Minute); err != nil {
		return nil, err
	}
	if err := h.loadBundle(ctx, bundle); err != nil {
		return nil, err
	}
	if err := h.point(ctx, appNS); err != nil {
		return nil, err
	}
	return h, nil
}

// create lays a new local Helix: its database, the credentials Secret, a volume, the engine and its Service.
func (h *localHelix) create(m *descriptor.Model, desc *official.Descriptor, envName, ctx string) error {
	ui.Step("local Helix: namespace %s, database %s in container %s", h.Namespace, h.Database, h.Container)
	pw, ok := developerValue(m, envName, ctx, "POSTGRES_PASSWORD")
	if !ok || pw == "" {
		return fmt.Errorf("local Helix: POSTGRES_PASSWORD has no value (it is in %s once the fabric is up)", filepath.Join(m.L.Infra, ".env"))
	}
	if !descriptor.SafeName(strings.ReplaceAll(h.Database, "_", "-")) {
		return fmt.Errorf("local Helix: database name %q is not safe", h.Database)
	}
	have, err := sh.Output("docker", "exec", h.Container, "psql", "-U", "mycel", "-d", "postgres", "-tAc",
		"select 1 from pg_database where datname = '"+h.Database+"'")
	if err != nil {
		return fmt.Errorf("local Helix: Postgres container %s: %w", h.Container, err)
	}
	if strings.TrimSpace(have) != "1" {
		if _, err := sh.Output("docker", "exec", h.Container, "psql", "-U", "mycel", "-d", "postgres", "-c", "CREATE DATABASE "+h.Database); err != nil {
			return fmt.Errorf("local Helix: create database %s: %w", h.Database, err)
		}
		ui.Sub("created database %s", h.Database)
	}
	port := fabricInt(desc, "postgres", "port")
	if h.Container != descriptor.Slug(m.C.Name)+"-postgres" {
		port = 5432 // another container: reached by its OrbStack/Docker name on the default port
	}
	host := "host.docker.internal"
	if h.Container != descriptor.Slug(m.C.Name)+"-postgres" {
		host = h.Container + ".orb.local"
	}
	dsn := fmt.Sprintf("postgres://mycel:%s@%s:%d/%s?sslmode=disable", url.QueryEscape(pw), host, port, h.Database)

	labels := map[string]any{"app.kubernetes.io/name": "helix", "app": "helix", "app.kubernetes.io/managed-by": "axon"}
	sel := map[string]any{"app.kubernetes.io/name": "helix"}
	objs := []map[string]any{
		{"apiVersion": "v1", "kind": "Namespace", "metadata": map[string]any{"name": h.Namespace, "labels": axonLabels}},
		{"apiVersion": "v1", "kind": "PersistentVolumeClaim", "metadata": map[string]any{"name": "helix-files", "namespace": h.Namespace, "labels": axonLabels},
			"spec": map[string]any{"accessModes": []any{"ReadWriteOnce"}, "resources": map[string]any{"requests": map[string]any{"storage": "5Gi"}}}},
		{"apiVersion": "apps/v1", "kind": "Deployment", "metadata": map[string]any{"name": "helix", "namespace": h.Namespace, "labels": labels},
			"spec": map[string]any{"replicas": 1, "strategy": map[string]any{"type": "Recreate"}, "selector": map[string]any{"matchLabels": sel},
				"template": map[string]any{"metadata": map[string]any{"labels": labels}, "spec": map[string]any{
					"containers": []any{map[string]any{"name": "helix", "image": h.Image, "command": []any{"/usr/local/bin/mycel_storage_engine", "serve"},
						"env": []any{envVal("MYCEL_HTTP_ADDR", "0.0.0.0:7373"), envVal("STORAGE_ALLOW_NETWORK", "1"),
							envVal("STORAGE_BUNDLE_ROOT", helixBundleRoot), envVal("STORAGE_ROOT", "/data/storage-objects"),
							map[string]any{"name": "STORAGE_PG_URL", "valueFrom": map[string]any{"secretKeyRef": map[string]any{"name": "helix-storage-engine-credentials", "key": "url"}}}},
						"ports":          []any{map[string]any{"containerPort": 7373, "name": "http"}},
						"readinessProbe": map[string]any{"exec": map[string]any{"command": []any{"/usr/local/bin/mycel_storage_engine", "entities", "readiness"}}, "periodSeconds": 10, "timeoutSeconds": 8},
						"volumeMounts":   []any{map[string]any{"name": "files", "mountPath": "/data"}}}},
					"volumes": []any{map[string]any{"name": "files", "persistentVolumeClaim": map[string]any{"claimName": "helix-files"}}}}}}},
		{"apiVersion": "v1", "kind": "Service", "metadata": map[string]any{"name": "helix", "namespace": h.Namespace, "labels": labels},
			"spec": map[string]any{"selector": sel, "ports": []any{map[string]any{"name": "http", "port": 7373, "targetPort": 7373}}}},
	}
	if _, err := sh.Run(sh.Cmd{Name: "kubectl", Args: []string{"--context", ctx, "apply", "-f", "-"}, Stdin: mustJSON(objs[0])}); err != nil {
		return fmt.Errorf("local Helix: namespace: %w", err)
	}
	if err := applySecret(ctx, h.Namespace, "helix-storage-engine-credentials", map[string]string{"url": dsn}); err != nil {
		return err
	}
	for _, o := range objs[1:] {
		if res, err := sh.Run(sh.Cmd{Name: "kubectl", Args: []string{"--context", ctx, "apply", "-f", "-"}, Stdin: mustJSON(o)}); err != nil {
			return fmt.Errorf("local Helix: %s: %w\n%s", o["kind"], err, strings.TrimSpace(res.Stderr))
		}
	}
	return nil
}

func mustJSON(v any) string { b, _ := json.Marshal(v); return string(b) }

func envVal(k, v string) map[string]any { return map[string]any{"name": k, "value": v} }

// waitRunning waits for the engine's pod to run (it is not ready until its model is installed).
func (h *localHelix) waitRunning(ctx string, d time.Duration) error {
	deadline := time.Now().Add(d)
	for {
		out, _ := h.k(ctx, "get", "pods", "-l", "app.kubernetes.io/name=helix", "-o",
			`jsonpath={range .items[*]}{.metadata.deletionTimestamp}|{.status.phase}{"\n"}{end}`)
		for _, l := range strings.Split(out, "\n") {
			if l == "|Running" {
				return nil
			}
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("the local Helix in namespace %s did not start (kubectl -n %s describe pod -l app.kubernetes.io/name=helix)", h.Namespace, h.Namespace)
		}
		time.Sleep(3 * time.Second)
	}
}

// loadBundle makes the engine run the pinned bundle on an installed model. A Helix that already runs another bundle is
// reported and left as it is (moving a database that holds data to another model is the developer's decision).
func (h *localHelix) loadBundle(ctx, bundle string) error {
	cur := ""
	if out, err := h.k(ctx, "exec", "deploy/helix", "-c", "helix", "--", "cat", helixBundleRoot+"/current.json"); err == nil {
		var c struct {
			V string `json:"bundle_version"`
		}
		_ = json.Unmarshal([]byte(out), &c)
		cur = c.V
	}
	if cur != "" && cur != h.Version {
		ui.Warn("the local Helix in %s runs bundle %s; the cluster pins %s. Move it when you are ready (the cluster's Helix reset script, or "+
			"`mycel_storage_engine entities model migrate` in the pod); the apps may refuse the older model until then", h.Namespace, cur, h.Version)
		return nil
	}
	if cur == "" {
		if _, err := h.k(ctx, "exec", "deploy/helix", "-c", "helix", "--", "test", "-f", helixBundleRoot+"/bundles/"+h.Version+"/MANIFEST.json"); err != nil {
			ui.Sub("copying Helix bundle %s into the engine's volume", h.Version)
			files := []string{"bundles/" + h.Version}
			if _, err := h.k(ctx, "exec", "deploy/helix", "-c", "helix", "--", "test", "-f", helixBundleRoot+"/database.yaml"); err != nil {
				for _, f := range []string{"database.yaml", "normalize-ledger.json", "normalize.yaml", "postgres.yaml", "structure.yaml", "schema_inventory"} {
					if _, err := os.Stat(filepath.Join(bundle, f)); err == nil {
						files = append(files, f)
					}
				}
			}
			tar := exec.Command("tar", append([]string{"-cf", "-", "-C", bundle}, files...)...)
			tar.Env = append(os.Environ(), "COPYFILE_DISABLE=1")
			put := exec.Command("kubectl", "--context", ctx, "-n", h.Namespace, "exec", "-i", "deploy/helix", "-c", "helix", "--",
				"sh", "-c", "mkdir -p "+helixBundleRoot+" && tar -xf - -C "+helixBundleRoot)
			pipe, err := tar.StdoutPipe()
			if err != nil {
				return err
			}
			put.Stdin = pipe
			var stderr bytes.Buffer
			put.Stderr = &stderr
			if err := put.Start(); err != nil {
				return err
			}
			if err := tar.Run(); err != nil {
				return fmt.Errorf("local Helix: pack bundle %s: %w", h.Version, err)
			}
			if err := put.Wait(); err != nil {
				return fmt.Errorf("local Helix: copy bundle %s: %w\n%s", h.Version, err, strings.TrimSpace(stderr.String()))
			}
		}
		if out, code := h.engine(ctx, "entities", "model", "publish", h.Version); code != 0 {
			return fmt.Errorf("local Helix: publish bundle %s: %s", h.Version, strings.TrimSpace(out))
		}
		ui.Sub("Helix bundle %s published", h.Version)
	}
	switch out, code := h.engine(ctx, "entities", "readiness"); code {
	case 0:
		return nil
	case 3: // the database is reachable but not on this model: an empty database gets it; install refuses any other generation
		if out, code := h.engine(ctx, "entities", "model", "install", "--yes"); code != 0 {
			return fmt.Errorf("local Helix: install model %s: %s", h.Version, strings.TrimSpace(out))
		}
		ui.Sub("Helix model %s installed", h.Version)
		return nil
	default:
		return fmt.Errorf("local Helix is not ready (readiness exit %d): %s", code, strings.TrimSpace(out))
	}
}

// point makes the app namespace's `helix` name the local Helix: an ExternalName Service, and no Helix of its own running.
func (h *localHelix) point(ctx, appNS string) error {
	target := "helix." + h.Namespace + ".svc.cluster.local"
	k := func(args ...string) (string, error) {
		return sh.Output("kubectl", append([]string{"--context", ctx, "-n", appNS}, args...)...)
	}
	if cur, _ := k("get", "service", "helix", "-o", "jsonpath={.spec.type}/{.spec.externalName}"); cur != "ExternalName/"+target {
		if cur != "" {
			if _, err := k("delete", "service", "helix", "--wait=true"); err != nil {
				return fmt.Errorf("replace Service helix: %w", err)
			}
		}
		svc := map[string]any{"apiVersion": "v1", "kind": "Service", "metadata": map[string]any{"name": "helix", "namespace": appNS,
			"labels": map[string]any{"app": "helix", "app.kubernetes.io/managed-by": "axon"}},
			"spec": map[string]any{"type": "ExternalName", "externalName": target, "ports": []any{map[string]any{"name": "http", "port": 7373, "targetPort": 7373}}}}
		if res, err := sh.Run(sh.Cmd{Name: "kubectl", Args: []string{"--context", ctx, "apply", "-f", "-"}, Stdin: mustJSON(svc)}); err != nil {
			return fmt.Errorf("Service helix: %w\n%s", err, strings.TrimSpace(res.Stderr))
		}
		ui.Sub("Service helix in %s now reaches the local Helix (%s)", appNS, target)
	}
	if r, err := k("get", "deployment", "helix", "-o", "jsonpath={.spec.replicas}"); err == nil && r != "0" && r != "" {
		if _, err := k("scale", "deployment/helix", "--replicas=0"); err != nil {
			return err
		}
		ui.Sub("scaled deployment/helix in %s to 0 (the local Helix serves instead)", appNS)
	}
	return nil
}
