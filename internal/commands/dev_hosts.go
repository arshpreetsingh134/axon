package commands

import (
	"crypto/ecdsa"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"axon/internal/deploy"
	"axon/internal/descriptor"
	"axon/internal/dotenv"
	"axon/internal/official"
	"axon/internal/secrets"
	"axon/internal/sh"
	"axon/internal/ui"
)

// The app-core runtime Secrets of a dev namespace (SPEC.md Appendix C.16). The reference tool creates them on its first deploy;
// a dev deploy creates them itself, so a namespace comes up from nothing with `up --build` alone:
//   - mycel-host-<member> (proof-key): each host's P-256 proof key; the IAM configuration carries its public half;
//   - mycel-iam-signing-keys (key.pem): the IAM's token signing key;
//   - mycel-iam-provider-secrets (keycloak, providers): the identity provider's client secret.
// Existing Secrets are kept: a key is generated only where none exists. Values are never printed.

var axonLabels = map[string]any{"app.kubernetes.io/managed-by": "axon"}

// readSecretData returns a Secret's decoded data, or nil when it does not exist.
func readSecretData(ctx, ns, name string) (map[string]string, error) {
	out, err := sh.Output("kubectl", "--context", ctx, "-n", ns, "get", "secret", name, "-o", "json")
	if err != nil {
		if strings.Contains(err.Error(), "NotFound") || strings.Contains(err.Error(), "not found") {
			return nil, nil
		}
		return nil, fmt.Errorf("read Secret %s: %w", name, err)
	}
	var s struct {
		Data map[string]string `json:"data"`
	}
	if err := json.Unmarshal([]byte(out), &s); err != nil {
		return nil, fmt.Errorf("read Secret %s: %w", name, err)
	}
	data := map[string]string{}
	for k, v := range s.Data {
		b, err := base64.StdEncoding.DecodeString(v)
		if err != nil {
			return nil, fmt.Errorf("Secret %s key %s: %w", name, k, err)
		}
		data[k] = string(b)
	}
	return data, nil
}

// applySecret creates or replaces an Opaque Secret from plain values (sent on stdin, never written to disk).
func applySecret(ctx, ns, name string, data map[string]string) error {
	enc := map[string]string{}
	for k, v := range data {
		enc[k] = base64.StdEncoding.EncodeToString([]byte(v))
	}
	obj, _ := json.Marshal(map[string]any{"apiVersion": "v1", "kind": "Secret", "type": "Opaque",
		"metadata": map[string]any{"name": name, "namespace": ns, "labels": axonLabels}, "data": enc})
	res, err := sh.Run(sh.Cmd{Name: "kubectl", Args: []string{"--context", ctx, "-n", ns, "apply", "-f", "-"}, Stdin: string(obj)})
	if err != nil {
		msg := ""
		if res != nil {
			msg = strings.TrimSpace(res.Stderr)
		}
		return fmt.Errorf("write Secret %s: %w\n%s", name, err, msg)
	}
	return nil
}

// publicJWK is the public half of a PKCS#8 P-256 private key as the IAM configuration lists it.
func publicJWK(pemText string) (json.RawMessage, error) {
	b, _ := pem.Decode([]byte(pemText))
	if b == nil {
		return nil, fmt.Errorf("not a PEM key")
	}
	k, err := x509.ParsePKCS8PrivateKey(b.Bytes)
	if err != nil {
		return nil, err
	}
	ek, ok := k.(*ecdsa.PrivateKey)
	if !ok || ek.Curve.Params().Name != "P-256" {
		return nil, fmt.Errorf("not a P-256 key")
	}
	pad := func(v []byte) string {
		out := make([]byte, 32)
		copy(out[32-len(v):], v)
		return base64.RawURLEncoding.EncodeToString(out)
	}
	j, _ := json.Marshal(map[string]string{"alg": "ES256", "crv": "P-256", "kty": "EC", "use": "sig",
		"x": pad(ek.PublicKey.X.Bytes()), "y": pad(ek.PublicKey.Y.Bytes())})
	return j, nil
}

// ensureHostKeys makes each app-core member's proof-key Secret exist and returns the public JWK of every key it holds. In a dry
// run a missing Secret is only reported.
func ensureHostKeys(desc *official.Descriptor, ctx, ns string, dry bool) (map[string]json.RawMessage, error) {
	keys := map[string]json.RawMessage{}
	var created []string
	for _, member := range official.AppCoreMembers(desc) {
		name := official.HostSecretName(member)
		data, err := readSecretData(ctx, ns, name)
		if err != nil {
			return nil, err
		}
		key := data["proof-key"]
		if key == "" {
			if dry {
				ui.Sub("would create Secret %s (the host proof key of %s)", name, member)
				continue
			}
			if key, err = deploy.NewSigningKeyPEM(); err != nil {
				return nil, err
			}
			if err := applySecret(ctx, ns, name, map[string]string{"proof-key": key}); err != nil {
				return nil, err
			}
			created = append(created, member)
		}
		jwk, err := publicJWK(key)
		if err != nil {
			return nil, fmt.Errorf("Secret %s: proof-key: %w", name, err)
		}
		keys[member] = jwk
	}
	if len(created) > 0 {
		ui.Sub("created the host proof key of %s", strings.Join(created, ", "))
	}
	return keys, nil
}

