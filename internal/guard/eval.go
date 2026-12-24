package guard

import (
	"maps"
	"slices"
	"strings"

	"mvdan.cc/sh/v3/syntax"

	"github.com/hellosyed/kubebrake/internal/kube"
)

// stdin is what a command reads.
type stdin struct {
	kind stdinKind
	text string
}

type stdinKind int

const (
	inherited stdinKind = iota
	known
	unknownInput
)

func (e *eval) stmts(list []*syntax.Stmt, ws []*world, in stdin) outcome {
	out := outcome{ok: ws}
	for i, s := range list {
		next := e.stmt(s, ws, in)
		if i == len(list)-1 {
			out.ok, out.fail = next.ok, merge(out.fail, next.fail)
			break
		}
		// After "set -e", a command that fails ends the script.
		ws = next.ok
		for _, w := range next.fail {
			if w.unlikely {
				continue
			}
			if w.errexit {
				out.fail = merge(out.fail, []*world{w})
			} else {
				ws = merge(ws, []*world{w})
			}
		}
	}
	return out
}

func (e *eval) stmt(s *syntax.Stmt, ws []*world, in stdin) outcome {
	if len(ws) > maxWorlds {
		panic(errTooComplex)
	}
	var out outcome
	for _, w := range ws {
		e.step()
		if w.unlikely {
			w = w.clone()
			w.unlikely = false
		}
		if w.done || w.jump != noJump {
			out.add(either(w))
			continue
		}
		o := e.stmtIn(s, w, in)
		if s.Negated {
			o.ok, o.fail = o.fail, o.ok
		}
		if s.Background || s.Coprocess {
			o = works(w).each(func(w *world) *world { return w })
			for _, sub := range e.stmtIn(s, w, in).all() {
				o.add(works(w.after(sub)))
			}
		}
		out.add(o)
	}
	return out
}

func (e *eval) stmtIn(s *syntax.Stmt, w *world, in stdin) outcome {
	defer e.enter()()
	var written []string
	for _, r := range s.Redirs {
		w = e.substitutions(w, r)
		switch r.Op {
		case syntax.Hdoc, syntax.DashHdoc:
			in = stdin{kind: known, text: e.heredoc(w, r).Text}
		case syntax.WordHdoc:
			in = stdin{kind: known, text: e.text(w, r.Word).Text}
		case syntax.RdrIn:
			in = stdin{kind: inherited}
			if hasProcSubst(r.Word) {
				in.kind = unknownInput
			} else if text := w.disk.files[w.path(e.text(w, r.Word).Text)]; text != nil {
				in = stdin{kind: known, text: *text}
			}
		case syntax.DplIn, syntax.DplOut:
		default:
			if to := e.text(w, r.Word); to.Known {
				if p := w.path(to.Text); p != "" && !strings.HasPrefix(p, "/dev/") {
					written = append(written, p)
				}
			}
		}
	}
	var text *string
	if len(written) == 1 && s.Redirs[len(s.Redirs)-1].Op != syntax.AppOut {
		if s, ok := e.output(w, []*syntax.Stmt{{Cmd: s.Cmd, Redirs: inputs(s.Redirs)}}); ok {
			text = &s
		}
	}
	out := e.command(s.Cmd, w, in)
	for _, p := range written {
		out = out.each(func(w *world) *world { return w.wrote(p, text) })
	}
	return out
}

func inputs(redirs []*syntax.Redirect) []*syntax.Redirect {
	var out []*syntax.Redirect
	for _, r := range redirs {
		if r.Op == syntax.Hdoc || r.Op == syntax.DashHdoc || r.Op == syntax.WordHdoc {
			out = append(out, r)
		}
	}
	return out
}

func hasProcSubst(word *syntax.Word) bool {
	for _, p := range word.Parts {
		if _, ok := p.(*syntax.ProcSubst); ok {
			return true
		}
	}
	return false
}

// substitutions follows the commands inside $(...), `...` and <(...) of a node.
// It doesn't go into the statements that the node itself runs.
func (e *eval) substitutions(w *world, node syntax.Node) *world {
	syntax.Walk(node, func(n syntax.Node) bool {
		var stmts []*syntax.Stmt
		switch n := n.(type) {
		case *syntax.CmdSubst:
			stmts = n.Stmts
		case *syntax.ProcSubst:
			stmts = n.Stmts
		case *syntax.Stmt:
			return false
		default:
			return true
		}
		if subs := e.stmts(stmts, []*world{w}, stdin{}).all(); len(subs) > 0 {
			// The disk of one of the worlds has to do. If they differ, the
			// kubeconfig counts as changed.
			next := w.after(subs[0])
			for _, sub := range subs[1:] {
				if w.after(sub).key() != next.key() {
					next = next.onDisk(func(d *disk) { d.lost = true })
				}
			}
			w = next
		}
		return false
	})
	return w
}

