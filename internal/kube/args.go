// Package kube works out what a kubectl or helm command does, and which cluster
// it goes to. It reads kubeconfig files itself and never runs kubectl.
package kube

import "strings"

// Arg is one argument of a command, as far as it is known before the command runs.
type Arg struct {
	// Text is the argument. Parts that aren't known are left as shell source.
	Text  string
	Known bool
	// Prefix is the known text in front of the first unknown part.
	Prefix string
	// Split is set if an unknown part isn't quoted. It can then turn into
	// several arguments, or into none.
	Split bool
}

// Literal returns an argument that is known.
func Literal(s string) Arg { return Arg{Text: s, Known: true, Prefix: s} }

// flagSet names the flags that take a value, long ones without dashes. All
// other flags are taken for switches.
type flagSet struct {
	long  map[string]bool
	short string
	// global are the flags that are allowed in front of the subcommand.
	globalValue  map[string]bool
	globalSwitch map[string]bool
	globalShort  string
}

type parsed struct {
	positional []Arg
	flags      map[string]Arg // the last value of each flag
	// loose is set if an argument could turn into flags of its own.
	loose bool
	// lost is set if the subcommand can't be found.
	lost bool
}

func set(names string) map[string]bool {
	m := map[string]bool{}
	for name := range strings.FieldsSeq(names) {
		m[name] = true
	}
	return m
}

var on = Literal("")

func (f *flagSet) parse(args []Arg) parsed {
	p := parsed{flags: map[string]Arg{}}
	next := func(i int) Arg {
		if i+1 < len(args) {
			return args[i+1]
		}
		return on
	}
	for i := 0; i < len(args); i++ {
		a := args[i]
		early := len(p.positional) == 0
		switch {
		case a.Text == "--" && a.Known:
			if early {
				continue
			}
			return p
		case !a.Known && a.Prefix == "":
			if a.Split {
				p.loose = true
			}
			if early {
				p.lost = true
				return p
			}
			p.positional = append(p.positional, a)
		case strings.HasPrefix(a.Prefix, "--"):
			name, value, hasValue := strings.Cut(a.Text[2:], "=")
			if hasValue && strings.Contains(a.Prefix, "=") {
				_, prefix, _ := strings.Cut(a.Prefix, "=")
				p.flags[name] = Arg{Text: value, Known: a.Known, Prefix: prefix, Split: a.Split}
				p.loose = p.loose || a.Split
				continue
			}
			if !a.Known {
				p.loose = true
				p.lost = p.lost || early
				continue
			}
			switch {
			case f.globalValue[name], !early && f.long[name]:
				v := next(i)
				p.flags[name] = v
				p.loose = p.loose || v.Split
				i++
			case early && !f.globalSwitch[name]:
				// A plugin's flag, or one this tool doesn't know. The next
				// argument could be its value or the subcommand.
				p.lost = true
				return p
			default:
				p.flags[name] = on
			}
		case len(a.Prefix) > 1 && a.Prefix[0] == '-':
			i += f.shorthand(&p, a, next(i), early)
			if p.lost {
				return p
			}
		case a.Prefix == "-" && !a.Known:
			p.loose = true
			if early {
				p.lost = true
				return p
			}
		default:
			p.loose = p.loose || a.Split
			p.positional = append(p.positional, a)
		}
	}
	return p
}

// shorthand reads an argument such as -it or -nkube-system. It returns 1 if the
// next argument is the value.
func (f *flagSet) shorthand(p *parsed, a, next Arg, early bool) int {
	p.loose = p.loose || a.Split
	valued := f.globalShort
	if !early {
		valued += f.short
	}
	for j := 1; j < len(a.Prefix); j++ {
		name := a.Prefix[j : j+1]
		if !strings.Contains(valued, name) {
			if early && name != "h" {
				p.lost = true
			}
			p.flags["-"+name] = on
			continue
		}
		if j+1 < len(a.Text) {
			p.flags["-"+name] = Arg{
				Text: strings.TrimPrefix(a.Text[j+1:], "="), Known: a.Known,
				Prefix: strings.TrimPrefix(a.Prefix[j+1:], "="), Split: a.Split,
			}
			return 0
		}
		p.flags["-"+name] = next
		p.loose = p.loose || next.Split
		return 1
	}
	return 0
}

// on tells whether a switch is set, as in --force or --force=true.
func (p *parsed) on(name string) bool {
	v, ok := p.flags[name]
	return ok && v.Text != "false" && v.Text != "0"
}

func (p *parsed) value(names ...string) *Arg {
	for _, name := range names {
		if v, ok := p.flags[name]; ok {
			return &v
		}
	}
	return nil
}
