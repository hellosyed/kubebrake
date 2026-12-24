package guard

import (
	"maps"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"mvdan.cc/sh/v3/syntax"

	"github.com/hellosyed/kubebrake/internal/config"
	"github.com/hellosyed/kubebrake/internal/kube"
)

func words(s string) map[string]bool {
	m := map[string]bool{}
	for w := range strings.FieldsSeq(s) {
		m[w] = true
	}
	return m
}

var (
	shells = words("sh bash zsh dash ksh mksh ash fish rbash")

	interpreter = regexp.MustCompile(`^(python|perl|ruby|node|nodejs|deno|bun|php|lua|osascript|pwsh|powershell|tclsh|expect)[\d.]*$`)

	// Programs that don't run their arguments. A kubectl in there is just text.
	inert = words(`echo printf grep egrep fgrep rg ag ack cat bat less more head tail ls ll which whereis man info tldr brew apt
		apt-get yum dnf apk pacman pip pip3 pipx npm yarn pnpm go cargo git gh touch rm mv cp test [ sed jq yq cut sort uniq tr wc
		diff basename dirname realpath readlink file stat chmod chown mkdir ln tar unzip curl wget code vim vi nano pgrep pkill
		killall ps kill sleep date true false open pbcopy tee sha256sum shasum md5 cosign hash rehash wait jobs`)

	// Programs that don't change the files they are given.
	readers = words(`echo printf grep egrep fgrep rg ag ack cat bat less more head tail ls ll test [ jq cut sort uniq tr wc diff
		basename dirname realpath readlink file stat chmod chown mkdir which open sha256sum shasum md5 export sleep date`)

	// Commands whose output is made for eval. They can change KUBECONFIG, but
	// not a cluster.
	setupTools = words(`direnv brew ssh-agent gpg-agent conda mamba micromamba pyenv rbenv nodenv goenv jenv fnm mise asdf starship
		zoxide atuin docker-machine opam dircolors luarocks fzf thefuck register-python-argcomplete`)

	// Tools that write credentials and a current context to the kubeconfig.
	contextTools = words(`aws gcloud az kind minikube k3d vcluster loft tsh doctl eksctl oc rancher talosctl kubie kubeswitch switcher
		switch linode-cli ibmcloud civo scw exo k0s k0sctl kops kubeadm colima orb kubelogin`)
	contextVerbs = words(`update-kubeconfig get-credentials create start connect login kubeconfig write-kubeconfig profile delete
		save merge use use-context ctx context export config-export switch`)
)

// wrapper is a program that runs its arguments as a command.
type wrapper struct {
	short string          // short flags that take a value
	long  map[string]bool // long flags that take a value
	skip  int             // arguments in front of the command
}

var wrappers = map[string]wrapper{
	"command": {}, "exec": {short: "a"}, "builtin": {}, "nohup": {}, "setsid": {}, "noglob": {}, "nocorrect": {}, "-": {},
	"time":       {short: "fo", long: words("format output")},
	"gtime":      {short: "fo", long: words("format output")},
	"timeout":    {short: "sk", long: words("signal kill-after"), skip: 1},
	"gtimeout":   {short: "sk", long: words("signal kill-after"), skip: 1},
	"nice":       {short: "n", long: words("adjustment")},
	"ionice":     {short: "cnpPu", long: words("class classdata")},
	"stdbuf":     {short: "ioe", long: words("input output error")},
	"caffeinate": {short: "tw"},
	"unbuffer":   {},
	"busybox":    {},
	"retry":      {short: "tdm", long: words("times delay")},
}

// ambiguous has wrappers whose names are also used as subcommands or options,
// as in "direnv exec . kubectl".
var ambiguous = words("- exec command time retry")

