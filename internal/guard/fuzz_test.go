package guard

import (
	"strings"
	"testing"
	"time"

	"github.com/hellosyed/kubebrake/internal/config"
)

// FuzzCheck makes sure that no input crashes the check.
func FuzzCheck(f *testing.F) {
	for _, r := range table(f) {
		f.Add(r.command)
	}
	dir := home(f)
	f.Fuzz(func(_ *testing.T, command string) {
		Check(command, options(dir))
	})
}

func TestLimits(t *testing.T) {
	opts := options(home(t))
	for name, command := range map[string]string{
		"recursion":      "f() { f; }; f",
		"long":           strings.Repeat("a", maxLength+1),
		"many steps":     strings.Repeat("for i in 1 2 3 4 5 6 7 8 9; do ", 6) + "true" + strings.Repeat("; done", 6),
		"deep":           strings.Repeat("{ ", 50) + "true" + strings.Repeat("; }", 50),
		"broken kubectl": "kubectl delete pod 'api",
		"broken alias":   "k delete pod 'api",
	} {
		if got := Check(command, opts); got.Decision != config.Ask {
			t.Errorf("%s: got %s, want ask", name, got.Decision)
		}
	}
	if got := Check("echo 'not closed", opts); got.Decision != config.Allow {
		t.Errorf("a broken command without kubectl gets %s, want allow", got.Decision)
	}
}

// TestAnswersQuickly has inputs that are small but expand to something large.
func TestAnswersQuickly(t *testing.T) {
	opts := options(home(t))
	for name, command := range map[string]string{
		"doubled text":  "a=aaaaaaaaaa;" + strings.Repeat("a=$a$a;", 40),
		"doubled array": "a=(1 2 3 4 5 6 7 8);" + strings.Repeat(`a=("${a[@]}" "${a[@]}");`, 30),
		"printf":        "echo $(printf '%s%s%s' " + strings.Repeat("a ", 20000) + ")",
		"braces":        "echo {1..99999999}{1..9999}",
		"substitutions": strings.Repeat("echo $(", 14) + "x" + strings.Repeat(")", 14),
		"pipes":         "echo a" + strings.Repeat(" | cat", 300),
		"wrappers":      strings.Repeat("xargs ", 200),
		"conditions":    strings.Repeat("[ a ] && v=$v$v; ", 100),
	} {
		start := time.Now()
		Check(command, opts)
		if d := time.Since(start); d > 2*maxTime {
			t.Errorf("%s took %s", name, d)
		}
	}
}

func TestBrokenConfigAsks(t *testing.T) {
	opts := options(home(t))
	opts.ConfigError = errTooComplex
	for command, want := range map[string]config.Decision{
		"kubectl get pods":                        config.Allow,
		"kubectl delete ns web":                   config.Ask,
		"kubectl delete ns web --context prod-eu": config.Deny,
	} {
		if got := Check(command, opts); got.Decision != want {
			t.Errorf("%s: got %s, want %s", command, got.Decision, want)
		}
	}
}

func TestReasons(t *testing.T) {
	opts := options(home(t))
	for command, want := range map[string]string{
		"kubectl delete ns web --context prod-eu":               `kubectl delete goes to production, context "prod-eu".`,
		"kubectl delete ns web --context billing":               `kubectl delete goes to production, context "billing", cluster "payments-prod".`,
		"helm uninstall a --kube-context shared":                `helm uninstall goes to context "shared", which is neither in the production nor in the safe list.`,
		"kubectl scale deploy/a --replicas=0 --context prod-eu": `kubectl scale (it scales to zero) goes to production, context "prod-eu".`,
		"kubectl delete ns web --context $C":                    `kubectl delete goes to a cluster that isn't known: the context is only known when the command runs.`,
	} {
		if got := strings.Join(Check(command, opts).Reasons, " "); got != want {
			t.Errorf("%s:\n got %s\nwant %s", command, got, want)
		}
	}
}

func BenchmarkCheck(b *testing.B) {
	opts := options(home(b))
	for b.Loop() {
		Check("cd app && kubectl --context prod-eu get pods -o name | xargs -I{} kubectl delete {}", opts)
	}
}
