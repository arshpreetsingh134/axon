package commands

import (
	"encoding/json"
	"testing"

	"axon/internal/deploy"
)

func TestPublicJWKOfAGeneratedProofKey(t *testing.T) {
	key, err := deploy.NewSigningKeyPEM()
	if err != nil {
		t.Fatal(err)
	}
	raw, err := publicJWK(key)
	if err != nil {
		t.Fatal(err)
	}
	var j map[string]string
	if err := json.Unmarshal(raw, &j); err != nil {
		t.Fatal(err)
	}
	if j["kty"] != "EC" || j["crv"] != "P-256" || j["alg"] != "ES256" || j["use"] != "sig" || len(j["x"]) != 43 || len(j["y"]) != 43 {
		t.Fatalf("unexpected JWK %s", raw)
	}
	if _, err := publicJWK("not a key"); err == nil {
		t.Fatal("a non-PEM key was accepted")
	}
}