// call follows one command whose arguments are expanded.
func (e *eval) call(w *world, args []kube.Arg, in stdin) outcome {
	defer e.enter()()
	e.step()
	if len(args) == 0 {
		return either(w)
	}
	first := args[0]
	if !first.Known {
		return e.dynamic(w, args)
	}
	args = args[1:]
	if body, ok := w.funcs[first.Text]; ok {
		return e.function(w, body, args, in)
	}
	if text, ok := w.aliases[first.Text]; ok {
		next := w.clone()
		next.aliases = maps.Clone(w.aliases)
		delete(next.aliases, first.Text)
		return e.alias(next, text, args, in)
	}
	name := base(first.Text)
	if e.isKubectl(name) {
		return e.kubectl(w, args)
	}
	if text, ok := e.opts.Config.Aliases[first.Text]; ok {
		return e.alias(w, text, args, in)
	}
	if name == "helm" || name == "helm3" || name == "helm4" {
		return e.helm(w, args)
	}
	if plugin, ok := strings.CutPrefix(name, "kubectl-"); ok {
		return e.kubectl(w, append([]kube.Arg{kube.Literal(strings.ReplaceAll(plugin, "_", "-"))}, args...))
	}
	if strings.ContainsAny(name, "*?[") {
		for _, tool := range []string{"kubectl", "helm"} {
			if ok, _ := path.Match(name, tool); ok {
				e.report(config.Ask, "The pattern "+first.Text+" could run "+tool+".")
			}
		}
	}
	if text := w.disk.files[w.path(first.Text)]; text != nil && strings.Contains(first.Text, "/") {
		return e.script(w, *text, args, in)
	}
	if out, ok := e.builtin(w, name, args, in); ok {
		return out
	}
	if wr, ok := wrappers[name]; ok {
		if name == "command" && len(args) > 0 && (args[0].Text == "-v" || args[0].Text == "-V") {
			return either(w)
		}
		// These run a program, not a function or an alias of the same name.
		inner := w.clone()
		inner.funcs, inner.aliases = nil, nil
		rest, _ := wr.command(args)
		return e.call(inner, rest, in).each(func(after *world) *world {
			after = after.clone()
			after.funcs, after.aliases = w.funcs, w.aliases
			return after
		})
	}
	return e.program(w, name, args, in)
}

// command skips the wrapper's own flags and returns the command it runs.
func (wr wrapper) command(args []kube.Arg) (rest []kube.Arg, flags map[string]kube.Arg) {
	flags = map[string]kube.Arg{}
	skip := wr.skip
	for i := 0; i < len(args); i++ {
		a := args[i]
		switch {
		case a.Known && a.Text == "--":
			i++
			return args[min(i+skip, len(args)):], flags
		case a.Known && strings.HasPrefix(a.Text, "--"):
			name, value, ok := strings.Cut(a.Text[2:], "=")
			if !ok && wr.long[name] && i+1 < len(args) {
				i++
				flags[name] = args[i]
				continue
			}
			flags[name] = kube.Literal(value)
		case a.Known && len(a.Text) > 1 && a.Text[0] == '-':
			for j := 1; j < len(a.Text); j++ {
				name := a.Text[j : j+1]
				if !strings.Contains(wr.short, name) {
					flags[name] = kube.Literal("")
					continue
				}
				if j+1 < len(a.Text) {
					flags[name] = kube.Literal(a.Text[j+1:])
				} else if i+1 < len(args) {
					i++
					flags[name] = args[i]
				}
				break
			}
		case skip > 0:
			skip--
		default:
			return args[i:], flags
		}
	}
	return nil, flags
}

