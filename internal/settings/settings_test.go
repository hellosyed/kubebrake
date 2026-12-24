package settings

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const mine = `{
        "matcher": "Bash|Monitor|PowerShell",
        "hooks": [
          {
            "type": "command",
            "command": "/bin/kubebrake",
            "args": [
              "hook"
            ],
            "timeout": 10,
            "onFailure": "block"
          }
        ]
      }`

const fresh = `{
  "hooks": {
    "PreToolUse": [
      ` + mine + `
    ]
  }
}
`

const existing = `{
  "zebra": 1.50,
  "hooks": {
    "Stop": [],
    "PreToolUse": [
      {
        "matcher": "Bash",
        "hooks": [
          {
            "type": "command",
            "command": "a && b <c>",
            "future": true
          }
        ]
      }
    ]
  },
  "alpha": [
    "ü"
  ]
}
`

func write(t *testing.T, text string) string {
	t.Helper()
	file := filepath.Join(t.TempDir(), "settings.json")
	if err := os.WriteFile(file, []byte(text), 0o640); err != nil {
		t.Fatal(err)
	}
	return file
}

func content(t *testing.T, file string) string {
	t.Helper()
	data, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func install(t *testing.T, file, program string, want bool) {
	t.Helper()
	changed, err := Install(file, program)
	if err != nil || changed != want {
		t.Fatalf("changed %v, %v", changed, err)
	}
}

func uninstall(t *testing.T, file string, want bool) {
	t.Helper()
	changed, err := Uninstall(file)
	if err != nil || changed != want {
		t.Fatalf("changed %v, %v", changed, err)
	}
}

func TestNewFile(t *testing.T) {
	file := filepath.Join(t.TempDir(), ".claude", "settings.json")
	uninstall(t, file, false)
	install(t, file, "/bin/kubebrake", true)
	if got := content(t, file); got != fresh {
		t.Errorf("got %s", got)
	}
	install(t, file, "/bin/kubebrake", false)
	uninstall(t, file, true)
	if got := content(t, file); got != "{}\n" {
		t.Errorf("got %s", got)
	}
}

func TestKeepsTheRest(t *testing.T) {
	file := write(t, existing)
	install(t, file, "/bin/kubebrake", true)
	want := strings.Replace(existing, "      }\n    ]\n  },", "      },\n      "+mine+"\n    ]\n  },", 1)
	if got := content(t, file); got != want {
		t.Errorf("got %s\nwant %s", got, want)
	}
	if info, _ := os.Stat(file); info.Mode().Perm() != 0o640 {
		t.Errorf("mode %v", info.Mode())
	}
	uninstall(t, file, true)
	if got := content(t, file); got != existing {
		t.Errorf("got %s", got)
	}
}

func TestMovedProgram(t *testing.T) {
	file := filepath.Join(t.TempDir(), "settings.json")
	install(t, file, "/old/kubebrake", true)
	install(t, file, "/bin/kubebrake", true)
	if got := content(t, file); got != fresh {
		t.Errorf("got %s", got)
	}
}

func TestSharedGroup(t *testing.T) {
	file := write(t, `{"hooks":{"PreToolUse":[{"matcher":"Bash","hooks":[
		{"type":"command","command":"/x/kubebrake","args":["hook"]},{"type":"command","command":"other"}]}]}}`)
	uninstall(t, file, true)
	if got := content(t, file); strings.Contains(got, "kubebrake") || !strings.Contains(got, "other") {
		t.Errorf("got %s", got)
	}
}

func TestKeepsLinks(t *testing.T) {
	file := write(t, existing)
	link := filepath.Join(t.TempDir(), "settings.json")
	if err := os.Symlink(file, link); err != nil {
		t.Fatal(err)
	}
	install(t, link, "/bin/kubebrake", true)
	if info, _ := os.Lstat(link); info.Mode()&os.ModeSymlink == 0 {
		t.Error("the link is gone")
	}
	if !strings.Contains(content(t, file), "kubebrake") {
		t.Error("the file behind the link didn't change")
	}
}

func TestRefusesWhatItCannotRead(t *testing.T) {
	for _, text := range []string{"{", "[]", `{"hooks": []}`, `{"hooks": {"PreToolUse": {}}}`, `{"hooks": {"PreToolUse": [{"hooks": 1}]}}`, "// x\n{}"} {
		file := write(t, text)
		if _, err := Install(file, "/bin/kubebrake"); err == nil {
			t.Errorf("%s: want an error", text)
		}
		if got := content(t, file); got != text {
			t.Errorf("%s: changed to %s", text, got)
		}
	}
}
