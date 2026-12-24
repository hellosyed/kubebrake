// Package config reads the user's settings: which clusters are production, and
// what happens to each kind of command there.
package config

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"

	"go.yaml.in/yaml/v3"
)

// Decision is what happens to a command. A higher value is stricter.
type Decision int

const (
	Allow Decision = iota
	Ask
	Deny
)

func (d Decision) String() string {
	switch d {
	case Allow:
		return "allow"
	case Ask:
		return "ask"
	case Deny:
		return "deny"
	}
	return "unknown"
}

func (d *Decision) UnmarshalText(text []byte) error {
	switch string(text) {
	case "allow":
		*d = Allow
	case "ask":
		*d = Ask
	case "deny":
		*d = Deny
	default:
		return fmt.Errorf("%q is not allow, ask or deny", text)
	}
	return nil
}

// Kind is how much harm a command can do.
type Kind int

const (
	Unknown Kind = iota
	Read
	Write
	Destroy
)

func (k Kind) String() string {
	switch k {
	case Read:
		return "read"
	case Write:
		return "write"
	case Destroy:
		return "destroy"
	case Unknown:
	}
	return "unknown"
}

func (k *Kind) UnmarshalText(text []byte) error {
	switch string(text) {
	case "read":
		*k = Read
	case "write":
		*k = Write
	case "destroy":
		*k = Destroy
	default:
		return fmt.Errorf("%q is not read, write or destroy", text)
	}
	return nil
}

// Rule is what happens to each kind of command on one group of clusters.
type Rule struct {
	Read    Decision `yaml:"read"`
	Write   Decision `yaml:"write"`
	Destroy Decision `yaml:"destroy"`
}

// For returns the decision for a kind of command.
func (r Rule) For(k Kind) Decision {
	switch k {
	case Read:
		return r.Read
	case Write:
		return r.Write
	case Destroy:
		return r.Destroy
	case Unknown:
	}
	return Ask
}

// Policy has a rule for each group of clusters.
type Policy struct {
	Production Rule `yaml:"production"`
	Other      Rule `yaml:"other"`
	Safe       Rule `yaml:"safe"`
}

// Config is the whole config file.
type Config struct {
	// Production and Safe are glob patterns for the name of a context, the name
	// of a cluster, or the address of a server.
	Production []string `yaml:"production"`
	Safe       []string `yaml:"safe"`
	Policy     Policy   `yaml:"policy"`
	// Aliases maps the name of a shell alias to the command it stands for.
	Aliases map[string]string `yaml:"aliases"`
	// Commands says what plugins do, such as "kubectl neat": read.
	Commands map[string]Kind `yaml:"commands"`
}

// Group says how a cluster is treated.
type Group int

const (
	Other Group = iota
	Safe
	Production
)

func (g Group) String() string {
	switch g {
	case Production:
		return "production"
	case Safe:
		return "safe"
	case Other:
	}
	return "other"
}

// Default returns the settings that apply without a config file.
func Default() *Config {
	c := &Config{
		Production: []string{"*prod*", "*prd*", "!*nonprod*", "!*non-prod*", "!*preprod*", "!*pre-prod*"},
		Safe:       []string{"kind-*", "k3d-*", "minikube", "docker-desktop", "rancher-desktop", "colima", "orbstack"},
		Policy: Policy{
			Production: Rule{Read: Allow, Write: Ask, Destroy: Deny},
			Other:      Rule{Read: Allow, Write: Ask, Destroy: Ask},
			Safe:       Rule{Read: Allow, Write: Allow, Destroy: Allow},
		},
		Aliases:  map[string]string{"k": "kubectl", "kubecolor": "kubectl"},
		Commands: map[string]Kind{},
	}
	for name, args := range ohMyZsh {
		c.Aliases[name] = "kubectl " + args
	}
	for _, plugin := range []string{
		"kubectl neat", "kubectl tree", "kubectl who-can", "kubectl view-secret", "kubectl stern",
		"kubectl krew", "kubectl ns", "helm diff",
	} {
		c.Commands[plugin] = Read
	}
	return c
}