// dynamic handles a command whose name isn't known, such as "$TOOL delete pod x".
func (e *eval) dynamic(w *world, args []kube.Arg) outcome {
	suspicious := len(args) == 1 && args[0].Prefix == "" && args[0].Split
	for i, a := range args[1:] {
		if !a.Known {
			suspicious = suspicious || a.Split && i == 0
			continue
		}
		flag, _, _ := strings.Cut(a.Text, "=")
		switch flag {
		case "--context", "--kube-context", "--kubeconfig", "--namespace":
			suspicious = true
		}
		if i > 2 || strings.HasPrefix(a.Text, "-") {
			continue
		}
		probe := []kube.Arg{a}
		if i+2 < len(args) {
			probe = append(probe, args[i+2])
		}
		k := kube.ParseKubectl(probe, nil).Kind
		h := kube.ParseHelm(probe, nil).Kind
		suspicious = suspicious || k > config.Read || h > config.Read
	}
	if suspicious {
		e.report(config.Ask, "The program "+args[0].Text+" is only known when the command runs, and it could be kubectl or helm.")
	}
	return either(w)
}

func (e *eval) function(w *world, body *syntax.Stmt, args []kube.Arg, in stdin) outcome {
	inner := w.clone()
	inner.params, inner.paramsKnown = literals(args)
	inner.loops = 0
	return e.stmt(body, []*world{inner}, in).each(func(after *world) *world {
		after = after.clone()
		after.params, after.paramsKnown, after.done, after.loops = w.params, w.paramsKnown, w.done, w.loops
		return after
	})
}

func (e *eval) alias(w *world, text string, args []kube.Arg, in stdin) outcome {
	file, err := syntax.NewParser().Parse(strings.NewReader(text), "")
	if err == nil && len(file.Stmts) == 1 {
		if c, ok := file.Stmts[0].Cmd.(*syntax.CallExpr); ok && len(c.Args) > 0 && len(file.Stmts[0].Redirs) == 0 {
			inner := w
			for _, a := range c.Assigns {
				inner = e.assign(inner, a)
				v := inner.vars[a.Name.Value]
				v.exported = true
				inner = inner.with(a.Name.Value, v)
			}
			return e.call(inner, append(e.expand(inner, c.Args), args...), in).each(w.after)
		}
	}
	return e.run(text+" "+join(args), []*world{w}, in)
}

// join turns arguments back into shell source.
func join(args []kube.Arg) string {
	var out []string
	for _, a := range args {
		if !a.Known {
			out = append(out, a.Text)
			continue
		}
		q, err := syntax.Quote(a.Text, syntax.LangBash)
		if err != nil {
			q = `"$_"`
		}
		out = append(out, q)
	}
	return strings.Join(out, " ")
}

// plain joins arguments with spaces, the way eval and ssh do.
func plain(args []kube.Arg) string {
	out := make([]string, 0, len(args))
	for _, a := range args {
		out = append(out, a.Text)
	}
	return strings.Join(out, " ")
}

// script follows a shell script that runs in a process of its own.
func (e *eval) script(w *world, text string, args []kube.Arg, in stdin) outcome {
	inner := w.clone()
	inner.params, inner.paramsKnown = literals(args)
	inner.funcs, inner.aliases, inner.errexit, inner.loops = nil, nil, false, 0
	return e.run(text, []*world{inner}, in).each(w.after)
}

func (e *eval) remote(w *world) *world {
	return w.onDisk(func(d *disk) { d.remote = true })
}

