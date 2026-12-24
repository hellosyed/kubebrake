// Package guard decides whether a shell command may run. It follows the command
// line through the shell's syntax, finds every kubectl and helm command in it,
// and works out what each one does and which cluster it goes to.
package guard

import (
	"errors"
	"fmt"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"mvdan.cc/sh/v3/syntax"

	"github.com/hellosyed/kubebrake/internal/config"
	"github.com/hellosyed/kubebrake/internal/kube"
)

// Options is everything a decision depends on, apart from the kubeconfig files.
type Options struct {
	Config *config.Config
	// ConfigError is set if the config file is broken. Then only commands that
	// read are allowed.
	ConfigError error
	// Env is the environment that the command will run in.
	Env map[string]string
	// Dir is the directory that the command will run in.
	Dir string
}

// Result is the decision, with a sentence for each command that led to it.
type Result struct {
	Decision config.Decision
	Reasons  []string
	// Seen lists every kubectl and helm command that was found.
	Seen []Finding
}

// Finding is the decision for one kubectl or helm command.
type Finding struct {
	Decision config.Decision
	Command  string
	Kind     config.Kind
	Target   string
	Group    config.Group
}

const (
	maxSteps  = 5000
	maxWorlds = 24
	maxDepth  = 16
	maxLength = 1 << 18 // of the command, and of any value in it
	maxWords  = 5000
	maxTime   = 2 * time.Second
)

var errTooComplex = errors.New("too complex")

type eval struct {
	opts   Options
	result Result
	steps  int
	start  time.Time
	depth  int
	// inWrapper is set while the arguments of an unfamiliar program are
	// searched for a command. A subcommand that isn't known is then no reason
	// to ask, because the word "kubectl" could mean anything.
	inWrapper bool
	kubectls  map[string]*kube.Kubeconfig
}

// Check decides whether a shell command may run.
func Check(command string, opts Options) Result {
	e := &eval{opts: opts, start: time.Now(), kubectls: map[string]*kube.Kubeconfig{}}
	w := &world{vars: map[string]variable{}, cwd: opts.Dir, paramsKnown: true}
	for name, value := range opts.Env {
		w.vars[name] = variable{vals: []string{value}, known: true, exported: true}
	}
	func() {
		defer func() {
			if r := recover(); r != nil {
				if err, ok := r.(error); !ok || !errors.Is(err, errTooComplex) {
					panic(r)
				}
				e.report(config.Ask, "The command is too complex to check.")
			}
		}()
		if len(command) > maxLength {
			panic(errTooComplex)
		}
		e.run(command, []*world{w}, stdin{})
	}()
	return e.result
}

func (e *eval) report(d config.Decision, reason string) {
	if d > e.result.Decision {
		e.result.Decision, e.result.Reasons = d, nil
	}
	if d == e.result.Decision && d > config.Allow && !slices.Contains(e.result.Reasons, reason) {
		e.result.Reasons = append(e.result.Reasons, reason)
	}
}

func (e *eval) step() {
	if e.steps++; e.steps > maxSteps || time.Since(e.start) > maxTime {
		panic(errTooComplex)
	}
}

func (e *eval) enter() func() {
	if e.depth++; e.depth > maxDepth {
		panic(errTooComplex)
	}
	return func() { e.depth-- }
}

var toolNames = regexp.MustCompile(`(?i)\b(kubectl|helm)\b`)

// mentions tells whether a text that can't be parsed could be about a cluster.
func (e *eval) mentions(text string) bool {
	if toolNames.MatchString(text) {
		return true
	}
	for _, word := range strings.FieldsFunc(text, func(r rune) bool { return strings.ContainsRune(" \t\n;|&()`'\"", r) }) {
		if _, ok := e.opts.Config.Aliases[word]; ok {
			return true
		}
	}
	return false
}

// run parses and follows a shell script.
func (e *eval) run(script string, ws []*world, in stdin) outcome {
	defer e.enter()()
	var file *syntax.File
	var err error
	for _, lang := range []syntax.LangVariant{syntax.LangBash, syntax.LangZsh} {
		if file, err = syntax.NewParser(syntax.Variant(lang)).Parse(strings.NewReader(script), ""); err == nil {
			return e.stmts(file.Stmts, ws, in)
		}
	}
	if e.mentions(script) {
		e.report(config.Ask, "The command mentions kubectl or helm, but it can't be parsed as shell.")
	}
	return outcome{ok: ws, fail: ws}
}

