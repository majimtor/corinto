//go:build integration

package main

import (
	"crypto/rand"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/majimtor/corinto/contract/contracttest"
	"github.com/majimtor/corinto/internal/webhook"
)

// A source created through the API is sealed under the key of the
// environment of the process: the whole way, from the variable to the row.
// Whoever holds that key opens the secret the creation answered with, and
// whoever holds another opens nothing.
func TestTheAPIProcessSealsTheSecretOfASourceUnderTheKeyOfItsEnvironment(t *testing.T) {
	env, pool := migrated(t)
	workspaceID, _ := printed(t, env, "create-workspace", "--name", "Acme")["id"].(string)
	credential, _ := printed(t, env, "issue-key", "--workspace", workspaceID, "--name", "Deploy pipeline",
		"--scope", "webhooks:write")["key"].(string)
	log := process(t, env, "api")
	url := "http://" + announced(t, log, "api listening") + "/v1/webhook-sources"

	request, err := http.NewRequestWithContext(t.Context(), http.MethodPost, url, strings.NewReader(`{"name":"Checkout of the shop"}`))
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Authorization", "Bearer "+credential)
	// The client checks the answer against the contract.
	response, err := contracttest.Client(t).Do(request)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = response.Body.Close() }()
	var created struct {
		ID     string `json:"id"`
		Secret string `json:"secret"`
	}
	if err := json.NewDecoder(response.Body).Decode(&created); err != nil || response.StatusCode != http.StatusCreated || created.Secret == "" {
		t.Fatalf("POST /v1/webhook-sources = %d, %v; want 201 and a source with its secret", response.StatusCode, err)
	}

	under := func(written string) *webhook.Sources {
		t.Helper()
		key, err := webhook.ParseKey(written)
		if err != nil {
			t.Fatal(err)
		}
		sealer, err := webhook.NewSealer(key)
		if err != nil {
			t.Fatal(err)
		}
		return webhook.NewSources(pool, sealer, rand.Reader)
	}
	_, secrets, err := under(env("CORINTO_SECRETS_KEY")).Signing(t.Context(), created.ID)
	if err != nil || len(secrets) != 1 || secrets[0].Text() != created.Secret {
		t.Errorf("under the key of the environment the secret of the source is not the one the creation answered with: err = %v", err)
	}
	if _, _, err := under(drawnKey()).Signing(t.Context(), created.ID); !errors.Is(err, webhook.ErrSealed) {
		t.Errorf("under another key: err = %v, want %v", err, webhook.ErrSealed)
	}
	if written := log.String(); strings.Contains(written, created.Secret) || strings.Contains(written, strings.TrimPrefix(created.Secret, "whsec_")) {
		t.Error("the log of the api process carries the secret of the source")
	}
}
