package guard

import (
	"bufio"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/hellosyed/kubebrake/internal/config"
)

const kubeconfig = `
apiVersion: v1
kind: Config
current-context: CURRENT
contexts:
  - {name: prod-eu, context: {cluster: prod-eu, user: me}}
  - {name: billing, context: {cluster: payments-prod, user: me}}
  - {name: edge, context: {cluster: edge, user: me}}
  - {name: shared, context: {cluster: shared, user: me}}
  - {name: nonprod, context: {cluster: nonprod, user: me}}
  - {name: kind-dev, context: {cluster: kind-dev, user: me}}
clusters:
  - {name: prod-eu, cluster: {server: "https://10.0.0.1"}}
  - {name: payments-prod, cluster: {server: "https://10.0.0.2"}}
  - {name: edge, cluster: {server: "https://api.prod.example.com"}}
  - {name: shared, cluster: {server: "https://10.0.0.3"}}
  - {name: nonprod, cluster: {server: "https://10.0.0.4"}}
  - {name: kind-dev, cluster: {server: "https://127.0.0.1:6443"}}
users:
  - {name: me, user: {token: made-up}}
`

// home makes a home folder with made-up kubeconfig files. The checks never see
// the real one, because they only know the environment they are given.
func home(t testing.TB) string {
	t.Helper()
	dir := t.TempDir()
	write := func(name, text string) {
		file := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(file), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(file, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for name, current := range map[string]string{
		"prod.yaml": "prod-eu", "dev.yaml": "kind-dev", "shared.yaml": "shared", "other.yaml": "shared", "empty.yaml": `""`,
		"kube-prod-eu": "prod-eu", "kube-kind-dev": "kind-dev", "kube-none": `""`,
		"kube-shared": "shared", "kube-billing": "billing", "kube-edge": "edge", "kube-nonprod": "nonprod",
	} {
		write(name, strings.Replace(kubeconfig, "CURRENT", current, 1))
	}
	write("broken.yaml", "contexts: [")
	write(".kube/config", strings.Replace(kubeconfig, "CURRENT", "kind-dev", 1))
	return dir
}

func use(t testing.TB, home, context string) {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(home, "kube-"+context))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, ".kube", "config"), data, 0o600); err != nil {
		t.Fatal(err)
	}
}

type row struct {
	line             int
	context, command string
	want             string
}

func table(t testing.TB) []row {
	t.Helper()
	f, err := os.Open("testdata/decisions.txt")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	var rows []row
	context := ""
	s := bufio.NewScanner(f)
	for n := 1; s.Scan(); n++ {
		line := s.Text()
		if line == "" || line[0] == '#' {
			continue
		}
		word, rest, _ := strings.Cut(line, " ")
		switch word {
		case "@":
			context = rest
		case "allow", "ask", "deny":
			rows = append(rows, row{n, context, strings.ReplaceAll(rest, "⏎", "\n"), word})
		default:
			t.Fatalf("line %d starts with %q", n, word)
		}
	}
	if err := s.Err(); err != nil {
		t.Fatal(err)
	}
	return rows
}

func options(home string) Options {
	return Options{Config: config.Default(), Env: map[string]string{"HOME": home}, Dir: home}
}

func TestDecisions(t *testing.T) {
	dir := home(t)
	last := ""
	for _, r := range table(t) {
		if r.context != last {
			use(t, dir, r.context)
			last = r.context
		}
		got := Check(r.command, options(dir))
		if got.Decision.String() != r.want {
			t.Errorf("line %d: %s\n\tgot %s, want %s %q", r.line, r.command, got.Decision, r.want, got.Reasons)
		}
		if (got.Decision == config.Allow) != (len(got.Reasons) == 0) {
			t.Errorf("line %d: %s with reasons %q", r.line, got.Decision, got.Reasons)
		}
	}
}