var kubectlName = regexp.MustCompile(`^kubectl([-._]?v?\d[\d.]*)?$`)

// base returns the name of a program without its directory. macOS ignores the
// case of file names, so KUBECTL runs kubectl.
func base(name string) string {
	name = strings.TrimPrefix(name, "=") // zsh: =kubectl is the path of kubectl
	return strings.TrimSuffix(strings.ToLower(filepath.Base(name)), ".exe")
}

func (e *eval) isKubectl(name string) bool {
	name = base(name)
	return kubectlName.MatchString(name) || e.opts.Config.Aliases[name] == "kubectl"
}

// kubectl and helm check one command and follow what it does to the kubeconfig.
func (e *eval) kubectl(w *world, args []kube.Arg) outcome {
	c := kube.ParseKubectl(args, e.opts.Config.Commands)
	e.decide(w, c)
	key, files := e.kubeconfig(w, c)
	switch {
	case c.EditsConfig:
		return either(w.onDisk(func(d *disk) { d.lost = true }))
	case c.UseContext != nil && (!c.UseContext.Known || files == nil):
		return either(w.onDisk(func(d *disk) { d.lost = true }))
	case c.UseContext != nil:
		return e.useContext(w, key, files, c.UseContext.Text)
	}
	return either(w)
}

func (e *eval) useContext(w *world, key string, files []string, name string) outcome {
	next := w.onDisk(func(d *disk) { d.currentKey, d.current, d.lost = key, name, false })
	if k, err := e.read(w, files); err == nil {
		if _, ok := k.Contexts[name]; ok {
			return works(next)
		}
	}
	// The context isn't there, so the switch is likely to fail. The next
	// command may run anyway, with the old context.
	return outcome{ok: []*world{next}, fail: []*world{w}}
}

func (e *eval) helm(w *world, args []kube.Arg) outcome {
	c := kube.ParseHelm(args, e.opts.Config.Commands)
	if c.Context == nil {
		c.Context = envArg(w, "HELM_KUBECONTEXT")
	}
	if c.Server == nil {
		c.Server = envArg(w, "HELM_KUBEAPISERVER")
	}
	e.decide(w, c)
	return either(w)
}

func envArg(w *world, name string) *kube.Arg {
	v, ok := w.vars[name]
	if !ok || !v.exported {
		return nil
	}
	if !v.known {
		return &kube.Arg{Text: "$" + name}
	}
	if s := strings.Join(v.vals, " "); s != "" {
		a := kube.Literal(s)
		return &a
	}
	return nil
}

func (e *eval) decide(w *world, c kube.Command) {
	if e.inWrapper && c.Kind == config.Unknown && c.Name != "kubectl" && c.Name != "helm" {
		return
	}
	target := e.target(w, c)
	group := target.Group(e.opts.Config)
	policy := e.opts.Config.Policy
	d := config.Ask
	switch {
	case c.Kind == config.Unknown:
	case group == config.Production:
		d = policy.Production.For(c.Kind)
	case target.Unknown != "":
		d = policy.Other.For(c.Kind)
		if c.Kind != config.Read {
			d = max(d, config.Ask)
		}
	case group == config.Safe:
		d = policy.Safe.For(c.Kind)
	default:
		d = policy.Other.For(c.Kind)
	}
	if e.opts.ConfigError != nil && c.Kind != config.Read {
		d = max(d, config.Ask)
	}

	finding := Finding{Decision: d, Command: c.Name, Kind: c.Kind, Target: target.String(), Group: group}
	if finding.Target == "" {
		finding.Target = "unknown"
	}
	e.result.Seen = append(e.result.Seen, finding)
	e.report(d, sentence(c, target, group, e.opts.ConfigError))
}

func sentence(c kube.Command, t kube.Target, g config.Group, configErr error) string {
	var b strings.Builder
	b.WriteString(c.Name)
	if c.Why != "" {
		fmt.Fprintf(&b, " (%s)", c.Why)
	}
	switch name := t.String(); {
	case g == config.Production:
		fmt.Fprintf(&b, " goes to production, %s.", name)
	case t.Unknown != "":
		fmt.Fprintf(&b, " goes to a cluster that isn't known: %s.", t.Unknown)
	case g == config.Safe:
		fmt.Fprintf(&b, " goes to %s.", name)
	default:
		fmt.Fprintf(&b, " goes to %s, which is neither in the production nor in the safe list.", name)
	}
	if configErr != nil {
		fmt.Fprintf(&b, " The config file can't be used: %s.", strings.Join(strings.Fields(configErr.Error()), " "))
	}
	return b.String()
}