// builtin follows the shell's own commands and the programs that run others in
// a way that needs more than a list of flags.
func (e *eval) builtin(w *world, name string, args []kube.Arg, in stdin) (outcome, bool) {
	switch name {
	case "true", ":":
		return works(w), true
	case "false":
		return fails(w), true
	case "exit", "return", "logout":
		next := w.clone()
		next.done = true
		return either(next), true
	case "break", "continue":
		if w.loops == 0 {
			return either(w), true
		}
		next := w.clone()
		next.jump = breaks
		if name == "continue" && len(args) == 0 {
			next.jump = continues
		}
		return works(next), true
	case "cd", "pushd", "popd", "chdir", "z":
		return e.chdir(w, name, args), true
	case "set":
		return works(setOptions(w, args)), true
	case "shift":
		next := w.clone()
		next.params, next.paramsKnown = nil, false
		if len(args) == 0 && w.paramsKnown {
			next.params, next.paramsKnown = w.params[min(1, len(w.params)):], true
		}
		return works(next), true
	case "unset":
		next := w.clone()
		next.vars = maps.Clone(w.vars)
		for _, a := range args {
			if a.Text == "HOME" {
				next.vars["HOME"] = variable{}
				continue
			}
			delete(next.vars, a.Text)
		}
		return works(next), true
	case "alias":
		next := w.clone()
		next.aliases = maps.Clone(w.aliases)
		if next.aliases == nil {
			next.aliases = map[string]string{}
		}
		for _, a := range args {
			if n, text, ok := strings.Cut(a.Text, "="); ok {
				next.aliases[n] = text
			}
		}
		return works(next), true
	case "read", "mapfile", "readarray":
		next := w
		for _, a := range args {
			if a.Known && !strings.HasPrefix(a.Text, "-") {
				next = next.forget(a.Text)
			}
		}
		return either(next), true
	case "trap":
		if len(args) > 1 {
			e.run(args[0].Text, []*world{w}, in)
		}
		return works(w), true
	case "eval":
		return e.eval(w, args, in), true
	case "source", ".":
		return e.source(w, args, in), true
	case "xargs", "gxargs":
		return e.xargs(w, args), true
	case "env", "genv":
		return e.env(w, args, in), true
	case "sudo", "doas", "su", "runuser":
		return e.sudo(w, name, args, in), true
	case "find", "gfind", "fd":
		return e.find(w, args, in), true
	case "ssh", "watch", "parallel", "hyperfine", "entr":
		return e.joined(w, name, args, in), true
	case "docker", "podman", "nerdctl", "finch":
		for i, a := range args {
			if a.Text == "run" || a.Text == "exec" {
				e.search(e.remote(w), args[i+1:], in)
				break
			}
		}
		return either(w), true
	case "kubectx", "kubens":
		return e.kubectx(w, name, args), true
	case "k3s", "microk8s", "minikube", "k0s":
		if len(args) > 0 && (args[0].Text == "kubectl" || args[0].Text == "helm") {
			rest := args
			if len(args) > 1 && args[1].Text == "--" {
				rest = append([]kube.Arg{args[0]}, args[2:]...)
			}
			e.call(e.remote(w), rest, in)
			return either(w), true
		}
	}
	return outcome{}, false
}

func (e *eval) chdir(w *world, name string, args []kube.Arg) outcome {
	next := w.clone()
	next.cwd = ""
	args = slices.DeleteFunc(slices.Clone(args), func(a kube.Arg) bool { return a.Known && strings.HasPrefix(a.Text, "-") && a.Text != "-" })
	switch {
	case name == "popd" || name == "z":
	case len(args) == 0:
		if home := w.vars["HOME"]; home.known && len(home.vals) == 1 {
			next.cwd = home.vals[0]
		}
	case args[0].Known && args[0].Text != "-":
		next.cwd = w.path(args[0].Text)
	}
	if next.cwd != "" {
		if info, err := os.Stat(next.cwd); err == nil && info.IsDir() {
			return expected(next, w)
		}
	}
	return outcome{ok: []*world{next}, fail: []*world{w}}
}

func setOptions(w *world, args []kube.Arg) *world {
	next := w.clone()
	for i, a := range args {
		switch {
		case a.Text == "--":
			next.params, next.paramsKnown = literals(args[i+1:])
			return next
		case strings.HasPrefix(a.Text, "-") && !strings.HasPrefix(a.Text, "-o") && strings.Contains(a.Text, "e"), a.Text == "errexit" && i > 0 && strings.HasPrefix(args[i-1].Text, "-"):
			next.errexit = true
		case strings.HasPrefix(a.Text, "+") && strings.Contains(a.Text, "e"), a.Text == "errexit":
			next.errexit = false
		case !strings.HasPrefix(a.Text, "-") && !strings.HasPrefix(a.Text, "+") && (i == 0 || !strings.HasSuffix(args[i-1].Text, "o")):
			next.params, next.paramsKnown = literals(args[i:])
			return next
		}
	}
	return next
}

