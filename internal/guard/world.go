package guard

import (
	"fmt"
	"maps"
	"path/filepath"
	"slices"
	"strings"

	"mvdan.cc/sh/v3/syntax"

	"github.com/hellosyed/kubebrake/internal/kube"
)

// variable is a shell variable. Its value is a list, for arrays.
type variable struct {
	vals     []string
	array    bool
	known    bool
	exported bool
}

// world is one state that the shell can be in. A command line that can go
// several ways, such as "a || b; c", is followed in several worlds. Worlds are
// never changed in place, only copied.
type world struct {
	vars        map[string]variable
	funcs       map[string]*syntax.Stmt
	aliases     map[string]string
	params      []string
	paramsKnown bool
	cwd         string // empty if it isn't known
	errexit     bool
	done        bool // after exit or return
	jump        jump // after break or continue
	loops       int  // how many loops the shell is in
	// unlikely marks the world after a failure that isn't expected, such as a
	// cd to a directory that exists. It counts for "||" and "else", but not for
	// the next command after a ";".
	unlikely bool
	disk     disk
}

type jump int

const (
	noJump jump = iota
	breaks
	continues
)

// disk is what commands leave behind on disk. Unlike the rest of the world, it
// outlives a subshell.
type disk struct {
	// currentKey names the kubeconfig that a command switched to another
	// context, and current is that context.
	currentKey string
	current    string
	// lost is set if the kubeconfig files changed in a way that isn't known.
	lost bool
	// remote is set where commands don't use this machine's kubeconfig.
	remote bool
	// files has files that the command line wrote. The text is nil if it isn't
	// known.
	files map[string]*string
}

func (w *world) clone() *world {
	c := *w
	return &c
}

func (w *world) with(name string, v variable) *world {
	c := w.clone()
	c.vars = maps.Clone(w.vars)
	if c.vars == nil {
		c.vars = map[string]variable{}
	}
	c.vars[name] = v
	return c
}

// assign sets a variable and keeps it exported if it was.
func (w *world) assign(name string, v variable) *world {
	v.exported = v.exported || w.vars[name].exported
	return w.with(name, v)
}

func (w *world) forget(name string) *world { return w.assign(name, variable{}) }

func (w *world) onDisk(change func(*disk)) *world {
	c := w.clone()
	change(&c.disk)
	return c
}

func (w *world) wrote(file string, text *string) *world {
	return w.onDisk(func(d *disk) {
		d.files = maps.Clone(d.files)
		if d.files == nil {
			d.files = map[string]*string{}
		}
		d.files[file] = text
	})
}

// after returns the world w with the disk as a subshell left it.
func (w *world) after(sub *world) *world {
	c := w.clone()
	c.disk = sub.disk
	return c
}

// path makes a path absolute. It returns "" if that isn't possible.
func (w *world) path(p string) string {
	if p == "" {
		return ""
	}
	if !filepath.IsAbs(p) {
		if w.cwd == "" {
			return ""
		}
		p = filepath.Join(w.cwd, p)
	}
	return filepath.Clean(p)
}

func (w *world) key() string {
	var b strings.Builder
	for _, name := range slices.Sorted(maps.Keys(w.vars)) {
		fmt.Fprintf(&b, "%s=%v\x00", name, w.vars[name])
	}
	for _, name := range slices.Sorted(maps.Keys(w.funcs)) {
		fmt.Fprintf(&b, "%s()%p\x00", name, w.funcs[name])
	}
	for _, name := range slices.Sorted(maps.Keys(w.aliases)) {
		fmt.Fprintf(&b, "%s:%s\x00", name, w.aliases[name])
	}
	for _, name := range slices.Sorted(maps.Keys(w.disk.files)) {
		text := w.disk.files[name]
		if text == nil {
			fmt.Fprintf(&b, "%s?\x00", name)
		} else {
			fmt.Fprintf(&b, "%s>%s\x00", name, *text)
		}
	}
	fmt.Fprintf(&b, "%q %v %q %v %v %v %v %v %q %q %v %v", w.params, w.paramsKnown, w.cwd, w.errexit, w.done, w.jump, w.loops, w.unlikely,
		w.disk.currentKey, w.disk.current, w.disk.lost, w.disk.remote)
	return b.String()
}

// outcome has the worlds after a command that worked, and after one that failed.
type outcome struct{ ok, fail []*world }

func either(w *world) outcome { return outcome{ok: []*world{w}, fail: []*world{w}} }
func works(w *world) outcome  { return outcome{ok: []*world{w}} }
func fails(w *world) outcome  { return outcome{fail: []*world{w}} }

// expected is for a command that should work: next is the world after it, and w
// the one before.
func expected(next, w *world) outcome {
	failed := w.clone()
	failed.unlikely = true
	return outcome{ok: []*world{next}, fail: []*world{failed}}
}

func (o outcome) all() []*world { return merge(o.ok, o.fail) }

func (o *outcome) add(other outcome) {
	o.ok = merge(o.ok, other.ok)
	o.fail = merge(o.fail, other.fail)
}

func (o outcome) each(f func(*world) *world) outcome {
	var out outcome
	for _, w := range o.ok {
		out.ok = append(out.ok, f(w))
	}
	for _, w := range o.fail {
		out.fail = append(out.fail, f(w))
	}
	return out
}

// merge joins two lists of worlds and leaves out duplicates.
func merge(a, b []*world) []*world {
	if len(a) == 0 {
		return b
	}
	if len(b) == 0 {
		return a
	}
	out := slices.Clone(a)
	var keys map[string]bool
	for _, w := range b {
		if slices.Contains(out, w) {
			continue
		}
		if keys == nil {
			keys = map[string]bool{}
			for _, o := range out {
				keys[o.key()] = true
			}
		}
		if k := w.key(); !keys[k] {
			keys[k] = true
			out = append(out, w)
		}
	}
	return out
}

func literals(args []kube.Arg) ([]string, bool) {
	out := make([]string, 0, len(args))
	for _, a := range args {
		if !a.Known {
			return nil, false
		}
		out = append(out, a.Text)
	}
	return out, true
}
