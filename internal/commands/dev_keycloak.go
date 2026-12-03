package commands

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"time"

	"axon/internal/descriptor"
	"axon/internal/official"
	"axon/internal/ui"
)

// keycloakAdmin is a session on a dev namespace's Keycloak admin API (the master realm's admin user).
type keycloakAdmin struct {
	base, token string
	http        *http.Client
}

// keycloakSignIn signs in to Keycloak's admin API at base (its front-door URL).
func keycloakSignIn(base, user, password string) (*keycloakAdmin, error) {
	k := &keycloakAdmin{base: strings.TrimRight(base, "/"), http: &http.Client{Timeout: 20 * time.Second}}
	form := url.Values{"client_id": {"admin-cli"}, "username": {user}, "password": {password}, "grant_type": {"password"}}
	resp, err := k.http.PostForm(k.base+"/realms/master/protocol/openid-connect/token", form)
	if err != nil {
		return nil, fmt.Errorf("Keycloak at %s: %w", k.base, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return nil, fmt.Errorf("Keycloak at %s refused the admin sign-in (HTTP %d)", k.base, resp.StatusCode)
	}
	var t struct {
		Token string `json:"access_token"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&t); err != nil || t.Token == "" {
		return nil, fmt.Errorf("Keycloak at %s: no admin token", k.base)
	}
	k.token = t.Token
	return k, nil
}

func (k *keycloakAdmin) do(method, path string, body any, out any) error {
	var r io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		r = bytes.NewReader(b)
	}
	req, _ := http.NewRequest(method, k.base+"/admin"+path, r)
	req.Header.Set("Authorization", "Bearer "+k.token)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := k.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 300))
		return fmt.Errorf("%s %s: HTTP %d %s", method, path, resp.StatusCode, strings.TrimSpace(string(b)))
	}
	if out != nil {
		return json.NewDecoder(resp.Body).Decode(out)
	}
	return nil
}

// userID is the Keycloak id (the OIDC subject) of the realm user with this email, "" when there is none.
func (k *keycloakAdmin) userID(realm, email string) (string, error) {
	var users []struct {
		ID    string `json:"id"`
		Email string `json:"email"`
	}
	if err := k.do("GET", "/realms/"+url.PathEscape(realm)+"/users?exact=true&email="+url.QueryEscape(email), nil, &users); err != nil {
		return "", err
	}
	for _, u := range users {
		if strings.EqualFold(u.Email, email) {
			return u.ID, nil
		}
	}
	return "", nil
}

// ensureRedirects adds "<origin>/*" to the client's redirect and post-logout URIs for every origin it lacks; it never removes
// one. It returns the origins it added (dry: would add, changing nothing).
func (k *keycloakAdmin) ensureRedirects(realm, clientID string, origins []string, dry bool) ([]string, error) {
	var clients []map[string]any
	if err := k.do("GET", "/realms/"+url.PathEscape(realm)+"/clients?clientId="+url.QueryEscape(clientID), nil, &clients); err != nil {
		return nil, err
	}
	if len(clients) == 0 {
		return nil, fmt.Errorf("realm %s has no client %s", realm, clientID)
	}
	c := clients[0]
	have := map[string]bool{}
	var uris []string
	if list, ok := c["redirectUris"].([]any); ok {
		for _, u := range list {
			s := fmt.Sprint(u)
			have[s], uris = true, append(uris, s)
		}
	}
	attrs, _ := c["attributes"].(map[string]any)
	if attrs == nil {
		attrs = map[string]any{}
	}
	logout := map[string]bool{}
	var logouts []string
	if s, _ := attrs["post.logout.redirect.uris"].(string); s != "" {
		for _, u := range strings.Split(s, "##") {
			logout[u], logouts = true, append(logouts, u)
		}
	}
	var added []string
	for _, o := range origins {
		u := strings.TrimRight(o, "/") + "/*"
		changed := false
		if !have[u] {
			have[u], uris, changed = true, append(uris, u), true
		}
		if !logout[u] {
			logout[u], logouts, changed = true, append(logouts, u), true
		}
		if changed {
			added = append(added, o)
		}
	}
	if len(added) == 0 || dry {
		sort.Strings(added)
		return added, nil
	}
	sort.Strings(uris)
	sort.Strings(logouts)
	c["redirectUris"] = uris
	attrs["post.logout.redirect.uris"] = strings.Join(logouts, "##")
	c["attributes"] = attrs
	if err := k.do("PUT", "/realms/"+url.PathEscape(realm)+"/clients/"+url.PathEscape(fmt.Sprint(c["id"])), c, nil); err != nil {
		return nil, err
	}
	sort.Strings(added)
	return added, nil
}

// ensureDevRedirects lets every app the dev namespace serves sign in through the identity provider: the [fabric.keycloak]
// client gets "<origin>/*" as a redirect and post-logout URI for each hosted app's front-door origin it lacks (SPEC.md
// Appendix C.16). It only adds; URIs another deploy registered stay.
func ensureDevRedirects(m *descriptor.Model, desc *official.Descriptor, env, ctx, keycloak string, origins map[string]string, dry bool) error {
	kc, _ := desc.Fabric["keycloak"].(map[string]any)
	realm, _ := kc["realm"].(string)
	client, _ := kc["client"].(string)
	if realm == "" || client == "" || keycloak == "" || len(origins) == 0 {
		return nil
	}
	want := make([]string, 0, len(origins))
	for _, o := range origins {
		want = append(want, o)
	}
	sort.Strings(want)
	pw, ok := developerValue(m, env, ctx, "KEYCLOAK_ADMIN_PASSWORD")
	if !ok || pw == "" {
		pw = "admin"
	}
	k, err := keycloakSignIn(keycloak, "admin", pw)
	if err != nil {
		return fmt.Errorf("sign-in redirect URIs: %w", err)
	}
	added, err := k.ensureRedirects(realm, client, want, dry)
	if err != nil {
		return fmt.Errorf("sign-in redirect URIs: %w", err)
	}
	if len(added) > 0 {
		verb := "added"
		if dry {
			verb = "would add"
		}
		ui.Sub("Keycloak client %s: %s the redirect URIs of %s", client, verb, strings.Join(added, ", "))
	}
	return nil
}