// anyConfig returns a world where the environment could point anywhere.
func anyConfig(w *world) *world {
	return w.assign("KUBECONFIG", variable{exported: true})
}

// setupOutput tells whether an argument is the output of a tool that sets up
// the shell, as in eval "$(direnv export bash)".
func setupOutput(text string) bool {
	file, err := syntax.NewParser().Parse(strings.NewReader(text), "")
	if err != nil || len(file.Stmts) != 1 {
		return false
	}
	found, other := false, false
	syntax.Walk(file, func(n syntax.Node) bool {
		c, ok := n.(*syntax.CallExpr)
		if !ok || len(c.Args) == 0 {
			return true
		}
		name := base(c.Args[0].Lit())
		if name == "." && len(c.Args) > 1 && c.Args[0].Lit() == "." {
			return true
		}
		var rest []string
		for _, a := range c.Args[1:] {
			rest = append(rest, a.Lit())
		}
		switch {
		case name == "." || c.Args[0].Lit() == "":
			return true // the word around the substitution
		case setupTools[name], slices.Contains(rest, "completion"), slices.Contains(rest, "docker-env"), slices.Contains(rest, "shellenv"),
			slices.Contains(rest, "hook"), slices.Contains(rest, "init"):
			found = true
		default:
			other = true
		}
		return true
	})
	return found && !other
}

func (e *eval) eval(w *world, args []kube.Arg, in stdin) outcome {
	text := plain(args)
	if len(args) == 1 && !args[0].Known && args[0].Prefix == "" {
		if setupOutput(text) {
			return either(anyConfig(w))
		}
		e.report(config.Ask, "eval runs a command that is only known when it runs.")
		return either(w)
	}
	return e.run(text, []*world{w}, in)
}

func (e *eval) source(w *world, args []kube.Arg, in stdin) outcome {
	if len(args) == 0 {
		return either(w)
	}
	file := args[0]
	if file.Known {
		if text := w.disk.files[w.path(file.Text)]; text != nil {
			return e.run(*text, []*world{w}, in)
		}
		if filepath.Base(file.Text) == "activate" { // a Python virtualenv
			return either(w)
		}
		return either(anyConfig(w))
	}
	if strings.HasPrefix(file.Text, "<(") && !setupOutput(strings.TrimSuffix(strings.TrimPrefix(file.Text, "<("), ")")) {
		e.report(config.Ask, "source runs a script that is only known when it runs.")
	}
	return either(anyConfig(w))
}

func (e *eval) xargs(w *world, args []kube.Arg) outcome {
	rest, flags := wrapper{short: "InPLdsaERSJ", long: words("replace max-args max-procs max-lines delimiter max-chars arg-file eof")}.command(args)
	if len(rest) == 0 {
		return either(w)
	}
	replace := ""
	for _, name := range []string{"I", "J", "replace", "i"} {
		if v, ok := flags[name]; ok {
			replace = v.Text
			if replace == "" {
				replace = "{}"
			}
		}
	}
	rest = slices.Clone(rest)
	if replace == "" {
		rest = append(rest, kube.Arg{Text: "$xargs", Split: true})
	} else {
		fill(rest, replace, `"$xargs"`)
	}
	return e.call(w, rest, stdin{kind: inherited}).each(w.after)
}

// fill replaces a placeholder with a value that isn't known.
func fill(args []kube.Arg, placeholder, source string) {
	for i, a := range args {
		if before, _, ok := strings.Cut(a.Text, placeholder); ok {
			a.Text = strings.ReplaceAll(a.Text, placeholder, source)
			if a.Known || len(before) < len(a.Prefix) {
				a.Prefix = before
			}
			a.Known = false
			args[i] = a
		}
	}
}

