package kube

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"go.yaml.in/yaml/v3"

	"github.com/hellosyed/kubebrake/internal/config"
)

// Target is the cluster a command goes to.
type Target struct {
	Context, Cluster, Server string
	// ClusterFlag and ServerFlag are set if a flag replaces what the context
	// says. The names it replaces then don't make the target safe.
	ClusterFlag, ServerFlag bool
	// Unknown says why the target isn't known. It is empty if it is.
	Unknown string
}

func (t Target) String() string {
	var parts []string
	if t.Context != "" {
		parts = append(parts, fmt.Sprintf("context %q", t.Context))
	}
	if t.Cluster != "" && t.Cluster != t.Context {
		parts = append(parts, fmt.Sprintf("cluster %q", t.Cluster))
	}
	if t.Server != "" && (t.ServerFlag || len(parts) == 0) {
		parts = append(parts, fmt.Sprintf("server %q", t.Server))
	}
	return strings.Join(parts, ", ")
}

// Group tells how the config treats the target. One production name is enough
// to make it production, even if the rest of the target isn't known.
func (t Target) Group(c *config.Config) config.Group {
	names := []string{t.Context, t.Cluster, t.Server}
	for _, name := range names {
		if name != "" && c.IsProduction(name) {
			return config.Production
		}
	}
	if t.Unknown != "" {
		return config.Other
	}
	switch {
	case t.ServerFlag:
		names = names[2:]
	case t.ClusterFlag:
		names = names[1:]
	}
	for _, name := range names {
		if name != "" && c.IsSafe(name) {
			return config.Safe
		}
	}
	return config.Other
}

// Kubeconfig is the part of a kubeconfig that this tool needs.
type Kubeconfig struct {
	Current  string            // the current context
	Contexts map[string]string // the cluster of each context
	Servers  map[string]string // the address of each cluster
}

// kubeconfigFile leaves out the users, and with them all credentials.
type kubeconfigFile struct {
	CurrentContext string `yaml:"current-context"`
	Contexts       []struct {
		Name    string `yaml:"name"`
		Context struct {
			Cluster string `yaml:"cluster"`
		} `yaml:"context"`
	} `yaml:"contexts"`
	Clusters []struct {
		Name    string `yaml:"name"`
		Cluster struct {
			Server string `yaml:"server"`
		} `yaml:"cluster"`
	} `yaml:"clusters"`
}

const maxKubeconfig = 16 << 20

// ReadKubeconfig merges files the way kubectl does: the first file that sets a
// value wins, and files that don't exist are left out.
func ReadKubeconfig(files []string) (*Kubeconfig, error) {
	k := &Kubeconfig{Contexts: map[string]string{}, Servers: map[string]string{}}
	found := false
	for _, file := range files {
		info, err := os.Stat(file)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if !info.Mode().IsRegular() || info.Size() > maxKubeconfig {
			return nil, fmt.Errorf("%s is not a kubeconfig file", file)
		}
		data, err := os.ReadFile(file) //nolint:gosec // the file the command would use
		if err != nil {
			return nil, err
		}
		var f kubeconfigFile
		if err := yaml.Unmarshal(data, &f); err != nil {
			// The YAML error could quote a credential, so leave it out.
			return nil, fmt.Errorf("%s is not valid YAML", file)
		}
		found = true
		if k.Current == "" {
			k.Current = f.CurrentContext
		}
		for _, c := range f.Contexts {
			if _, ok := k.Contexts[c.Name]; !ok {
				k.Contexts[c.Name] = c.Context.Cluster
			}
		}
		for _, c := range f.Clusters {
			if _, ok := k.Servers[c.Name]; !ok {
				k.Servers[c.Name] = c.Cluster.Server
			}
		}
	}
	if !found {
		return nil, fmt.Errorf("there is no kubeconfig at %s", strings.Join(files, string(filepath.ListSeparator)))
	}
	return k, nil
}