// developerValue is a value the developer provides: the secret store, then <infra>/.env, then the process environment.
func developerValue(m *descriptor.Model, envName, ctx, key string) (string, bool) {
	if st := secrets.New(ctx, descriptor.Slug(m.C.Name), envName); st.Available() {
		if v, err := st.Values(); err == nil {
			if x, ok := v[key]; ok {
				return x, true
			}
		}
	}
	if v, err := dotenv.Read(filepath.Join(m.Infra, ".env")); err == nil {
		if x, ok := v[key]; ok {
			return x, true
		}
	}
	return os.LookupEnv(key)
}

// resolveRef expands a pure ${NAME} reference from the developer's values ("" when unset); any other text is returned as is.
func resolveRef(m *descriptor.Model, envName, ctx, v string) string {
	if name, ok := dotenv.IsPureRef(v); ok {
		x, _ := developerValue(m, envName, ctx, name)
		return x
	}
	return v
}

// ensureIAMSecrets makes the IAM's signing-key and identity-provider Secrets exist (when the descriptor has an IAM app). The
// signing key is the one the classic deploy keeps at [fabric.iam] signing_key (default <infra>/secrets/iam_signing_key.pem),
// generated there when absent; the provider secret is [fabric.keycloak] secret, kept in step with the descriptor.
func ensureIAMSecrets(m *descriptor.Model, desc *official.Descriptor, envName, ctx, ns string, dry bool) error {
	hasIAM := false
	for _, a := range desc.App {
		if a.Kind == "iam" {
			hasIAM = true
		}
	}
	if !hasIAM {
		return nil
	}
	data, err := readSecretData(ctx, ns, "mycel-iam-signing-keys")
	if err != nil {
		return err
	}
	if data["key.pem"] == "" {
		path := filepath.Join(m.Infra, "secrets", "iam_signing_key.pem")
		if iam := m.C.Fabric.IAM; iam != nil && iam.SigningKey != "" {
			path = iam.SigningKey
			if !filepath.IsAbs(path) {
				path = filepath.Join(m.Dir, path)
			}
		}
		if dry {
			ui.Sub("would create Secret mycel-iam-signing-keys (from %s, generated when absent)", rel2(m.Dir, path))
		} else {
			key := ""
			if b, err := os.ReadFile(path); err == nil {
				key = string(b)
			} else {
				if key, err = deploy.NewSigningKeyPEM(); err != nil {
					return err
				}
				if err := deploy.WriteSigningKey(path, key); err != nil {
					return err
				}
				ui.Note("generated the IAM signing key %s (ES256, 0600)", rel2(m.Dir, path))
			}
			if err := applySecret(ctx, ns, "mycel-iam-signing-keys", map[string]string{"key.pem": key}); err != nil {
				return err
			}
			ui.Sub("created Secret mycel-iam-signing-keys")
		}
	}

	kc, _ := desc.Fabric["keycloak"].(map[string]any)
	if kc == nil {
		return nil
	}
	raw, _ := kc["secret"].(string)
	secret := resolveRef(m, envName, ctx, raw)
	if secret == "" {
		return fmt.Errorf("[fabric.keycloak] secret %q has no value: set it in %s", raw, filepath.Join(m.L.Infra, ".env"))
	}
	providers, _ := json.Marshal(map[string]string{"keycloak": secret})
	want := map[string]string{"keycloak": secret, "providers": string(providers)}
	have, err := readSecretData(ctx, ns, "mycel-iam-provider-secrets")
	if err != nil {
		return err
	}
	if have["keycloak"] == want["keycloak"] && have["providers"] == want["providers"] {
		return nil
	}
	if dry {
		ui.Sub("would write Secret mycel-iam-provider-secrets ([fabric.keycloak] secret)")
		return nil
	}
	if err := applySecret(ctx, ns, "mycel-iam-provider-secrets", want); err != nil {
		return err
	}
	ui.Sub("wrote Secret mycel-iam-provider-secrets ([fabric.keycloak] secret)")
	return nil
}

// sortedNames lists a map's keys in order.
func sortedNames[V any](m map[string]V) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// ensureGeneratedSecrets creates each Secret the rendered workloads read (a secretKeyRef without `optional`) that does not
// exist and holds only a generated password: clickhouse-<role> (key "password"), which the reference tool creates with
// ClickHouse. Others are reported by the rollout. Values are never printed.
func ensureGeneratedSecrets(objs []official.Object, ctx, ns string, dry bool) error {
	want := map[string]string{} // secret → key
	var walk func(v any)
	walk = func(v any) {
		switch x := v.(type) {
		case map[string]any:
			if ref, ok := x["secretKeyRef"].(map[string]any); ok && ref["optional"] != true {
				name, _ := ref["name"].(string)
				key, _ := ref["key"].(string)
				if strings.HasPrefix(name, "clickhouse-") && key == "password" {
					want[name] = key
				}
			}
			for _, c := range x {
				walk(c)
			}
		case []any:
			for _, c := range x {
				walk(c)
			}
		}
	}
	for _, o := range objs {
		walk(map[string]any(o))
	}
	for _, name := range sortedNames(want) {
		data, err := readSecretData(ctx, ns, name)
		if err != nil {
			return err
		}
		if data[want[name]] != "" {
			continue
		}
		if dry {
			ui.Sub("would create Secret %s (a generated password)", name)
			continue
		}
		if err := applySecret(ctx, ns, name, map[string]string{want[name]: deploy.RandomSecret(32)}); err != nil {
			return err
		}
		ui.Sub("created Secret %s (a generated password)", name)
	}
	return nil
}