var assignment = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*=`)

func (e *eval) env(w *world, args []kube.Arg, in stdin) outcome {
	rest, flags := wrapper{short: "uCSP", long: words("unset chdir split-string")}.command(args)
	inner := w.clone()
	inner.vars = maps.Clone(w.vars)
	inner.funcs, inner.aliases = nil, nil
	if _, ok := flags["i"]; ok || flags["ignore-environment"].Known {
		inner.vars = map[string]variable{"KUBECONFIG": {exported: true}, "HOME": w.vars["HOME"]}
	}
	for _, name := range []string{"u", "unset"} {
		if v, ok := flags[name]; ok {
			delete(inner.vars, v.Text)
		}
	}
	for _, name := range []string{"C", "chdir"} {
		if v, ok := flags[name]; ok {
			inner.cwd = w.path(v.Text)
		}
	}
	for len(rest) > 0 && assignment.MatchString(rest[0].Prefix) {
		name, value, _ := strings.Cut(rest[0].Text, "=")
		inner.vars[name] = variable{vals: []string{value}, known: rest[0].Known, exported: true}
		rest = rest[1:]
	}
	for _, name := range []string{"S", "split-string"} {
		if v, ok := flags[name]; ok {
			return e.run(v.Text+" "+join(rest), []*world{inner}, in).each(w.after)
		}
	}
	return e.call(inner, rest, in).each(w.after)
}

func (e *eval) sudo(w *world, name string, args []kube.Arg, in stdin) outcome {
	inner := e.remote(w) // another user has another kubeconfig
	if name == "su" || name == "runuser" {
		for i, a := range args[:max(len(args)-1, 0)] {
			if a.Text == "-c" || a.Text == "--command" {
				e.run(args[i+1].Text, []*world{inner}, in)
			}
		}
		if name == "su" {
			return either(w)
		}
	}
	rest, flags := wrapper{
		short: "ughpCrtTUDRa",
		long:  words("user group host prompt close-from role type command-timeout other-user chdir chroot"),
	}.command(args)
	_, short := flags["E"]
	_, long := flags["preserve-env"]
	if short || long {
		return e.call(w, rest, in).each(w.after)
	}
	for len(rest) > 0 && assignment.MatchString(rest[0].Prefix) {
		key, value, _ := strings.Cut(rest[0].Text, "=")
		inner = inner.with(key, variable{vals: []string{value}, known: rest[0].Known, exported: true})
		if key == "KUBECONFIG" {
			inner = inner.onDisk(func(d *disk) { d.remote = w.disk.remote })
		}
		rest = rest[1:]
	}
	e.call(inner, rest, in)
	return either(w)
}

func (e *eval) find(w *world, args []kube.Arg, in stdin) outcome {
	for i := 0; i < len(args); i++ {
		switch args[i].Text {
		case "-exec", "-execdir", "-ok", "-okdir", "-x", "-X", "--exec", "--exec-batch":
		default:
			continue
		}
		end := i + 1
		for end < len(args) && args[end].Text != ";" && args[end].Text != "+" {
			end++
		}
		command := slices.Clone(args[i+1 : end])
		fill(command, "{}", `"$found"`)
		e.call(w, command, in)
		i = end
	}
	return either(w)
}

// joined handles programs that hand a string to a shell.
func (e *eval) joined(w *world, name string, args []kube.Arg, in stdin) outcome {
	switch name {
	case "ssh":
		rest, _ := wrapper{short: "BbcDEeFIiJLlmOopQRSWw", skip: 1}.command(args)
		if len(rest) > 0 {
			e.run(plain(rest), []*world{e.remote(w)}, in)
		} else if in.kind == known {
			e.shellInput(e.remote(w), nil, in)
		}
	case "watch", "entr":
		rest, _ := wrapper{short: "nq", long: words("interval equexit")}.command(args)
		if len(rest) > 0 {
			e.run(plain(rest), []*world{w}, in)
		}
	case "hyperfine":
		for _, a := range args {
			if e.mentions(a.Text) {
				e.run(a.Text, []*world{w}, in)
			}
		}
	case "parallel":
		rest, _ := wrapper{short: "jaSINnLPd", long: words("jobs arg-file colsep delay retries timeout joblog results sshlogin delimiter")}.command(args)
		for i, a := range rest {
			if strings.HasPrefix(a.Text, ":::") {
				rest = rest[:i]
				break
			}
		}
		if len(rest) == 0 {
			// The commands themselves come from the input.
			e.report(config.Ask, "parallel runs commands that are only known when it runs.")
			break
		}
		rest = slices.Clone(rest)
		if strings.Contains(plain(rest), "{") {
			for _, p := range []string{"{}", "{.}", "{/}", "{//}", "{/.}", "{1}", "{2}", "{3}"} {
				fill(rest, p, `"$parallel"`)
			}
		} else {
			rest = append(rest, kube.Arg{Text: `$parallel`, Split: true})
		}
		e.run(plain(rest), []*world{w}, in)
	}
	return either(w)
}

func (e *eval) kubectx(w *world, name string, args []kube.Arg) outcome {
	if name == "kubens" || len(args) == 0 {
		return either(w)
	}
	switch a := args[0]; {
	case a.Text == "-c" || a.Text == "--current" || a.Text == "-h" || a.Text == "--help":
		return either(w)
	case a.Known && !strings.HasPrefix(a.Text, "-") && !strings.Contains(a.Text, "="):
		if key, files := e.kubeconfig(w, kube.Command{}); files != nil {
			return useContext(w, key, a.Text)
		}
	}
	return either(w.onDisk(func(d *disk) { d.lost = true }))
}

// program follows everything else: shells, interpreters, and programs that this
// package knows nothing about.
func (e *eval) program(w *world, name string, args []kube.Arg, in stdin) outcome {
	switch {
	case shells[name]:
		return e.shell(w, args, in)
	case interpreter.MatchString(name), name == "awk", name == "gawk":
		e.code(name, args, in)
		return either(w)
	case contextTools[name]:
		// Their arguments may run in a context that only they know, as with
		// "vcluster connect dev -- kubectl get pods".
		lost := w.onDisk(func(d *disk) { d.lost = true })
		e.search(lost, args, in)
		for _, a := range args {
			if a.Known && contextVerbs[a.Text] {
				return either(lost)
			}
		}
		return either(w)
	}
	if !inert[name] {
		out := either(w)
		for _, after := range e.search(w, args, in) {
			out.add(either(w.after(after)))
		}
		if len(out.ok) > 1 {
			return out
		}
	}
	if !readers[name] {
		// Any file that the program was given could be different now.
		for i, a := range args {
			if i > 40 {
				break
			}
			if p := w.path(a.Text); a.Known && a.Text != "" && a.Text[0] != '-' && p != "" && !strings.ContainsAny(a.Text, " \n") {
				w = w.wrote(p, nil)
			}
		}
	}
	return either(w)
}

func (e *eval) shell(w *world, args []kube.Arg, in stdin) outcome {
	for i := 0; i < len(args); i++ {
		a := args[i]
		if !a.Known {
			if strings.HasPrefix(a.Text, "<(") {
				e.report(config.Ask, "A shell runs a script that is only known when it runs.")
			}
			return either(w)
		}
		isFlag := len(a.Text) > 1 && (a.Text[0] == '-' || a.Text[0] == '+')
		switch {
		case a.Text == "-s" || a.Text == "-":
			return e.shellInput(w, args[i+1:], in)
		case a.Text == "--":
		case a.Text == "--command" || isFlag && a.Text[1] != '-' && strings.Contains(a.Text, "c"):
			// Options can still come between -c and the script.
			for i++; i < len(args) && args[i].Known && strings.HasPrefix(args[i].Text, "-"); i++ {
				if strings.HasSuffix(args[i].Text, "o") {
					i++
				}
			}
			if i >= len(args) {
				return either(w)
			}
			if script := args[i]; !script.Known && script.Prefix == "" {
				e.report(config.Ask, "A shell runs a command that is only known when it runs.")
				return either(w)
			}
			return e.script(w, args[i].Text, args[min(i+2, len(args)):], in)
		case isFlag:
			if strings.HasSuffix(a.Text, "o") || strings.HasSuffix(a.Text, "O") || a.Text == "--rcfile" || a.Text == "--init-file" {
				i++
			}
		default:
			if a.Text == "/dev/stdin" {
				return e.shellInput(w, args[i+1:], in)
			}
			if text := w.disk.files[w.path(a.Text)]; text != nil {
				return e.script(w, *text, args[i+1:], in)
			}
			return either(w) // a script file, which isn't read
		}
	}
	return e.shellInput(w, nil, in)
}

func (e *eval) shellInput(w *world, args []kube.Arg, in stdin) outcome {
	switch in.kind {
	case known:
		return e.script(w, in.text, args, stdin{})
	case unknownInput:
		e.report(config.Ask, "A shell runs what another command prints, and that is only known when it runs.")
	case inherited:
	}
	return either(w)
}

// code looks at a program in another language, which can't be followed.
func (e *eval) code(name string, args []kube.Arg, in stdin) {
	inline := in.kind == known && toolNames.MatchString(in.text)
	for i, a := range args {
		isCode := i > 0 && strings.HasPrefix(args[i-1].Text, "-") && !strings.HasPrefix(args[i-1].Text, "--file")
		if name == "awk" || name == "gawk" {
			isCode = strings.Contains(a.Text, "system") || strings.Contains(a.Text, "|")
		}
		inline = inline || isCode && toolNames.MatchString(a.Text)
	}
	if inline {
		e.report(config.Ask, "The "+name+" code mentions kubectl or helm, and only shell commands can be checked.")
	}
}

// search looks for a command in the arguments of a program that may run them,
// such as "aws-vault exec prod -- kubectl get pods". It returns the worlds after
// that command.
func (e *eval) search(w *world, args []kube.Arg, in stdin) []*world {
	was := e.inWrapper
	e.inWrapper = true
	defer func() { e.inWrapper = was }()
	for i, a := range args {
		if a.Text == "--" || a.Text == "exec" || a.Text == "run" {
			e.inWrapper = false // what follows is a command for sure
			continue
		}
		if i > 0 && (args[i-1].Text == "-c" || args[i-1].Text == "--command" || args[i-1].Text == "-e") && toolNames.MatchString(a.Text) ||
			e.isScript(a.Text) {
			return e.run(a.Text, []*world{w}, in).all()
		}
		if !a.Known {
			continue
		}
		name := base(a.Text)
		image, _, _ := strings.Cut(name, ":")
		_, isWrapper := wrappers[name]
		_, isAlias := e.opts.Config.Aliases[a.Text]
		switch {
		case e.isKubectl(name), isAlias, name == "helm", shells[name], contextTools[name], isWrapper && !ambiguous[name],
			name == "env", name == "xargs", name == "sudo":
			return e.call(w, args[i:], in).all()
		case image == "kubectl" || image == "helm": // a container image
			return e.call(w, append([]kube.Arg{kube.Literal(image)}, args[i+1:]...), in).all()
		}
	}
	return nil
}

// isScript tells whether an argument looks like a command line of its own, as in
// nix-shell --run 'kubectl get pods'.
func (e *eval) isScript(text string) bool {
	first, _, ok := strings.Cut(strings.TrimSpace(text), " ")
	if !ok {
		return false
	}
	_, isAlias := e.opts.Config.Aliases[first]
	return isAlias || toolNames.MatchString(base(first)) || strings.ContainsAny(text, ";&|\n") && toolNames.MatchString(text)
}
