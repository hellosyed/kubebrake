package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func load(t *testing.T, text string) (*Config, error) {
	t.Helper()
	file := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(file, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
	return Load(file)
}

func TestPatterns(t *testing.T) {
	c := Default()
	for name, want := range map[string]Group{
		"prod": Production, "eu-prod-1": Production, "PROD": Production, "production": Production, "prd1": Production,
		"arn:aws:eks:eu-west-1:1:cluster/prod": Production, "https://api.prod.example.com": Production,
		"nonprod": Other, "my-preprod-1": Other, "staging": Other, "test-prod": Production,
		"kind-a": Safe, "minikube": Safe, "minikube-2": Other,
	} {
		got := Other
		switch {
		case c.IsProduction(name):
			got = Production
		case c.IsSafe(name):
			got = Safe
		}
		if got != want {
			t.Errorf("%s: got %s, want %s", name, got, want)
		}
	}
}

func TestLoad(t *testing.T) {
	c, err := load(t, `
production: ["live-*"]
policy:
  production: {write: deny}
aliases: {kp: kubectl --context live-eu}
commands: {kubectl cnpg status: read}
`)
	if err != nil {
		t.Fatal(err)
	}
	if !c.IsProduction("live-eu") || c.IsProduction("prod") {
		t.Error("a list should replace the default")
	}
	if !c.IsSafe("kind-a") {
		t.Error("a list that isn't set should keep its default")
	}
	if got := c.Policy.Production; got != (Rule{Read: Allow, Write: Deny, Destroy: Deny}) {
		t.Errorf("policy: %+v", got)
	}
	if c.Aliases["kp"] == "" || c.Aliases["k"] != "kubectl" || c.Commands["kubectl cnpg status"] != Read {
		t.Error("a map should add to the default")
	}
	for _, text := range []string{"", "# only a comment\n"} {
		if _, err := load(t, text); err != nil {
			t.Errorf("%q: %v", text, err)
		}
	}
	if _, err := Load(filepath.Join(t.TempDir(), "missing.yaml")); err != nil {
		t.Errorf("a missing file is fine: %v", err)
	}
}

func TestLoadErrors(t *testing.T) {
	for text, want := range map[string]string{
		"prodution: [x]":                       "prodution",
		"production: [":                        "yaml",
		`production: ["a["]`:                   "not a valid pattern",
		`safe: [""]`:                           "not a valid pattern",
		"policy: {production: {write: maybe}}": "not allow, ask or deny",
		"commands: {neat: read}":               "has to start with",
		"commands: {kubectl neat: unknown}":    "not read, write or destroy",
		`aliases: {k: ""}`:                     "has no command",
	} {
		c, err := load(t, text)
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: got %v, want %q", text, err, want)
		}
		if c == nil || !c.IsProduction("prod") {
			t.Errorf("%s: want the defaults next to the error", text)
		}
	}
}

func TestPath(t *testing.T) {
	for want, env := range map[string]map[string]string{
		"/h/.config/kubebrake/config.yaml": {"HOME": "/h"},
		"/x/kubebrake/config.yaml":         {"HOME": "/h", "XDG_CONFIG_HOME": "/x"},
		"/c.yaml":                          {"HOME": "/h", "XDG_CONFIG_HOME": "/x", "KUBEBRAKE_CONFIG": "/c.yaml"},
	} {
		if got := Path(env); got != want {
			t.Errorf("got %s, want %s", got, want)
		}
	}
}