func (e *eval) command(cmd syntax.Command, w *world, in stdin) outcome {
	switch c := cmd.(type) {
	case nil:
		return works(w)
	case *syntax.CallExpr:
		return e.simple(c, w, in)
	case *syntax.BinaryCmd:
		return e.binary(c, w, in)
	case *syntax.Block:
		return e.stmts(c.Stmts, []*world{w}, in)
	case *syntax.Subshell:
		return e.subshell(c.Stmts, w, in)
	case *syntax.TimeClause:
		if c.Stmt == nil {
			return works(w)
		}
		return e.stmt(c.Stmt, []*world{w}, in)
	case *syntax.CoprocClause:
		return e.subshell([]*syntax.Stmt{c.Stmt}, w, in)
	case *syntax.IfClause:
		return e.ifClause(c, w, in)
	case *syntax.WhileClause:
		out := outcome{}
		ws := enterLoop([]*world{w})
		for range 2 {
			cond := e.stmts(c.Cond, ws, in)
			if c.Until {
				cond.ok, cond.fail = cond.fail, cond.ok
			}
			out.ok = merge(out.ok, cond.fail)
			body := e.stmts(c.Do, cond.ok, in)
			out.add(body)
			ws = nextRound(body.all())
		}
		return out.each(leaveLoop)
	case *syntax.ForClause:
		return e.forClause(c, w, in)
	case *syntax.CaseClause:
		w = e.substitutions(w, c.Word)
		out := works(w)
		for _, item := range c.Items {
			out.add(e.stmts(item.Stmts, []*world{w}, in))
		}
		return out
	case *syntax.FuncDecl:
		if c.Name == nil {
			return e.stmt(c.Body, []*world{w}, in)
		}
		next := w.clone()
		next.funcs = maps.Clone(w.funcs)
		if next.funcs == nil {
			next.funcs = map[string]*syntax.Stmt{}
		}
		next.funcs[c.Name.Value] = c.Body
		return works(next)
	case *syntax.DeclClause:
		return e.declare(c, w)
	case *syntax.ArithmCmd, *syntax.TestClause, *syntax.LetClause:
		return either(e.substitutions(w, c))
	}
	// Something this package doesn't know. Follow every statement in it.
	out := either(w)
	syntax.Walk(cmd, func(n syntax.Node) bool {
		if s, ok := n.(*syntax.Stmt); ok {
			out.add(e.stmt(s, out.all(), in))
			return false
		}
		return true
	})
	return out
}

func enterLoop(ws []*world) []*world {
	out := make([]*world, 0, len(ws))
	for _, w := range ws {
		w = w.clone()
		w.loops++
		out = append(out, w)
	}
	return out
}

// nextRound returns the worlds in which a loop goes on.
func nextRound(ws []*world) []*world {
	var out []*world
	for _, w := range ws {
		if w.jump == breaks {
			continue
		}
		w = w.clone()
		w.jump = noJump
		out = append(out, w)
	}
	return out
}

func broken(ws []*world) []*world {
	var out []*world
	for _, w := range ws {
		if w.jump == breaks {
			out = append(out, w)
		}
	}
	return out
}

func leaveLoop(w *world) *world {
	w = w.clone()
	w.jump = noJump
	w.loops--
	return w
}

func (e *eval) subshell(stmts []*syntax.Stmt, w *world, in stdin) outcome {
	return e.stmts(stmts, []*world{w}, in).each(w.after)
}

func (e *eval) binary(c *syntax.BinaryCmd, w *world, in stdin) outcome {
	switch c.Op {
	case syntax.AndStmt:
		x := e.stmt(c.X, []*world{w}, in)
		y := e.stmt(c.Y, x.ok, in)
		return outcome{ok: y.ok, fail: merge(x.fail, y.fail)}
	case syntax.OrStmt:
		x := e.stmt(c.X, []*world{w}, in)
		y := e.stmt(c.Y, x.fail, in)
		return outcome{ok: merge(x.ok, y.ok), fail: y.fail}
	case syntax.Pipe, syntax.PipeAll:
	}
	piped := stdin{kind: unknownInput}
	if text, ok := e.output(w, []*syntax.Stmt{c.X}); ok {
		piped = stdin{kind: known, text: text}
	}
	// Both sides run at the same time, so the right side can see the kubeconfig
	// from before or after the left side.
	ws := merge([]*world{w}, e.subshell([]*syntax.Stmt{c.X}, w, in).all())
	y := e.stmt(c.Y, ws, piped)
	// Zsh runs the last command of a pipe in the shell itself, and Bash doesn't.
	out := y.each(w.after)
	out.add(y)
	return out
}

func (e *eval) ifClause(c *syntax.IfClause, w *world, in stdin) outcome {
	if len(c.Cond) == 0 { // the last "else"
		return e.stmts(c.Then, []*world{w}, in)
	}
	cond := e.stmts(c.Cond, []*world{w}, in)
	out := outcome{}
	if len(cond.ok) > 0 {
		out = e.stmts(c.Then, cond.ok, in)
	}
	if c.Else == nil {
		out.ok = merge(out.ok, cond.fail)
		return out
	}
	for _, w := range cond.fail {
		out.add(e.ifClause(c.Else, w, in))
	}
	return out
}