// ohMyZsh has the aliases of Oh My Zsh's kubectl plugin that can change
// something. Claude Code loads the aliases of the user's shell.
var ohMyZsh = map[string]string{
	"kca": "", "kaf": "apply -f", "kapk": "apply -k", "keti": "exec -t -i",
	"kcuc": "config use-context", "kcsc": "config set-context", "kcdc": "config delete-context", "kcrc": "config rename-context",
	"kdel": "delete", "kdelf": "delete -f", "kdelk": "delete -k",
	"kdelp": "delete pods", "kdels": "delete svc", "kdeli": "delete ingress", "kdelns": "delete namespace",
	"kdelcm": "delete configmap", "kdelsec": "delete secret", "kdeld": "delete deployment", "kdelss": "delete statefulset",
	"kdelno": "delete node", "kdelpvc": "delete pvc", "kdelsa": "delete sa", "kdelds": "delete daemonset",
	"kdelcj": "delete cronjob", "kdelj": "delete job",
	"kep": "edit pods", "kes": "edit svc", "kei": "edit ingress", "kens": "edit namespace", "kecm": "edit configmap",
	"kesec": "edit secret", "ked": "edit deployment", "kers": "edit replicaset", "kess": "edit statefulset",
	"keno": "edit node", "kepvc": "edit pvc", "keds": "edit daemonset", "kecj": "edit cronjob", "kej": "edit job",
	"ksd": "scale deployment", "ksss": "scale statefulset",
	"krrd": "rollout restart deployment", "krrss": "rollout restart statefulset", "kru": "rollout undo",
	"kpf": "port-forward", "kcp": "cp",
}

// Path returns where the config file is, given the user's environment.
func Path(env map[string]string) string {
	if p := env["KUBEBRAKE_CONFIG"]; p != "" {
		return p
	}
	dir := env["XDG_CONFIG_HOME"]
	if dir == "" {
		dir = filepath.Join(env["HOME"], ".config")
	}
	return filepath.Join(dir, "kubebrake", "config.yaml")
}

// Load reads a config file on top of the defaults. A missing file is fine. A
// list in the file replaces the default list, and a map adds to it. With an
// error, it returns the defaults too.
func Load(file string) (*Config, error) {
	data, err := os.ReadFile(file) //nolint:gosec // the user's own config file
	if errors.Is(err, fs.ErrNotExist) {
		return Default(), nil
	}
	if err != nil {
		return Default(), err
	}
	c := Default()
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	if err := dec.Decode(c); err != nil && !errors.Is(err, io.EOF) {
		return Default(), fmt.Errorf("%s: %w", file, err)
	}
	if err := c.check(); err != nil {
		return Default(), fmt.Errorf("%s: %w", file, err)
	}
	return c, nil
}

func (c *Config) check() error {
	for _, list := range [][]string{c.Production, c.Safe} {
		for _, p := range list {
			if _, err := path.Match(strings.TrimPrefix(p, "!"), ""); err != nil || strings.TrimPrefix(p, "!") == "" {
				return fmt.Errorf("%q is not a valid pattern", p)
			}
		}
	}
	for name, command := range c.Aliases {
		if strings.TrimSpace(command) == "" {
			return fmt.Errorf("alias %q has no command", name)
		}
	}
	for name := range c.Commands {
		if tool, rest, _ := strings.Cut(name, " "); (tool != "kubectl" && tool != "helm") || rest == "" {
			return fmt.Errorf("command %q has to start with kubectl or helm, followed by a subcommand", name)
		}
	}
	return nil
}

// IsProduction and IsSafe match a name against the patterns.
func (c *Config) IsProduction(name string) bool { return match(c.Production, name) }
func (c *Config) IsSafe(name string) bool       { return match(c.Safe, name) }

// match goes through the patterns in order, and the last one that fits decides.
// A pattern that starts with "!" takes a name out again. A "*" matches slashes
// too, because cluster names can be ARNs and URLs.
func match(patterns []string, name string) bool {
	flat := strings.NewReplacer("/", "\x01")
	name = flat.Replace(strings.ToLower(name))
	found := false
	for _, p := range patterns {
		p, negated := strings.CutPrefix(strings.ToLower(p), "!")
		if ok, _ := path.Match(flat.Replace(p), name); ok {
			found = !negated
		}
	}
	return found
}
