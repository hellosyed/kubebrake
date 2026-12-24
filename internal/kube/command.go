package kube

import (
	"strings"

	"github.com/hellosyed/kubebrake/internal/config"
)

// Command is what a kubectl or helm command line does.
type Command struct {
	// Name is the command as people know it, such as "kubectl rollout restart".
	Name string
	Kind config.Kind
	// Why explains a kind that isn't obvious from the name.
	Why string

	// Where it goes. A nil field isn't set.
	Kubeconfig, Context, Cluster, Server *Arg
	// Loose is set if an argument that isn't known could change where it goes.
	Loose bool

	// UseContext is the context that this command makes the current one.
	UseContext *Arg
	// EditsConfig is set if the command changes a kubeconfig in another way.
	EditsConfig bool
}

const (
	read    = config.Read
	write   = config.Write
	destroy = config.Destroy
	unknown = config.Unknown
)

var kubectlFlags = flagSet{
	globalValue: set(`as as-group as-uid as-user-extra cache-dir certificate-authority client-certificate client-key cluster
		context kubeconfig kuberc namespace password profile profile-output request-timeout server tls-server-name token user
		username v vmodule log-flush-frequency`),
	globalSwitch: set(`insecure-skip-tls-verify match-server-version warnings-as-errors disable-compression help version`),
	globalShort:  "nsv",
	long: set(`selector filename output template field-selector field-manager timeout grace-period type patch patch-file replicas
		container image kustomize from-literal from-file from-env-file overrides override-type subresource to-revision revision
		current-replicas resource-version for label-columns sort-by chunk-size port target-port env annotations labels copy-to
		custom pod-selector address limits requests min max cpu memory name prune-allowlist restart tail since since-time
		pod-running-timeout target set-image protocol external-ip load-balancer-ip session-affinity cluster-ip schedule verb
		resource resource-name clusterrole role serviceaccount group hard scopes docker-server docker-username docker-password
		docker-email cert key max-log-requests skip-wait-for-delete-timeout raw`),
	short: "lfockLp",
}

var helmFlags = flagSet{
	globalValue: set(`kube-context kubeconfig kube-apiserver kube-as-group kube-as-user kube-ca-file kube-tls-server-name kube-token
		namespace registry-config repository-cache repository-config burst-limit qps color colour content-cache`),
	globalSwitch: set(`debug kube-insecure-skip-tls-verify help`),
	globalShort:  "n",
	long: set(`values set set-string set-file set-json set-literal version timeout history-max description post-renderer
		post-renderer-args output repo username password keyring ca-file cert-file key-file filter max offset revision labels
		selector show-only kube-version api-versions name-template cascade destination`),
	short: "folm",
}

// The subcommands of kubectl. A subcommand that isn't here is a plugin, or too
// new for this list, and counts as unknown.
var kubectlVerbs = verbs(`
	read: get describe logs log top explain api-resources api-versions version cluster-info diff wait events options help
		completion kustomize plugin convert
	write: create apply annotate label patch edit set expose autoscale scale run exec attach cp port-forward proxy debug
		cordon uncordon taint certificate replace
	destroy: delete drain
	read: rollout/status rollout/history auth/can-i auth/whoami apply/view-last-applied
	write: rollout/restart rollout/undo rollout/pause rollout/resume auth/reconcile apply/set-last-applied apply/edit-last-applied
	read: config/view config/get-contexts config/current-context config/get-clusters config/get-users
		config/use-context config/use config/rename-context config/delete-context config/delete-cluster config/delete-user
		config/unset config/set config/set-cluster config/set-credentials config/set-context
	read: kuberc/view kuberc/set
`)

var helmVerbs = verbs(`
	read: list ls status history hist search show inspect template lint version env create package pull fetch push verify
		completion help get repo dependency dep dependencies registry plugin
	write: install upgrade rollback test
	destroy: uninstall delete del un
`)

func verbs(table string) map[string]config.Kind {
	m := map[string]config.Kind{}
	kind := unknown
	for word := range strings.FieldsSeq(table) {
		if name, ok := strings.CutSuffix(word, ":"); ok {
			_ = kind.UnmarshalText([]byte(name))
			continue
		}
		m[word] = kind
		if group, _, ok := strings.Cut(word, "/"); ok {
			if _, exists := m[group]; !exists {
				m[group] = unknown
			}
		}
	}
	return m
}

// The subcommands that support --dry-run.
var dryRunVerbs = set(`annotate apply autoscale cordon create delete drain expose label patch replace run scale set taint uncordon
	rollout/undo auth/reconcile apply/set-last-applied install upgrade uninstall un del rollback`)

