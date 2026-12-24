package guard

import (
	"path/filepath"
	"strconv"
	"strings"

	"mvdan.cc/sh/v3/expand"
	"mvdan.cc/sh/v3/syntax"

	"github.com/hellosyed/kubebrake/internal/kube"
)

const maxBraces = 200

// builder puts together the arguments that a word expands to.
type builder struct {
	done []kube.Arg
	cur  kube.Arg
	open bool // cur has something in it, even if that is an empty string
}

func (b *builder) known(s string) {
	if !b.open {
		b.cur = kube.Arg{Known: true}
		b.open = true
	}
	if len(b.cur.Text)+len(s) > maxLength {
		panic(errTooComplex)
	}
	b.cur.Text += s
	if b.cur.Known {
		b.cur.Prefix += s
	}
}

func (b *builder) unknown(source string, quoted bool) {
	b.known("")
	b.cur.Text += source
	b.cur.Known = false
	b.cur.Split = b.cur.Split || !quoted
}

func (b *builder) flush() {
	if b.open {
		if len(b.done) > maxWords {
			panic(errTooComplex)
		}
		b.done = append(b.done, b.cur)
	}
	b.cur, b.open = kube.Arg{}, false
}

// split adds the value of an unquoted variable, which the shell splits at spaces.
func (b *builder) split(s string) {
	words := strings.Fields(s)
	if len(words) == 0 {
		return
	}
	if strings.TrimLeft(s, " \t\n") != s {
		b.flush()
	}
	for i, word := range words {
		if i > 0 {
			b.flush()
		}
		b.known(word)
	}
	if strings.TrimRight(s, " \t\n") != s {
		b.flush()
	}
}

// expand turns words into arguments, as far as they are known.
func (e *eval) expand(w *world, words []*syntax.Word) []kube.Arg {
	var out []kube.Arg
	for _, word := range words {
		if !syntax.SplitBraces(word) && !hasBraces(word) {
			out = append(out, e.expandWord(w, word)...)
			continue
		}
		n := 0
		for part, err := range expand.BracesSeq(nil, word) {
			if n++; err != nil || n > maxBraces {
				out = append(out, kube.Arg{Text: "…", Split: true})
				break
			}
			out = append(out, e.expandWord(w, part)...)
		}
	}
	return out
}

func hasBraces(word *syntax.Word) bool {
	for _, p := range word.Parts {
		if _, ok := p.(*syntax.BraceExp); ok {
			return true
		}
	}
	return false
}

func (e *eval) expandWord(w *world, word *syntax.Word) []kube.Arg {
	var b builder
	for i, part := range word.Parts {
		if lit, ok := part.(*syntax.Lit); ok && i == 0 {
			b.known(tilde(w, lit.Value))
			continue
		}
		e.part(w, &b, part, false)
	}
	b.flush()
	return b.done
}

// text expands a word that stays one argument, such as the value of a variable.
func (e *eval) text(w *world, word *syntax.Word) kube.Arg {
	if word == nil {
		return kube.Literal("")
	}
	var b builder
	b.known("")
	for i, part := range word.Parts {
		if lit, ok := part.(*syntax.Lit); ok {
			if i == 0 {
				b.known(tilde(w, lit.Value))
			} else {
				b.known(unescape(lit.Value))
			}
			continue
		}
		e.part(w, &b, part, true)
	}
	return b.cur
}