func (e *eval) forClause(c *syntax.ForClause, w *world, in stdin) outcome {
	w = e.substitutions(w, c.Loop)
	iter, ok := c.Loop.(*syntax.WordIter)
	if !ok {
		out := outcome{ok: enterLoop([]*world{w})}
		for range 2 {
			out.add(e.stmts(c.Do, nextRound(out.all()), in))
		}
		return out.each(leaveLoop)
	}
	items := []kube.Arg{}
	switch {
	case iter.InPos.IsValid() || len(iter.Items) > 0:
		items = e.expand(w, iter.Items)
	case w.paramsKnown:
		for _, p := range w.params {
			items = append(items, kube.Literal(p))
		}
	default:
		items = append(items, kube.Arg{Split: true})
	}
	unclear := c.Select || len(items) > 30
	for _, item := range items {
		unclear = unclear || item.Split
	}
	if unclear {
		// Take one round with a value that isn't known, on top of those that are.
		items = slices.DeleteFunc(items, func(a kube.Arg) bool { return !a.Known })
		items = append(items[:min(len(items), 30)], kube.Arg{})
	}
	out := outcome{ok: enterLoop([]*world{w})}
	var left outcome // the worlds after a break
	for _, item := range items {
		v := variable{}
		if item.Known {
			v = variable{vals: []string{item.Text}, known: true}
		}
		var ws []*world
		for _, w := range nextRound(out.all()) {
			ws = append(ws, w.assign(iter.Name.Value, v))
		}
		next := e.stmts(c.Do, ws, in)
		if unclear {
			out.add(next)
		} else {
			out = next
		}
		left.add(outcome{ok: broken(next.ok), fail: broken(next.fail)})
	}
	out.add(left)
	return out.each(leaveLoop)
}

func (e *eval) declare(c *syntax.DeclClause, w *world) outcome {
	w = e.substitutions(w, c)
	export := c.Variant.Value == "export"
	for _, a := range c.Args {
		if a.Name == nil {
			if flag := e.text(w, a.Value); strings.HasPrefix(flag.Text, "-") && strings.Contains(flag.Text, "x") {
				export = true
			} else if !flag.Known {
				// export $(cat .env) can set anything.
				w = w.assign("KUBECONFIG", variable{exported: true}).assign("HELM_KUBECONTEXT", variable{exported: true})
			}
			continue
		}
		name := a.Name.Value
		if !a.Naked {
			w = e.assign(w, a)
		}
		if export {
			if v, ok := w.vars[name]; ok || !a.Naked {
				v.exported = true
				w = w.with(name, v)
			}
		}
	}
	return works(w)
}

func (e *eval) assign(w *world, a *syntax.Assign) *world {
	name := a.Name.Value
	old := w.vars[name]
	switch {
	case a.Index != nil:
		return w.forget(name)
	case a.Array != nil:
		v := variable{array: true, known: true}
		if a.Append {
			v.vals, v.known = slices.Clone(old.vals), old.known
		}
		for _, elem := range a.Array.Elems {
			if elem.Index != nil || elem.Value == nil {
				return w.forget(name)
			}
			vals, ok := literals(e.expand(w, []*syntax.Word{elem.Value}))
			if !ok {
				return w.forget(name)
			}
			if v.vals = append(v.vals, vals...); len(v.vals) > maxWords {
				panic(errTooComplex)
			}
		}
		return w.assign(name, v)
	}
	text := e.text(w, a.Value)
	if !text.Known {
		return w.forget(name)
	}
	if a.Append {
		if !old.known || old.array {
			return w.forget(name)
		}
		text.Text = strings.Join(old.vals, "") + text.Text
	}
	if name == "KUBECONFIG" {
		if home := w.vars["HOME"]; home.known && len(home.vals) == 1 {
			text.Text = strings.ReplaceAll(text.Text, ":~/", ":"+home.vals[0]+"/")
		}
	}
	return w.assign(name, variable{vals: []string{text.Text}, known: true})
}

func runsCommand(node syntax.Node) bool {
	found := false
	syntax.Walk(node, func(n syntax.Node) bool {
		if _, ok := n.(*syntax.CmdSubst); ok {
			found = true
		}
		return !found
	})
	return found
}

// simple follows a command with its arguments, or a line of assignments.
func (e *eval) simple(c *syntax.CallExpr, w *world, in stdin) outcome {
	w = e.substitutions(w, c)
	if len(c.Args) == 0 {
		for _, a := range c.Assigns {
			w = e.assign(w, a)
		}
		if runsCommand(c) {
			return either(w) // X=$(false) fails
		}
		return works(w)
	}
	args := e.expand(w, c.Args)
	if len(c.Assigns) == 0 {
		return e.call(w, args, in)
	}
	inner := w
	for _, a := range c.Assigns {
		inner = e.assign(inner, a)
		v := inner.vars[a.Name.Value]
		v.exported = true
		inner = inner.with(a.Name.Value, v)
	}
	return e.call(inner, args, in).each(func(after *world) *world {
		after = after.clone()
		after.vars = maps.Clone(after.vars)
		for _, a := range c.Assigns {
			if old, ok := w.vars[a.Name.Value]; ok {
				after.vars[a.Name.Value] = old
			} else {
				delete(after.vars, a.Name.Value)
			}
		}
		return after
	})
}