// ParseKubectl reads the arguments of kubectl.
func ParseKubectl(args []Arg, extra map[string]config.Kind) Command {
	p := kubectlFlags.parse(args)
	c := Command{
		Kubeconfig: p.value("kubeconfig"), Context: p.value("context"), Cluster: p.value("cluster"), Server: p.value("server", "-s"),
		Loose: p.loose,
	}
	verb, sub := c.classify("kubectl", &p, kubectlVerbs, extra)
	if c.Kind == unknown || c.Kind == read && verb != "config" {
		return c
	}
	replicas := p.value("replicas")
	switch {
	case verb == "config":
		c.configEffect(sub, &p)
	case p.on("local") && (verb == "set" || verb == "label" || verb == "annotate" || verb == "patch"):
		c.Kind, c.Why = read, "--local"
	case (verb == "replace" || verb == "apply") && p.on("force"):
		c.Kind, c.Why = destroy, "--force deletes and recreates objects"
	case verb == "apply" && p.on("prune"):
		c.Kind, c.Why = destroy, "--prune deletes objects"
	case verb == "scale" && replicas != nil && replicas.Known && strings.Trim(replicas.Text, "0") == "":
		c.Kind, c.Why = destroy, "it scales to zero"
	case verb == "taint" && hasNoExecute(p.positional):
		c.Kind, c.Why = destroy, "NoExecute evicts pods"
	}
	return c
}

func hasNoExecute(args []Arg) bool {
	for _, a := range args {
		if strings.HasSuffix(a.Text, ":NoExecute") {
			return true
		}
	}
	return false
}

// configEffect notes how "kubectl config" changes the target of later commands.
func (c *Command) configEffect(sub string, p *parsed) {
	switch sub {
	case "use-context", "use":
		if len(p.positional) > 2 {
			c.UseContext = &p.positional[2]
		}
	case "rename-context", "delete-context", "delete-cluster", "unset", "set", "set-cluster":
		c.EditsConfig = true
	case "set-context":
		// Only the cluster matters. Setting a namespace is common and harmless.
		c.EditsConfig = c.Cluster != nil || c.Loose
	}
}

// ParseHelm reads the arguments of helm.
func ParseHelm(args []Arg, extra map[string]config.Kind) Command {
	p := helmFlags.parse(args)
	c := Command{Kubeconfig: p.value("kubeconfig"), Context: p.value("kube-context"), Server: p.value("kube-apiserver"), Loose: p.loose}
	verb, _ := c.classify("helm", &p, helmVerbs, extra)
	if verb == "upgrade" && c.Kind == write && (p.on("force") || p.on("force-replace")) {
		c.Kind, c.Why = destroy, "--force deletes and recreates objects"
	}
	return c
}

// classify finds the subcommand and its kind.
func (c *Command) classify(tool string, p *parsed, table, extra map[string]config.Kind) (verb, sub string) {
	c.Name = tool
	if p.lost {
		c.Why = "its subcommand is only known when it runs"
		return "", ""
	}
	if len(p.positional) == 0 {
		c.Kind = read // prints the help
		return "", ""
	}
	first := p.positional[0]
	if !first.Known {
		c.Why = "its subcommand is only known when it runs"
		return "", ""
	}
	verb = first.Text
	c.Name += " " + verb

	// What the user's config says comes first, and the longest name wins.
	words := []string{tool}
	for _, a := range p.positional {
		if !a.Known || len(words) > 4 {
			break
		}
		words = append(words, a.Text)
	}
	for n := len(words); n > 1; n-- {
		if kind, ok := extra[strings.Join(words[:n], " ")]; ok {
			c.Name, c.Kind = strings.Join(words[:n], " "), kind
			return verb, ""
		}
	}

	kind, ok := table[verb]
	key := verb
	if len(p.positional) > 1 {
		second := p.positional[1]
		if k, isSub := table[verb+"/"+second.Text]; isSub && second.Known {
			sub, kind, key = second.Text, k, verb+"/"+second.Text
			c.Name += " " + sub
		}
	}
	c.Kind = kind
	group := ok && kind == unknown
	switch {
	case p.on("help") || p.on("-h"), group && len(p.positional) == 1:
		c.Kind, c.Why = read, "it prints the help"
	case group && !p.positional[1].Known:
		c.Why = "its subcommand is only known when it runs"
	case group:
		c.Name += " " + p.positional[1].Text
		c.Why = "kubebrake doesn't know this subcommand"
	case !ok:
		c.Why = "kubebrake doesn't know this subcommand"
	case kind != read && dryRunVerbs[key] && dryRun(p):
		c.Kind, c.Why = read, "--dry-run"
	}
	return verb, sub
}

func dryRun(p *parsed) bool {
	v, ok := p.flags["dry-run"]
	if !ok || !v.Known {
		return false
	}
	switch v.Text {
	case "", "client", "server", "true":
		return true
	}
	return false
}