// heredoc expands the body of a here-document, where quotes have no meaning.
func (e *eval) heredoc(w *world, r *syntax.Redirect) kube.Arg {
	if r.Hdoc == nil {
		return kube.Literal("")
	}
	quoted := false
	for _, part := range r.Word.Parts {
		lit, ok := part.(*syntax.Lit)
		quoted = quoted || !ok || strings.Contains(lit.Value, `\`)
	}
	var b builder
	b.known("")
	for _, part := range r.Hdoc.Parts {
		if lit, ok := part.(*syntax.Lit); ok {
			if quoted {
				b.known(lit.Value)
			} else {
				b.known(unescapeQuoted(lit.Value))
			}
			continue
		}
		e.part(w, &b, part, true)
	}
	return b.cur
}

func tilde(w *world, s string) string {
	if s == "~" || strings.HasPrefix(s, "~/") {
		if home := w.vars["HOME"]; home.known && len(home.vals) == 1 {
			return home.vals[0] + unescape(s[1:])
		}
	}
	return unescape(s)
}

func unescape(s string) string {
	if !strings.Contains(s, `\`) {
		return s
	}
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] == '\\' && i+1 < len(s) {
			i++
			if s[i] == '\n' {
				continue
			}
		}
		b.WriteByte(s[i])
	}
	return b.String()
}

func unescapeQuoted(s string) string {
	return strings.NewReplacer(`\\`, `\`, `\$`, `$`, `\"`, `"`, "\\`", "`", "\\\n", "").Replace(s)
}

// source prints a part of a word as shell source. A nested shell script can
// then be parsed again with the unknown parts still in it.
func source(part syntax.WordPart) string {
	var b strings.Builder
	if err := syntax.NewPrinter().Print(&b, part); err != nil {
		return `"$_"`
	}
	return b.String()
}

func (e *eval) part(w *world, b *builder, part syntax.WordPart, quoted bool) {
	switch p := part.(type) {
	case *syntax.Lit:
		if quoted {
			b.known(unescapeQuoted(p.Value))
		} else {
			b.known(unescape(p.Value))
		}
	case *syntax.SglQuoted:
		if !p.Dollar {
			b.known(p.Value)
			return
		}
		s, err := expand.Literal(&expand.Config{}, &syntax.Word{Parts: []syntax.WordPart{p}})
		if err != nil {
			b.unknown(source(p), true)
			return
		}
		b.known(s)
	case *syntax.DblQuoted:
		if !isEmptyList(w, p) {
			b.known("")
		}
		for _, inner := range p.Parts {
			e.part(w, b, inner, true)
		}
	case *syntax.ParamExp:
		e.param(w, b, p, quoted)
	case *syntax.CmdSubst:
		if s, ok := e.output(w, p.Stmts); ok {
			s = strings.TrimRight(s, "\n")
			if quoted {
				b.known(s)
			} else {
				b.split(s)
			}
			return
		}
		b.unknown(source(p), quoted)
	case *syntax.ArithmExp, *syntax.ProcSubst:
		b.unknown(source(p), true)
	default:
		b.unknown(source(p), quoted)
	}
}

// isEmptyList tells whether a quoted "$@" or "${a[@]}" has no elements. It
// then disappears instead of leaving an empty argument.
func isEmptyList(w *world, q *syntax.DblQuoted) bool {
	if len(q.Parts) != 1 {
		return false
	}
	p, ok := q.Parts[0].(*syntax.ParamExp)
	if !ok {
		return false
	}
	vals, list, known := lookup(w, p)
	return list == eachElement && known && len(vals) == 0
}

// isNumber tells whether a parameter is always a number, such as $? or $$.
func isNumber(p *syntax.ParamExp) bool {
	if p.Param == nil {
		return false
	}
	switch p.Param.Value {
	case "?", "#", "$", "!":
		return true
	}
	return false
}

// isList tells whether a parameter can turn into several arguments even in quotes.
func isList(p *syntax.ParamExp) bool {
	if p.Param != nil && p.Param.Value == "@" {
		return true
	}
	index, ok := p.Index.(*syntax.Word)
	return ok && index.Lit() == "@"
}

type listKind int

const (
	scalar listKind = iota
	joined
	eachElement
)

// lookup finds a plain parameter such as $x, $1, $@ or ${a[0]}.
func lookup(w *world, p *syntax.ParamExp) (vals []string, list listKind, known bool) {
	if p.Param == nil {
		return nil, scalar, false
	}
	index := ""
	if p.Index != nil {
		word, ok := p.Index.(*syntax.Word)
		if !ok {
			return nil, scalar, false
		}
		index = word.Lit()
		if index == "" {
			return nil, scalar, false
		}
	}
	name := p.Param.Value
	switch name {
	case "@", "*":
		list = eachElement
		if name == "*" {
			list = joined
		}
		return w.params, list, w.paramsKnown
	case "PWD":
		return []string{w.cwd}, scalar, w.cwd != ""
	}
	if n, err := strconv.Atoi(name); err == nil {
		if n == 0 || !w.paramsKnown {
			return nil, scalar, false
		}
		if n > len(w.params) {
			return nil, scalar, true
		}
		return w.params[n-1 : n], scalar, true
	}
	v, ok := w.vars[name]
	if !ok || !v.known {
		return nil, scalar, false
	}
	switch {
	case index == "@":
		return v.vals, eachElement, true
	case index == "*":
		return v.vals, joined, true
	case index != "":
		n, err := strconv.Atoi(index)
		if err != nil || n < 0 || n >= len(v.vals) {
			return nil, scalar, false
		}
		return v.vals[n : n+1], scalar, true
	case v.array:
		// Bash takes the first element here, and zsh takes them all.
		return v.vals, eachElement, true
	}
	return v.vals, scalar, true
}

func (e *eval) param(w *world, b *builder, p *syntax.ParamExp, quoted bool) {
	plain := !p.Excl && !p.Length && !p.Width && !p.IsSet && p.Flags == nil && p.NestedParam == nil && len(p.Subscripts) == 0 &&
		len(p.Modifiers) == 0 && p.Slice == nil && p.Repl == nil && p.Names == 0
	if !plain {
		b.unknown(source(p), quoted || p.Length)
		return
	}
	vals, list, known := lookup(w, p)
	if p.Exp != nil {
		empty := known && strings.Join(vals, "") == ""
		switch p.Exp.Op {
		case syntax.DefaultUnset, syntax.DefaultUnsetOrNull, syntax.AssignUnset, syntax.AssignUnsetOrNull:
			if known && !empty {
				break
			}
			if !empty {
				b.unknown(source(p), quoted)
				return
			}
			if v := e.text(w, p.Exp.Word); v.Known {
				vals, list = []string{v.Text}, scalar
			} else {
				known = false
			}
		case syntax.ErrorUnset, syntax.ErrorUnsetOrNull:
		default:
			known = false
		}
	}
	if !known {
		b.unknown(source(p), isNumber(p) || quoted && !isList(p))
		return
	}
	switch {
	case !quoted:
		for i, v := range vals {
			if i > 0 {
				b.flush()
			}
			b.split(v)
		}
	case list == eachElement:
		for i, v := range vals {
			if i > 0 {
				b.flush()
			}
			b.known(v)
		}
	default:
		b.known(strings.Join(vals, " "))
	}
}

// output works out what a command prints, for the few commands where that is
// easy. It has to be a single simple command.
func (e *eval) output(w *world, stmts []*syntax.Stmt) (string, bool) {
	if len(stmts) != 1 || stmts[0].Negated || stmts[0].Background {
		return "", false
	}
	call, ok := stmts[0].Cmd.(*syntax.CallExpr)
	if !ok || len(call.Assigns) > 0 {
		return "", false
	}
	var in kube.Arg
	for _, r := range stmts[0].Redirs {
		switch r.Op {
		case syntax.Hdoc, syntax.DashHdoc:
			in = e.heredoc(w, r)
		case syntax.WordHdoc:
			in = e.text(w, r.Word)
		default:
			// 2>/dev/null doesn't change the output.
			if r.N == nil || r.N.Value != "2" {
				return "", false
			}
		}
	}
	args, ok := literals(e.expand(w, call.Args))
	if !ok || len(args) == 0 {
		return "", false
	}
	switch name := filepath.Base(args[0]); name {
	case "echo":
		args = args[1:]
		escapes := false
		for len(args) > 0 && (args[0] == "-n" || args[0] == "-e" || args[0] == "-ne" || args[0] == "-en") {
			escapes = escapes || strings.Contains(args[0], "e")
			args = args[1:]
		}
		s := strings.Join(args, " ")
		if strings.Contains(s, `\`) {
			// Bash prints a backslash as it is, and zsh reads it as an escape.
			if !escapes {
				return "", false
			}
			return format(s, nil)
		}
		return s + "\n", true
	case "printf":
		if len(args) < 2 || strings.HasPrefix(args[1], "-") {
			return "", false
		}
		return format(args[1], args[2:])
	case "cat":
		if len(args) == 1 && in.Known && in.Text != "" {
			return in.Text, true
		}
		if len(args) == 2 {
			if text := w.disk.files[w.path(args[1])]; text != nil {
				return *text, true
			}
		}
	case "which", "command", "type":
		if len(args) > 1 && !strings.HasPrefix(args[len(args)-1], "-") && (name == "which" || strings.HasPrefix(args[1], "-")) {
			return args[len(args)-1] + "\n", true
		}
	default:
		if e.isKubectl(name) && len(args) == 3 && args[1] == "config" && args[2] == "current-context" {
			if t := e.target(w, kube.Command{}); t.Unknown == "" {
				return t.Context + "\n", true
			}
		}
	}
	return "", false
}

func format(s string, args []string) (string, bool) {
	if len(args) > 200 {
		return "", false
	}
	out, rest := "", args
	for {
		text, n, err := expand.Format(&expand.Config{}, s, rest)
		if err != nil || len(out) > 1<<16 {
			return "", false
		}
		out += text
		rest = rest[n:]
		if len(rest) == 0 || n == 0 {
			return out, true
		}
	}
}