// kubeconfig finds the files that a command would read. The files are nil if
// they aren't known.
func (e *eval) kubeconfig(w *world, c kube.Command) (key string, files []string) {
	if w.disk.remote {
		return "", nil
	}
	list := ""
	switch v := w.vars["KUBECONFIG"]; {
	case c.Kubeconfig != nil && !c.Kubeconfig.Known:
		return "", nil
	case c.Kubeconfig != nil && c.Kubeconfig.Text != "":
		// The flag takes one file, not a list.
		if p := w.path(c.Kubeconfig.Text); p != "" {
			return p, []string{p}
		}
		return "", nil
	case v.exported && !v.known:
		return "", nil
	case v.exported:
		list = strings.Join(v.vals, " ")
	case len(v.vals) > 0:
		// Set but not exported. Whether kubectl sees it depends on the shell's
		// options and on the startup files.
		return "", nil
	}
	for _, p := range filepath.SplitList(list) {
		if p == "" {
			continue
		}
		if p = w.path(p); p == "" {
			return "", nil
		}
		files = append(files, p)
	}
	if len(files) == 0 {
		home := w.vars["HOME"]
		if !home.known || len(home.vals) != 1 || home.vals[0] == "" {
			return "", nil
		}
		files = []string{filepath.Join(home.vals[0], ".kube", "config")}
	}
	return strings.Join(files, string(filepath.ListSeparator)), files
}

func (e *eval) read(w *world, files []string) (*kube.Kubeconfig, error) {
	for _, f := range files {
		if _, ok := w.disk.files[f]; ok {
			return nil, fmt.Errorf("%s changes while the command runs", f)
		}
	}
	key := strings.Join(files, "\x00")
	if k, ok := e.kubectls[key]; ok {
		return k, nil
	}
	k, err := kube.ReadKubeconfig(files)
	if err == nil {
		e.kubectls[key] = k
	}
	return k, err
}

// target works out the cluster that a command goes to.
func (e *eval) target(w *world, c kube.Command) kube.Target {
	var t kube.Target
	unknown := func(why string) {
		if t.Unknown == "" {
			t.Unknown = why
		}
	}
	set := func(field *string, a *kube.Arg, flag string) bool {
		if a == nil || a.Known && a.Text == "" {
			return false
		}
		if !a.Known {
			// What is known of the name may already say "prod".
			*field = a.Prefix
			unknown(flag + " is only known when the command runs")
			return true
		}
		*field = a.Text
		return true
	}
	hasContext := set(&t.Context, c.Context, "the context")
	hasCluster := set(&t.Cluster, c.Cluster, "the cluster")
	hasServer := set(&t.Server, c.Server, "the server")
	if c.Loose {
		unknown("an unquoted variable or a list from another command could contain flags")
	}
	t.ClusterFlag, t.ServerFlag = hasCluster, hasServer

	key, files := e.kubeconfig(w, c)
	if files == nil {
		named := hasServer || hasContext && c.Context.Known
		if !named || w.disk.remote {
			unknown("its kubeconfig is only known when it runs")
		}
		return t
	}
	k, err := e.read(w, files)
	if err != nil {
		if !hasContext && !hasServer {
			unknown(err.Error())
		}
		k = &kube.Kubeconfig{}
	}
	if !hasContext {
		overlaps := false
		for _, f := range files {
			overlaps = overlaps || slices.Contains(filepath.SplitList(w.disk.currentKey), f)
		}
		switch {
		case w.disk.lost:
			unknown("an earlier command changes the current context")
		case w.disk.currentKey == key:
			t.Context = w.disk.current
		case overlaps:
			unknown("an earlier command changes the current context")
		default:
			t.Context = k.Current
			if t.Context == "" && !hasCluster && !hasServer {
				unknown("the kubeconfig has no current context")
			}
		}
	}
	if !hasCluster {
		t.Cluster = k.Contexts[t.Context]
	}
	if !hasServer {
		t.Server = k.Servers[t.Cluster]
	}
	return t
}
